package main

import (
	"encoding/json"
	"testing"
	"time"
)

// Intent: FRES-204 keeps the stable activation through canaries and aborts.
func TestStableActivationFollowsCapturedHandoffs(t *testing.T) {
	log := NewStepLog(nil, &Config{})
	var events EventList
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-canary-events.json")), &events); err != nil {
		t.Fatal(err)
	}
	promoted := readings(t, "rollout-canary-promoted.jsonl")
	aborted := readings(t, "rollout-canary-aborted.jsonl")
	initial := time.Date(2026, 12, 27, 12, 28, 4, 0, time.UTC)
	next := time.Date(2026, 12, 27, 12, 32, 56, 0, time.UTC)
	for _, r := range promoted {
		log.Observe("rollout-demo-dev", "rollout-demo", r.Rollout, r.At)
		want := initial
		if r.Rollout.Status.StableRS == "6c976ff4f8" {
			want = next
		}
		got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, events.Items)
		if got == nil || !got.Equal(want) {
			t.Fatalf("at %s activeSince = %v, want %s", r.At, got, want)
		}
	}
	for _, r := range aborted {
		log.Observe("rollout-demo-dev", "rollout-demo", r.Rollout, r.At)
		got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, nil)
		if got == nil || !got.Equal(next) {
			t.Fatalf("at %s activeSince = %v, want %s", r.At, got, next)
		}
	}
}

// Intent: FRES-204 must not treat a later completion after an abort as a stable handoff.
func TestStableActivationUnknownAfterRestartWithoutHandoff(t *testing.T) {
	r := readings(t, "rollout-canary-retried.jsonl")[0]
	log := NewStepLog(nil, &Config{})
	log.Observe("rollout-demo-dev", "rollout-demo", r.Rollout, r.At)
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, nil); got != nil {
		t.Fatalf("without the stable handoff activeSince = %v, want unavailable", got)
	}
}

// Intent: FRES-204 permits only an unambiguous matching stable service event after restart.
func TestStableActivationRecoversFromCapturedSwitch(t *testing.T) {
	var events EventList
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-canary-events.json")), &events); err != nil {
		t.Fatal(err)
	}
	var running reading
	for _, r := range readings(t, "rollout-canary-promoted.jsonl") {
		if inProgress(r.Rollout) {
			running = r
			break
		}
	}
	if running.Rollout == nil {
		t.Fatal("capture has no running canary")
	}
	log := NewStepLog(nil, &Config{})
	log.Observe("rollout-demo-dev", "rollout-demo", running.Rollout, running.At)
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", running.Rollout, nil); got != nil {
		t.Fatalf("without history activeSince = %v, want unavailable", got)
	}
	got := log.ActiveSince("rollout-demo-dev", "rollout-demo", running.Rollout, events.Items)
	want := time.Date(2026, 12, 27, 12, 28, 5, 0, time.UTC)
	if got == nil || !got.Equal(want) {
		t.Fatalf("recovered activeSince = %v, want %s", got, want)
	}
}
