// Command rollout-portal is a small desktop page for steering an app's
// progressive deliveries: each environment's version, health, pods and Argo
// Rollouts canary, what changed between neighbouring environments, and the
// controls that can act right now.
//
// Rollout actions patch the Rollout. Promoting or rolling back asks the
// deploy pipeline to commit the new version to Git, so Git stays the record of
// what is deployed. The page itself never names the pipeline.
//
// With -auth=none (Freshlab's setting: a home lab with no login) every
// visitor may act, and actions are attributed to the client address. With
// -auth=proxy it trusts an oauth2-proxy's X-Forwarded-* user and group
// headers instead; only use that when nothing else can reach the pod.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var buildVersion = "dev"

//go:embed static
var staticFiles embed.FS

// Config lists the apps the portal may show and act on. Nothing outside it is
// reachable, whatever the ServiceAccount could otherwise read.
type Config struct {
	ArgoCDURL string         `json:"argocdURL"`
	Traffic   *TrafficConfig `json:"traffic,omitempty"`
	Apps      []AppConfig    `json:"apps"`
}

type AppConfig struct {
	Name    string `json:"name"`
	Project string `json:"project"` // namespace of the deploy pipeline that promotes this app
	// Repo and SourcePath say where the app's source lives, for "What
	// changed"; Image is the registry repository its builds are pushed to.
	Repo         string                  `json:"repo"`
	SourcePath   string                  `json:"sourcePath"`
	Image        string                  `json:"image"`
	Metrics      map[string]MetricConfig `json:"metrics"`
	Environments []EnvConfig             `json:"environments"`
	// ErrorDemo names a build that is broken on purpose, for Inject errors.
	ErrorDemo *ErrorDemoConfig `json:"errorDemo,omitempty"`
}

type EnvConfig struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"` // where its Rollout runs
	Rollout   string `json:"rollout"`
	ArgoCDApp string `json:"argocdApp,omitempty"`
	URL       string `json:"url,omitempty"`
}

var (
	dnsName     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	repoName    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	imageRef    = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$`)
	versionName = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`)
)

func validName(s string) bool { return len(s) <= 253 && dnsName.MatchString(s) }

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(cfg.Apps) == 0 {
		return nil, errors.New("config lists no apps")
	}
	if t := cfg.Traffic; t != nil {
		for _, u := range []string{t.PrometheusURL, t.LokiURL} {
			if parsed, err := url.Parse(u); u != "" && (err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || parsed.Host == "") {
				return nil, fmt.Errorf("traffic: %q is not an http(s) address", u)
			}
		}
		if !validName(t.GatewayNamespace) || t.GatewaySelector == "" {
			return nil, errors.New("traffic needs the gateway's namespace and a label selector for its pods")
		}
	}
	seen := map[string]bool{}
	for _, app := range cfg.Apps {
		if seen[app.Name] {
			return nil, fmt.Errorf("app %q is listed twice", app.Name)
		}
		seen[app.Name] = true
		if !validName(app.Name) || !validName(app.Project) || len(app.Environments) == 0 {
			return nil, fmt.Errorf("app %q needs a name, a pipeline project and at least one environment", app.Name)
		}
		if app.Repo != "" && (!repoName.MatchString(app.Repo) || strings.Contains(app.SourcePath, "..")) {
			return nil, fmt.Errorf("app %q: repo must be owner/name and sourcePath must stay inside it", app.Name)
		}
		if app.Image != "" && !imageRef.MatchString(app.Image) {
			return nil, fmt.Errorf("app %q: image %q is not a registry repository", app.Name, app.Image)
		}
		for name, m := range app.Metrics {
			if !metricFormats[m.Format] {
				return nil, fmt.Errorf("app %q: metric %q needs a format of percent, milliseconds or number", app.Name, name)
			}
		}
		for _, env := range app.Environments {
			if !validName(env.Name) || !validName(env.Namespace) || !validName(env.Rollout) {
				return nil, fmt.Errorf("app %q: environment %q needs a name, namespace and rollout", app.Name, env.Name)
			}
		}
		if app.ErrorDemo != nil {
			if err := app.ErrorDemo.validate(&app); err != nil {
				return nil, fmt.Errorf("app %q: errorDemo %w", app.Name, err)
			}
		}
	}
	return &cfg, nil
}

