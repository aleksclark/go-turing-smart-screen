package signoz

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const hostLabelKey = "host.name"

var (
	errNoData             = errors.New("no data points")
	errInvalidValue       = errors.New("invalid metric value")
	errInvalidTimestamp   = errors.New("invalid metric timestamp")
	errUnexpectedSchema   = errors.New("unexpected signoz schema")
	errUnsuccessfulStatus = errors.New("signoz status not success")
	errInvalidAlertRule   = errors.New("invalid alert rule")
	errUnknownAlertState  = errors.New("unrecognized alert state")
)

type metricValue struct {
	Timestamp int64  `json:"timestamp"`
	Value     string `json:"value"`
}

type querySeries struct {
	Labels map[string]string `json:"labels"`
	Values []metricValue     `json:"values"`
}

type queryResult struct {
	QueryName string        `json:"queryName"`
	Series    []querySeries `json:"series"`
}

type queryEnvelope struct {
	Status string `json:"status"`
	Data   struct {
		Result []queryResult `json:"result"`
	} `json:"data"`
}

type alertRule struct {
	Alert  string            `json:"alert"`
	State  string            `json:"state"`
	Labels map[string]string `json:"labels"`
}

func bound(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func statusOK(s string) bool {
	if s == "" {
		return true
	}
	switch strings.ToLower(s) {
	case "success", "ok":
		return true
	default:
		return false
	}
}

func parseTimestamp(ts int64) (time.Time, error) {
	if ts <= 0 {
		return time.Time{}, errInvalidTimestamp
	}
	switch {
	case ts > 1e16: // nanoseconds
		return time.Unix(0, ts).UTC(), nil
	case ts > 1e11: // milliseconds
		return time.UnixMilli(ts).UTC(), nil
	case ts > 1e8: // seconds
		return time.Unix(ts, 0).UTC(), nil
	default:
		return time.Time{}, errInvalidTimestamp
	}
}

func parseMetricValue(v metricValue, now time.Time) (Point, error) {
	if strings.TrimSpace(v.Value) == "" {
		return Point{}, errInvalidValue
	}
	n, err := strconv.ParseFloat(v.Value, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return Point{}, errInvalidValue
	}
	ts, err := parseTimestamp(v.Timestamp)
	if err != nil {
		return Point{}, err
	}
	if ts.After(now.Add(DefaultClockSkew)) {
		return Point{}, errInvalidTimestamp
	}
	return Point{Value: n, Timestamp: ts}, nil
}

func lastValidValue(values []metricValue, now time.Time) (Point, bool) {
	for i := len(values) - 1; i >= 0; i-- {
		p, err := parseMetricValue(values[i], now)
		if err == nil {
			return p, true
		}
	}
	return Point{}, false
}

func decodeQueryEnvelope(body []byte) (queryEnvelope, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return queryEnvelope{}, fmt.Errorf("parse response: %w", err)
	}
	if _, ok := probe["data"]; !ok {
		return queryEnvelope{}, fmt.Errorf("%w: missing data", errUnexpectedSchema)
	}
	var env queryEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return queryEnvelope{}, fmt.Errorf("parse response: %w", err)
	}
	if !statusOK(env.Status) {
		return queryEnvelope{}, fmt.Errorf("%w: %q", errUnsuccessfulStatus, env.Status)
	}
	return env, nil
}

func parseLastPoint(body []byte, now time.Time) (Point, error) {
	env, err := decodeQueryEnvelope(body)
	if err != nil {
		return Point{}, err
	}
	var last Point
	var found bool
	for _, r := range env.Data.Result {
		for _, s := range r.Series {
			p, ok := lastValidValue(s.Values, now)
			if ok {
				last = p
				found = true
			}
		}
	}
	if !found {
		return Point{}, errNoData
	}
	return last, nil
}

func parseGroupedPoints(body []byte, now time.Time) (map[string]Point, error) {
	env, err := decodeQueryEnvelope(body)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Point)
	for _, r := range env.Data.Result {
		for _, s := range r.Series {
			host := strings.TrimSpace(s.Labels[hostLabelKey])
			if host == "" {
				continue
			}
			p, ok := lastValidValue(s.Values, now)
			if !ok {
				continue
			}
			out[host] = p
		}
	}
	return out, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

func recognizedAlertState(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "firing", "inactive", "pending":
		return strings.ToLower(strings.TrimSpace(s)), true
	default:
		return "", false
	}
}

func parseAlerts(body []byte) ([]Alert, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(body, &probe); err != nil {
		return nil, fmt.Errorf("parse alerts: %w", err)
	}

	if raw, ok := probe["status"]; ok && !isJSONNull(raw) {
		var status string
		if err := json.Unmarshal(raw, &status); err != nil {
			return nil, fmt.Errorf("parse alerts: %w", err)
		}
		if !statusOK(status) {
			return nil, fmt.Errorf("%w: %q", errUnsuccessfulStatus, status)
		}
	}

	var rulesRaw json.RawMessage
	if dataRaw, ok := probe["data"]; ok {
		if isJSONNull(dataRaw) {
			return nil, fmt.Errorf("%w: null data", errUnexpectedSchema)
		}
		var dataObj map[string]json.RawMessage
		if err := json.Unmarshal(dataRaw, &dataObj); err != nil {
			return nil, fmt.Errorf("%w: alerts data", errUnexpectedSchema)
		}
		raw, ok := dataObj["rules"]
		if !ok {
			return nil, fmt.Errorf("%w: missing rules", errUnexpectedSchema)
		}
		rulesRaw = raw
	} else if raw, ok := probe["rules"]; ok {
		rulesRaw = raw
	} else {
		return nil, fmt.Errorf("%w: missing rules", errUnexpectedSchema)
	}

	if isJSONNull(rulesRaw) {
		return nil, fmt.Errorf("%w: null rules", errUnexpectedSchema)
	}

	var rules []json.RawMessage
	if err := json.Unmarshal(rulesRaw, &rules); err != nil {
		return nil, fmt.Errorf("%w: rules not array", errUnexpectedSchema)
	}
	return firingFromRawRules(rules)
}

func firingFromRawRules(rules []json.RawMessage) ([]Alert, error) {
	out := make([]Alert, 0, len(rules))
	for i, raw := range rules {
		if isJSONNull(raw) {
			return nil, fmt.Errorf("%w: rule %d null", errInvalidAlertRule, i)
		}
		var r alertRule
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("%w: rule %d: %v", errInvalidAlertRule, i, err)
		}
		name := strings.TrimSpace(r.Alert)
		if name == "" {
			return nil, fmt.Errorf("%w: rule %d missing name", errInvalidAlertRule, i)
		}
		state, ok := recognizedAlertState(r.State)
		if !ok {
			return nil, fmt.Errorf("%w: rule %d state %q", errUnknownAlertState, i, r.State)
		}
		if state != "firing" {
			continue
		}
		sev := ""
		if r.Labels != nil {
			sev = r.Labels["severity"]
		}
		out = append(out, Alert{
			Name:     name,
			State:    state,
			Severity: sev,
			Labels:   r.Labels,
		})
	}
	return out, nil
}

func parseFilter(filter string) (key, value string, ok bool) {
	key, value, ok = strings.Cut(filter, "=")
	if !ok {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	value = strings.Trim(strings.TrimSpace(value), `"'`)
	if key == "" {
		return "", "", false
	}
	return key, value, true
}
