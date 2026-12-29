package signoz

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFreshnessClockSkewBounds(t *testing.T) {
	now := time.Unix(1800000000, 0)
	c := New("", "", WithClock(FrozenClock{T: now}))
	for _, tc := range []struct {
		name  string
		delta time.Duration
		fresh bool
	}{
		{"recent", -time.Minute, true},
		{"small server skew", 2 * time.Second, true},
		{"boundary", DefaultClockSkew, true},
		{"future rejected", DefaultClockSkew + time.Second, false},
		{"old rejected", -6 * time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Point{Value: 1, Timestamp: now.Add(tc.delta)}
			if got := c.pointFresh(p, now); got != tc.fresh {
				t.Fatalf("fresh = %v, want %v", got, tc.fresh)
			}
			_, err := parseMetricValue(metricValue{Timestamp: p.Timestamp.UnixMilli(), Value: "1"}, now)
			if tc.delta > DefaultClockSkew && err == nil {
				t.Fatal("parser accepted future timestamp outside skew bound")
			}
		})
	}
}

func TestMemoryComponentsClockSkew(t *testing.T) {
	now := time.Unix(1800000000, 0)
	component := func(v float64, delta time.Duration) map[string]Point {
		return map[string]Point{"node-1": {Value: v, Timestamp: now.Add(delta)}}
	}
	for _, delta := range []time.Duration{2 * time.Second, 6 * time.Second} {
		v, ok := computeMemoryPct(component(40, delta), component(20, delta), component(30, delta), component(10, delta), "node-1", now, DefaultQueryLookback)
		if delta <= DefaultClockSkew {
			if !ok || v.Value != 40 || v.State != StateFresh {
				t.Fatalf("small skew must preserve valid percentage: %+v ok=%v", v, ok)
			}
		} else if ok {
			t.Fatal("future memory components must be rejected")
		}
	}
}

func TestMooseFSClockSkewAndSpaceBounds(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name  string
		delta time.Duration
		avail string
		fresh bool
	}{
		{"small response skew", 2 * time.Second, "20", true},
		{"future response", 6 * time.Second, "20", false},
		{"negative available", 0, "-1", false},
		{"available exceeds total", 0, "101", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					CompositeQuery struct {
						BuilderQueries map[string]struct {
							AggregateAttribute struct {
								Key string `json:"key"`
							} `json:"aggregateAttribute"`
						} `json:"builderQueries"`
					} `json:"compositeQuery"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				value := "100"
				if request.CompositeQuery.BuilderQueries["A"].AggregateAttribute.Key == "moosefs.cluster.avail_space" {
					value = tc.avail
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"result": []any{map[string]any{"queryName": "A", "series": []any{map[string]any{"values": []any{map[string]any{"timestamp": now.Add(tc.delta).UnixMilli(), "value": value}}}}}}}})
			}))
			defer srv.Close()
			c := New(srv.URL, "", WithClock(FrozenClock{T: now}))
			stats, _ := c.FetchMooseFS(context.Background())
			if stats == nil {
				t.Fatal("missing explicit state")
			}
			if got := stats.State == StateFresh; got != tc.fresh {
				t.Fatalf("state=%s message=%s", stats.State, stats.Message)
			}
			if tc.fresh && stats.UsedPct != 80 {
				t.Fatalf("used=%v", stats.UsedPct)
			}
		})
	}
}
