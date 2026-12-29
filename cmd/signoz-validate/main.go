package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/aleksclark/go-turing-smart-screen/internal/config"
	"github.com/aleksclark/go-turing-smart-screen/internal/signoz"
)

func main() {
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		fmt.Fprintln(os.Stderr, "unable to load SigNoz configuration")
		os.Exit(1)
	}
	hosts := signoz.DefaultExpectedHosts
	if cfg != nil && len(cfg.FleetHosts) > 0 {
		hosts = cfg.FleetHosts
	}
	c := signoz.New(cfg.SignozURL, cfg.SignozAPIKey, signoz.WithExpectedHosts(hosts))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	fmt.Println("--- FetchMooseFS ---")
	moose, err := c.FetchMooseFS(ctx)
	if err != nil {
		fmt.Printf("  ERROR: %v\n", err)
	}
	if moose != nil {
		fmt.Printf("  State: %s\n", moose.State)
		if moose.State.HasValue() {
			fmt.Printf("  Total: %s\n", signoz.FormatBytes(moose.TotalSpace))
			fmt.Printf("  Avail: %s\n", signoz.FormatBytes(moose.AvailSpace))
			fmt.Printf("  Used%%: %.1f%%\n", moose.UsedPct)
		}
		if moose.Message != "" {
			fmt.Printf("  Message: %s\n", moose.Message)
		}
	}

	fmt.Println("\n--- FetchNodeStats ---")
	stats, err := c.FetchNodeStats(ctx)
	if err != nil {
		fmt.Printf("  ERROR: %v\n", err)
	}
	if stats != nil {
		fmt.Printf("  State: %s mem %d/%d cpu %d/%d\n", stats.State, stats.MemoryOK, stats.Expected, stats.CPUOK, stats.Expected)
		fmt.Println("  Memory %:")
		for _, h := range c.ExpectedHosts() {
			v := stats.MemoryPct[h]
			fmt.Printf("    %s: %s %.1f%%\n", h, v.State, v.Value)
		}
		fmt.Println("  CPU Load:")
		for _, h := range c.ExpectedHosts() {
			v := stats.CPULoad[h]
			fmt.Printf("    %s: %s %.2f\n", h, v.State, v.Value)
		}
		if stats.Message != "" {
			fmt.Printf("  Message: %s\n", stats.Message)
		}
	}

	fmt.Println("\n--- FetchAlerts ---")
	alerts, err := c.FetchAlerts(ctx)
	if err != nil {
		fmt.Printf("  ERROR: %v\n", err)
	}
	if alerts != nil {
		fmt.Printf("  State: %s Firing: %d\n", alerts.State, len(alerts.Alerts))
		for _, a := range alerts.Alerts {
			fmt.Printf("    - %s [%s]\n", a.Name, a.Severity)
		}
		if alerts.Message != "" {
			fmt.Printf("  Message: %s\n", alerts.Message)
		}
	}
}