func (c *Config) findApp(name string) *AppConfig {
	for i := range c.Apps {
		if c.Apps[i].Name == name {
			return &c.Apps[i]
		}
	}
	return nil
}

func (c *Config) find(app, env string) (*AppConfig, *EnvConfig) {
	for i := range c.Apps {
		if c.Apps[i].Name != app {
			continue
		}
		for j := range c.Apps[i].Environments {
			if c.Apps[i].Environments[j].Name == env {
				return &c.Apps[i], &c.Apps[i].Environments[j]
			}
		}
		return &c.Apps[i], nil
	}
	return nil, nil
}

// --- authentication ---

type User struct {
	Name   string
	Groups []string
}

type ctxKey struct{}

// Auth decides who a request acts as.
//
//   - "none": no login. The user is "anonymous" plus the client address, for
//     the audit log and Events only.
//   - "proxy": trust oauth2-proxy's headers (it strips client-supplied copies
//     before setting its own) and require RequiredGroup if set.
type Auth struct {
	Mode          string
	RequiredGroup string
}

// clientAddress is the original client as the Gateway reports it. It is
// only used to label actions, never to grant anything.
func clientAddress(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		first, _, _ := strings.Cut(xff, ",")
		return strings.TrimSpace(first)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a Auth) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		if a.Mode == "none" {
			u := User{Name: "anonymous (" + clientAddress(r) + ")"}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
			return
		}
		u := User{Name: firstHeader(r, "X-Forwarded-Email", "X-Forwarded-Preferred-Username", "X-Forwarded-User")}
		for _, g := range strings.Split(r.Header.Get("X-Forwarded-Groups"), ",") {
			if g = strings.TrimSpace(g); g != "" {
				u.Groups = append(u.Groups, g)
			}
		}
		if u.Name == "" {
			http.Error(w, "Sign in through the auth proxy.", http.StatusUnauthorized)
			return
		}
		if a.RequiredGroup != "" && !slices.Contains(u.Groups, a.RequiredGroup) {
			http.Error(w, "Your account is not in the "+a.RequiredGroup+" group.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)))
	})
}

func userFrom(ctx context.Context) User {
	u, _ := ctx.Value(ctxKey{}).(User)
	return u
}

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(r.Header.Get(n)); v != "" {
			return v
		}
	}
	return ""
}

// sameOrigin blocks cross-site requests to the action endpoints. Browsers
// always send Origin on a POST from fetch; the custom header forces a CORS
// preflight that this server never approves.
func sameOrigin(r *http.Request) bool {
	if r.Header.Get("X-Rollout-Portal") != "1" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

// --- server ---

type Server struct {
	cfg  *Config
	kube *Kube
	reg  *Registry
	gh   *GitHub
	// traffic is nil when the config has no traffic section.
	traffic *Traffic
	steps   *StepLog
	demo    *ErrorDemo
	log     *slog.Logger
	pod     string
	now     func() time.Time
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFiles, "static")
	files := http.FileServerFS(static)
	mux.Handle("GET /", files)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"user": userFrom(r.Context()).Name, "version": buildVersion})
	})
	mux.HandleFunc("GET /api/apps", s.handleApps)
	mux.HandleFunc("GET /api/apps/{app}/traffic", s.handleTraffic)
	mux.HandleFunc("POST /api/apps/{app}/envs/{env}/rollout/{action}", s.handleRolloutAction)
	mux.HandleFunc("POST /api/apps/{app}/envs/{env}/deploy", s.handleDeploy)
	mux.HandleFunc("POST /api/apps/{app}/envs/{env}/error-demo", s.handleErrorDemo)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	// The page shows one app (?app=); the picker still needs every name. An
	// unknown or missing name falls back to the first app rather than an
	// empty page.
	chosen := s.cfg.Apps[:1]
	names := make([]string, len(s.cfg.Apps))
	for i, a := range s.cfg.Apps {
		names[i] = a.Name
	}
	if a := s.cfg.findApp(r.URL.Query().Get("app")); a != nil {
		chosen = []AppConfig{*a}
	}
	apps := make([]AppView, len(chosen))
	var wg sync.WaitGroup
	for i := range chosen {
		wg.Add(1)
		go func() {
			defer wg.Done()
			apps[i] = s.collectApp(ctx, &chosen[i])
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps, "names": names, "time": s.now()})
}

