package main

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Intent: the FRES-245 choice keeps measured Service traffic through a rollout handoff.
func TestTrafficEndpointKeepsMeasuredServiceTrafficAcrossHandoff(t *testing.T) {
	p := newStepPortal(t, readFixture(t, "rollout-canary-events.json"))
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)
	var aborted Rollout
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-aborted-canary.json")), &aborted); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(readFixture(t, "rollout-delayed-service-controller.txt")), "\n")
	message := regexp.MustCompile(`msg=("(?:\\.|[^"])*")`).FindStringSubmatch(lines[0])
	if len(lines) != 3 || len(message) != 2 {
		t.Fatal("capture has no recorded status patch and delayed Service switch")
	}
	decoded, err := strconv.Unquote(message[1])
	if err != nil {
		t.Fatal(err)
	}
	var patch struct {
		Status struct {
			Abort          *bool  `json:"abort"`
			CurrentPodHash string `json:"currentPodHash"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(decoded, "Patched: ")), &patch); err != nil {
		t.Fatal(err)
	}
	if patch.Status.Abort != nil || patch.Status.CurrentPodHash == "" || !strings.Contains(lines[1], "delaying service switch from "+aborted.Status.StableRS+" to "+patch.Status.CurrentPodHash) || !strings.Contains(lines[2], "to '"+patch.Status.CurrentPodHash+"'") {
		t.Fatal("capture does not show the published candidate before its Service switch")
	}
	logTime := regexp.MustCompile(`time="([^"]+)"`)
	statusMatch, switchMatch := logTime.FindStringSubmatch(lines[0]), logTime.FindStringSubmatch(lines[2])
	if len(statusMatch) != 2 || len(switchMatch) != 2 {
		t.Fatal("capture has no status or switch timestamp")
	}
	statusAt, err := time.Parse(time.RFC3339, statusMatch[1])
	if err != nil {
		t.Fatal(err)
	}
	switchAt, err := time.Parse(time.RFC3339, switchMatch[1])
	if err != nil || switchAt.Sub(statusAt) != 6*time.Second {
		t.Fatalf("captured switch delay = %s, want 6s: %v", switchAt.Sub(statusAt), err)
	}
	// The gateway capture is from an earlier window; shift its clock to replay
	// the recorded status/switch timing without inventing counter values.
	shift := switchAt.Sub(snaps[len(snaps)-1].At)
	for i := range snaps {
		snaps[i].At = snaps[i].At.Add(shift)
	}
	f.play(g, &clock, snaps[:4])
	clock = statusAt
	running := aborted
	running.Status.Abort = false
	running.Status.CurrentPodHash = patch.Status.CurrentPodHash
	p.cluster.mu.Lock()
	p.cluster.rollout = &running
	p.cluster.mu.Unlock()
	p.server.traffic.gateway = g
	p.now = clock
	var before TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &before)
	f.play(g, &clock, snaps[4:])
	p.now = clock
	var switched TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &switched)
	if !aborted.Status.Abort {
		t.Fatal("capture has no aborted canary")
	}
	p.cluster.mu.Lock()
	p.cluster.rollout = &aborted
	p.cluster.mu.Unlock()
	var after TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &after)
	for _, check := range []struct {
		env                    EnvTraffic
		stableRate, canaryRate float64
	}{
		{before.Envs[0], 38.0 / 7, 6.0 / 7},
		{switched.Envs[0], 61.0 / 11, 13.0 / 11},
		{after.Envs[0], 61.0 / 11, 13.0 / 11},
	} {
		env := check.env
		if env.GatewayStatus != "measured" || !env.Checked || env.ServiceKey != "50d2a274-83f0-499b-bbae-72cfa9adc645/rollout-demo-stable/rollout-demo-canary" || env.Stable.Service != "rollout-demo-stable" || env.Canary.Service != "rollout-demo-canary" || math.Abs(env.Stable.Rate-check.stableRate) > 1e-9 || math.Abs(env.Canary.Rate-check.canaryRate) > 1e-9 {
			t.Fatalf("Service sample = %+v, want measured stable %g and canary %g req/s", env, check.stableRate, check.canaryRate)
		}
	}
	if before.Envs[0].RouteKey == after.Envs[0].RouteKey {
		t.Fatal("captured rollout handoff did not change the route identity")
	}
	f.metrics.Close()
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	var failed TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &failed)
	if e := failed.Envs[0]; e.GatewayStatus != "unavailable" || e.Total != 0 || !e.Checked {
		t.Fatalf("failed route sample = %+v, want unavailable without rates", e)
	}
}

