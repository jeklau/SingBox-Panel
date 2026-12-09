package panel

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
)

func TestLiveTelemetryOverlayWithoutDatabaseWrites(t *testing.T) {
	db := testDB(t)
	srv := model.Server{
		Name: "node-1", AgentToken: "tok-1", SingboxInstalled: true, SingboxVersion: "1.14.0",
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}
	hub := NewHub(db)
	conn := hub.register(srv.ID, "127.0.0.1", nil)
	defer conn.close()
	hub.onRegister(conn, protocol.RegisterEvt{
		AgentVersion: "1.1.0", SingboxInstalled: true, SingboxVersion: "1.14.0",
	})

	now := time.Now().UTC()
	hub.onHeartbeat(conn, protocol.HeartbeatEvt{
		TS: now.Unix(), Load1: 1.75, MemUsed: 400, MemTotal: 1000, Uptime: 9999,
		SingboxActive: true, SingboxVersion: "1.14.0",
		Traffic: &protocol.TrafficSnapshot{
			AccountingVersion: 2, UploadRate: 12345, DownloadRate: 67890,
			TCPConnections: 12, UDPConnections: 4, SampledAt: now.Unix(),
		},
	})

	// Ephemeral heartbeat metrics must NOT write back to the servers table.
	var stored model.Server
	if err := db.First(&stored, srv.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Load1 != 0 || stored.TrafficUploadRate != 0 || stored.TrafficDownloadRate != 0 {
		t.Fatalf("ephemeral telemetry unexpectedly persisted to DB: %+v", stored)
	}

	// Overlaying in-memory telemetry exposes fresh metrics to API handlers.
	hub.applyServerTelemetry(&stored)
	if stored.Load1 != 1.75 || stored.MemUsed != 400 || stored.MemTotal != 1000 ||
		stored.Uptime != 9999 || !stored.SingboxActive ||
		!stored.TrafficAvailable || stored.TrafficUploadRate != 12345 || stored.TrafficDownloadRate != 67890 ||
		stored.TrafficTCPConnections != 12 || stored.TrafficUDPConnections != 4 {
		t.Fatalf("telemetry overlay missing live metrics: %+v", stored)
	}
}

func TestV2TrafficGroupCommitAndAckAfterCommit(t *testing.T) {
	f := newUserTrafficFixture(t, model.ConfigModeManaged)
	srv2 := model.Server{Name: "node-2", AgentToken: "tok-2", ConfigMode: model.ConfigModeManaged}
	if err := f.db.Create(&srv2).Error; err != nil {
		t.Fatal(err)
	}
	ib2 := model.Inbound{ServerID: srv2.ID, Tag: "vless-2", Type: model.InboundVLESS, ListenPort: 443, Enabled: true}
	if err := f.db.Create(&ib2).Error; err != nil {
		t.Fatal(err)
	}

	writer := newTrafficWriter(f.db)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		writer.run(ctx)
	}()
	// Wait until background loop is running.
	deadline := time.Now().Add(2 * time.Second)
	for !writer.running.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	now := time.Now().UTC().Truncate(time.Minute)
	var acks atomic.Int32
	snap1 := &protocol.TrafficSnapshot{
		AccountingVersion: 2, SampledAt: now.Unix(),
		Report: &protocol.TrafficReport{
			Session: "11111111-2222-4333-8444-555555555551", Sequence: 1,
			Buckets: []protocol.TrafficTimeBucket{{
				Time: now.Unix(), Upload: 500, Download: 1000,
				Ports: []protocol.PortTrafficSnapshot{{Inbound: f.multi.Tag, Upload: 500, Download: 1000}},
				Users: []protocol.UserTrafficSnapshot{{Inbound: f.multi.Tag, User: f.alice.Email, Upload: 500, Download: 1000}},
			}},
		},
	}
	snap1Dup := &protocol.TrafficSnapshot{
		AccountingVersion: 2, SampledAt: now.Unix(),
		Report: &protocol.TrafficReport{
			Session: "11111111-2222-4333-8444-555555555551", Sequence: 1,
			Buckets: []protocol.TrafficTimeBucket{{Time: now.Unix(), Upload: 500, Download: 1000}},
		},
	}
	snap2 := &protocol.TrafficSnapshot{
		AccountingVersion: 2, SampledAt: now.Unix(),
		Report: &protocol.TrafficReport{
			Session: "11111111-2222-4333-8444-555555555552", Sequence: 1,
			Buckets: []protocol.TrafficTimeBucket{{
				Time: now.Unix(), Upload: 700, Download: 2000,
				Ports: []protocol.PortTrafficSnapshot{{Inbound: ib2.Tag, Upload: 700, Download: 2000}},
			}},
		},
	}

	if err := writer.recordV2(f.server.ID, snap1, func() { acks.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if err := writer.recordV2(f.server.ID, snap1Dup, func() { acks.Add(1) }); err != nil {
		t.Fatal(err)
	}
	if err := writer.recordV2(srv2.ID, snap2, func() { acks.Add(1) }); err != nil {
		t.Fatal(err)
	}
	// Force flush and verify all 3 got acked while duplicate was NOT double-counted.
	if err := writer.flush(); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done

	if acks.Load() != 3 {
		t.Fatalf("acks = %d, want 3", acks.Load())
	}
	var got1, got2 model.Server
	if err := f.db.First(&got1, f.server.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.First(&got2, srv2.ID).Error; err != nil {
		t.Fatal(err)
	}
	if got1.TrafficUpload != 500 || got1.TrafficDownload != 1000 {
		t.Fatalf("server1 lifetime traffic = (%d, %d), want (500, 1000)", got1.TrafficUpload, got1.TrafficDownload)
	}
	if got2.TrafficUpload != 700 || got2.TrafficDownload != 2000 {
		t.Fatalf("server2 lifetime traffic = (%d, %d), want (700, 2000)", got2.TrafficUpload, got2.TrafficDownload)
	}
	if usage := userRows(t, f.db)[f.alice.ID]; usage[0] != 500 || usage[1] != 1000 {
		t.Fatalf("alice user traffic = %v, want [500 1000]", usage)
	}
}
