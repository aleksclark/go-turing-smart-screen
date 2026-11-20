// Package signoz provides a client for querying SigNoz metrics and alerts.
package signoz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultQueryLookback is the metric query window. Do not widen this to hide staleness.
	DefaultQueryLookback = 5 * time.Minute
	// DefaultCacheExpiry is how long last-good samples may be shown as stale.
	DefaultCacheExpiry = 15 * time.Minute
	// DefaultHTTPTimeout bounds a single HTTP round trip.
	DefaultHTTPTimeout = 8 * time.Second
	// DefaultFetchTimeout bounds a full Fetch* call including parallel queries.
	DefaultFetchTimeout = 8 * time.Second
	// DefaultClockSkew tolerates response timestamp rounding and small host skew,
	// without treating genuinely future-dated telemetry as healthy.
	DefaultClockSkew = 5 * time.Second

	maxErrorLog  = 120
	maxBodyBytes = 1 << 20
)

// DefaultExpectedHosts is the default fleet membership used for coverage checks.
var DefaultExpectedHosts = []string{"node-1", "node-2", "node-3", "node-4", "node-5", "node-6"}

// DataState is an explicit telemetry freshness/error state. Empty/missing must
// never be presented as a fabricated zero or healthy empty result.
type DataState string

const (
	StateMissing DataState = "missing"
	StateFresh   DataState = "fresh"
	StatePartial DataState = "partial"
	StateStale   DataState = "stale"
	StateError   DataState = "error"
)

// HasValue reports whether the state carries a last-good numeric sample.
func (s DataState) HasValue() bool {
	return s == StateFresh || s == StateStale
}

// Point is a single validated metric sample.
type Point struct {
	Value     float64
	Timestamp time.Time
}

// HostValue is a per-host sample with explicit freshness state.
type HostValue struct {
	Host      string
	Value     float64
	Timestamp time.Time
	FetchedAt time.Time
	State     DataState
	Message   string
}

// Age returns how old the sample is relative to now.
func (h HostValue) Age(now time.Time) time.Duration {
	ts := h.Timestamp
	if ts.IsZero() {
		ts = h.FetchedAt
	}
	if ts.IsZero() || now.Before(ts) {
		return 0
	}
	return now.Sub(ts)
}

// Alert represents a firing SigNoz alert.
type Alert struct {
	Name     string
	State    string
	Severity string
	Labels   map[string]string
}

// MooseFSStats holds MooseFS cluster space information plus freshness.
type MooseFSStats struct {
	TotalSpace float64
	AvailSpace float64
	UsedPct    float64
	Timestamp  time.Time
	FetchedAt  time.Time
	State      DataState
	Message    string
}

// NodeStats holds per-node CPU and memory metrics with coverage.
type NodeStats struct {
	MemoryPct map[string]HostValue
	CPULoad   map[string]HostValue
	Expected  int
	MemoryOK  int // expected hosts with fresh memory %
	CPUOK     int // expected hosts with fresh CPU
	State     DataState
	Message   string
	FetchedAt time.Time
}

// AlertSnapshot is alert state plus freshness. A failed or stale fetch must
// not be treated as "no firing alerts".
type AlertSnapshot struct {
	Alerts    []Alert
	FetchedAt time.Time
	State     DataState
	Message   string
}

// Client queries SigNoz for metrics and alert state.
type Client struct {
	baseURL       string
	apiKey        string
	httpClient    *http.Client
	clock         Clock
	expectedHosts []string
	queryLookback time.Duration
	cacheExpiry   time.Duration
	freshWindow   time.Duration

	mu    sync.Mutex
	cache clientCache
}

type clientCache struct {
	moose     MooseFSStats
	hasMoose  bool
	mem       map[string]HostValue
	cpu       map[string]HostValue
	alerts    AlertSnapshot
	hasAlerts bool
}

// Option configures a Client.
type Option func(*Client)

// WithClock injects a clock (tests).
func WithClock(clock Clock) Option {
	return func(c *Client) {
		if clock != nil {
			c.clock = clock
		}
	}
}

// WithHTTPClient injects an HTTP client (tests).
func WithHTTPClient(h *http.Client) Option {
	return func(c *Client) {
		if h != nil {
			c.httpClient = h
		}
	}
}

