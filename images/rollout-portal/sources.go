package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Prometheus supplies what the gateway's 2 s counters cannot: how the split
// looked over the whole canary, and each side's p95 latency. Its history
// trails real time by one 15 s scrape plus the rate window, which is why the
// live dots and numbers come from Gateway instead.
type Prometheus struct {
	base   string
	client *http.Client
}

func NewPrometheus(base string) *Prometheus {
	return &Prometheus{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 5 * time.Second}}
}

func getJSON(ctx context.Context, client *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

// promSeries is one series of a Prometheus vector or matrix result.
type promSeries struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
	Values [][2]any          `json:"values"`
}

func (p *Prometheus) query(ctx context.Context, path string, params url.Values) ([]promSeries, error) {
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []promSeries `json:"result"`
		} `json:"data"`
	}
	if err := getJSON(ctx, p.client, p.base+path+"?"+params.Encode(), &out); err != nil {
		return nil, err
	}
	if out.Status != "success" {
		return nil, fmt.Errorf("prometheus: %s", out.Error)
	}
	return out.Data.Result, nil
}

func sampleValue(v [2]any) (float64, bool) {
	s, ok := v[1].(string)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil && f == f // NaN is not a reading
}

func serviceMatcher(ns string, services ...string) string {
	quoted := make([]string, len(services))
	for i, s := range services {
		quoted[i] = regexp.QuoteMeta(s)
	}
	return fmt.Sprintf(`reporter="source",destination_service_namespace=%q,destination_service_name=~%q`, ns, strings.Join(quoted, "|"))
}

// P95 returns each Service's 95th-percentile latency in milliseconds over the
// last minute. A Service with no requests in that minute is left out.
func (p *Prometheus) P95(ctx context.Context, ns string, services ...string) (map[string]float64, error) {
	q := fmt.Sprintf(`histogram_quantile(0.95, sum by (le, destination_service_name) (rate(istio_request_duration_milliseconds_bucket{%s}[1m])))`,
		serviceMatcher(ns, services...))
	res, err := p.query(ctx, "/api/v1/query", url.Values{"query": {q}})
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, s := range res {
		if v, ok := sampleValue(s.Value); ok {
			out[s.Metric["destination_service_name"]] = v
		}
	}
	return out, nil
}

// SharePoint is the canary's share of requests at one moment.
type SharePoint struct {
	T     int64   `json:"t"` // Unix milliseconds
	Share float64 `json:"share"`
}

// Share returns the canary's measured share of requests between start and end.
func (p *Prometheus) Share(ctx context.Context, ns, stable, canary string, start, end time.Time, step time.Duration) ([]SharePoint, error) {
	q := fmt.Sprintf(`sum by (destination_service_name) (rate(istio_requests_total{%s}[1m]))`, serviceMatcher(ns, stable, canary))
	res, err := p.query(ctx, "/api/v1/query_range", url.Values{
		"query": {q}, "start": {strconv.FormatInt(start.Unix(), 10)}, "end": {strconv.FormatInt(end.Unix(), 10)},
		"step": {strconv.Itoa(int(step.Seconds()))},
	})
	if err != nil {
		return nil, err
	}
	byTime := map[int64]*[2]float64{} // seconds -> {stable, canary}
	for _, s := range res {
		idx := 0
		if s.Metric["destination_service_name"] == canary {
			idx = 1
		}
		for _, v := range s.Values {
			t, _ := v[0].(float64)
			f, ok := sampleValue(v)
			if !ok {
				continue
			}
			e := byTime[int64(t)]
			if e == nil {
				e = &[2]float64{}
				byTime[int64(t)] = e
			}
			e[idx] = f
		}
	}
	times := make([]int64, 0, len(byTime))
	for t := range byTime {
		times = append(times, t)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	out := []SharePoint{}
	for _, t := range times {
		e := byTime[t]
		if total := e[0] + e[1]; total > 0 {
			out = append(out, SharePoint{T: t * 1000, Share: e[1] / total})
		}
	}
	return out, nil
}

// Loki holds the gateway's access log.
type Loki struct {
	base   string
	client *http.Client
}

func NewLoki(base string) *Loki {
	return &Loki{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 5 * time.Second}}
}

