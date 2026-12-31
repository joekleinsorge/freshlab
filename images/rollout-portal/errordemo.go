package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The error demo lets a person watch a canary fail and roll back on its own.
// An app's config may name one of its builds that is broken on purpose, such
// as shop-api 1.2.1, which fails half of its requests from 70 s after it
// starts. Inject errors deploys that build to one environment through the
// pipeline, like any other deploy, so the commit lands in Git and the
// environment's own canary analysis judges it. Once the canary has been
// stopped and its pods are gone, the portal deploys the environment's
// previous build again and removes the broken one from the pipeline, so
// nothing can deploy it afterwards.
//
// The pipeline's Warehouse admits only good releases, so the portal creates
// the broken build's Freight itself and deletes it at the end. Its
// discoveredAt is the Unix epoch, older than any real build, so it is never
// the Stage's auto-promotion candidate: Kargo (1.12) never promotes it on its
// own, the demo's Promotion is stamped as a hold that keeps Kargo from
// promoting the good build back mid-demo, and the Promotion that returns the
// environment to its newest build releases that hold.

type ErrorDemoConfig struct {
	Environment string `json:"environment"`
	Version     string `json:"version"`
	Digest      string `json:"digest"`
	Warehouse   string `json:"warehouse"`
	// Note says what the build does wrong, in the page's words.
	Note string `json:"note"`
}

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func (d *ErrorDemoConfig) validate(app *AppConfig) error {
	switch {
	case app.Image == "":
		return errors.New("needs the app's image")
	case !versionName.MatchString(d.Version) || !digestPattern.MatchString(d.Digest):
		return errors.New("needs a version and a sha256 digest")
	case !validName(d.Warehouse):
		return errors.New("needs the pipeline's warehouse")
	case d.Note == "" || len(d.Note) > 200:
		return errors.New("needs a short note saying what the build does wrong")
	}
	for i, env := range app.Environments {
		if env.Name != d.Environment {
			continue
		}
		// Later environments take only builds verified upstream; the broken
		// build must never be one.
		if i == len(app.Environments)-1 {
			return fmt.Errorf("environment %q is the last one; the broken build may only run before it", d.Environment)
		}
		return nil
	}
	return fmt.Errorf("environment %q is not one of the app's", d.Environment)
}

// freightName is the name Kargo gives this build's Freight: the SHA-1 of
// "<origin>:<repoURL>:<tag>@<digest>" (GenerateFreightID in Kargo 1.12). Its
// webhook renames whatever a client sends to that, and the Role that lets the
// portal delete the build names exactly this Freight.
func (d *ErrorDemoConfig) freightName(image string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("Warehouse/%s:%s:%s@%s", d.Warehouse, image, d.Version, d.Digest))))
}

type freightRequest struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Origin       FreightOrigin  `json:"origin"`
	Images       []FreightImage `json:"images"`
	DiscoveredAt time.Time      `json:"discoveredAt"`
}

func (d *ErrorDemoConfig) freight(app *AppConfig) freightRequest {
	var f freightRequest
	f.APIVersion, f.Kind = "kargo.akuity.io/v1alpha1", "Freight"
	f.Metadata.Name, f.Metadata.Namespace = d.freightName(app.Image), app.Project
	f.Origin = FreightOrigin{Kind: "Warehouse", Name: d.Warehouse}
	f.Images = []FreightImage{{RepoURL: app.Image, Tag: d.Version, Digest: d.Digest}}
	f.DiscoveredAt = time.Unix(0, 0).UTC()
	return f
}

// demoTimeout ends a demo whose canary neither fails nor finishes, such as
// one paused before its errors begin.
const demoTimeout = 15 * time.Minute

// demoResultShown is how long the page says how the last demo ended, the
// same time the Live traffic band stays after a canary.
const demoResultShown = bandLinger

// DemoView is the error demo's note in its environment's column.
type DemoView struct {
	State string     `json:"state"` // deploying, canary, rolled-back, returning, finished
	Text  string     `json:"text"`
	Until *time.Time `json:"until,omitempty"` // when a stopped canary's environment returns to its previous build
}

func terminalPromotion(p *Promotion) bool {
	if p.Status == nil {
		return false
	}
	switch p.Status.Phase {
	case "Succeeded", "Failed", "Errored", "Aborted":
		return true
	}
	return false
}

