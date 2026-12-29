package monitor

import (
	"fmt"
	"image/color"
	"log/slog"
	"time"

	"github.com/aleksclark/go-turing-smart-screen/internal/lcd"
	"github.com/aleksclark/go-turing-smart-screen/internal/sysinfo"
)

// RAMMonitor displays memory usage information.
type RAMMonitor struct {
	*Base
	processListY int
	rowHeight    int
	numRows      int

	processResults chan processResult
	processPending bool
	processStarted time.Time
	processes      []sysinfo.ProcessMemInfo
	processStale   bool
}

type processResult struct {
	processes []sysinfo.ProcessMemInfo
	err       error
}

// NewRAMMonitor creates a new RAM monitor.
func NewRAMMonitor(screen lcd.Screen, brightness int, interval time.Duration, logger *slog.Logger) *RAMMonitor {
	fonts := DefaultFontConfig()
	fonts.Small = 16
	fonts.Normal = 18
	fonts.Large = 22

	base := NewBase(Config{
		Screen:   screen,
		Colors:   DefaultColors(),
		Fonts:    fonts,
		Interval: interval,
		Logger:   logger,
	})

	return &RAMMonitor{
		Base:           base,
		numRows:        5,
		processResults: make(chan processResult, 1),
	}
}

// Name returns the monitor name.
func (m *RAMMonitor) Name() string { return "RAM" }

// Run starts the RAM monitor loop.
func (m *RAMMonitor) Run() error {
	m.SetRunning(true)

	// Calculate layout
	m.setupLayout()

	// Initial draw
	m.ClearBuffer()
	m.drawStatic()
	if err := m.DrawFullBuffer(); err != nil {
		return fmt.Errorf("initial draw: %w", err)
	}

	m.Logger().Info("started", "monitor", m.Name())

	ticker := time.NewTicker(m.Interval())
	defer ticker.Stop()

	for m.Running() {
		select {
		case <-ticker.C:
			if err := m.update(); err != nil {
				m.Logger().Error("update failed", "error", err)
			}
		}
	}

	return nil
}

// Stop stops the monitor.
func (m *RAMMonitor) Stop() {
	m.SetRunning(false)
}

func (m *RAMMonitor) setupLayout() {
	// Process list starts after RAM/Swap bars and header
	m.processListY = 138

	// Calculate row height
	availableHeight := m.Height() - m.processListY - 10
	m.rowHeight = availableHeight / m.numRows
	if m.rowHeight < 28 {
		m.rowHeight = 28
	}
}

func availablePercent(info *sysinfo.MemInfo) float64 {
	if info == nil || info.Total == 0 {
		return 0
	}
	return float64(info.Available) / float64(info.Total) * 100
}

func memoryBarColor(availablePct float64, colors Colors) color.Color {
	switch {
	case availablePct < 5:
		return colors.BarHigh
	case availablePct < 15:
		return colors.BarMed
	default:
		return colors.BarLow
	}
}

func (m *RAMMonitor) drawStatic() {
	dc := m.NewContext(Region{0, 0, m.Width(), m.Height()})
	r := NewRenderer(dc, m.Colors(), m.fonts)

	// Separator lines
	r.DrawLine(0, 35, float64(m.Width()))
	r.DrawLine(0, float64(m.processListY-5), float64(m.Width()))
}

func (m *RAMMonitor) sampleProcesses() {
	select {
	case result := <-m.processResults:
		m.processPending = false
		if result.err != nil {
			m.processStale = true
		} else {
			m.processes = result.processes
			m.processStale = false
		}
	default:
	}

	if !m.processPending {
		m.processPending = true
		m.processStarted = time.Now()
		go func() {
			processes, err := sysinfo.GetTopProcesses(m.numRows)
			m.processResults <- processResult{processes: processes, err: err}
		}()
	}

	// A stuck /proc reader must not stop memory telemetry. Keep showing the
	// last successful process sample, but mark it stale after two intervals.
	staleAfter := 2 * m.Interval()
	if staleAfter <= 0 {
		staleAfter = time.Second
	}
	if m.processPending && time.Since(m.processStarted) > staleAfter {
		m.processStale = true
	}
}

