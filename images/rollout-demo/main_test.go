package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, cfg Config, roll float64, path string) (*httptest.ResponseRecorder, *Metrics) {
	t.Helper()
	m := NewMetrics(cfg.Version)
	h := newHandler(cfg, m, func() float64 { return roll })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec, m
}

func TestInfoReportsVersion(t *testing.T) {
	cfg := Config{Version: "1.2.3", Color: "red", Stage: "dev", Pod: "p1"}
	rec, _ := serve(t, cfg, 0.5, "/api/info")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got Info
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Version != "1.2.3" || got.Color != "red" || got.Stage != "dev" || got.Pod != "p1" {
		t.Fatalf("unexpected body %+v", got)
	}
}

func TestInjectedErrors(t *testing.T) {
	cfg := Config{Version: "1.2.3", ErrorRate: 0.3}
	if rec, _ := serve(t, cfg, 0.29, "/api/info"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("roll below rate: status = %d, want 500", rec.Code)
	}
	if rec, _ := serve(t, cfg, 0.3, "/api/info"); rec.Code != http.StatusOK {
		t.Fatalf("roll at rate: status = %d, want 200", rec.Code)
	}
}

func TestInjectedLatency(t *testing.T) {
	cfg := Config{Version: "1", Latency: 30 * time.Millisecond}
	start := time.Now()
	serve(t, cfg, 1, "/api/info")
	if d := time.Since(start); d < 30*time.Millisecond {
		t.Fatalf("request took %s, want at least 30ms", d)
	}
}

func TestMetricsCountOnlyTrackedPaths(t *testing.T) {
	cfg := Config{Version: "1.2.3", ErrorRate: 1}
	m := NewMetrics(cfg.Version)
	h := newHandler(cfg, m, func() float64 { return 0 })
	for _, p := range []string{"/api/info", "/api/info", "/healthz", "/metrics"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rec.Body.String()

	for _, want := range []string{
		`demo_build_info{version="1.2.3"} 1`,
		`demo_http_requests_total{path="/api/info",code="500",version="1.2.3"} 2`,
		`demo_http_request_duration_seconds_count{path="/api/info",version="1.2.3"} 2`,
		`demo_http_request_duration_seconds_bucket{path="/api/info",version="1.2.3",le="+Inf"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "/healthz") || strings.Contains(body, `path="/metrics"`) {
		t.Errorf("probe or scrape paths were instrumented:\n%s", body)
	}
}

func TestColorIsStablePerVersion(t *testing.T) {
	if colorFor("1.0.0") != colorFor("1.0.0") {
		t.Fatal("colour must be deterministic")
	}
	if colorFor("1.0.0") == colorFor("1.1.0") {
		t.Fatal("adjacent versions should differ in colour")
	}
}

func TestLoadConfigRejectsBadFaults(t *testing.T) {
	t.Setenv("ERROR_RATE", "1.5")
	if _, err := loadConfig(); err == nil {
		t.Fatal("ERROR_RATE above 1 must be rejected")
	}
	t.Setenv("ERROR_RATE", "0")
	t.Setenv("LATENCY_MS", "-1")
	if _, err := loadConfig(); err == nil {
		t.Fatal("negative LATENCY_MS must be rejected")
	}
}

func TestInfoCarriesBuildNote(t *testing.T) {
	cfg := Config{Version: "1.1.0", Note: "Orange is the new default", Color: "c"}
	rec, _ := serve(t, cfg, 0.5, "/api/info")
	var got Info
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Note != "Orange is the new default" {
		t.Fatalf("note = %q", got.Note)
	}
}

// The captain expects 1.0.0 blue and 1.1.0 orange; a change to colorFor would
// quietly recolour releases already shown to them.
func TestColorForKnownReleases(t *testing.T) {
	for v, want := range map[string]string{"1.0.0": "hsl(244 70% 50%)", "1.1.0": "hsl(35 70% 50%)", "1.2.0": "hsl(346 70% 50%)"} {
		if got := colorFor(v); got != want {
			t.Errorf("colorFor(%s) = %s, want %s", v, got, want)
		}
	}
}

func TestLoadConfigBuildOverrides(t *testing.T) {
	oldColor, oldLayout := defaultColor, defaultLayout
	t.Cleanup(func() { defaultColor, defaultLayout = oldColor, oldLayout })

	defaultColor, defaultLayout = "", "centered"
	cfg, err := loadConfig()
	if err != nil || cfg.Color != colorFor(cfg.Version) {
		t.Fatalf("empty COLOR build arg must keep the version's colour, got %q (%v)", cfg.Color, err)
	}

	defaultColor, defaultLayout = "hsl(145 60% 38%)", "split"
	cfg, err = loadConfig()
	if err != nil || cfg.Color != "hsl(145 60% 38%)" || cfg.Layout != "split" {
		t.Fatalf("build overrides lost: %+v %v", cfg, err)
	}

	defaultLayout = "sideways"
	if _, err := loadConfig(); err == nil {
		t.Fatal("an unknown layout must be refused at start")
	}
}
