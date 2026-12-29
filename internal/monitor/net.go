package monitor

import (
	"context"
	"fmt"
	"image/color"
	"log/slog"
	"sync"
	"time"

	"github.com/aleksclark/go-turing-smart-screen/internal/config"
	"github.com/aleksclark/go-turing-smart-screen/internal/lcd"
	"github.com/aleksclark/go-turing-smart-screen/internal/netprobe"
	"github.com/aleksclark/go-turing-smart-screen/internal/signoz"
)

const (
	defaultSignozEvery = 30 * time.Second
	defaultFetchBudget = signoz.DefaultFetchTimeout
)

// NetMonitor displays fleet health: condensed internet stats, MooseFS, node charts, and alerts.
type NetMonitor struct {
	*Base
	prober        *netprobe.Prober
	signoz        *signoz.Client
	ctx           context.Context
	cancel        context.CancelFunc
	clock         signoz.Clock
	expectedHosts []string
	signozEvery   time.Duration
	fetchTimeout  time.Duration

	// Layout Y positions
	inetY   int
	mooseY  int
	chartsY int
	alertsY int

	mooseFS    *signoz.MooseFSStats
	nodeStats  *signoz.NodeStats
	alerts     *signoz.AlertSnapshot
	lastSigNoz time.Time
}

// NewNetMonitor creates a new fleet health monitor.
func NewNetMonitor(screen lcd.Screen, brightness int, interval time.Duration, logger *slog.Logger) *NetMonitor {
	fonts := DefaultFontConfig()
	fonts.Small = 12
	fonts.Normal = 14
	fonts.Large = 18

	base := NewBase(Config{
		Screen:   screen,
		Colors:   DefaultColors(),
		Fonts:    fonts,
		Interval: interval,
		Logger:   logger,
	})

	ctx, cancel := context.WithCancel(context.Background())

	cfg, _ := config.Load()
	hosts := append([]string(nil), signoz.DefaultExpectedHosts...)
	url, key := "", ""
	if cfg != nil {
		url, key = cfg.SignozURL, cfg.SignozAPIKey
		if cleaned := cleanFleetHosts(cfg.FleetHosts); len(cleaned) > 0 {
			hosts = cleaned
		}
	}

	return &NetMonitor{
		Base:          base,
		prober:        netprobe.New(),
		signoz:        signoz.New(url, key, signoz.WithExpectedHosts(hosts)),
		ctx:           ctx,
		cancel:        cancel,
		clock:         signoz.SystemClock{},
		expectedHosts: hosts,
		signozEvery:   defaultSignozEvery,
		fetchTimeout:  defaultFetchBudget,
	}
}

func cleanFleetHosts(hosts []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range hosts {
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		out = append(out, h)
	}
	return out
}

func (m *NetMonitor) now() time.Time {
	if m.clock != nil {
		return m.clock.Now()
	}
	return time.Now()
}

// Name returns the monitor name.
func (m *NetMonitor) Name() string { return "Fleet" }

// Run starts the fleet health monitor loop.
func (m *NetMonitor) Run() error {
	m.SetRunning(true)

	m.setupLayout()

	m.ClearBuffer()
	m.drawStatic()
	if err := m.DrawFullBuffer(); err != nil {
		return fmt.Errorf("initial draw: %w", err)
	}

	m.Logger().Info("started", "monitor", m.Name())

	ticker := time.NewTicker(m.Interval())
	defer ticker.Stop()

	for m.Running() {
		<-ticker.C
		m.prober.Probe(m.ctx)
		m.fetchSigNoz()
		if err := m.update(); err != nil {
			m.Logger().Error("update failed", "error", err)
		}
	}

	return nil
}

// Stop stops the monitor.
func (m *NetMonitor) Stop() {
	m.cancel()
	m.SetRunning(false)
}

func (m *NetMonitor) setupLayout() {
	// Layout for 480x320 landscape:
	// 0-35:   Header (title + connectivity orb)
	// 38-70:  Internet stats (rates + issue)
	// 72-108: MooseFS
	// 110-240: Node charts (side by side)
	// 242-320: Alerts
	m.inetY = 38
	m.mooseY = 72
	m.chartsY = 110
	m.alertsY = 242
}

func (m *NetMonitor) drawStatic() {
	dc := m.NewContext(Region{0, 0, m.Width(), m.Height()})
	r := NewRenderer(dc, m.Colors(), m.fonts)

	r.DrawLine(0, 35, float64(m.Width()))
	r.DrawLine(0, float64(m.mooseY-2), float64(m.Width()))
	r.DrawLine(0, float64(m.chartsY-2), float64(m.Width()))
	r.DrawLine(0, float64(m.alertsY-2), float64(m.Width()))

	r.DrawVerticalLine(float64(m.Width()/2), float64(m.chartsY-2), float64(m.alertsY-2))
}

