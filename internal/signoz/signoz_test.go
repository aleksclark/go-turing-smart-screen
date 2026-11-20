package signoz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func groupedBody(now time.Time, series map[string]string) []byte {
	type val struct {
		Timestamp int64  `json:"timestamp"`
		Value     string `json:"value"`
	}
	type ser struct {
		Labels map[string]string `json:"labels"`
		Values []val             `json:"values"`
	}
	var ss []ser
	ts := now.Add(-30 * time.Second).UnixMilli()
	for host, v := range series {
		ss = append(ss, ser{
			Labels: map[string]string{
				"os.type":   "linux",
				"host.name": host,
				"decoy":     "first-if-iterated",
			},
			Values: []val{{Timestamp: ts, Value: v}},
		})
	}
	env := map[string]any{
		"status": "success",
		"data": map[string]any{
			"result": []map[string]any{{
				"queryName": "A",
				"series":    ss,
			}},
		},
	}
	b, _ := json.Marshal(env)
	return b
}

func lastBody(now time.Time, value string) []byte {
	ts := now.Add(-30 * time.Second).UnixMilli()
	return []byte(fmt.Sprintf(`{"status":"success","data":{"result":[{"series":[{"values":[{"timestamp":%d,"value":%q}]}]}]}}`, ts, value))
}

func emptyBody() []byte {
	return []byte(`{"status":"success","data":{"result":[]}}`)
}

type routeSpec struct {
	status  int
	body    []byte
	delay   time.Duration
	partial map[string]map[string]string // metric/filter -> host->value
	last    map[string]string            // metric -> value
	alerts  []byte
}