// demoInput is what one look at the cluster says about a running demo.
type demoInput struct {
	Now        time.Time
	Stage      *Stage
	Promotions []Promotion // the project's
	Rollout    *Rollout
	Sets       []podSet
	Freight    *Freight // the broken build's
	Digest     string
}

type demoPlan struct {
	State    string
	ReturnTo string     // the build the environment goes back to
	ReturnAt *time.Time // with rolled-back
	Restore  bool       // deploy ReturnTo now
	Remove   bool       // delete the broken build now
	Outcome  string     // rolled-back, stopped (by a person), timed-out or finished (all traffic on the broken build)
}

// planDemo decides the demo's next move. What the environment runs is read
// from its Rollout, not from the Stage: Kargo records a finished Promotion on
// the Stage a moment after it succeeds, and the Rollout's pod template already
// carries the image the last successful Promotion synced.
func planDemo(in demoInput) demoPlan {
	broken := in.Freight.Metadata.Name
	var p demoPlan
	if st := in.Stage; st != nil {
		for _, h := range st.Status.FreightHistory {
			if name := firstFreight(h.Items); name != "" && name != broken {
				p.ReturnTo = name
				break
			}
		}
	}
	for i := range in.Promotions {
		pr := &in.Promotions[i]
		if in.Stage == nil || pr.Spec.Stage != in.Stage.Metadata.Name || terminalPromotion(pr) {
			continue
		}
		p.State = "returning"
		if pr.Spec.Freight == broken {
			p.State = "deploying"
		}
		return p
	}
	ro := in.Rollout
	if len(ro.Spec.Template.Spec.Containers) == 0 || imageDigest(ro.Spec.Template.Spec.Containers[0].Image) != in.Digest {
		p.State, p.Remove = "returning", true
		return p
	}
	carries := func(hash string) bool {
		for _, ps := range in.Sets {
			if ps.Hash == hash {
				return imageDigest(ps.Image) == in.Digest
			}
		}
		return false
	}
	switch {
	case carries(ro.Status.StableRS):
		p.Restore, p.Outcome = true, "finished"
	case ro.Status.Abort && ro.Status.AbortedAt != nil:
		// Wait until the stopped canary's pods are gone, so the page shows
		// the rollback and the errors have stopped before dev moves on.
		at := ro.Status.AbortedAt.Add(abortScaleDownDelay(ro))
		p.State, p.ReturnAt, p.Outcome = "rolled-back", &at, "stopped"
		if analysisStopped(ro) {
			p.Outcome = "rolled-back"
		}
		p.Restore = !in.Now.Before(at)
	case in.Now.Sub(in.Freight.Metadata.CreationTimestamp) > demoTimeout:
		p.Restore, p.Outcome = true, "timed-out"
	default:
		p.State = "canary"
	}
	if p.Restore {
		p.State = "returning"
		p.Restore = p.ReturnTo != ""
	}
	return p
}

// analysisStopped says the canary was aborted by its own analysis rather
// than by a person. Argo Rollouts clears the run's status on abort and keeps
// the reason only in its message, such as "Background analysis phase
// error/failed: Metric "success-rate" assessed Failed ...".
func analysisStopped(ro *Rollout) bool {
	return strings.Contains(ro.Status.Message, "analysis phase error/failed")
}

func firstFreight(items map[string]FreightRef) string {
	for _, f := range items {
		return f.Name
	}
	return ""
}

func abortScaleDownDelay(ro *Rollout) time.Duration {
	if c := ro.Spec.Strategy.Canary; c != nil && c.AbortScaleDownDelaySeconds != nil {
		return time.Duration(*c.AbortScaleDownDelaySeconds) * time.Second
	}
	return 30 * time.Second
}

// demoBlocked says why the demo may not start, or "" when it may. The page
// offers Inject errors only when this is "", and the server checks it again
// with fresh reads.
func demoBlocked(d *ErrorDemoConfig, env string, present bool, st *Stage, ro *Rollout, busy bool) string {
	direct := false
	if st != nil {
		for _, rf := range st.Spec.RequestedFreight {
			direct = direct || rf.Sources.Direct
		}
		busy = busy || st.Status.CurrentPromotion != nil && st.Status.CurrentPromotion.Name != ""
	}
	switch {
	case present:
		return "The error demo is already running in " + env + "."
	case st == nil:
		return "Deploys are unavailable right now."
	case !direct:
		return "The error demo runs only in an environment that takes new builds first."
	case len(st.Status.FreightHistory) == 0:
		return env + " has no earlier build to return to after the demo."
	case busy:
		return "A deploy to " + env + " is already under way."
	case ro == nil:
		return "The cluster did not answer for " + env + "."
	case inProgress(ro):
		return "Wait for " + env + "'s rollout to finish."
	case ro.Status.Phase != "Healthy":
		return env + " must be healthy first."
	case len(ro.Spec.Template.Spec.Containers) > 0 && imageDigest(ro.Spec.Template.Spec.Containers[0].Image) == d.Digest:
		return env + " already runs " + d.Version + "."
	}
	return ""
}

