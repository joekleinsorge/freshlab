package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateway-counters.txt is istio_requests_total as one Istio gateway pod served
// it for the rollout demo: 326 requests to the canary Service and 282,251 to
// stable in rollout-demo (prod), 265,839 to stable in rollout-demo-dev plus one
// request that no pod answered (code 0), and a dashboard's two series. access-log.txt is four lines of the same gateway's
// access log, read from Loki.
func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Intent: "every 2 s the portal reads each Istio gateway pod's
// :15020/stats/prometheus" and counts requests per Service.
func TestGatewayCountersAreSummedPerServiceAndFailuresAreFiveHundreds(t *testing.T) {
	text := readFixture(t, "gateway-counters.txt")
	// The captured series are all successes; make one 503 the way the
	// gateway answers when no pod is ready.
	text += strings.Replace(strings.Split(strings.TrimSpace(text), "\n")[2], `response_code="200"`, `response_code="503"`, 1) + "\n"
	got, err := parseRequestCounters(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	canary := serviceKey{"rollout-demo", "rollout-demo-canary"}
	if v := got[seriesKey{canary, false}]; v != 326 {
		t.Errorf("canary successes = %v, want 326", v)
	}
	if v := got[seriesKey{canary, true}]; v != 326 {
		t.Errorf("canary failures = %v, want the 503 series's 326", v)
	}
	if v := got[seriesKey{serviceKey{"rollout-demo", "rollout-demo-stable"}, false}]; v != 282251 {
		t.Errorf("prod stable = %v, want 282251", v)
	}
	// Code 0 is a client that hung up: neither a success nor the app's failure.
	dev := serviceKey{"rollout-demo-dev", "rollout-demo-stable"}
	if ok, bad := got[seriesKey{dev, false}], got[seriesKey{dev, true}]; ok != 265839 || bad != 0 {
		t.Errorf("dev stable = %v ok and %v failed, want 265839 and 0", ok, bad)
	}
}

func TestLabelParserKeepsEscapedQuotes(t *testing.T) {
	got := parseLabels(`a="x",b="say \"hi\"",c=""`)
	if got["a"] != "x" || got["b"] != `say "hi"` || got["c"] != "" {
		t.Errorf("labels = %q", got)
	}
}

// fakeGatewayCluster serves the pod list and one gateway pod's metrics, whose
// counters the test moves between samples.
type fakeGatewayCluster struct {
	mu       sync.Mutex
	canary   int
	stable   int
	failed   int
	podIP    string
	kube     *httptest.Server
	metrics  *httptest.Server
	hitsPath []string
}

func newFakeGatewayCluster(t *testing.T) *fakeGatewayCluster {
	t.Helper()
	f := &fakeGatewayCluster{podIP: "127.0.0.1"}
	line := func(svc, code string, n int) string {
		return fmt.Sprintf(`istio_requests_total{reporter="source",destination_service_name=%q,destination_service_namespace="rollout-demo-dev",response_code=%q} %d`+"\n", svc, code, n)
	}
	f.metrics = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hitsPath = append(f.hitsPath, r.URL.RequestURI())
		_, _ = io.WriteString(w, line("rollout-demo-stable", "200", f.stable)+line("rollout-demo-canary", "200", f.canary-f.failed)+line("rollout-demo-canary", "503", f.failed))
	}))
	f.kube = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/istio-system/pods") {
			w.WriteHeader(404)
			return
		}
		_, _ = fmt.Fprintf(w, `{"items":[{"metadata":{"name":"gw-1"},"status":{"phase":"Running","podIP":%q}},{"metadata":{"name":"gw-pending"},"status":{"phase":"Pending"}}]}`, f.podIP)
	}))
	t.Cleanup(f.kube.Close)
	t.Cleanup(f.metrics.Close)
	return f
}

func (f *fakeGatewayCluster) gateway(t *testing.T, clock *time.Time) *Gateway {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(f.metrics.URL, "http://"))
	g := NewGateway(NewProxyKube(f.kube.URL), "istio-system", "gateway.networking.k8s.io/gateway-name=freshlab")
	g.port = port
	g.now = func() time.Time { return *clock }
	return g
}

