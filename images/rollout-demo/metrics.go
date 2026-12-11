package main

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Histogram buckets in seconds. They bracket the 500 ms latency limit used by
// canary analysis so p95 estimates are meaningful around that threshold.
var buckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

type seriesKey struct {
	path string
	code int
}

type histogram struct {
	counts []uint64 // per bucket, non-cumulative; last entry is +Inf
	sum    float64
	total  uint64
}

// Metrics is a minimal Prometheus text-format exporter. The app has no
// dependencies outside the standard library, which keeps the image tiny.
type Metrics struct {
	version string
	mu      sync.Mutex
	reqs    map[seriesKey]uint64
	dur     map[string]*histogram
}

func NewMetrics(version string) *Metrics {
	return &Metrics{version: version, reqs: map[seriesKey]uint64{}, dur: map[string]*histogram{}}
}

func (m *Metrics) observe(path string, code int, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reqs[seriesKey{path, code}]++
	h, ok := m.dur[path]
	if !ok {
		h = &histogram{counts: make([]uint64, len(buckets)+1)}
		m.dur[path] = h
	}
	s := d.Seconds()
	i := sort.SearchFloat64s(buckets, s) // first bucket with upper bound >= s
	h.counts[i]++
	h.sum += s
	h.total++
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// Instrument records requests to the listed paths only.
func (m *Metrics) Instrument(next http.Handler, paths ...string) http.Handler {
	tracked := map[string]bool{}
	for _, p := range paths {
		tracked[p] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !tracked[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r)
		m.observe(r.URL.Path, rec.code, time.Since(start))
	})
}

func (m *Metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	v := strconv.Quote(m.version)

	b.WriteString("# HELP demo_build_info Build information for the serving revision.\n")
	b.WriteString("# TYPE demo_build_info gauge\n")
	fmt.Fprintf(&b, "demo_build_info{version=%s} 1\n", v)

	b.WriteString("# HELP demo_http_requests_total HTTP requests by path and status code.\n")
	b.WriteString("# TYPE demo_http_requests_total counter\n")
	keys := make([]seriesKey, 0, len(m.reqs))
	for k := range m.reqs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].path != keys[j].path {
			return keys[i].path < keys[j].path
		}
		return keys[i].code < keys[j].code
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "demo_http_requests_total{path=%q,code=\"%d\",version=%s} %d\n",
			k.path, k.code, v, m.reqs[k])
	}

	b.WriteString("# HELP demo_http_request_duration_seconds HTTP request latency.\n")
	b.WriteString("# TYPE demo_http_request_duration_seconds histogram\n")
	paths := make([]string, 0, len(m.dur))
	for p := range m.dur {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		h := m.dur[p]
		var cum uint64
		for i, le := range buckets {
			cum += h.counts[i]
			fmt.Fprintf(&b, "demo_http_request_duration_seconds_bucket{path=%q,version=%s,le=\"%s\"} %d\n",
				p, v, strconv.FormatFloat(le, 'g', -1, 64), cum)
		}
		cum += h.counts[len(buckets)]
		fmt.Fprintf(&b, "demo_http_request_duration_seconds_bucket{path=%q,version=%s,le=\"+Inf\"} %d\n", p, v, cum)
		fmt.Fprintf(&b, "demo_http_request_duration_seconds_sum{path=%q,version=%s} %g\n", p, v, h.sum)
		fmt.Fprintf(&b, "demo_http_request_duration_seconds_count{path=%q,version=%s} %d\n", p, v, h.total)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}