func (m *NetMonitor) fetchSigNoz() {
	if m.ctx.Err() != nil {
		return
	}
	now := m.now()
	if !m.lastSigNoz.IsZero() && now.Sub(m.lastSigNoz) < m.signozEvery {
		return
	}
	m.lastSigNoz = now

	ctx, cancel := context.WithTimeout(m.ctx, m.fetchTimeout)
	defer cancel()

	var (
		moose    *signoz.MooseFSStats
		mooseErr error
		stats    *signoz.NodeStats
		statsErr error
		alerts   *signoz.AlertSnapshot
		alertErr error
	)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		moose, mooseErr = m.signoz.FetchMooseFS(ctx)
	}()
	go func() {
		defer wg.Done()
		stats, statsErr = m.signoz.FetchNodeStats(ctx)
	}()
	go func() {
		defer wg.Done()
		alerts, alertErr = m.signoz.FetchAlerts(ctx)
	}()
	wg.Wait()

	if moose != nil {
		m.mooseFS = moose
		m.noteState("moosefs", moose.State, moose.Message, mooseErr)
	} else {
		m.noteState("moosefs", signoz.StateError, "", mooseErr)
	}
	if stats != nil {
		m.nodeStats = stats
		m.noteState("nodes", stats.State, stats.Message, statsErr)
	} else {
		m.noteState("nodes", signoz.StateError, "", statsErr)
	}
	if alerts != nil {
		m.alerts = alerts
		m.noteState("alerts", alerts.State, alerts.Message, alertErr)
	} else {
		m.noteState("alerts", signoz.StateError, "", alertErr)
	}
}

func (m *NetMonitor) noteState(component string, state signoz.DataState, detail string, err error) {
	if err != nil && detail == "" {
		detail = boundLog(err.Error(), 120)
	}
	if state == "" {
		state = signoz.StateMissing
	}
	sig := string(state) + "|" + detail
	if !m.Changed("log_"+component, sig) {
		return
	}
	attrs := []any{"component", component, "state", string(state), "monitor", m.Name()}
	if detail != "" {
		attrs = append(attrs, "detail", boundLog(detail, 120))
	}
	if state == signoz.StateError {
		m.Logger().Warn("fleet telemetry state", attrs...)
		return
	}
	m.Logger().Info("fleet telemetry state", attrs...)
}

func (m *NetMonitor) update() error {
	dc := m.NewContext(Region{0, 0, m.Width(), m.Height()})
	r := NewRenderer(dc, m.Colors(), m.fonts)

	var updates []Region
	now := m.now()

	worstLevel, worstIssue := m.assessConnectivity(m.prober.PingResults(), m.prober.DNSResults())
	badge := fleetHeaderBadge(m.mooseFS, m.nodeStats, m.alerts, now)
	headerKey := fmt.Sprintf("%d_%s_%s", worstLevel, worstIssue, badge.Key)
	if m.Changed("header", headerKey) {
		reg := Region{0, 0, m.Width(), 35}
		r.Clear(reg)
		r.DrawText(5, 8, "Fleet Health", m.fonts.Large, m.Colors().Header)

		if badge.Text != "" {
			r.DrawText(float64(m.Width()/2-30), 10, badge.Text, m.fonts.Small, m.badgeColor(badge.Kind))
		}

		orbRadius := 7.0
		orbX := float64(m.Width()) - 55
		orbY := 18.0

		var orbColor color.Color
		switch worstLevel {
		case 2:
			orbColor = color.RGBA{255, 0, 0, 255}
		case 1:
			orbColor = color.RGBA{255, 255, 0, 255}
		default:
			orbColor = color.RGBA{0, 255, 0, 255}
		}
		r.DrawCircle(orbX, orbY, orbRadius, orbColor)
		r.DrawText(orbX+11, 8, "Conn", m.fonts.Normal, m.Colors().TextDim)

		updates = append(updates, reg)
	}

	updates = append(updates, m.updateInternet(r)...)
	updates = append(updates, m.updateMooseFS(r)...)
	updates = append(updates, m.updateNodeCharts(r)...)
	updates = append(updates, m.updateAlerts(r)...)

	for _, reg := range updates {
		if err := m.DrawRegion(reg); err != nil {
			return err
		}
	}

	if len(updates) > 0 {
		m.Logger().Debug("updated regions", "count", len(updates), "monitor", m.Name())
	}

	return nil
}

