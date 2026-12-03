// Package calib implements weekly 100% battery calibration (top-balancing)
// using the driver's normalized charge_cut parameter (no raw register bit math).
package calib

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/energon-solar/energon/internal/rules"
	"github.com/energon-solar/energon/pkg/driver"
)

var timeRe = regexp.MustCompile(`^(\d{1,2}):([0-5]\d)$`)

// Config is the user-editable schedule inside calib.json.
type Config struct {
	Enabled    bool     `json:"enabled"`
	Scope      string   `json:"scope"` // "all" or "selected"
	Inverters  []string `json:"inverters"`
	DOW        int      `json:"dow"` // Mon=0 .. Sun=6
	Time       string   `json:"time"`
	MaxDays    int      `json:"max_days"`
	RestorePct int      `json:"restore_pct"`
}

// TargetState tracks one inverter's progress during an active calibration run.
type TargetState struct {
	PrevCut    int      `json:"prev_cut"`
	Raised     bool     `json:"raised"`
	Reached    bool     `json:"reached"`
	Restored   bool     `json:"restored"`
	MaxSoC     float64  `json:"max_soc"`
	ReachedTS  *float64 `json:"reached_ts"`
	RestoredTS *float64 `json:"restored_ts"`
}

// LastRun summarizes the most recent completed/timed-out/aborted calibration.
type LastRun struct {
	StartedDay string  `json:"started_day"`
	FinishedTS float64 `json:"finished_ts"`
	Outcome    string  `json:"outcome"`
	Simulated  bool    `json:"simulated"`
	Summary    string  `json:"summary"`
}

// State is the runtime state persisted in calib.json.
type State struct {
	Active          bool                    `json:"active"`
	Simulated       bool                    `json:"simulated"`
	StartedTS       *float64                `json:"started_ts"`
	StartedDay      string                  `json:"started_day"`
	DeadlineTS      *float64                `json:"deadline_ts"`
	LastProgressDay string                  `json:"last_progress_day"`
	Targets         map[string]*TargetState `json:"targets"`
	LastRun         *LastRun                `json:"last_run"`
}

// File is the JSON structure of calib.json.
type File struct {
	Config Config `json:"config"`
	State  State  `json:"state"`
}

// View is returned by GET /calib and embedded in GET /state.
type View struct {
	Config             Config   `json:"config"`
	State              State    `json:"state"`
	StatusLine         string   `json:"status_line"`
	AvailableInverters []string `json:"available_inverters"`
}

// LiveSnap supplies one inverter's live SoC and current charge_cut reading.
type LiveSnap struct {
	SoC       *float64
	ChargeCut *int
}

// WriteFunc writes charge_cut on inverter invID and returns verified result.
type WriteFunc func(invID string, pct int) (driver.WriteResult, error)

// Manager owns calib.json and executes the weekly calibration state machine.
type Manager struct {
	path     string
	avail    []string
	mu       sync.Mutex
	file     File
	isReal   func() bool
	getSnaps func() map[string]LiveSnap
	writeCut WriteFunc
	onLog    func(map[string]any)
	onAlert  func(text, kind string)
}

func DefaultFile(avail []string) File {
	invs := append([]string(nil), avail...)
	sort.Strings(invs)
	return File{
		Config: Config{
			Enabled:    false,
			Scope:      "all",
			Inverters:  invs,
			DOW:        6, // Sunday
			Time:       "10:00",
			MaxDays:    3,
			RestorePct: 95,
		},
		State: State{
			Targets: map[string]*TargetState{},
		},
	}
}

func New(path string, avail []string, isReal func() bool, getSnaps func() map[string]LiveSnap, writeCut WriteFunc, onLog func(map[string]any), onAlert func(string, string)) *Manager {
	cp := append([]string(nil), avail...)
	sort.Strings(cp)
	m := &Manager{
		path:     path,
		avail:    cp,
		file:     DefaultFile(cp),
		isReal:   isReal,
		getSnaps: getSnaps,
		writeCut: writeCut,
		onLog:    onLog,
		onAlert:  onAlert,
	}
	m.Load()
	return m
}

func parseTime(s string) (int, int, error) {
	m := timeRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, 0, fmt.Errorf("time must be HH:MM (00:00-23:59)")
	}
	hh, _ := strconv.Atoi(m[1])
	mm, _ := strconv.Atoi(m[2])
	if hh > 23 {
		return 0, 0, fmt.Errorf("time must be HH:MM (00:00-23:59)")
	}
	return hh, mm, nil
}