// rollsBroken says the Rollout's current pod template is the app's broken
// build, which may never take all traffic or be retried.
func rollsBroken(app *AppConfig, ro *Rollout) bool {
	d := app.ErrorDemo
	return d != nil && len(ro.Spec.Template.Spec.Containers) > 0 && imageDigest(ro.Spec.Template.Spec.Containers[0].Image) == d.Digest
}

type demoResult struct {
	at   time.Time
	view DemoView
}

// ErrorDemo starts demos and carries each one through to the end. Its state
// lives in the cluster: after a restart it picks a demo up from the broken
// build's Freight. Only the page's notes are kept in memory.
type ErrorDemo struct {
	kube   *Kube
	cfg    *Config
	log    *slog.Logger
	record func(ctx context.Context, ro *Rollout, reason, message string)
	every  time.Duration
	now    func() time.Time

	// mu is held for a whole start and a whole step, so a step never sees
	// the broken build before its Promotion exists and deletes it.
	mu       sync.Mutex
	views    map[string]DemoView // by app, while a demo runs
	outcomes map[string]string   // by app, how the canary ended
	results  map[string]demoResult
}

func NewErrorDemo(kube *Kube, cfg *Config, log *slog.Logger, record func(context.Context, *Rollout, string, string)) *ErrorDemo {
	return &ErrorDemo{kube: kube, cfg: cfg, log: log, record: record, every: 5 * time.Second, now: time.Now,
		views: map[string]DemoView{}, outcomes: map[string]string{}, results: map[string]demoResult{}}
}