// Intent: the band's numbers are the last few seconds of gateway counters:
// requests per second, the share each side took, and how many failed.
func TestGatewayReadingsAreRatesOverTheLastTenSeconds(t *testing.T) {
	f := newFakeGatewayCluster(t)
	clock := time.Date(2026, 12, 26, 20, 12, 40, 0, time.UTC)
	g := f.gateway(t, &clock)
	ctx := context.Background()

	f.stable, f.canary = 1000, 100
	g.Sample(ctx) // first read only sets the baseline
	if _, warm := g.Window(10 * time.Second); warm {
		t.Fatal("one read cannot give a rate")
	}
	// Five seconds later: 20 req/s stable, 10 req/s canary of which 3 failed.
	for i := 0; i < 3; i++ {
		clock = clock.Add(2 * time.Second)
		f.stable += 40
		f.canary += 20
		f.failed += 6
		g.Sample(ctx)
	}
	got, warm := g.Window(10 * time.Second)
	if !warm {
		t.Fatal("three samples should be warm")
	}
	stable, canary := got[serviceKey{"rollout-demo-dev", "rollout-demo-stable"}], got[serviceKey{"rollout-demo-dev", "rollout-demo-canary"}]
	if stable.Rate != 20 || canary.Rate != 10 || canary.Failed != 3 || stable.Failed != 0 {
		t.Errorf("stable %+v canary %+v, want 20 and 10 req/s with 3 failed", stable, canary)
	}
	if strings.Contains(strings.Join(f.hitsPath, " "), "^") || !strings.Contains(f.hitsPath[0], "filter=istio_requests_total") {
		t.Errorf("the gateway read asked %v; the filter must be unanchored", f.hitsPath)
	}

	// A restarted gateway pod starts its counters again from zero.
	clock = clock.Add(2 * time.Second)
	f.stable, f.canary, f.failed = 10, 0, 0
	g.Sample(ctx)
	got, _ = g.Window(time.Second)
	if r := got[serviceKey{"rollout-demo-dev", "rollout-demo-stable"}].Rate; r != 5 {
		t.Errorf("after a counter reset the stable rate = %v, want 5 (10 requests in 2 s)", r)
	}
}

// Intent: reading ten megabytes of gateway metrics every 2 s for nobody
// would be wasted work, so the reader sleeps until a page asks.
func TestGatewayReadsOnlyWhileSomeoneIsWatching(t *testing.T) {
	f := newFakeGatewayCluster(t)
	clock := time.Date(2026, 12, 26, 20, 12, 40, 0, time.UTC)
	g := f.gateway(t, &clock)
	g.every = 5 * time.Millisecond
	var ticks atomic.Int32
	g.now = func() time.Time {
		ticks.Add(1)
		return clock
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Run(ctx)
	waitFor := func(ready func() bool) bool {
		deadline := time.Now().Add(2 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				return false
			}
			runtime.Gosched()
		}
		return true
	}
	if !waitFor(func() bool { return ticks.Load() >= 3 }) {
		t.Fatal("gateway timer did not tick")
	}
	f.mu.Lock()
	idle := len(f.hitsPath)
	f.mu.Unlock()
	if idle != 0 {
		t.Fatalf("read the gateway %d times with nobody watching", idle)
	}
	g.Touch()
	if !waitFor(func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.hitsPath) > 0
	}) {
		t.Error("never read the gateway while watched")
	}
}

