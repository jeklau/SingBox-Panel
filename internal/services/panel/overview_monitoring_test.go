package panel

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/hann0w0/singbox-panel/internal/config"
	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

func newOverviewTestApp(t *testing.T) (*App, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testDB(t)
	cfg := config.Default()
	cfg.JWTSecret = "0a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f6071"
	cfg.Environment = "development"
	app := NewApp(cfg, db)
	admin := model.User{
		Email:      "admin@test",
		Password:   "x",
		Role:       model.RoleAdmin,
		Enabled:    true,
		SubToken:   "sub-admin-test",
		ProxyToken: "proxy-admin-test",
	}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	tok, err := app.auth.Issue(&admin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return app, tok
}

func doAdminJSON(t *testing.T, app *App, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.engine.ServeHTTP(w, req)
	return w
}

func TestNICReportIdempotencyBillingModesAndCycleOffset(t *testing.T) {
	db := testDB(t)
	srv := model.Server{
		Name:            "pccw",
		AgentToken:      "tok-nic",
		TrafficResetDay: 1,
		NICInterface:    "eth0",
		NICBillingMode:  nicBillingBoth,
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)
	report := &protocol.NICTrafficReport{
		Session:   "sess-1",
		Sequence:  1,
		Interface: "eth0",
		Buckets: []protocol.NICTrafficBucket{
			{Time: now.Add(-10 * time.Minute).Unix(), RxBytes: 300, TxBytes: 500},
			{Time: now.Add(-5 * time.Minute).Unix(), RxBytes: 700, TxBytes: 1500},
		},
	}

	acks := 0
	if err := recordNICReport(db, srv.ID, report, func() { acks++ }); err != nil {
		t.Fatal(err)
	}
	// Duplicate delivery must still ACK without double counting.
	if err := recordNICReport(db, srv.ID, report, func() { acks++ }); err != nil {
		t.Fatal(err)
	}
	if acks != 2 {
		t.Fatalf("expected 2 acks, got %d", acks)
	}

	// Verify billing modes: rx=1000, tx=2000.
	cases := []struct {
		mode string
		want uint64
	}{
		{nicBillingBoth, 3000},
		{nicBillingTx, 2000},
		{nicBillingRx, 1000},
		{nicBillingMax, 2000},
	}
	for _, tc := range cases {
		s := srv
		s.NICBillingMode = tc.mode
		applyServerNICCycle(db, &s, now)
		if s.NICCycleRx != 1000 || s.NICCycleTx != 2000 || s.NICCycleUsed != tc.want {
			t.Fatalf("mode=%s got rx=%d tx=%d used=%d want=%d", tc.mode, s.NICCycleRx, s.NICCycleTx, s.NICCycleUsed, tc.want)
		}
	}

	// Offset applies only in the matching cycle and expires after reset.
	cycleStart, nextReset := trafficCycleBounds(now, 1)
	sWithOffset := srv
	sWithOffset.NICOffsetCycleStart = &cycleStart
	sWithOffset.NICOffsetRx = 100
	sWithOffset.NICOffsetTx = 250
	applyServerNICCycle(db, &sWithOffset, now)
	if sWithOffset.NICCycleUsed != 3350 {
		t.Fatalf("expected offset applied (3350), got %d", sWithOffset.NICCycleUsed)
	}
	applyServerNICCycle(db, &sWithOffset, nextReset.Add(time.Hour))
	if sWithOffset.NICCycleUsed != 0 {
		t.Fatalf("expected offset expired on next cycle, got %d", sWithOffset.NICCycleUsed)
	}
}

func TestServerNetworkConfigAPIAndMonitorConfigPush(t *testing.T) {
	app, tok := newOverviewTestApp(t)
	srv := model.Server{Name: "hk", AgentToken: "tok-cfg", TrafficResetDay: 1}
	if err := app.db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}

	// Register a capable agent and drain monitor config push.
	conn := app.hub.register(srv.ID, "1.2.3.4", nil)
	defer conn.close()
	app.hub.onRegister(conn, protocol.RegisterEvt{
		AgentVersion:      "v1.2.0",
		Hostname:          "hk-1",
		OS:                "Alpine Linux v3.24",
		Arch:              "amd64",
		Kernel:            "6.8.0",
		PublicIP:          "58.152.228.189",
		PublicIPv6:        "2001:db8::1",
		CPUModel:          "Intel(R) N100",
		CPUCores:          2,
		Virtualization:    "KVM",
		NetworkInterfaces: []string{"eth0", "ens3"},
		DefaultInterface:  "eth0",
		Capabilities:      []string{"monitor_config", "host_metrics_v2"},
	})

	// Update network config via API.
	w := doAdminJSON(t, app, tok, http.MethodPut, fmt.Sprintf("/api/admin/servers/%d/network-config", srv.ID), map[string]any{
		"nic_interface":     "ens3",
		"nic_traffic_quota": uint64(1024 * 1024 * 1024),
		"traffic_reset_day": 15,
		"nic_billing_mode":  "tx",
		"nic_offset_tx":     uint64(500),
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT network-config status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Server model.Server `json:"server"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Server.NICInterface != "ens3" || resp.Server.TrafficResetDay != 15 ||
		resp.Server.NICBillingMode != "tx" || resp.Server.NICCycleUsed != 500 ||
		resp.Server.CPUModel != "Intel(R) N100" || resp.Server.PublicIPv6 != "2001:db8::1" {
		t.Fatalf("unexpected server response: %+v", resp.Server)
	}

	// Reject invalid billing mode.
	bad := doAdminJSON(t, app, tok, http.MethodPut, fmt.Sprintf("/api/admin/servers/%d/network-config", srv.ID), map[string]any{
		"nic_billing_mode": "invalid",
	})
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid billing mode, got %d", bad.Code)
	}
}

func TestLatencyTargetCRUDPerServerOverrideAndAggregation(t *testing.T) {
	app, tok := newOverviewTestApp(t)
	srv := model.Server{Name: "jp", AgentToken: "tok-lat"}
	if err := app.db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}

	// Create TCPing and ICMP targets.
	w1 := doAdminJSON(t, app, tok, http.MethodPost, "/api/admin/latency-targets", map[string]any{
		"name": "上海电信", "type": "tcping", "host": "114.114.114.114", "port": 53, "interval_seconds": 60,
	})
	if w1.Code != http.StatusOK {
		t.Fatalf("create tcping target failed: %d %s", w1.Code, w1.Body.String())
	}
	var created1 struct {
		Target model.LatencyTarget `json:"target"`
	}
	_ = json.Unmarshal(w1.Body.Bytes(), &created1)

	w2 := doAdminJSON(t, app, tok, http.MethodPost, "/api/admin/latency-targets", map[string]any{
		"name": "上海联通", "type": "icmp", "host": "1.1.1.1", "port": 443,
	})
	if w2.Code != http.StatusOK {
		t.Fatalf("create icmp target failed: %d %s", w2.Code, w2.Body.String())
	}
	var created2 struct {
		Target model.LatencyTarget `json:"target"`
	}
	_ = json.Unmarshal(w2.Body.Bytes(), &created2)
	if created2.Target.Port != 0 {
		t.Fatalf("expected icmp port normalized to 0, got %d", created2.Target.Port)
	}

	// Disable target 2 on this server.
	wOv := doAdminJSON(t, app, tok, http.MethodPut, fmt.Sprintf("/api/admin/servers/%d/latency-targets", srv.ID), map[string]any{
		"disabled_target_ids": []uint{created2.Target.ID},
	})
	if wOv.Code != http.StatusOK {
		t.Fatalf("update server latency overrides failed: %d %s", wOv.Code, wOv.Body.String())
	}

	// Monitor config for this server should only contain target 1.
	mc, err := buildMonitorConfig(app.db, srv.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mc.LatencyTargets) != 1 || mc.LatencyTargets[0].ID != created1.Target.ID {
		t.Fatalf("unexpected monitor config targets: %+v", mc.LatencyTargets)
	}

	// Record 3 samples (2 ok, 1 loss) and query 1d and 7d.
	now := time.Now().UTC().Truncate(time.Minute)
	if err := recordLatencySamples(app.db, srv.ID, []protocol.LatencySampleItem{
		{TargetID: created1.Target.ID, SampledAt: now.Add(-2 * time.Minute).Unix(), LatencyMS: 100.0, OK: true},
		{TargetID: created1.Target.ID, SampledAt: now.Add(-1 * time.Minute).Unix(), LatencyMS: 200.0, OK: true},
		{TargetID: created1.Target.ID, SampledAt: now.Unix(), LatencyMS: 0, OK: false},
	}); err != nil {
		t.Fatal(err)
	}

	for _, rng := range []string{"1d", "7d", "30d"} {
		wq := doAdminJSON(t, app, tok, http.MethodGet, fmt.Sprintf("/api/admin/servers/%d/latency?range=%s", srv.ID, rng), nil)
		if wq.Code != http.StatusOK {
			t.Fatalf("GET latency range=%s failed: %d %s", rng, wq.Code, wq.Body.String())
		}
		var out struct {
			Targets []latencyTargetSeriesDTO `json:"targets"`
		}
		if err := json.Unmarshal(wq.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Targets) != 2 {
			t.Fatalf("range=%s expected 2 targets, got %d", rng, len(out.Targets))
		}
		t1 := out.Targets[0]
		if !t1.ServerEnabled || t1.AvgMS == nil || *t1.AvgMS != 150.0 || t1.LossRate != 33.3 {
			t.Fatalf("range=%s unexpected target1 summary: %+v", rng, t1)
		}
		if out.Targets[1].ServerEnabled {
			t.Fatalf("range=%s expected target2 disabled on server", rng)
		}
	}

	// Delete target 1 and verify cascade cleanup.
	wd := doAdminJSON(t, app, tok, http.MethodDelete, fmt.Sprintf("/api/admin/latency-targets/%d", created1.Target.ID), nil)
	if wd.Code != http.StatusOK {
		t.Fatalf("DELETE latency target failed: %d %s", wd.Code, wd.Body.String())
	}
	var remaining int64
	app.db.Model(&model.LatencySample{}).Where("target_id = ?", created1.Target.ID).Count(&remaining)
	if remaining != 0 {
		t.Fatalf("expected samples deleted on target removal, got %d", remaining)
	}
}

func TestExtendedHostTelemetryOverlayAndZeroCPUDistinction(t *testing.T) {
	store := newLiveTelemetryStore()
	hub := newLiveHub()
	sub, _ := hub.subscribe(7)
	defer hub.unsubscribe(7, sub)

	zero := 0.0
	snap := &protocol.HostMetricsSnapshot{
		TS:            time.Now().Unix(),
		CPUPercent:    &zero,
		Load1:         0.12,
		MemUsed:       32,
		MemTotal:      128,
		SwapUsed:      0,
		SwapTotal:     0,
		DiskUsed:      95,
		DiskTotal:     1024,
		Uptime:        3600,
		SingboxUptime: 1800,
		SingboxActive: true,
		NICInterface:  "eth0",
		NICRxRate:     66,
		NICTxRate:     403,
	}
	store.setHostMetrics(7, time.Now(), snap)
	hub.publishHost(7, snap)

	var srv model.Server
	srv.ID = 7
	store.overlay(&srv)
	if !srv.HostMetricsAvailable || srv.CPUPercent == nil || *srv.CPUPercent != 0.0 {
		t.Fatalf("expected explicit 0.0 CPUPercent pointer, got %+v", srv.CPUPercent)
	}
	if srv.DiskTotal != 1024 || srv.SingboxUptime != 1800 || srv.NICTxRate != 403 {
		t.Fatalf("unexpected overlaid host metrics: %+v", srv)
	}

	// New subscriber should receive latestHost in initial backlog.
	sub2, backlog := hub.subscribe(7)
	defer hub.unsubscribe(7, sub2)
	if len(backlog) == 0 || backlog[0].Kind != "host" {
		t.Fatalf("expected host snapshot in SSE backlog, got %+v", backlog)
	}
}
