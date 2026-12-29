package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StepLog is the portal's own record of each canary's steps, read from the
// Rollouts themselves.
//
// The Rollout's Events say the same, but cannot be relied on. The Argo
// Rollouts controller (v1.11) sends them through client-go's event recorder
// with its default spam filter: 25 events per Rollout, then one every five
// minutes. A new Rollout and its first canary through nine steps already
// send more than 25, so the canary's last steps and completion are dropped
// before the API server sees them; a Rollout whose controller repeats an
// event, such as SwitchService, loses nearly all of them. The API server
// deletes the rest after an hour.
type StepLog struct {
	kube  *Kube
	envs  []EnvConfig
	every time.Duration
	now   func() time.Time

	mu     sync.Mutex
	tracks map[string]*stepTrack // by namespace/rollout
}

// A reading more than maxReadGap after the previous one starts a new watch:
// steps passed in between are left to the Rollout's Events.
const maxReadGap = 10 * time.Second

// stepRetention matches the API server's default event lifetime, and is far
// longer than the share chart's 30 minutes.
const stepRetention = time.Hour

type stepTrack struct {
	uid                string
	stable             string
	activeSince        *time.Time
	changedStable      bool
	stableChangedAfter time.Time
	routeKey           string
	routeSince         time.Time
	last               stepState
	lastAt             time.Time
	watched            []watchSpan
	events             []Event // what it saw, written as the controller writes it
}

type watchSpan struct{ from, to time.Time }

// stepState is what one reading of a Rollout says about its canary.
type stepState struct {
	podHash     string
	index       int
	running     bool
	abort       bool
	promoteFull bool
}

func readStepState(ro *Rollout) stepState {
	return stepState{podHash: ro.Status.CurrentPodHash, index: stepIndex(ro), running: inProgress(ro),
		abort: ro.Status.Abort, promoteFull: ro.Status.PromoteFull}
}

func NewStepLog(kube *Kube, cfg *Config) *StepLog {
	l := &StepLog{kube: kube, every: 2 * time.Second, now: time.Now, tracks: map[string]*stepTrack{}}
	for _, app := range cfg.Apps {
		l.envs = append(l.envs, app.Environments...)
	}
	return l
}

