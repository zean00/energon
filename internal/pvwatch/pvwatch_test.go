package pvwatch

import (
	"strings"
	"testing"
)

func fptr(v float64) *float64 { return &v }

func TestPVWatchDebounceHysteresisAndSunsetReset(t *testing.T) {
	var alerts []string
	w := New(nil, func(text, kind string) { alerts = append(alerts, kind+":"+text) })
	sr, ss := 325, 1070 // daylight watch 385..1010

	// Pre-margin night -> never alerts
	for i := 0; i < 5; i++ {
		w.Tick(360, sr, ss, map[string]Sample{
			"I1": {PVV: fptr(0), Fresh: true},
			"I2": {PVV: fptr(0), Fresh: true},
		})
	}
	if len(alerts) != 0 {
		t.Fatalf("expected 0 night alerts, got %v", alerts)
	}

	// Daytime: I1=71.2V, I2=0V -> fires on 3rd min with sibling voltage
	smp := map[string]Sample{
		"I1": {PVV: fptr(71.2), Fresh: true},
		"I2": {PVV: fptr(0.0), Fresh: true},
	}
	w.Tick(600, sr, ss, smp)
	w.Tick(601, sr, ss, smp)
	if len(alerts) != 0 {
		t.Fatal("should debounce < 3 min")
	}
	w.Tick(602, sr, ss, smp)
	if len(alerts) != 1 || !strings.Contains(alerts[0], "I1 is 71.2V") {
		t.Fatalf("expected drop alert with sibling, got %v", alerts)
	}
	// Latched on 4th min
	w.Tick(603, sr, ss, smp)
	if len(alerts) != 1 {
		t.Fatal("should not spam while latched")
	}
	// Hysteresis below 20V keeps latch
	smp["I2"] = Sample{PVV: fptr(15.0), Fresh: true}
	w.Tick(604, sr, ss, smp)
	if !w.Alerted("I2") || len(alerts) != 1 {
		t.Fatal("expected hysteresis below 20V")
	}
	// Recovery >= 20V clears latch and alerts
	smp["I2"] = Sample{PVV: fptr(68.5), Fresh: true}
	w.Tick(605, sr, ss, smp)
	if w.Alerted("I2") || len(alerts) != 2 || !strings.Contains(alerts[1], "back on I2") {
		t.Fatalf("expected recovery alert, got %v", alerts)
	}
	// Sunset resets cleanly
	smp["I2"] = Sample{PVV: fptr(0.0), Fresh: true}
	w.Tick(620, sr, ss, smp)
	w.Tick(621, sr, ss, smp)
	w.Tick(622, sr, ss, smp)
	if !w.Alerted("I2") {
		t.Fatal("should re-arm after recovery")
	}
	w.Tick(1020, sr, ss, smp)
	if w.Alerted("I2") {
		t.Fatal("should clear at sunset")
	}
}