func (m *Manager) ValidateConfig(c Config) (Config, error) {
	if c.Scope != "all" && c.Scope != "selected" {
		return Config{}, fmt.Errorf("scope must be 'all' or 'selected'")
	}
	availSet := map[string]bool{}
	for _, k := range m.avail {
		availSet[k] = true
	}
	seen := map[string]bool{}
	var invs []string
	for _, k := range c.Inverters {
		if availSet[k] && !seen[k] {
			seen[k] = true
			invs = append(invs, k)
		}
	}
	sort.Strings(invs)
	if c.Scope == "selected" && len(invs) == 0 && c.Enabled {
		return Config{}, fmt.Errorf("pick at least one inverter for 'selected' scope")
	}
	if c.DOW < 0 || c.DOW > 6 {
		return Config{}, fmt.Errorf("dow must be 0 (Mon) through 6 (Sun)")
	}
	hh, mm, err := parseTime(c.Time)
	if err != nil {
		return Config{}, err
	}
	if c.MaxDays < 1 || c.MaxDays > 7 {
		return Config{}, fmt.Errorf("max_days must be 1-7")
	}
	if c.RestorePct < 50 || c.RestorePct > 99 {
		return Config{}, fmt.Errorf("restore_pct must be 50-99")
	}
	c.Inverters = invs
	c.Time = fmt.Sprintf("%02d:%02d", hh, mm)
	return c, nil
}

func (m *Manager) targetsFor(cfg Config) []string {
	if cfg.Scope == "selected" {
		want := map[string]bool{}
		for _, k := range cfg.Inverters {
			want[k] = true
		}
		var out []string
		for _, k := range m.avail {
			if want[k] {
				out = append(out, k)
			}
		}
		return out
	}
	return append([]string(nil), m.avail...)
}

func (m *Manager) Load() {
	def := DefaultFile(m.avail)
	raw, err := os.ReadFile(m.path)
	if err == nil {
		var f File
		if json.Unmarshal(raw, &f) == nil {
			if validCfg, verr := m.ValidateConfig(f.Config); verr == nil {
				def.Config = validCfg
			}
			def.State = f.State
			if def.State.Targets == nil {
				def.State.Targets = map[string]*TargetState{}
			}
		}
	}
	m.mu.Lock()
	m.file = def
	m.mu.Unlock()
}

func (m *Manager) saveLocked() {
	b, err := json.MarshalIndent(m.file, "", " ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(m.path), 0o755)
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, m.path)
}

func (m *Manager) statusLineLocked() string {
	cfg := m.file.Config
	st := m.file.State
	if st.Active {
		tag := "ACTIVE"
		if st.Simulated {
			tag = "SIM"
		}
		dayNum := 1
		if st.StartedTS != nil {
			dayNum = int(time.Since(time.Unix(int64(*st.StartedTS), 0)).Hours()/24) + 1
			if dayNum < 1 {
				dayNum = 1
			}
		}
		names := make([]string, 0, len(st.Targets))
		for k := range st.Targets {
			names = append(names, k)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, k := range names {
			ts := st.Targets[k]
			if ts.Reached {
				parts = append(parts, fmt.Sprintf("%s ✓100%%", k))
			} else {
				parts = append(parts, fmt.Sprintf("%s %.0f%%", k, ts.MaxSoC))
			}
		}
		return fmt.Sprintf("%s day %d/%d · %s", tag, dayNum, cfg.MaxDays, strings.Join(parts, ", "))
	}
	if !cfg.Enabled {
		return "off"
	}
	tgs := m.targetsFor(cfg)
	who := "all"
	if cfg.Scope == "selected" {
		who = strings.Join(tgs, "+")
		if who == "" {
			who = "none"
		}
	}
	return fmt.Sprintf("idle (%s) — next %s %s", who, rules.DOWs[cfg.DOW%7], cfg.Time)
}

func (m *Manager) View() View {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Deep-copy via JSON to avoid sharing nested map pointers.
	b, _ := json.Marshal(m.file)
	var cp File
	_ = json.Unmarshal(b, &cp)
	if cp.State.Targets == nil {
		cp.State.Targets = map[string]*TargetState{}
	}
	return View{
		Config:             cp.Config,
		State:              cp.State,
		StatusLine:         m.statusLineLocked(),
		AvailableInverters: append([]string(nil), m.avail...),
	}
}

func intFromAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case float64:
		return int(x), true
	}
	return 0, false
}