// Run reads every configured Rollout until ctx ends, whether or not a page is
// open, so a canary's steps are known when someone looks.
//
// Only Run observes. The page's own reads of a Rollout overlap, so their
// answers can arrive out of order, and an older one would read as the step
// index falling back and then repeat a step.
func (l *StepLog) Run(ctx context.Context) {
	tick := time.NewTicker(l.every)
	defer tick.Stop()
	for {
		for _, env := range l.envs {
			var ro Rollout
			read, cancel := context.WithTimeout(ctx, l.every)
			err := l.kube.Get(read, rolloutPath(env.Namespace, env.Rollout), &ro)
			cancel()
			if err == nil {
				l.Observe(env.Namespace, env.Rollout, &ro, l.now())
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Observe records what changed since the Rollout's previous reading.
func (l *StepLog) Observe(ns, name string, ro *Rollout, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := ns + "/" + name
	t := l.tracks[key]
	if t == nil {
		t = &stepTrack{}
		l.tracks[key] = t
	}
	if t.uid != ro.Metadata.UID {
		*t = stepTrack{uid: ro.Metadata.UID}
	}
	if key := trafficRouteKey(ro); t.routeKey != key {
		t.routeKey, t.routeSince = key, at
	}
	if t.stable != ro.Status.StableRS {
		t.changedStable = t.stable != ""
		t.stableChangedAfter = t.lastAt.Truncate(time.Second)
		t.stable, t.activeSince = ro.Status.StableRS, nil
	}
	if t.activeSince == nil && t.changedStable && t.stable != "" && !ro.Status.Abort && !inProgress(ro) && ro.Status.CurrentPodHash == t.stable {
		for _, c := range ro.Status.Conditions {
			if c.Type == "Completed" && c.Status == "True" && !c.LastTransitionTime.IsZero() && !c.LastTransitionTime.Before(t.stableChangedAfter) && !c.LastTransitionTime.After(at) {
				stamp := c.LastTransitionTime
				t.activeSince = &stamp
				t.changedStable = false
				break
			}
		}
	}
	cur := readStepState(ro)
	if len(t.watched) > 0 && at.Sub(t.lastAt) <= maxReadGap {
		t.watched[len(t.watched)-1].to = at
		t.events = append(t.events, stepEvents(t.last, cur, ro, t.lastAt, at)...)
	} else {
		// Controller event times are whole seconds; a step seen from here on
		// can carry this second at the earliest.
		t.watched = append(t.watched, watchSpan{from: at.Truncate(time.Second), to: at})
	}
	t.last, t.lastAt = cur, at

	cutoff := at.Add(-stepRetention)
	for len(t.watched) > 0 && t.watched[0].to.Before(cutoff) {
		t.watched = t.watched[1:]
	}
	for len(t.events) > 0 && t.events[0].when().Before(cutoff) {
		t.events = t.events[1:]
	}
}

func (l *StepLog) RouteSince(ns, name string, ro *Rollout) *time.Time {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tracks[ns+"/"+name]
	if t == nil || t.uid != ro.Metadata.UID || t.routeKey != trafficRouteKey(ro) || t.routeSince.IsZero() {
		return nil
	}
	at := t.routeSince
	return &at
}

// SwitchService events may be deduplicated, so repeated or ambiguous events cannot date an activation.
func (l *StepLog) ActiveSince(ns, name string, ro *Rollout, events []Event, sets []podSet) *time.Time {
	if l == nil || ro.Metadata.UID == "" || ro.Status.StableRS == "" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tracks[ns+"/"+name]
	if t == nil || t.uid != ro.Metadata.UID || t.stable != ro.Status.StableRS {
		return nil
	}
	// A recorded switch can contradict an older completion, even when the revision matches.
	var hasStableSwitch bool
	if c := ro.Spec.Strategy.Canary; c != nil && c.StableService != "" {
		prefix := "Switched selector for service '" + c.StableService + "' from '"
		for _, e := range events {
			if e.Reason == "SwitchService" && e.InvolvedObject.UID == ro.Metadata.UID && strings.HasPrefix(e.Message, prefix) {
				hasStableSwitch = true
				break
			}
		}
	}
	if t.activeSince == nil && !hasStableSwitch && !inProgress(ro) && !ro.Status.Abort && ro.Status.CurrentPodHash == t.stable {
		d := ro.Status.Duration
		revision, _ := strconv.Atoi(ro.Metadata.Annotations["rollout.argoproj.io/revision"])
		// A newly created ReplicaSet could not have been the stable revision before this rollout.
		if d != nil && d.RolloutStartedAt != nil && d.FinishedAt != nil && (d.CompletionStatus == "Promoted" || d.CompletionStatus == "FastPromoted") {
			for _, set := range sets {
				if revision <= 0 || set.Hash != t.stable || set.Revision != revision || set.CreatedAt.IsZero() || !set.CreatedAt.After(*d.RolloutStartedAt) || set.CreatedAt.After(*d.FinishedAt) {
					continue
				}
				for _, c := range ro.Status.Conditions {
					if c.Type == "Completed" && c.Status == "True" && c.LastTransitionTime.Equal(*d.FinishedAt) && !c.LastTransitionTime.Before(t.stableChangedAfter) && !c.LastTransitionTime.After(t.lastAt) {
						stamp := c.LastTransitionTime
						t.activeSince = &stamp
					}
				}
			}
		}
	}
	if t.activeSince == nil && ro.Spec.Strategy.Canary != nil {
		service := ro.Spec.Strategy.Canary.StableService
		if service == "" {
			return nil
		}
		suffix := " to '" + ro.Status.StableRS + "'"
		prefix := "Switched selector for service '" + service + "' from '"
		newest := newestServiceSwitch(events, ro.Metadata.UID, prefix, t.stableChangedAfter, t.lastAt)
		var found *time.Time
		if newest != nil && strings.HasSuffix(newest.Message, suffix) && newest.Count == 1 && newest.FirstTimestamp != nil && newest.FirstTimestamp.Equal(*newest.LastTimestamp) {
			stamp := *newest.FirstTimestamp
			found = &stamp
		}
		if found != nil && !inProgress(ro) {
			// A completed condition can also change after an abort without a stable handoff.
			for _, c := range ro.Status.Conditions {
				if c.Type == "Completed" && c.Status == "True" && !c.LastTransitionTime.IsZero() {
					delta := found.Sub(c.LastTransitionTime)
					if delta >= 0 && delta <= 5*time.Second {
						stamp := c.LastTransitionTime
						t.activeSince = &stamp
					}
				}
			}
		} else {
			t.activeSince = found
		}
	}
	if t.activeSince == nil {
		return nil
	}
	stamp := *t.activeSince
	return &stamp
}

// newestServiceSwitch considers every destination before deciding whether it matches the current stable hash.
func newestServiceSwitch(events []Event, uid, prefix string, after, at time.Time) *Event {
	var newest *Event
	for i := range events {
		e := &events[i]
		if e.Reason != "SwitchService" || e.InvolvedObject.UID != uid || !strings.HasPrefix(e.Message, prefix) {
			continue
		}
		if e.LastTimestamp == nil || e.LastTimestamp.IsZero() || e.LastTimestamp.After(at) {
			return nil
		}
		if !after.IsZero() && !e.LastTimestamp.After(after) {
			continue
		}
		if newest != nil && e.LastTimestamp.Equal(*newest.LastTimestamp) {
			return nil
		}
		if newest == nil || e.LastTimestamp.After(*newest.LastTimestamp) {
			newest = e
		}
	}
	return newest
}

// stepEvents writes the events the controller would have sent between two
// readings of the same Rollout: one per step passed, then the abort or the
// completion that ends the canary. A step is dated by the reading that saw
// it, at most one read interval late; an abort or completion by the time the
// Rollout gives for it.
func stepEvents(prev, cur stepState, ro *Rollout, prevAt, at time.Time) []Event {
	var steps []map[string]json.RawMessage
	if c := ro.Spec.Strategy.Canary; c != nil {
		steps = c.Steps
	}
	sameCanary := prev.running && prev.podHash == cur.podHash
	from := prev.index
	if !sameCanary || prev.abort && !cur.abort {
		// A new canary, or a retried one, starts again from the first step.
		from = 0
	}
	var out []Event
	passed := func(to int, when time.Time) {
		if cur.promoteFull || prev.promoteFull {
			// Send all traffic skips the remaining steps rather than
			// completing them.
			return
		}
		for i := from; i < to && i < len(steps); i++ {
			out = append(out, rolloutEvent(ro, "Normal", "RolloutStepCompleted",
				fmt.Sprintf("Rollout step %d/%d completed (%s)", i+1, len(steps), stepText(steps[i])), when))
		}
	}
	switch {
	case cur.running && cur.abort && !(sameCanary && prev.abort):
		// The controller sets the step index back to 0 as it aborts, so
		// steps passed since the last reading cannot be told apart.
		when := between(ro.Status.AbortedAt, prevAt, at)
		out = append(out, rolloutEvent(ro, "Warning", "RolloutAborted", "Rollout aborted", when))
	case cur.running && !cur.abort:
		passed(cur.index, at)
	case !cur.running && sameCanary:
		when := between(rolloutEnded(ro), prevAt, at)
		if !prev.abort && !skippedSteps(ro) {
			passed(len(steps), when)
		}
		out = append(out, rolloutEvent(ro, "Normal", "RolloutCompleted", "Rollout completed", when))
	}
	return out
}

// skippedSteps says the controller ended the canary without running its
// remaining steps: a full promotion, or a rollback it lets skip them. It
// clears status.promoteFull as it promotes, often before the next reading,
// so the duration it records is the only lasting sign (Argo Rollouts v1.11).
func skippedSteps(ro *Rollout) bool {
	d := ro.Status.Duration
	return d != nil && (d.CompletionStatus == "FastPromoted" || d.CompletionStatus == "FastRolledBack")
}

// between is t when it falls between the two readings, else the later one.
// The Rollout's times are whole seconds, so t may read up to a second before
// the earlier reading.
func between(t *time.Time, after, upTo time.Time) time.Time {
	if t != nil && !t.Before(after.Truncate(time.Second)) && !t.After(upTo) {
		return *t
	}
	return upTo
}

// stepText names a setWeight or pause step the way the controller's step
// events do, and any other step by its kind.
func stepText(step map[string]json.RawMessage) string {
	if raw := step["setWeight"]; raw != nil {
		var w int32
		_ = json.Unmarshal(raw, &w)
		return "setWeight: " + strconv.Itoa(int(w))
	}
	if raw := step["pause"]; raw != nil {
		var pause struct {
			Duration json.RawMessage `json:"duration"`
		}
		_ = json.Unmarshal(raw, &pause)
		var s string
		var n int64
		switch {
		case len(pause.Duration) == 0 || string(pause.Duration) == "null":
		case json.Unmarshal(pause.Duration, &s) == nil:
			return "pause: " + s
		case json.Unmarshal(pause.Duration, &n) == nil:
			return "pause: " + strconv.FormatInt(n, 10)
		}
		return "pause"
	}
	for kind := range step {
		return kind
	}
	return "step"
}

func rolloutEvent(ro *Rollout, kind, reason, message string, at time.Time) Event {
	var e Event
	e.InvolvedObject = ObjectReference{Kind: "Rollout", Name: ro.Metadata.Name, Namespace: ro.Metadata.Namespace}
	e.Type, e.Reason, e.Message, e.Count = kind, reason, message, 1
	e.FirstTimestamp, e.LastTimestamp = &at, &at
	e.Source.Component = "rollout-portal"
	return e
}

var stepReasons = map[string]bool{"RolloutStepCompleted": true, "RolloutAborted": true, "RolloutCompleted": true}

// Merge gives a Rollout's events with the log's own steps in place of the
// controller's for every moment the log was watching. Step events from
// before then, such as a canary that began before the portal started, are
// kept.
func (l *StepLog) Merge(ns, name string, events []Event) []Event {
	if l == nil {
		return events
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tracks[ns+"/"+name]
	if t == nil {
		return events
	}
	out := make([]Event, 0, len(events)+len(t.events))
	for _, e := range events {
		if stepReasons[e.Reason] && t.watchedAt(e.when()) {
			continue
		}
		out = append(out, e)
	}
	return append(out, t.events...)
}

func (t *stepTrack) watchedAt(at time.Time) bool {
	for _, s := range t.watched {
		if !at.Before(s.from) && !at.After(s.to) {
			return true
		}
	}
	return false
}
