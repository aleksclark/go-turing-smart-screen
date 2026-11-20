package signoz

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const fixtureTS int64 = 1700000000000 // ms

func fixtureNow() time.Time {
	return time.UnixMilli(fixtureTS).UTC().Add(30 * time.Second)
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata %s: %v", name, err)
	}
	return b
}

func TestParseLastPoint_EmptyIsNotZero(t *testing.T) {
	_, err := parseLastPoint(readTestdata(t, "query_empty.json"), fixtureNow())
	if !errors.Is(err, errNoData) {
		t.Fatalf("empty query err = %v, want errNoData", err)
	}
}

func TestParseLastPoint_StatusError(t *testing.T) {
	_, err := parseLastPoint(readTestdata(t, "query_status_error.json"), fixtureNow())
	if err == nil {
		t.Fatal("expected status error")
	}
	if !errors.Is(err, errUnsuccessfulStatus) && !errors.Is(err, errUnexpectedSchema) {
		// status error fixture has no data key, so schema error is also acceptable
		if !errors.Is(err, errUnexpectedSchema) {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestParseLastPoint_ValidAndInvalidValues(t *testing.T) {
	// Both fixture points must be in the past; future skew has separate tests.
	now := fixtureNow().Add(time.Minute)
	ts := fixtureTS
	tests := []struct {
		name    string
		body    string
		want    float64
		wantErr error
	}{
		{
			name: "last valid value",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":"1.5"},
				{"timestamp":1700000060000,"value":"2.25"}
			]}]}]}}`,
			want: 2.25,
		},
		{
			name: "skip NaN then use previous",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":"4.5"},
				{"timestamp":1700000060000,"value":"NaN"}
			]}]}]}}`,
			want: 4.5,
		},
		{
			name: "invalid float is not zero",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":"abc"}
			]}]}]}}`,
			wantErr: errNoData,
		},
		{
			name: "Inf rejected",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":"+Inf"}
			]}]}]}}`,
			wantErr: errNoData,
		},
		{
			name: "empty string rejected",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":""}
			]}]}]}}`,
			wantErr: errNoData,
		},
		{
			name: "zero timestamp rejected",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":0,"value":"9"}
			]}]}]}}`,
			wantErr: errNoData,
		},
		{
			name: "zero is a valid numeric value",
			body: `{"status":"success","data":{"result":[{"series":[{"values":[
				{"timestamp":1700000000000,"value":"0"}
			]}]}]}}`,
			want: 0,
		},
		{
			name:    "missing data key",
			body:    `{"status":"success"}`,
			wantErr: errUnexpectedSchema,
		},
		{
			name:    "unsuccessful status with data",
			body:    `{"status":"error","data":{"result":[]}}`,
			wantErr: errUnsuccessfulStatus,
		},
	}
	_ = ts
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := parseLastPoint([]byte(tt.body), now)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if p.Value != tt.want {
				t.Fatalf("value = %v, want %v", p.Value, tt.want)
			}
			if p.Timestamp.IsZero() {
				t.Fatal("timestamp is zero")
			}
		})
	}
}

func TestParseGroupedPoints_SelectsHostNameLabel(t *testing.T) {
	points, err := parseGroupedPoints(readTestdata(t, "query_grouped_hosts.json"), fixtureNow())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := points["decoy"]; ok {
		t.Fatalf("used arbitrary label value: %#v", points)
	}
	if _, ok := points["no-host-label"]; ok {
		t.Fatalf("used series without host.name: %#v", points)
	}
	p, ok := points["node-5"]
	if !ok {
		t.Fatalf("missing node-5: %#v", points)
	}
	if p.Value != 1.25 {
		t.Fatalf("node-5 = %v, want 1.25", p.Value)
	}
	if len(points) != 1 {
		t.Fatalf("got %d series, want 1: %#v", len(points), points)
	}
}