func (m *RAMMonitor) update() error {
	memInfo, err := sysinfo.GetMemInfo()
	if err != nil {
		return err
	}
	m.sampleProcesses()
	procs := m.processes

	dc := m.NewContext(Region{0, 0, m.Width(), m.Height()})
	r := NewRenderer(dc, m.Colors(), m.fonts)

	var updates []Region

	// Header
	header := fmt.Sprintf("RAM Monitor - %s total  A%.1f GiB", sysinfo.FormatBytes(memInfo.Total), float64(memInfo.Available)/(1<<30))
	if m.Changed("header", header) {
		reg := Region{5, 8, m.Width() - 10, 24}
		r.Clear(reg)
		r.DrawText(float64(reg.X), float64(reg.Y), header, m.fonts.Large, m.Colors().Header)
		updates = append(updates, reg)
	}

	// RAM label
	if m.Changed("ram_label", true) {
		reg := Region{5, 40, 45, 20}
		r.Clear(reg)
		r.DrawText(float64(reg.X), float64(reg.Y), "RAM", m.fonts.Normal, m.Colors().Text)
		updates = append(updates, reg)
	}

	// RAM bar uses MemTotal-MemAvailable so reclaimable cache is treated as
	// available, matching Linux's pressure semantics. Low available memory is
	// intentionally more visible than ordinary utilization.
	ramColor := memoryBarColor(availablePercent(memInfo), m.Colors())
	ramBarKey := fmt.Sprintf("%.1f_%v", memInfo.UsedPercent, memInfo.Available)
	if m.Changed("ram_pct", ramBarKey) {
		reg := Region{55, 40, 250, 24}
		r.DrawBarWithColor(reg, memInfo.UsedPercent, 0, 100, true, ramColor)
		updates = append(updates, reg)
	}

	// RAM text includes available GiB so pressure can be understood without
	// mentally converting the utilization bar.
	ramText := fmt.Sprintf("%s / %s", sysinfo.FormatBytes(memInfo.Used), sysinfo.FormatBytes(memInfo.Total))
	if m.Changed("ram_text", ramText) {
		reg := Region{310, 40, 165, 20}
		r.Clear(reg)
		r.DrawTextRight(float64(reg.X), float64(reg.Y), float64(reg.W), ramText, m.fonts.Normal, m.Colors().Text)
		updates = append(updates, reg)
	}

	// Swap bar shows actual swap allocation. Zswap is compressed RAM pool
	// occupancy and is reported separately rather than replacing SwapUsed.
	halfW := (m.Width() - 15) / 2 // 5px margin each side + 5px gap
	var swapPct float64
	if memInfo.SwapTotal > 0 {
		swapPct = float64(memInfo.SwapUsed) / float64(memInfo.SwapTotal) * 100
	}
	swapText := "Swap N/A"
	if memInfo.SwapTotal > 0 {
		swapText = fmt.Sprintf("Swap %s/%s", sysinfo.FormatBytes(memInfo.SwapUsed), sysinfo.FormatBytes(memInfo.SwapTotal))
	}
	swapText += fmt.Sprintf(" Z %s", sysinfo.FormatBytes(memInfo.ZswapUsed))
	swapKey := fmt.Sprintf("%.1f_%s", swapPct, swapText)
	if m.Changed("swap_bar", swapKey) {
		reg := Region{5, 75, halfW, 24}
		r.DrawBar(reg, swapPct, 0, 100, true)
		r.DrawTextCenter(float64(reg.X), float64(reg.Y+2), float64(reg.W), swapText, m.fonts.Small, m.Colors().Text)
		updates = append(updates, reg)
	}

	// Disk bar (right half) with label and usage overlaid
	diskInfo, diskErr := sysinfo.GetDiskUsage()
	var diskPct float64
	var diskText string
	var diskBarColor color.Color
	if diskErr == nil {
		diskPct = diskInfo.UsedPercent
		diskText = fmt.Sprintf("Disk %s/%s", sysinfo.FormatBytes(diskInfo.Used), sysinfo.FormatBytes(diskInfo.Total))
		freeGB := float64(diskInfo.Free) / (1024 * 1024 * 1024)
		switch {
		case freeGB < 1:
			diskBarColor = m.Colors().BarHigh
		case freeGB < 100:
			diskBarColor = m.Colors().BarMed
		default:
			diskBarColor = m.Colors().BarLow
		}
	} else {
		diskText = "Disk N/A"
		diskBarColor = m.Colors().BarLow
	}
	diskKey := fmt.Sprintf("%.1f_%s", diskPct, diskText)
	if m.Changed("disk_bar", diskKey) {
		reg := Region{5 + halfW + 5, 75, halfW, 24}
		r.DrawBarWithColor(reg, diskPct, 0, 100, true, diskBarColor)
		r.DrawTextCenter(float64(reg.X), float64(reg.Y+2), float64(reg.W), diskText, m.fonts.Small, m.Colors().Text)
		updates = append(updates, reg)
	}

	// Process header and high-visibility pressure/telemetry status. PSI's
	// one-minute window avoids alarming on a single transient reclaim burst.
	pressureText := "PROCESS                    MEM        %     #"
	pressureColor := m.Colors().Header
	if memInfo.Pressure.Sustained() {
		pressureText = "!! MEMORY PRESSURE !!  " + fmt.Sprintf("some %.1f%%", memInfo.Pressure.SomeAvg60)
		pressureColor = m.Colors().BarMed
		if memInfo.Pressure.Severe() {
			pressureColor = m.Colors().BarHigh
		}
	}
	if m.processStale {
		pressureText = "PROCESS (STALE)       MEM        %     #"
		if memInfo.Pressure.Sustained() {
			pressureText = "!! PRESSURE !!  PROCESS STALE"
		}
		pressureColor = m.Colors().BarHigh
	}
	if m.Changed("proc_header", pressureText+fmt.Sprint(pressureColor)) {
		reg := Region{5, 110, m.Width() - 10, 22}
		r.Clear(reg)
		r.DrawText(float64(reg.X), float64(reg.Y), pressureText, m.fonts.Normal, pressureColor)
		updates = append(updates, reg)
	}

	// Process rows
	barWidth := 100
	for i := 0; i < m.numRows; i++ {
		rowY := m.processListY + i*m.rowHeight

		if i < len(procs) {
			proc := procs[i]
			key := fmt.Sprintf("proc_%d", i)

			// Create a comparable value
			procVal := fmt.Sprintf("%s_%d_%.1f", proc.Name, proc.Count, proc.Percent)
			if m.Changed(key, procVal) {
				// Name
				nameReg := Region{5, rowY, 160, m.rowHeight}
				r.Clear(nameReg)
				name := proc.Name
				if len(name) > 18 {
					name = name[:18]
				}
				r.DrawText(float64(nameReg.X), float64(nameReg.Y), name, m.fonts.Normal, m.Colors().TextDim)
				updates = append(updates, nameReg)

				// Bar
				barReg := Region{170, rowY + 2, barWidth, m.rowHeight - 6}
				r.DrawBar(barReg, proc.Percent, 0, 100, true)
				updates = append(updates, barReg)

				// Memory amount
				memReg := Region{280, rowY, 70, m.rowHeight}
				r.Clear(memReg)
				r.DrawTextRight(float64(memReg.X), float64(memReg.Y), float64(memReg.W),
					sysinfo.FormatBytes(proc.RSS), m.fonts.Normal, m.Colors().Text)
				updates = append(updates, memReg)

				// Percentage
				pctReg := Region{355, rowY, 55, m.rowHeight}
				r.Clear(pctReg)
				r.DrawTextRight(float64(pctReg.X), float64(pctReg.Y), float64(pctReg.W),
					fmt.Sprintf("%.1f%%", proc.Percent), m.fonts.Normal, m.Colors().TextDim)
				updates = append(updates, pctReg)

				// Count
				countReg := Region{415, rowY, 60, m.rowHeight}
				r.Clear(countReg)
				if proc.Count > 1 {
					r.DrawTextRight(float64(countReg.X), float64(countReg.Y), float64(countReg.W),
						fmt.Sprintf("x%d", proc.Count), m.fonts.Small, m.Colors().TextDim)
				}
				updates = append(updates, countReg)
			}
		} else {
			// Clear empty row
			key := fmt.Sprintf("proc_%d", i)
			if m.Changed(key, "empty") {
				reg := Region{5, rowY, m.Width() - 10, m.rowHeight}
				r.Clear(reg)
				updates = append(updates, reg)
			}
		}
	}

	// Send updates to display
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
