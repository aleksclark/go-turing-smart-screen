package monitor

import (
	"image/color"
	"testing"
)

func TestMemoryBarColorThresholds(t *testing.T) {
	colors := DefaultColors()
	cases := []struct {
		name string
		pct  float64
		want color.Color
	}{
		{"normal at boundary", 15, colors.BarLow},
		{"amber below fifteen", 14.99, colors.BarMed},
		{"red below five", 4.99, colors.BarHigh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := memoryBarColor(tc.pct, colors); got != tc.want {
				t.Fatalf("memoryBarColor(%v) = %v, want %v", tc.pct, got, tc.want)
			}
		})
	}
}
