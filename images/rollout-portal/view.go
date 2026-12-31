package main

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The JSON the page renders. Everything is derived from live objects on each
// request, except each canary's steps, which the portal records itself (see
// StepLog). The page shows only the app: versions, health, pods and the
// rollout. Nothing here names the machinery that performs deploys.

type StepView struct {
	Kind    string `json:"kind"`              // setWeight, pause, analysis, other
	Weight  *int32 `json:"weight,omitempty"`  // setWeight
	Seconds *int64 `json:"seconds,omitempty"` // timed pause; nil means wait for a person
	Label   string `json:"label"`
	State   string `json:"state,omitempty"` // done, current or next, during a canary only
}

type PlanView struct {
	Summary string     `json:"summary"`
	Steps   []StepView `json:"steps"`
}

type PointView struct {
	Value float64 `json:"value"` // in display units
	State string  `json:"state"` // pass, fail, nodata
}

type CheckRow struct {
	Name      string      `json:"name"`
	Label     string      `json:"label"`
	Reading   string      `json:"reading"`             // "98.2%", or "no data yet"
	Need      string      `json:"need,omitempty"`      // "at least 95%"
	State     string      `json:"state"`               // pass, fail, nodata, error
	Threshold *float64    `json:"threshold,omitempty"` // display units
	Op        string      `json:"op,omitempty"`
	Points    []PointView `json:"points"`
}

type ChecksView struct {
	Live    bool       `json:"live"`              // measuring now, as opposed to a finished canary
	Version string     `json:"version,omitempty"` // the canary these readings belong to
	At      *time.Time `json:"at,omitempty"`
	Rows    []CheckRow `json:"rows"`
}

type EventView struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

type PodsView struct {
	Total int32 `json:"total"`
	Ready int32 `json:"ready"`
}

type CanaryView struct {
	From         string     `json:"from"`
	To           string     `json:"to"`
	Weight       int32      `json:"weight"`
	StepNumber   int        `json:"stepNumber"` // 1-based
	StepCount    int        `json:"stepCount"`
	Steps        []StepView `json:"steps"`
	NextStepAt   *time.Time `json:"nextStepAt,omitempty"`
	Paused       bool       `json:"paused"`
	Failed       bool       `json:"failed"`
	WaitingOnYou bool       `json:"waitingOnYou"`
}

type TrafficSegment struct {
	Version string `json:"version"`
	Percent int32  `json:"percent"`
	Canary  bool   `json:"canary"`
}

type ActionView struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Confirm string `json:"confirm,omitempty"`
	Danger  bool   `json:"danger,omitempty"`
	Version string `json:"version,omitempty"` // for actions that deploy a version
}

type ErrorView struct {
	Headline string `json:"headline"`
	Detail   string `json:"detail,omitempty"` // raw text, folded on the page
}

// BandView says the Live traffic band is showing for an environment: while a
// canary runs and for ten minutes after it ends.
type BandView struct {
	Stable     string     `json:"stable"`  // the version that took the rest of the traffic
	Canary     string     `json:"canary"`  // the version the canary carried
	Outcome    string     `json:"outcome"` // running, stopped or finished
	EndedAt    *time.Time `json:"endedAt,omitempty"`
	RouteKey   string     `json:"routeKey"`
	ServiceKey string     `json:"serviceKey"`
}

type EnvView struct {
	Name        string           `json:"name"`
	URL         string           `json:"url,omitempty"`
	ArgoCDURL   string           `json:"argocdURL,omitempty"`
	Version     string           `json:"version"`
	Status      string           `json:"status"` // healthy, canary, paused, failed, degraded, starting, unknown
	StatusText  string           `json:"statusText"`
	Pods        PodsView         `json:"pods"`
	SettledAt   *time.Time       `json:"settledAt,omitempty"`
	ActiveSince *time.Time       `json:"activeSince,omitempty"`
	Canary      *CanaryView      `json:"canary,omitempty"`
	Traffic     []TrafficSegment `json:"traffic,omitempty"`
	Band        *BandView        `json:"band,omitempty"`
	Checks      *ChecksView      `json:"checks,omitempty"`
	NextCanary  *PlanView        `json:"nextCanary,omitempty"`
	Actions     []ActionView     `json:"actions"`
	Errors      []ErrorView      `json:"errors"`
	Activity    []EventView      `json:"activity"`
	ErrorDemo   *DemoView        `json:"errorDemo,omitempty"`
}

