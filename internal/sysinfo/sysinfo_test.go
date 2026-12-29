package sysinfo

import "testing"

func TestMemoryUsageUsesAvailableMemory(t *testing.T) {
	used, percent := memoryUsage(16<<30, 4<<30)
	if want := uint64(12 << 30); used != want {
		t.Fatalf("used = %d, want %d", used, want)
	}
	if percent != 75 {
		t.Fatalf("used percent = %v, want 75", percent)
	}
}

func TestMemoryUsageClampsInvalidAvailable(t *testing.T) {
	used, percent := memoryUsage(1<<30, 2<<30)
	if used != 0 || percent != 0 {
		t.Fatalf("memoryUsage() = (%d, %v), want (0, 0)", used, percent)
	}
}

func TestParseMemoryPressure(t *testing.T) {
	pressure, err := parseMemoryPressure(`some avg10=0.25 avg60=1.50 avg300=0.75 total=123
full avg10=0.00 avg60=0.20 avg300=0.10 total=4`)
	if err != nil {
		t.Fatalf("parseMemoryPressure() error = %v", err)
	}
	if !pressure.Available || !pressure.Sustained() || !pressure.Severe() {
		t.Fatalf("unexpected pressure state: %+v", pressure)
	}
	if pressure.SomeAvg60 != 1.5 || pressure.FullAvg300 != 0.1 {
		t.Fatalf("unexpected pressure averages: %+v", pressure)
	}
}

func TestParseMemoryPressureRejectsMalformedInput(t *testing.T) {
	if _, err := parseMemoryPressure("some avg10=bad avg60=0 avg300=0 total=1"); err == nil {
		t.Fatal("parseMemoryPressure() accepted malformed input")
	}
}
