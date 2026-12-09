package panel

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/hann0w0/singbox-panel/internal/config"
	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/singbox"
)

func newStateCacheTestApp(t *testing.T) (*App, *gin.Engine, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testDB(t)
	cfg := config.Default()
	cfg.Environment = "development"
	cfg.JWTSecret = testLiveJWTSecret
	cfg.Subscription.PathPrefix = "/sub"
	app := NewApp(cfg, db)
	t.Cleanup(func() { app.closeReadDB() })
	return app, app.engine, db
}

func TestSubResponseCacheETagGzipAndInvalidation(t *testing.T) {
	_, router, db := newStateCacheTestApp(t)
	srv := model.Server{
		Name:       "tokyo",
		Address:    "1.2.3.4",
		AgentToken: "tok-tokyo",
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}
	settingsJSON, err := json.Marshal(singbox.InboundSettings{MultiUser: true})
	if err != nil {
		t.Fatal(err)
	}
	ib := model.Inbound{
		ServerID:   srv.ID,
		Tag:        "vless-1",
		Type:       model.InboundVLESS,
		ListenPort: 443,
		Enabled:    true,
		Settings:   model.JSONText(settingsJSON),
	}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	user := model.User{
		Email:      "subcache@example.com",
		Role:       model.RoleUser,
		Enabled:    true,
		SubToken:   "sub-tok-cache-1",
		ProxyToken: "proxy-tok-cache-1",
		ServerIDs:  []uint{srv.ID},
		InboundIDs: []uint{ib.ID},
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	// First request populates SubResponseCache and returns an ETag.
	req1 := httptest.NewRequest(http.MethodGet, "/sub/"+user.SubToken+"?format=clash", nil)
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("first sub status = %d, body=%s", w1.Code, w1.Body.String())
	}
	etag1 := w1.Header().Get("ETag")
	if etag1 == "" {
		t.Fatalf("expected ETag header on subscription response")
	}
	if w1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", w1.Header().Get("Cache-Control"))
	}
	body1 := w1.Body.String()
	if !strings.Contains(body1, "tokyo") {
		t.Fatalf("expected server name in subscription body")
	}

	// Second request with If-None-Match hits cache and returns 304 Not Modified.
	req304 := httptest.NewRequest(http.MethodGet, "/sub/"+user.SubToken+"?format=clash", nil)
	req304.Header.Set("If-None-Match", etag1)
	w304 := httptest.NewRecorder()
	router.ServeHTTP(w304, req304)
	if w304.Code != http.StatusNotModified {
		t.Fatalf("conditional sub status = %d, want 304", w304.Code)
	}
	if w304.Body.Len() != 0 {
		t.Fatalf("expected empty 304 body, got %d bytes", w304.Body.Len())
	}

	// Request with Accept-Encoding: gzip serves valid gzipped body identical to raw.
	reqGz := httptest.NewRequest(http.MethodGet, "/sub/"+user.SubToken+"?format=clash", nil)
	reqGz.Header.Set("Accept-Encoding", "gzip, deflate")
	wGz := httptest.NewRecorder()
	router.ServeHTTP(wGz, reqGz)
	if wGz.Code != http.StatusOK {
		t.Fatalf("gzip sub status = %d", wGz.Code)
	}
	if wGz.Header().Get("Content-Encoding") == "gzip" {
		gr, err := gzip.NewReader(wGz.Body)
		if err != nil {
			t.Fatalf("gzip reader: %v", err)
		}
		raw, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("gzip read: %v", err)
		}
		if string(raw) != body1 {
			t.Fatalf("gzipped body mismatch")
		}
	} else if wGz.Body.String() != body1 {
		t.Fatalf("plain body mismatch")
	}

	// Mutating the server name must immediately invalidate ControlPlaneSnapshot and SubResponseCache.
	if err := db.Model(&model.Server{}).Where("id = ?", srv.ID).Update("name", "osaka").Error; err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/sub/"+user.SubToken+"?format=clash", nil)
	req2.Header.Set("If-None-Match", etag1)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("post-mutation sub status = %d, want 200", w2.Code)
	}
	if !strings.Contains(w2.Body.String(), "osaka") {
		t.Fatalf("expected updated server name 'osaka' after invalidation, got: %s", w2.Body.String())
	}
	if w2.Header().Get("ETag") == etag1 {
		t.Fatalf("expected ETag to change after server rename")
	}

	// Disabling user in a transaction must invalidate UserAuthCache and block subscription immediately.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return tx.Model(&model.User{}).Where("id = ?", user.ID).Update("enabled", false).Error
	}); err != nil {
		t.Fatal(err)
	}
	reqDisabled := httptest.NewRequest(http.MethodGet, "/sub/"+user.SubToken+"?format=clash", nil)
	wDisabled := httptest.NewRecorder()
	router.ServeHTTP(wDisabled, reqDisabled)
	if wDisabled.Code != http.StatusForbidden {
		t.Fatalf("disabled user sub status = %d, want 403", wDisabled.Code)
	}
}