type CommitView struct {
	SHA     string    `json:"sha"`
	Subject string    `json:"subject"`
	Date    time.Time `json:"date"`
	URL     string    `json:"url"`
}

type ChangesView struct {
	Commits []CommitView `json:"commits"`
	// Releases is set instead of Commits' entries when the builds carry
	// changelogs; it lists each release between the two builds, newest first.
	Releases   []ReleaseView `json:"releases,omitempty"`
	CompareURL string        `json:"compareURL,omitempty"`
	Error      *ErrorView    `json:"error,omitempty"`
}

type PromoteView struct {
	Version string `json:"version"`
	Label   string `json:"label"`
}

// LinkView sits between two neighbouring environments: what the newer one
// has that the older one lacks, and Promote when it can act.
type LinkView struct {
	From    string       `json:"from"` // the environment the change flows from
	To      string       `json:"to"`
	Same    bool         `json:"same"`
	Note    string       `json:"note,omitempty"` // with Same, which version both run; during a canary, the canary's
	Changes *ChangesView `json:"changes,omitempty"`
	Promote *PromoteView `json:"promote,omitempty"`
	Hint    string       `json:"hint,omitempty"` // why Promote is not offered, when it will be
}

type AppView struct {
	Name  string     `json:"name"`
	Envs  []EnvView  `json:"envs"`
	Links []LinkView `json:"links"`
}

// --- canary steps ---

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
			view := StepView{Kind: "pause", Label: "you"}
			if d, ok := parseRolloutDuration(pause.Duration); ok {
				secs := int64(d / time.Second)
				view.Seconds = &secs
				view.Label = shortDuration(d)
			}
			steps = append(steps, view)
		case step["analysis"] != nil:
			steps = append(steps, StepView{Kind: "analysis", Label: "checks"})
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

// shortDuration writes 60s as "1m", 90s as "90s", 2h as "2h".
func shortDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d >= time.Minute && d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
	return strconv.Itoa(int(d/time.Second)) + "s"
}

func spokenDuration(d time.Duration) string {
	switch {
	case d >= time.Hour && d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + " h"
	case d >= time.Minute && d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + " min"
	}
	return strconv.Itoa(int(d/time.Second)) + " s"
}