// Intent: "Recent requests from the gateway's access log in Loki (time,
// method, path, status, duration, version)".
func TestAccessLogLinesBecomeRequests(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(readFixture(t, "access-log.txt")), "\n")
	row, ns, ok := parseAccessLine(lines[0])
	if !ok {
		t.Fatalf("did not parse %q", lines[0])
	}
	want := RequestLine{Time: time.Date(2026, 12, 27, 2, 5, 39, 460000000, time.UTC), Method: "GET", Path: "/api/info", Status: 200, DurationMS: 0, Service: "rollout-demo-stable"}
	if row != want || ns != "rollout-demo-dev" {
		t.Errorf("got %+v in %s, want %+v in rollout-demo-dev", row, ns, want)
	}
	if _, _, ok := parseAccessLine(`[2026-12-27T02:05:39.460Z] "GET / HTTP/2" 200 - direct_response - "-" 0 0 1 - "-" "x" "y" "z" "-" - - 10.0.0.1:1 10.0.0.2:2 10.0.0.3:3 - -`); ok {
		t.Error("a request that reached no Service must not be listed")
	}
}

// fakeObservability answers the Loki and Prometheus calls the band makes, in
// the shapes those APIs return.
func fakeObservability(t *testing.T, lokiBody string) (*Prometheus, *Loki) {
	t.Helper()
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/query":
			if !strings.Contains(r.URL.Query().Get("query"), "histogram_quantile(0.95") {
				t.Errorf("latency query = %s", r.URL.Query().Get("query"))
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[
			  {"metric":{"destination_service_name":"rollout-demo-stable"},"value":[1798336769,"4.75"]},
			  {"metric":{"destination_service_name":"rollout-demo-canary"},"value":[1798336769,"NaN"]}]}}`)
		case "/api/v1/query_range":
			// Canary 0 → 1.23 → 3.3 req/s of 13 in total, from the 8:10 PM rollback's counters.
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[
			  {"metric":{"destination_service_name":"rollout-demo-stable"},"values":[[1798336800,"13.0"],[1798336815,"11.7"],[1798336830,"9.7"]]},
			  {"metric":{"destination_service_name":"rollout-demo-canary"},"values":[[1798336815,"1.23"],[1798336830,"3.3"]]}]}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	loki := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("query"), `rollout-demo-stable|rollout-demo-canary`) || r.URL.Query().Get("direction") != "backward" {
			t.Errorf("loki query = %v", r.URL.Query())
		}
		_, _ = io.WriteString(w, lokiBody)
	}))
	t.Cleanup(prom.Close)
	t.Cleanup(loki.Close)
	return NewPrometheus(prom.URL), NewLoki(loki.URL)
}

func lokiResult(t *testing.T) string {
	lines := strings.Split(strings.TrimSpace(readFixture(t, "access-log.txt")), "\n")
	values := make([][2]string, len(lines))
	for i, l := range lines {
		values[i] = [2]string{fmt.Sprint(i), l}
	}
	b, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "streams", "result": []any{map[string]any{"stream": map[string]string{}, "values": values}}}})
	return string(b)
}

func TestPrometheusGivesLatencyAndTheCanarysShare(t *testing.T) {
	prom, _ := fakeObservability(t, "{}")
	ctx := context.Background()
	p95, err := prom.P95(ctx, "rollout-demo-dev", "rollout-demo-stable", "rollout-demo-canary")
	if err != nil {
		t.Fatal(err)
	}
	if p95["rollout-demo-stable"] != 4.75 {
		t.Errorf("stable p95 = %v", p95)
	}
	if _, ok := p95["rollout-demo-canary"]; ok {
		t.Error("NaN is not a reading: a side with no requests has no p95")
	}
	pts, err := prom.Share(ctx, "rollout-demo-dev", "rollout-demo-stable", "rollout-demo-canary", time.Unix(1798336800, 0), time.Unix(1798336830, 0), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 1.23 of 12.93, then 3.3 of 13.0; the first point has no canary reading, so its share is 0.
	if len(pts) != 3 || pts[0].Share != 0 || pts[1].Share < 0.0951 || pts[1].Share > 0.0952 || pts[2].Share < 0.2538 || pts[2].Share > 0.2539 || pts[2].T != 1798336830000 {
		t.Errorf("share = %+v", pts)
	}
}

// rolloutWithServices is the rollout demo's canary at 25% (step 2 of 5), as
// Argo Rollouts reports it through the Gateway API plugin.
const rolloutWithServices = `{
  "metadata": {"name": "rollout-demo", "namespace": "rollout-demo-dev"},
  "spec": {"strategy": {"canary": {"stableService": "rollout-demo-stable", "canaryService": "rollout-demo-canary", "steps": [{"setWeight": 10}, {"pause": {"duration": "60s"}}]}}},
  "status": {"phase": "Progressing", "currentStepIndex": 1, "currentPodHash": "new", "stableRS": "old"}
}`

// Intent: the traffic read gives each side's share, req/s, success and p95,
// plus history, the checks, and recent requests for an environment that shows
// the band; an idle environment gets its rate only.
func TestTrafficEndpointGivesNumbersAndTheBandsDetail(t *testing.T) {
	f := newFakeGatewayCluster(t)
	clock := time.Date(2026, 12, 26, 20, 12, 40, 0, time.UTC)
	g := f.gateway(t, &clock)
	ctx := context.Background()
	f.stable, f.canary = 1000, 100
	g.Sample(ctx)
	for i := 0; i < 3; i++ {
		clock = clock.Add(2 * time.Second)
		f.stable += 30
		f.canary += 10
		f.failed += 1
		g.Sample(ctx)
	}
	prom, loki := fakeObservability(t, lokiResult(t))

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rollouts/rollout-demo"):
			_, _ = io.WriteString(w, rolloutWithServices)
		case strings.HasSuffix(r.URL.Path, "/analysisruns"):
			_, _ = io.WriteString(w, `{"items":[{"metadata":{"name":"run-1","creationTimestamp":"2026-12-26T20:11:00Z","labels":{"rollouts-pod-template-hash":"new"}},
			  "status":{"phase":"Running","metricResults":[
			    {"name":"success-rate","phase":"Successful","measurements":[{"phase":"Successful","finishedAt":"2026-12-26T20:12:00Z"},{"phase":"Failed","finishedAt":"2026-12-26T20:12:30Z"}]}]}}]}`)
		case strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = io.WriteString(w, `{"items":[
			  {"reason":"RolloutStepCompleted","message":"Rollout step 1/5 completed (setWeight: 10)","lastTimestamp":"2026-12-26T20:11:05Z"},
			  {"reason":"RolloutStepCompleted","message":"Rollout step 3/5 completed (setWeight: 25)","lastTimestamp":"2026-12-26T20:12:05Z"}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer api.Close()

	cfg := &Config{Apps: []AppConfig{{Name: "rollout-demo", Project: "p", Environments: []EnvConfig{
		{Name: "dev", Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}}}}}
	s := &Server{cfg: cfg, kube: NewProxyKube(api.URL), log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, traffic: NewTraffic(g, prom, loki)}
	portal := httptest.NewServer(s.routes())
	defer portal.Close()

	read := func(query string) TrafficResponse {
		resp, err := http.Get(portal.URL + "/api/apps/rollout-demo/traffic" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out TrafficResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	idle := read("")
	e := idle.Envs[0]
	if !idle.Enabled || !idle.Warm || e.Total != 20 || e.Detail != nil {
		t.Fatalf("idle read = %+v", e)
	}

	full := read("?detail=dev").Envs[0]
	if full.Stable.Rate != 15 || full.Canary.Rate != 5 || full.Stable.Share != 0.75 || full.Canary.Share != 0.25 {
		t.Errorf("sides = %+v %+v, want 15 and 5 req/s at 75%% and 25%%", full.Stable, full.Canary)
	}
	if full.Canary.Success == nil || *full.Canary.Success < 0.8999 || *full.Canary.Success > 0.9001 || full.Stable.Success == nil || *full.Stable.Success != 1 {
		t.Errorf("success = %v %v, want 90%% on the canary (1 of every 10 failed) and 100%% on stable", full.Canary.Success, full.Stable.Success)
	}
	if full.Stable.P95MS == nil || *full.Stable.P95MS != 4.75 || full.Canary.P95MS != nil {
		t.Errorf("p95 = %v %v", full.Stable.P95MS, full.Canary.P95MS)
	}
	d := full.Detail
	if len(d.History) != 3 || len(d.Recent) != 4 || d.Recent[0].Role != "stable" || d.Recent[0].Path != "/api/info" {
		t.Errorf("detail = %+v", d)
	}
	if len(d.Checks) != 2 || !d.Checks[0].Pass || d.Checks[1].Pass {
		t.Errorf("checks = %+v, want one pass then one fail", d.Checks)
	}
	if len(d.Set) != 2 || d.Set[0].Share != 0.1 || d.Set[1].Share != 0.25 {
		t.Errorf("set weights = %+v, want 10%% then 25%%", d.Set)
	}
	if want := time.Date(2026, 12, 26, 20, 10, 0, 0, time.UTC).UnixMilli(); d.From != want {
		t.Errorf("chart starts at %d, want a minute before the analysis began (%d)", d.From, want)
	}

	if resp, err := http.Get(portal.URL + "/api/apps/nothing/traffic"); err != nil || resp.StatusCode != 404 {
		t.Errorf("unknown app: %v %v", resp, err)
	}
}

// Intent: "A Live traffic band sits under the line while a canary runs and for
// 10 minutes after".
func TestBandShowsWhileACanaryRunsAndForTenMinutesAfter(t *testing.T) {
	end := time.Date(2026, 12, 26, 20, 15, 2, 0, time.UTC)
	finished := &Rollout{}
	finished.Status.Phase = "Healthy"
	finished.Status.StableRS = "new"
	finished.Status.Conditions = []struct {
		Type           string    `json:"type"`
		Reason         string    `json:"reason"`
		LastUpdateTime time.Time `json:"lastUpdateTime"`
	}{{Type: "Progressing", Reason: "NewReplicaSetAvailable", LastUpdateTime: end}}

	in := envInput{Config: &EnvConfig{Name: "prod"}, Rollout: finished, Versions: map[string]string{"new": "1.1.0", "old": "1.0.0"}, Previous: "1.0.0", Now: end.Add(9 * time.Minute)}
	if b := buildEnvView(in).Band; b == nil || b.Outcome != "finished" || b.Canary != "1.1.0" || b.Stable != "1.1.0" {
		t.Errorf("nine minutes after: band = %+v", b)
	}
	in.Now = end.Add(11 * time.Minute)
	if b := buildEnvView(in).Band; b != nil {
		t.Errorf("eleven minutes after: band = %+v, want none", b)
	}
	in.Now, in.Previous = end.Add(time.Minute), ""
	if b := buildEnvView(in).Band; b != nil {
		t.Errorf("a rollout that changed no version has nothing to show, got %+v", b)
	}

	running := rolloutFixture(t)
	view := buildEnvView(envInput{Config: &EnvConfig{Name: "dev"}, Rollout: running, Versions: map[string]string{"old": "1.0.0", "new": "1.1.0"}, Now: end})
	if b := view.Band; b == nil || b.Outcome != "running" || b.Stable != "1.0.0" || b.Canary != "1.1.0" || b.EndedAt != nil {
		t.Errorf("running canary: band = %+v", b)
	}

	// An aborted canary is a rollback: the band keeps it for ten minutes from the abort.
	running.Status.Abort = true
	running.Status.AbortedAt = &end
	in = envInput{Config: &EnvConfig{Name: "dev"}, Rollout: running, Versions: map[string]string{"old": "1.0.0", "new": "1.1.0"}, Now: end.Add(5 * time.Minute)}
	if b := buildEnvView(in).Band; b == nil || b.Outcome != "stopped" {
		t.Errorf("five minutes after an abort: band = %+v", b)
	}
	in.Now = end.Add(12 * time.Minute)
	if b := buildEnvView(in).Band; b != nil {
		t.Errorf("twelve minutes after an abort: band = %+v, want none", b)
	}
}

// Intent: after a promotion the stable Service takes over and the canary
// Service's share falls to zero, but the new version holds everything.
func TestPromotedHistoryEndsAtOneHundredPercent(t *testing.T) {
	end := time.Date(2026, 12, 26, 20, 15, 2, 0, time.UTC)
	ro := &Rollout{}
	ro.Status.Phase = "Healthy"
	ro.Status.Conditions = []struct {
		Type           string    `json:"type"`
		Reason         string    `json:"reason"`
		LastUpdateTime time.Time `json:"lastUpdateTime"`
	}{{Type: "Progressing", Reason: "NewReplicaSetAvailable", LastUpdateTime: end}}
	pts := []SharePoint{{T: end.Add(-30 * time.Second).UnixMilli(), Share: 0.75}, {T: end.Add(15 * time.Second).UnixMilli(), Share: 0}}
	got := promotedShare(pts, ro)
	if got[0].Share != 0.75 || got[1].Share != 1 {
		t.Errorf("promoted history = %+v", got)
	}
	ro.Status.Abort = true
	ro.Status.AbortedAt = &end
	if got := promotedShare(pts, ro); got[1].Share != 0 {
		t.Errorf("a rolled-back canary stays at zero: %+v", got)
	}
}

// Intent: "The header gets an app picker listing every app in config.json,
// keeping the choice in the URL as ?app=."
func TestAppsEndpointReturnsTheChosenAppAndEveryName(t *testing.T) {
	cfg := &Config{Apps: []AppConfig{
		{Name: "rollout-demo", Project: "p", Environments: []EnvConfig{{Name: "dev", Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}}},
		{Name: "shop-web", Project: "p2", Environments: []EnvConfig{{Name: "dev", Namespace: "shop-dev", Rollout: "shop-web"}}},
	}}
	s := &Server{cfg: cfg, kube: NewProxyKube("http://127.0.0.1:1"), log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	for query, want := range map[string]string{"": "rollout-demo", "?app=shop-web": "shop-web", "?app=unknown": "rollout-demo"} {
		resp, err := http.Get(ts.URL + "/api/apps" + query)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Apps  []AppView `json:"apps"`
			Names []string  `json:"names"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if len(out.Apps) != 1 || out.Apps[0].Name != want || strings.Join(out.Names, ",") != "rollout-demo,shop-web" {
			t.Errorf("%q: apps %v names %v, want only %s and both names", query, out.Apps, out.Names, want)
		}
	}
}

func TestConfigValidatesTheTrafficSectionAndDuplicateApps(t *testing.T) {
	dir := t.TempDir()
	app := `{"name":"a","project":"p","environments":[{"name":"s","namespace":"n","rollout":"r"}]}`
	for name, body := range map[string]string{
		"nogateway":  `{"traffic":{"prometheusURL":"http://p:9090"},"apps":[` + app + `]}`,
		"badaddress": `{"traffic":{"gatewayNamespace":"istio-system","gatewaySelector":"a=b","lokiURL":"file:///etc"},"apps":[` + app + `]}`,
		"twice":      `{"apps":[` + app + `,` + app + `]}`,
	} {
		p := dir + "/" + name
		_ = os.WriteFile(p, []byte(body), 0o600)
		if _, err := loadConfig(p); err == nil {
			t.Errorf("%s config accepted", name)
		}
	}
}

// A first analysis measurement that found no metric data comes back as Error.
// It must not draw a red cross: only the later verdict is a check.
// Shape read from a live rollout-demo AnalysisRun.
func TestCheckMarksIgnoreMeasurementsWithoutData(t *testing.T) {
	var run AnalysisRun
	body := `{"status":{"metricResults":[
	  {"name":"success-rate","measurements":[
	    {"phase":"Error","startedAt":"2026-12-26T21:12:50Z","finishedAt":"2026-12-26T21:12:50Z"},
	    {"phase":"Successful","startedAt":"2026-12-26T21:13:00Z","finishedAt":"2026-12-26T21:13:00Z"}]}]}}`
	if err := json.Unmarshal([]byte(body), &run); err != nil {
		t.Fatal(err)
	}
	marks := checkMarks(&run)
	if len(marks) != 1 || !marks[0].Pass {
		t.Fatalf("marks = %+v, want one passing check", marks)
	}
}
