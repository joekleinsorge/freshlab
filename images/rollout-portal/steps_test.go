package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The rollout-canary-*.jsonl files are a dev Rollout read every two seconds,
// as StepLog.Run reads it, through canaries run by the Argo Rollouts v1.11.0
// controller with rollout-demo's dev steps (10, 25, 50 and 75 percent, each
// followed by a 60 s pause, then 100), in a throwaway kind cluster. A line
// without a rollout read the same as the line before it. Only the fields the
// portal declares are kept; the promoted and aborted readings were taken
// before it declared status.duration, so they lack it.
//
//   - promoted: 1.0.0 to 1.1.0, run to the end;
//   - aborted: right after it, 1.1.0 back to 1.0.0, aborted from the portal
//     after the 25 percent step;
//   - retried: a later canary from 1.1.0 to 1.0.0, aborted from the portal
//     after the 10 percent step, retried, and sent all traffic from the portal
//     after the retried 10 percent step;
//   - promoted-full: right after it, 1.0.0 to 1.1.0, sent all traffic from the
//     portal just after a read at the 10 percent step, so the next read found
//     it finished.
//
// rollout-canary-events.json is the Events the cluster kept for the promoted
// canary, and rollout-canary-replicasets.json its ReplicaSets.
type reading struct {
	At      time.Time
	Rollout *Rollout
}

func readings(t *testing.T, name string) []reading {
	t.Helper()
	f, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []reading
	var last *Rollout
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var line struct {
			At      time.Time       `json:"at"`
			Rollout json.RawMessage `json:"rollout"`
		}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if line.Rollout != nil {
			last = &Rollout{}
			if err := json.Unmarshal(line.Rollout, last); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, reading{At: line.At, Rollout: last})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func replay(l *StepLog, rs []reading) {
	for _, r := range rs {
		l.Observe("rollout-demo-dev", "rollout-demo", r.Rollout, r.At)
	}
}

// fakeStepCluster answers the portal's reads for dev from the last reading it
// was given, with the Events the test chooses.
type fakeStepCluster struct {
	mu          sync.Mutex
	rollout     *Rollout
	events      string
	replicaSets string
}

func (f *fakeStepCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(p, "/rollouts/rollout-demo"):
		_ = json.NewEncoder(w).Encode(f.rollout)
	case strings.HasSuffix(p, "/events"):
		_, _ = io.WriteString(w, f.events)
	case strings.HasSuffix(p, "/replicasets"):
		_, _ = io.WriteString(w, f.replicaSets)
	case strings.HasSuffix(p, "/analysisruns"):
		_, _ = io.WriteString(w, `{"items":[]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"not found"}`)
	}
}

type stepPortal struct {
	t       *testing.T
	cluster *fakeStepCluster
	server  *Server
	url     string
	now     time.Time
}

func newStepPortal(t *testing.T, events string) *stepPortal {
	t.Helper()
	p := &stepPortal{t: t, cluster: &fakeStepCluster{events: events, replicaSets: readFixture(t, "rollout-canary-replicasets.json")}}
	api := httptest.NewServer(p.cluster)
	t.Cleanup(api.Close)
	cfg := &Config{Apps: []AppConfig{{Name: "rollout-demo", Project: "kargo-rollout-demo", Environments: []EnvConfig{
		{Name: "dev", Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}}}}}
	kube := NewProxyKube(api.URL)
	p.server = &Server{cfg: cfg, kube: kube, steps: NewStepLog(kube, cfg), log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return p.now }, traffic: NewTraffic(NewGateway(kube, "istio-system", "app=none"), nil, nil)}
	portal := httptest.NewServer(p.server.routes())
	t.Cleanup(portal.Close)
	p.url = portal.URL
	return p
}

// play feeds the readings to the step log and leaves the cluster and the
// portal's clock at the last one.
func (p *stepPortal) play(rs []reading) {
	replay(p.server.steps, rs)
	last := rs[len(rs)-1]
	p.cluster.mu.Lock()
	p.cluster.rollout = last.Rollout
	p.cluster.mu.Unlock()
	p.now = last.At
}