// envData is what one environment's live objects say, before it is drawn.
type envData struct {
	cfg      *EnvConfig
	ro       *Rollout
	sets     []podSet
	run      *AnalysisRun
	events   []Event
	stage    *Stage
	err      error // the Rollout could not be read
	stageErr error
	info     map[string]ImageInfo // pod template hash -> image labels
}

func (s *Server) collectApp(ctx context.Context, app *AppConfig) AppView {
	view := AppView{Name: app.Name, Envs: []EnvView{}, Links: []LinkView{}}

	var freight FreightList
	freightErr := s.kube.Get(ctx, kargoPath(app.Project, "freights", ""), &freight)
	sortFreightNewestFirst(freight.Items)
	data := make([]envData, len(app.Environments))
	var wg sync.WaitGroup
	for i := range app.Environments {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := &data[i]
			d.cfg = &app.Environments[i]
			var st Stage
			if d.stageErr = s.kube.Get(ctx, kargoPath(app.Project, "stages", d.cfg.Name), &st); d.stageErr == nil {
				d.stage = &st
			}
			s.collectRollout(ctx, app, d)
		}()
	}
	wg.Wait()

	for i := range data {
		d := &data[i]
		ev := s.envView(app, d, freight.Items, freightErr)
		view.Envs = append(view.Envs, ev)
	}
	for i := 0; i+1 < len(data); i++ {
		view.Links = append(view.Links, s.link(ctx, app, data, view.Envs, i, freight.Items))
	}
	return view
}

func (s *Server) envView(app *AppConfig, d *envData, freight []Freight, freightErr error) EnvView {
	argo := ""
	if d.cfg.ArgoCDApp != "" && s.cfg.ArgoCDURL != "" {
		argo = strings.TrimRight(s.cfg.ArgoCDURL, "/") + "/applications/argocd/" + url.PathEscape(d.cfg.ArgoCDApp)
	}
	if d.err != nil || d.ro == nil {
		return EnvView{Name: d.cfg.Name, URL: d.cfg.URL, ArgoCDURL: argo, Version: "unknown", Status: "unknown",
			StatusText: "Status unknown", Actions: []ActionView{}, Activity: []EventView{},
			Errors: []ErrorView{{Headline: "The cluster did not answer for " + d.cfg.Name + ".", Detail: fmt.Sprint(d.err)}}}
	}
	versions := map[string]string{}
	for _, ps := range d.sets {
		versions[ps.Hash] = d.info[ps.Hash].Version
		if versions[ps.Hash] == "" {
			versions[ps.Hash] = imageVersion(ps.Image, freightByDigest(freight))
		}
	}
	// A build broken on purpose is no version to return to, and returning
	// from it is the end of the error demo, not a release that finished.
	history, broken := versions, ""
	if dm := app.ErrorDemo; dm != nil {
		history, broken = withoutVersion(versions, dm.Version), dm.Version
	}
	in := envInput{Config: d.cfg, Rollout: d.ro, Versions: versions, Run: d.run, Events: d.events,
		Metrics: app.Metrics, Argo: argo, Now: s.now(), Previous: previousVersion(d.ro, d.sets, history), Broken: broken}
	if d.stage != nil {
		in.DeployFailed = failedDeploy(d.stage, freight)
		if rb := rollbackVersion(d.ro, d.sets, history); rb != "" && deployableFreight(freight, d.stage, rb) != nil {
			in.RollbackTo = rb
		}
	}
	ev := buildEnvView(in)
	ev.ActiveSince = s.steps.ActiveSince(d.cfg.Namespace, d.cfg.Rollout, d.ro, d.events, d.sets)
	if dm := app.ErrorDemo; dm != nil && dm.Environment == d.cfg.Name {
		ev.ErrorDemo = s.demo.View(app.Name, d.cfg.Name)
		present := findFreight(freight, dm.freightName(app.Image)) != nil
		if freightErr == nil && demoBlocked(dm, d.cfg.Name, present, d.stage, d.ro, false) == "" {
			ev.Actions = append(ev.Actions, demoAction(dm, d.cfg.Name, ev.Version))
		}
	}
	switch {
	case freightErr != nil:
		ev.Errors = append(ev.Errors, ErrorView{Headline: "Deploys are unavailable right now.", Detail: freightErr.Error()})
	case d.stageErr != nil:
		ev.Errors = append(ev.Errors, ErrorView{Headline: "Deploys are unavailable right now.", Detail: d.stageErr.Error()})
	}
	return ev
}

