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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The files under testdata are real captures from this cluster's Istio gateway
// during rollout-demo's dev canary (ERROR_RATE raised so its analysis fails):
// gateway-counters.txt is one gateway pod's istio_requests_total for the
// environment at the end of a run; gateway-canary-run.txt is that pod's
// counters every two seconds as the canary began taking failing requests;
// prometheus-*.json are the answers Prometheus gave for the band's queries
// after the gateway PodMonitor scraped a second canary; access-log.txt is
// lines of the gateway's access log read back from Loki;
// rollout-aborted-canary.json, analysisruns.json and rollout-events.json are
// the Argo Rollouts objects of the aborted canary. rollout-promoted-canary.json
// is the dev Rollout read after a later canary was promoted,
// rollout-promotion-patch.json the status patch the Argo Rollouts controller
// logged at that promotion, and prometheus-share-promotion.json Prometheus's
// answer for the band's share query over that canary.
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
	got, err := parseRequestCounters(strings.NewReader(readFixture(t, "gateway-counters.txt")))
	if err != nil {
		t.Fatal(err)
	}
	canary := serviceKey{"rollout-demo-dev", "rollout-demo-canary"}
	stable := serviceKey{"rollout-demo-dev", "rollout-demo-stable"}
	// Real counts: the canary answered 319 and failed 20 with 500; the stable
	// Service answered 448775 and the gateway itself answered 74 with 503.
	// One more stable series has code 0, a client that hung up.
	if ok, bad := got[seriesKey{canary, false}], got[seriesKey{canary, true}]; ok != 319 || bad != 20 {
		t.Errorf("canary = %v ok and %v failed, want 319 and 20", ok, bad)
	}
	if ok, bad := got[seriesKey{stable, false}], got[seriesKey{stable, true}]; ok != 448775 || bad != 74 {
		t.Errorf("stable = %v ok and %v failed, want 448775 and 74 (code 0 counts for neither)", ok, bad)
	}
}

func TestLabelParserKeepsEscapedQuotes(t *testing.T) {
	got := parseLabels(`a="x",b="say \"hi\"",c=""`)
	if got["a"] != "x" || got["b"] != `say "hi"` || got["c"] != "" {
		t.Errorf("labels = %q", got)
	}
}

// fakeGatewayCluster serves the pod list and one gateway pod's metrics, whose

// gatewaySnapshot is one read of a gateway pod's counters.
type gatewaySnapshot struct {
	At   time.Time
	Body string
}

// canaryRun reads gateway-canary-run.txt: "# <unix seconds>" starts each read.
func canaryRun(t *testing.T) []gatewaySnapshot {
	t.Helper()
	var out []gatewaySnapshot
	for _, line := range strings.Split(strings.TrimSpace(readFixture(t, "gateway-canary-run.txt")), "\n") {
		if ts, ok := strings.CutPrefix(line, "# "); ok {
			sec, err := strconv.ParseInt(ts, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, gatewaySnapshot{At: time.Unix(sec, 0).UTC()})
			continue
		}
		out[len(out)-1].Body += line + "\n"
	}
	return out
}

// fakeGatewayCluster serves the pod list and one gateway pod's metrics, whose
// body the test sets between samples.
type fakeGatewayCluster struct {
	mu       sync.Mutex
	body     string
	podIP    string
	kube     *httptest.Server
	metrics  *httptest.Server
	hitsPath []string
}

