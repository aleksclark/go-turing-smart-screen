package monitor

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aleksclark/go-turing-smart-screen/internal/signoz"
)

type badgeKind string

const (
	badgeNone    badgeKind = ""
	badgePartial badgeKind = "partial"
	badgeStale   badgeKind = "stale"
	badgeMissing badgeKind = "missing"
	badgeError   badgeKind = "error"
)

type headerBadge struct {
	Text string
	Kind badgeKind
	Key  string
}

type hostRow struct {
	Host    string
	Label   string
	Text    string
	HasBar  bool
	Value   float64
	Stale   bool
	Missing bool
}

type alertPresentation struct {
	Body       string
	CountText  string
	Healthy    bool
	ShowAlerts bool
	Kind       badgeKind
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}

func shortHost(host string) string {
	if len(host) > 8 {
		return host[:8]
	}
	return host
}

func coverageLabel(fresh, expected int) string {
	if expected <= 0 || fresh >= expected {
		return ""
	}
	return fmt.Sprintf("%d/%d", fresh, expected)
}

func worstState(states ...signoz.DataState) signoz.DataState {
	rank := map[signoz.DataState]int{
		signoz.StateFresh:   0,
		"":                  0,
		signoz.StatePartial: 1,
		signoz.StateStale:   2,
		signoz.StateMissing: 3,
		signoz.StateError:   4,
	}
	worst := signoz.StateFresh
	for _, s := range states {
		if rank[s] > rank[worst] {
			worst = s
		}
	}
	return worst
}

func fleetHeaderBadge(moose *signoz.MooseFSStats, nodes *signoz.NodeStats, alerts *signoz.AlertSnapshot, now time.Time) headerBadge {
	var states []signoz.DataState
	if moose != nil {
		states = append(states, moose.State)
	}
	if nodes != nil {
		states = append(states, nodes.State)
	}
	if alerts != nil {
		states = append(states, alerts.State)
	}
	if len(states) == 0 {
		return headerBadge{Text: "no data", Kind: badgeMissing, Key: "missing"}
	}
	switch worstState(states...) {
	case signoz.StateError:
		return headerBadge{Text: "SigNoz ✗", Kind: badgeError, Key: "error"}
	case signoz.StateMissing:
		return headerBadge{Text: "no data", Kind: badgeMissing, Key: "missing"}
	case signoz.StateStale:
		age := oldestUsableAge(moose, nodes, alerts, now)
		text := "stale"
		if age > 0 {
			text = "stale " + formatAge(age)
		}
		return headerBadge{Text: text, Kind: badgeStale, Key: text}
	case signoz.StatePartial:
		text := "partial"
		if nodes != nil && nodes.Expected > 0 {
			fresh := nodes.MemoryOK
			if nodes.CPUOK > fresh {
				fresh = nodes.CPUOK
			}
			if c := coverageLabel(fresh, nodes.Expected); c != "" {
				text = c
			}
		}
		return headerBadge{Text: text, Kind: badgePartial, Key: text}
	default:
		return headerBadge{Kind: badgeNone, Key: "ok"}
	}
}

func oldestUsableAge(moose *signoz.MooseFSStats, nodes *signoz.NodeStats, alerts *signoz.AlertSnapshot, now time.Time) time.Duration {
	var age time.Duration
	consider := func(ts time.Time) {
		if ts.IsZero() {
			return
		}
		d := now.Sub(ts)
		if d > age {
			age = d
		}
	}
	if moose != nil && moose.State.HasValue() {
		consider(moose.Timestamp)
	}
	if nodes != nil {
		for _, hv := range nodes.MemoryPct {
			if hv.State.HasValue() {
				consider(hv.Timestamp)
			}
		}
		for _, hv := range nodes.CPULoad {
			if hv.State.HasValue() {
				consider(hv.Timestamp)
			}
		}
	}
	if alerts != nil && alerts.State.HasValue() {
		consider(alerts.FetchedAt)
	}
	return age
}