// link builds what sits between environments i and i+1: the newer build's
// changes over the older one's, and Promote when the older may take it.
func (s *Server) link(ctx context.Context, app *AppConfig, data []envData, envs []EnvView, i int, freight []Freight) LinkView {
	from, to := &envs[i], &envs[i+1]
	newest, oldest := from.Version, to.Version
	headHash := data[i].stableHash()
	if from.Canary != nil {
		newest = from.Canary.To
		headHash = data[i].ro.Status.CurrentPodHash
	}
	var changes *ChangesView
	if newest != oldest && data[i].ro != nil && data[i+1].ro != nil {
		changes = s.changes(ctx, app, data[i+1].info[data[i+1].stableHash()], data[i].info[headHash])
	}
	var promotable *Freight
	target := data[i+1].stage
	// Git can provision an environment before the pipeline has registered
	// any build there. The first promotion still needs to verify that build.
	if target != nil && from.Canary == nil && (newest != oldest || len(target.Status.FreightHistory) == 0) {
		promotable = deployableFreight(freight, target, from.Version)
	}
	busy := target != nil && target.Status.CurrentPromotion != nil && target.Status.CurrentPromotion.Name != ""
	return holdBroken(linkView(from, to, newest, oldest, changes, promotable, busy), newest, app.ErrorDemo)
}

func (d *envData) stableHash() string {
	if d.ro == nil {
		return ""
	}
	return d.ro.Status.StableRS
}

// changes says what changed in the app between two builds. When the newer
// build and every release before it carry a changelog label, it lists those
// releases; otherwise it lists the commits that touched the app's folder.
// When the builds carry no commit, or GitHub does not answer, it says so and
// links to the comparison instead.
func (s *Server) changes(ctx context.Context, app *AppConfig, base, head ImageInfo) *ChangesView {
	if app.Repo == "" {
		return nil
	}
	if base.Revision == "" || head.Revision == "" {
		return &ChangesView{Commits: []CommitView{}, Error: &ErrorView{Headline: "These builds do not say which commit they came from."}}
	}
	cv := &ChangesView{Commits: []CommitView{}, CompareURL: s.gh.CompareURL(app.Repo, base.Revision, head.Revision)}
	if rels := s.releases(ctx, app, base, head); rels != nil {
		cv.Releases = rels
		return cv
	}
	commits, err := s.gh.Changes(ctx, app.Repo, app.SourcePath, base.Revision, head.Revision)
	if err != nil {
		cv.Error = &ErrorView{Headline: "The list of changes could not be loaded.", Detail: err.Error()}
		return cv
	}
	cv.Commits = commits
	return cv
}

