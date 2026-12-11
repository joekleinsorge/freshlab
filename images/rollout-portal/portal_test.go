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

func TestParseSteps(t *testing.T) {
	steps := parseSteps(rolloutFixture(t).Spec.Strategy.Canary.Steps)
	if len(steps) != 5 {
		t.Fatalf("got %d steps", len(steps))
	}
	if steps[0].Kind != "setWeight" || *steps[0].Weight != 10 || steps[0].Label != "10%" {
		t.Errorf("step 0 = %+v", steps[0])
	}
	if steps[1].Kind != "pause" || steps[1].Seconds == nil || *steps[1].Seconds != 60 {
		t.Errorf("step 1 = %+v", steps[1])
	}
	if steps[3].Seconds != nil || steps[3].Label != "wait for you" {
		t.Errorf("indefinite pause = %+v", steps[3])
	}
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

func TestBuildRolloutView(t *testing.T) {
	ro := rolloutFixture(t)
	v := buildRolloutView(ro, map[string]string{"old": "1.1.0", "new": "1.2.0"}, nil, nil)
	if !v.InProgress || v.CanaryWeight != 10 || v.StableVersion != "1.1.0" || v.CanaryVersion != "1.2.0" {
		t.Fatalf("view = %+v", v)
	}
	want := time.Date(2026, 12, 10, 10, 1, 0, 0, time.UTC)
	if !v.WaitingOnStep || v.PauseEndsAt == nil || !v.PauseEndsAt.Equal(want) {
		t.Errorf("pause ends %v, want %v", v.PauseEndsAt, want)
	}

	ro.Status.Abort = true
	if v := buildRolloutView(ro, nil, nil, nil); v.CanaryWeight != 0 || !v.Aborted {
		t.Errorf("aborted canary must carry no weight: %+v", v)
	}

	ro.Status.Abort = false
	ro.Status.Canary.Weights = nil
	ro.Status.CurrentStepIndex = int32p(3)
	if v := buildRolloutView(ro, nil, nil, nil); v.CanaryWeight != 50 {
		t.Errorf("weight without traffic routing = %d, want 50", v.CanaryWeight)
	}

	ro.Status.StableRS = "new"
	if v := buildRolloutView(ro, nil, nil, nil); v.InProgress || v.CanaryWeight != 0 || v.CanaryVersion != "" {
		t.Errorf("finished rollout = %+v", v)
	}
}

func TestEventsNewestFirst(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	events := []Event{{Reason: "old", LastTimestamp: &t1}, {Reason: "new", EventTime: &t2}}
	v := buildRolloutView(rolloutFixture(t), nil, nil, events)
	if v.Events[0].Reason != "new" {
		t.Errorf("events not sorted newest first: %+v", v.Events)
	}
}

func TestImageVersion(t *testing.T) {
	tags := map[string]string{"sha256:abc": "1.2.0"}
	cases := map[string]string{
		"ghcr.io/x/demo@sha256:abc":                   "1.2.0",
		"ghcr.io/x/demo:1.0.0@sha256:fff":             "1.0.0",
		"localhost:5000/demo:2.0":                     "2.0",
		"localhost:5000/demo@sha256:0123456789abcdef": "sha256:0123456789ab",
	}
	for in, want := range cases {
		if got := imageVersion(in, tags); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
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
	if p, _ := planAction(ActionSkip, last); !strings.Contains(marshal(p.Status), `"currentStepIndex":5`) {
		t.Errorf("skip past the last step: %s", marshal(p.Status))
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

const stageJSON = `{
  "metadata": {"name": "prod"},
  "spec": {"requestedFreight": [{"sources": {"stages": ["dev"]}}]},
  "status": {
    "autoPromotionEnabled": false,
    "health": {"status": "Healthy"},
    "freightHistory": [
      {"items": {"Warehouse/rollout-demo": {"name": "f2"}}},
      {"items": {"Warehouse/rollout-demo": {"name": "f2"}}},
      {"items": {"Warehouse/rollout-demo": {"name": "f1"}}}
    ],
    "lastPromotion": {"name": "prod.x.f2", "freight": {"name": "f2"}, "status": {"phase": "Succeeded"}}
  }
}`

const freightJSON = `{"items": [
  {"metadata": {"name": "f1", "creationTimestamp": "2026-12-01T00:00:00Z"}, "alias": "old-owl",
   "images": [{"tag": "1.0.0", "digest": "sha256:aaa"}], "status": {"verifiedIn": {"dev": {}, "prod": {}}}},
  {"metadata": {"name": "f3", "creationTimestamp": "2026-12-03T00:00:00Z"}, "alias": "new-newt",
   "images": [{"tag": "1.2.0", "digest": "sha256:ccc"}], "status": {}},
  {"metadata": {"name": "f2", "creationTimestamp": "2026-12-02T00:00:00Z"}, "alias": "mid-mole",
   "images": [{"tag": "1.1.0", "digest": "sha256:bbb"}], "status": {"verifiedIn": {"dev": {}}, "currentlyIn": {"prod": {}}}}
]}`

func TestApplyStage(t *testing.T) {
	var st Stage
	var fl FreightList
	if err := json.Unmarshal([]byte(stageJSON), &st); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(freightJSON), &fl); err != nil {
		t.Fatal(err)
	}
	sortFreightNewestFirst(fl.Items)
	if fl.Items[0].Metadata.Name != "f3" {
		t.Fatalf("freight not newest first: %s", fl.Items[0].Metadata.Name)
	}
	var v StageView
	applyStage(&v, &st, fl.Items)
	if v.Current == nil || v.Current.Version != "1.1.0" {
		t.Errorf("current = %+v", v.Current)
	}
	if v.Previous == nil || v.Previous.Version != "1.0.0" {
		t.Errorf("rollback target must skip repeats of the current Freight: %+v", v.Previous)
	}
	// f3 is not verified in dev, f2 is current: only f1 is promotable to prod.
	if len(v.Promotable) != 1 || v.Promotable[0].Name != "f1" {
		t.Errorf("promotable = %+v", v.Promotable)
	}
	if v.LastPromotion == nil || v.LastPromotion.Version != "1.1.0" || v.Health != "Healthy" {
		t.Errorf("stage = %+v", v)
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

// fakeAPI is just enough of the Kubernetes API for the handlers.
type fakeAPI struct {
	mu       sync.Mutex
	requests []string
	bodies   map[string]string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	key := r.Method + " " + r.URL.Path
	f.requests = append(f.requests, key)
	f.bodies[key] = string(body)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/promotions"):
		var promo Promotion
		_ = json.Unmarshal(body, &promo)
		if promo.Spec.Freight == "f3" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","message":"Freight f3 is not available to Stage prod"}`))
			return
		}
		_, _ = w.Write(body)
	case r.Method != http.MethodGet:
		_, _ = w.Write([]byte(`{}`))
	case strings.HasSuffix(p, "/rollouts/rollout-demo"):
		_, _ = w.Write([]byte(`{"metadata":{"name":"rollout-demo","namespace":"` + strings.Split(p, "/")[5] + `"},
		  "spec":{"strategy":{"canary":{"steps":[{"setWeight":10},{"pause":{}}]}}},
		  "status":{"currentStepIndex":1,"currentPodHash":"new","stableRS":"old","phase":"Paused",
		    "canary":{"weights":{"canary":{"weight":10},"stable":{"weight":90}}}}}`))
	case strings.HasSuffix(p, "/replicasets"):
		_, _ = w.Write([]byte(`{"items":[
		  {"metadata":{"labels":{"rollouts-pod-template-hash":"old"},"ownerReferences":[{"kind":"Rollout","name":"rollout-demo"}]},
		   "spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/x/demo@sha256:bbb"}]}}}},
		  {"metadata":{"labels":{"rollouts-pod-template-hash":"new"},"ownerReferences":[{"kind":"Rollout","name":"rollout-demo"}]},
		   "spec":{"template":{"spec":{"containers":[{"image":"ghcr.io/x/demo@sha256:ccc"}]}}}}]}`))
	case strings.HasSuffix(p, "/events"), strings.HasSuffix(p, "/analysisruns"):
		_, _ = w.Write([]byte(`{"items":[]}`))
	case strings.HasSuffix(p, "/freights"):
		_, _ = w.Write([]byte(freightJSON))
	case strings.Contains(p, "/freights/"):
		_, _ = w.Write([]byte(`{"metadata":{"name":"f1"},"images":[{"tag":"1.0.0"}]}`))
	case strings.Contains(p, "/stages/"):
		_, _ = w.Write([]byte(stageJSON))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func newTestServer(t *testing.T) (*httptest.Server, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{bodies: map[string]string{}}
	kube := httptest.NewServer(api)
	t.Cleanup(kube.Close)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := `{"kargoURL":"https://kargo.example","apps":[{"name":"rollout-demo","project":"kargo-rollout-demo","stages":[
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

func TestAppsEndpoint(t *testing.T) {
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
	if len(out.Apps) != 1 || len(out.Apps[0].Stages) != 2 {
		t.Fatalf("apps = %+v", out.Apps)
	}
	dev := out.Apps[0].Stages[0]
	if len(dev.Errors) != 0 || dev.Rollout == nil {
		t.Fatalf("dev = %+v", dev)
	}
	if dev.Rollout.StableVersion != "1.1.0" || dev.Rollout.CanaryVersion != "1.2.0" || dev.Rollout.CanaryWeight != 10 {
		t.Errorf("versions should come from Freight digests: %+v", dev.Rollout)
	}
	if out.Apps[0].KargoURL != "https://kargo.example/project/kargo-rollout-demo" {
		t.Errorf("kargo url %q", out.Apps[0].KargoURL)
	}
}

func TestRolloutActionEndpoint(t *testing.T) {
	portal, api := newTestServer(t)

	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/dev/rollout/skip", "{}", false); resp.StatusCode != http.StatusForbidden {
		t.Errorf("request without the portal header: %d", resp.StatusCode)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/other/stages/dev/rollout/skip", "{}", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unconfigured app: %d", resp.StatusCode)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/dev/rollout/delete", "{}", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown action: %d", resp.StatusCode)
	}

	resp, out := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/dev/rollout/skip", "{}", true)
	if resp.StatusCode != 200 {
		t.Fatalf("skip: %d %v", resp.StatusCode, out)
	}
	statusKey := "PATCH /apis/argoproj.io/v1alpha1/namespaces/rollout-demo-dev/rollouts/rollout-demo/status"
	if got := api.bodies[statusKey]; got != `{"status":{"currentStepIndex":2,"pauseConditions":null}}` {
		t.Errorf("status patch = %q (requests %v)", got, api.requests)
	}
	if !strings.Contains(api.bodies["POST /api/v1/namespaces/rollout-demo-dev/events"], "anonymous (127.0.0.1) skipped the current step") {
		t.Errorf("no audit event recorded: %v", api.requests)
	}

	if resp, out := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/dev/rollout/retry", "{}", true); resp.StatusCode != http.StatusConflict {
		t.Errorf("retry on a running rollout: %d %v", resp.StatusCode, out)
	}
}

func TestPromoteEndpoint(t *testing.T) {
	portal, api := newTestServer(t)
	resp, out := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/prod/promote", `{"freight":"f1"}`, true)
	if resp.StatusCode != 200 || !strings.Contains(out["message"], "1.0.0") {
		t.Fatalf("promote: %d %v", resp.StatusCode, out)
	}
	var promo Promotion
	_ = json.Unmarshal([]byte(api.bodies["POST /apis/kargo.akuity.io/v1alpha1/namespaces/kargo-rollout-demo/promotions"]), &promo)
	if promo.Spec.Stage != "prod" || promo.Spec.Freight != "f1" || promo.Metadata.Namespace != "kargo-rollout-demo" {
		t.Errorf("promotion = %+v", promo)
	}

	resp, out = postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/prod/promote", `{"freight":"f3"}`, true)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(out["error"], "not available") {
		t.Errorf("Kargo's refusal should reach the page: %d %v", resp.StatusCode, out)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/rollout-demo/stages/prod/promote", `{"freight":"../x"}`, true); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("invalid freight name: %d", resp.StatusCode)
	}
}

func TestConfigValidation(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"empty":   `{"apps":[]}`,
		"unknown": `{"apps":[{"name":"a","project":"p","stages":[{"name":"s","namespace":"n","rollout":"r"}]}],"extra":1}`,
		"badname": `{"apps":[{"name":"A B","project":"p","stages":[{"name":"s","namespace":"n","rollout":"r"}]}]}`,
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := loadConfig(p); err == nil {
			t.Errorf("%s config accepted", name)
		}
	}
}

func TestStaticPage(t *testing.T) {
	portal, _ := newTestServer(t)
	resp, err := http.Get(portal.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Rollout portal") {
		t.Fatalf("index: %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Error("missing CSP")
	}
}