// planView describes the steps a future canary will take, such as
// "10% to 100%, 1 min a step". The summary leaves out the pace when the
// pauses differ.
func planView(steps []StepView) *PlanView {
	if len(steps) == 0 {
		return nil
	}
	plan := &PlanView{Steps: steps}
	var first, last *int32
	var pace *int64
	mixed := false
	for _, st := range steps {
		if st.Weight != nil {
			if first == nil {
				first = st.Weight
			}
			last = st.Weight
		}
		if st.Seconds != nil {
			if pace != nil && *pace != *st.Seconds {
				mixed = true
			}
			pace = st.Seconds
		}
	}
	if first != nil {
		plan.Summary = fmt.Sprintf("%d%% to %d%%", *first, *last)
		if pace != nil && !mixed {
			plan.Summary += ", " + spokenDuration(time.Duration(*pace)*time.Second) + " a step"
		}
	}
	return plan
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

// --- health checks ---

// MetricConfig says how one analysis metric reads on the page. The portal
// cannot guess units from a Prometheus query, so each metric the page may show
// is labelled and given a format in the config.
type MetricConfig struct {
	Label  string `json:"label"`
	Format string `json:"format"` // percent (a 0-1 fraction), milliseconds (seconds in), number
}

var metricFormats = map[string]bool{"percent": true, "milliseconds": true, "number": true}

func (m MetricConfig) convert(v float64) float64 {
	switch m.Format {
	case "percent":
		return v * 100
	case "milliseconds":
		return v * 1000
	}
	return v
}

func (m MetricConfig) unit() string {
	switch m.Format {
	case "percent":
		return "%"
	case "milliseconds":
		return " ms"
	}
	return ""
}

func (m MetricConfig) text(display float64) string {
	abs := math.Abs(display)
	var s string
	switch {
	case abs >= 100 || display == math.Trunc(display):
		s = strconv.FormatFloat(display, 'f', 0, 64)
	case abs >= 10:
		s = strconv.FormatFloat(display, 'f', 1, 64)
	default:
		s = strconv.FormatFloat(display, 'f', 2, 64)
	}
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s + m.unit()
}

func (m MetricConfig) label(name string) string {
	if m.Label != "" {
		return m.Label
	}
	s := strings.ReplaceAll(name, "-", " ")
	if s == "" {
		return name
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var conditionPattern = regexp.MustCompile(`^\s*result\[0\]\s*(>=|<=|>|<)\s*(-?[0-9.]+(?:[eE][-+]?[0-9]+)?)\s*$`)

var opWords = map[string]string{">=": "at least", ">": "above", "<=": "at most", "<": "under"}

// parseCondition reads the success conditions this portal's apps use. Anything
// else yields no threshold, which the page shows as no "needs" line.
func parseCondition(cond string) (op string, limit float64, ok bool) {
	m := conditionPattern.FindStringSubmatch(cond)
	if m == nil {
		return "", 0, false
	}
	v, err := strconv.ParseFloat(m[2], 64)
	return m[1], v, err == nil
}

// readingValue parses a Prometheus result such as "[0.996]" or "0.996".
func readingValue(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	var arr []float64
	if err := json.Unmarshal([]byte(raw), &arr); err == nil {
		if len(arr) == 0 {
			return 0, false
		}
		return arr[0], true
	}
	v, err := strconv.ParseFloat(raw, 64)
	return v, err == nil
}

func buildCheckRow(name, condition string, mr *metricResult, cfg MetricConfig) CheckRow {
	row := CheckRow{Name: name, Label: cfg.label(name), Points: []PointView{}}
	op, limit, hasLimit := parseCondition(condition)
	if hasLimit {
		d := cfg.convert(limit)
		row.Threshold, row.Op = &d, op
		row.Need = opWords[op] + " " + cfg.text(d)
	}
	ms := mr.Measurements
	if len(ms) > 24 {
		ms = ms[len(ms)-24:]
	}
	seenValue := false
	for _, m := range ms {
		v, ok := readingValue(m.Value)
		switch {
		case ok:
			seenValue = true
			state := "pass"
			if m.Phase == "Failed" {
				state = "fail"
			}
			row.Points = append(row.Points, PointView{Value: cfg.convert(v), State: state})
		case !seenValue && m.Phase == "Error":
			// A canary that has not served traffic yet returns no samples.
			// That is expected for the first readings, not a fault.
			row.Points = append(row.Points, PointView{State: "nodata"})
		default:
			row.Points = append(row.Points, PointView{State: "error"})
		}
	}
	row.Reading, row.State = "no data yet", "nodata"
	if n := len(row.Points); n > 0 {
		last := row.Points[n-1]
		switch last.State {
		case "pass", "fail":
			row.Reading, row.State = cfg.text(last.Value), last.State
		case "error":
			row.Reading, row.State = "unreadable", "error"
		}
	}
	if mr.Phase == "Failed" {
		row.State = "fail"
	}
	return row
}

// metricResult mirrors one entry of an AnalysisRun's metricResults.
type metricResult = struct {
	Name         string        `json:"name"`
	Phase        string        `json:"phase"`
	Message      string        `json:"message"`
	Measurements []Measurement `json:"measurements"`
}

func buildChecks(ar *AnalysisRun, live bool, version string, metrics map[string]MetricConfig) *ChecksView {
	if ar == nil || len(ar.Status.MetricResults) == 0 {
		return nil
	}
	conditions := map[string]string{}
	for _, m := range ar.Spec.Metrics {
		conditions[m.Name] = m.SuccessCondition
	}
	cv := &ChecksView{Live: live, Version: version, Rows: []CheckRow{}}
	var latest *time.Time
	for i := range ar.Status.MetricResults {
		mr := &ar.Status.MetricResults[i]
		cv.Rows = append(cv.Rows, buildCheckRow(mr.Name, conditions[mr.Name], mr, metrics[mr.Name]))
		for _, m := range mr.Measurements {
			t := m.FinishedAt
			if t == nil {
				t = m.StartedAt
			}
			if t != nil && (latest == nil || t.After(*latest)) {
				latest = t
			}
		}
	}
	cv.At = latest
	if latest == nil {
		t := ar.Metadata.CreationTimestamp
		cv.At = &t
	}
	return cv
}

// --- environments ---

type deployFailure struct {
	Version string
	Raw     string
}

// envInput is everything buildEnvView needs, already read from the cluster.
type envInput struct {
	Config       *EnvConfig
	Rollout      *Rollout
	Versions     map[string]string // pod template hash -> version
	Run          *AnalysisRun
	Events       []Event
	Metrics      map[string]MetricConfig
	DeployFailed *deployFailure // the last deploy did not finish
	RollbackTo   string         // an earlier version this environment can return to, if any
	Previous     string         // the version the last rollout replaced, if it was a different one
	Broken       string         // a version broken on purpose for the error demo, which never takes all traffic
	Now          time.Time
	Argo         string
}

func buildEnvView(in envInput) EnvView {
	ro := in.Rollout
	v := EnvView{
		Name: in.Config.Name, URL: in.Config.URL, ArgoCDURL: in.Argo,
		Version: in.Versions[ro.Status.StableRS],
		Pods:    PodsView{Total: ro.Status.Replicas, Ready: ro.Status.ReadyReplicas},
		Actions: []ActionView{}, Errors: []ErrorView{}, Activity: []EventView{},
	}
	if v.Version == "" {
		v.Version = "unknown"
	}
	for _, c := range ro.Status.Conditions {
		if c.Type == "Progressing" && c.Reason == "NewReplicaSetAvailable" {
			t := c.LastUpdateTime
			v.SettledAt = &t
		}
	}

	running := inProgress(ro)
	canaryVersion := ""
	if running {
		canaryVersion = in.Versions[ro.Status.CurrentPodHash]
		if canaryVersion == "" {
			canaryVersion = "the new version"
		}
	}
	var steps []StepView
	if ro.Spec.Strategy.Canary != nil {
		steps = parseSteps(ro.Spec.Strategy.Canary.Steps)
	}

	weight := canaryWeight(ro, steps, running)
	switch {
	case running && ro.Status.Abort:
		v.Status = "failed"
		v.StatusText = "Canary failed · " + v.Version + " serves all traffic"
	case running && ro.Spec.Paused:
		v.Status = "paused"
		v.StatusText = fmt.Sprintf("Canary paused at %d%%", weight)
	case running:
		v.Status = "canary"
		v.StatusText = fmt.Sprintf("Canary at %d%% · %s keeps %d%%", weight, v.Version, 100-weight)
	case ro.Status.Phase == "Healthy":
		v.Status, v.StatusText = "healthy", "Healthy"
	case ro.Status.Phase == "Degraded":
		v.Status, v.StatusText = "degraded", "Degraded"
	case ro.Status.Phase == "Progressing" || ro.Status.Phase == "Paused":
		v.Status, v.StatusText = "starting", "Starting up"
	default:
		v.Status, v.StatusText = "unknown", "Status unknown"
	}

	if running {
		cv := &CanaryView{From: v.Version, To: canaryVersion, Weight: weight, StepCount: len(steps),
			Paused: ro.Spec.Paused, Failed: ro.Status.Abort}
		idx := stepIndex(ro)
		cv.StepNumber = min(idx+1, len(steps))
		cv.Steps = make([]StepView, len(steps))
		copy(cv.Steps, steps)
		for i := range cv.Steps {
			switch {
			case i < idx:
				cv.Steps[i].State = "done"
			case i == idx && !ro.Status.Abort:
				cv.Steps[i].State = "current"
			default:
				cv.Steps[i].State = "next"
			}
		}
		for _, pc := range ro.Status.PauseConditions {
			if pc.Reason != "CanaryPauseStep" || idx >= len(steps) {
				continue
			}
			if s := steps[idx].Seconds; s != nil {
				end := pc.StartTime.Add(time.Duration(*s) * time.Second)
				cv.NextStepAt = &end
			} else {
				cv.WaitingOnYou = true
			}
		}
		v.Canary = cv
		v.Band = bandView(v.Version, canaryVersion, true, ro, in.Now)
		if !ro.Status.Abort && weight > 0 {
			v.Traffic = trafficSegments(v.Version, canaryVersion, weight)
		}
	} else {
		v.NextCanary = planView(steps)
		if in.Previous != "" {
			v.Band = bandView(in.Previous, v.Version, false, ro, in.Now)
		}
	}

	checksVersion := v.Version
	if running {
		checksVersion = canaryVersion
	}
	v.Checks = buildChecks(in.Run, running && !ro.Status.Abort, checksVersion, in.Metrics)

	if running && ro.Status.Abort {
		v.Errors = append(v.Errors, canaryFailure(ro, canaryVersion, v.Version, v.Checks))
	}
	if f := in.DeployFailed; f != nil {
		v.Errors = append(v.Errors, deployError(in.Config.Name, f))
	}
	v.Actions = envActions(in, running)
	v.Activity = activity(in.Events, 6, v.Version)
	if running {
		v.Activity = activity(in.Events, 6, canaryVersion)
	}
	return v
}

// bandView decides whether the Live traffic band shows. A canary that is
// still running always shows; an ended one shows for bandLinger.
func bandView(stable, canary string, running bool, ro *Rollout, now time.Time) *BandView {
	b := &BandView{Stable: stable, Canary: canary, Outcome: "running", EndedAt: rolloutEnded(ro), RouteKey: trafficRouteKey(ro), ServiceKey: trafficServiceKey(ro)}
	switch {
	case running && !ro.Status.Abort:
		b.EndedAt = nil
		return b
	case running:
		b.Outcome = "stopped"
	default:
		b.Outcome, b.Stable = "finished", canary
	}
	if b.EndedAt == nil || now.Sub(*b.EndedAt) > bandLinger {
		return nil
	}
	return b
}

func canaryWeight(ro *Rollout, steps []StepView, running bool) int32 {
	switch {
	case !running || ro.Status.Abort:
		return 0
	case ro.Status.Canary.Weights != nil:
		return ro.Status.Canary.Weights.Canary.Weight
	}
	// Without traffic routing, the weight is the last setWeight reached.
	var w int32
	for i := 0; i < len(steps) && i < stepIndex(ro); i++ {
		if steps[i].Weight != nil {
			w = *steps[i].Weight
		}
	}
	return w
}

// trafficSegments omits a segment that carries nothing: a zero-width slice
// would still draw as a sliver.
func trafficSegments(stable, canary string, canaryWeight int32) []TrafficSegment {
	var out []TrafficSegment
	if canaryWeight < 100 {
		out = append(out, TrafficSegment{Version: stable, Percent: 100 - canaryWeight})
	}
	if canaryWeight > 0 {
		out = append(out, TrafficSegment{Version: canary, Percent: canaryWeight, Canary: true})
	}
	return out
}

func canaryFailure(ro *Rollout, canary, stable string, checks *ChecksView) ErrorView {
	e := ErrorView{Headline: fmt.Sprintf("%s was rolled back. %s serves all traffic.", canary, stable)}
	if checks != nil {
		for _, r := range checks.Rows {
			if r.State == "fail" {
				e.Headline = fmt.Sprintf("%s failed its health checks and was rolled back: %s was %s", canary, strings.ToLower(r.Label), r.Reading)
				if r.Need != "" {
					e.Headline += ", needs " + r.Need
				}
				e.Headline += "."
				break
			}
		}
	}
	e.Detail = strings.TrimSpace(ro.Status.Message)
	return e
}

func deployError(env string, f *deployFailure) ErrorView {
	e := ErrorView{Headline: "The last deploy to " + env + " did not finish.", Detail: strings.TrimSpace(f.Raw)}
	raw := strings.ToLower(f.Raw)
	switch {
	case strings.Contains(raw, "could not read username"), strings.Contains(raw, "authentication"), strings.Contains(raw, "permission denied"):
		e.Headline = "The last deploy to " + env + " could not push to GitHub: no GitHub credentials are set up for deploys."
	case strings.Contains(raw, "not found") && strings.Contains(raw, "image"):
		e.Headline = "The last deploy to " + env + " could not find its image."
	}
	return e
}

// envActions lists exactly the buttons that would act right now. Rollout
// actions are offered only when planAction accepts them, so the page can
// never show a button the server would refuse.
func envActions(in envInput, running bool) []ActionView {
	ro := in.Rollout
	can := func(a RolloutAction) bool { _, err := planAction(a, ro); return err == nil }
	out := []ActionView{}
	canary := in.Versions[ro.Status.CurrentPodHash]
	if canary == "" {
		canary = "the new version"
	}
	stable := in.Versions[ro.Status.StableRS]
	broken := func(v string) bool { return in.Broken != "" && v == in.Broken }
	if can(ActionPause) {
		out = append(out, ActionView{ID: string(ActionPause), Label: "Pause"})
	}
	if can(ActionResume) {
		out = append(out, ActionView{ID: string(ActionResume), Label: "Resume"})
	}
	if can(ActionSkip) {
		out = append(out, ActionView{ID: string(ActionSkip), Label: "Next step now"})
	}
	if can(ActionPromoteFull) && !broken(canary) {
		out = append(out, ActionView{ID: string(ActionPromoteFull), Label: "Send all traffic to " + canary,
			Confirm: "Send all traffic to " + canary + " now, skipping the remaining steps?"})
	}
	if can(ActionAbort) {
		out = append(out, ActionView{ID: string(ActionAbort), Label: "Abort", Danger: true,
			Confirm: "Abort the canary? All traffic goes back to " + stable + "."})
	}
	if can(ActionRetry) && !broken(canary) {
		out = append(out, ActionView{ID: string(ActionRetry), Label: "Retry " + canary,
			Confirm: "Retry the canary of " + canary + " from the first step?"})
	}
	if f := in.DeployFailed; f != nil && !running && !broken(f.Version) {
		out = append(out, ActionView{ID: "retry-deploy", Label: "Retry the deploy", Version: f.Version})
	}
	if in.RollbackTo != "" && !running {
		out = append(out, ActionView{ID: "rollback", Label: "Roll back to " + in.RollbackTo, Version: in.RollbackTo,
			Confirm: "Roll " + in.Config.Name + " back to " + in.RollbackTo + "?"})
	}
	return out
}

var rolloutStepEvent = regexp.MustCompile(`^Rollout step (\d+)/(\d+) completed \((setWeight|pause): ?([^)]*)\)`)

// friendlyEvent rewrites the Rollout controller's event text in the page's
// words; anything it does not know is shown as the controller wrote it.
func friendlyEvent(e Event, canary string) string {
	if m := rolloutStepEvent.FindStringSubmatch(e.Message); m != nil {
		switch m[3] {
		case "setWeight":
			return "Traffic moved: " + m[4] + "% to " + canary
		case "pause":
			if m[4] == "" {
				return "Waiting for you"
			}
			return "Waiting " + m[4]
		}
	}
	switch e.Reason {
	case "RolloutAborted":
		return "Canary aborted"
	case "RolloutCompleted":
		return "Rollout finished"
	}
	return e.Message
}

func activity(events []Event, limit int, canary string) []EventView {
	sortEvents(events)
	out := []EventView{}
	for i := len(events) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, EventView{Time: events[i].when(), Message: friendlyEvent(events[i], canary)})
	}
	return out
}

// sortEvents puts events oldest first. Several steps often finish within one
// second, or one read of the Rollout, so events that share a time keep the
// order they came in: the step log's is the order it saw them, and the API
// server lists events by name, which the controller's recorder makes from the
// time it first sent each one.
func sortEvents(events []Event) {
	sort.SliceStable(events, func(i, j int) bool { return events[i].when().Before(events[j].when()) })
}

// --- images ---

// imageVersion turns an image reference into something a person recognises:
// the tag when the reference has one, else a name found from the digest, else
// a short digest.
func imageVersion(image string, byDigest map[string]string) string {
	name, digest, hasDigest := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		return name[i+1:]
	}
	if hasDigest {
		if v, ok := byDigest[digest]; ok && v != "" {
			return v
		}
		short := strings.TrimPrefix(digest, "sha256:")
		if len(short) > 12 {
			short = short[:12]
		}
		return "sha256:" + short
	}
	return name
}

