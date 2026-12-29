package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Intent: FRES-204 does not guess the ordering of events recorded in the same second.
func TestStableActivationDoesNotGuessReplicaSetCreationOrder(t *testing.T) {
	var captured struct {
		ReplicaSets ReplicaSetList `json:"replicaSets"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-settled-revision.json")), &captured); err != nil {
		t.Fatal(err)
	}
	var ro Rollout
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-promoted-canary.json")), &ro); err != nil {
		t.Fatal(err)
	}
	log := NewStepLog(nil, &Config{})
	at := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	log.Observe("rollout-demo-dev", "rollout-demo", &ro, at)
	sets := replicaSetsOf("rollout-demo", captured.ReplicaSets.Items)
	got := log.ActiveSince("rollout-demo-dev", "rollout-demo", &ro, nil, sets)
	if got != nil {
		t.Fatalf("same-second ReplicaSet creation = %v, want unavailable without takeover evidence", got)
	}
}

// Intent: FRES-204 does not infer a new activation merely from a matching revision.
func TestStableActivationDoesNotTrustReusedReplicaSet(t *testing.T) {
	var captured struct {
		Rollout     Rollout        `json:"rollout"`
		ReplicaSets ReplicaSetList `json:"replicaSets"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-settled-revision.json")), &captured); err != nil {
		t.Fatal(err)
	}
	log := NewStepLog(nil, &Config{})
	at := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	log.Observe("rollout-demo-dev", "rollout-demo", &captured.Rollout, at)
	sets := replicaSetsOf("rollout-demo", captured.ReplicaSets.Items)
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", &captured.Rollout, nil, sets); got != nil {
		t.Fatalf("reused ReplicaSet without takeover evidence = %v, want unavailable", got)
	}
}

