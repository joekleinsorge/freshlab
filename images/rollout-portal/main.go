// Command rollout-portal is a small developer portal for Kargo pipelines
// whose Stages deploy Argo Rollouts canaries.
//
// It shows each Stage's Freight, the live canary (steps, traffic weight and
// analysis), and lets anyone who can reach it pause, resume, skip a step,
// promote fully, abort, retry, promote Freight or roll back to the previous
// Freight. Rollout actions patch the Rollout; promotions and rollbacks create
// Kargo Promotions, so Git stays the record of what is deployed.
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

var version = "dev"

//go:embed static
var staticFiles embed.FS

// Config lists the pipelines the portal may show and act on. Nothing outside
// it is reachable, whatever the ServiceAccount could otherwise read.
type Config struct {
	KargoURL  string      `json:"kargoURL"`
	ArgoCDURL string      `json:"argocdURL"`
	Apps      []AppConfig `json:"apps"`
}

type AppConfig struct {
	Name    string        `json:"name"`
	Project string        `json:"project"` // Kargo project namespace
	Stages  []StageConfig `json:"stages"`
}

type StageConfig struct {
	Name      string `json:"name"`      // Kargo Stage
	Namespace string `json:"namespace"` // where its Rollout runs
	Rollout   string `json:"rollout"`
	ArgoCDApp string `json:"argocdApp,omitempty"`
	URL       string `json:"url,omitempty"`
}

var dnsName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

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
	for _, app := range cfg.Apps {
		if !validName(app.Name) || !validName(app.Project) || len(app.Stages) == 0 {
			return nil, fmt.Errorf("app %q needs a name, a Kargo project and at least one stage", app.Name)
		}
		for _, st := range app.Stages {
			if !validName(st.Name) || !validName(st.Namespace) || !validName(st.Rollout) {
				return nil, fmt.Errorf("app %q: stage %q needs a name, namespace and rollout", app.Name, st.Name)
			}
		}
	}
	return &cfg, nil
}

func (c *Config) find(app, stage string) (*AppConfig, *StageConfig) {
	for i := range c.Apps {
		if c.Apps[i].Name != app {
			continue
		}
		for j := range c.Apps[i].Stages {
			if c.Apps[i].Stages[j].Name == stage {
				return &c.Apps[i], &c.Apps[i].Stages[j]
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
	log  *slog.Logger
	pod  string
	now  func() time.Time
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(staticFiles, "static")
	files := http.FileServerFS(static)
	mux.Handle("GET /", files)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"user": userFrom(r.Context()).Name, "version": version})
	})
	mux.HandleFunc("GET /api/apps", s.handleApps)
	mux.HandleFunc("POST /api/apps/{app}/stages/{stage}/rollout/{action}", s.handleRolloutAction)
	mux.HandleFunc("POST /api/apps/{app}/stages/{stage}/promote", s.handlePromote)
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
	apps := make([]AppView, len(s.cfg.Apps))
	var wg sync.WaitGroup
	for i := range s.cfg.Apps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			apps[i] = s.collectApp(ctx, &s.cfg.Apps[i])
		}()
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps, "argocdURL": s.cfg.ArgoCDURL, "time": s.now()})
}