func TestParseAlerts_Fixtures(t *testing.T) {
	empty, err := parseAlerts(readTestdata(t, "alerts_prometheus_empty.json"))
	if err != nil {
		t.Fatalf("empty: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty alerts = %#v", empty)
	}

	firing, err := parseAlerts(readTestdata(t, "alerts_prometheus_firing.json"))
	if err != nil {
		t.Fatalf("firing: %v", err)
	}
	if len(firing) != 1 || firing[0].Name != "DiskFull" || firing[0].Severity != "critical" {
		t.Fatalf("firing = %#v", firing)
	}

	_, err = parseAlerts(readTestdata(t, "alerts_unknown.json"))
	if !errors.Is(err, errUnexpectedSchema) {
		t.Fatalf("unknown schema err = %v", err)
	}
}

func TestParseAlerts_RejectsNullAndMalformed(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr error
	}{
		{name: "data null", body: `{"data":null}`, wantErr: errUnexpectedSchema},
		{name: "data rules null", body: `{"status":"success","data":{"rules":null}}`, wantErr: errUnexpectedSchema},
		{name: "native rules null", body: `{"rules":null}`, wantErr: errUnexpectedSchema},
		{name: "empty rule object", body: `{"status":"success","data":{"rules":[{}]}}`, wantErr: errInvalidAlertRule},
		{name: "missing alert name", body: `{"data":{"rules":[{"state":"firing"}]}}`, wantErr: errInvalidAlertRule},
		{name: "blank alert name", body: `{"data":{"rules":[{"alert":"  ","state":"inactive"}]}}`, wantErr: errInvalidAlertRule},
		{name: "null rule entry", body: `{"data":{"rules":[null]}}`, wantErr: errInvalidAlertRule},
		{name: "unknown state", body: `{"data":{"rules":[{"alert":"DiskFull","state":"unknown"}]}}`, wantErr: errUnknownAlertState},
		{name: "unsupported state", body: `{"data":{"rules":[{"alert":"DiskFull","state":"nodata"}]}}`, wantErr: errUnknownAlertState},
		{name: "missing state", body: `{"data":{"rules":[{"alert":"DiskFull"}]}}`, wantErr: errUnknownAlertState},
		{name: "rules object not array", body: `{"data":{"rules":{}}}`, wantErr: errUnexpectedSchema},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			alerts, err := parseAlerts([]byte(tt.body))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v; alerts=%#v", err, tt.wantErr, alerts)
			}
			if alerts != nil {
				t.Fatalf("alerts = %#v, want nil", alerts)
			}
		})
	}
}

func TestParseAlerts_EmptyArrayIsValid(t *testing.T) {
	for _, body := range []string{
		`{"status":"success","data":{"rules":[]}}`,
		`{"rules":[]}`,
	} {
		alerts, err := parseAlerts([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if alerts == nil || len(alerts) != 0 {
			t.Fatalf("%s: %#v", body, alerts)
		}
	}
}

func TestParseAlerts_RecognizedNonFiringIsEmpty(t *testing.T) {
	alerts, err := parseAlerts([]byte(`{"data":{"rules":[
		{"alert":"Soon","state":"pending"},
		{"alert":"Idle","state":"inactive"}
	]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 0 {
		t.Fatalf("got %#v", alerts)
	}
}

func TestParseTimestampUnits(t *testing.T) {
	ms, err := parseTimestamp(1700000000000)
	if err != nil {
		t.Fatal(err)
	}
	sec, err := parseTimestamp(1700000000)
	if err != nil {
		t.Fatal(err)
	}
	if ms.Unix() != sec.Unix() {
		t.Fatalf("ms=%s sec=%s", ms, sec)
	}
	if _, err := parseTimestamp(12); err == nil {
		t.Fatal("tiny timestamp should be invalid")
	}
}

func TestParseMetricValue_FutureRejected(t *testing.T) {
	now := fixtureNow()
	future := now.Add(10 * time.Minute).UnixMilli()
	_, err := parseMetricValue(metricValue{Timestamp: future, Value: "1"}, now)
	if !errors.Is(err, errInvalidTimestamp) {
		t.Fatalf("err = %v", err)
	}
}