func imageDigest(image string) string {
	_, d, _ := strings.Cut(image, "@")
	return d
}

// podSet is one of a Rollout's ReplicaSets.
type podSet struct {
	Hash      string
	Image     string
	Revision  int
	CreatedAt time.Time
}

// replicaSetsOf returns the Rollout's own ReplicaSets, newest revision first.
func replicaSetsOf(rollout string, sets []ReplicaSet) []podSet {
	var out []podSet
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
		rev, _ := strconv.Atoi(rs.Metadata.Annotations["rollout.argoproj.io/revision"])
		out = append(out, podSet{Hash: hash, Image: rs.Spec.Template.Spec.Containers[0].Image, Revision: rev, CreatedAt: rs.Metadata.CreationTimestamp})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Revision > out[j].Revision })
	return out
}

// rollbackVersion is the newest earlier version the environment ran, which a
// person may return to. The ReplicaSets that Argo Rollouts keeps are the
// history, so no other record is needed.
func rollbackVersion(ro *Rollout, sets []podSet, versions map[string]string) string {
	current := versions[ro.Status.StableRS]
	for _, ps := range sets {
		if ps.Hash == ro.Status.StableRS || ps.Hash == ro.Status.CurrentPodHash {
			continue
		}
		if v := versions[ps.Hash]; v != "" && v != current && !strings.HasPrefix(v, "sha256:") {
			return v
		}
	}
	return ""
}

