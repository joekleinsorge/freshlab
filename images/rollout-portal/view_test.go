package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var demoMetrics = map[string]MetricConfig{
	"success-rate": {Label: "Success rate", Format: "percent"},
	"p95-latency":  {Label: "p95 latency", Format: "milliseconds"},
}

var demoEnv = &EnvConfig{Name: "dev", Namespace: "rollout-demo-dev", Rollout: "rollout-demo"}

func mustRollout(t *testing.T, raw string) *Rollout {
	t.Helper()
	var ro Rollout
	if err := json.Unmarshal([]byte(raw), &ro); err != nil {
		t.Fatal(err)
	}
	return &ro
}

func mustRun(t *testing.T, raw string) *AnalysisRun {
	t.Helper()
	var ar AnalysisRun
	if err := json.Unmarshal([]byte(raw), &ar); err != nil {
		t.Fatal(err)
	}
	return &ar
}

const demoSteps = `[{"setWeight":10},{"pause":{"duration":"60s"}},{"setWeight":25},{"pause":{"duration":"60s"}},
  {"setWeight":50},{"pause":{"duration":"60s"}},{"setWeight":75},{"pause":{"duration":"60s"}},{"setWeight":100}]`

// idleRollout is the live dev Rollout of Dec 22: finished, on 1.0.0.
func idleRollout(t *testing.T) *Rollout {
	return mustRollout(t, `{"metadata":{"name":"rollout-demo"},
	  "spec":{"replicas":2,"strategy":{"canary":{"steps":`+demoSteps+`}}},
	  "status":{"phase":"Healthy","currentStepIndex":9,"currentPodHash":"h100","stableRS":"h100","replicas":2,"readyReplicas":2,
	    "conditions":[{"type":"Progressing","reason":"NewReplicaSetAvailable","lastUpdateTime":"2026-12-11T13:54:50Z"}]}}`)
}

func canaryRollout(t *testing.T, weight int, abort, paused bool) *Rollout {
	ro := mustRollout(t, `{"metadata":{"name":"rollout-demo"},
	  "spec":{"replicas":2,"strategy":{"canary":{"steps":`+demoSteps+`}}},
	  "status":{"phase":"Paused","currentStepIndex":3,"currentPodHash":"h110","stableRS":"h100","replicas":3,"readyReplicas":3,
	    "pauseConditions":[{"reason":"CanaryPauseStep","startTime":"2026-12-22T12:00:00Z"}],
	    "canary":{"weights":{"canary":{"weight":25,"podTemplateHash":"h110"},"stable":{"weight":75,"podTemplateHash":"h100"}}}}}`)
	ro.Status.Canary.Weights.Canary.Weight = int32(weight)
	ro.Status.Abort, ro.Spec.Paused = abort, paused
	return ro
}

var versions = map[string]string{"h100": "1.0.0", "h110": "1.1.0", "h090": "0.9.0"}

func actionIDs(v EnvView) []string {
	ids := []string{}
	for _, a := range v.Actions {
		ids = append(ids, a.ID)
	}
	return ids
}

func sameIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Intent: "Buttons appear only when they act: Pause or Resume, Next step now,
// Send all traffic, Abort during a canary; Retry after a failed canary or
// deploy; Roll back when an earlier version exists. No disabled buttons."
func TestButtonsAppearOnlyWhenTheyAct(t *testing.T) {
	failedDeploy := &deployFailure{Version: "1.1.0", Raw: "x"}
	cases := []struct {
		name     string
		in       envInput
		want     []string
		wantNone []string
	}{
		{"idle with nothing earlier", envInput{Rollout: idleRollout(t)}, nil, []string{"pause", "skip", "abort", "retry", "rollback"}},
		{"idle with an earlier version", envInput{Rollout: idleRollout(t), RollbackTo: "0.9.0"}, []string{"rollback"}, []string{"abort", "pause"}},
		{"canary running", envInput{Rollout: canaryRollout(t, 25, false, false)}, []string{"pause", "skip", "promote-full", "abort"}, []string{"resume", "retry", "rollback"}},
		{"canary paused by a person", envInput{Rollout: canaryRollout(t, 25, false, true)}, []string{"resume", "skip", "promote-full", "abort"}, []string{"pause"}},
		{"canary failed", envInput{Rollout: canaryRollout(t, 0, true, false), RollbackTo: "0.9.0"}, []string{"retry"}, []string{"abort", "skip", "rollback"}},
		{"deploy failed", envInput{Rollout: idleRollout(t), DeployFailed: failedDeploy}, []string{"retry-deploy"}, []string{"abort"}},
	}
	for _, c := range cases {
		c.in.Config, c.in.Versions, c.in.Metrics = demoEnv, versions, demoMetrics
		v := buildEnvView(c.in)
		got := actionIDs(v)
		for _, id := range c.want {
			if !contains(got, id) {
				t.Errorf("%s: missing %s in %v", c.name, id, got)
			}
		}
		for _, id := range c.wantNone {
			if contains(got, id) {
				t.Errorf("%s: %s offered in %v", c.name, id, got)
			}
		}
		// Every rollout button must be one the server accepts right now.
		for _, a := range v.Actions {
			if a.ID == "retry-deploy" || a.ID == "rollback" {
				continue
			}
			if _, err := planAction(RolloutAction(a.ID), c.in.Rollout); err != nil {
				t.Errorf("%s: %s is offered but refused: %v", c.name, a.ID, err)
			}
		}
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestRollbackNeedsNothingWhileACanaryRuns(t *testing.T) {
	in := envInput{Config: demoEnv, Rollout: canaryRollout(t, 25, false, false), Versions: versions, RollbackTo: "0.9.0"}
	if ids := actionIDs(buildEnvView(in)); contains(ids, "rollback") {
		t.Errorf("rollback offered during a canary, where Abort is the way back: %v", ids)
	}
}

// Intent: "Traffic split only during a canary, zero-width sliver fixed; idle
// shows the next canary's steps."
func TestTrafficShowsOnlyDuringACanaryAndHasNoZeroSegment(t *testing.T) {
	idle := buildEnvView(envInput{Config: demoEnv, Rollout: idleRollout(t), Versions: versions, Metrics: demoMetrics})
	if len(idle.Traffic) != 0 || idle.Canary != nil {
		t.Errorf("idle page has a traffic split: %+v", idle.Traffic)
	}
	if idle.NextCanary == nil || idle.NextCanary.Summary != "10% to 100%, 1 min a step" || len(idle.NextCanary.Steps) != 9 {
		t.Errorf("idle must show the next canary's steps: %+v", idle.NextCanary)
	}

	running := buildEnvView(envInput{Config: demoEnv, Rollout: canaryRollout(t, 25, false, false), Versions: versions, Metrics: demoMetrics})
	if len(running.Traffic) != 2 || running.Traffic[0].Version != "1.0.0" || running.Traffic[0].Percent != 75 ||
		running.Traffic[1].Version != "1.1.0" || running.Traffic[1].Percent != 25 || !running.Traffic[1].Canary {
		t.Errorf("traffic = %+v", running.Traffic)
	}
	if running.NextCanary != nil {
		t.Error("the next-canary plan shows while a canary runs")
	}

	for weight, wantSegments := range map[int]int{0: 0, 100: 1} {
		v := buildEnvView(envInput{Config: demoEnv, Rollout: canaryRollout(t, weight, false, false), Versions: versions})
		for _, seg := range v.Traffic {
			if seg.Percent <= 0 {
				t.Errorf("weight %d draws a zero-width segment: %+v", weight, v.Traffic)
			}
		}
		if len(v.Traffic) != wantSegments {
			t.Errorf("weight %d: traffic %+v", weight, v.Traffic)
		}
	}

	failed := buildEnvView(envInput{Config: demoEnv, Rollout: canaryRollout(t, 25, true, false), Versions: versions})
	if len(failed.Traffic) != 0 {
		t.Errorf("a failed canary gets no traffic: %+v", failed.Traffic)
	}
}

func TestCanaryStepsMarkDoneCurrentAndNext(t *testing.T) {
	v := buildEnvView(envInput{Config: demoEnv, Rollout: canaryRollout(t, 25, false, false), Versions: versions})
	states := ""
	for _, s := range v.Canary.Steps {
		states += s.State[:1]
	}
	if states != "dddcnnnnn" || v.Canary.StepNumber != 4 || v.Canary.NextStepAt == nil {
		t.Errorf("steps %s, number %d, next at %v", states, v.Canary.StepNumber, v.Canary.NextStepAt)
	}
	if want := time.Date(2026, 12, 22, 12, 1, 0, 0, time.UTC); !v.Canary.NextStepAt.Equal(want) {
		t.Errorf("next step at %v, want %v", v.Canary.NextStepAt, want)
	}
	if v.StatusText != "Canary at 25% · 1.0.0 keeps 75%" {
		t.Errorf("status = %q", v.StatusText)
	}
}

const liveRun = `{"metadata":{"name":"rollout-demo-894454fd5-2.1","creationTimestamp":"2026-12-11T13:51:06Z"},
 "spec":{"metrics":[{"name":"success-rate","successCondition":"result[0] >= 0.95"},{"name":"p95-latency","successCondition":"result[0] < 0.5"}]},
 "status":{"phase":"Successful","metricResults":[
  {"name":"success-rate","phase":"Successful","measurements":[
    {"phase":"Error","value":"","finishedAt":"2026-12-11T13:51:36Z"},
    {"phase":"Successful","value":"[1]","finishedAt":"2026-12-11T13:51:46Z"},
    {"phase":"Successful","value":"[1]","finishedAt":"2026-12-11T13:52:16Z"}]},
  {"name":"p95-latency","phase":"Successful","measurements":[
    {"phase":"Error","value":"","finishedAt":"2026-12-11T13:51:36Z"},
    {"phase":"Successful","value":"[0.00475]","finishedAt":"2026-12-11T13:51:46Z"},
    {"phase":"Successful","value":"[0.004750000000000001]","finishedAt":"2026-12-11T13:52:16Z"}]}]}}`

// Intent: "Health checks as plain rows with units and thresholds from a
// per-metric label and format in config.json".
func TestHealthRowsReadInPlainUnitsFromConfig(t *testing.T) {
	v := buildEnvView(envInput{Config: demoEnv, Rollout: idleRollout(t), Versions: versions, Metrics: demoMetrics, Run: mustRun(t, liveRun)})
	rows := v.Checks.Rows
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	success, latency := rows[0], rows[1]
	if success.Label != "Success rate" || success.Reading != "100%" || success.Need != "at least 95%" || success.State != "pass" {
		t.Errorf("success row = %+v", success)
	}
	if latency.Label != "p95 latency" || latency.Reading != "4.75 ms" || latency.Need != "under 500 ms" || latency.State != "pass" {
		t.Errorf("latency row = %+v", latency)
	}
	if success.Threshold == nil || *success.Threshold != 95 || latency.Threshold == nil || *latency.Threshold != 500 {
		t.Errorf("thresholds must be in display units: %v %v", success.Threshold, latency.Threshold)
	}
}

// Intent: "first 'no data yet' readings shown as such": the empty first
// reading is not a failure and not a red dot.
func TestFirstEmptyReadingsAreNoDataYet(t *testing.T) {
	run := mustRun(t, `{"spec":{"metrics":[{"name":"success-rate","successCondition":"result[0] >= 0.95"}]},
	  "status":{"phase":"Running","metricResults":[{"name":"success-rate","phase":"Running","measurements":[
	    {"phase":"Error","value":""},{"phase":"Error","value":""}]}]}}`)
	row := buildChecks(run, true, "1.1.0", demoMetrics).Rows[0]
	if row.Reading != "no data yet" || row.State != "nodata" {
		t.Errorf("row = %+v", row)
	}
	for _, p := range row.Points {
		if p.State != "nodata" {
			t.Errorf("point %+v", p)
		}
	}

	// An empty reading after real ones is a fault, not a quiet start.
	run.Status.MetricResults[0].Measurements = []Measurement{
		{Phase: "Successful", Value: "[0.99]"}, {Phase: "Error", Value: ""}}
	if row := buildChecks(run, true, "1.1.0", demoMetrics).Rows[0]; row.State != "error" || row.Reading == "no data yet" {
		t.Errorf("a later empty reading: %+v", row)
	}
}

func TestFailedReadingShowsTheNumberAndTheNeed(t *testing.T) {
	run := mustRun(t, `{"spec":{"metrics":[{"name":"success-rate","successCondition":"result[0] >= 0.95"}]},
	  "status":{"phase":"Failed","metricResults":[{"name":"success-rate","phase":"Failed","measurements":[
	    {"phase":"Successful","value":"[0.99]"},{"phase":"Failed","value":"[0.7142857]"}]}]}}`)
	row := buildChecks(run, false, "1.2.0", demoMetrics).Rows[0]
	if row.Reading != "71.4%" || row.State != "fail" || row.Need != "at least 95%" {
		t.Errorf("row = %+v", row)
	}
}

// Intent: "idle rows name their canary".
func TestIdleChecksNameTheirCanary(t *testing.T) {
	v := buildEnvView(envInput{Config: demoEnv, Rollout: idleRollout(t), Versions: versions, Metrics: demoMetrics, Run: mustRun(t, liveRun)})
	if v.Checks.Live || v.Checks.Version != "1.0.0" || v.Checks.At == nil || !v.Checks.At.Equal(time.Date(2026, 12, 11, 13, 52, 16, 0, time.UTC)) {
		t.Errorf("checks = %+v", v.Checks)
	}
	running := buildEnvView(envInput{Config: demoEnv, Rollout: canaryRollout(t, 25, false, false), Versions: versions, Metrics: demoMetrics, Run: mustRun(t, liveRun)})
	if !running.Checks.Live || running.Checks.Version != "1.1.0" {
		t.Errorf("running checks = %+v", running.Checks)
	}
}

func TestMetricFormats(t *testing.T) {
	pct, ms, num := MetricConfig{Format: "percent"}, MetricConfig{Format: "milliseconds"}, MetricConfig{Format: "number"}
	for _, c := range []struct {
		cfg  MetricConfig
		in   float64
		want string
	}{
		{pct, 0.996, "99.6%"}, {pct, 1, "100%"}, {pct, 0.95, "95%"}, {pct, 0.714, "71.4%"},
		{ms, 0.00475, "4.75 ms"}, {ms, 0.5, "500 ms"}, {ms, 0.0123, "12.3 ms"}, {ms, 1.5, "1500 ms"},
		{num, 3, "3"}, {num, 0.126, "0.13"},
	} {
		if got := c.cfg.text(c.cfg.convert(c.in)); got != c.want {
			t.Errorf("%s %v = %q, want %q", c.cfg.Format, c.in, got, c.want)
		}
	}
	if got := (MetricConfig{}).label("p95-latency"); got != "P95 latency" {
		t.Errorf("fallback label = %q", got)
	}
	for in, want := range map[string]string{"result[0] >= 0.95": "at least", "result[0] < 0.5": "under", "foo": ""} {
		op, _, ok := parseCondition(in)
		if opWords[op] != want || ok != (want != "") {
			t.Errorf("%q -> %q %v", in, op, ok)
		}
	}
}

// Intent: "Errors get a plain headline, raw text folded."
func TestErrorsGetAPlainHeadlineAndKeepRawText(t *testing.T) {
	raw := `step "task-1::push" met error threshold of 1: error executing cmd [/usr/bin/git push origin HEAD:main]: fatal: could not read Username for 'https://github.com': No such device or address`
	v := buildEnvView(envInput{Config: demoEnv, Rollout: idleRollout(t), Versions: versions, Metrics: demoMetrics,
		DeployFailed: &deployFailure{Version: "1.0.0", Raw: raw}})
	if len(v.Errors) != 1 {
		t.Fatalf("errors = %+v", v.Errors)
	}
	e := v.Errors[0]
	if e.Headline != "The last deploy to dev could not push to GitHub: no GitHub credentials are set up for deploys." || e.Detail != raw {
		t.Errorf("error = %+v", e)
	}
	if strings.Contains(e.Headline, "git push") || strings.Contains(e.Headline, "task-1") {
		t.Errorf("headline leaks raw text: %q", e.Headline)
	}
	generic := deployError("dev", &deployFailure{Raw: "something odd"})
	if generic.Headline != "The last deploy to dev did not finish." || generic.Detail != "something odd" {
		t.Errorf("generic = %+v", generic)
	}
}

func TestFailedCanaryHeadlineNamesTheFailedCheck(t *testing.T) {
	run := mustRun(t, `{"spec":{"metrics":[{"name":"success-rate","successCondition":"result[0] >= 0.95"}]},
	  "status":{"phase":"Failed","metricResults":[{"name":"success-rate","phase":"Failed","measurements":[
	    {"phase":"Failed","value":"[0.71]"}]}]}}`)
	ro := canaryRollout(t, 25, true, false)
	ro.Status.Message = "RolloutAborted: Rollout aborted update to revision 4: Metric \"success-rate\" assessed Failed due to failed (1) > failureLimit (0)"
	v := buildEnvView(envInput{Config: demoEnv, Rollout: ro, Versions: versions, Metrics: demoMetrics, Run: run})
	if v.Status != "failed" || len(v.Errors) != 1 {
		t.Fatalf("status %s errors %+v", v.Status, v.Errors)
	}
	want := "1.1.0 failed its health checks and was rolled back: success rate was 71%, needs at least 95%."
	if v.Errors[0].Headline != want || v.Errors[0].Detail != ro.Status.Message {
		t.Errorf("error = %+v", v.Errors[0])
	}
}

// Intent: "Where a version runs comes from live Rollouts" and "Roll back when
// an earlier version exists".
func TestRollbackTargetIsTheNewestEarlierVersion(t *testing.T) {
	sets := replicaSetsOf("rollout-demo", []ReplicaSet{
		rs("h090", "1", "other/demo:0.9.0@sha256:a"), rs("h100", "2", "other/demo:1.0.0@sha256:b"), rs("h110", "3", "other/demo:1.1.0@sha256:c"),
	})
	if len(sets) != 3 || sets[0].Hash != "h110" {
		t.Fatalf("sets = %+v", sets)
	}
	ro := idleRollout(t)
	ro.Status.StableRS, ro.Status.CurrentPodHash = "h110", "h110"
	if got := rollbackVersion(ro, sets, versions); got != "1.0.0" {
		t.Errorf("rollback = %q, want 1.0.0", got)
	}
	only := replicaSetsOf("rollout-demo", []ReplicaSet{rs("h110", "1", "other/demo:1.1.0@sha256:c")})
	if got := rollbackVersion(ro, only, versions); got != "" {
		t.Errorf("a first release has nothing to roll back to, got %q", got)
	}
	if got := replicaSetsOf("other-rollout", []ReplicaSet{rs("h110", "1", "x")}); len(got) != 0 {
		t.Errorf("another rollout's ReplicaSet counted: %+v", got)
	}
}

func rs(hash, revision, image string) ReplicaSet {
	var r ReplicaSet
	r.Metadata.Labels = map[string]string{"rollouts-pod-template-hash": hash}
	r.Metadata.Annotations = map[string]string{"rollout.argoproj.io/revision": revision}
	r.Metadata.OwnerReferences = []OwnerReference{{Kind: "Rollout", Name: "rollout-demo"}}
	r.Spec.Template.Spec.Containers = []struct {
		Image string `json:"image"`
	}{{Image: image}}
	return r
}

func TestImageVersion(t *testing.T) {
	byDigest := map[string]string{"sha256:abc": "1.2.0"}
	for in, want := range map[string]string{
		"ghcr.io/x/demo@sha256:abc":                   "1.2.0",
		"ghcr.io/x/demo:1.0.0@sha256:fff":             "1.0.0",
		"localhost:5000/demo:2.0":                     "2.0",
		"localhost:5000/demo@sha256:0123456789abcdef": "sha256:0123456789ab",
	} {
		if got := imageVersion(in, byDigest); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestParseStepsReadsLabels(t *testing.T) {
	steps := parseSteps(rolloutFixture(t).Spec.Strategy.Canary.Steps)
	if len(steps) != 5 || steps[0].Label != "10%" || steps[1].Label != "1m" || steps[3].Label != "you" || steps[3].Seconds != nil {
		t.Errorf("steps = %+v", steps)
	}
}

// Intent: "a 'What changed' column between neighbours holding Promote when
// allowed".
func TestPromoteOnlyWhenItActs(t *testing.T) {
	settled := EnvView{Name: "dev", Version: "1.1.0", Status: "healthy"}
	prod := EnvView{Name: "prod", Version: "1.0.0", Status: "healthy"}
	freight := &Freight{}
	if l := linkView(&settled, &prod, "1.1.0", "1.0.0", nil, freight, false); l.Promote == nil || l.Promote.Label != "Promote 1.1.0 to prod" {
		t.Errorf("settled dev with a cleared version: %+v", l)
	}
	if l := linkView(&settled, &prod, "1.1.0", "1.0.0", nil, nil, false); l.Promote != nil || !strings.Contains(l.Hint, "not cleared") {
		t.Errorf("an uncleared version: %+v", l)
	}
	if l := linkView(&settled, &prod, "1.1.0", "1.0.0", nil, freight, true); l.Promote != nil {
		t.Errorf("a deploy to prod is already running: %+v", l)
	}
	same := EnvView{Name: "prod", Version: "1.1.0", Status: "healthy"}
	if l := linkView(&settled, &same, "1.1.0", "1.1.0", &ChangesView{}, nil, false); l.Promote != nil || !l.Same || l.Changes != nil {
		t.Errorf("same version: %+v", l)
	}
	canary := EnvView{Name: "dev", Version: "1.0.0", Status: "canary", Canary: &CanaryView{To: "1.1.0"}}
	if l := linkView(&canary, &prod, "1.1.0", "1.0.0", nil, freight, false); l.Promote != nil || l.Hint != "Promote appears after dev passes its checks." {
		t.Errorf("dev mid-canary: %+v", l)
	}
	busyProd := EnvView{Name: "prod", Version: "1.0.0", Status: "canary", Canary: &CanaryView{To: "1.1.0"}}
	if l := linkView(&settled, &busyProd, "1.1.0", "1.0.0", nil, freight, false); l.Promote != nil {
		t.Errorf("prod mid-canary: %+v", l)
	}
}

// Intent: the approved shop demo needs verified prod Freight before the first upgrade, even when both environments already serve the bootstrap image.
func TestShopBootstrapPromotesOnlyUntilProdRegistersFreight(t *testing.T) {
	var freight Freight
	if err := json.Unmarshal([]byte(`{
	  "metadata":{"name":"shop-web-bootstrap"},
	  "images":[{"repoURL":"ghcr.io/joekleinsorge/shop-web","tag":"1.0.1"}],
	  "status":{"verifiedIn":{"dev":{"longestSoak":"2m"}}}
	}`), &freight); err != nil {
		t.Fatal(err)
	}
	var target Stage
	if err := json.Unmarshal([]byte(`{
	  "metadata":{"name":"prod","namespace":"kargo-shop-web"},
	  "spec":{"requestedFreight":[{"sources":{"stages":["dev"],"requiredSoakTime":"2m"}}]}
	}`), &target); err != nil {
		t.Fatal(err)
	}
	envs := []EnvView{{Name: "dev", Version: "1.0.1", Status: "healthy"}, {Name: "prod", Version: "1.0.1", Status: "healthy"}}
	app := &AppConfig{Name: "shop-web", Project: "kargo-shop-web"}
	s := &Server{}
	link := func() LinkView {
		return s.link(context.Background(), app, []envData{{}, {stage: &target}}, envs, 0, []Freight{freight})
	}
	if got := link(); got.Promote == nil || got.Promote.Version != "1.0.1" || !got.Same || got.Changes != nil {
		t.Errorf("empty prod Stage should offer the cleared bootstrap even with no version changes: %+v", got)
	}
	if err := json.Unmarshal([]byte(`{"status":{"freightHistory":[{"items":{"Warehouse/shop-web":{"name":"shop-web-bootstrap"}}}]}}`), &target); err != nil {
		t.Fatal(err)
	}
	if got := link(); got.Promote != nil || !got.Same {
		t.Errorf("initialized prod Stage must not offer the same bootstrap again: %+v", got)
	}
}

// Intent: a bug fix. While dev rolled back from 1.1.0 to 1.0.0, the version
// prod ran, What changed said "dev and prod both run 1.1.0."
func TestSameLinkNamesTheVersionBothRun(t *testing.T) {
	prod := EnvView{Name: "prod", Version: "1.0.0", Status: "healthy"}
	rollback := EnvView{Name: "dev", Version: "1.1.0", Status: "canary", Canary: &CanaryView{From: "1.1.0", To: "1.0.0", Weight: 10}}
	if l := linkView(&rollback, &prod, "1.0.0", "1.0.0", nil, nil, false); l.Note != "dev's canary is 1.0.0, which prod already runs." {
		t.Errorf("dev rolling back to prod's version: %q", l.Note)
	}
	settled := EnvView{Name: "dev", Version: "1.0.0", Status: "healthy"}
	if l := linkView(&settled, &prod, "1.0.0", "1.0.0", nil, nil, false); l.Note != "dev and prod both run 1.0.0." {
		t.Errorf("dev settled on prod's version: %q", l.Note)
	}
}

func TestActivityIsPlainAndNewestFirst(t *testing.T) {
	t1 := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	got := activity([]Event{
		{Reason: "RolloutStepCompleted", Message: "Rollout step 1/9 completed (setWeight: 10)", LastTimestamp: &t1},
		{Reason: "RolloutStepCompleted", Message: "Rollout step 2/9 completed (pause: 1m)", LastTimestamp: &t2},
	}, 5, "1.1.0")
	if len(got) != 2 || got[0].Message != "Waiting 1m" || got[1].Message != "Traffic moved: 10% to 1.1.0" {
		t.Errorf("activity = %+v", got)
	}
}

// Intent: "Buttons appear only when they act": a build is offered to an
// environment whose pipeline requires a soak only after the upstream
// environment has run it that long (review finding on the demo shop).
func TestPromoteWaitsForRequiredSoak(t *testing.T) {
	since := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	f := &Freight{}
	f.Status.VerifiedIn = map[string]json.RawMessage{"dev": json.RawMessage(`{}`)}
	f.Status.CurrentlyIn = map[string]json.RawMessage{"dev": json.RawMessage(`{"since":"2026-12-27T12:00:00Z"}`)}
	st := &Stage{}
	st.Spec.RequestedFreight = append(st.Spec.RequestedFreight, struct {
		Sources struct {
			Direct           bool     `json:"direct"`
			Stages           []string `json:"stages"`
			RequiredSoakTime string   `json:"requiredSoakTime"`
		} `json:"sources"`
	}{})
	st.Spec.RequestedFreight[0].Sources.Stages = []string{"dev"}
	st.Spec.RequestedFreight[0].Sources.RequiredSoakTime = "2m"
	defer func(c func() time.Time) { clock = c }(clock)

	clock = func() time.Time { return since.Add(90 * time.Second) }
	if availableTo(f, st) {
		t.Error("offered the build 90 seconds into a 2 minute soak")
	}
	clock = func() time.Time { return since.Add(2 * time.Minute) }
	if !availableTo(f, st) {
		t.Error("withheld the build after its soak completed")
	}
	f.Status.CurrentlyIn = nil
	f.Status.VerifiedIn["dev"] = json.RawMessage(`{"longestSoak":"3m0s"}`)
	if !availableTo(f, st) {
		t.Error("withheld a build that completed a longer soak earlier")
	}
}
