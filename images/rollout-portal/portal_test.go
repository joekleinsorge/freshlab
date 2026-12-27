package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func int32p(v int32) *int32 { return &v }

// rolloutFixture is a canary at step 1 (a timed pause after 10%) of a
// five-step plan, the shape Argo Rollouts reports for the rollout demo.
func rolloutFixture(t *testing.T) *Rollout {
	t.Helper()
	var ro Rollout
	raw := `{
	  "metadata": {"name": "rollout-demo", "namespace": "rollout-demo-dev", "uid": "u1"},
	  "spec": {"strategy": {"canary": {"steps": [
	    {"setWeight": 10}, {"pause": {"duration": "60s"}}, {"setWeight": 50}, {"pause": {}}, {"setWeight": 100}
	  ]}}},
	  "status": {
	    "phase": "Paused", "currentStepIndex": 1, "currentPodHash": "new", "stableRS": "old",
	    "replicas": 3, "readyReplicas": 3,
	    "pauseConditions": [{"reason": "CanaryPauseStep", "startTime": "2026-12-10T10:00:00Z"}],
	    "canary": {"weights": {"canary": {"weight": 10, "podTemplateHash": "new"}, "stable": {"weight": 90, "podTemplateHash": "old"}},
	               "currentBackgroundAnalysisRunStatus": {"name": "run-1", "status": "Running"}}
	  }
	}`
	if err := json.Unmarshal([]byte(raw), &ro); err != nil {
		t.Fatal(err)
	}
	return &ro
}

func TestParseRolloutDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{`30`: 30 * time.Second, `"45"`: 45 * time.Second, `"5m"`: 5 * time.Minute, `"1h"`: time.Hour} {
		if got, ok := parseRolloutDuration(json.RawMessage(in)); !ok || got != want {
			t.Errorf("%s: got %v %v, want %v", in, got, ok, want)
		}
	}
	if _, ok := parseRolloutDuration(json.RawMessage(`"soon"`)); ok {
		t.Error("nonsense duration accepted")
	}
}

func TestPlanAction(t *testing.T) {
	marshal := func(v any) string { b, _ := json.Marshal(v); return string(b) }

	ro := rolloutFixture(t)
	p, err := planAction(ActionSkip, ro)
	if err != nil || p.Spec != nil || marshal(p.Status) != `{"status":{"currentStepIndex":2,"pauseConditions":null}}` {
		t.Errorf("skip = %s %s %v", marshal(p.Spec), marshal(p.Status), err)
	}

	p, err = planAction(ActionPause, ro)
	if err != nil || marshal(p.Spec) != `{"spec":{"paused":true}}` || p.Status != nil {
		t.Errorf("pause = %s %v", marshal(p.Spec), err)
	}

	ro.Spec.Paused = true
	ro.Status.PauseConditions = append(ro.Status.PauseConditions, PauseCondition{Reason: "PausedByUser"})
	p, err = planAction(ActionResume, ro)
	if err != nil || marshal(p.Spec) != `{"spec":{"paused":false}}` ||
		!strings.Contains(marshal(p.Status), `"reason":"CanaryPauseStep"`) || strings.Contains(marshal(p.Status), "PausedByUser") {
		t.Errorf("resume must unpause and keep the timed step: %s %s %v", marshal(p.Spec), marshal(p.Status), err)
	}

	p, err = planAction(ActionPromoteFull, ro)
	if err != nil || marshal(p.Status) != `{"status":{"pauseConditions":null,"promoteFull":true}}` || p.Spec == nil {
		t.Errorf("promote-full = %s %s %v", marshal(p.Spec), marshal(p.Status), err)
	}

	p, err = planAction(ActionAbort, ro)
	if err != nil || marshal(p.Status) != `{"status":{"abort":true}}` {
		t.Errorf("abort = %s %v", marshal(p.Status), err)
	}
	ro.Status.Abort = true
	for _, a := range []RolloutAction{ActionAbort, ActionPause, ActionSkip, ActionPromoteFull} {
		if _, err := planAction(a, ro); err == nil {
			t.Errorf("%s allowed on an aborted rollout", a)
		}
	}
	if p, err := planAction(ActionRetry, ro); err != nil || marshal(p.Status) != `{"status":{"abort":false}}` {
		t.Errorf("retry = %s %v", marshal(p.Status), err)
	}

	done := rolloutFixture(t)
	done.Status.StableRS = done.Status.CurrentPodHash
	for _, a := range []RolloutAction{ActionAbort, ActionPause, ActionSkip, ActionPromoteFull, ActionRetry} {
		if _, err := planAction(a, done); err == nil {
			t.Errorf("%s allowed on a finished rollout", a)
		}
	}

	last := rolloutFixture(t)
	last.Status.CurrentStepIndex = int32p(5)
	if _, err := planAction(ActionSkip, last); err == nil {
		t.Error("Next step now was accepted on the last step, where it has nothing to skip to")
	}
}