func TestUserAuthCacheImmediateRevocation(t *testing.T) {
	app, router, db := newStateCacheTestApp(t)
	user := model.User{
		Email:      "revoketest@example.com",
		Role:       model.RoleUser,
		Enabled:    true,
		SubToken:   "sub-revoke-1",
		ProxyToken: "proxy-revoke-1",
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	tok, err := app.auth.Issue(&user, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Warm the auth cache.
	req1 := httptest.NewRequest(http.MethodGet, "/api/user/me", nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	w1 := httptest.NewRecorder()
	router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("initial /api/user/me status = %d, want 200 (body=%s)", w1.Code, w1.Body.String())
	}

	// Bump token_version directly (as password change / logout does).
	if err := db.Model(&model.User{}).Where("id = ?", user.ID).Update("token_version", user.TokenVersion+1).Error; err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/user/me", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token /api/user/me status = %d, want 401", w2.Code)
	}
}

func TestQuotaLedgerBatchAndIncrementalUpdate(t *testing.T) {
	db := testDB(t)
	st := newPanelState(db, db)
	now := time.Now().UTC().Truncate(time.Hour)

	u1 := model.User{Email: "q1@example.com", Role: model.RoleUser, Enabled: true, SubToken: "q1", ProxyToken: "pq1", TrafficQuotaBytes: 1000, TrafficResetDay: 1}
	u2 := model.User{Email: "q2@example.com", Role: model.RoleUser, Enabled: true, SubToken: "q2", ProxyToken: "pq2", TrafficQuotaBytes: 2000, TrafficResetDay: 1}
	if err := db.Create(&u1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&u2).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TrafficUserHourly{ServerID: 1, InboundID: 1, UserID: u1.ID, Bucket: now, Upload: 100, Download: 250}).Error; err != nil {
		t.Fatal(err)
	}

	got, err := st.batchCycleUsage(db, []model.User{u1, u2}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got[u1.ID].total() != 350 || got[u2.ID].total() != 0 {
		t.Fatalf("unexpected initial batch usage: u1=%d u2=%d", got[u1.ID].total(), got[u2.ID].total())
	}

	// Incremental update folds newly committed bytes without re-querying DB.
	st.addCommittedUserTraffic(map[userBucketKey]userBucketValue{
		{ServerID: 1, InboundID: 1, UserID: u1.ID, Bucket: now}: {Upload: 400, Download: 300},
		{ServerID: 1, InboundID: 1, UserID: u2.ID, Bucket: now}: {Upload: 50, Download: 50},
	})
	u1Usage, err := st.userCycleUsage(db, &u1, now)
	if err != nil {
		t.Fatal(err)
	}
	if u1Usage.total() != 1050 {
		t.Fatalf("u1 usage after incremental fold = %d, want 1050", u1Usage.total())
	}
	u2Usage, err := st.userCycleUsage(db, &u2, now)
	if err != nil {
		t.Fatal(err)
	}
	if u2Usage.total() != 100 {
		t.Fatalf("u2 usage after incremental fold = %d, want 100", u2Usage.total())
	}

	// Direct DB modification invalidates the QuotaLedger automatically.
	if err := db.Where("user_id = ?", u1.ID).Delete(&model.TrafficUserHourly{}).Error; err != nil {
		t.Fatal(err)
	}
	u1AfterDelete, err := st.userCycleUsage(db, &u1, now)
	if err != nil {
		t.Fatal(err)
	}
	if u1AfterDelete.total() != 0 {
		t.Fatalf("u1 usage after direct DB delete = %d, want 0", u1AfterDelete.total())
	}
}