// RequestLine is one request from the gateway's access log.
type RequestLine struct {
	Time       time.Time `json:"time"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Status     int       `json:"status"`
	DurationMS int       `json:"durationMs"`
	Service    string    `json:"service"` // the Service that answered
}

// accessLine matches Istio's default text access log: the request, response
// code, bytes in and out, total duration, and the upstream cluster, which
// names the Service and its namespace.
var accessLine = regexp.MustCompile(`^\[([^\]]+)\] "(\S+) (\S+) [^"]*" (\d+) \S+ \S+ \S+ "[^"]*" \d+ \d+ (\d+) .*outbound\|\d+\|\|([a-z0-9.-]+?)\.([a-z0-9-]+)\.svc`)

// idParents are the path segments whose next segment names one visitor's
// cart or order. The page is public, so the feed shows the route, not the id.
var idParents = map[string]bool{"cart": true, "carts": true, "order": true, "orders": true}

// routeTemplate drops the query string and replaces visitor identifiers with
// {id}, so "/api/carts/c-91f/items?x=1" is shown as "/api/carts/{id}/items".
func routeTemplate(p string) string {
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		if idParents[parts[i-1]] && parts[i] != "" && parts[i] != "add" && parts[i] != "remove" {
			parts[i] = "{id}"
		}
	}
	return strings.Join(parts, "/")
}

func parseAccessLine(line string) (RequestLine, string, bool) {
	m := accessLine.FindStringSubmatch(line)
	if m == nil {
		return RequestLine{}, "", false
	}
	t, err := time.Parse(time.RFC3339Nano, m[1])
	if err != nil {
		return RequestLine{}, "", false
	}
	status, _ := strconv.Atoi(m[4])
	ms, _ := strconv.Atoi(m[5])
	path := routeTemplate(m[3])
	if len(path) > 96 {
		path = path[:95] + "…"
	}
	return RequestLine{Time: t, Method: m[2], Path: path, Status: status, DurationMS: ms, Service: m[6]}, m[7], true
}

// Recent returns the newest requests the gateway sent to these Services,
// newest first.
func (l *Loki) Recent(ctx context.Context, ns string, services []string, limit int, since time.Duration) ([]RequestLine, error) {
	quoted := make([]string, len(services))
	for i, s := range services {
		quoted[i] = regexp.QuoteMeta(s)
	}
	// The filter runs inside Loki, so the page reads a dozen lines, not the
	// whole gateway log. The doubled backslashes survive both quoting layers.
	pattern := fmt.Sprintf(`outbound\\|[0-9]+\\|\\|(%s)\\.%s\\.svc`, strings.Join(quoted, "|"), regexp.QuoteMeta(ns))
	q := fmt.Sprintf(`{namespace="istio-system",container="istio-proxy"} |~ "%s"`, pattern)
	now := time.Now()
	params := url.Values{"query": {q}, "limit": {strconv.Itoa(limit)}, "direction": {"backward"},
		"start": {strconv.FormatInt(now.Add(-since).UnixNano(), 10)}, "end": {strconv.FormatInt(now.UnixNano(), 10)}}
	var out struct {
		Data struct {
			Result []struct {
				Values [][2]string `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := getJSON(ctx, l.client, l.base+"/loki/api/v1/query_range?"+params.Encode(), &out); err != nil {
		return nil, err
	}
	rows := []RequestLine{}
	for _, stream := range out.Data.Result {
		for _, v := range stream.Values {
			if row, ns2, ok := parseAccessLine(v[1]); ok && ns2 == ns {
				rows = append(rows, row)
			}
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Time.After(rows[j].Time) })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// ttlCache keeps a value for a short time so several open pages share one
// upstream read.
type ttlCache[V any] struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]ttlEntry[V]
}

type ttlEntry[V any] struct {
	val     V
	err     error
	expires time.Time
}

func newTTLCache[V any](ttl time.Duration) *ttlCache[V] {
	return &ttlCache[V]{ttl: ttl, entries: map[string]ttlEntry[V]{}}
}

func (c *ttlCache[V]) get(key string, fetch func() (V, error)) (V, error) {
	c.mu.Lock()
	e, ok := c.entries[key]
	c.mu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return e.val, e.err
	}
	val, err := fetch()
	c.mu.Lock()
	c.entries[key] = ttlEntry[V]{val, err, time.Now().Add(c.ttl)}
	// Keys include a moving window, so old ones would otherwise pile up.
	for k, old := range c.entries {
		if time.Now().After(old.expires.Add(time.Minute)) {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
	return val, err
}
