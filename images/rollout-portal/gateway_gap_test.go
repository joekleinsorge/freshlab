package main

import (
	"context"
	"testing"
	"time"
)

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
