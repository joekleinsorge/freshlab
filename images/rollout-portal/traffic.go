package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TrafficConfig says where the live traffic view reads from. Without it the
// page shows versions and set weights only.
type TrafficConfig struct {
	GatewayNamespace string `json:"gatewayNamespace"`
	GatewaySelector  string `json:"gatewaySelector"`
	PrometheusURL    string `json:"prometheusURL"`
	LokiURL          string `json:"lokiURL"`
}

// bandLinger is how long the Live traffic band stays after a canary ends, so
// a rollback lands in view.
const bandLinger = 10 * time.Minute

// Traffic reads the three places that know where requests go: the gateway's
// own counters (now), Prometheus (history and latency) and Loki (requests).
type Traffic struct {
	gateway *Gateway
	prom    *Prometheus
	loki    *Loki
	shares  *ttlCache[[]SharePoint]
	p95     *ttlCache[map[string]float64]
	recent  *ttlCache[[]RequestLine]
}

func NewTraffic(g *Gateway, p *Prometheus, l *Loki) *Traffic {
	return &Traffic{gateway: g, prom: p, loki: l, shares: newTTLCache[[]SharePoint](5 * time.Second),
		p95: newTTLCache[map[string]float64](5 * time.Second), recent: newTTLCache[[]RequestLine](1500 * time.Millisecond)}
}

type SideView struct {
	Service string   `json:"service"`
	Rate    float64  `json:"rate"`              // requests per second
	Share   float64  `json:"share"`             // of the requests the gateway took in, 0 to 1
	Success *float64 `json:"success,omitempty"` // nil when it served nothing
	P95MS   *float64 `json:"p95Ms,omitempty"`
}

type CheckMark struct {
	T    int64 `json:"t"` // Unix milliseconds
	Pass bool  `json:"pass"`
}