func (m *NetMonitor) badgeColor(kind badgeKind) color.Color {
	switch kind {
	case badgeError:
		return m.Colors().BarHigh
	case badgePartial, badgeStale:
		return m.Colors().BarMed
	case badgeMissing:
		return m.Colors().TextDim
	default:
		return m.Colors().Header
	}
}

func (m *NetMonitor) updateInternet(r *Renderer) []Region {
	var updates []Region

	iface := m.prober.IfaceStats()
	pingResults := m.prober.PingResults()
	dnsResults := m.prober.DNSResults()

	_, worstIssue := m.assessConnectivity(pingResults, dnsResults)
	worstLevel, _ := m.assessConnectivity(pingResults, dnsResults)
	rateKey := fmt.Sprintf("%.0f_%.0f_%d_%s_%s", iface.RateIn, iface.RateOut, worstLevel, worstIssue, iface.Name)
	if m.Changed("inet_all", rateKey) {
		reg := Region{5, m.inetY, m.Width() - 10, 34}
		r.Clear(reg)

		inRate := fmt.Sprintf("↓ %s", netprobe.FormatRate(iface.RateIn))
		outRate := fmt.Sprintf("↑ %s", netprobe.FormatRate(iface.RateOut))

		inColor := m.Colors().BarLow
		if iface.RateIn > 50e6 {
			inColor = m.Colors().BarMed
		}
		outColor := m.Colors().BarLow
		if iface.RateOut > 50e6 {
			outColor = m.Colors().BarMed
		}

		r.DrawText(5, float64(m.inetY), inRate, m.fonts.Normal, inColor)
		r.DrawText(120, float64(m.inetY), outRate, m.fonts.Normal, outColor)

		if iface.Name != "" {
			r.DrawTextRight(5, float64(m.inetY), float64(m.Width()-10), iface.Name, m.fonts.Small, m.Colors().TextDim)
		}

		if worstIssue != "" {
			issueColor := m.Colors().BarMed
			if worstLevel == 2 {
				issueColor = m.Colors().BarHigh
			}
			r.DrawText(5, float64(m.inetY+17), worstIssue, m.fonts.Small, issueColor)
		}

		updates = append(updates, reg)
	}

	return updates
}

// assessConnectivity returns (level, issue) where level: 0=green, 1=yellow, 2=red
func (m *NetMonitor) assessConnectivity(pings []netprobe.PingResult, dns []netprobe.DNSResult) (int, string) {
	worst := 0
	worstMsg := ""

	for _, pr := range pings {
		if !pr.Alive {
			worst = 2
			worstMsg = fmt.Sprintf("%s DOWN", pr.Label)
		} else if pr.Loss > 0.1 && worst < 2 {
			worst = 2
			worstMsg = fmt.Sprintf("%s %.0f%% loss", pr.Label, pr.Loss*100)
		} else if pr.Loss > 0.03 && worst < 1 {
			worst = 1
			worstMsg = fmt.Sprintf("%s %.0f%% loss", pr.Label, pr.Loss*100)
		} else if pr.Latency > 100*time.Millisecond && worst < 1 {
			worst = 1
			worstMsg = fmt.Sprintf("%s %s", pr.Label, netprobe.FormatLatency(pr.Latency))
		}
	}

	for _, dr := range dns {
		if dr.Error != "" {
			if worst < 2 {
				worst = 2
				worstMsg = fmt.Sprintf("DNS %s fail", dr.Domain)
			}
		} else if dr.Latency > 200*time.Millisecond && worst < 1 {
			worst = 1
			worstMsg = fmt.Sprintf("DNS %s %s", dr.Domain, netprobe.FormatLatency(dr.Latency))
		}
	}

	return worst, worstMsg
}

func (m *NetMonitor) updateMooseFS(r *Renderer) []Region {
	var updates []Region

	label, detail, showBar := mooseStatusText(m.mooseFS, "")
	mooseKey := label + "|" + detail
	if m.mooseFS != nil {
		mooseKey += fmt.Sprintf("|%s|%.1f", m.mooseFS.State, m.mooseFS.UsedPct)
	}
	if !m.Changed("moose", mooseKey) {
		return updates
	}

	reg := Region{5, m.mooseY, m.Width() - 10, 36}
	r.Clear(reg)
	r.DrawText(5, float64(m.mooseY), label, m.fonts.Normal, m.Colors().Header)

	if showBar && m.mooseFS != nil {
		pctColor := m.Colors().Text
		if m.mooseFS.State == signoz.StateStale {
			pctColor = m.Colors().BarMed
		}
		r.DrawTextRight(5, float64(m.mooseY), float64(m.Width()-10), detail, m.fonts.Normal, pctColor)
		barReg := Region{5, m.mooseY + 18, m.Width() - 10, 14}
		if m.mooseFS.State == signoz.StateStale {
			r.DrawBarWithColor(barReg, m.mooseFS.UsedPct, 0, 100, true, m.Colors().BarMed)
		} else {
			r.DrawBar(barReg, m.mooseFS.UsedPct, 0, 100, true)
		}
	} else {
		errColor := m.Colors().TextDim
		if m.mooseFS != nil && m.mooseFS.State == signoz.StateError {
			errColor = m.Colors().BarHigh
		}
		r.DrawText(5, float64(m.mooseY+16), detail, m.fonts.Small, errColor)
	}

	updates = append(updates, reg)
	return updates
}