// Tick advances the calibration state machine once per controller cycle.
func (m *Manager) Tick(now time.Time) {
	m.mu.Lock()
	b, _ := json.Marshal(m.file)
	m.mu.Unlock()

	var f File
	_ = json.Unmarshal(b, &f)
	if f.State.Targets == nil {
		f.State.Targets = map[string]*TargetState{}
	}
	cfg := f.Config
	st := &f.State

	today := now.Format("2006-01-02")
	nowTS := float64(now.Unix())
	snaps := m.getSnaps()

	// 1) Trigger a new weekly run when idle and schedule window matches.
	if !st.Active && cfg.Enabled {
		hh, mm, err := parseTime(cfg.Time)
		if err == nil {
			trigMin := hh*60 + mm
			nowMin := now.Hour()*60 + now.Minute()
			if rules.PythonWeekday(now) == cfg.DOW && nowMin >= trigMin && st.StartedDay != today {
				tgs := m.targetsFor(cfg)
				if len(tgs) > 0 {
					sim := !m.isReal()
					targets := map[string]*TargetState{}
					var failedRaise []string
					for _, name := range tgs {
						sn := snaps[name]
						prevCut := cfg.RestorePct
						if sn.ChargeCut != nil && *sn.ChargeCut >= 50 && *sn.ChargeCut < 100 {
							prevCut = *sn.ChargeCut
						}
						raised := false
						if sim {
							raised = true
						} else if m.writeCut != nil {
							res, werr := m.writeCut(name, 100)
							if werr == nil && res.Verified {
								raised = true
								if bval, ok := intFromAny(res.Before); ok && bval >= 50 && bval < 100 {
									prevCut = bval
								}
							} else {
								failedRaise = append(failedRaise, name)
							}
						}
						initSoC := 0.0
						if sn.SoC != nil {
							initSoC = *sn.SoC
						}
						targets[name] = &TargetState{
							PrevCut: prevCut,
							Raised:  raised,
							MaxSoC:  initSoC,
						}
					}
					dl := nowTS + float64(cfg.MaxDays*86400)
					st.Active = true
					st.Simulated = sim
					st.StartedTS = &nowTS
					st.StartedDay = today
					st.DeadlineTS = &dl
					st.LastProgressDay = today
					st.Targets = targets

					m.commit(f)
					if m.onLog != nil {
						m.onLog(map[string]any{
							"ev": "calib_start", "simulated": sim,
							"targets": tgs, "max_days": cfg.MaxDays,
							"failed": failedRaise,
						})
					}
					if m.onAlert != nil {
						tag := ""
						if sim {
							tag = " [SIM]"
						}
						msg := fmt.Sprintf("🔋 Weekly 100%% calibration started%s for %s (retry up to %d days).",
							tag, strings.Join(tgs, ", "), cfg.MaxDays)
						if len(failedRaise) > 0 {
							msg += fmt.Sprintf(" Could not raise %s (will retry).", strings.Join(failedRaise, ", "))
						}
						m.onAlert(msg, "calib")
					}
				}
			}
		}
		return
	}

	if !st.Active {
		return
	}

	// 2) Active run: retry raise, watch for 100% SoC, restore per inverter.
	sim := st.Simulated
	changed := false
	names := make([]string, 0, len(st.Targets))
	for k := range st.Targets {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		ts := st.Targets[name]
		sn := snaps[name]
		if !ts.Raised && !sim && m.writeCut != nil {
			res, werr := m.writeCut(name, 100)
			if werr == nil && res.Verified {
				ts.Raised = true
				if bval, ok := intFromAny(res.Before); ok && bval >= 50 && bval < 100 {
					ts.PrevCut = bval
				}
				changed = true
			}
		}
		if sn.SoC != nil && *sn.SoC > ts.MaxSoC {
			ts.MaxSoC = *sn.SoC
			changed = true
		}
		if !ts.Reached && sn.SoC != nil && *sn.SoC >= 100 {
			ts.Reached = true
			ts.ReachedTS = &nowTS
			changed = true
			elH := 0.0
			if st.StartedTS != nil {
				elH = (nowTS - *st.StartedTS) / 3600.0
			}
			if m.onLog != nil {
				m.onLog(map[string]any{"ev": "calib_reached", "inv": name, "simulated": sim, "elapsed_h": round1(elH)})
			}
		}
		if ts.Reached && !ts.Restored {
			if sim {
				ts.Restored = true
				ts.RestoredTS = &nowTS
				changed = true
				if m.onAlert != nil {
					m.onAlert(fmt.Sprintf("✅ [SIM] %s reached 100%% SoC (would restore charge cut-off to %d%%).", name, ts.PrevCut), "calib")
				}
			} else if m.writeCut != nil {
				res, werr := m.writeCut(name, ts.PrevCut)
				if werr == nil && res.Verified {
					ts.Restored = true
					ts.RestoredTS = &nowTS
					changed = true
					if m.onLog != nil {
						m.onLog(map[string]any{"ev": "calib_restored", "inv": name, "value": ts.PrevCut, "reason": "reached"})
					}
					if m.onAlert != nil {
						m.onAlert(fmt.Sprintf("✅ %s reached 100%% SoC — charge cut-off restored to %d%%.", name, ts.PrevCut), "calib")
					}
				}
			}
		}
	}

	// 3) All targets done?
	allDone := len(names) > 0
	for _, name := range names {
		if !st.Targets[name].Restored {
			allDone = false
			break
		}
	}
	if allDone {
		st.Active = false
		st.LastRun = &LastRun{
			StartedDay: st.StartedDay,
			FinishedTS: nowTS,
			Outcome:    "done",
			Simulated:  sim,
			Summary:    fmt.Sprintf("all targets reached 100%% (%s)", strings.Join(names, ", ")),
		}
		m.commit(f)
		if m.onLog != nil {
			m.onLog(map[string]any{"ev": "calib_done", "simulated": sim, "targets": names})
		}
		return
	}

	// 4) Deadline exceeded?
	if st.DeadlineTS != nil && nowTS >= *st.DeadlineTS {
		allRestored := true
		for _, name := range names {
			ts := st.Targets[name]
			if ts.Restored {
				continue
			}
			if sim || !ts.Raised {
				ts.Restored = true
				ts.RestoredTS = &nowTS
				changed = true
			} else if m.writeCut != nil {
				res, werr := m.writeCut(name, ts.PrevCut)
				if werr == nil && res.Verified {
					ts.Restored = true
					ts.RestoredTS = &nowTS
					changed = true
					if m.onLog != nil {
						m.onLog(map[string]any{"ev": "calib_restored", "inv": name, "value": ts.PrevCut, "reason": "timeout"})
					}
				} else {
					allRestored = false
				}
			}
		}
		if allRestored {
			var parts []string
			for _, name := range names {
				ts := st.Targets[name]
				if ts.Reached {
					parts = append(parts, fmt.Sprintf("%s ✓100%%", name))
				} else {
					parts = append(parts, fmt.Sprintf("%s peaked %.0f%%", name, ts.MaxSoC))
				}
			}
			summary := fmt.Sprintf("timed out after %d days: %s", cfg.MaxDays, strings.Join(parts, ", "))
			st.Active = false
			st.LastRun = &LastRun{
				StartedDay: st.StartedDay,
				FinishedTS: nowTS,
				Outcome:    "timeout",
				Simulated:  sim,
				Summary:    summary,
			}
			m.commit(f)
			if m.onLog != nil {
				m.onLog(map[string]any{"ev": "calib_fail", "simulated": sim, "summary": summary})
			}
			if m.onAlert != nil {
				tag := ""
				if sim {
					tag = " [SIM]"
				}
				m.onAlert(fmt.Sprintf("⚠️ Weekly calibration incomplete%s — %s. Charge cut-off restored.", tag, summary), "calib")
			}
			return
		}
	}

	// 5) Daily retry progress note (once per calendar day after start day).
	if st.LastProgressDay != today {
		hh, mm, err := parseTime(cfg.Time)
		if err == nil && now.Hour()*60+now.Minute() >= hh*60+mm {
			dayNum := 2
			if st.StartedTS != nil {
				dayNum = int((nowTS-*st.StartedTS)/86400) + 1
			}
			var parts []string
			for _, name := range names {
				ts := st.Targets[name]
				if ts.Reached {
					parts = append(parts, fmt.Sprintf("%s ✓100%%", name))
				} else {
					parts = append(parts, fmt.Sprintf("%s max %.0f%%", name, ts.MaxSoC))
				}
			}
			st.LastProgressDay = today
			changed = true
			if m.onLog != nil {
				m.onLog(map[string]any{"ev": "calib_progress", "day": dayNum, "max_days": cfg.MaxDays, "detail": strings.Join(parts, ", ")})
			}
			if m.onAlert != nil {
				tag := ""
				if sim {
					tag = " [SIM]"
				}
				m.onAlert(fmt.Sprintf("⏳ Weekly calibration%s day %d/%d — %s (retrying today).",
					tag, dayNum, cfg.MaxDays, strings.Join(parts, ", ")), "calib")
			}
		}
	}

	if changed {
		m.commit(f)
	}
}