// Intent: FRES-204 does not date a stable activation from a completed revert after an abort.
func TestStableActivationDoesNotBootstrapCompletedAbort(t *testing.T) {
	var captured struct {
		Rollout     Rollout        `json:"rollout"`
		ReplicaSets ReplicaSetList `json:"replicaSets"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-abort-reverted-revision.json")), &captured); err != nil {
		t.Fatal(err)
	}
	sets := replicaSetsOf("shop-api", captured.ReplicaSets.Items)
	matched := false
	for _, set := range sets {
		if set.Hash == "6cdd6544bc" && set.Revision == 4 {
			matched = true
		}
	}
	if !matched || captured.Rollout.Metadata.Annotations["rollout.argoproj.io/revision"] != "4" {
		t.Fatal("capture must include the stable ReplicaSet with the matching rollout revision")
	}
	log := NewStepLog(nil, &Config{})
	log.Observe("shop-api-dev", "shop-api", &captured.Rollout, time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC))
	if got := log.ActiveSince("shop-api-dev", "shop-api", &captured.Rollout, nil, sets); got != nil {
		t.Fatalf("completed abort = %v, want unavailable without takeover evidence", got)
	}
}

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
		got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, events.Items, nil)
		if got == nil || !got.Equal(want) {
			t.Fatalf("at %s activeSince = %v, want %s", r.At, got, want)
		}
	}
	for _, r := range aborted {
		log.Observe("rollout-demo-dev", "rollout-demo", r.Rollout, r.At)
		got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, nil, nil)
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
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", r.Rollout, nil, nil); got != nil {
		t.Fatalf("without the stable handoff activeSince = %v, want unavailable", got)
	}
}

// Intent: FRES-204 never reuses an earlier activation when a stable hash returns.
func TestStableActivationRejectsAnOlderSwitchForAReactivatedHash(t *testing.T) {
	var events EventList
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-canary-events.json")), &events); err != nil {
		t.Fatal(err)
	}
	before := readings(t, "rollout-canary-aborted.jsonl")[0]
	var after reading
	for _, r := range readings(t, "rollout-canary-promoted-full.jsonl") {
		if inProgress(r.Rollout) && r.Rollout.Status.StableRS == "84fc54d777" {
			after = r
			break
		}
	}
	if after.Rollout == nil {
		t.Fatal("capture has no canary after reactivation")
	}
	log := NewStepLog(nil, &Config{})
	log.Observe("rollout-demo-dev", "rollout-demo", before.Rollout, before.At)
	log.Observe("rollout-demo-dev", "rollout-demo", after.Rollout, after.At)
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", after.Rollout, events.Items, nil); got != nil {
		t.Fatalf("older switch was reused as %s", got)
	}
}

// Intent: FRES-204 rejects an older switch to the current hash if a newer switch went away.
func TestStableActivationChecksLatestSwitchAcrossDestinations(t *testing.T) {
	var captured struct {
		Rollout Rollout `json:"rollout"`
	}
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-settled-revision.json")), &captured); err != nil {
		t.Fatal(err)
	}
	events := capturedStableSwitches(t, captured.Rollout.Metadata.UID)
	at := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	prefix := "Switched selector for service 'rollout-demo-stable' from '"
	latest := newestServiceSwitch(events, captured.Rollout.Metadata.UID, prefix, time.Time{}, at)
	if latest == nil || latest.Message != "Switched selector for service 'rollout-demo-stable' from '58b56f47b5' to '894454fd5'" {
		t.Fatalf("latest captured switch = %+v, want the later switch away", latest)
	}
	log := NewStepLog(nil, &Config{})
	log.Observe("rollout-demo-dev", "rollout-demo", &captured.Rollout, at)
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", &captured.Rollout, events, nil); got != nil {
		t.Fatalf("older switch to the current hash = %v, want unavailable", got)
	}
}

func capturedStableSwitches(t *testing.T, uid string) []Event {
	t.Helper()
	pattern := regexp.MustCompile(`time="([^"]+)" .* msg="([^"]+)" event_reason=SwitchService`)
	var events []Event
	for _, line := range strings.Split(strings.TrimSpace(readFixture(t, "rollout-stable-switch-controller.txt")), "\n") {
		m := pattern.FindStringSubmatch(line)
		if len(m) != 3 {
			t.Fatalf("invalid captured controller line: %s", line)
		}
		at, err := time.Parse(time.RFC3339, m[1])
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, Event{InvolvedObject: ObjectReference{UID: uid}, Reason: "SwitchService", Message: m[2], Count: 1, FirstTimestamp: &at, LastTimestamp: &at})
	}
	return events
}

// Intent: FRES-204 dates a settled promotion from a matching captured stable takeover.
func TestStableActivationBootstrapsCapturedPromotion(t *testing.T) {
	var ro Rollout
	if err := json.Unmarshal([]byte(readFixture(t, "rollout-promoted-canary.json")), &ro); err != nil {
		t.Fatal(err)
	}
	log := NewStepLog(nil, &Config{})
	log.Observe("rollout-demo-dev", "rollout-demo", &ro, time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC))
	got := log.ActiveSince("rollout-demo-dev", "rollout-demo", &ro, capturedStableSwitches(t, ro.Metadata.UID), nil)
	want := time.Date(2026, 12, 27, 3, 39, 13, 0, time.UTC)
	if got == nil || !got.Equal(want) {
		t.Fatalf("captured promoted activation = %v, want %s", got, want)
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
	if got := log.ActiveSince("rollout-demo-dev", "rollout-demo", running.Rollout, nil, nil); got != nil {
		t.Fatalf("without history activeSince = %v, want unavailable", got)
	}
	got := log.ActiveSince("rollout-demo-dev", "rollout-demo", running.Rollout, events.Items, nil)
	want := time.Date(2026, 12, 27, 12, 28, 5, 0, time.UTC)
	if got == nil || !got.Equal(want) {
		t.Fatalf("recovered activeSince = %v, want %s", got, want)
	}
}
