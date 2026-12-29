package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Gateway counts the requests the shared Istio Gateway sends to each Service.
//
// Prometheus keeps the same counters, but only every 15 s and with a rate
// window that trails each canary step by about 40 s. Reading the gateway
// pods' own metrics every 2 s is what lets the page show traffic as it moves.
type Gateway struct {
	kube      *Kube
	client    *http.Client
	namespace string
	selector  string
	port      string // the pods' metrics port
	every     time.Duration
	idleAfter time.Duration
	now       func() time.Time

	mu      sync.Mutex
	prev    map[string]map[seriesKey]float64 // pod -> last counter per series
	samples []gatewaySample
	touched time.Time
	failed  bool
}

// Keeping ten minutes of two-second samples is a few hundred small maps.
const maxGatewaySamples = 300

type serviceKey struct{ Namespace, Service string }

// seriesKey is one istio_requests_total series, reduced to what the page uses.
type seriesKey struct {
	serviceKey
	Failed bool
}

type serviceCount struct{ Total, Failed float64 }

type gatewaySample struct {
	At      time.Time
	Elapsed time.Duration // since the previous sample
	Counts  map[serviceKey]serviceCount
}

func NewGateway(kube *Kube, namespace, selector string) *Gateway {
	return &Gateway{kube: kube, client: &http.Client{Timeout: 1500 * time.Millisecond}, namespace: namespace,
		selector: selector, port: "15020", every: 2 * time.Second, idleAfter: 30 * time.Second, now: time.Now,
		prev: map[string]map[seriesKey]float64{}}
}

// Touch says someone is looking at the page. Reading ten megabytes of
// gateway metrics a minute for nobody would be wasted work.
func (g *Gateway) Touch() {
	g.mu.Lock()
	g.touched = g.now()
	g.mu.Unlock()
}

// Run reads the gateway until ctx ends.
func (g *Gateway) Run(ctx context.Context) {
	tick := time.NewTicker(g.every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			g.mu.Lock()
			watched := g.now().Sub(g.touched) < g.idleAfter
			g.mu.Unlock()
			if watched {
				g.Sample(ctx)
			}
		}
	}
}

// Sample reads every gateway pod once and records how many requests each
// Service received since the last read.
func (g *Gateway) Sample(ctx context.Context) {
	var pods PodList
	path := "/api/v1/namespaces/" + g.namespace + "/pods?labelSelector=" + url.QueryEscape(g.selector)
	if err := g.kube.Get(ctx, path, &pods); err != nil {
		g.mu.Lock()
		g.samples = nil
		g.prev = map[string]map[seriesKey]float64{}
		g.failed = true
		g.mu.Unlock()
		return
	}
	now := g.now()
	type reading struct {
		pod    string
		series map[seriesKey]float64
	}
	var wg sync.WaitGroup
	results := make([]*reading, len(pods.Items))
	for i, p := range pods.Items {
		if p.Status.Phase != "Running" || p.Status.PodIP == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if series, err := g.read(ctx, p.Status.PodIP); err == nil {
				results[i] = &reading{pod: p.Metadata.Name, series: series}
			}
		}()
	}
	wg.Wait()

	g.mu.Lock()
	defer g.mu.Unlock()
	if n := len(g.samples); n > 0 && now.Sub(g.samples[n-1].At) > 3*g.every {
		g.samples = nil
		g.prev = map[string]map[seriesKey]float64{}
	}
	counts := map[serviceKey]serviceCount{}
	seen := map[string]bool{}
	for i, p := range pods.Items {
		if p.Status.Phase == "Running" && p.Status.PodIP != "" && results[i] == nil {
			g.samples = nil
			g.prev = map[string]map[seriesKey]float64{}
			g.failed = true
			return
		}
	}
	for _, r := range results {
		if r == nil {
			continue
		}
		seen[r.pod] = true
		before, known := g.prev[r.pod]
		for k, v := range r.series {
			// A pod seen for the first time has no earlier reading to
			// subtract, and a counter that fell means the pod restarted.
			d := 0.0
			if known {
				d = v - before[k]
				if d < 0 {
					d = v
				}
			}
			c := counts[k.serviceKey]
			c.Total += d
			if k.Failed {
				c.Failed += d
			}
			counts[k.serviceKey] = c
		}
		g.prev[r.pod] = r.series
	}
	for pod := range g.prev {
		if !seen[pod] {
			delete(g.prev, pod)
		}
	}
	var elapsed time.Duration
	if n := len(g.samples); n > 0 {
		elapsed = now.Sub(g.samples[n-1].At)
	}
	if len(seen) == 0 {
		// No pod answered: leave a gap rather than a sample of zeros.
		g.samples = g.samples[:0]
		g.failed = true
		return
	}
	g.failed = false
	g.samples = append(g.samples, gatewaySample{At: now, Elapsed: elapsed, Counts: counts})
	if len(g.samples) > maxGatewaySamples {
		g.samples = g.samples[len(g.samples)-maxGatewaySamples:]
	}
}