// releases lists every release after base's version up to head's, newest
// first, from the changelog labels on their images. It returns nil, so the
// caller falls back to commits, unless head and each release between carry a
// changelog: a gap would hide changes.
//
// A release with no counts of its own (no diffstat label, and GitHub cannot
// compare a private repository) is still listed, and the next release that
// has counts covers it: that release's diff and GitHub count start from the
// last counted release, and its diffstat label must count from there too.
// Falling back to commits instead would show Unknown for a private
// repository, whose commits GitHub does not list to the portal.
func (s *Server) releases(ctx context.Context, app *AppConfig, base, head ImageInfo) []ReleaseView {
	if head.Changelog == "" || s.reg == nil || app.Image == "" {
		return nil
	}
	repo := strings.TrimPrefix(app.Image, "ghcr.io/")
	tags, err := s.reg.Tags(ctx, repo)
	if err != nil {
		return nil
	}
	var versions []string
	for _, t := range tags {
		afterBase, ok1 := semverLess(base.Version, t)
		upToHead, ok2 := semverLess(t, head.Version)
		if ok1 && ok2 && afterBase && (upToHead || t == head.Version) {
			versions = append(versions, t)
		}
	}
	if len(versions) == 0 {
		return nil
	}
	slices.SortFunc(versions, func(a, b string) int {
		if l, _ := semverLess(a, b); l {
			return -1
		}
		return 1
	})
	var out []ReleaseView
	prevRev, prevVersion := base.Revision, base.Version
	uncounted := 0 // how many releases at the end of out wait for counts
	for _, v := range versions {
		info := head
		if v != head.Version {
			if info, err = s.reg.Info(ctx, repo, v); err != nil {
				return nil
			}
		}
		rel, ok := parseRelease(info.Changelog, v)
		if !ok || info.Revision == "" {
			return nil
		}
		rel.Note = info.Note
		rel.DiffURL = s.gh.CompareURL(app.Repo, prevRev, info.Revision)
		d, ok := parseDiffStat(info.DiffStat)
		if !ok {
			var err error
			d, err = s.gh.Diff(ctx, app.Repo, app.SourcePath, prevRev, info.Revision)
			ok = err == nil
		}
		if !ok {
			out = append(out, rel)
			uncounted++
			continue
		}
		rel.Totals, rel.FilesChanged, rel.Additions, rel.Deletions = true, d.Files, d.Additions, d.Deletions
		if uncounted > 0 {
			rel.CountedSince = prevVersion
			for i := len(out) - uncounted; i < len(out); i++ {
				out[i].CountedIn = v
			}
		}
		uncounted = 0
		prevRev, prevVersion = info.Revision, v
		out = append(out, rel)
	}
	slices.Reverse(out)
	return out
}

func (s *Server) collectRollout(ctx context.Context, app *AppConfig, d *envData) {
	sc := d.cfg
	var ro Rollout
	if d.err = s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); d.err != nil {
		return
	}
	var (
		sets   ReplicaSetList
		events EventList
		runs   AnalysisRunList
		wg     sync.WaitGroup
		errs   = make([]error, 3)
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		errs[0] = s.kube.Get(ctx, "/apis/apps/v1/namespaces/"+sc.Namespace+"/replicasets?labelSelector="+
			url.QueryEscape("rollouts-pod-template-hash"), &sets)
	}()
	go func() {
		defer wg.Done()
		errs[1] = s.kube.Get(ctx, "/api/v1/namespaces/"+sc.Namespace+"/events?fieldSelector="+
			url.QueryEscape("involvedObject.kind=Rollout,involvedObject.name="+sc.Rollout), &events)
	}()
	go func() {
		defer wg.Done()
		if ro.Status.CurrentPodHash == "" {
			return
		}
		errs[2] = s.kube.Get(ctx, "/apis/argoproj.io/v1alpha1/namespaces/"+sc.Namespace+"/analysisruns?labelSelector="+
			url.QueryEscape("rollouts-pod-template-hash="+ro.Status.CurrentPodHash), &runs)
	}()
	wg.Wait()
	if d.err = errors.Join(errs...); d.err != nil {
		return
	}
	var run *AnalysisRun
	if name := pickAnalysisRunName(&ro, runs.Items); name != "" {
		for i := range runs.Items {
			if runs.Items[i].Metadata.Name == name {
				run = &runs.Items[i]
			}
		}
		if run == nil {
			var ar AnalysisRun
			if err := s.kube.Get(ctx, "/apis/argoproj.io/v1alpha1/namespaces/"+sc.Namespace+"/analysisruns/"+name, &ar); err == nil {
				run = &ar
			} else if !isNotFound(err) {
				d.err = err
				return
			}
		}
	}
	d.ro, d.run, d.events = &ro, run, s.steps.Merge(sc.Namespace, sc.Rollout, events.Items)
	d.sets = replicaSetsOf(sc.Rollout, sets.Items)
	d.info = map[string]ImageInfo{}
	for _, ps := range d.sets {
		// Only this app's own builds carry labels worth reading; a bootstrap
		// image from another registry is shown by its tag.
		digest := imageDigest(ps.Image)
		if app.Image == "" || digest == "" || !strings.HasPrefix(ps.Image, app.Image) {
			continue
		}
		if info, err := s.reg.Info(ctx, strings.TrimPrefix(app.Image, "ghcr.io/"), digest); err == nil {
			d.info[ps.Hash] = info
		}
	}
}

