package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-proxy/internal/config"
	"ai-proxy/internal/router"
	"ai-proxy/internal/stats"
	"ai-proxy/internal/version"
	"github.com/gin-gonic/gin"
)

func TestDashboardStatsIncludeConfiguredProviderFormats(t *testing.T) {
	cfg := &config.Config{Providers: []config.Provider{
		{Name: "example-anthropic", ModelID: "same-model", Priority: 1, Format: "openai"},
		{Name: "other", ModelID: "same-model", Priority: 1, Format: "anthropic"},
	}}
	collector := stats.New("")
	engine := router.NewEngine(cfg, "", io.Discard, io.Discard, collector)
	defer engine.CloseIdleConnections()
	collector.Record("req", "example-anthropic", "same-model", 1, true, 200, "", time.Second)
	r := gin.New()
	r.GET("/api/stats", serveStats(collector, engine))
	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest("GET", "/api/stats", nil))
	var snap stats.Snapshot
	if err := json.Unmarshal(res.Body.Bytes(), &snap); res.Code != 200 || err != nil {
		t.Fatalf("stats status %d, decode: %v", res.Code, err)
	}
	if len(snap.Providers) != 2 || snap.Providers[0].Format != "openai" || snap.Providers[0].Success != 1 ||
		snap.Providers[1].Format != "anthropic" || snap.Providers[1].Total != 0 {
		t.Fatalf("missing configured protocol for recorded or unused provider: %+v", snap.Providers)
	}
}

func TestEmbeddedDashboardBuildIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/", serveWeb("web/index.html", "text/html; charset=utf-8"))
	res := httptest.NewRecorder()
	r.ServeHTTP(res, httptest.NewRequest("GET", "/", nil))
	body := res.Body.String()
	asset := dashboardBuildID()
	for _, want := range []string{`content="` + version.Version + `"`, `name="dashboard-assets" content="` + asset + `"`, `/style.css?v=` + asset, `/dashboard-core.js?v=` + asset, `/app.js?v=` + asset, `role="tablist"`, `id="confirmDialog"`} {
		if !strings.Contains(body, want) {
			t.Errorf("embedded dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "__DASHBOARD_") {
		t.Fatal("build placeholders remain")
	}
	if res.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("HTML must revalidate after deployment")
	}
}

func TestEmbeddedDashboardAssets(t *testing.T) {
	for _, name := range []string{"app.js", "dashboard-core.js", "style.css"} {
		t.Run(name, func(t *testing.T) {
			r := gin.New()
			r.GET("/"+name, serveWeb("web/"+name, "text/plain"))
			res := httptest.NewRecorder()
			r.ServeHTTP(res, httptest.NewRequest("GET", "/"+name, nil))
			if res.Code != 200 || res.Body.Len() < 100 {
				t.Fatalf("asset unavailable: %s", name)
			}
		})
	}
}