func (m *Manager) commit(f File) {
	m.mu.Lock()
	m.file = f
	m.saveLocked()
	m.mu.Unlock()
}

// HandleOp processes POST /calib (save, abort).
func (m *Manager) HandleOp(body map[string]any) map[string]any {
	op, _ := body["op"].(string)
	switch op {
	case "save":
		rawCfg, ok := body["config"].(map[string]any)
		if !ok {
			return map[string]any{"ok": false, "error": "bad config"}
		}
		m.mu.Lock()
		cur := m.file.Config
		m.mu.Unlock()
		baseBytes, _ := json.Marshal(cur)
		var merged map[string]any
		_ = json.Unmarshal(baseBytes, &merged)
		for k, v := range rawCfg {
			merged[k] = v
		}
		mb, _ := json.Marshal(merged)
		var next Config
		if err := json.Unmarshal(mb, &next); err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		valid, err := m.ValidateConfig(next)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		m.mu.Lock()
		m.file.Config = valid
		m.saveLocked()
		m.mu.Unlock()
		if m.onLog != nil {
			m.onLog(map[string]any{
				"ev": "calib_change", "enabled": valid.Enabled,
				"scope": valid.Scope, "inverters": valid.Inverters,
			})
		}
		return map[string]any{"ok": true, "calib": m.View()}

	case "abort":
		m.mu.Lock()
		b, _ := json.Marshal(m.file)
		m.mu.Unlock()
		var f File
		_ = json.Unmarshal(b, &f)
		if !f.State.Active {
			return map[string]any{"ok": false, "error": "no active calibration"}
		}
		sim := f.State.Simulated
		needsWrite := false
		if !sim {
			for _, ts := range f.State.Targets {
				if ts.Raised && !ts.Restored {
					needsWrite = true
					break
				}
			}
		}
		if needsWrite {
			goVal, _ := body["go"].(bool)
			if !goVal {
				return map[string]any{"ok": false, "error": "missing go:true - abort write refused"}
			}
		}
		var failed []string
		for name, ts := range f.State.Targets {
			if ts.Restored {
				continue
			}
			if sim || !ts.Raised {
				ts.Restored = true
			} else if m.writeCut != nil {
				res, err := m.writeCut(name, ts.PrevCut)
				if err == nil && res.Verified {
					ts.Restored = true
					if m.onLog != nil {
						m.onLog(map[string]any{"ev": "calib_restored", "inv": name, "value": ts.PrevCut, "reason": "abort"})
					}
				} else {
					failed = append(failed, name)
				}
			}
		}
		if len(failed) > 0 {
			m.commit(f)
			return map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("restore failed for %s — retry abort", strings.Join(failed, ", ")),
				"calib": m.View(),
			}
		}
		nowTS := float64(time.Now().Unix())
		modeStr := "restored"
		if sim {
			modeStr = "simulation"
		}
		f.State.Active = false
		f.State.LastRun = &LastRun{
			StartedDay: f.State.StartedDay,
			FinishedTS: nowTS,
			Outcome:    "aborted",
			Simulated:  sim,
			Summary:    fmt.Sprintf("aborted by user (%s)", modeStr),
		}
		m.commit(f)
		if m.onLog != nil {
			m.onLog(map[string]any{"ev": "calib_abort", "simulated": sim})
		}
		if m.onAlert != nil {
			tag := ""
			if sim {
				tag = " (simulation)"
			}
			m.onAlert(fmt.Sprintf("🛑 Weekly calibration aborted%s — charge cut-off restored.", tag), "calib")
		}
		return map[string]any{"ok": true, "calib": m.View()}
	}
	return map[string]any{"ok": false, "error": "bad op"}
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10.0
}
