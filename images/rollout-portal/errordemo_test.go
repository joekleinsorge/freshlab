package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// shop-api-dev.json is shop-api's dev environment read from the cluster
// after an earlier run of the broken build 1.2.1 was rolled back by hand: the
// Rollout (back on 1.1.1), its ReplicaSets, the Kargo Stage, the Freight
// (1.2.1's already deleted) and the Promotions, trimmed to spec and status.
type shopAPIDev struct {
	Rollout     Rollout        `json:"rollout"`
	ReplicaSets ReplicaSetList `json:"replicasets"`
	Stage       Stage          `json:"stage"`
	Freights    FreightList    `json:"freights"`
	Promotions  PromotionList  `json:"promotions"`
}

func loadShopAPIDev(t *testing.T) shopAPIDev {
	t.Helper()
	var d shopAPIDev
	if err := json.Unmarshal([]byte(readFixture(t, "shop-api-dev.json")), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// shippedConfig is the portal's real config, with shop-api's source repository
// left out so no test reaches GitHub for "What changed".
func shippedConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := loadConfig("../../platform/rollout-portal/config.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Traffic = nil
	for i := range cfg.Apps {
		cfg.Apps[i].Repo = ""
	}
	return cfg
}

func shopAPI(t *testing.T, cfg *Config) *AppConfig {
	t.Helper()
	app := cfg.findApp("shop-api")
	if app == nil || app.ErrorDemo == nil {
		t.Fatal("the shipped config has no error demo for shop-api")
	}
	return app
}

// brokenFreight is 1.2.1's Freight as the API returns it after the portal
// creates it.
func brokenFreight(t *testing.T, app *AppConfig, created time.Time) *Freight {
	t.Helper()
	raw, _ := json.Marshal(app.ErrorDemo.freight(app))
	var f Freight
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f.Metadata.CreationTimestamp = created
	return &f
}

// withBrokenTemplate is the Rollout the moment the demo's deploy has synced:
// the pipeline writes only the image digest, and Argo Rollouts has not yet
// started the canary.
func withBrokenTemplate(ro Rollout, app *AppConfig) *Rollout {
	ro.Spec.Template.Spec.Containers = slices.Clone(ro.Spec.Template.Spec.Containers)
	ro.Spec.Template.Spec.Containers[0].Image = app.Image + "@" + app.ErrorDemo.Digest
	return &ro
}

// Intent: the portal deletes exactly the broken build it admitted, the one
// Freight its Role may delete. Kargo named 1.2.1's Freight this when it was
// admitted by hand before (it is in the Stage's history in shop-api-dev.json).
func TestErrorDemoFreightIsTheOneKargoNames(t *testing.T) {
	app := shopAPI(t, shippedConfig(t))
	const kargoName = "d91d2f40e6c189bec29fade49d194a743fcdfeda"
	if got := app.ErrorDemo.freightName(app.Image); got != kargoName {
		t.Errorf("freight name = %s, Kargo calls it %s", got, kargoName)
	}
	f := app.ErrorDemo.freight(app)
	if f.Metadata.Name != kargoName || f.Origin != (FreightOrigin{Kind: "Warehouse", Name: "shop-api"}) ||
		len(f.Images) != 1 || f.Images[0] != (FreightImage{RepoURL: "ghcr.io/joekleinsorge/shop-api", Tag: "1.2.1",
		Digest: "sha256:62475ffc4b5822b6f1fa2ac8aff9dc3a62905d41bf43319a100c0dd4cead2971"}) {
		t.Errorf("freight = %+v", f)
	}
	// Older than every real build, so Kargo never picks it to auto-promote.
	if !f.DiscoveredAt.Equal(time.Unix(0, 0)) {
		t.Errorf("discoveredAt = %s", f.DiscoveredAt)
	}
}

// Intent: the broken build may only ever reach an environment before prod.
func TestErrorDemoConfigValidation(t *testing.T) {
	dir := t.TempDir()
	app := func(demo string) string {
		return `{"apps":[{"name":"a","project":"p","image":"ghcr.io/o/a","environments":[
		  {"name":"dev","namespace":"d","rollout":"r"},{"name":"prod","namespace":"p","rollout":"r"}],"errorDemo":` + demo + `}]}`
	}
	digest := "sha256:62475ffc4b5822b6f1fa2ac8aff9dc3a62905d41bf43319a100c0dd4cead2971"
	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"dev":         {app(`{"environment":"dev","version":"1.2.1","digest":"` + digest + `","warehouse":"a","note":"It fails."}`), true},
		"prod":        {app(`{"environment":"prod","version":"1.2.1","digest":"` + digest + `","warehouse":"a","note":"It fails."}`), false},
		"unknown env": {app(`{"environment":"qa","version":"1.2.1","digest":"` + digest + `","warehouse":"a","note":"It fails."}`), false},
		"tag digest":  {app(`{"environment":"dev","version":"1.2.1","digest":"1.2.1","warehouse":"a","note":"It fails."}`), false},
		"no note":     {app(`{"environment":"dev","version":"1.2.1","digest":"` + digest + `","warehouse":"a"}`), false},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		_ = os.WriteFile(p, []byte(c.body), 0o600)
		if _, err := loadConfig(p); (err == nil) != c.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Intent: after Inject errors the canary fails its own checks and rolls
// back, the errors stop once the rollback is done, and dev then returns to
// its earlier build with the broken one removed.
func TestPlanDemo(t *testing.T) {
	cfg := shippedConfig(t)
	app := shopAPI(t, cfg)
	dev := loadShopAPIDev(t)
	const good = "878720a8ed8d330220b9f55ae11d011ef7489cb1" // 1.1.1, dev's build before the demo
	broken := app.ErrorDemo.freightName(app.Image)
	// The Stage's history as it stood during the earlier run of 1.2.1:
	// 1.2.1 current, 1.1.1 before it.
	during := dev.Stage
	during.Status.FreightHistory = dev.Stage.Status.FreightHistory[1:]
	onlyBroken := dev.Stage
	onlyBroken.Status.FreightHistory = dev.Stage.Status.FreightHistory[1:2]

	aborted := mustRollout(t, readFixture(t, "rollout-aborted-canary.json"))
	abortedDigest := imageDigest(aborted.Spec.Template.Spec.Containers[0].Image)
	abortedAt := time.Date(2026, 12, 27, 3, 10, 32, 0, time.UTC)
	byHand := *aborted
	byHand.Status.Message = "RolloutAborted: Rollout aborted update to revision 7"
	promoted := mustRollout(t, readFixture(t, "rollout-promoted-canary.json"))
	promotedDigest := imageDigest(promoted.Spec.Template.Spec.Containers[0].Image)
	// A Healthy Rollout's stable ReplicaSet runs its pod template.
	promotedSets := []podSet{{Hash: promoted.Status.StableRS, Image: promoted.Spec.Template.Spec.Containers[0].Image}}

	started := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	fresh := newPromotion(app.Project, "dev", broken, started)
	returning := newPromotion(app.Project, "dev", good, started)
	live := dev.Rollout
	sets := replicaSetsOf("shop-api", dev.ReplicaSets.Items)

	cases := []struct {
		name     string
		in       demoInput
		state    string
		restore  bool
		remove   bool
		outcome  string
		returnAt *time.Time
	}{
		{name: "its deploy is under way",
			in:    demoInput{Now: started, Stage: &dev.Stage, Promotions: slices.Concat(dev.Promotions.Items, []Promotion{fresh}), Rollout: &live, Sets: sets, Digest: app.ErrorDemo.Digest},
			state: "deploying"},
		{name: "the deploy back is under way",
			in:    demoInput{Now: started, Stage: &during, Promotions: slices.Concat(dev.Promotions.Items, []Promotion{returning}), Rollout: withBrokenTemplate(live, app), Sets: sets, Digest: app.ErrorDemo.Digest},
			state: "returning"},
		{name: "the canary has not failed yet",
			in:    demoInput{Now: started.Add(2 * time.Minute), Stage: &during, Promotions: dev.Promotions.Items, Rollout: withBrokenTemplate(live, app), Sets: sets, Digest: app.ErrorDemo.Digest},
			state: "canary"},
		{name: "its checks stopped the canary and its pods are still up",
			in:    demoInput{Now: abortedAt.Add(time.Minute), Stage: &during, Promotions: dev.Promotions.Items, Rollout: aborted, Digest: abortedDigest},
			state: "rolled-back", outcome: "rolled-back", returnAt: new(abortedAt.Add(120 * time.Second))},
		{name: "its checks stopped the canary and its pods are gone",
			in:    demoInput{Now: abortedAt.Add(120 * time.Second), Stage: &during, Promotions: dev.Promotions.Items, Rollout: aborted, Digest: abortedDigest},
			state: "returning", restore: true, outcome: "rolled-back", returnAt: new(abortedAt.Add(120 * time.Second))},
		{name: "a person stopped the canary",
			in:    demoInput{Now: abortedAt.Add(121 * time.Second), Stage: &during, Promotions: dev.Promotions.Items, Rollout: &byHand, Digest: abortedDigest},
			state: "returning", restore: true, outcome: "stopped", returnAt: new(abortedAt.Add(120 * time.Second))},
		{name: "the canary passed and took all traffic",
			in:    demoInput{Now: started.Add(5 * time.Minute), Stage: &during, Promotions: dev.Promotions.Items, Rollout: promoted, Sets: promotedSets, Digest: promotedDigest},
			state: "returning", restore: true, outcome: "finished"},
		{name: "the canary never ended",
			in:    demoInput{Now: started.Add(demoTimeout + time.Second), Stage: &during, Promotions: dev.Promotions.Items, Rollout: withBrokenTemplate(live, app), Sets: sets, Digest: app.ErrorDemo.Digest},
			state: "returning", restore: true, outcome: "timed-out"},
		{name: "nothing to return to",
			in:    demoInput{Now: abortedAt.Add(5 * time.Minute), Stage: &onlyBroken, Promotions: dev.Promotions.Items, Rollout: aborted, Digest: abortedDigest},
			state: "returning", outcome: "rolled-back", returnAt: new(abortedAt.Add(120 * time.Second))},
		{name: "dev is back on its earlier build",
			in:    demoInput{Now: started.Add(10 * time.Minute), Stage: &dev.Stage, Promotions: dev.Promotions.Items, Rollout: &live, Sets: sets, Digest: app.ErrorDemo.Digest},
			state: "returning", remove: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.in.Freight = brokenFreight(t, app, started)
			p := planDemo(c.in)
			if p.State != c.state || p.Restore != c.restore || p.Remove != c.remove || p.Outcome != c.outcome {
				t.Errorf("plan = %+v", p)
			}
			if (p.ReturnAt == nil) != (c.returnAt == nil) || p.ReturnAt != nil && !p.ReturnAt.Equal(*c.returnAt) {
				t.Errorf("return at = %v, want %v", p.ReturnAt, c.returnAt)
			}
			if p.Restore && p.ReturnTo != good {
				t.Errorf("returns to %s, want 1.1.1's %s", p.ReturnTo, good)
			}
		})
	}
}

// Intent: Inject errors is offered only when pressing it would start the
// demo, so the server never refuses a button the page shows.
func TestDemoBlocked(t *testing.T) {
	cfg := shippedConfig(t)
	app := shopAPI(t, cfg)
	dev := loadShopAPIDev(t)
	var prod Stage
	if err := json.Unmarshal([]byte(stageJSON), &prod); err != nil {
		t.Fatal(err)
	}
	aborted := mustRollout(t, readFixture(t, "rollout-aborted-canary.json"))
	empty := dev.Stage
	empty.Status.FreightHistory = nil
	d := app.ErrorDemo
	for _, c := range []struct {
		name    string
		present bool
		stage   *Stage
		ro      *Rollout
		busy    bool
		want    string
	}{
		{"healthy dev", false, &dev.Stage, &dev.Rollout, false, ""},
		{"already running", true, &dev.Stage, &dev.Rollout, false, "The error demo is already running in dev."},
		{"prod takes builds from dev", false, &prod, &dev.Rollout, false, "The error demo runs only in an environment that takes new builds first."},
		{"nothing to return to", false, &empty, &dev.Rollout, false, "dev has no earlier build to return to after the demo."},
		{"a deploy is under way", false, &dev.Stage, &dev.Rollout, true, "A deploy to dev is already under way."},
		{"a canary is under way", false, &dev.Stage, aborted, false, "Wait for dev's rollout to finish."},
		{"dev already runs it", false, &dev.Stage, withBrokenTemplate(dev.Rollout, app), false, "dev already runs 1.2.1."},
	} {
		if got := demoBlocked(d, "dev", c.present, c.stage, c.ro, c.busy); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// Intent: the broken build never takes all traffic and never goes to prod:
// no Send all traffic, Retry or Promote for it.
func TestBrokenBuildNeverTakesAllTraffic(t *testing.T) {
	running := canaryRollout(t, 25, false, false)
	in := envInput{Config: demoEnv, Rollout: running, Versions: map[string]string{"h100": "1.1.1", "h110": "1.2.1"}}
	if ids := actionIDs(buildEnvView(in)); !contains(ids, "promote-full") {
		t.Fatalf("a normal canary offers Send all traffic: %v", ids)
	}
	in.Broken = "1.2.1"
	if ids := actionIDs(buildEnvView(in)); contains(ids, "promote-full") || !contains(ids, "abort") {
		t.Errorf("the broken canary may be aborted but never sent all traffic: %v", ids)
	}
	in.Rollout = canaryRollout(t, 0, true, false)
	if ids := actionIDs(buildEnvView(in)); contains(ids, "retry") {
		t.Errorf("the stopped broken canary must not be retried: %v", ids)
	}
	in.Rollout, in.DeployFailed = idleRollout(t), &deployFailure{Version: "1.2.1", Raw: "x"}
	if ids := actionIDs(buildEnvView(in)); contains(ids, "retry-deploy") {
		t.Errorf("a failed deploy of the broken build must not be retried: %v", ids)
	}

	demo := shopAPI(t, shippedConfig(t)).ErrorDemo
	canary := EnvView{Name: "dev", Version: "1.1.1", Status: "canary", Canary: &CanaryView{From: "1.1.1", To: "1.2.1"}}
	settled := EnvView{Name: "dev", Version: "1.2.1", Status: "healthy"}
	prod := EnvView{Name: "prod", Version: "1.1.1", Status: "healthy"}
	freight := &Freight{Images: []FreightImage{{Tag: "1.2.1"}}}
	if l := holdBroken(linkView(&canary, &prod, "1.2.1", "1.1.1", nil, nil, false), "1.2.1", demo); l.Hint != "1.2.1 is broken on purpose, so it never goes to prod." {
		t.Errorf("hint = %q", l.Hint)
	}
	if l := holdBroken(linkView(&settled, &prod, "1.2.1", "1.1.1", nil, freight, false), "1.2.1", demo); l.Promote != nil {
		t.Errorf("Promote offered for the broken build: %+v", l.Promote)
	}
}

// Intent: returning dev from the broken build is the end of the demo, not a
// release: no "finished" band for 1.1.1 and no Roll back to 1.2.1. The
// ReplicaSets are the live ones after the earlier run: 1.1.1's was reused at
// revision 4, above 1.2.1's at 3.
func TestReturningFromTheBrokenBuildIsNotARelease(t *testing.T) {
	cfg := shippedConfig(t)
	app := shopAPI(t, cfg)
	dev := loadShopAPIDev(t)
	sets := replicaSetsOf("shop-api", dev.ReplicaSets.Items)
	// The versions the image labels give, as the page reads them.
	versions := map[string]string{"665d5f7f86": "1.0.1", "6cdd6544bc": "1.1.1", "7d59647cd5": "1.2.1"}
	if got := previousVersion(&dev.Rollout, sets, versions); got != "1.2.1" {
		t.Fatalf("without the demo's rule the last rollout replaced %q", got)
	}
	history := withoutVersion(versions, app.ErrorDemo.Version)
	if got := previousVersion(&dev.Rollout, sets, history); got != "" {
		t.Errorf("previous version = %q, want none", got)
	}
	if got := rollbackVersion(&dev.Rollout, sets, history); got != "1.0.1" {
		t.Errorf("rollback version = %q, want 1.0.1", got)
	}
}

// shopAPICluster serves shop-api's dev and prod from shop-api-dev.json and
// keeps what the portal creates and deletes.
type shopAPICluster struct {
	mu         sync.Mutex
	dev        shopAPIDev
	devRollout *Rollout
	created    time.Time
	freights   []Freight
	promotions []Promotion
	posts      map[string][]string
	deletes    []string
}

func newShopAPICluster(t *testing.T) *shopAPICluster {
	dev := loadShopAPIDev(t)
	return &shopAPICluster{dev: dev, devRollout: &dev.Rollout, freights: dev.Freights.Items,
		promotions: dev.Promotions.Items, posts: map[string][]string{}}
}

func (f *shopAPICluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p := r.URL.Path
	write := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	kargo := "/apis/kargo.akuity.io/v1alpha1/namespaces/kargo-shop-api/"
	switch {
	case r.Method == http.MethodPost:
		f.posts[p] = append(f.posts[p], string(body))
		switch p {
		case kargo + "freights":
			var fr Freight
			_ = json.Unmarshal(body, &fr)
			fr.Metadata.CreationTimestamp = f.created
			f.freights = append(f.freights, fr)
		case kargo + "promotions":
			var pr Promotion
			_ = json.Unmarshal(body, &pr)
			f.promotions = append(f.promotions, pr)
		}
		_, _ = w.Write(body)
	case r.Method == http.MethodDelete:
		f.deletes = append(f.deletes, p)
		name := p[strings.LastIndex(p, "/")+1:]
		for i := range f.freights {
			if f.freights[i].Metadata.Name == name {
				f.freights = append(f.freights[:i], f.freights[i+1:]...)
				write(map[string]string{})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		write(map[string]string{"message": "not found"})
	case p == kargo+"freights":
		write(FreightList{Items: f.freights})
	case p == kargo+"promotions":
		write(PromotionList{Items: f.promotions})
	case p == kargo+"stages/dev":
		write(f.dev.Stage)
	case p == kargo+"stages/prod":
		_, _ = w.Write([]byte(stageJSON))
	case p == "/apis/argoproj.io/v1alpha1/namespaces/shop-api-dev/rollouts/shop-api":
		write(f.devRollout)
	case p == "/apis/argoproj.io/v1alpha1/namespaces/shop-api/rollouts/shop-api":
		write(f.dev.Rollout)
	case strings.HasSuffix(p, "/replicasets"):
		write(f.dev.ReplicaSets)
	case strings.HasSuffix(p, "/events"), strings.HasSuffix(p, "/analysisruns"):
		_, _ = w.Write([]byte(`{"items":[]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		write(map[string]string{"message": "not found"})
	}
}

func (f *shopAPICluster) finishPromotions() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.promotions {
		if f.promotions[i].Status == nil {
			f.promotions[i].Status = &PromotionStatus{Phase: "Succeeded"}
		}
	}
}

func newShopAPIPortal(t *testing.T) (*httptest.Server, *shopAPICluster, *Server, *time.Time) {
	t.Helper()
	api := newShopAPICluster(t)
	kube := httptest.NewServer(api)
	t.Cleanup(kube.Close)
	cfg := shippedConfig(t)
	now := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	api.created = now
	clock := func() time.Time { return now }
	k := NewProxyKube(kube.URL)
	s := &Server{cfg: cfg, kube: k, reg: NewRegistry(kube.URL), gh: NewGitHub(kube.URL, kube.URL),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: clock}
	s.steps = NewStepLog(k, cfg)
	s.demo = NewErrorDemo(k, cfg, s.log, s.recordEvent)
	s.demo.now = clock
	portal := httptest.NewServer(Auth{Mode: "none"}.wrap(s.routes()))
	t.Cleanup(portal.Close)
	return portal, api, s, &now
}

func shopAPIEnvs(t *testing.T, portal *httptest.Server) map[string]EnvView {
	t.Helper()
	resp, err := http.Get(portal.URL + "/api/apps?app=shop-api")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Apps []AppView `json:"apps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	envs := map[string]EnvView{}
	for _, e := range out.Apps[0].Envs {
		envs[e.Name] = e
	}
	return envs
}

// Intent: one press of Inject errors deploys the broken build to dev through
// the pipeline, only dev offers it, and the demo cleans up after itself.
func TestErrorDemoEndpoint(t *testing.T) {
	portal, api, s, now := newShopAPIPortal(t)
	envs := shopAPIEnvs(t, portal)
	if ids := actionIDs(envs["dev"]); !contains(ids, "error-demo") {
		t.Fatalf("dev offers no Inject errors: %v", ids)
	}
	if ids := actionIDs(envs["prod"]); contains(ids, "error-demo") {
		t.Errorf("prod offers Inject errors: %v", ids)
	}
	if resp, _ := postJSON(t, portal.URL+"/api/apps/shop-api/envs/prod/error-demo", "{}", true); resp.StatusCode != http.StatusNotFound {
		t.Errorf("error demo in prod: %d", resp.StatusCode)
	}

	resp, out := postJSON(t, portal.URL+"/api/apps/shop-api/envs/dev/error-demo", "{}", true)
	if resp.StatusCode != http.StatusOK || out["message"] != "Deploying 1.2.1 to dev. Its health checks should stop the canary on its own." {
		t.Fatalf("inject errors: %d %v", resp.StatusCode, out)
	}
	const kargo = "/apis/kargo.akuity.io/v1alpha1/namespaces/kargo-shop-api/"
	var sent struct {
		Metadata     ObjectMeta     `json:"metadata"`
		Images       []FreightImage `json:"images"`
		DiscoveredAt string         `json:"discoveredAt"`
	}
	if posts := api.posts[kargo+"freights"]; len(posts) != 1 {
		t.Fatalf("freight created %d times", len(posts))
	} else if _ = json.Unmarshal([]byte(posts[0]), &sent); sent.Metadata.Name != "d91d2f40e6c189bec29fade49d194a743fcdfeda" ||
		sent.DiscoveredAt != "1970-01-01T00:00:00Z" || len(sent.Images) != 1 || sent.Images[0].Tag != "1.2.1" {
		t.Errorf("freight = %s", posts[0])
	}
	var promo Promotion
	_ = json.Unmarshal([]byte(api.posts[kargo+"promotions"][0]), &promo)
	if promo.Spec.Stage != "dev" || promo.Spec.Freight != "d91d2f40e6c189bec29fade49d194a743fcdfeda" {
		t.Errorf("promotion = %+v", promo.Spec)
	}
	if ev := api.posts["/api/v1/namespaces/shop-api-dev/events"]; len(ev) != 1 || !strings.Contains(ev[0], "injected errors into dev") {
		t.Errorf("events = %v", ev)
	}
	if resp, out := postJSON(t, portal.URL+"/api/apps/shop-api/envs/dev/error-demo", "{}", true); resp.StatusCode != http.StatusConflict ||
		out["error"] != "The error demo is already running in dev." {
		t.Errorf("second press: %d %v", resp.StatusCode, out)
	}
	// Only the button deploys it, though dev takes any build of the pipeline.
	if resp, out := postJSON(t, portal.URL+"/api/apps/shop-api/envs/dev/deploy", `{"version":"1.2.1"}`, true); resp.StatusCode != http.StatusConflict ||
		out["error"] != "1.2.1 is broken on purpose; only Inject errors deploys it." {
		t.Errorf("deploying the broken build by version: %d %v", resp.StatusCode, out)
	}
	envs = shopAPIEnvs(t, portal)
	if d := envs["dev"].ErrorDemo; d == nil || d.State != "deploying" || contains(actionIDs(envs["dev"]), "error-demo") {
		t.Errorf("after the press: note %+v, actions %v", d, actionIDs(envs["dev"]))
	}

	// The deploy has synced and the canary has not ended in time: the
	// portal sends dev back to 1.1.1 and refuses to send all traffic to it.
	api.finishPromotions()
	api.mu.Lock()
	api.devRollout = withBrokenTemplate(api.dev.Rollout, shopAPI(t, s.cfg))
	api.mu.Unlock()
	if resp, out := postJSON(t, portal.URL+"/api/apps/shop-api/envs/dev/rollout/promote-full", "{}", true); resp.StatusCode != http.StatusConflict ||
		!strings.Contains(out["error"], "never takes all traffic") {
		t.Errorf("send all traffic to the broken build: %d %v", resp.StatusCode, out)
	}
	*now = now.Add(demoTimeout + time.Second)
	if err := s.demo.Step(context.Background(), shopAPI(t, s.cfg)); err != nil {
		t.Fatal(err)
	}
	posts := api.posts[kargo+"promotions"]
	_ = json.Unmarshal([]byte(posts[len(posts)-1]), &promo)
	if len(posts) != 2 || promo.Spec.Freight != "878720a8ed8d330220b9f55ae11d011ef7489cb1" {
		t.Fatalf("no deploy back to 1.1.1: %v", posts)
	}

	// Back on 1.1.1: the broken build is deleted and the page says how it ended.
	api.finishPromotions()
	api.mu.Lock()
	api.devRollout = &api.dev.Rollout
	api.mu.Unlock()
	if err := s.demo.Step(context.Background(), shopAPI(t, s.cfg)); err != nil {
		t.Fatal(err)
	}
	if len(api.deletes) != 1 || api.deletes[0] != kargo+"freights/d91d2f40e6c189bec29fade49d194a743fcdfeda" {
		t.Errorf("deletes = %v", api.deletes)
	}
	envs = shopAPIEnvs(t, portal)
	if d := envs["dev"].ErrorDemo; d == nil || d.State != "finished" ||
		d.Text != "1.2.1's canary did not end within 15 min, so dev went back to 1.1.1." {
		t.Errorf("finished note = %+v", d)
	}
	if !contains(actionIDs(envs["dev"]), "error-demo") {
		t.Errorf("Inject errors is not offered again: %v", actionIDs(envs["dev"]))
	}
}