func TestULID(t *testing.T) {
	a := newULID(time.UnixMilli(1_700_000_000_000))
	b := newULID(time.UnixMilli(1_700_000_000_001))
	if len(a) != 26 || strings.Trim(a, crockford) != "" {
		t.Fatalf("bad ULID %q", a)
	}
	if a[:10] >= b[:10] {
		t.Errorf("ULID time prefix must sort: %s %s", a, b)
	}
	p := newPromotion("proj", "dev", "ABCDEF1234", time.Now())
	if !strings.HasPrefix(p.Metadata.Name, "dev.") || !strings.HasSuffix(p.Metadata.Name, ".abcdef1") || p.Metadata.Name != strings.ToLower(p.Metadata.Name) {
		t.Errorf("promotion name %q", p.Metadata.Name)
	}
}

func TestAuth(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(userFrom(r.Context()).Name)) })
	h := Auth{Mode: "proxy", RequiredGroup: "admins"}.wrap(ok)
	call := func(headers map[string]string, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := call(nil, "/api/apps"); w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous: %d", w.Code)
	}
	if w := call(map[string]string{"X-Forwarded-Email": "a@b", "X-Forwarded-Groups": "users"}, "/"); w.Code != http.StatusForbidden {
		t.Errorf("wrong group: %d", w.Code)
	}
	if w := call(map[string]string{"X-Forwarded-Email": "a@b", "X-Forwarded-Groups": "users, admins"}, "/"); w.Code != 200 || w.Body.String() != "a@b" {
		t.Errorf("admin: %d %s", w.Code, w.Body)
	}
	if w := call(nil, "/healthz"); w.Code != 200 {
		t.Errorf("healthz must not need auth: %d", w.Code)
	}

	open := Auth{Mode: "none"}.wrap(ok)
	r := httptest.NewRequest(http.MethodGet, "/api/apps", nil)
	r.Header.Set("X-Forwarded-For", "192.168.1.50, 10.0.0.1")
	w := httptest.NewRecorder()
	open.ServeHTTP(w, r)
	if w.Code != 200 || w.Body.String() != "anonymous (192.168.1.50)" {
		t.Errorf("no-login mode: %d %q", w.Code, w.Body)
	}
}

// fakeCluster is just enough of the Kubernetes API for the handlers: a prod
// environment on 1.0.0 and a dev environment that has finished 1.1.0, with
// 1.1.0 cleared for prod.
type fakeCluster struct {
	mu       sync.Mutex
	requests []string
	bodies   map[string]string
	refuse   string // freight name whose deploy the pipeline refuses
}

const stageJSON = `{
  "metadata": {"name": "prod"},
  "spec": {"requestedFreight": [{"sources": {"stages": ["dev"]}}]},
  "status": {"lastPromotion": {"name": "prod.x.f1", "freight": {"name": "f1"}, "status": {"phase": "Succeeded"}}}
}`

const freightJSON = `{"items": [
  {"metadata": {"name": "f1", "creationTimestamp": "2026-12-01T00:00:00Z"},
   "images": [{"tag": "1.0.0", "digest": "sha256:aaa"}], "status": {"verifiedIn": {"dev": {}, "prod": {}}}},
  {"metadata": {"name": "f2", "creationTimestamp": "2026-12-02T00:00:00Z"},
   "images": [{"tag": "1.1.0", "digest": "sha256:bbb"}], "status": {"verifiedIn": {"dev": {}}}},
  {"metadata": {"name": "f3", "creationTimestamp": "2026-12-03T00:00:00Z"},
   "images": [{"tag": "1.2.0", "digest": "sha256:ccc"}], "status": {}}
]}`

