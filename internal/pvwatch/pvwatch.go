// Package pvwatch detects daytime PV array voltage drops to ~0 V
// (e.g. a tripped PV MCB or DC isolator), comparing against healthy siblings.
package pvwatch

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	DropV        = 10.0
	BackV        = 20.0
	DropStreak   = 3
	DayMarginMin = 60
)

// Sample holds one inverter's latest PV voltage and freshness.
type Sample struct {
	PVV   *float64
	Fresh bool
}

type watchState struct {
	streak  int
	alerted bool
}

// Watcher tracks consecutive low-PV samples per inverter.
type Watcher struct {
	states  map[string]*watchState
	onLog   func(map[string]any)
	onAlert func(text, kind string)
}

func New(onLog func(map[string]any), onAlert func(string, string)) *Watcher {
	return &Watcher{
		states:  map[string]*watchState{},
		onLog:   onLog,
		onAlert: onAlert,
	}
}

// Tick evaluates all inverter samples once per controller cycle.
func (w *Watcher) Tick(tmin, sunriseMin, sunsetMin int, samples map[string]Sample) {
	inDaylight := tmin >= (sunriseMin+DayMarginMin) && tmin <= (sunsetMin-DayMarginMin)

	names := make([]string, 0, len(samples))
	for k := range samples {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		ws, ok := w.states[name]
		if !ok {
			ws = &watchState{}
			w.states[name] = ws
		}
		if !inDaylight {
			ws.streak = 0
			ws.alerted = false
			continue
		}
		smp := samples[name]
		if !smp.Fresh || smp.PVV == nil {
			continue
		}
		pvv := *smp.PVV
		if pvv < DropV {
			ws.streak++
			if ws.streak >= DropStreak && !ws.alerted {
				ws.alerted = true
				var sibs []string
				for _, other := range names {
					if other == name {
						continue
					}
					osmp := samples[other]
					if osmp.Fresh && osmp.PVV != nil {
						sibs = append(sibs, fmt.Sprintf("%s is %.1fV", other, *osmp.PVV))
					}
				}
				sibTxt := ""
				var sibVal any
				if len(sibs) > 0 {
					sibJoined := strings.Join(sibs, ", ")
					sibTxt = " (" + sibJoined + ")"
					sibVal = sibJoined
				}
				if w.onLog != nil {
					w.onLog(map[string]any{
						"ev": "pv_drop", "inv": name, "pv_v": pvv,
						"streak": ws.streak, "sibling": sibVal,
					})
				}
				if w.onAlert != nil {
					w.onAlert(fmt.Sprintf("⚠️ PV voltage dropped on %s: %.1fV for %d min%s — check PV MCB / DC isolator",
						name, pvv, ws.streak, sibTxt), "pv_drop")
				}
			}
		} else {
			ws.streak = 0
			if ws.alerted && pvv >= BackV {
				ws.alerted = false
				if w.onLog != nil {
					w.onLog(map[string]any{"ev": "pv_back", "inv": name, "pv_v": pvv})
				}
				if w.onAlert != nil {
					w.onAlert(fmt.Sprintf("✅ PV voltage back on %s: %.1fV", name, pvv), "pv_drop")
				}
			}
		}
	}
}

// Alerted reports whether invID currently has a latched PV drop alert (for tests).
func (w *Watcher) Alerted(invID string) bool {
	if ws, ok := w.states[invID]; ok {
		return ws.alerted
	}
	return false
}

// ResetForTest resets internal state (not needed in production).
var _ = time.Now