// WithExpectedHosts sets fleet membership used for coverage. Empty falls back to default.
func WithExpectedHosts(hosts []string) Option {
	return func(c *Client) {
		cleaned := cleanHosts(hosts)
		if len(cleaned) > 0 {
			c.expectedHosts = cleaned
		}
	}
}

// WithCacheExpiry overrides last-good expiry (tests).
func WithCacheExpiry(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.cacheExpiry = d
		}
	}
}

// New creates a new SigNoz client.
func New(baseURL, apiKey string, opts ...Option) *Client {
	if baseURL == "" {
		baseURL = "http://localhost:3301"
	}
	c := &Client{
		baseURL:       strings.TrimRight(baseURL, "/"),
		apiKey:        apiKey,
		clock:         SystemClock{},
		queryLookback: DefaultQueryLookback,
		cacheExpiry:   DefaultCacheExpiry,
		freshWindow:   DefaultQueryLookback,
		cache: clientCache{
			mem: make(map[string]HostValue),
			cpu: make(map[string]HostValue),
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.clock == nil {
		c.clock = SystemClock{}
	}
	if len(c.expectedHosts) == 0 {
		c.expectedHosts = append([]string(nil), DefaultExpectedHosts...)
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{Timeout: DefaultHTTPTimeout}
	}
	if c.cache.mem == nil {
		c.cache.mem = make(map[string]HostValue)
	}
	if c.cache.cpu == nil {
		c.cache.cpu = make(map[string]HostValue)
	}
	return c
}

// ExpectedHosts returns a copy of the configured fleet host list.
func (c *Client) ExpectedHosts() []string {
	out := make([]string, len(c.expectedHosts))
	copy(out, c.expectedHosts)
	return out
}

func cleanHosts(hosts []string) []string {
	var out []string
	seen := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

func ensureCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// FetchMooseFS queries MooseFS cluster space metrics.
func (c *Client) FetchMooseFS(ctx context.Context) (*MooseFSStats, error) {
	ctx = ensureCtx(ctx)
	now := c.clock.Now()
	end := now.UnixMilli()
	start := now.Add(-c.queryLookback).UnixMilli()

	type result struct {
		p   Point
		err error
	}
	var totalRes, availRes result
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		p, err := c.queryMetricLast(ctx, "moosefs.cluster.total_space", start, end)
		totalRes = result{p, err}
	}()
	go func() {
		defer wg.Done()
		p, err := c.queryMetricLast(ctx, "moosefs.cluster.avail_space", start, end)
		availRes = result{p, err}
	}()
	wg.Wait()

	live := MooseFSStats{FetchedAt: now, State: StateMissing}
	var fetchErr error
	switch {
	case totalRes.err != nil && availRes.err != nil:
		fetchErr = joinErrs([]error{
			fmt.Errorf("total_space: %w", totalRes.err),
			fmt.Errorf("avail_space: %w", availRes.err),
		})
		live.State = classifyFetchErr(totalRes.err)
		live.Message = bound(fetchErr.Error(), maxErrorLog)
	case totalRes.err != nil:
		fetchErr = fmt.Errorf("total_space: %w", totalRes.err)
		live.State = classifyFetchErr(totalRes.err)
		live.Message = bound(fetchErr.Error(), maxErrorLog)
	case availRes.err != nil:
		fetchErr = fmt.Errorf("avail_space: %w", availRes.err)
		live.State = classifyFetchErr(availRes.err)
		live.Message = bound(fetchErr.Error(), maxErrorLog)
	case !c.pointFresh(totalRes.p, now) || !c.pointFresh(availRes.p, now):
		live.State = StateMissing
		live.Message = fmt.Sprintf("mooseFS sample ages total=%.1fs avail=%.1fs", now.Sub(totalRes.p.Timestamp).Seconds(), now.Sub(availRes.p.Timestamp).Seconds())
	case totalRes.p.Value <= 0 || availRes.p.Value < 0 || availRes.p.Value > totalRes.p.Value:
		live.State = StateMissing
		live.Message = "invalid mooseFS space values"
	default:
		ts := totalRes.p.Timestamp
		if availRes.p.Timestamp.Before(ts) {
			ts = availRes.p.Timestamp
		}
		live = MooseFSStats{
			TotalSpace: totalRes.p.Value,
			AvailSpace: availRes.p.Value,
			UsedPct:    (totalRes.p.Value - availRes.p.Value) / totalRes.p.Value * 100,
			Timestamp:  ts,
			FetchedAt:  now,
			State:      StateFresh,
		}
	}

	return c.overlayMoose(live, fetchErr)
}

func (c *Client) pointFresh(p Point, now time.Time) bool {
	if p.Timestamp.IsZero() {
		return false
	}
	age := now.Sub(p.Timestamp)
	return age >= -DefaultClockSkew && age <= c.freshWindow
}

func classifyFetchErr(err error) DataState {
	if err == nil {
		return StateMissing
	}
	if errorsIsNoData(err) {
		return StateMissing
	}
	return StateError
}

func errorsIsNoData(err error) bool {
	return err != nil && strings.Contains(err.Error(), errNoData.Error())
}

// FetchNodeStats queries per-node memory usage and CPU load.
func (c *Client) FetchNodeStats(ctx context.Context) (*NodeStats, error) {
	ctx = ensureCtx(ctx)
	now := c.clock.Now()
	end := now.UnixMilli()
	start := now.Add(-c.queryLookback).UnixMilli()

	jobs := []struct {
		name, metric, filter string
	}{
		{"mem.used", "system.memory.usage", "state = 'used'"},
		{"mem.free", "system.memory.usage", "state = 'free'"},
		{"mem.cached", "system.memory.usage", "state = 'cached'"},
		{"mem.buffered", "system.memory.usage", "state = 'buffered'"},
		{"cpu", "system.cpu.load_average.1m", ""},
	}

	type gRes struct {
		name   string
		points map[string]Point
		err    error
	}
	out := make([]gRes, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func(i int, job struct{ name, metric, filter string }) {
			defer wg.Done()
			pts, err := c.queryMetricGrouped(ctx, job.metric, hostLabelKey, "avg", job.filter, start, end)
			if pts == nil {
				pts = map[string]Point{}
			}
			out[i] = gRes{job.name, pts, err}
		}(i, job)
	}
	wg.Wait()

	byName := make(map[string]gRes, len(out))
	var errs []error
	queryFailed := 0
	for _, r := range out {
		byName[r.name] = r
		if r.err != nil {
			queryFailed++
			errs = append(errs, fmt.Errorf("%s: %w", r.name, r.err))
		}
	}
	fetchErr := joinErrs(errs)

	memUsed := byName["mem.used"].points
	memFree := byName["mem.free"].points
	memCached := byName["mem.cached"].points
	memBuffered := byName["mem.buffered"].points
	cpuLoad := byName["cpu"].points

	liveMem := make(map[string]HostValue)
	liveCPU := make(map[string]HostValue)

	hosts := uniqueHostNames(c.expectedHosts, memUsed, cpuLoad)
	for _, host := range hosts {
		if hv, ok := computeMemoryPct(memUsed, memFree, memCached, memBuffered, host, now, c.freshWindow); ok {
			hv.FetchedAt = now
			liveMem[host] = hv
		} else {
			liveMem[host] = HostValue{Host: host, State: StateMissing, FetchedAt: now}
		}
		if p, ok := cpuLoad[host]; ok && p.Value >= 0 && c.pointFresh(p, now) {
			liveCPU[host] = HostValue{
				Host:      host,
				Value:     p.Value,
				Timestamp: p.Timestamp,
				FetchedAt: now,
				State:     StateFresh,
			}
		} else {
			liveCPU[host] = HostValue{Host: host, State: StateMissing, FetchedAt: now}
		}
	}

	mem := c.overlayHosts("mem", liveMem, now)
	cpu := c.overlayHosts("cpu", liveCPU, now)

	stats := &NodeStats{
		MemoryPct: mem,
		CPULoad:   cpu,
		Expected:  len(c.expectedHosts),
		FetchedAt: now,
	}
	stats.MemoryOK = countFresh(mem, c.expectedHosts)
	stats.CPUOK = countFresh(cpu, c.expectedHosts)
	stats.State, stats.Message = nodeOverallState(stats, queryFailed, len(jobs), fetchErr)

	if fetchErr != nil && stats.State == StateError {
		return stats, fetchErr
	}
	return stats, nil
}

func nodeOverallState(stats *NodeStats, queryFailed, queryTotal int, fetchErr error) (DataState, string) {
	expected := stats.Expected
	if expected == 0 {
		expected = 1
	}
	usableMem := countUsable(stats.MemoryPct, nil)
	usableCPU := countUsable(stats.CPULoad, nil)
	freshAny := stats.MemoryOK + stats.CPUOK
	staleOnly := (usableMem+usableCPU) > 0 && freshAny == 0

	msg := ""
	if fetchErr != nil {
		msg = bound(fetchErr.Error(), maxErrorLog)
	}

	switch {
	case queryFailed == queryTotal && usableMem+usableCPU == 0:
		if msg == "" {
			msg = "all node queries failed"
		}
		return StateError, msg
	case stats.MemoryOK >= expected && stats.CPUOK >= expected:
		return StateFresh, ""
	case staleOnly:
		if msg == "" {
			msg = fmt.Sprintf("stale last-good mem %d/%d cpu %d/%d", usableMem, expected, usableCPU, expected)
		}
		return StateStale, msg
	case stats.MemoryOK == 0 && stats.CPUOK == 0 && usableMem+usableCPU == 0:
		if msg == "" {
			msg = "no node data"
		}
		return StateMissing, msg
	default:
		if msg == "" {
			msg = fmt.Sprintf("coverage mem %d/%d cpu %d/%d", stats.MemoryOK, expected, stats.CPUOK, expected)
		}
		return StatePartial, msg
	}
}

func countFresh(values map[string]HostValue, expected []string) int {
	n := 0
	if len(expected) == 0 {
		for _, hv := range values {
			if hv.State == StateFresh {
				n++
			}
		}
		return n
	}
	for _, h := range expected {
		if values[h].State == StateFresh {
			n++
		}
	}
	return n
}

func countUsable(values map[string]HostValue, expected []string) int {
	n := 0
	if len(expected) == 0 {
		for _, hv := range values {
			if hv.State.HasValue() {
				n++
			}
		}
		return n
	}
	for _, h := range expected {
		if values[h].State.HasValue() {
			n++
		}
	}
	return n
}

func computeMemoryPct(used, free, cached, buffered map[string]Point, host string, now time.Time, fresh time.Duration) (HostValue, bool) {
	u, uok := used[host]
	f, fok := free[host]
	ca, cok := cached[host]
	b, bok := buffered[host]
	if !uok || !fok || !cok || !bok {
		return HostValue{Host: host, State: StateMissing}, false
	}
	points := []Point{u, f, ca, b}
	oldest := u.Timestamp
	for _, p := range points {
		if p.Timestamp.IsZero() {
			return HostValue{Host: host, State: StateMissing}, false
		}
		age := now.Sub(p.Timestamp)
		if age < -DefaultClockSkew || age > fresh {
			return HostValue{Host: host, State: StateMissing}, false
		}
		if p.Value < 0 {
			return HostValue{Host: host, State: StateMissing}, false
		}
		if p.Timestamp.Before(oldest) {
			oldest = p.Timestamp
		}
	}
	total := u.Value + f.Value + ca.Value + b.Value
	if total <= 0 {
		return HostValue{Host: host, State: StateMissing}, false
	}
	pct := u.Value / total * 100
	return HostValue{
		Host:      host,
		Value:     pct,
		Timestamp: oldest,
		State:     StateFresh,
	}, true
}

func uniqueHostNames(expected []string, maps ...map[string]Point) []string {
	seen := make(map[string]bool, len(expected)+8)
	out := make([]string, 0, len(expected)+8)
	for _, h := range expected {
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	var extra []string
	for _, m := range maps {
		for h := range m {
			if h == "" || seen[h] {
				continue
			}
			seen[h] = true
			extra = append(extra, h)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		out = append(out, extra...)
	}
	return out
}

func (c *Client) overlayHosts(kind string, live map[string]HostValue, now time.Time) map[string]HostValue {
	c.mu.Lock()
	defer c.mu.Unlock()

	var cached map[string]HostValue
	if kind == "mem" {
		cached = c.cache.mem
	} else {
		cached = c.cache.cpu
	}
	if cached == nil {
		cached = map[string]HostValue{}
	}

	hosts := make([]string, 0, len(live)+len(cached))
	seen := map[string]bool{}
	for h := range live {
		if !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	for h := range cached {
		if !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}

	out := make(map[string]HostValue, len(hosts))
	newCache := make(map[string]HostValue, len(hosts))
	for _, h := range hosts {
		lv := live[h]
		lv.Host = h
		ov := overlayHost(lv, cached[h], now, c.cacheExpiry)
		out[h] = ov
		if ov.State.HasValue() {
			stored := ov
			if lv.State == StateFresh {
				stored = lv
			}
			newCache[h] = stored
		}
	}
	if kind == "mem" {
		c.cache.mem = newCache
	} else {
		c.cache.cpu = newCache
	}
	return out
}

func overlayHost(live, cached HostValue, now time.Time, expiry time.Duration) HostValue {
	if live.State == StateFresh {
		return live
	}
	if cached.State.HasValue() && cacheValid(cached, now, expiry) {
		stale := cached
		stale.State = StateStale
		if live.Message != "" {
			stale.Message = live.Message
		}
		return stale
	}
	if live.State == "" {
		live.State = StateMissing
	}
	return live
}

func cacheValid(hv HostValue, now time.Time, expiry time.Duration) bool {
	last := hv.FetchedAt
	if last.IsZero() {
		last = hv.Timestamp
	}
	if last.IsZero() {
		return false
	}
	return now.Sub(last) <= expiry
}

func (c *Client) overlayMoose(live MooseFSStats, fetchErr error) (*MooseFSStats, error) {
	now := c.clock.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if live.State == StateFresh {
		c.cache.moose = live
		c.cache.hasMoose = true
		return &live, nil
	}
	if c.cache.hasMoose && cacheValid(HostValue{
		FetchedAt: c.cache.moose.FetchedAt,
		Timestamp: c.cache.moose.Timestamp,
		State:     c.cache.moose.State,
	}, now, c.cacheExpiry) {
		stale := c.cache.moose
		stale.State = StateStale
		if fetchErr != nil {
			stale.Message = bound(fetchErr.Error(), maxErrorLog)
		} else if live.Message != "" {
			stale.Message = live.Message
		}
		return &stale, fetchErr
	}
	if live.State == "" {
		live.State = StateMissing
	}
	if fetchErr != nil && live.State != StateError {
		if !errorsIsNoData(fetchErr) {
			live.State = StateError
		}
		live.Message = bound(fetchErr.Error(), maxErrorLog)
	}
	return &live, fetchErr
}

// FetchAlerts returns currently firing alerts with explicit freshness.
func (c *Client) FetchAlerts(ctx context.Context) (*AlertSnapshot, error) {
	ctx = ensureCtx(ctx)
	now := c.clock.Now()
	live := AlertSnapshot{FetchedAt: now, State: StateError}

	body, code, err := c.do(ctx, http.MethodGet, "/api/v1/rules", "")
	if err != nil {
		live.Message = bound(err.Error(), maxErrorLog)
		return c.overlayAlerts(live, err)
	}
	if err := checkHTTPStatus(code, http.MethodGet, "/api/v1/rules"); err != nil {
		live.Message = bound(err.Error(), maxErrorLog)
		return c.overlayAlerts(live, err)
	}
	alerts, err := parseAlerts(body)
	if err != nil {
		live.Message = bound(err.Error(), maxErrorLog)
		return c.overlayAlerts(live, err)
	}
	live.Alerts = alerts
	live.State = StateFresh
	live.Message = ""
	return c.overlayAlerts(live, nil)
}

func (c *Client) overlayAlerts(live AlertSnapshot, fetchErr error) (*AlertSnapshot, error) {
	now := c.clock.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if live.State == StateFresh {
		c.cache.alerts = live
		c.cache.hasAlerts = true
		return &live, nil
	}
	if c.cache.hasAlerts && now.Sub(c.cache.alerts.FetchedAt) <= c.cacheExpiry {
		stale := c.cache.alerts
		stale.State = StateStale
		if fetchErr != nil {
			stale.Message = bound(fetchErr.Error(), maxErrorLog)
		} else if live.Message != "" {
			stale.Message = live.Message
		}
		return &stale, fetchErr
	}
	if live.State == "" {
		live.State = StateError
	}
	if fetchErr != nil {
		live.Message = bound(fetchErr.Error(), maxErrorLog)
	}
	return &live, fetchErr
}

func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("SIGNOZ-API-KEY", c.apiKey)
	}
}

func (c *Client) do(ctx context.Context, method, path, body string) ([]byte, int, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rdr)
	if err != nil {
		return nil, 0, err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	limited, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return limited, resp.StatusCode, nil
}

func checkHTTPStatus(code int, method, path string) error {
	if code >= 200 && code < 300 {
		return nil
	}
	text := http.StatusText(code)
	if text == "" {
		text = "unknown status"
	}
	method = strings.TrimSpace(method)
	path = strings.TrimSpace(path)
	if path == "" {
		path = "/"
	}
	return fmt.Errorf("signoz HTTP %d %s %s %s", code, text, method, path)
}

func (c *Client) queryMetricLast(ctx context.Context, metricName string, start, end int64) (Point, error) {
	payload := fmt.Sprintf(`{
		"start": %d,
		"end": %d,
		"compositeQuery": {
			"queryType": "builder",
			"panelType": "value",
			"builderQueries": {
				"A": {
					"dataSource": "metrics",
					"queryName": "A",
					"aggregateOperator": "avg",
					"aggregateAttribute": {
						"key": "%s",
						"dataType": "float64",
						"type": "Gauge",
						"isMonotonic": false
					},
					"timeAggregation": "avg",
					"spaceAggregation": "avg",
					"disabled": false,
					"expression": "A",
					"reduceTo": "last",
					"stepInterval": 60
				}
			}
		}
	}`, start, end, metricName)

	body, code, err := c.do(ctx, http.MethodPost, "/api/v3/query_range", payload)
	if err != nil {
		return Point{}, err
	}
	if err := checkHTTPStatus(code, http.MethodPost, "/api/v3/query_range"); err != nil {
		return Point{}, err
	}
	return parseLastPoint(body, c.clock.Now())
}

func (c *Client) queryMetricGrouped(ctx context.Context, metricName, groupBy, aggOp, filter string, start, end int64) (map[string]Point, error) {
	filterClause := ""
	if filter != "" {
		key, value, ok := parseFilter(filter)
		if !ok {
			return nil, fmt.Errorf("invalid metric filter %q", filter)
		}
		filterClause = fmt.Sprintf(`,"filters": {"items": [{"key": {"key": "%s"}, "op": "=", "value": "%s"}], "op": "AND"}`,
			key, value)
	}

	payload := fmt.Sprintf(`{
		"start": %d,
		"end": %d,
		"compositeQuery": {
			"queryType": "builder",
			"panelType": "graph",
			"builderQueries": {
				"A": {
					"dataSource": "metrics",
					"queryName": "A",
					"aggregateOperator": "%s",
					"aggregateAttribute": {
						"key": "%s",
						"dataType": "float64",
						"type": "Gauge",
						"isMonotonic": false
					},
					"timeAggregation": "%s",
					"spaceAggregation": "%s",
					"disabled": false,
					"expression": "A",
					"groupBy": [{"key": "%s", "dataType": "string", "type": "tag", "isColumn": false}],
					"stepInterval": 60
					%s
				}
			}
		}
	}`, start, end, aggOp, metricName, aggOp, aggOp, groupBy, filterClause)

	body, code, err := c.do(ctx, http.MethodPost, "/api/v3/query_range", payload)
	if err != nil {
		return nil, err
	}
	if err := checkHTTPStatus(code, http.MethodPost, "/api/v3/query_range"); err != nil {
		return nil, err
	}
	return parseGroupedPoints(body, c.clock.Now())
}

func joinErrs(errs []error) error {
	var parts []string
	for _, e := range errs {
		if e != nil {
			parts = append(parts, bound(e.Error(), 80))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return errors.New(strings.Join(parts, "; "))
}

// FormatBytes formats bytes to human-readable form.
func FormatBytes(bytes float64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
		TB = GB * 1024
		PB = TB * 1024
	)
	switch {
	case bytes >= PB:
		return fmt.Sprintf("%.1f PB", bytes/PB)
	case bytes >= TB:
		return fmt.Sprintf("%.1f TB", bytes/TB)
	case bytes >= GB:
		return fmt.Sprintf("%.1f GB", bytes/GB)
	case bytes >= MB:
		return fmt.Sprintf("%.0f MB", bytes/MB)
	default:
		return fmt.Sprintf("%.0f KB", bytes/KB)
	}
}
