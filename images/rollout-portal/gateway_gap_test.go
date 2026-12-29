package main

import (
	"context"
	"testing"
	"time"
)

// Intent: FRES-204 resumes the traffic band only for the observed route and a complete later sample.
func TestTrafficEndpointWaitsForObservedRouteSample(t *testing.T) {
	p := newStepPortal(t, readFixture(t, "rollout-canary-events.json"))
	f := newFakeGatewayCluster(t)
	snaps := canaryRun(t)
	var clock time.Time
	g := f.gateway(t, &clock)
	f.play(g, &clock, snaps[:len(snaps)-1])
	var running *Rollout
	for _, r := range readings(t, "rollout-canary-promoted.jsonl") {
		if inProgress(r.Rollout) {
			running = r.Rollout
			break
		}
	}
	if running == nil {
		t.Fatal("capture has no running canary")
	}
	p.cluster.mu.Lock()
	p.cluster.rollout = running
	p.cluster.mu.Unlock()
	p.server.traffic.gateway = g
	p.server.steps.Observe("rollout-demo-dev", "rollout-demo", running, clock)
	p.now = clock
	var before TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &before)
	if before.Envs[0].GatewayStatus != "warming" {
		t.Fatalf("before a post-handoff sample status = %q, want warming", before.Envs[0].GatewayStatus)
	}
	f.play(g, &clock, snaps[len(snaps)-1:])
	p.now = clock
	var after TrafficResponse
	p.get("/api/apps/rollout-demo/traffic?detail=dev", &after)
	env := after.Envs[0]
	if env.GatewayStatus != "measured" || !env.Checked || env.Stable.Rate != 4 || env.Canary.Rate != 0 {
		t.Fatalf("post-handoff response = %+v, want stable 4 req/s and canary 0", env)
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
		if idle.Envs[0].Checked || !detail.Envs[0].Checked || idle.Envs[0].RouteKey != band.RouteKey || detail.Envs[0].RouteKey != band.RouteKey {
			t.Fatalf("page route = %q, idle = %+v, detail = %+v", band.RouteKey, idle.Envs[0], detail.Envs[0])
		}
		keys = append(keys, band.RouteKey)
	}
	if keys[0] == keys[1] {
		t.Fatalf("handoff kept route key %q", keys[0])
	}
}

// Intent: FRES-204 waits for a complete gateway interval after a route handoff.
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