func newFakeGatewayCluster(t *testing.T) *fakeGatewayCluster {
	t.Helper()
	f := &fakeGatewayCluster{podIP: "127.0.0.1", body: readFixture(t, "gateway-counters.txt")}
	f.metrics = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hitsPath = append(f.hitsPath, r.URL.RequestURI())
		_, _ = io.WriteString(w, f.body)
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

// play feeds the gateway every snapshot, with the clock at each one's capture time.
func (f *fakeGatewayCluster) play(g *Gateway, clock *time.Time, snaps []gatewaySnapshot) {
	for _, s := range snaps {
		f.mu.Lock()
		f.body = s.Body
		f.mu.Unlock()
		*clock = s.At
		g.Sample(context.Background())
	}
}

// Intent: the band's numbers are the last few seconds of gateway counters:
// requests per second, the share each side took, and how many failed.
func TestGatewayReadingsAreRatesOverTheLastTenSeconds(t *testing.T) {
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)

	f.play(g, &clock, snaps[:1])
	if _, warm := g.Window(10 * time.Second); warm {
		t.Fatal("one read cannot give a rate")
	}
	f.play(g, &clock, snaps[1:])
	got, warm := g.Window(10 * time.Second)
	if !warm {
		t.Fatal("seven reads should be warm")
	}
	// The reads 14 to 23 s into the capture cover 11 s since the read at
	// 12 s. In that time the canary took 13 requests (298+8 at 23 s against
	// 292+1 at 12 s), 7 of them failed, and stable took 61.
	stable, canary := got[serviceKey{"rollout-demo-dev", "rollout-demo-stable"}], got[serviceKey{"rollout-demo-dev", "rollout-demo-canary"}]
	near := func(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }
	if !near(stable.Rate, 61.0/11) || !near(canary.Rate, 13.0/11) || !near(canary.Failed, 7.0/11) || stable.Failed != 0 {
		t.Errorf("stable %+v canary %+v, want 61/11 and 13/11 req/s with 7/11 failing", stable, canary)
	}
	if strings.Contains(strings.Join(f.hitsPath, " "), "^") || !strings.Contains(f.hitsPath[0], "filter=istio_requests_total") {
		t.Errorf("the gateway read asked %v; the filter must be unanchored", f.hitsPath)
	}
}

// Intent: reading ten megabytes of gateway metrics every 2 s for nobody
// would be wasted work, so the reader sleeps until a page asks.
func TestGatewayReadsOnlyWhileSomeoneIsWatching(t *testing.T) {
	f := newFakeGatewayCluster(t)
	clock := time.Date(2026, 12, 27, 2, 12, 40, 0, time.UTC)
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
	want := RequestLine{Time: time.Date(2026, 12, 27, 3, 12, 49, 312000000, time.UTC), Method: "GET", Path: "/api/info", Status: 200, DurationMS: 0, Service: "rollout-demo-stable"}
	if row != want || ns != "rollout-demo" {
		t.Errorf("got %+v in %s, want %+v in rollout-demo", row, ns, want)
	}
	if _, _, ok := parseAccessLine(strings.TrimSpace(readFixture(t, "access-log-unrouted.txt"))); ok {
		t.Error("a request that reached no Service must not be listed")
	}
}

// fakeObservability answers the Loki and Prometheus calls the band makes, in
// the shapes those APIs return.