func (p *stepPortal) get(path string, out any) {
	p.t.Helper()
	resp, err := http.Get(p.url + path)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		p.t.Fatal(err)
	}
}

func (p *stepPortal) activity() []string {
	var out struct {
		Apps []AppView `json:"apps"`
	}
	p.get("/api/apps", &out)
	var lines []string
	for _, e := range out.Apps[0].Envs[0].Activity {
		lines = append(lines, e.Message)
	}
	return lines
}

func (p *stepPortal) set() []SharePoint {
	var out TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &out)
	return out.Envs[0].Detail.Set
}

func ms(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

func sameSet(got, want []SharePoint) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// newest is the first n lines of an Activity list, or all of a shorter one.
func newest(lines []string, n int) []string {
	return lines[:min(n, len(lines))]
}

func sameLines(got []string, want ...string) bool {
	return strings.Join(got, "\n") == strings.Join(want, "\n")
}

// upTo is the readings up to and including the one at the given time.
func upTo(t *testing.T, rs []reading, last string) []reading {
	t.Helper()
	for i, r := range rs {
		if r.At.UnixMilli() == ms(last) {
			return rs[:i+1]
		}
	}
	t.Fatalf("no reading at %s", last)
	return nil
}

// Intent: "The deploy portal's share chart shows the weight each canary step
// set, and the Activity list shows each step, even when the Kubernetes API
// server holds none of that canary's Rollout step events." This cluster holds
// no events at all.
func TestSetLineAndActivityShowEveryStepWithoutTheirEvents(t *testing.T) {
	rs := readings(t, "rollout-canary-promoted.jsonl")
	p := newStepPortal(t, `{"items":[]}`)

	// The read after the 75% step: steps 6 and 7 finished between two reads.
	p.play(upTo(t, rs, "2026-12-27T12:31:57.905Z"))
	if got := p.activity(); !sameLines(got,
		"Traffic moved: 75% to 1.1.0", "Waiting 60s", "Traffic moved: 50% to 1.1.0",
		"Waiting 60s", "Traffic moved: 25% to 1.1.0", "Waiting 60s") {
		t.Errorf("activity at 75%% = %q", got)
	}

	p.play(rs[len(upTo(t, rs, "2026-12-27T12:31:57.905Z")):])
	// Each step is dated by the read that saw it; the last two and the
	// completion by the Completed condition, 12:32:56.
	want := []SharePoint{
		{T: ms("2026-12-27T12:28:57.383Z"), Share: 0.1},
		{T: ms("2026-12-27T12:29:57.556Z"), Share: 0.25},
		{T: ms("2026-12-27T12:30:57.734Z"), Share: 0.5},
		{T: ms("2026-12-27T12:31:57.905Z"), Share: 0.75},
		{T: ms("2026-12-27T12:32:56Z"), Share: 1},
		{T: ms("2026-12-27T12:32:56Z"), Share: 1},
	}
	if got := p.set(); !sameSet(got, want) {
		t.Errorf("set weights = %+v, want %+v", got, want)
	}
	if got := p.activity(); len(got) == 0 || got[0] != "Rollout finished" || got[1] != "Traffic moved: 100% to 1.1.0" {
		t.Errorf("activity after the promotion = %q, want the finish then the 100%% step", got)
	}
}

// Intent: the steps a portal did not see, because it started after they
// finished, still come from the Events the API server kept, and no step shows
// twice. The cluster kept this canary's first 25 events, steps 1 to 6; the
// portal starts reading at 12:30:25.645, before step 5.
func TestStepsBeforeThePortalWatchedComeFromEvents(t *testing.T) {
	rs := readings(t, "rollout-canary-promoted.jsonl")
	p := newStepPortal(t, readFixture(t, "rollout-canary-events.json"))
	first := len(upTo(t, rs, "2026-12-27T12:30:25.645Z")) - 1
	p.play(rs[first:])
	want := []SharePoint{
		{T: ms("2026-12-27T12:28:56Z"), Share: 0.1},
		{T: ms("2026-12-27T12:29:56Z"), Share: 0.25},
		{T: ms("2026-12-27T12:30:57.734Z"), Share: 0.5},
		{T: ms("2026-12-27T12:31:57.905Z"), Share: 0.75},
		{T: ms("2026-12-27T12:32:56Z"), Share: 1},
		{T: ms("2026-12-27T12:32:56Z"), Share: 1},
	}
	if got := p.set(); !sameSet(got, want) {
		t.Errorf("set weights = %+v, want %+v", got, want)
	}
	if got := p.activity(); !sameLines(got,
		"Rollout finished", "Traffic moved: 100% to 1.1.0", "Waiting 60s",
		"Traffic moved: 75% to 1.1.0", "Waiting 60s", "Traffic moved: 50% to 1.1.0") {
		t.Errorf("activity = %q", got)
	}
}

// Intent: an aborted canary's line shows each step's weight and then falls to
// zero at the abort, and a canary right after another one starts from zero
// rather than at the 100% the previous canary ended on. The canary back to
// 1.0.0 began seven seconds after the promoted canary's readings end, and the
// portal aborted it at 12:36:47, after the 25% step.
func TestAbortedCanaryAfterAPromotedOne(t *testing.T) {
	rs := append(readings(t, "rollout-canary-promoted.jsonl"), readings(t, "rollout-canary-aborted.jsonl")...)
	p := newStepPortal(t, `{"items":[]}`)
	p.play(rs)
	want := []SharePoint{
		{T: ms("2026-12-27T12:35:39.151Z"), Share: 0.1},
		{T: ms("2026-12-27T12:36:37.334Z"), Share: 0.25},
		{T: ms("2026-12-27T12:36:47Z"), Share: 0},
	}
	if got := p.set(); !sameSet(got, want) {
		t.Errorf("set weights = %+v, want %+v", got, want)
	}
	if got := p.activity(); !sameLines(newest(got, 4), "Canary aborted", "Traffic moved: 25% to 1.0.0", "Waiting 60s", "Traffic moved: 10% to 1.0.0") {
		t.Errorf("activity = %q", got)
	}
}

// Intent: a retried canary starts again from its first step, and "Send all
// traffic to X" (status.promoteFull) skips the steps left, so the line goes
// from the retried canary's 10% straight to 100% and Activity lists no step
// that never ran. The portal aborted this canary at 12:46:01, retried it at
// 12:46:13 and sent it all traffic at 12:46:30, which the next read saw.
func TestSendAllTrafficSkipsTheRemainingSteps(t *testing.T) {
	p := newStepPortal(t, `{"items":[]}`)
	p.play(readings(t, "rollout-canary-retried.jsonl"))
	// The completion is dated by the Completed condition.
	want := []SharePoint{
		{T: ms("2026-12-27T12:46:14.762Z"), Share: 0.1},
		{T: ms("2026-12-27T12:46:31Z"), Share: 1},
	}
	if got := p.set(); !sameSet(got, want) {
		t.Errorf("set weights = %+v, want %+v", got, want)
	}
	if got := p.activity(); !sameLines(got,
		"Rollout finished", "Traffic moved: 10% to 1.0.0", "Canary aborted", "Traffic moved: 10% to 1.0.0") {
		t.Errorf("activity = %q", got)
	}
}

// Intent: a full promotion that finishes between two reads, so that no read
// sees status.promoteFull, still skips the steps left. The portal sent this
// canary all traffic at 12:47:15.341, just after a read.
func TestFullPromotionBetweenReadsSkipsTheRemainingSteps(t *testing.T) {
	p := newStepPortal(t, `{"items":[]}`)
	p.play(readings(t, "rollout-canary-promoted-full.jsonl"))
	want := []SharePoint{
		{T: ms("2026-12-27T12:47:09.242Z"), Share: 0.1},
		{T: ms("2026-12-27T12:47:15Z"), Share: 1},
	}
	if got := p.set(); !sameSet(got, want) {
		t.Errorf("set weights = %+v, want %+v", got, want)
	}
	if got := p.activity(); !sameLines(got, "Rollout finished", "Traffic moved: 10% to 1.1.0") {
		t.Errorf("activity = %q", got)
	}
}