func (s *Server) collectApp(ctx context.Context, app *AppConfig) AppView {
	view := AppView{Name: app.Name, Project: app.Project, Freight: []FreightView{}}
	if s.cfg.KargoURL != "" {
		view.KargoURL = strings.TrimRight(s.cfg.KargoURL, "/") + "/project/" + url.PathEscape(app.Project)
	}
	var freight FreightList
	freightErr := s.kube.Get(ctx, kargoPath(app.Project, "freights", ""), &freight)
	sortFreightNewestFirst(freight.Items)
	for i, f := range freight.Items {
		if i == 15 {
			break
		}
		view.Freight = append(view.Freight, freightView(&f))
	}
	tags := tagsByDigest(freight.Items)

	view.Stages = make([]StageView, len(app.Stages))
	var wg sync.WaitGroup
	for i := range app.Stages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := &app.Stages[i]
			sv := StageView{Name: sc.Name, Namespace: sc.Namespace, URL: sc.URL, Promotable: []FreightView{}}
			if sc.ArgoCDApp != "" && s.cfg.ArgoCDURL != "" {
				sv.ArgoCDURL = strings.TrimRight(s.cfg.ArgoCDURL, "/") + "/applications/argocd/" + url.PathEscape(sc.ArgoCDApp)
			}
			if freightErr != nil {
				sv.Errors = append(sv.Errors, "Kargo Freight: "+freightErr.Error())
			}
			var st Stage
			if err := s.kube.Get(ctx, kargoPath(app.Project, "stages", sc.Name), &st); err != nil {
				sv.Errors = append(sv.Errors, "Kargo Stage: "+err.Error())
			} else {
				applyStage(&sv, &st, freight.Items)
			}
			ro, err := s.collectRollout(ctx, sc, tags)
			if err != nil {
				sv.Errors = append(sv.Errors, "Rollout: "+err.Error())
			}
			sv.Rollout = ro
			view.Stages[i] = sv
		}()
	}
	wg.Wait()
	return view
}

func (s *Server) collectRollout(ctx context.Context, sc *StageConfig, tags map[string]string) (*RolloutView, error) {
	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); err != nil {
		return nil, err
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
	if err := errors.Join(errs...); err != nil {
		return nil, err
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
				return nil, err
			}
		}
	}
	return buildRolloutView(&ro, replicaSetVersions(sc.Rollout, sets.Items, tags), run, events.Items), nil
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

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) (*AppConfig, *StageConfig, bool) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Cross-site request refused."})
		return nil, nil, false
	}
	app, stage := s.cfg.find(r.PathValue("app"), r.PathValue("stage"))
	if stage == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "That app and stage are not in the portal's config."})
		return nil, nil, false
	}
	return app, stage, true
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
	log := s.log.With("user", user.Name, "app", app.Name, "stage", sc.Name, "action", action)

	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); err != nil {
		log.Error("read rollout", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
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

func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	app, sc, ok := s.resolve(w, r)
	if !ok {
		return
	}
	var body struct {
		Freight string `json:"freight"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || !validName(body.Freight) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Choose a Freight to promote."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	user := userFrom(r.Context())
	log := s.log.With("user", user.Name, "app", app.Name, "stage", sc.Name, "freight", body.Freight)

	var f Freight
	if err := s.kube.Get(ctx, kargoPath(app.Project, "freights", body.Freight), &f); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Kargo has no such Freight: " + err.Error()})
		return
	}
	promo := newPromotion(app.Project, sc.Name, body.Freight, s.now())
	if err := s.kube.Create(ctx, kargoPath(app.Project, "promotions", ""), promo, nil); err != nil {
		log.Error("create promotion", "err", err)
		// Kargo's webhook explains refusals, e.g. Freight not yet verified upstream.
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	fv := freightView(&f)
	log.Info("promotion created", "promotion", promo.Metadata.Name)
	var ro Rollout
	if err := s.kube.Get(ctx, rolloutPath(sc.Namespace, sc.Rollout), &ro); err == nil {
		s.recordEvent(ctx, &ro, "PortalPromotion", fmt.Sprintf("%s asked Kargo to promote %s to %s (%s)", user.Name, fv.Version, sc.Name, promo.Metadata.Name))
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "Kargo is promoting " + fv.Version + " to " + sc.Name + ".", "promotion": promo.Metadata.Name})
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

	s := &Server{cfg: cfg, kube: kube, log: log, pod: os.Getenv("POD_NAME"), now: time.Now}
	srv := &http.Server{
		Addr:              *listen,
		Handler:           Auth{Mode: *authMode, RequiredGroup: *group}.wrap(s.routes()),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("serving", "addr", *listen, "version", version, "apps", len(cfg.Apps))
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}