// View is the note for an environment's column, or nil.
func (e *ErrorDemo) View(app, env string) *DemoView {
	if e == nil {
		return nil
	}
	a := e.cfg.findApp(app)
	if a == nil || a.ErrorDemo == nil || a.ErrorDemo.Environment != env {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if v, ok := e.views[app]; ok {
		return &v
	}
	if r, ok := e.results[app]; ok && e.now().Sub(r.at) < demoResultShown {
		v := r.view
		return &v
	}
	return nil
}

// Running says a demo is under way, as far as the last look knew.
func (e *ErrorDemo) Running(app string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.views[app]
	return ok
}

type demoError struct {
	code int
	msg  string
}

func (d *demoError) Error() string { return d.msg }

// Start deploys the broken build. It returns the page's message.
func (e *ErrorDemo) Start(ctx context.Context, app *AppConfig, env *EnvConfig, user string) (string, error) {
	d := app.ErrorDemo
	e.mu.Lock()
	defer e.mu.Unlock()
	var (
		freight FreightList
		st      Stage
		ro      Rollout
		promos  PromotionList
	)
	for _, r := range []struct {
		path string
		out  any
	}{
		{kargoPath(app.Project, "freights", ""), &freight},
		{kargoPath(app.Project, "stages", env.Name), &st},
		{kargoPath(app.Project, "promotions", ""), &promos},
		{rolloutPath(env.Namespace, env.Rollout), &ro},
	} {
		if err := e.kube.Get(ctx, r.path, r.out); err != nil {
			return "", &demoError{http.StatusBadGateway, err.Error()}
		}
	}
	name := d.freightName(app.Image)
	busy := false
	for i := range promos.Items {
		busy = busy || promos.Items[i].Spec.Stage == env.Name && !terminalPromotion(&promos.Items[i])
	}
	if why := demoBlocked(d, env.Name, findFreight(freight.Items, name) != nil, &st, &ro, busy); why != "" {
		return "", &demoError{http.StatusConflict, why}
	}
	if err := e.kube.Create(ctx, kargoPath(app.Project, "freights", ""), d.freight(app), nil); err != nil {
		if isConflict(err) {
			return "", &demoError{http.StatusConflict, "The error demo is already running in " + env.Name + "."}
		}
		return "", &demoError{http.StatusBadGateway, err.Error()}
	}
	promo := newPromotion(app.Project, env.Name, name, e.now())
	if err := e.kube.Create(ctx, kargoPath(app.Project, "promotions", ""), promo, nil); err != nil {
		if derr := e.kube.Delete(ctx, kargoPath(app.Project, "freights", name)); derr != nil && !isNotFound(derr) {
			e.log.Warn("remove the error demo's build after its deploy was refused", "app", app.Name, "err", derr)
		}
		// The pipeline's webhook explains refusals in its own words.
		return "", &demoError{http.StatusConflict, err.Error()}
	}
	stable := freightVersion(freight.Items, firstFreight(st.Status.FreightHistory[0].Items))
	e.views[app.Name] = DemoView{State: "deploying", Text: deployingText(d, stable)}
	delete(e.results, app.Name)
	delete(e.outcomes, app.Name)
	e.log.Info("error demo started", "user", user, "app", app.Name, "env", env.Name, "promotion", promo.Metadata.Name)
	e.record(ctx, &ro, "PortalErrorDemo", fmt.Sprintf("%s injected errors into %s from the rollout portal: deploying %s, which is broken on purpose", user, env.Name, d.Version))
	return fmt.Sprintf("Deploying %s to %s. Its health checks should stop the canary on its own.", d.Version, env.Name), nil
}

func deployingText(d *ErrorDemoConfig, stable string) string {
	return fmt.Sprintf("Deploying %s. %s Its health checks should stop the canary and send all traffic back to %s.", d.Version, d.Note, orEarlier(stable))
}

func orEarlier(v string) string {
	if v == "" {
		return "the earlier build"
	}
	return v
}

func findFreight(items []Freight, name string) *Freight {
	for i := range items {
		if items[i].Metadata.Name == name {
			return &items[i]
		}
	}
	return nil
}

// Run looks at every app's demo until ctx ends.
func (e *ErrorDemo) Run(ctx context.Context) {
	tick := time.NewTicker(e.every)
	defer tick.Stop()
	for {
		for i := range e.cfg.Apps {
			if app := &e.cfg.Apps[i]; app.ErrorDemo != nil {
				step, cancel := context.WithTimeout(ctx, 10*time.Second)
				if err := e.Step(step, app); err != nil {
					e.log.Warn("error demo", "app", app.Name, "err", err)
				}
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Step reads the cluster once and takes the demo's next move, if any.
func (e *ErrorDemo) Step(ctx context.Context, app *AppConfig) error {
	d := app.ErrorDemo
	_, env := e.cfg.find(app.Name, d.Environment)
	e.mu.Lock()
	defer e.mu.Unlock()
	var freight FreightList
	if err := e.kube.Get(ctx, kargoPath(app.Project, "freights", ""), &freight); err != nil {
		return err
	}
	name := d.freightName(app.Image)
	f := findFreight(freight.Items, name)
	if f == nil {
		delete(e.views, app.Name)
		return nil
	}
	var (
		st     Stage
		promos PromotionList
		ro     Rollout
		sets   ReplicaSetList
	)
	for _, r := range []struct {
		path string
		out  any
	}{
		{kargoPath(app.Project, "stages", env.Name), &st},
		{kargoPath(app.Project, "promotions", ""), &promos},
		{rolloutPath(env.Namespace, env.Rollout), &ro},
		{"/apis/apps/v1/namespaces/" + env.Namespace + "/replicasets?labelSelector=" + url.QueryEscape("rollouts-pod-template-hash"), &sets},
	} {
		if err := e.kube.Get(ctx, r.path, r.out); err != nil {
			return err
		}
	}
	plan := planDemo(demoInput{Now: e.now(), Stage: &st, Promotions: promos.Items, Rollout: &ro,
		Sets: replicaSetsOf(env.Rollout, sets.Items), Freight: f, Digest: d.Digest})
	back := freightVersion(freight.Items, plan.ReturnTo)
	switch {
	case plan.Restore:
		promo := newPromotion(app.Project, env.Name, plan.ReturnTo, e.now())
		if err := e.kube.Create(ctx, kargoPath(app.Project, "promotions", ""), promo, nil); err != nil {
			return fmt.Errorf("return %s to %s: %w", env.Name, back, err)
		}
		e.outcomes[app.Name] = plan.Outcome
		e.log.Info("error demo returning", "app", app.Name, "env", env.Name, "promotion", promo.Metadata.Name, "outcome", plan.Outcome)
		e.record(ctx, &ro, "PortalErrorDemo", fmt.Sprintf("The rollout portal is returning %s to %s after the error demo", env.Name, orEarlier(back)))
	case plan.Remove:
		if err := e.kube.Delete(ctx, kargoPath(app.Project, "freights", name)); err != nil && !isNotFound(err) {
			// Kargo refuses while the Stage still lists the build as current;
			// the next step tries again.
			return fmt.Errorf("remove %s: %w", d.Version, err)
		}
		delete(e.views, app.Name)
		e.results[app.Name] = demoResult{at: e.now(), view: DemoView{State: "finished", Text: finishedText(d, env.Name, e.outcomes[app.Name], back)}}
		delete(e.outcomes, app.Name)
		e.log.Info("error demo finished", "app", app.Name, "env", env.Name)
		return nil
	}
	e.views[app.Name] = demoView(d, env.Name, plan, back)
	return nil
}

func demoView(d *ErrorDemoConfig, env string, p demoPlan, back string) DemoView {
	v := DemoView{State: p.State}
	switch p.State {
	case "deploying":
		v.Text = deployingText(d, back)
	case "canary":
		v.Text = fmt.Sprintf("%s is broken on purpose. %s Its health checks should stop the canary and send all traffic back to %s.", d.Version, d.Note, orEarlier(back))
	case "rolled-back":
		how := "was stopped"
		if p.Outcome == "rolled-back" {
			how = "failed its health checks and was stopped on its own"
		}
		v.Text = fmt.Sprintf("The canary of %s %s. All traffic is back on %s. %s is set back to %s in ", d.Version, how, orEarlier(back), capitalise(env), orEarlier(back))
		v.Until = p.ReturnAt
	default:
		v.State = "returning"
		v.Text = fmt.Sprintf("Returning %s to %s.", env, orEarlier(back))
		if p.ReturnTo == "" {
			v.Text = capitalise(env) + " has no earlier build to return to. Deploy one to end the error demo."
		}
	}
	return v
}

func finishedText(d *ErrorDemoConfig, env, outcome, back string) string {
	switch outcome {
	case "rolled-back":
		return fmt.Sprintf("%s failed its health checks and was rolled back on its own. %s is back on %s.", d.Version, capitalise(env), orEarlier(back))
	case "stopped":
		return fmt.Sprintf("The canary of %s was stopped before its health checks decided. %s is back on %s.", d.Version, capitalise(env), orEarlier(back))
	case "timed-out":
		return fmt.Sprintf("%s's canary did not end within %s, so %s went back to %s.", d.Version, spokenDuration(demoTimeout), env, orEarlier(back))
	case "finished":
		return fmt.Sprintf("%s passed its canary, so %s went back to %s.", d.Version, env, orEarlier(back))
	}
	return fmt.Sprintf("The error demo is over. %s runs %s.", capitalise(env), orEarlier(back))
}

func capitalise(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (s *Server) handleErrorDemo(w http.ResponseWriter, r *http.Request) {
	app, env, ok := s.resolve(w, r)
	if !ok {
		return
	}
	if app.ErrorDemo == nil || app.ErrorDemo.Environment != env.Name {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "This environment has no error demo."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	msg, err := s.demo.Start(ctx, app, env, userFrom(r.Context()).Name)
	if err != nil {
		code := http.StatusBadGateway
		var de *demoError
		if errors.As(err, &de) {
			code = de.code
		}
		s.log.Warn("error demo refused", "app", app.Name, "env", env.Name, "err", err)
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": msg})
}

func demoAction(d *ErrorDemoConfig, env, stable string) ActionView {
	return ActionView{ID: "error-demo", Label: "Inject errors", Danger: true,
		Confirm: fmt.Sprintf("Deploy %s to %s? %s Its health checks should stop the canary on its own, and %s then returns to %s.",
			d.Version, env, d.Note, env, orEarlier(stable))}
}

func withoutVersion(versions map[string]string, v string) map[string]string {
	out := make(map[string]string, len(versions))
	for hash, ver := range versions {
		if ver != v {
			out[hash] = ver
		}
	}
	return out
}

// holdBroken keeps the broken build in the environment the demo put it in:
// the next environment is never offered it, nor told that it soon will be.
func holdBroken(l LinkView, newest string, d *ErrorDemoConfig) LinkView {
	if d == nil || newest != d.Version || l.Same {
		return l
	}
	l.Promote = nil
	l.Hint = d.Version + " is broken on purpose, so it never goes to " + l.To + "."
	return l
}