func (m *NetMonitor) updateNodeCharts(r *Renderer) []Region {
	var updates []Region

	if m.nodeStats == nil {
		if m.Changed("charts", "none") {
			reg := Region{5, m.chartsY, m.Width() - 10, m.alertsY - m.chartsY - 4}
			r.Clear(reg)
			r.DrawText(5, float64(m.chartsY), "Memory %", m.fonts.Small, m.Colors().Header)
			r.DrawText(float64(m.Width()/2+5), float64(m.chartsY), "CPU Load", m.fonts.Small, m.Colors().Header)
			r.DrawText(5, float64(m.chartsY+16), "awaiting data...", m.fonts.Small, m.Colors().TextDim)
			updates = append(updates, reg)
		}
		return updates
	}

	chartKey := m.formatNodeKey()
	if !m.Changed("charts", chartKey) {
		return updates
	}

	halfW := m.Width() / 2
	chartH := m.alertsY - m.chartsY - 4
	barY := m.chartsY + 16
	barH := 12
	spacing := 2
	maxBars := (chartH - 18) / (barH + spacing)

	leftReg := Region{0, m.chartsY, halfW - 2, chartH}
	r.Clear(leftReg)
	memTitle := chartTitle("Memory %", m.nodeStats.MemoryOK, m.nodeStats.Expected, m.nodeStats.State)
	r.DrawText(5, float64(m.chartsY), memTitle, m.fonts.Small, m.chartHeaderColor(m.nodeStats.MemoryOK, m.nodeStats.Expected, m.nodeStats.State))

	memRows := buildHostRows(m.expectedHosts, m.nodeStats.MemoryPct, "mem", maxBars)
	m.drawHostRows(r, memRows, 5, 70, halfW-110, halfW-40, 35, barY, barH, spacing, false)
	updates = append(updates, leftReg)

	rightReg := Region{halfW + 2, m.chartsY, halfW - 4, chartH}
	r.Clear(rightReg)
	cpuTitle := chartTitle("CPU Load", m.nodeStats.CPUOK, m.nodeStats.Expected, m.nodeStats.State)
	r.DrawText(float64(halfW+5), float64(m.chartsY), cpuTitle, m.fonts.Small, m.chartHeaderColor(m.nodeStats.CPUOK, m.nodeStats.Expected, m.nodeStats.State))

	cpuRows := buildHostRows(m.expectedHosts, m.nodeStats.CPULoad, "cpu", maxBars)
	maxLoad := cpuScale(cpuRows)
	m.drawHostRows(r, cpuRows, halfW+5, halfW+70, halfW-112, m.Width()-40, 35, barY, barH, spacing, true)
	for i, row := range cpuRows {
		y := barY + i*(barH+spacing)
		if !row.HasBar {
			continue
		}
		bReg := Region{halfW + 70, y, halfW - 112, barH}
		fill := m.Colors().BarLow
		if row.Stale {
			fill = m.Colors().BarMed
		} else if row.Value > maxLoad*0.8 {
			fill = m.Colors().BarHigh
		} else if row.Value > maxLoad*0.5 {
			fill = m.Colors().BarMed
		}
		r.DrawBarWithColor(bReg, row.Value, 0, maxLoad, false, fill)
	}
	updates = append(updates, rightReg)

	return updates
}

func (m *NetMonitor) chartHeaderColor(fresh, expected int, state signoz.DataState) color.Color {
	if state == signoz.StateError {
		return m.Colors().BarHigh
	}
	if expected > 0 && fresh < expected {
		return m.Colors().BarMed
	}
	if state == signoz.StateStale {
		return m.Colors().BarMed
	}
	return m.Colors().Header
}