// Intent: FRES-204 associates the page and traffic with the same route across a handoff.
func TestTrafficAndPageShareRouteIdentityAcrossCapturedHandoff(t *testing.T) {
	p := newStepPortal(t, readFixture(t, "rollout-canary-events.json"))
	var routes []reading
	for _, name := range []string{"rollout-canary-promoted.jsonl", "rollout-canary-aborted.jsonl"} {
		for _, r := range readings(t, name) {
			if inProgress(r.Rollout) {
				routes = append(routes, r)
				break
			}
		}
	}
	if len(routes) != 2 {
		t.Fatal("captures do not contain both handoffs")
	}
	var keys []string
	for _, r := range routes {
		p.play([]reading{r})
		var page struct {
			Apps []AppView `json:"apps"`
		}
		p.get("/api/apps", &page)
		band := page.Apps[0].Envs[0].Band
		if band == nil || band.RouteKey == "" {
			t.Fatal("captured rollout has no route on the page")
		}
		var idle, detail TrafficResponse
		p.get("/api/apps/rollout-demo/traffic", &idle)
		p.get("/api/apps/rollout-demo/traffic?detail=dev", &detail)
		if idle.Envs[0].Checked || !detail.Envs[0].Checked || idle.Envs[0].RouteKey != band.RouteKey || detail.Envs[0].RouteKey != band.RouteKey || band.ServiceKey != "d848fbd4-f9a0-4c94-91d8-1291e6b6684d/rollout-demo-stable/rollout-demo-canary" || idle.Envs[0].ServiceKey != band.ServiceKey || detail.Envs[0].ServiceKey != band.ServiceKey {
			t.Fatalf("page route = %q, idle = %+v, detail = %+v", band.RouteKey, idle.Envs[0], detail.Envs[0])
		}
		keys = append(keys, band.RouteKey)
	}
	if keys[0] == keys[1] {
		t.Fatalf("handoff kept route key %q", keys[0])
	}
}

// Intent: the FRES-245 choice keeps traffic associated with the observed Service pair.
func TestTrafficServiceIdentityUsesCapturedServiceNames(t *testing.T) {
	var capture struct {
		Rollout Rollout `json:"rollout"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-abort-reverted-revision.json")), &capture); err != nil {
		t.Fatal(err)
	}
	want := "d4f63552-6ad1-42c9-b9e7-aa4fd05cacab/shop-api-stable/shop-api-canary"
	if got := trafficServiceKey(&capture.Rollout); got != want {
		t.Fatalf("captured Service identity = %q, want %q", got, want)
	}
}

// Intent: FRES-204's gateway sampler excludes intervals that begin before the requested window.
func TestGatewayWindowUsesOnlyPostHandoffIntervals(t *testing.T) {
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)
	f.play(g, &clock, snaps)
	handoff := clock
	if _, warm := g.WindowSince(10*time.Second, handoff); warm {
		t.Fatal("pre-handoff counters must not count as a post-handoff interval")
	}
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	got, warm := g.WindowSince(10*time.Second, handoff)
	if !warm {
		t.Fatal("the first complete post-handoff interval should be usable")
	}
	for _, r := range got {
		if r.Rate != 0 {
			t.Fatalf("unchanged post-handoff counters produced rate %v", r.Rate)
		}
	}
}

// Intent: FRES-204 must not bridge an idle gap with stale counters.
func TestGatewayIdleGapRequiresFreshBaseline(t *testing.T) {
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)
	f.play(g, &clock, snaps)
	clock = clock.Add(20 * time.Second)
	g.Sample(context.Background())
	if _, warm := g.Window(10 * time.Second); warm {
		t.Fatal("the first read after an idle gap cannot produce a rate")
	}
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	if _, warm := g.Window(10 * time.Second); !warm {
		t.Fatal("the second read after an idle gap should produce a rate")
	}
}

// Intent: FRES-204 distinguishes an unavailable gateway from a measured zero.
func TestGatewayGapDoesNotBecomeZeroTraffic(t *testing.T) {
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)
	f.play(g, &clock, snaps)
	if _, warm := g.Window(10 * time.Second); !warm {
		t.Fatal("captured gateway readings did not warm")
	}
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	readings, status := g.WindowState(time.Second, time.Time{})
	if status != "measured" {
		t.Fatalf("a successful unchanged counter read has status %q, want measured", status)
	}
	for _, r := range readings {
		if r.Rate != 0 {
			t.Fatalf("unchanged counters produced rate %v, want zero", r.Rate)
		}
	}
	f.metrics.Close()
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	if readings, status := g.WindowState(10*time.Second, time.Time{}); status != "unavailable" || readings != nil {
		t.Fatalf("failed gateway read = %v, %q; want unavailable with no numbers", readings, status)
	}
}
