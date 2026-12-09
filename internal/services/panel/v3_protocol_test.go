package panel

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hann0w0/singbox-panel/internal/config"
	"github.com/hann0w0/singbox-panel/internal/domain/model"
	"github.com/hann0w0/singbox-panel/internal/domain/protocol"
	"github.com/hann0w0/singbox-panel/internal/domain/singbox"
)

func TestV3ConfigHashSkipsRedundantApplyConfig(t *testing.T) {
	db := testDB(t)
	cfg := config.Default()
	cfg.Environment = "development"
	cfg.JWTSecret = testLiveJWTSecret
	app := NewApp(cfg, db)
	t.Cleanup(func() { app.closeReadDB() })

	srv := model.Server{
		Name:              "v3-node",
		Address:           "1.2.3.4",
		AgentToken:        "tok-v3-1",
		ConfigInitialized: true,
		SingboxInstalled:  true,
		SingboxVersion:    "1.14.0",
	}
	if err := db.Create(&srv).Error; err != nil {
		t.Fatal(err)
	}
	stJSON, _ := json.Marshal(singbox.InboundSettings{MultiUser: true})
	ib := model.Inbound{ServerID: srv.ID, Tag: "vless-1", Type: model.InboundVLESS, ListenPort: 443, Enabled: true, Settings: model.JSONText(stJSON)}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	user := model.User{Email: "v3@example.com", Role: model.RoleUser, Enabled: true, SubToken: "v3s", ProxyToken: "v3p", ServerIDs: []uint{srv.ID}, InboundIDs: []uint{ib.ID}}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}

	raw, err := app.orch.BuildServerConfig(&srv)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256Hex(raw)

	ac := app.hub.register(srv.ID, "127.0.0.1", nil)
	app.hub.AfterRegister = nil // drive PushConfig explicitly in this test
	app.hub.onRegister(ac, protocol.RegisterEvt{
		AgentVersion:     "1.2.0",
		SingboxInstalled: true,
		SingboxVersion:   "1.14.0",
		ConfigSHA256:     hash,
		Capabilities:     []string{"config_hash", "live_on_demand"},
	})

	// Expect the initial live_metrics(enable=false) directive on register.
	select {
	case env := <-ac.send:
		if env.Type != protocol.CmdLiveMetrics {
			t.Fatalf("expected CmdLiveMetrics on register, got %s", env.Type)
		}
		var cmd protocol.LiveMetricsCmd
		if err := env.Decode(&cmd); err != nil || cmd.Enable {
			t.Fatalf("unexpected live_metrics payload: %+v err=%v", cmd, err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial CmdLiveMetrics")
	}

	// PushConfig must skip CmdApplyConfig because the agent already has the exact config hash.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.orch.PushConfig(ctx, srv.ID); err != nil {
		t.Fatalf("PushConfig with matching hash failed: %v", err)
	}
	select {
	case env := <-ac.send:
		t.Fatalf("expected no command when config hash matches, got %s", env.Type)
	default:
	}

	// Subscribing to liveHub must push CmdLiveMetrics(enable=true), unsubscribing enable=false.
	sub, _ := app.hub.live.subscribe(srv.ID)
	select {
	case env := <-ac.send:
		var cmd protocol.LiveMetricsCmd
		if env.Type != protocol.CmdLiveMetrics || env.Decode(&cmd) != nil || !cmd.Enable {
			t.Fatalf("expected CmdLiveMetrics(enable=true), got type=%s cmd=%+v", env.Type, cmd)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for CmdLiveMetrics(enable=true)")
	}
	app.hub.live.unsubscribe(srv.ID, sub)
	select {
	case env := <-ac.send:
		var cmd protocol.LiveMetricsCmd
		if env.Type != protocol.CmdLiveMetrics || env.Decode(&cmd) != nil || cmd.Enable {
			t.Fatalf("expected CmdLiveMetrics(enable=false), got type=%s cmd=%+v", env.Type, cmd)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for CmdLiveMetrics(enable=false)")
	}
}
