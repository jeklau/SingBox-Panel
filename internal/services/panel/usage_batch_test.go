package panel

import (
	"context"
	"testing"
	"time"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
)

func TestSubFetchWriterBatchesAndCoalescesUserRollups(t *testing.T) {
	db := testDB(t)
	u := model.User{Email: "alice@example.com", Role: model.RoleUser, Enabled: true, SubToken: "tok-a", ProxyToken: "ptok-a"}
	if err := db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	w := newSubFetchWriter(db)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !w.running.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	t1 := time.Now().UTC().Add(-time.Minute)
	t2 := time.Now().UTC()
	w.record(model.SubscriptionFetch{UserID: u.ID, IP: "1.1.1.1", Client: "Clash", Format: "clash", UserAgent: "clash/1", Status: 200, CreatedAt: t1})
	w.record(model.SubscriptionFetch{UserID: u.ID, IP: "2.2.2.2", Client: "Surge", Format: "surge", UserAgent: "surge/5", Status: 200, CreatedAt: t2})
	w.record(model.SubscriptionFetch{UserID: u.ID, IP: "1.1.1.1", Client: "Clash", Format: "clash", UserAgent: "clash/1", Status: 200, CreatedAt: t1.Add(10 * time.Second)})
	w.flush()
	cancel()
	<-done

	var fetchCount int64
	if err := db.Model(&model.SubscriptionFetch{}).Where("user_id = ?", u.ID).Count(&fetchCount).Error; err != nil {
		t.Fatal(err)
	}
	if fetchCount != 3 {
		t.Fatalf("fetchCount = %d, want 3", fetchCount)
	}
	var refreshed model.User
	if err := db.First(&refreshed, u.ID).Error; err != nil {
		t.Fatal(err)
	}
	if refreshed.SubFetchCount != 3 || refreshed.LastSubIP != "2.2.2.2" || refreshed.LastSubClient != "Surge" {
		t.Fatalf("unexpected user rollup: count=%d ip=%q client=%q", refreshed.SubFetchCount, refreshed.LastSubIP, refreshed.LastSubClient)
	}
}