func rolloutPath(ns, name string) string {
	return "/apis/argoproj.io/v1alpha1/namespaces/" + ns + "/rollouts/" + name
}

func kargoPath(project, resource, name string) string {
	p := "/apis/kargo.akuity.io/v1alpha1/namespaces/" + project + "/" + resource
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	return p
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) (*AppConfig, *EnvConfig, bool) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Cross-site request refused."})
		return nil, nil, false
	}
	app, env := s.cfg.find(r.PathValue("app"), r.PathValue("env"))
	if env == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "That app and environment are not in the portal's config."})
		return nil, nil, false
	}
	return app, env, true
}

func (s *Server) handleRolloutAction(w http.ResponseWriter, r *http.Request) {
	app, sc, ok := s.resolve(w, r)
	if !ok {
		return
	}
	action := RolloutAction(r.PathValue("action"))
	verb, known := actionVerbs[action]
	if !known {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown action."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	user := userFrom(r.Context())
	log := s.log.With("user", user.Name, "app", app.Name, "env", sc.Name, "action", action)

	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); err != nil {
		log.Error("read rollout", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if (action == ActionPromoteFull || action == ActionRetry) && rollsBroken(app, &ro) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": app.ErrorDemo.Version + " is broken on purpose, so it never takes all traffic."})
		return
	}
	patches, err := planAction(action, &ro)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": strings.TrimPrefix(err.Error(), errNotApplicable.Error()+": ")})
		return
	}
	path := rolloutPath(sc.Namespace, sc.Rollout)
	if patches.Spec != nil {
		if err := s.kube.MergePatch(ctx, path, patches.Spec); err != nil {
			log.Error("patch rollout", "err", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
	}
	if patches.Status != nil {
		if err := s.kube.MergePatch(ctx, path+"/status", patches.Status); err != nil {
			log.Error("patch rollout status", "err", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
	}
	log.Info("rollout action applied")
	s.recordEvent(ctx, &ro, "PortalAction", user.Name+" "+verb+" from the rollout portal")
	writeJSON(w, http.StatusOK, map[string]string{"message": "Done: " + verb + "."})
}

// handleDeploy puts a version on an environment: Promote, Roll back and
// Retry the deploy all arrive here. The server finds the build itself, so a
// request can only name a version, never an arbitrary object.
func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	app, sc, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var body struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || !versionName.MatchString(body.Version) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Choose a version to deploy."})
		return
	}
	if d := app.ErrorDemo; d != nil && body.Version == d.Version {
		writeJSON(w, http.StatusConflict, map[string]string{"error": body.Version + " is broken on purpose; only Inject errors deploys it."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	user := userFrom(r.Context())
	log := s.log.With("user", user.Name, "app", app.Name, "env", sc.Name, "version", body.Version)

	var freight FreightList
	var st Stage
	if err := s.kube.Get(ctx, kargoPath(app.Project, "freights", ""), &freight); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if err := s.kube.Get(ctx, kargoPath(app.Project, "stages", sc.Name), &st); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	sortFreightNewestFirst(freight.Items)
	f := deployableFreight(freight.Items, &st, body.Version)
	if f == nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": body.Version + " cannot be deployed to " + sc.Name + " yet."})
		return
	}
	promo := newPromotion(app.Project, sc.Name, f.Metadata.Name, s.now())
	if err := s.kube.Create(ctx, kargoPath(app.Project, "promotions", ""), promo, nil); err != nil {
		log.Error("create promotion", "err", err)
		// The pipeline's webhook explains refusals in its own words.
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	log.Info("deploy requested", "promotion", promo.Metadata.Name)
	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); err == nil {
		s.recordEvent(ctx, &ro, "PortalDeploy", fmt.Sprintf("%s asked to deploy %s to %s from the rollout portal", user.Name, body.Version, sc.Name))
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "Deploying " + body.Version + " to " + sc.Name + "."})
}

// recordEvent leaves an Event on the Rollout so the activity feed, `kubectl
// describe` and the Argo CD UI all show who did what. Failure is logged only.
func (s *Server) recordEvent(ctx context.Context, ro *Rollout, reason, message string) {
	now := s.now().UTC()
	var e Event
	e.APIVersion, e.Kind = "v1", "Event"
	e.Metadata.GenerateName = ro.Metadata.Name + ".portal-"
	e.Metadata.Namespace = ro.Metadata.Namespace
	e.InvolvedObject = ObjectReference{APIVersion: "argoproj.io/v1alpha1", Kind: "Rollout",
		Name: ro.Metadata.Name, Namespace: ro.Metadata.Namespace, UID: ro.Metadata.UID}
	e.Reason, e.Message, e.Type, e.Count = reason, message, "Normal", 1
	e.FirstTimestamp, e.LastTimestamp = &now, &now
	e.Source.Component = "rollout-portal"
	e.ReportingComponent, e.ReportingInstance = "rollout-portal", s.pod
	if err := s.kube.Create(ctx, "/api/v1/namespaces/"+ro.Metadata.Namespace+"/events", e, nil); err != nil {
		s.log.Warn("record event", "err", err)
	}
}

func main() {
	listen := flag.String("listen", ":8080", "address to serve HTTP on")
	configPath := flag.String("config", "/etc/rollout-portal/config.json", "path to the pipeline config")
	kubeAPI := flag.String("kube-api", "", "use this API endpoint (e.g. http://127.0.0.1:8001 from `kubectl proxy`) instead of in-cluster credentials")
	authMode := flag.String("auth", "proxy", `"none" (no login: anyone who can reach the portal may act) or "proxy" (trust oauth2-proxy headers)`)
	group := flag.String("required-group", "", `with -auth=proxy, a group the user must be in`)
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Error("invalid config", "err", err)
		os.Exit(2)
	}
	var kube *Kube
	if *kubeAPI != "" {
		kube = NewProxyKube(*kubeAPI)
	} else if kube, err = NewInClusterKube(); err != nil {
		log.Error("kubernetes client", "err", err)
		os.Exit(2)
	}
	switch *authMode {
	case "none":
		log.Warn("no login: anyone who can reach the portal can act on rollouts")
	case "proxy":
	default:
		log.Error(`-auth must be "none" or "proxy"`, "auth", *authMode)
		os.Exit(2)
	}

	s := &Server{cfg: cfg, kube: kube, reg: NewRegistry("https://ghcr.io"), gh: NewGitHub("https://api.github.com", "https://github.com"),
		steps: NewStepLog(kube, cfg), log: log, pod: os.Getenv("POD_NAME"), now: time.Now}
	s.demo = NewErrorDemo(kube, cfg, log, s.recordEvent)
	if t := cfg.Traffic; t != nil {
		var prom *Prometheus
		var loki *Loki
		if t.PrometheusURL != "" {
			prom = NewPrometheus(t.PrometheusURL)
		}
		if t.LokiURL != "" {
			loki = NewLoki(t.LokiURL)
		}
		gw := NewGateway(kube, t.GatewayNamespace, t.GatewaySelector)
		s.traffic = NewTraffic(gw, prom, loki)
	}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           Auth{Mode: *authMode, RequiredGroup: *group}.wrap(s.routes()),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go s.steps.Run(ctx)
	go s.demo.Run(ctx)
	if s.traffic != nil {
		go s.traffic.gateway.Run(ctx)
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("serving", "addr", *listen, "version", buildVersion, "apps", len(cfg.Apps))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}
