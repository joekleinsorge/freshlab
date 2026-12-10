package main

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The JSON the page renders. Everything is derived from live objects on each
// request; the portal keeps no state of its own.

type StepView struct {
	Kind    string `json:"kind"`              // setWeight, pause, analysis, other
	Weight  *int32 `json:"weight,omitempty"`  // setWeight
	Seconds *int64 `json:"seconds,omitempty"` // timed pause; nil means wait for a human
	Label   string `json:"label"`
}

type MeasurementView struct {
	Phase string     `json:"phase"`
	Value string     `json:"value"`
	At    *time.Time `json:"at,omitempty"`
}

type MetricView struct {
	Name         string            `json:"name"`
	Condition    string            `json:"condition,omitempty"`
	Phase        string            `json:"phase"`
	Message      string            `json:"message,omitempty"`
	Measurements []MeasurementView `json:"measurements"`
}

type AnalysisView struct {
	Name    string       `json:"name"`
	Phase   string       `json:"phase"`
	Message string       `json:"message,omitempty"`
	Metrics []MetricView `json:"metrics"`
}

type EventView struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Source  string    `json:"source,omitempty"`
}

type RolloutView struct {
	Name          string        `json:"name"`
	Phase         string        `json:"phase"`
	Message       string        `json:"message,omitempty"`
	InProgress    bool          `json:"inProgress"`
	Paused        bool          `json:"paused"`        // spec.paused, set by a person
	WaitingOnStep bool          `json:"waitingOnStep"` // paused at a pause step
	Aborted       bool          `json:"aborted"`
	StepIndex     int           `json:"stepIndex"`
	Steps         []StepView    `json:"steps"`
	PauseEndsAt   *time.Time    `json:"pauseEndsAt,omitempty"`
	CanaryWeight  int32         `json:"canaryWeight"`
	StableVersion string        `json:"stableVersion"`
	CanaryVersion string        `json:"canaryVersion,omitempty"`
	Replicas      [4]int32      `json:"replicas"` // desired, updated, ready, available
	Analysis      *AnalysisView `json:"analysis,omitempty"`
	Events        []EventView   `json:"events"`
}

type FreightView struct {
	Name         string     `json:"name"`
	Alias        string     `json:"alias"`
	Version      string     `json:"version"`
	DiscoveredAt *time.Time `json:"discoveredAt,omitempty"`
	VerifiedIn   []string   `json:"verifiedIn"`
	CurrentlyIn  []string   `json:"currentlyIn"`
}

type PromotionView struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
}

type StageView struct {
	Name              string         `json:"name"`
	Namespace         string         `json:"namespace"`
	URL               string         `json:"url,omitempty"`
	ArgoCDURL         string         `json:"argocdURL,omitempty"`
	Health            string         `json:"health,omitempty"`
	Current           *FreightView   `json:"current,omitempty"`
	Previous          *FreightView   `json:"previous,omitempty"`
	Promotable        []FreightView  `json:"promotable"` // available here, newest first, excluding current
	AutoPromotion     bool           `json:"autoPromotion"`
	AutoPromotionHeld bool           `json:"autoPromotionHeld"`
	Promoting         *PromotionView `json:"promoting,omitempty"`
	LastPromotion     *PromotionView `json:"lastPromotion,omitempty"`
	Rollout           *RolloutView   `json:"rollout,omitempty"`
	Errors            []string       `json:"errors,omitempty"`
}

type AppView struct {
	Name     string        `json:"name"`
	Project  string        `json:"project"`
	KargoURL string        `json:"kargoURL,omitempty"`
	Freight  []FreightView `json:"freight"`
	Stages   []StageView   `json:"stages"`
}

// --- Rollouts ---

func parseSteps(raw []map[string]json.RawMessage) []StepView {
	steps := make([]StepView, 0, len(raw))
	for _, step := range raw {
		switch {
		case step["setWeight"] != nil:
			var w int32
			_ = json.Unmarshal(step["setWeight"], &w)
			steps = append(steps, StepView{Kind: "setWeight", Weight: &w, Label: strconv.Itoa(int(w)) + "%"})
		case step["pause"] != nil:
			var pause struct {
				Duration json.RawMessage `json:"duration"`
			}
			_ = json.Unmarshal(step["pause"], &pause)
			view := StepView{Kind: "pause", Label: "wait for you"}
			if d, ok := parseRolloutDuration(pause.Duration); ok {
				secs := int64(d / time.Second)
				view.Seconds = &secs
				view.Label = "wait " + d.String()
			}
			steps = append(steps, view)
		case step["analysis"] != nil:
			steps = append(steps, StepView{Kind: "analysis", Label: "analysis"})
		default:
			kind := "other"
			for k := range step {
				kind = k
			}
			steps = append(steps, StepView{Kind: "other", Label: kind})
		}
	}
	return steps
}