// fakeObservability answers the Loki and Prometheus calls the band makes with
// the captured responses.
func fakeObservability(t *testing.T, lokiBody string) (*Prometheus, *Loki) {
	t.Helper()
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/query":
			if !strings.Contains(r.URL.Query().Get("query"), "histogram_quantile(0.95") {
				t.Errorf("latency query = %s", r.URL.Query().Get("query"))
			}
			_, _ = io.WriteString(w, readFixture(t, "prometheus-p95.json"))
		case "/api/v1/query_range":
			_, _ = io.WriteString(w, readFixture(t, "prometheus-share.json"))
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
	if p95["rollout-demo-stable"] != 1.060714285714295 || p95["rollout-demo-canary"] != 0.7249999999999985 {
		t.Errorf("p95 = %v, want 1.06 ms stable and 0.725 ms canary", p95)
	}
	pts, err := prom.Share(ctx, "rollout-demo-dev", "rollout-demo-stable", "rollout-demo-canary", time.Unix(1798340981, 0), time.Unix(1798341161, 0), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 13 points. The canary's rate is 0 until 1798341011 (0.311 of 9.07 req/s),
	// peaks at 1798341041 (1.80 of 24.33) and is 0 again from 1798341086.
	if len(pts) != 13 || pts[0].Share != 0 || pts[2].T != 1798341011000 {
		t.Fatalf("share = %+v", pts)
	}
	for i, want := range map[int]float64{2: 0.03431, 4: 0.07397, 6: 0.02312, 12: 0} {
		if d := pts[i].Share - want; d > 0.00001 || d < -0.00001 {
			t.Errorf("share[%d] = %v, want %v", i, pts[i].Share, want)
		}
	}
}

// fakeRolloutAPI serves the aborted canary's objects as the cluster returned them.
func fakeRolloutAPI(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rollouts/rollout-demo"):
			_, _ = io.WriteString(w, readFixture(t, "rollout-aborted-canary.json"))
		case strings.HasSuffix(r.URL.Path, "/analysisruns"):
			_, _ = io.WriteString(w, readFixture(t, "analysisruns.json"))
		case strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = io.WriteString(w, readFixture(t, "rollout-events.json"))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Intent: the traffic read gives each side's share, req/s, success and p95,
// plus history, the checks, and recent requests for an environment that shows
// the band; an idle environment gets its rate only.
func TestTrafficEndpointGivesNumbersAndTheBandsDetail(t *testing.T) {
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var gwClock time.Time
	g := f.gateway(t, &gwClock)
	f.play(g, &gwClock, snaps)
	prom, loki := fakeObservability(t, lokiResult(t))
	api := fakeRolloutAPI(t)

	// 28 s after the canary was aborted, inside the band's ten minutes.
	portalNow := time.Date(2026, 12, 27, 3, 11, 0, 0, time.UTC)
	cfg := &Config{Apps: []AppConfig{{Name: "rollout-demo", Project: "p", Environments: []EnvConfig{
		{Name: "dev", Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}}}}}
	s := &Server{cfg: cfg, kube: NewProxyKube(api.URL), log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return portalNow }, traffic: NewTraffic(g, prom, loki)}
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
	near := func(got, want float64) bool { return got-want < 1e-9 && want-got < 1e-9 }

	// The last 11 s took 74 requests (61 stable, 13 canary), as in the gateway test.
	idle := read("")
	e := idle.Envs[0]
	if !idle.Enabled || !idle.Warm || !near(e.Total, 74.0/11) || e.Detail != nil {
		t.Fatalf("idle read = %+v", e)
	}

	full := read("?detail=dev").Envs[0]
	if !near(full.Stable.Rate, 61.0/11) || !near(full.Canary.Rate, 13.0/11) || !near(full.Stable.Share, 61.0/74) || !near(full.Canary.Share, 13.0/74) {
		t.Errorf("sides = %+v %+v, want 61/11 and 13/11 req/s at 61/74 and 13/74", full.Stable, full.Canary)
	}
	if full.Canary.Success == nil || !near(*full.Canary.Success, 6.0/13) || full.Stable.Success == nil || *full.Stable.Success != 1 {
		t.Errorf("success = %v %v, want 6 of 13 on the canary and 100%% on stable", full.Canary.Success, full.Stable.Success)
	}
	if full.Stable.P95MS == nil || *full.Stable.P95MS != 1.060714285714295 || full.Canary.P95MS == nil || *full.Canary.P95MS != 0.7249999999999985 {
		t.Errorf("p95 = %v %v", full.Stable.P95MS, full.Canary.P95MS)
	}
	d := full.Detail
	if len(d.History) != 13 || len(d.Recent) != 4 {
		t.Fatalf("detail = %+v", d)
	}
	// The first of the five captured lines is prod's stable Service, which
	// shares its name with dev's; only the other four belong to this environment.
	canaryRows, failed := 0, 0
	for _, r := range d.Recent {
		if r.Role == "canary" {
			canaryRows++
		}
		if r.Status == 500 {
			failed++
		}
	}
	if d.Recent[0].Role != "stable" || d.Recent[0].Path != "/api/info" || canaryRows != 3 || failed != 2 {
		t.Errorf("recent = %+v, want newest on stable and 3 canary lines, 2 of them 500", d.Recent)
	}
	// The analysis run measured once, at the abort: success-rate failed, p95 passed.
	if len(d.Checks) != 1 || d.Checks[0].Pass || d.Checks[0].T != time.Date(2026, 12, 27, 3, 10, 32, 0, time.UTC).UnixMilli() {
		t.Errorf("checks = %+v, want one failed check at 03:10:32", d.Checks)
	}
	// The cluster recorded no setWeight event for this revision (see
	// TestSetWeightsReadTheRolloutsStepEvents), so only the abort shows.
	if len(d.Set) != 1 || d.Set[0].Share != 0 {
		t.Errorf("set weights = %+v, want the abort's zero only", d.Set)
	}
	if want := time.Date(2026, 12, 27, 3, 9, 2, 0, time.UTC).UnixMilli(); d.From != want {
		t.Errorf("chart starts at %d, want a minute before the analysis began (%d)", d.From, want)
	}

	if resp, err := http.Get(portal.URL + "/api/apps/nothing/traffic"); err != nil || resp.StatusCode != 404 {
		t.Errorf("unknown app: %v %v", resp, err)
	}
}

// Intent: the chart marks the weights the rollout set. The cluster's events
// for an earlier dev canary (25, 50 then 75 percent, a minute apart) give them.
func TestSetWeightsReadTheRolloutsStepEvents(t *testing.T) {
	api := fakeRolloutAPI(t)
	s := &Server{kube: NewProxyKube(api.URL)}
	env := &EnvConfig{Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}
	start := time.Date(2026, 12, 27, 2, 12, 34, 0, time.UTC)
	got := s.setWeights(context.Background(), env, &Rollout{}, start, start.Add(4*time.Minute))
	want := []SharePoint{
		{T: time.Date(2026, 12, 27, 2, 13, 34, 0, time.UTC).UnixMilli(), Share: 0.25},
		{T: time.Date(2026, 12, 27, 2, 14, 34, 0, time.UTC).UnixMilli(), Share: 0.5},
		{T: time.Date(2026, 12, 27, 2, 15, 43, 0, time.UTC).UnixMilli(), Share: 0.75},
	}
	if len(got) != len(want) {
		t.Fatalf("set weights = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("set weight %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// promotedRollout is rollout-demo's dev Rollout read after its rollback canary
// to 1.0.0: Completed turned True at the promotion, 03:39:13 UTC, and
// Progressing turned NewReplicaSetAvailable when the old ReplicaSet scaled
// down, 03:39:43. With scaledDown false it is the Rollout as the cluster
// served it in between: the controller's logged status patch at the
// promotion, applied to it.
func promotedRollout(t *testing.T, scaledDown bool) *Rollout {
	t.Helper()
	ro := &Rollout{}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-promoted-canary.json")), ro); err != nil {
		t.Fatal(err)
	}
	if !scaledDown {
		if err := json.Unmarshal([]byte(readFixture(t, "rollout-promotion-patch.json")), ro); err != nil {
			t.Fatal(err)
		}
	}
	return ro
}

// Intent: "A Live traffic band sits under the line while a canary runs and for
// 10 minutes after", with no gap once the canary completes.
func TestBandShowsWhileACanaryRunsAndForTenMinutesAfter(t *testing.T) {
	promoted := time.Date(2026, 12, 27, 3, 39, 13, 0, time.UTC)
	versions := map[string]string{"894454fd5": "1.0.0", "58b56f47b5": "1.1.0"}
	for _, c := range []struct {
		name       string
		scaledDown bool
		after      time.Duration
		shows      bool
	}{
		{"3 s after the promotion, old pods still up", false, 3 * time.Second, true},
		{"29 s after the promotion, old pods still up", false, 29 * time.Second, true},
		{"nine minutes after", true, 9 * time.Minute, true},
		{"10m15s after the promotion, 9m45s after the scale-down", true, 10*time.Minute + 15*time.Second, false},
	} {
		in := envInput{Config: &EnvConfig{Name: "dev"}, Rollout: promotedRollout(t, c.scaledDown), Versions: versions, Previous: "1.1.0", Now: promoted.Add(c.after)}
		b := buildEnvView(in).Band
		switch {
		case !c.shows && b != nil:
			t.Errorf("%s: band = %+v, want none", c.name, b)
		case c.shows && (b == nil || b.Outcome != "finished" || b.Stable != "1.0.0" || b.Canary != "1.0.0" || b.EndedAt == nil || !b.EndedAt.Equal(promoted)):
			t.Errorf("%s: band = %+v, want 1.0.0 finished at %v", c.name, b, promoted)
		}
	}
	in := envInput{Config: &EnvConfig{Name: "dev"}, Rollout: promotedRollout(t, true), Versions: versions, Now: promoted.Add(time.Minute)}
	if b := buildEnvView(in).Band; b != nil {
		t.Errorf("a rollout that changed no version has nothing to show, got %+v", b)
	}

	end := time.Date(2026, 12, 26, 20, 15, 2, 0, time.UTC)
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

func fakeShareHistory(t *testing.T, fixture string) *Prometheus {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, readFixture(t, fixture))
	}))
	t.Cleanup(srv.Close)
	return NewPrometheus(srv.URL)
}

