package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/aleksclark/go-turing-smart-screen/internal/signoz"
)

func TestAlertPresentation_FreshEmptyIsHealthy(t *testing.T) {
	p := presentAlerts(&signoz.AlertSnapshot{State: signoz.StateFresh})
	if !p.Healthy {
		t.Fatalf("fresh empty should be healthy: %+v", p)
	}
	if p.Body != "No firing alerts" {
		t.Fatalf("body = %q", p.Body)
	}
}

func TestAlertPresentation_ErrorNotHealthyEmpty(t *testing.T) {
	p := presentAlerts(&signoz.AlertSnapshot{State: signoz.StateError, Message: "signoz HTTP 502"})
	if p.Healthy {
		t.Fatal("error presented as healthy")
	}
	if strings.Contains(strings.ToLower(p.Body), "no firing alerts") {
		t.Fatalf("error rendered as no firing alerts: %q", p.Body)
	}
}

func TestAlertPresentation_StaleKeepsLastGood(t *testing.T) {
	p := presentAlerts(&signoz.AlertSnapshot{
		State:  signoz.StateStale,
		Alerts: []signoz.Alert{{Name: "DiskFull", State: "firing"}},
	})
	if p.Healthy || !p.ShowAlerts {
		t.Fatalf("%+v", p)
	}
	if strings.Contains(strings.ToLower(p.Body), "no firing alerts") {
		t.Fatalf("body = %q", p.Body)
	}
}

func TestAlertPresentation_StaleEmptyNotHealthy(t *testing.T) {
	p := presentAlerts(&signoz.AlertSnapshot{State: signoz.StateStale, Alerts: nil, FetchedAt: time.Now().Add(-8 * time.Minute)})
	if p.Healthy {
		t.Fatal("stale empty presented as healthy")
	}
	if strings.Contains(strings.ToLower(p.Body), "no firing alerts") {
		t.Fatalf("stale rendered as no firing alerts: %q", p.Body)
	}
}

func TestAlertPresentation_NilAwaiting(t *testing.T) {
	p := presentAlerts(nil)
	if p.Healthy || strings.Contains(strings.ToLower(p.Body), "no firing alerts") {
		t.Fatalf("%+v", p)
	}
}

func TestHostRows_MissingNotZero(t *testing.T) {
	values := map[string]signoz.HostValue{
		"node-5": {Host: "node-5", Value: 40, State: signoz.StateFresh},
	}
	rows := buildHostRows(signoz.DefaultExpectedHosts, values, "mem", 8)
	if len(rows) != 6 {
		t.Fatalf("len=%d want 6", len(rows))
	}
	var sawFresh bool
	for _, row := range rows {
		if row.Host == "node-5" {
			sawFresh = true
			if !row.HasBar || row.Text != "40%" {
				t.Fatalf("fresh row = %+v", row)
			}
			continue
		}
		if row.Text == "0%" || row.HasBar {
			t.Fatalf("missing host fabricated zero: %+v", row)
		}
		if row.Text != "--" || !row.Missing {
			t.Fatalf("missing row = %+v", row)
		}
	}
	if !sawFresh {
		t.Fatal("node-5 missing")
	}
}

func TestHostRows_StaleMarkedNotGreenZero(t *testing.T) {
	values := map[string]signoz.HostValue{
		"node-1": {Host: "node-1", Value: 55, State: signoz.StateStale},
	}
	rows := buildHostRows([]string{"node-1"}, values, "mem", 8)
	if len(rows) != 1 || !rows[0].Stale || !rows[0].HasBar || rows[0].Text != "55%*" {
		t.Fatalf("%+v", rows)
	}
}

func TestHostRows_CPUMissingNotZero(t *testing.T) {
	rows := buildHostRows([]string{"node-1", "node-2"}, map[string]signoz.HostValue{
		"node-1": {Host: "node-1", Value: 1.25, State: signoz.StateFresh},
	}, "cpu", 8)
	if rows[0].Text != "1.3" && rows[0].Text != "1.2" && rows[0].Text != "1.25" {
		// %.1f of 1.25 is 1.3
		if rows[0].Text != "1.3" {
			t.Fatalf("cpu text = %q", rows[0].Text)
		}
	}
	if rows[1].Text != "--" || rows[1].HasBar {
		t.Fatalf("missing cpu = %+v", rows[1])
	}
}

func TestCoverageLabel(t *testing.T) {
	if coverageLabel(6, 6) != "" {
		t.Fatal("complete coverage should be hidden for healthy layout")
	}
	if coverageLabel(1, 6) != "1/6" {
		t.Fatalf("got %q", coverageLabel(1, 6))
	}
}

func TestFleetHeaderBadge_PartialAndError(t *testing.T) {
	now := time.Now()
	partial := fleetHeaderBadge(nil, &signoz.NodeStats{
		State:    signoz.StatePartial,
		Expected: 6,
		MemoryOK: 0,
		CPUOK:    1,
	}, &signoz.AlertSnapshot{State: signoz.StateFresh}, now)
	if partial.Kind != badgePartial || partial.Text != "1/6" {
		t.Fatalf("partial badge = %+v", partial)
	}

	errBadge := fleetHeaderBadge(&signoz.MooseFSStats{State: signoz.StateError}, nil, nil, now)
	if errBadge.Kind != badgeError || errBadge.Text != "SigNoz ✗" {
		t.Fatalf("error badge = %+v", errBadge)
	}

	ok := fleetHeaderBadge(
		&signoz.MooseFSStats{State: signoz.StateFresh},
		&signoz.NodeStats{State: signoz.StateFresh, Expected: 6, MemoryOK: 6, CPUOK: 6},
		&signoz.AlertSnapshot{State: signoz.StateFresh},
		now,
	)
	if ok.Kind != badgeNone || ok.Text != "" {
		t.Fatalf("healthy layout changed: %+v", ok)
	}
}

func TestMooseStatus_MissingNotZeroBar(t *testing.T) {
	label, detail, showBar := mooseStatusText(&signoz.MooseFSStats{State: signoz.StateMissing}, "")
	if showBar {
		t.Fatal("missing mooseFS should not draw a 0% bar")
	}
	if label != "MooseFS" || detail == "0.0%" {
		t.Fatalf("%s %s", label, detail)
	}
}

func TestFormatAge(t *testing.T) {
	if formatAge(8*time.Minute) != "8m" {
		t.Fatalf("%q", formatAge(8*time.Minute))
	}
	if formatAge(45*time.Second) != "45s" {
		t.Fatalf("%q", formatAge(45*time.Second))
	}
}

func TestChartTitleFlagsIncomplete(t *testing.T) {
	if chartTitle("Memory %", 6, 6, signoz.StateFresh) != "Memory %" {
		t.Fatal("healthy title changed")
	}
	if chartTitle("Memory %", 1, 6, signoz.StatePartial) != "Memory %  1/6" {
		t.Fatalf("%q", chartTitle("Memory %", 1, 6, signoz.StatePartial))
	}
}