// read fetches one pod's request counters. The filter is an unanchored
// regular expression on Envoy's own stat names, which carry an
// "istiocustom." prefix, so a leading ^ would match nothing.
func (g *Gateway) read(ctx context.Context, ip string) (map[seriesKey]float64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, g.port)+"/stats/prometheus?filter=istio_requests_total", nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway pod %s: %s", ip, resp.Status)
	}
	return parseRequestCounters(io.LimitReader(resp.Body, 16<<20))
}

// parseRequestCounters sums istio_requests_total by destination Service and
// whether the request failed. A failure is a 5xx answer, which includes the
// gateway's own 503 when no pod was ready. Code 0, a client that hung up, is
// not the app's failure. Only the gateway's own view (reporter "source")
// counts.
func parseRequestCounters(r io.Reader) (map[seriesKey]float64, error) {
	out := map[seriesKey]float64{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "istio_requests_total{") {
			continue
		}
		end := strings.LastIndex(line, "}")
		if end < 0 {
			continue
		}
		labels := parseLabels(line[len("istio_requests_total{"):end])
		value, err := strconv.ParseFloat(strings.TrimSpace(line[end+1:]), 64)
		if err != nil || labels["reporter"] != "source" {
			continue
		}
		svc := serviceKey{labels["destination_service_namespace"], labels["destination_service_name"]}
		if svc.Service == "" {
			continue
		}
		code := labels["response_code"]
		if code == "0" {
			continue
		}
		out[seriesKey{svc, strings.HasPrefix(code, "5")}] += value
	}
	return out, sc.Err()
}

// parseLabels reads Prometheus text labels: name="value" pairs, where a
// value may hold escaped quotes.
func parseLabels(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		eq := strings.Index(s, `="`)
		if eq < 0 {
			break
		}
		name := strings.TrimLeft(s[:eq], ", ")
		rest := s[eq+2:]
		var b strings.Builder
		i := 0
		for ; i < len(rest); i++ {
			if rest[i] == '\\' && i+1 < len(rest) {
				i++
				if rest[i] == 'n' {
					b.WriteByte('\n')
				} else {
					b.WriteByte(rest[i])
				}
				continue
			}
			if rest[i] == '"' {
				break
			}
			b.WriteByte(rest[i])
		}
		out[name] = b.String()
		if i+1 >= len(rest) {
			break
		}
		s = rest[i+1:]
	}
	return out
}

// Reading is what the gateway sent to one Service over a window.
type Reading struct {
	Rate   float64 // requests per second
	Failed float64 // failed requests per second
}

// Window sums the samples taken in the last d. Warm is false until at least
// two samples exist, because the first read only sets the baseline.
func (g *Gateway) Window(d time.Duration) (map[serviceKey]Reading, bool) {
	return g.WindowSince(d, time.Time{})
}

func (g *Gateway) WindowSince(d time.Duration, since time.Time) (map[serviceKey]Reading, bool) {
	readings, status := g.WindowState(d, since)
	return readings, status == "measured"
}

func (g *Gateway) WindowState(d time.Duration, since time.Time) (map[serviceKey]Reading, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed || len(g.samples) > 0 && g.now().Sub(g.samples[len(g.samples)-1].At) > 3*g.every {
		return nil, "unavailable"
	}
	if len(g.samples) == 0 {
		return nil, "warming"
	}
	cutoff := g.now().Add(-d)
	var span time.Duration
	sums := map[serviceKey]serviceCount{}
	for _, s := range g.samples {
		if s.At.Before(cutoff) || s.Elapsed <= 0 || s.At.Add(-s.Elapsed).Before(since) {
			continue
		}
		span += s.Elapsed
		for k, c := range s.Counts {
			t := sums[k]
			t.Total += c.Total
			t.Failed += c.Failed
			sums[k] = t
		}
	}
	if span == 0 {
		return nil, "warming"
	}
	out := make(map[serviceKey]Reading, len(sums))
	for k, c := range sums {
		out[k] = Reading{Rate: c.Total / span.Seconds(), Failed: c.Failed / span.Seconds()}
	}
	return out, "measured"
}