type RecentRequest struct {
	Time       time.Time `json:"time"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS int       `json:"durationMs"`
	Role       string    `json:"role"` // stable or canary
}

// DetailView is what the band adds to the numbers: history and requests.
type DetailView struct {
	From    int64           `json:"from"` // Unix milliseconds, the chart's left edge
	To      int64           `json:"to"`
	History []SharePoint    `json:"history"`
	Set     []SharePoint    `json:"set"` // the weight the rollout set, as it changed
	Checks  []CheckMark     `json:"checks"`
	Recent  []RecentRequest `json:"recent"`
	Errors  []string        `json:"errors"`
}

type EnvTraffic struct {
	Env           string      `json:"env"`
	Total         float64     `json:"total"` // requests per second into this environment
	Stable        *SideView   `json:"stable,omitempty"`
	Canary        *SideView   `json:"canary,omitempty"`
	Detail        *DetailView `json:"detail,omitempty"`
	Message       string      `json:"message,omitempty"` // why there are no numbers
	GatewayStatus string      `json:"gatewayStatus,omitempty"`
	RouteKey      string      `json:"routeKey,omitempty"`
}

type TrafficResponse struct {
	Enabled       bool         `json:"enabled"`
	Warm          bool         `json:"warm"` // the gateway has been read twice, so rates mean something
	GatewayStatus string       `json:"gatewayStatus,omitempty"`
	Envs          []EnvTraffic `json:"envs"`
	Time          time.Time    `json:"time"`
}

// rateWindow smooths the 2 s reads over ten seconds, so the numbers move
// with the traffic without jittering.
const rateWindow = 10 * time.Second

func side(r map[serviceKey]Reading, key serviceKey, total float64) *SideView {
	reading := r[key]
	v := &SideView{Service: key.Service, Rate: reading.Rate}
	if total > 0 {
		v.Share = reading.Rate / total
	}
	if reading.Rate > 0 {
		ok := 1 - reading.Failed/reading.Rate
		v.Success = &ok
	}
	return v
}

func (s *Server) handleTraffic(w http.ResponseWriter, r *http.Request) {
	app := s.cfg.findApp(r.PathValue("app"))
	if app == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "That app is not in the portal's config."})
		return
	}
	resp := TrafficResponse{Enabled: s.traffic != nil, Envs: []EnvTraffic{}, Time: s.now()}
	if s.traffic == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	detail := map[string]bool{}
	for _, name := range strings.Split(r.URL.Query().Get("detail"), ",") {
		detail[name] = true
	}
	s.traffic.gateway.Touch()
	readings, warm := s.traffic.gateway.Window(rateWindow)
	resp.Warm = warm
	switch {
	case warm:
		resp.GatewayStatus = "measured"
	case s.traffic.gateway.unavailable():
		resp.GatewayStatus = "unavailable"
	default:
		resp.GatewayStatus = "warming"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	envs := make([]EnvTraffic, len(app.Environments))
	var wg sync.WaitGroup
	for i := range app.Environments {
		wg.Add(1)
		go func() {
			defer wg.Done()
			envs[i] = s.envTraffic(ctx, &app.Environments[i], readings, detail[app.Environments[i].Name])
		}()
	}
	wg.Wait()
	resp.Envs = envs
	writeJSON(w, http.StatusOK, resp)
}

func trafficRouteKey(ro *Rollout) string {
	return fmt.Sprintf("%s/%s/%s/%t", ro.Metadata.UID, ro.Status.StableRS, ro.Status.CurrentPodHash, ro.Status.Abort)
}

func (s *Server) envTraffic(ctx context.Context, env *EnvConfig, readings map[serviceKey]Reading, wantDetail bool) EnvTraffic {
	out := EnvTraffic{Env: env.Name}
	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(env.Namespace, env.Rollout), &ro); err != nil {
		out.Message = "The cluster did not answer for " + env.Name + "."
		return out
	}
	c := ro.Spec.Strategy.Canary
	if c == nil || c.StableService == "" || c.CanaryService == "" {
		out.Message = "This rollout does not route traffic through a gateway."
		return out
	}
	stable := serviceKey{env.Namespace, c.StableService}
	canary := serviceKey{env.Namespace, c.CanaryService}
	out.RouteKey = trafficRouteKey(&ro)
	if wantDetail {
		since := s.steps.RouteSince(env.Namespace, env.Rollout, &ro)
		if since == nil {
			out.GatewayStatus = "warming"
		} else {
			fresh, ready := s.traffic.gateway.WindowSince(rateWindow, *since)
			if !ready || (!inProgress(&ro) || ro.Status.Abort) && fresh[canary].Rate > 0 {
				out.GatewayStatus = "warming"
			} else {
				readings = fresh
			}
		}
	}
	out.Total = readings[stable].Rate + readings[canary].Rate
	out.Stable = side(readings, stable, out.Total)
	out.Canary = side(readings, canary, out.Total)
	if wantDetail {
		out.Detail = s.detail(ctx, env, &ro, c.StableService, c.CanaryService)
		s.traffic.fillP95(ctx, env.Namespace, out.Stable, out.Canary, &out.Detail.Errors)
	}
	return out
}

func (t *Traffic) fillP95(ctx context.Context, ns string, stable, canary *SideView, errs *[]string) {
	if t.prom == nil {
		return
	}
	p95, err := t.p95.get(ns+"/"+stable.Service+"/"+canary.Service, func() (map[string]float64, error) {
		return t.prom.P95(ctx, ns, stable.Service, canary.Service)
	})
	if err != nil {
		*errs = append(*errs, "Latency is unavailable: "+err.Error())
		return
	}
	for _, sv := range []*SideView{stable, canary} {
		if v, ok := p95[sv.Service]; ok {
			sv.P95MS = &v
		}
	}
}

// window is the span the history chart covers: from just before the canary's
// first analysis to the moment it ended, or now while it runs.
func bandWindow(ro *Rollout, run *AnalysisRun, now time.Time) (time.Time, time.Time) {
	start := now.Add(-10 * time.Minute)
	if run != nil && !run.Metadata.CreationTimestamp.IsZero() {
		start = run.Metadata.CreationTimestamp.Add(-time.Minute)
	}
	if limit := now.Add(-30 * time.Minute); start.Before(limit) {
		start = limit
	}
	end := now
	if ended := rolloutEnded(ro); ended != nil && ended.Add(time.Minute).Before(now) {
		end = ended.Add(time.Minute)
	}
	if !end.After(start) {
		start = end.Add(-10 * time.Minute)
	}
	return start, end
}

// rolloutEnded is when the last canary ended, or nil while one runs. A
// promoted canary ends when its Completed condition turns True, the moment
// the stable Service switches to the new version. Progressing only reads
// NewReplicaSetAvailable once the old ReplicaSet has scaled down, after the
// canary's scale-down delay (30 s by default), which left the band off the
// page and the chart sliding for that long.
func rolloutEnded(ro *Rollout) *time.Time {
	if ro.Status.Abort && ro.Status.AbortedAt != nil {
		return ro.Status.AbortedAt
	}
	if inProgress(ro) {
		return nil
	}
	for _, c := range ro.Status.Conditions {
		if c.Type == "Completed" && c.Status == "True" {
			t := c.LastTransitionTime
			return &t
		}
	}
	return nil
}

func (s *Server) detail(ctx context.Context, env *EnvConfig, ro *Rollout, stable, canary string) *DetailView {
	d := &DetailView{History: []SharePoint{}, Set: []SharePoint{}, Checks: []CheckMark{}, Recent: []RecentRequest{}, Errors: []string{}}
	now := s.now()
	run := s.analysisRunFor(ctx, env, ro)
	start, end := bandWindow(ro, run, now)
	d.From, d.To = start.UnixMilli(), end.UnixMilli()
	d.Checks = checkMarks(run)
	d.Set = s.setWeights(ctx, env, ro, start, end)

	var wg sync.WaitGroup
	var errs [2]string
	if s.traffic.prom != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			step := max(15*time.Second, (end.Sub(start) / 90).Round(15*time.Second))
			// Whole steps keep the cache key stable between two polls.
			key := env.Namespace + "/" + stable + "/" + canary + "/" + start.Truncate(step).String() + "/" + end.Truncate(step).String()
			pts, err := s.traffic.shares.get(key, func() ([]SharePoint, error) {
				return s.traffic.prom.Share(ctx, env.Namespace, stable, canary, start, end, step)
			})
			if err != nil {
				errs[0] = "History is unavailable: " + err.Error()
				return
			}
			d.History = promotedShare(pts, ro)
		}()
	}
	if s.traffic.loki != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := s.traffic.recent.get(env.Namespace+"/"+stable+"/"+canary, func() ([]RequestLine, error) {
				return s.traffic.loki.Recent(ctx, env.Namespace, []string{stable, canary}, 12, 5*time.Minute)
			})
			if err != nil {
				errs[1] = "Recent requests are unavailable: " + err.Error()
				return
			}
			for _, row := range rows {
				role := "stable"
				if row.Service == canary {
					role = "canary"
				}
				d.Recent = append(d.Recent, RecentRequest{Time: row.Time, Method: row.Method, Path: row.Path,
					Status: row.Status, DurationMS: row.DurationMS, Role: role})
			}
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != "" {
			d.Errors = append(d.Errors, e)
		}
	}
	return d
}

// analysisRunFor finds the canary's analysis run the way the page's health
// checks do.
func (s *Server) analysisRunFor(ctx context.Context, env *EnvConfig, ro *Rollout) *AnalysisRun {
	if ro.Status.CurrentPodHash == "" {
		return nil
	}
	var runs AnalysisRunList
	path := "/apis/argoproj.io/v1alpha1/namespaces/" + env.Namespace + "/analysisruns?labelSelector=" +
		url.QueryEscape("rollouts-pod-template-hash="+ro.Status.CurrentPodHash)
	if err := s.kube.Get(ctx, path, &runs); err != nil {
		return nil
	}
	name := pickAnalysisRunName(ro, runs.Items)
	for i := range runs.Items {
		if runs.Items[i].Metadata.Name == name {
			return &runs.Items[i]
		}
	}
	return nil
}

// checkMarks turns the analysis run's measurements into one mark per check:
// a check passes when every metric measured at that point passed.
func checkMarks(run *AnalysisRun) []CheckMark {
	marks := []CheckMark{}
	if run == nil {
		return marks
	}
	n := 0
	for _, mr := range run.Status.MetricResults {
		n = max(n, len(mr.Measurements))
	}
	for i := 0; i < n; i++ {
		var at *time.Time
		pass, seen := true, false
		for _, mr := range run.Status.MetricResults {
			if i >= len(mr.Measurements) {
				continue
			}
			m := mr.Measurements[i]
			// An Error measurement means the metric had no data yet, which
			// says nothing about the canary; only a verdict makes a mark.
			if m.Phase == "Running" || m.Phase == "" || m.Phase == "Error" || m.Phase == "Pending" {
				continue
			}
			seen = true
			if m.Phase != "Successful" {
				pass = false
			}
			t := m.FinishedAt
			if t == nil {
				t = m.StartedAt
			}
			if t != nil && (at == nil || t.After(*at)) {
				at = t
			}
		}
		if seen && at != nil {
			marks = append(marks, CheckMark{T: at.UnixMilli(), Pass: pass})
		}
	}
	return marks
}

// promotedShare corrects the history after a canary was promoted. At the end
// the stable Service starts pointing at the new version and the canary
// Service stops receiving traffic, so its share would drain to zero over the
// one-minute rate window just as the new version takes everything. Every
// point from the promotion on is the new version's whole share.
func promotedShare(pts []SharePoint, ro *Rollout) []SharePoint {
	ended := rolloutEnded(ro)
	if ended == nil || ro.Status.Abort {
		return pts
	}
	out := make([]SharePoint, len(pts))
	for i, p := range pts {
		if p.T >= ended.UnixMilli() {
			p.Share = 1
		}
		out[i] = p
	}
	return out
}

// setWeights reads the weights the rollout set from its steps: each finished
// setWeight step, and the abort or completion that ends them. The steps are
// the portal's own record, and the Rollout's Events for any time it was not
// watching. Only the last canary in the window counts: a step after an end
// starts a new canary from 0, and the end before it was the old version's.
func (s *Server) setWeights(ctx context.Context, env *EnvConfig, ro *Rollout, start, end time.Time) []SharePoint {
	var list EventList
	path := "/api/v1/namespaces/" + env.Namespace + "/events?fieldSelector=" +
		url.QueryEscape("involvedObject.kind=Rollout,involvedObject.name="+env.Rollout)
	out := []SharePoint{}
	if err := s.kube.Get(ctx, path, &list); err != nil {
		list.Items = nil
	}
	events := s.steps.Merge(env.Namespace, env.Rollout, list.Items)
	sortEvents(events)
	ended := false
	for _, e := range events {
		at := e.when()
		if at.Before(start) || at.After(end) {
			continue
		}
		switch m := rolloutStepEvent.FindStringSubmatch(e.Message); {
		case m != nil && m[3] == "setWeight":
			if w, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(m[4]), "%")); err == nil {
				if ended {
					out, ended = out[:0], false
				}
				out = append(out, SharePoint{T: at.UnixMilli(), Share: float64(w) / 100})
			}
		case e.Reason == "RolloutAborted":
			out, ended = append(out, SharePoint{T: at.UnixMilli(), Share: 0}), true
		case e.Reason == "RolloutCompleted":
			out, ended = append(out, SharePoint{T: at.UnixMilli(), Share: 1}), true
		}
	}
	return out
}