func (f *fakeCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	key := r.Method + " " + r.URL.Path
	f.requests = append(f.requests, key)
	f.bodies[key] = string(body)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	ns := strings.Split(p, "/")[5]
	prod := ns == "rollout-demo"
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/promotions"):
		var promo Promotion
		_ = json.Unmarshal(body, &promo)
		if promo.Spec.Freight == f.refuse {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"Freight is not available to Stage prod"}`))
			return
		}
		_, _ = w.Write(body)
	case r.Method != http.MethodGet:
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(p, "/rollouts/rollout-demo"):
		hash := "h110"
		if prod {
			hash = "h100"
		}
		_, _ = w.Write([]byte(`{"metadata":{"name":"rollout-demo","namespace":"` + ns + `"},
		  "spec":{"strategy":{"canary":{"steps":[{"setWeight":10},{"pause":{"duration":"60s"}},{"setWeight":100}]}}},
		  "status":{"currentStepIndex":3,"currentPodHash":"` + hash + `","stableRS":"` + hash + `","phase":"Healthy","replicas":2,"readyReplicas":2}}`))
	case strings.HasSuffix(p, "/replicasets"):
		_, _ = w.Write([]byte(`{"items":[
		  {"metadata":{"labels":{"rollouts-pod-template-hash":"h100"},"annotations":{"rollout.argoproj.io/revision":"1"},"ownerReferences":[{"kind":"Rollout","name":"rollout-demo"}]},
		   "spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/x/demo:1.0.0@sha256:aaa"}]}}}},
		  {"metadata":{"labels":{"rollouts-pod-template-hash":"h110"},"annotations":{"rollout.argoproj.io/revision":"2"},"ownerReferences":[{"kind":"Rollout","name":"rollout-demo"}]},
		   "spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/x/demo:1.1.0@sha256:bbb"}]}}}}]}`))
	case strings.HasSuffix(p, "/events"), strings.HasSuffix(p, "/analysisruns"):
		_, _ = w.Write([]byte(`{"items":[]}`))
	case strings.HasSuffix(p, "/freights"):
		_, _ = w.Write([]byte(freightJSON))
	case strings.Contains(p, "/stages/"):
		if strings.HasSuffix(p, "/dev") {
			_, _ = w.Write([]byte(`{"metadata":{"name":"dev"},"spec":{"requestedFreight":[{"sources":{"direct":true}}]},"status":{}}`))
			return
		}
		_, _ = w.Write([]byte(stageJSON))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func newTestServer(t *testing.T) (*httptest.Server, *fakeCluster) {
	t.Helper()
	api := &fakeCluster{bodies: map[string]string{}, refuse: "f3"}
	kube := httptest.NewServer(api)
	t.Cleanup(kube.Close)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"apps":[{"name":"rollout-demo","project":"kargo-rollout-demo","environments":[
	  {"name":"dev","namespace":"rollout-demo-dev","rollout":"rollout-demo"},
	  {"name":"prod","namespace":"rollout-demo","rollout":"rollout-demo"}]}]}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: c, kube: NewProxyKube(kube.URL), log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now}
	portal := httptest.NewServer(Auth{Mode: "none"}.wrap(s.routes()))
	t.Cleanup(portal.Close)
	return portal, api
}

func postJSON(t *testing.T, url, body string, portalHeader bool) (*http.Response, map[string]string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if portalHeader {
		req.Header.Set("X-Rollout-Portal", "1")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// Intent: "Where a version runs comes from live Rollouts", and Promote sits
// between neighbours "when allowed".
func TestAppsEndpointReadsVersionsFromRollouts(t *testing.T) {
	portal, _ := newTestServer(t)
	resp, err := http.Get(portal.URL + "/api/apps")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Apps []AppView `json:"apps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	app := out.Apps[0]
	if len(app.Envs) != 2 || app.Envs[0].Name != "dev" || app.Envs[0].Version != "1.1.0" || app.Envs[1].Version != "1.0.0" {
		t.Fatalf("envs = %+v", app.Envs)
	}
	if len(app.Links) != 1 || app.Links[0].Promote == nil || app.Links[0].Promote.Version != "1.1.0" {
		t.Errorf("Promote must be offered for 1.1.0, cleared in dev: %+v", app.Links)
	}
	if got := app.Envs[1].Pods; got.Total != 2 || got.Ready != 2 {
		t.Errorf("prod pods = %+v", got)
	}
}

func TestRolloutActionEndpoint(t *testing.T) {
	portal, api := newTestServer(t)
	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/dev/rollout/abort", "{}", false); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a write without the portal header must be refused: %d", resp.StatusCode)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/nope/envs/dev/rollout/abort", "{}", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown app: %d", resp.StatusCode)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/dev/rollout/explode", "{}", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown action: %d", resp.StatusCode)
	}
	resp, out := postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/dev/rollout/pause", "{}", true)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(out["error"], "no rollout in progress") {
		t.Errorf("pause on a finished rollout: %d %v", resp.StatusCode, out)
	}
	for _, r := range api.requests {
		if strings.HasPrefix(r, "PATCH") {
			t.Errorf("a refused action must not patch the Rollout: %s", r)
		}
	}
}