func mooseStatusText(moose *signoz.MooseFSStats, fetchErr string) (label, detail string, showBar bool) {
	if moose == nil {
		detail = "awaiting data..."
		if fetchErr != "" {
			detail = fetchErr
		}
		return "MooseFS", detail, false
	}
	switch moose.State {
	case signoz.StateFresh:
		label = fmt.Sprintf("MooseFS  %s / %s",
			signoz.FormatBytes(moose.TotalSpace-moose.AvailSpace),
			signoz.FormatBytes(moose.TotalSpace))
		return label, fmt.Sprintf("%.1f%%", moose.UsedPct), true
	case signoz.StateStale:
		label = fmt.Sprintf("MooseFS  %s / %s",
			signoz.FormatBytes(moose.TotalSpace-moose.AvailSpace),
			signoz.FormatBytes(moose.TotalSpace))
		return label, fmt.Sprintf("%.1f%% stale", moose.UsedPct), true
	case signoz.StateError:
		detail = moose.Message
		if detail == "" {
			detail = "error"
		}
		return "MooseFS", boundLog(detail, 40), false
	default:
		detail = "no data"
		if moose.Message != "" {
			detail = boundLog(moose.Message, 40)
		}
		return "MooseFS", detail, false
	}
}

func buildHostRows(expected []string, values map[string]signoz.HostValue, kind string, max int) []hostRow {
	hosts := make([]string, 0, len(expected)+len(values))
	seen := map[string]bool{}
	for _, h := range expected {
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	var extra []string
	for h, hv := range values {
		if seen[h] || h == "" {
			continue
		}
		if hv.State == signoz.StateMissing {
			continue
		}
		seen[h] = true
		extra = append(extra, h)
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		hosts = append(hosts, extra...)
	}
	if max > 0 && len(hosts) > max {
		hosts = hosts[:max]
	}

	rows := make([]hostRow, 0, len(hosts))
	for _, host := range hosts {
		hv := values[host]
		row := hostRow{Host: host, Label: shortHost(host)}
		switch hv.State {
		case signoz.StateFresh:
			row.HasBar = true
			row.Value = hv.Value
			row.Text = hostValueText(kind, hv, false)
		case signoz.StateStale:
			row.HasBar = true
			row.Value = hv.Value
			row.Stale = true
			row.Text = hostValueText(kind, hv, true)
		default:
			row.Missing = true
			row.Text = "--"
		}
		rows = append(rows, row)
	}
	return rows
}

func hostValueText(kind string, hv signoz.HostValue, stale bool) string {
	var base string
	if kind == "cpu" {
		base = fmt.Sprintf("%.1f", hv.Value)
	} else {
		base = fmt.Sprintf("%.0f%%", hv.Value)
	}
	if stale {
		return base + "*"
	}
	return base
}

func chartTitle(name string, fresh, expected int, state signoz.DataState) string {
	if c := coverageLabel(fresh, expected); c != "" {
		return name + "  " + c
	}
	if state == signoz.StateStale {
		return name + "  stale"
	}
	return name
}

func presentAlerts(snap *signoz.AlertSnapshot) alertPresentation {
	if snap == nil {
		return alertPresentation{
			Body: "awaiting data...",
			Kind: badgeMissing,
		}
	}
	switch snap.State {
	case signoz.StateFresh:
		if len(snap.Alerts) == 0 {
			return alertPresentation{
				Body:    "No firing alerts",
				Healthy: true,
				Kind:    badgeNone,
			}
		}
		return alertPresentation{
			CountText:  fmt.Sprintf("(%d firing)", len(snap.Alerts)),
			ShowAlerts: true,
			Kind:       badgeNone,
		}
	case signoz.StateStale:
		p := alertPresentation{
			Kind:       badgeStale,
			ShowAlerts: len(snap.Alerts) > 0,
		}
		if len(snap.Alerts) == 0 {
			p.Body = "stale · last: none"
		} else {
			p.CountText = fmt.Sprintf("(stale %d)", len(snap.Alerts))
		}
		return p
	case signoz.StateError:
		body := "unavailable"
		if snap.Message != "" {
			body = boundLog(snap.Message, 40)
		}
		return alertPresentation{
			Body:       body,
			Kind:       badgeError,
			ShowAlerts: len(snap.Alerts) > 0,
			CountText:  errorCountText(snap),
		}
	default:
		return alertPresentation{
			Body: "no data",
			Kind: badgeMissing,
		}
	}
}

func errorCountText(snap *signoz.AlertSnapshot) string {
	if snap == nil || len(snap.Alerts) == 0 {
		return ""
	}
	return fmt.Sprintf("(last %d)", len(snap.Alerts))
}

func boundLog(s string, n int) string {
	s = strings.TrimSpace(s)
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