func (m *NetMonitor) drawHostRows(r *Renderer, rows []hostRow, labelX, barX, barW, valueX, valueW, barY, barH, spacing int, skipBars bool) {
	for i, row := range rows {
		y := barY + i*(barH+spacing)
		labelColor := m.Colors().TextDim
		if row.Missing {
			labelColor = m.Colors().TextDim
		}
		r.DrawText(float64(labelX), float64(y), row.Label, m.fonts.Small, labelColor)

		if row.HasBar && !skipBars {
			bReg := Region{barX, y, barW, barH}
			if row.Stale {
				r.DrawBarWithColor(bReg, row.Value, 0, 100, false, m.Colors().BarMed)
			} else {
				r.DrawBar(bReg, row.Value, 0, 100, false)
			}
		}

		textColor := m.Colors().Text
		switch {
		case row.Missing:
			textColor = m.Colors().TextDim
		case row.Stale:
			textColor = m.Colors().BarMed
		}
		r.DrawTextRight(float64(valueX), float64(y), float64(valueW), row.Text, m.fonts.Small, textColor)
	}
}

func cpuScale(rows []hostRow) float64 {
	maxLoad := 1.0
	for _, row := range rows {
		if row.HasBar && row.Value > maxLoad {
			maxLoad = row.Value
		}
	}
	switch {
	case maxLoad < 4:
		return 4
	case maxLoad < 8:
		return 8
	case maxLoad < 16:
		return 16
	case maxLoad < 32:
		return 32
	default:
		return 64
	}
}

func (m *NetMonitor) updateAlerts(r *Renderer) []Region {
	var updates []Region

	alertKey := m.formatAlertKey()
	if !m.Changed("alerts", alertKey) {
		return updates
	}

	reg := Region{0, m.alertsY, m.Width(), m.Height() - m.alertsY}
	r.Clear(reg)

	r.DrawText(5, float64(m.alertsY), "Alerts", m.fonts.Normal, m.Colors().Header)

	view := presentAlerts(m.alerts)
	if view.CountText != "" {
		countColor := m.Colors().BarHigh
		if view.Kind == badgeStale {
			countColor = m.Colors().BarMed
		}
		r.DrawTextRight(5, float64(m.alertsY), float64(m.Width()-10), view.CountText, m.fonts.Small, countColor)
	}

	if view.Body != "" {
		bodyColor := m.Colors().BarLow
		switch view.Kind {
		case badgeError:
			bodyColor = m.Colors().BarHigh
		case badgeStale:
			bodyColor = m.Colors().BarMed
		case badgeMissing:
			bodyColor = m.Colors().TextDim
		case badgeNone:
			if view.Healthy {
				bodyColor = m.Colors().BarLow
			}
		}
		r.DrawText(5, float64(m.alertsY+16), view.Body, m.fonts.Small, bodyColor)
	}

	if view.ShowAlerts && m.alerts != nil {
		rowH := 16
		maxAlerts := (m.Height() - m.alertsY - 18) / rowH
		showing := m.alerts.Alerts
		if len(showing) > maxAlerts {
			showing = showing[:maxAlerts]
		}
		for i, alert := range showing {
			y := m.alertsY + 18 + i*rowH
			var sevColor color.Color
			switch alert.Severity {
			case "critical":
				sevColor = color.RGBA{255, 0, 0, 255}
			case "warning":
				sevColor = color.RGBA{255, 255, 0, 255}
			default:
				sevColor = color.RGBA{255, 150, 0, 255}
			}
			if view.Kind == badgeStale {
				sevColor = m.Colors().BarMed
			}
			r.DrawCircle(12, float64(y)+7, 4, sevColor)
			name := alert.Name
			if len(name) > 45 {
				name = name[:45]
			}
			r.DrawText(22, float64(y), name, m.fonts.Small, m.Colors().Text)
		}
	}

	updates = append(updates, reg)
	return updates
}

func (m *NetMonitor) formatNodeKey() string {
	if m.nodeStats == nil {
		return "nil"
	}
	key := string(m.nodeStats.State) + fmt.Sprintf("|%d/%d|", m.nodeStats.MemoryOK, m.nodeStats.CPUOK)
	for _, h := range m.expectedHosts {
		mv := m.nodeStats.MemoryPct[h]
		cv := m.nodeStats.CPULoad[h]
		key += fmt.Sprintf("%s=%s%.0f/%s%.1f;", h, mv.State, mv.Value, cv.State, cv.Value)
	}
	return key
}

func (m *NetMonitor) formatAlertKey() string {
	if m.alerts == nil {
		return "nil"
	}
	key := string(m.alerts.State) + "|" + m.alerts.Message + "|"
	for _, a := range m.alerts.Alerts {
		key += a.Name + ":" + a.State + ";"
	}
	return key
}
