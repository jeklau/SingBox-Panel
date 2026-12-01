package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/hann0w0/singbox-panel/internal/domain/model"
)

func TestBuiltinRuleSetsCatalogAndBatchInstall(t *testing.T) {
	db := testDB(t)
	server := model.Server{Name: "presets", AgentToken: "presets-token"}
	mustCreate(t, db, &server)
	mustCreate(t, db, &model.Outbound{
		ServerID: server.ID, Tag: "proxy-us", Type: "socks",
		Settings: model.JSONText(`{"server":"1.2.3.4","server_port":1080}`),
	})

	app := &App{db: db, orch: NewOrchestrator(db, NewHub(db))}
	router := gin.New()
	router.GET("/servers/:id/rulesets", app.listRuleSets)
	router.POST("/servers/:id/rulesets/presets", app.installBuiltinRuleSets)

	listPath := fmt.Sprintf("/servers/%d/rulesets", server.ID)
	presetsPath := fmt.Sprintf("/servers/%d/rulesets/presets", server.ID)

	// Listing returns the built-in catalog without mutating an empty server.
	res := serveJSONRequest(t, router, http.MethodGet, listPath, "")
	if res.Code != http.StatusOK {
		t.Fatalf("list rulesets: %d %s", res.Code, res.Body)
	}
	var catalog struct {
		RuleSets []model.RuleSet        `json:"rulesets"`
		Builtins []BuiltinRuleSetPreset `json:"builtins"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.RuleSets) != 0 {
		t.Fatalf("expected 0 installed rulesets initially, got %d", len(catalog.RuleSets))
	}
	groups := map[string]bool{}
	for _, b := range catalog.Builtins {
		groups[b.Group] = true
	}
	for _, want := range []string{"category-ai-!cn", "telegram", "google", "apple"} {
		if !groups[want] {
			t.Fatalf("built-in catalog missing group %q: %+v", want, catalog.Builtins)
		}
	}

	// Reject unknown preset tags and nonexistent download detours.
	if bad := serveJSONRequest(t, router, http.MethodPost, presetsPath, `{"tags":["does-not-exist"]}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown preset tag, got %d %s", bad.Code, bad.Body)
	}
	if bad := serveJSONRequest(t, router, http.MethodPost, presetsPath, `{"download_detour":"missing"}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown download detour, got %d %s", bad.Code, bad.Body)
	}

	// Install one preset with an explicit detour first.
	res = serveJSONRequest(t, router, http.MethodPost, presetsPath,
		`{"tags":["geosite-category-ai-!cn"],"download_detour":"proxy-us"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("install single preset: %d %s", res.Code, res.Body)
	}

	// Install all remaining built-in presets with direct download; existing row stays untouched.
	res = serveJSONRequest(t, router, http.MethodPost, presetsPath, `{"download_detour":"direct"}`)
	if res.Code != http.StatusOK {
		t.Fatalf("install all presets: %d %s", res.Code, res.Body)
	}
	var allRows []model.RuleSet
	if err := db.Where("server_id = ?", server.ID).Order("id").Find(&allRows).Error; err != nil {
		t.Fatal(err)
	}
	if len(allRows) != len(builtinRuleSetPresets) {
		t.Fatalf("installed %d presets, want %d", len(allRows), len(builtinRuleSetPresets))
	}
	for _, row := range allRows {
		if row.Tag == "geosite-category-ai-!cn" && row.DownloadDetour != "proxy-us" {
			t.Fatalf("existing preset detour overwritten: got %q, want proxy-us", row.DownloadDetour)
		}
		if row.Tag != "geosite-category-ai-!cn" && row.DownloadDetour != "direct" {
			t.Fatalf("new preset %s detour = %q, want direct", row.Tag, row.DownloadDetour)
		}
	}

	// Repeating batch install is a no-op returning applied with 0 created rows.
	res = serveJSONRequest(t, router, http.MethodPost, presetsPath, `{}`)
	if res.Code != http.StatusOK {
		t.Fatalf("idempotent preset install: %d %s", res.Code, res.Body)
	}
	var repeat struct {
		RuleSets   []model.RuleSet  `json:"rulesets"`
		ApplyState ConfigApplyState `json:"apply_state"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &repeat); err != nil {
		t.Fatal(err)
	}
	if len(repeat.RuleSets) != 0 || repeat.ApplyState != ConfigApplied {
		t.Fatalf("idempotent response = %+v", repeat)
	}
}

func TestRouteRuleAutoMaterializesBuiltinRuleSetsWithMultipleInbounds(t *testing.T) {
	db := testDB(t)
	server := model.Server{Name: "multi-inbound", AgentToken: "multi-inbound-token"}
	mustCreate(t, db, &server)
	for i, tag := range []string{"ss-in", "vless-in", "hy2-in"} {
		mustCreate(t, db, &model.Inbound{
			ServerID: server.ID, Tag: tag, Type: model.InboundSocks,
			ListenPort: 1080 + i, Enabled: true,
			Settings: model.JSONText(`{"username":"u","password":"p"}`),
		})
	}
	mustCreate(t, db, &model.Outbound{
		ServerID: server.ID, Tag: "us-land", Type: "socks",
		Settings: model.JSONText(`{"server":"1.2.3.4","server_port":1080}`),
	})

	app := &App{db: db, orch: NewOrchestrator(db, NewHub(db))}
	router := gin.New()
	router.POST("/servers/:id/rules", app.createRule)
	router.PUT("/servers/:id/rules/:ruleID", app.updateRule)

	rulesPath := fmt.Sprintf("/servers/%d/rules", server.ID)

	// Unknown non-builtin rule-sets are still rejected.
	if bad := serveJSONRequest(t, router, http.MethodPost, rulesPath,
		`{"outbound":"us-land","match":{"action":"route","inbound":["ss-in","vless-in"],"rule_set":["nonexistent-set"]}}`); bad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown rule_set, got %d %s", bad.Code, bad.Body)
	}

	// Creating a rule with multiple inbound tags + built-in rule-sets auto-creates the built-in rows.
	res := serveJSONRequest(t, router, http.MethodPost, rulesPath,
		`{"outbound":"us-land","match":{"action":"route","inbound":["ss-in","vless-in","hy2-in"],"rule_set":["geosite-category-ai-!cn","geosite-telegram","geoip-telegram"]}}`)
	if res.Code != http.StatusOK {
		t.Fatalf("create rule with built-in rule-sets: %d %s", res.Code, res.Body)
	}
	var created struct {
		Rule model.RouteRule `json:"rule"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// Updating the rule to also reference geosite-google and geosite-apple materializes them too.
	res = serveJSONRequest(t, router, http.MethodPut, fmt.Sprintf("%s/%d", rulesPath, created.Rule.ID),
		`{"outbound":"us-land","match":{"action":"route","inbound":["ss-in","vless-in","hy2-in"],"rule_set":["geosite-category-ai-!cn","geosite-telegram","geoip-telegram","geosite-google","geosite-apple"]}}`)
	if res.Code != http.StatusOK {
		t.Fatalf("update rule with built-in rule-sets: %d %s", res.Code, res.Body)
	}

	raw, err := app.orch.BuildServerConfig(&server)
	if err != nil {
		t.Fatalf("BuildServerConfig failed: %v", err)
	}
	var cfg struct {
		HTTPClients []map[string]any `json:"http_clients"`
		Route       struct {
			Rules             []map[string]any `json:"rules"`
			RuleSet           []map[string]any `json:"rule_set"`
			DefaultHTTPClient string           `json:"default_http_client"`
		} `json:"route"`
		Experimental struct {
			CacheFile struct {
				Enabled bool `json:"enabled"`
			} `json:"cache_file"`
		} `json:"experimental"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Route.RuleSet) != 5 {
		t.Fatalf("rendered %d rule_sets, want 5:\n%s", len(cfg.Route.RuleSet), raw)
	}
	if len(cfg.HTTPClients) == 0 || cfg.Route.DefaultHTTPClient == "" {
		t.Fatalf("remote rule-sets missing http_clients:\n%s", raw)
	}
	if !cfg.Experimental.CacheFile.Enabled {
		t.Fatalf("remote rule-sets missing experimental.cache_file:\n%s", raw)
	}
	if !strings.Contains(string(raw), `"geosite-category-ai-!cn"`) || !strings.Contains(string(raw), `"hy2-in"`) {
		t.Fatalf("rendered config missing expected rule-set or inbound tags:\n%s", raw)
	}
}