func signozHandler(t *testing.T, clock Clock, spec *routeSpec) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if spec.delay > 0 {
			select {
			case <-time.After(spec.delay):
			case <-r.Context().Done():
				return
			}
		}
		if r.URL.Path == "/api/v1/rules" {
			if spec.status != 0 && spec.status != 200 && spec.alerts == nil && spec.body != nil {
				w.WriteHeader(spec.status)
				_, _ = w.Write(spec.body)
				return
			}
			if spec.status != 0 && spec.status != 200 && spec.alerts != nil {
				w.WriteHeader(spec.status)
				_, _ = w.Write(spec.alerts)
				return
			}
			if spec.status != 0 && spec.status != 200 && spec.alerts == nil {
				w.WriteHeader(spec.status)
				_, _ = w.Write([]byte(`{"status":"error"}`))
				return
			}
			if spec.alerts != nil {
				w.WriteHeader(200)
				_, _ = w.Write(spec.alerts)
				return
			}
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"status":"success","data":{"rules":[]}}`))
			return
		}
		if r.URL.Path != "/api/v3/query_range" {
			http.NotFound(w, r)
			return
		}
		reqBody, _ := io.ReadAll(r.Body)
		b := string(reqBody)
		now := clock.Now()

		if spec.status != 0 && spec.status != 200 && spec.body != nil {
			w.WriteHeader(spec.status)
			_, _ = w.Write(spec.body)
			return
		}

		write := func(body []byte) {
			w.WriteHeader(200)
			_, _ = w.Write(body)
		}

		switch {
		case strings.Contains(b, "moosefs.cluster.total_space"):
			if v, ok := spec.last["moosefs.cluster.total_space"]; ok {
				write(lastBody(now, v))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "moosefs.cluster.avail_space"):
			if v, ok := spec.last["moosefs.cluster.avail_space"]; ok {
				write(lastBody(now, v))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "system.cpu.load_average.1m"):
			if series, ok := spec.partial["cpu"]; ok {
				write(groupedBody(now, series))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "system.memory.usage") && strings.Contains(b, `"value": "used"`):
			if series, ok := spec.partial["used"]; ok {
				write(groupedBody(now, series))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "system.memory.usage") && strings.Contains(b, `"value": "free"`):
			if series, ok := spec.partial["free"]; ok {
				write(groupedBody(now, series))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "system.memory.usage") && strings.Contains(b, `"value": "cached"`):
			if series, ok := spec.partial["cached"]; ok {
				write(groupedBody(now, series))
				return
			}
			write(emptyBody())
		case strings.Contains(b, "system.memory.usage") && strings.Contains(b, `"value": "buffered"`):
			if series, ok := spec.partial["buffered"]; ok {
				write(groupedBody(now, series))
				return
			}
			write(emptyBody())
		default:
			write(emptyBody())
		}
	})
}

func newTestClient(t *testing.T, clock Clock, spec *routeSpec, opts ...Option) (*Client, *httptest.Server) {
	t.Helper()
	if clock == nil {
		clock = SystemClock{}
	}
	srv := httptest.NewServer(signozHandler(t, clock, spec))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	hc := srv.Client()
	hc.Timeout = 8 * time.Second
	all := []Option{WithClock(clock), WithHTTPClient(hc)}
	all = append(all, opts...)
	return New(srv.URL, "test-key", all...), srv
}

func TestFetchNodeStats_EmptyNotZero(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{})
	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatalf("empty fetch err = %v", err)
	}
	if stats.State != StateMissing && stats.State != StatePartial {
		// 0 fresh of 6 expected is missing
		if stats.MemoryOK != 0 || stats.CPUOK != 0 {
			t.Fatalf("state=%s memOK=%d cpuOK=%d", stats.State, stats.MemoryOK, stats.CPUOK)
		}
	}
	if stats.State != StateMissing {
		t.Fatalf("state = %s, want missing", stats.State)
	}
	for _, h := range DefaultExpectedHosts {
		if hv := stats.MemoryPct[h]; hv.State.HasValue() || hv.Value != 0 {
			t.Fatalf("memory %s fabricated: %+v", h, hv)
		}
		if hv := stats.CPULoad[h]; hv.State.HasValue() || hv.Value != 0 {
			t.Fatalf("cpu %s fabricated: %+v", h, hv)
		}
	}
}

func TestFetchNodeStats_PartialCPUOnly(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		partial: map[string]map[string]string{
			"cpu": {"node-5": "2.5"},
		},
	})
	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.State != StatePartial {
		t.Fatalf("state = %s, want partial", stats.State)
	}
	if stats.CPUOK != 1 || stats.MemoryOK != 0 {
		t.Fatalf("coverage cpu=%d mem=%d", stats.CPUOK, stats.MemoryOK)
	}
	if stats.CPULoad["node-5"].State != StateFresh || stats.CPULoad["node-5"].Value != 2.5 {
		t.Fatalf("node-5 cpu = %+v", stats.CPULoad["node-5"])
	}
	if stats.CPULoad["node-1"].State.HasValue() {
		t.Fatalf("node-1 cpu should be missing: %+v", stats.CPULoad["node-1"])
	}
}

func TestFetchNodeStats_IncompleteMemoryDenominator(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		partial: map[string]map[string]string{
			"used":   {"node-1": "8"},
			"free":   {"node-1": "4"},
			"cached": {"node-1": "2"},
			// buffered missing
		},
	})
	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hv := stats.MemoryPct["node-1"]
	if hv.State.HasValue() {
		t.Fatalf("computed mem%% from partial denominator: %+v", hv)
	}
}

func TestFetchNodeStats_CompleteMemoryPercent(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		partial: map[string]map[string]string{
			"used":     {"node-1": "8"},
			"free":     {"node-1": "4"},
			"cached":   {"node-1": "2"},
			"buffered": {"node-1": "2"},
			"cpu":      {"node-1": "0.5"},
		},
	})
	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hv := stats.MemoryPct["node-1"]
	if hv.State != StateFresh {
		t.Fatalf("state = %s", hv.State)
	}
	if hv.Value < 49.9 || hv.Value > 50.1 {
		t.Fatalf("mem%% = %v, want 50", hv.Value)
	}
	if stats.MemoryOK != 1 || stats.CPUOK != 1 {
		t.Fatalf("coverage mem=%d cpu=%d", stats.MemoryOK, stats.CPUOK)
	}
	if stats.State != StatePartial {
		t.Fatalf("state = %s, want partial (1/6)", stats.State)
	}
}

func TestFetchNodeStats_FullCoverageFresh(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	hosts := map[string]string{}
	for _, h := range DefaultExpectedHosts {
		hosts[h] = "4"
	}
	c, _ := newTestClient(t, clock, &routeSpec{
		partial: map[string]map[string]string{
			"used":     hosts,
			"free":     hosts,
			"cached":   hosts,
			"buffered": hosts,
			"cpu":      hosts,
		},
	})
	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.State != StateFresh {
		t.Fatalf("state = %s msg=%s", stats.State, stats.Message)
	}
	if stats.MemoryOK != 6 || stats.CPUOK != 6 {
		t.Fatalf("coverage mem=%d cpu=%d", stats.MemoryOK, stats.CPUOK)
	}
}

func TestFetchNodeStats_HTTPErrorNotEmptySuccess(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		status: 500,
		body:   []byte(`{"status":"error","error":"unavailable"}`),
	})
	stats, err := c.FetchNodeStats(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if stats.State != StateError {
		t.Fatalf("state = %s, want error", stats.State)
	}
	if strings.Contains(err.Error(), "test-key") {
		t.Fatalf("error leaked secret: %v", err)
	}
}

func TestLastGoodCache_StaleThenExpire(t *testing.T) {
	clock := &SteppedClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	spec := &routeSpec{
		partial: map[string]map[string]string{
			"cpu": {"node-5": "3.0"},
		},
	}
	c, _ := newTestClient(t, clock, spec, WithCacheExpiry(15*time.Minute))

	stats, err := c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.CPULoad["node-5"].State != StateFresh {
		t.Fatalf("want fresh, got %+v", stats.CPULoad["node-5"])
	}

	spec.partial = nil // subsequent queries empty
	clock.Advance(2 * time.Minute)
	stats, err = c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hv := stats.CPULoad["node-5"]
	if hv.State != StateStale {
		t.Fatalf("want stale last-good, got %+v", hv)
	}
	if hv.Value != 3.0 {
		t.Fatalf("stale value = %v", hv.Value)
	}

	clock.Advance(20 * time.Minute)
	stats, err = c.FetchNodeStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	hv = stats.CPULoad["node-5"]
	if hv.State.HasValue() {
		t.Fatalf("expired cache still present: %+v", hv)
	}
}

func TestFetchMooseFS_EmptyNotZero(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{})
	moose, err := c.FetchMooseFS(context.Background())
	if err == nil {
		t.Fatal("expected no-data error")
	}
	if moose.State.HasValue() || moose.UsedPct != 0 && moose.State == StateFresh {
		t.Fatalf("fabricated mooseFS: %+v", moose)
	}
	if moose.State == StateFresh {
		t.Fatalf("empty mooseFS marked fresh: %+v", moose)
	}
}

func TestFetchMooseFS_FreshPercent(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		last: map[string]string{
			"moosefs.cluster.total_space": "1000",
			"moosefs.cluster.avail_space": "250",
		},
	})
	moose, err := c.FetchMooseFS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if moose.State != StateFresh {
		t.Fatalf("state = %s", moose.State)
	}
	if moose.UsedPct < 74.9 || moose.UsedPct > 75.1 {
		t.Fatalf("used%% = %v", moose.UsedPct)
	}
}

func TestFetchAlerts_HTTPStatusNotHealthyEmpty(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		status: 401,
		alerts: []byte(`{"error":"unauthorized"}`),
	})
	snap, err := c.FetchAlerts(context.Background())
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if snap.State == StateFresh {
		t.Fatalf("401 treated as fresh: %+v", snap)
	}
	if len(snap.Alerts) != 0 && snap.State == StateFresh {
		t.Fatalf("unexpected alerts: %+v", snap)
	}
}

func TestFetchAlerts_UnknownJSONNotEmptySuccess(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{
		alerts: []byte(`{"error":"unauthorized"}`),
	})
	snap, err := c.FetchAlerts(context.Background())
	if err == nil {
		t.Fatal("expected schema error")
	}
	if snap.State == StateFresh {
		t.Fatalf("unknown json treated as fresh empty: %+v", snap)
	}
}

func TestFetchAlerts_FreshEmpty(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{})
	snap, err := c.FetchAlerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StateFresh {
		t.Fatalf("state = %s", snap.State)
	}
	if len(snap.Alerts) != 0 {
		t.Fatalf("alerts = %#v", snap.Alerts)
	}
}

func TestFetchAlerts_StaleLastGood(t *testing.T) {
	clock := &SteppedClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	spec := &routeSpec{
		alerts: []byte(`{"status":"success","data":{"rules":[{"alert":"DiskFull","state":"firing","labels":{"severity":"critical"}}]}}`),
	}
	c, _ := newTestClient(t, clock, spec)
	snap, err := c.FetchAlerts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != StateFresh || len(snap.Alerts) != 1 {
		t.Fatalf("fresh = %+v", snap)
	}

	spec.status = 502
	spec.alerts = []byte(`bad gateway`)
	clock.Advance(time.Minute)
	snap, err = c.FetchAlerts(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if snap.State != StateStale {
		t.Fatalf("state = %s", snap.State)
	}
	if len(snap.Alerts) != 1 || snap.Alerts[0].Name != "DiskFull" {
		t.Fatalf("lost last-good alerts: %+v", snap)
	}
}

func TestFetchNodeStats_HonorsCancel(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{delay: 400 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.FetchNodeStats(ctx)
	elapsed := time.Since(start)
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("cancel not honored, took %s", elapsed)
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
}

func TestFetchNodeStats_ParallelLatency(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	c, _ := newTestClient(t, clock, &routeSpec{delay: 200 * time.Millisecond})
	start := time.Now()
	_, _ = c.FetchNodeStats(context.Background())
	elapsed := time.Since(start)
	// 5 queries * 200ms sequential would be ~1s; parallel should be near 200-500ms
	if elapsed > 900*time.Millisecond {
		t.Fatalf("queries look sequential: %s", elapsed)
	}
}

func TestFetchSendsAPIKeyButErrorsDoNot(t *testing.T) {
	const key = "test-key"
	var sawKey atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("SIGNOZ-API-KEY") == key {
			sawKey.Store(true)
		}
		w.WriteHeader(502)
		_, _ = w.Write([]byte(`{"error":"unauthorized","token":"` + key + `","hint":"leaked-body"}`))
	}))
	t.Cleanup(srv.Close)
	c := New(srv.URL, key, WithHTTPClient(srv.Client()), WithClock(FrozenClock{T: time.Now()}))

	check := func(name string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		msg := err.Error()
		for _, secret := range []string{key, "unauthorized", "leaked-body", "token"} {
			if strings.Contains(msg, secret) {
				t.Fatalf("%s leaked %q via %q", name, secret, msg)
			}
		}
		if !strings.Contains(msg, "502") {
			t.Fatalf("%s missing status code: %q", name, msg)
		}
	}

	_, err := c.FetchAlerts(context.Background())
	check("alerts", err)
	_, err = c.FetchNodeStats(context.Background())
	check("nodes", err)
	_, err = c.FetchMooseFS(context.Background())
	check("moosefs", err)

	if !sawKey.Load() {
		t.Fatal("API key header not sent")
	}
}

func TestFetchAlerts_NullDataNotFreshEmpty(t *testing.T) {
	clock := FrozenClock{T: time.UnixMilli(fixtureTS).UTC().Add(time.Minute)}
	for _, body := range []string{
		`{"data":null}`,
		`{"status":"success","data":{"rules":null}}`,
		`{"rules":null}`,
	} {
		c, _ := newTestClient(t, clock, &routeSpec{alerts: []byte(body)})
		snap, err := c.FetchAlerts(context.Background())
		if err == nil {
			t.Fatalf("%s: expected error", body)
		}
		if snap == nil || snap.State == StateFresh {
			t.Fatalf("%s treated as fresh empty: %+v", body, snap)
		}
	}
}

func TestComputeMemoryPct_RequiresAllStates(t *testing.T) {
	now := time.UnixMilli(fixtureTS).UTC()
	p := func(v float64) Point {
		return Point{Value: v, Timestamp: now.Add(-time.Second)}
	}
	used := map[string]Point{"n": p(8)}
	free := map[string]Point{"n": p(4)}
	cached := map[string]Point{"n": p(2)}
	buffered := map[string]Point{"n": p(2)}

	hv, ok := computeMemoryPct(used, free, cached, buffered, "n", now, 5*time.Minute)
	if !ok || hv.Value < 49.9 || hv.Value > 50.1 {
		t.Fatalf("complete = %+v ok=%v", hv, ok)
	}
	_, ok = computeMemoryPct(used, free, cached, map[string]Point{}, "n", now, 5*time.Minute)
	if ok {
		t.Fatal("missing buffered still computed")
	}
}

func TestJoinErrsNil(t *testing.T) {
	if joinErrs(nil) != nil {
		t.Fatal("expected nil")
	}
	if !errors.Is(errNoData, errNoData) {
		t.Fatal("sanity")
	}
}