// parseRolloutDuration accepts what Argo Rollouts accepts for a pause: a
// number of seconds, or a string such as "30s", "5m" or "1h".
func parseRolloutDuration(raw json.RawMessage) (time.Duration, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var secs int64
	if err := json.Unmarshal(raw, &secs); err == nil {
		return time.Duration(secs) * time.Second, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(n) * time.Second, true
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

func stepIndex(ro *Rollout) int {
	if ro.Status.CurrentStepIndex == nil {
		return 0
	}
	return int(*ro.Status.CurrentStepIndex)
}

// inProgress is true while a new revision is being rolled out (including an
// aborted one that has not been replaced or retried yet).
func inProgress(ro *Rollout) bool {
	return ro.Status.CurrentPodHash != "" && ro.Status.CurrentPodHash != ro.Status.StableRS
}

// imageVersion turns an image reference into something a person recognises:
// the Freight tag for a digest when Kargo knows it, else the tag, else a
// short digest.
func imageVersion(image string, tagsByDigest map[string]string) string {
	name, digest, hasDigest := strings.Cut(image, "@")
	if hasDigest {
		if tag, ok := tagsByDigest[digest]; ok {
			return tag
		}
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		return name[i+1:]
	}
	if hasDigest {
		short := strings.TrimPrefix(digest, "sha256:")
		if len(short) > 12 {
			short = short[:12]
		}
		return "sha256:" + short
	}
	return name
}

func buildRolloutView(ro *Rollout, versions map[string]string, ar *AnalysisRun, events []Event) *RolloutView {
	v := &RolloutView{
		Name:       ro.Metadata.Name,
		Phase:      ro.Status.Phase,
		Message:    ro.Status.Message,
		InProgress: inProgress(ro),
		Paused:     ro.Spec.Paused,
		Aborted:    ro.Status.Abort,
		StepIndex:  stepIndex(ro),
		Replicas: [4]int32{ro.Status.Replicas, ro.Status.UpdatedReplicas,
			ro.Status.ReadyReplicas, ro.Status.AvailableReplicas},
		StableVersion: versions[ro.Status.StableRS],
		Events:        []EventView{},
	}
	if ro.Spec.Strategy.Canary != nil {
		v.Steps = parseSteps(ro.Spec.Strategy.Canary.Steps)
	}
	if v.InProgress {
		v.CanaryVersion = versions[ro.Status.CurrentPodHash]
	}

	for _, pc := range ro.Status.PauseConditions {
		if pc.Reason != "CanaryPauseStep" {
			continue
		}
		v.WaitingOnStep = true
		if v.StepIndex < len(v.Steps) && v.Steps[v.StepIndex].Seconds != nil {
			end := pc.StartTime.Add(time.Duration(*v.Steps[v.StepIndex].Seconds) * time.Second)
			v.PauseEndsAt = &end
		}
	}

	switch {
	case !v.InProgress || v.Aborted:
		v.CanaryWeight = 0
	case ro.Status.Canary.Weights != nil:
		v.CanaryWeight = ro.Status.Canary.Weights.Canary.Weight
	default:
		// Without traffic routing, the weight is the last setWeight reached.
		for i := 0; i < len(v.Steps) && i < v.StepIndex; i++ {
			if v.Steps[i].Weight != nil {
				v.CanaryWeight = *v.Steps[i].Weight
			}
		}
	}

	if ar != nil {
		v.Analysis = buildAnalysisView(ar)
	}

	sort.Slice(events, func(i, j int) bool { return events[i].when().After(events[j].when()) })
	for i, e := range events {
		if i == 20 {
			break
		}
		source := e.Source.Component
		if source == "" {
			source = e.ReportingComponent
		}
		v.Events = append(v.Events, EventView{Time: e.when(), Type: e.Type, Reason: e.Reason, Message: e.Message, Source: source})
	}
	return v
}

func buildAnalysisView(ar *AnalysisRun) *AnalysisView {
	conditions := map[string]string{}
	for _, m := range ar.Spec.Metrics {
		conditions[m.Name] = m.SuccessCondition
	}
	view := &AnalysisView{Name: ar.Metadata.Name, Phase: ar.Status.Phase, Message: ar.Status.Message, Metrics: []MetricView{}}
	for _, mr := range ar.Status.MetricResults {
		mv := MetricView{Name: mr.Name, Condition: conditions[mr.Name], Phase: mr.Phase, Message: mr.Message, Measurements: []MeasurementView{}}
		ms := mr.Measurements
		if len(ms) > 20 {
			ms = ms[len(ms)-20:]
		}
		for _, m := range ms {
			at := m.FinishedAt
			if at == nil {
				at = m.StartedAt
			}
			mv.Measurements = append(mv.Measurements, MeasurementView{Phase: m.Phase, Value: m.Value, At: at})
		}
		view.Metrics = append(view.Metrics, mv)
	}
	return view
}

// pickAnalysisRun prefers the run the Rollout points at, then the newest run
// for the current revision (the pointer is cleared once a rollout finishes).
func pickAnalysisRunName(ro *Rollout, runs []AnalysisRun) string {
	for _, rs := range []*RunStatus{ro.Status.Canary.CurrentBackgroundAnalysisRunStatus, ro.Status.Canary.CurrentStepAnalysisRunStatus} {
		if rs != nil && rs.Name != "" {
			return rs.Name
		}
	}
	var newest *AnalysisRun
	for i := range runs {
		r := &runs[i]
		if r.Metadata.Labels["rollouts-pod-template-hash"] != ro.Status.CurrentPodHash {
			continue
		}
		if newest == nil || r.Metadata.CreationTimestamp.After(newest.Metadata.CreationTimestamp) {
			newest = r
		}
	}
	if newest == nil {
		return ""
	}
	return newest.Metadata.Name
}

// replicaSetVersions maps each of the Rollout's pod template hashes to the
// version its first container runs.
func replicaSetVersions(rollout string, sets []ReplicaSet, tagsByDigest map[string]string) map[string]string {
	out := map[string]string{}
	for _, rs := range sets {
		owned := false
		for _, o := range rs.Metadata.OwnerReferences {
			if o.Kind == "Rollout" && o.Name == rollout {
				owned = true
			}
		}
		hash := rs.Metadata.Labels["rollouts-pod-template-hash"]
		if !owned || hash == "" || len(rs.Spec.Template.Spec.Containers) == 0 {
			continue
		}
		out[hash] = imageVersion(rs.Spec.Template.Spec.Containers[0].Image, tagsByDigest)
	}
	return out
}

// --- Kargo ---

func freightView(f *Freight) FreightView {
	v := FreightView{Name: f.Metadata.Name, Alias: f.Alias, DiscoveredAt: f.DiscoveredAt,
		VerifiedIn: sortedKeys(f.Status.VerifiedIn), CurrentlyIn: sortedKeys(f.Status.CurrentlyIn)}
	if len(f.Images) > 0 {
		v.Version = f.Images[0].Tag
	}
	if v.Version == "" {
		v.Version = f.Alias
	}
	return v
}

func freightTime(f *Freight) time.Time {
	if f.DiscoveredAt != nil {
		return *f.DiscoveredAt
	}
	return f.Metadata.CreationTimestamp
}

func sortFreightNewestFirst(items []Freight) {
	sort.SliceStable(items, func(i, j int) bool { return freightTime(&items[i]).After(freightTime(&items[j])) })
}

func tagsByDigest(items []Freight) map[string]string {
	out := map[string]string{}
	for _, f := range items {
		for _, img := range f.Images {
			if img.Digest != "" && img.Tag != "" {
				out[img.Digest] = img.Tag
			}
		}
	}
	return out
}

// availableTo mirrors Kargo's rule for which Freight a Stage may take:
// straight from the Warehouse, verified in an upstream Stage, or manually
// approved. Kargo itself has the final say (soak time, for one) and rejects
// a Promotion it does not allow.
func availableTo(f *Freight, st *Stage) bool {
	if _, ok := f.Status.ApprovedFor[st.Metadata.Name]; ok {
		return true
	}
	for _, rf := range st.Spec.RequestedFreight {
		if rf.Sources.Direct {
			return true
		}
		for _, up := range rf.Sources.Stages {
			if _, ok := f.Status.VerifiedIn[up]; ok {
				return true
			}
		}
	}
	return false
}

func historyFreight(st *Stage, i int) string {
	if i >= len(st.Status.FreightHistory) {
		return ""
	}
	for _, ref := range st.Status.FreightHistory[i].Items {
		return ref.Name
	}
	return ""
}

func applyStage(v *StageView, st *Stage, freight []Freight) {
	byName := map[string]*Freight{}
	for i := range freight {
		byName[freight[i].Metadata.Name] = &freight[i]
	}
	lookup := func(name string) *FreightView {
		if f, ok := byName[name]; ok {
			fv := freightView(f)
			return &fv
		}
		if name == "" {
			return nil
		}
		return &FreightView{Name: name, Version: name}
	}
	version := func(name string) string {
		if fv := lookup(name); fv != nil {
			return fv.Version
		}
		return ""
	}

	if st.Status.Health != nil {
		v.Health = st.Status.Health.Status
	}
	v.Current = lookup(historyFreight(st, 0))
	// The previous *different* Freight is the rollback target.
	for i := 1; i < len(st.Status.FreightHistory); i++ {
		name := historyFreight(st, i)
		if v.Current == nil || name != v.Current.Name {
			v.Previous = lookup(name)
			break
		}
	}
	v.AutoPromotion = st.Status.AutoPromotionEnabled
	v.AutoPromotionHeld = len(st.Status.EffectiveAutoPromotionHolds) > 0
	if cp := st.Status.CurrentPromotion; cp != nil && cp.Name != "" {
		v.Promoting = &PromotionView{Name: cp.Name, Version: version(cp.Freight.Name), Phase: "Running"}
	}
	if lp := st.Status.LastPromotion; lp != nil && lp.Name != "" {
		pv := &PromotionView{Name: lp.Name, Version: version(lp.Freight.Name)}
		if lp.Status != nil {
			pv.Phase, pv.Message = lp.Status.Phase, lp.Status.Message
		}
		v.LastPromotion = pv
	}
	v.Promotable = []FreightView{}
	for i := range freight {
		f := &freight[i]
		if v.Current != nil && f.Metadata.Name == v.Current.Name {
			continue
		}
		if availableTo(f, st) {
			v.Promotable = append(v.Promotable, freightView(f))
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