// Intent: Promote and Roll back act through the server's own lookup of the
// build, and the pipeline's refusal reaches the page.
func TestDeployEndpoint(t *testing.T) {
	portal, api := newTestServer(t)
	resp, out := postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/prod/deploy", `{"version":"1.1.0"}`, true)
	if resp.StatusCode != 200 || out["message"] != "Deploying 1.1.0 to prod." {
		t.Fatalf("deploy: %d %v", resp.StatusCode, out)
	}
	var promo Promotion
	_ = json.Unmarshal([]byte(api.bodies["POST /apis/kargo.akuity.io/v1alpha1/namespaces/kargo-rollout-demo/promotions"]), &promo)
	if promo.Spec.Stage != "prod" || promo.Spec.Freight != "f2" {
		t.Errorf("promotion = %+v", promo)
	}
	if !strings.Contains(api.bodies["POST /api/v1/namespaces/rollout-demo/events"], "asked to deploy 1.1.0 to prod") {
		t.Errorf("no audit event: %v", api.requests)
	}

	// 1.2.0 is not cleared for prod: the server refuses without asking the pipeline.
	before := len(api.requests)
	resp, out = postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/prod/deploy", `{"version":"1.2.0"}`, true)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(out["error"], "cannot be deployed to prod yet") {
		t.Errorf("uncleared version: %d %v", resp.StatusCode, out)
	}
	for _, r := range api.requests[before:] {
		if strings.HasPrefix(r, "POST") {
			t.Errorf("an uncleared version reached the pipeline: %s", r)
		}
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/envs/prod/deploy", `{"version":"../x"}`, true); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid version: %d", resp.StatusCode)
	}
}

func TestConfigValidation(t *testing.T) {
	dir := t.TempDir()
	env := `"environments":[{"name":"s","namespace":"n","rollout":"r"}]`
	for name, body := range map[string]string{
		"empty":      `{"apps":[]}`,
		"unknown":    `{"apps":[{"name":"a","project":"p",` + env + `}],"extra":1}`,
		"badname":    `{"apps":[{"name":"A B","project":"p",` + env + `}]}`,
		"badformat":  `{"apps":[{"name":"a","project":"p","metrics":{"m":{"label":"M","format":"bytes"}},` + env + `}]}`,
		"badrepo":    `{"apps":[{"name":"a","project":"p","repo":"no-slash",` + env + `}]}`,
		"escapepath": `{"apps":[{"name":"a","project":"p","repo":"o/r","sourcePath":"../x",` + env + `}]}`,
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := loadConfig(p); err == nil {
			t.Errorf("%s config accepted", name)
		}
	}
	good := filepath.Join(dir, "good")
	_ = os.WriteFile(good, []byte(`{"apps":[{"name":"a","project":"p","repo":"o/r","sourcePath":"images/a","image":"ghcr.io/o/a",
	  "metrics":{"m":{"label":"M","format":"percent"}},`+env+`}]}`), 0o600)
	if _, err := loadConfig(good); err != nil {
		t.Errorf("valid config refused: %v", err)
	}
}

// The shipped config must load, so a bad edit fails here and not in the pod.
func TestShippedConfigLoads(t *testing.T) {
	cfg, err := loadConfig("../../platform/rollout-portal/config.json")
	if err != nil {
		t.Fatal(err)
	}
	app := cfg.Apps[0]
	if app.Metrics["success-rate"].Format != "percent" || app.Metrics["p95-latency"].Format != "milliseconds" {
		t.Errorf("metrics = %+v", app.Metrics)
	}
}

// Intent: "No Kargo words" and "no dark-mode block, no theme switch".
func TestStaticPageHasNoPipelineWordsOrThemeSwitch(t *testing.T) {
	portal, _ := newTestServer(t)
	for _, path := range []string{"/", "/app.css", "/app.js", "/band.js"} {
		resp, err := http.Get(portal.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		text := strings.ToLower(string(body))
		for _, word := range []string{"kargo", "warehouse", "freight", "prefers-color-scheme", "color-scheme: dark"} {
			if strings.Contains(text, word) {
				t.Errorf("%s contains %q", path, word)
			}
		}
		if path == "/" && !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Error("missing CSP")
		}
	}
}

func TestFontsAreBundled(t *testing.T) {
	portal, _ := newTestServer(t)
	for _, f := range []string{"SpaceGrotesk-wght.ttf", "JetBrainsMono-wght.ttf", "OFL.txt"} {
		resp, err := http.Get(portal.URL + "/fonts/" + f)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("/fonts/%s: %d", f, resp.StatusCode)
		}
	}
}
