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
	if env.GatewayStatus != "" || env.RouteKey != trafficRouteKey(running) || env.Stable.Rate != 4 || env.Canary.Rate != 0 {
		t.Fatalf("post-handoff response = %+v, want stable 4 req/s and canary 0", env)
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
	readings, warm := g.Window(time.Second)
	if !warm || g.unavailable() {
		t.Fatal("a successful unchanged counter read should be measured")
	}
	for _, r := range readings {
		if r.Rate != 0 {
			t.Fatalf("unchanged counters produced rate %v, want zero", r.Rate)
		}
	}
	f.metrics.Close()
	clock = clock.Add(2 * time.Second)
	g.Sample(context.Background())
	if _, warm := g.Window(10 * time.Second); warm || !g.unavailable() {
		t.Fatal("failed gateway read must be unavailable, not a warm zero")
	}
}