func TestPostCommitInvalidationWithSeparateWALReadPool(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "wal_cache.db")
	writerDB, err := gorm.Open(sqlite.Open(sqliteDSNWithSync(dbPath, "NORMAL")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := writerDB.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := writerDB.AutoMigrate(model.AllModels()...); err != nil {
		t.Fatal(err)
	}
	readDB, err := openSQLiteReadPool(writerDB)
	if err != nil || readDB == nil {
		t.Fatalf("openSQLiteReadPool: db=%v err=%v", readDB, err)
	}
	t.Cleanup(func() {
		if sqlDB, err := readDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		if sqlDB, err := writerDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	st := newPanelState(writerDB, readDB)
	srv := model.Server{Name: "v0", Address: "1.1.1.1", AgentToken: "tok-wal"}
	if err := writerDB.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}

	// Hammer concurrent read-pool snapshot rebuilds while executing multi-step
	// transactions on writerDB; after the final transaction commits, the
	// cached snapshot MUST reflect the final committed name.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_, _ = st.getSnapshot(readDB)
				}
			}
		}()
	}

	for iter := 1; iter <= 20; iter++ {
		name := "v" + strings.Repeat("x", iter)
		if err := writerDB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&model.Server{}).Where("id = ?", srv.ID).Update("name", name).Error; err != nil {
				return err
			}
			time.Sleep(time.Millisecond)
			return nil
		}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()

	finalSnap, err := st.getSnapshot(readDB)
	if err != nil {
		t.Fatal(err)
	}
	wantName := "v" + strings.Repeat("x", 20)
	gotSrv := finalSnap.serverByID[srv.ID]
	if gotSrv == nil || gotSrv.Name != wantName {
		t.Fatalf("final snapshot server = %+v, want name %q", gotSrv, wantName)
	}
}

func TestWithoutCacheInvalidationReusableAcrossMultiInboundAndBatchTx(t *testing.T) {
	app, _, db := newStateCacheTestApp(t)
	srv := model.Server{
		Name:              "multi-ib",
		Address:           "1.2.3.4",
		AgentToken:        "tok-multi-ib",
		ConfigInitialized: true,
		SingboxInstalled:  true,
		SingboxVersion:    "1.14.0",
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}
	stJSON, _ := json.Marshal(singbox.InboundSettings{MultiUser: true})
	var ibIDs []uint
	for i := 0; i < 4; i++ {
		ib := model.Inbound{
			ServerID:   srv.ID,
			Tag:        "vless-" + strings.Repeat("a", i+1),
			Type:       model.InboundVLESS,
			ListenPort: 443 + i,
			Enabled:    true,
			Settings:   model.JSONText(stJSON),
		}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		ibIDs = append(ibIDs, ib.ID)
	}
	user := model.User{
		Email:             "multi@example.com",
		Role:              model.RoleUser,
		Enabled:           true,
		SubToken:          "sub-multi-1",
		ProxyToken:        "proxy-multi-1",
		ServerIDs:         []uint{srv.ID},
		InboundIDs:        ibIDs,
		TrafficQuotaBytes: 10_000_000,
		TrafficResetDay:   1,
	}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	// BuildServerConfig must register identities across all 4 multi-user inbounds
	// cleanly and succeed on repeated builds without GORM statement pollution.
	if _, err := app.orch.BuildServerConfig(&srv); err != nil {
		t.Fatalf("first BuildServerConfig failed: %v", err)
	}
	if _, err := app.orch.BuildServerConfig(&srv); err != nil {
		t.Fatalf("second BuildServerConfig failed: %v", err)
	}

	// Group-committing per-user traffic via withoutCacheInvalidation(db) must
	// persist user hourly rows and server counters cleanly without panicking.
	now := time.Now().UTC().Truncate(time.Hour)
	err := withoutCacheInvalidation(db).Transaction(func(tx *gorm.DB) error {
		if err := writeUserTrafficBucketsInTx(withoutCacheInvalidation(tx), map[userBucketKey]userBucketValue{
			{ServerID: srv.ID, InboundID: ibIDs[0], UserID: user.ID, Bucket: now}: {Upload: 512, Download: 1024},
		}); err != nil {
			return err
		}
		return withoutCacheInvalidation(tx).Model(&model.Server{}).Where("id = ?", srv.ID).Updates(map[string]any{
			"traffic_upload":   gorm.Expr("traffic_upload + ?", 512),
			"traffic_download": gorm.Expr("traffic_download + ?", 1024),
		}).Error
	})
	if err != nil {
		t.Fatalf("batch traffic transaction with withoutCacheInvalidation failed: %v", err)
	}
}