// previousVersion is the version the environment ran before its current one,
// or "" when the last rollout did not change the version.
func previousVersion(ro *Rollout, sets []podSet, versions map[string]string) string {
	current := versions[ro.Status.StableRS]
	for _, ps := range sets { // newest revision first
		if ps.Hash == ro.Status.StableRS {
			continue
		}
		v := versions[ps.Hash]
		if v == "" || v == current || strings.HasPrefix(v, "sha256:") {
			return ""
		}
		return v
	}
	return ""
}

// --- deploys through the pipeline ---

func freightTime(f *Freight) time.Time {
	if f.DiscoveredAt != nil {
		return *f.DiscoveredAt
	}
	return f.Metadata.CreationTimestamp
}

func sortFreightNewestFirst(items []Freight) {
	sort.SliceStable(items, func(i, j int) bool { return freightTime(&items[i]).After(freightTime(&items[j])) })
}

func freightByDigest(items []Freight) map[string]string {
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

// availableTo mirrors the pipeline's rule for which build an environment may
// take: straight from the source, verified in an upstream environment, or
// manually approved. The pipeline has the final say and refuses the rest.
func availableTo(f *Freight, st *Stage) bool {
	if _, ok := f.Status.ApprovedFor[st.Metadata.Name]; ok {
		return true
	}
	for _, rf := range st.Spec.RequestedFreight {
		if rf.Sources.Direct {
			return true
		}
		for _, up := range rf.Sources.Stages {
			if _, ok := f.Status.VerifiedIn[up]; ok && soaked(f, up, rf.Sources.RequiredSoakTime) {
				return true
			}
		}
	}
	return false
}

// clock is replaced by tests.
var clock = time.Now

// soaked reports whether the build has run in the upstream environment for
// the soak time the pipeline requires; the pipeline's webhook refuses a
// promotion before then, so the page must not offer the button earlier.
func soaked(f *Freight, upstream, required string) bool {
	need, err := time.ParseDuration(required)
	if required == "" || (err == nil && need <= 0) {
		return true
	}
	if err != nil {
		return false
	}
	var done struct {
		Longest string `json:"longestSoak"`
	}
	if raw, ok := f.Status.VerifiedIn[upstream]; ok {
		_ = json.Unmarshal(raw, &done)
	}
	if d, err := time.ParseDuration(done.Longest); err == nil && d >= need {
		return true
	}
	var cur struct {
		Since *time.Time `json:"since"`
	}
	if raw, ok := f.Status.CurrentlyIn[upstream]; ok {
		_ = json.Unmarshal(raw, &cur)
	}
	return cur.Since != nil && clock().Sub(*cur.Since) >= need
}

// deployableFreight finds the build of a version that the environment may
// take now.
func deployableFreight(items []Freight, st *Stage, version string) *Freight {
	for i := range items {
		f := &items[i]
		if len(f.Images) > 0 && f.Images[0].Tag == version && availableTo(f, st) {
			return f
		}
	}
	return nil
}

func freightVersion(items []Freight, name string) string {
	for _, f := range items {
		if f.Metadata.Name == name && len(f.Images) > 0 {
			return f.Images[0].Tag
		}
	}
	return ""
}

// failedDeploy reports the stage's last deploy when it did not finish.
func failedDeploy(st *Stage, items []Freight) *deployFailure {
	lp := st.Status.LastPromotion
	if lp == nil || lp.Status == nil {
		return nil
	}
	switch lp.Status.Phase {
	case "Errored", "Failed", "Aborted":
		return &deployFailure{Version: freightVersion(items, lp.Freight.Name), Raw: lp.Status.Message}
	}
	return nil
}

// linkView decides what sits between two neighbouring environments.
func linkView(from, to *EnvView, newest, oldest string, changes *ChangesView, freight *Freight, toBusy bool) LinkView {
	l := LinkView{From: from.Name, To: to.Name, Changes: changes, Same: newest == oldest}
	fromSettled := from.Canary == nil && from.Status == "healthy"
	switch {
	case l.Same && from.Canary != nil:
		l.Changes = nil
		l.Note = from.Name + "'s canary is " + newest + ", which " + to.Name + " already runs."
	case l.Same:
		l.Changes = nil
		l.Note = from.Name + " and " + to.Name + " both run " + newest + "."
	case from.Canary != nil && !from.Canary.Failed:
		l.Hint = "Promote appears after " + from.Name + " passes its checks."
	case fromSettled && freight == nil:
		l.Hint = from.Version + " is not cleared for " + to.Name + " yet."
	}
	if fromSettled && to.Canary == nil && !toBusy && freight != nil {
		l.Promote = &PromoteView{Version: from.Version, Label: "Promote " + from.Version + " to " + to.Name}
	}
	return l
}

// pickAnalysisRunName prefers the run the Rollout points at, then the newest
// run for the current revision (the pointer is cleared once a rollout
// finishes).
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