// Intent: after a promotion the share chart shows the new version at 100% from
// the promotion moment. In Prometheus's answer for dev's rollback canary the
// canary Service holds 77% at 03:39:06 UTC; after the stable Service took
// 1.0.0 at 03:39:13 its one-minute rate drains through 67% and 50% while the
// old ReplicaSet waits to scale down.
func TestPromotedHistoryIsOneHundredPercentFromThePromotion(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 27, 3, 34, 6, 0, time.UTC)
	pts, err := fakeShareHistory(t, "prometheus-share-promotion.json").Share(ctx, "rollout-demo-dev", "rollout-demo-stable", "rollout-demo-canary", start, start.Add(397*time.Second), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	promoted := time.Date(2026, 12, 27, 3, 39, 13, 0, time.UTC).UnixMilli()
	for _, scaledDown := range []bool{false, true} {
		got := promotedShare(pts, promotedRollout(t, scaledDown))
		after := 0
		for i, p := range got {
			switch {
			case p.T >= promoted && p.Share != 1:
				t.Errorf("scaled down %v: share at %d, after the promotion, = %v, want 1", scaledDown, p.T, p.Share)
			case p.T >= promoted:
				after++
			case p.Share != pts[i].Share:
				t.Errorf("scaled down %v: share at %d, before the promotion, = %v, want the measured %v", scaledDown, p.T, p.Share, pts[i].Share)
			}
		}
		// 21 measured points up to 03:39:06, the last 2.223 of 2.890 req/s, then
		// 6 from 03:39:21 to 03:40:36.
		if len(got) != 27 || after != 6 || got[20].Share < 0.768 || got[20].Share > 0.770 {
			t.Errorf("scaled down %v: history = %+v, want 21 measured points ending at 77%% and 6 at 100%%", scaledDown, got)
		}
	}

	// A canary that was stopped stays at zero after the abort at 03:10:32.
	var aborted Rollout
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-aborted-canary.json")), &aborted); err != nil {
		t.Fatal(err)
	}
	pts, err = fakeShareHistory(t, "prometheus-share.json").Share(ctx, "rollout-demo-dev", "rollout-demo-stable", "rollout-demo-canary", time.Unix(1798340981, 0), time.Unix(1798341161, 0), 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got := promotedShare(pts, &aborted)
	for i := range pts {
		if got[i] != pts[i] {
			t.Errorf("a stopped canary's history changed at %d: %+v, want %+v", i, got[i], pts[i])
		}
	}
	if got[len(got)-1].Share != 0 {
		t.Errorf("a stopped canary ends at %v, want 0", got[len(got)-1].Share)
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

// Intent: the public Recent requests feed must not show one visitor's cart
// or order identifiers or query strings (review finding on the demo shop).
func TestRecentRequestsShowRoutesNotVisitorIdentifiers(t *testing.T) {
	cases := map[string]string{
		"/order/o000001":                 "/order/{id}",
		"/api/orders/o000001":            "/api/orders/{id}",
		"/api/carts/c-91f2/items":        "/api/carts/{id}/items",
		"/api/carts/c-91f2/items/pa?x=1": "/api/carts/{id}/items/pa",
		"/api/carts/c-91f2/checkout":     "/api/carts/{id}/checkout",
		"/cart/add":                      "/cart/add",
		"/cart?session=abc":              "/cart",
		"/product/pa":                    "/product/pa",
		"/api/info":                      "/api/info",
	}
	for in, want := range cases {
		if got := routeTemplate(in); got != want {
			t.Errorf("routeTemplate(%q) = %q, want %q", in, got, want)
		}
	}
	line := `[2026-12-27T03:12:49.312Z] "GET /api/orders/o000042?cart=c9 HTTP/1.1" 200 - via_upstream - "-" 0 120 4 3 "-" "curl/8" "id" "shop-api.kleinsorge.dev" "10.0.0.1:8081" outbound|80||shop-api-stable.shop.svc.cluster.local 10.0.0.2:1 10.0.0.3:2 - -`
	row, ns, ok := parseAccessLine(line)
	if !ok || ns != "shop" || row.Path != "/api/orders/{id}" {
		t.Errorf("got %+v in %q (ok=%v), want the order route without its id", row, ns, ok)
	}
}
