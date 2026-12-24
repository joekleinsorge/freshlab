// Command rollout-demo is a small web service for exercising Argo Rollouts
// canaries and Kargo promotions.
//
// Every response carries the serving version and a colour derived from it, so
// the browser page can show the live traffic split between stable and canary.
// Faults (error rate and added latency) can be baked into a build or set per
// environment, which lets a release deliberately fail canary analysis.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Build-time defaults, set with -ldflags "-X main.version=...".
var (
	version          = "dev"
	defaultErrorRate = "0"
	defaultLatencyMS = "0"
	// note is a one-line description of the release, shown under the banner.
	note = ""
	// defaultColor overrides the colour derived from the version when a release
	// wants a hand-picked one; empty keeps colorFor.
	defaultColor = ""
	// defaultLayout is "centered" or "split" and changes how the banner is laid out.
	defaultLayout = "centered"
)

//go:embed index.html
var indexHTML []byte

// Config is the runtime behaviour of one server process.
type Config struct {
	Version   string
	Note      string
	Layout    string
	Color     string
	Stage     string
	Pod       string
	ErrorRate float64       // fraction of /api/info requests answered with 500
	Latency   time.Duration // added to every /api/info request
}

func loadConfig() (Config, error) {
	cfg := Config{
		Version: version,
		Note:    strings.TrimSpace(note),
		Layout:  env("LAYOUT", defaultLayout),
		Stage:   env("STAGE", "local"),
		Pod:     env("POD_NAME", hostname()),
	}
	fallbackColor := defaultColor
	if fallbackColor == "" {
		fallbackColor = colorFor(cfg.Version)
	}
	cfg.Color = env("COLOR", fallbackColor)
	if cfg.Layout != "centered" && cfg.Layout != "split" {
		return cfg, fmt.Errorf("LAYOUT must be centered or split")
	}

	rate, err := strconv.ParseFloat(env("ERROR_RATE", defaultErrorRate), 64)
	if err != nil || rate < 0 || rate > 1 {
		return cfg, fmt.Errorf("ERROR_RATE must be between 0 and 1")
	}
	cfg.ErrorRate = rate

	ms, err := strconv.Atoi(env("LATENCY_MS", defaultLatencyMS))
	if err != nil || ms < 0 {
		return cfg, fmt.Errorf("LATENCY_MS must be a non-negative integer")
	}
	cfg.Latency = time.Duration(ms) * time.Millisecond
	return cfg, nil
}

// colorFor maps a version string to a stable, saturated hue so each release
// is visually distinct without anyone choosing colours by hand.
func colorFor(v string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(v))
	return fmt.Sprintf("hsl(%d 70%% 50%%)", h.Sum32()%360)
}

// Info is the JSON body of /api/info.
type Info struct {
	Version string `json:"version"`
	Note    string `json:"note,omitempty"`
	Layout  string `json:"layout,omitempty"`
	Color   string `json:"color"`
	Stage   string `json:"stage"`
	Pod     string `json:"pod"`
	Error   string `json:"error,omitempty"`
}

func newHandler(cfg Config, m *Metrics, roll func() float64) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})

	mux.HandleFunc("GET /api/info", func(w http.ResponseWriter, _ *http.Request) {
		if cfg.Latency > 0 {
			time.Sleep(cfg.Latency)
		}
		info := Info{Version: cfg.Version, Note: cfg.Note, Layout: cfg.Layout, Color: cfg.Color, Stage: cfg.Stage, Pod: cfg.Pod}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if roll() < cfg.ErrorRate {
			info.Error = "injected failure"
			w.WriteHeader(http.StatusInternalServerError)
		}
		_ = json.NewEncoder(w).Encode(info)
	})

	// Probes and metrics are not instrumented, so they cannot skew analysis.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", m)

	return m.Instrument(mux, "/api/info", "/")
}

func main() {
	listen := flag.String("listen", ":8080", "address to serve HTTP on")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig()
	if err != nil {
		log.Error("invalid configuration", "err", err)
		os.Exit(2)
	}

	metrics := NewMetrics(cfg.Version)
	srv := &http.Server{
		Addr:              *listen,
		Handler:           newHandler(cfg, metrics, rand.Float64),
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

	log.Info("serving", "addr", *listen, "version", cfg.Version, "color", cfg.Color,
		"stage", cfg.Stage, "errorRate", cfg.ErrorRate, "latency", cfg.Latency.String())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}
