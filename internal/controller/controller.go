// Package controller orchestrates multi-brand inverter polling, rule evaluation,
// safety interlocks, history recording, calibration, PV drop watching, and alerts.
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/energon-solar/energon/internal/alerts"
	"github.com/energon-solar/energon/internal/auth"
	"github.com/energon-solar/energon/internal/calib"
	"github.com/energon-solar/energon/internal/config"
	"github.com/energon-solar/energon/internal/history"
	"github.com/energon-solar/energon/internal/logstore"
	"github.com/energon-solar/energon/internal/pvwatch"
	"github.com/energon-solar/energon/internal/rules"
	"github.com/energon-solar/energon/pkg/driver"
)

type runState struct {
	Real      bool     `json:"real"`
	RealSince *float64 `json:"real_since"`
	LastExec  float64  `json:"last_exec"`
}

type socSample struct {
	ts  time.Time
	soc float64
}

type invState struct {
	meta       driver.InverterMeta
	drv        driver.Driver
	caps       driver.Capabilities
	paramDefs  []driver.ParamDef
	hasSnap    bool
	snap       driver.Telemetry
	snapTS     time.Time
	hasSet     bool
	settings   driver.SettingsSnapshot
	setTS      time.Time
	prevMode   string
	prevGear   *int
	fails      int
	setFails   int
	overnightW float64
	socHist    []socSample
	ruleState  *rules.RuleState
	ruleSeeded bool // for_min streaks rebuilt from history after this restart
	lastRuleID string
	lastRuleK  string // "exec" | "fired" | "blocked:..."
	// mode-flap lock: the mode of the last observed mode change and when it
	// happened. Within ModeLockS, rules may not write the opposite mode.
	lockMode string
	lockTS   time.Time
	// battery-disconnect watchdog (MCB tripped: RS485 stays alive, battery gone)
	battFaultStreak int  // consecutive suspect cycles
	battOKStreak    int  // consecutive healthy cycles
	battFaultActive bool // latched fault; cleared after sustained healthy cycles
}

// Controller is the core runtime coordinating all configured inverters.
type Controller struct {
	Cfg     config.Config
	Logs    *logstore.Store
	Auth    *auth.Manager
	Alerts  *alerts.Dispatcher
	History *history.Store
	Rules   *rules.Engine
	Calib   *calib.Manager
	PVWatch *pvwatch.Watcher

	runPath   string
	mu        sync.RWMutex
	run       runState
	order     []string
	invs      map[string]*invState
	refreshMu sync.Mutex
	refreshTS time.Time
	nowFn     func() time.Time
}

// New constructs and initializes a Controller and all configured inverter drivers.
func New(cfg config.Config) (*Controller, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir %s: %w", cfg.DataDir, err)
	}

	c := &Controller{
		Cfg:     cfg,
		Logs:    logstore.New(filepath.Join(cfg.DataDir, "shadow.jsonl")),
		runPath: filepath.Join(cfg.DataDir, "real_actions.json"),
		invs:    make(map[string]*invState, len(cfg.Inverters)),
		nowFn:   time.Now,
	}

	var calibCapable []string
	for _, meta := range cfg.Inverters {
		drv, err := driver.New(meta)
		if err != nil {
			return nil, fmt.Errorf("init inverter %s: %w", meta.ID, err)
		}
		caps := drv.Capabilities()
		c.order = append(c.order, meta.ID)
		c.invs[meta.ID] = &invState{
			meta:       meta,
			drv:        drv,
			caps:       caps,
			paramDefs:  drv.ParamDefs(),
			overnightW: meta.SeedOvernightW,
			ruleState:  rules.NewRuleState(),
		}
		if caps.SupportsChargeCut {
			calibCapable = append(calibCapable, meta.ID)
		}
	}

	c.Auth = auth.New(filepath.Join(cfg.DataDir, "auth.json"), c.Logs.Log)
	c.Alerts = alerts.New(filepath.Join(cfg.DataDir, "alerts.json"), c.Logs.Log)
	c.History = history.New(filepath.Join(cfg.DataDir, "history"))
	c.Rules = rules.NewEngine(filepath.Join(cfg.DataDir, "rules.json"), cfg.GridVMin, c.Logs.Log)
	c.PVWatch = pvwatch.New(c.Logs.Log, func(text, kind string) { c.Alerts.Alert(text, kind) })
	c.Calib = calib.New(
		filepath.Join(cfg.DataDir, "calib.json"),
		calibCapable,
		c.IsReal,
		c.calibLiveSnaps,
		func(invID string, pct int) (driver.WriteResult, error) {
			return c.WriteParam(context.Background(), invID, "charge_cut", pct)
		},
		c.Logs.Log,
		func(text, kind string) { c.Alerts.Alert(text, kind) },
	)

	c.loadRun()
	return c, nil
}

func (c *Controller) loadRun() {
	raw, err := os.ReadFile(c.runPath)
	if err != nil {
		return
	}
	var r runState
	if json.Unmarshal(raw, &r) == nil {
		c.mu.Lock()
		c.run = r
		c.mu.Unlock()
	}
}

func (c *Controller) saveRun() {
	c.mu.RLock()
	b, err := json.Marshal(c.run)
	c.mu.RUnlock()
	if err != nil {
		return
	}
	tmp := c.runPath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, c.runPath)
	}
}

func (c *Controller) IsReal() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.run.Real
}

// SetReal toggles Simulation vs Real mode and persists real_actions.json.
func (c *Controller) SetReal(enabled bool) bool {
	c.mu.Lock()
	changed := enabled != c.run.Real
	if changed {
		c.run.Real = enabled
		if enabled {
			now := float64(c.nowFn().Unix())
			c.run.RealSince = &now
		} else {
			c.run.RealSince = nil
		}
	}
	cur := c.run.Real
	c.mu.Unlock()
	if changed {
		c.saveRun()
		c.Logs.Log(map[string]any{"ev": "real_actions", "enabled": enabled, "by": "dashboard"})
	}
	return cur
}

func (c *Controller) InverterIDs() []string {
	return append([]string(nil), c.order...)
}

func (c *Controller) HasInverter(id string) bool {
	_, ok := c.invs[id]
	return ok
}

func (c *Controller) BankKWh(id string) float64 {
	if s, ok := c.invs[id]; ok {
		return s.meta.BankKWh
	}
	return 10.0
}

func (c *Controller) calibLiveSnaps() map[string]calib.LiveSnap {
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.nowFn()
	out := make(map[string]calib.LiveSnap, len(c.invs))
	for id, s := range c.invs {
		var sn calib.LiveSnap
		if s.hasSnap && now.Sub(s.snapTS).Seconds() <= float64(c.Cfg.StaleS) {
			v := s.snap.SoC
			sn.SoC = &v
		}
		if s.hasSet && s.settings.ChargeCut != nil {
			v := *s.settings.ChargeCut
			sn.ChargeCut = &v
		}
		out[id] = sn
	}
	return out
}

func socSlopeLocked(s *invState) float64 {
	if len(s.socHist) < 2 {
		return 0
	}
	last := s.socHist[len(s.socHist)-1]
	for _, old := range s.socHist {
		dt := last.ts.Sub(old.ts).Seconds()
		if dt >= 30*60 {
			return (last.soc - old.soc) / math.Max(dt/1800.0, 0.01)
		}
	}
	return 0
}

// battFlowIdleW: battery current (W) at or below which the battery counts as
// idle in the flow diagram, overriding the SoC-slope trend. Zamdon ChargeW is
// battV × chargeA, so 25 W ≈ half an ampere of trickle.
const battFlowIdleW = 25.0

func (c *Controller) applyTelemetry(id string, tel driver.Telemetry, tmin int) {
	now := c.nowFn()
	c.mu.Lock()
	s := c.invs[id]
	s.fails = 0
	s.hasSnap = true
	s.snap = tel
	s.snapTS = now
	s.socHist = append(s.socHist, socSample{ts: now, soc: tel.SoC})
	if len(s.socHist) > 90 {
		s.socHist = s.socHist[len(s.socHist)-90:]
	}
	if tmin >= 18*60 || tmin <= 6*60 {
		s.overnightW = 0.995*s.overnightW + 0.005*tel.LoadW
	}
	mode := s.settings.Mode
	faultRaised, faultCleared := c.batteryWatchLocked(s, tel)
	c.mu.Unlock()
	c.History.Record(id, tel, mode, tmin)
	if faultRaised {
		rec := map[string]any{"inv": id, "ev": "battery_fault", "load_w": tel.LoadW}
		if tel.BattV != nil {
			rec["batt_v"] = *tel.BattV
		}
		if len(tel.FaultW) > 0 {
			rec["fault_w"] = tel.FaultW
		}
		c.Logs.Log(rec)
		c.Alerts.Alert(fmt.Sprintf(
			"🔋⚠️ %s battery FAULT — BattV %.1fV, SoC %.0f%%, load %.0fW, mode %s. Battery likely disconnected (MCB tripped?) while comms stay alive; fault regs %v.",
			id, battVOr(tel), tel.SoC, tel.LoadW, modeStrOr(mode), tel.FaultW), "battery_fault")
	}
	if faultCleared {
		rec := map[string]any{"inv": id, "ev": "battery_fault_clear"}
		if tel.BattV != nil {
			rec["batt_v"] = *tel.BattV
		}
		c.Logs.Log(rec)
		c.Alerts.Alert(fmt.Sprintf("🔋✅ %s battery recovered — BattV %.1fV, SoC %.0f%%.",
			id, battVOr(tel), tel.SoC), "battery_clear")
	}
}

func battVOr(tel driver.Telemetry) float64 {
	if tel.BattV != nil {
		return *tel.BattV
	}
	return 0
}

func modeStrOr(mode string) string {
	if mode == "" {
		return "?"
	}
	return mode
}

// batteryWatchLocked updates the battery-disconnect watchdog for one telemetry
// cycle and returns whether the fault was just raised or just cleared. A cycle
// is suspect when a fault-candidate register went nonzero (inverter LCD error
// with RS485 still alive), or the battery voltage collapsed below the floor
// while the inverter is actually running (load present or AC output up) —
// e.g. the battery MCB tripped. Three suspect cycles latch the fault; three
// healthy cycles clear it again.
func (c *Controller) batteryWatchLocked(s *invState, tel driver.Telemetry) (raised, cleared bool) {
	floor := s.meta.BattVFloor
	if floor <= 0 {
		floor = 40.0
	}
	running := tel.LoadW > 0 || (tel.ACOutV != nil && *tel.ACOutV > 50)
	lowBatt := tel.BattV != nil && *tel.BattV < floor && running
	suspect := lowBatt || len(tel.FaultW) > 0
	if suspect {
		s.battFaultStreak++
		s.battOKStreak = 0
		if !s.battFaultActive && s.battFaultStreak >= 3 {
			s.battFaultActive = true
			raised = true
		}
	} else {
		s.battOKStreak++
		s.battFaultStreak = 0
		if s.battFaultActive && s.battOKStreak >= 3 {
			s.battFaultActive = false
			cleared = true
		}
	}
	return raised, cleared
}

func (c *Controller) applySettings(id string, snap driver.SettingsSnapshot) {
	now := c.nowFn()
	c.mu.Lock()
	s := c.invs[id]
	prevMode := s.prevMode
	prevGear := s.prevGear
	var soc any
	if s.hasSnap {
		soc = s.snap.SoC
	}
	s.hasSet = true
	s.settings = snap
	s.setTS = now
	s.setFails = 0
	s.prevMode = snap.Mode
	if prevMode != "" && snap.Mode != "" && snap.Mode != prevMode {
		// Any observed mode change starts the anti-flap window: rules may not
		// write the opposite mode for ModeLockS. Manual/user writes included —
		// the user always wins; the lock only disciplines automated rules.
		s.lockMode, s.lockTS = snap.Mode, now
	}
	if snap.ChargeGear != nil {
		g := *snap.ChargeGear
		s.prevGear = &g
	}
	c.mu.Unlock()

	if prevMode != "" && snap.Mode != "" && snap.Mode != prevMode {
		rec := map[string]any{"inv": id, "ev": "mode_change", "frm": prevMode, "to": snap.Mode}
		if soc != nil {
			rec["soc"] = soc
		}
		c.Logs.Log(rec)
	}
	if prevGear != nil && snap.ChargeGear != nil && *snap.ChargeGear != *prevGear {
		c.Logs.Log(map[string]any{"inv": id, "ev": "gear_change", "frm": *prevGear, "to": *snap.ChargeGear})
	}
}

// WriteParam validates and writes one parameter via the inverter's driver, updating
// cached settings on success and logging the change.
func (c *Controller) WriteParam(ctx context.Context, invID, key string, value any) (driver.WriteResult, error) {
	s, ok := c.invs[invID]
	if !ok {
		return driver.WriteResult{}, fmt.Errorf("unknown inverter %q", invID)
	}
	res, err := s.drv.WriteParam(ctx, key, value)
	if err != nil {
		return res, err
	}
	// Refresh cached settings snapshot after a write so dashboard reflects new value immediately.
	if snap, serr := s.drv.ReadSettings(ctx); serr == nil {
		c.applySettings(invID, snap)
	}
	c.Logs.Log(map[string]any{
		"ev": "param_write", "inv": invID, "param": key,
		"value": value, "before": res.Before, "after": res.After,
		"verified": res.Verified,
	})
	return res, nil
}

// Refresh forces an immediate telemetry + settings read on one or all inverters.
func (c *Controller) Refresh(ctx context.Context, inv string) map[string]any {
	var targets []string
	if inv == "" || inv == "all" {
		targets = c.InverterIDs()
	} else if c.HasInverter(inv) {
		targets = []string{inv}
	} else {
		return map[string]any{"ok": false, "error": "bad inv"}
	}

	c.refreshMu.Lock()
	wait := float64(c.Cfg.RefreshCooldownS) - c.nowFn().Sub(c.refreshTS).Seconds()
	if wait > 0 {
		c.refreshMu.Unlock()
		return map[string]any{"ok": false, "error": fmt.Sprintf("wait %ds before refreshing again", int(math.Ceil(wait)))}
	}
	c.refreshTS = c.nowFn()
	c.refreshMu.Unlock()

	now := c.nowFn()
	tmin := now.Hour()*60 + now.Minute()
	out := map[string]map[string]bool{}
	var refreshed []string
	for _, id := range targets {
		s := c.invs[id]
		telOK, setOK := false, false
		if tel, err := s.drv.ReadTelemetry(ctx); err == nil {
			c.applyTelemetry(id, tel, tmin)
			telOK = true
		}
		if snap, err := s.drv.ReadSettings(ctx); err == nil {
			c.applySettings(id, snap)
			setOK = true
		}
		if telOK || setOK {
			refreshed = append(refreshed, id)
		}
		out[id] = map[string]bool{"telemetry": telOK, "settings": setOK}
	}
	c.Logs.Log(map[string]any{"ev": "refresh", "inv": inv, "refreshed": refreshed, "results": out, "by": "dashboard"})
	return map[string]any{"ok": true, "refreshed": refreshed, "results": out, "state": c.BuildState()}
}

func (c *Controller) buildRuleContextLocked(s *invState, invID string, now time.Time, sr, ss int, rainy bool, chargeCut float64) rules.Context {
	var socPtr, loadPctPtr, acvPtr *float64
	loadW := 0.0
	if s.hasSnap {
		vSoc := s.snap.SoC
		socPtr = &vSoc
		loadW = s.snap.LoadW
		lp := s.snap.LoadW / s.meta.RatedW * 100.0
		loadPctPtr = &lp
		vAC := s.snap.ACInV
		acvPtr = &vAC
	}
	return rules.Context{
		ModeStr:      s.settings.Mode,
		SoC:          socPtr,
		LoadW:        loadW,
		LoadPct:      loadPctPtr,
		ACV:          acvPtr,
		GridVMin:     c.Cfg.GridVMin,
		Slope:        socSlopeLocked(s),
		Gear:         s.settings.ChargeGear,
		OvernightW:   s.overnightW,
		RecentAvgW:   c.History.RecentAvgLoad(invID, 30, now),
		BankKWh:      s.meta.BankKWh,
		TMin:         now.Hour()*60 + now.Minute(),
		DOW:          rules.PythonWeekday(now),
		SunriseMin:   sr,
		SunsetMin:    ss,
		Rainy:        rainy,
		ChargeCut:    chargeCut,
		InvID:        invID,
		BatteryFault: s.battFaultActive,
	}
}

// seedRuleStreaksLocked rebuilds for_min streaks from the history samples
// right after a restart (once per process, per inverter), so rules that were
// mid-count keep counting instead of restarting from zero.
func (c *Controller) seedRuleStreaksLocked(s *invState, id string, now time.Time, sr, ss int, rainy bool, chargeCut float64) {
	sampleCtx := func(minutesAgo int) (rules.Context, bool) {
		t := now.Add(-time.Duration(minutesAgo) * time.Minute)
		row, ok := c.History.SampleAt(id, t)
		if !ok {
			return rules.Context{}, false
		}
		return c.contextFromSampleLocked(s, id, row, t, sr, ss, rainy, chargeCut), true
	}
	c.Rules.BackfillStreaks(s.ruleState, c.buildRuleContextLocked(s, id, now, sr, ss, rainy, chargeCut), sampleCtx)
	c.Logs.Log(map[string]any{"inv": id, "ev": "rule_streak_backfill"})
}

// contextFromSampleLocked replays a rules.Context from one raw history row
// ([tmin, soc, load_w, pv_w, chg_w, gen_kwh, mode?]). Values the row does not
// carry (grid AC volts, SoC slope) stay unknown so those conditions evaluate
// conservatively, exactly as they would right after a fresh start.
func (c *Controller) contextFromSampleLocked(s *invState, id string, row []any, t time.Time, sr, ss int, rainy bool, chargeCut float64) rules.Context {
	var socPtr, loadPctPtr *float64
	loadW := 0.0
	if v, ok := history.HasFloat(row, 1); ok {
		socPtr = &v
	}
	if v, ok := history.HasFloat(row, 2); ok {
		loadW = v
		lp := v / s.meta.RatedW * 100.0
		loadPctPtr = &lp
	}
	mode, _ := row[6].(string)
	if mode != "" {
		mode = driver.NormalizeMode(mode)
	}
	return rules.Context{
		ModeStr:    mode,
		SoC:        socPtr,
		LoadW:      loadW,
		LoadPct:    loadPctPtr,
		GridVMin:   c.Cfg.GridVMin,
		OvernightW: s.overnightW,
		RecentAvgW: c.History.RecentAvgLoad(id, 30, t),
		BankKWh:    s.meta.BankKWh,
		TMin:       t.Hour()*60 + t.Minute(),
		DOW:        rules.PythonWeekday(t),
		SunriseMin: sr,
		SunsetMin:  ss,
		Rainy:      rainy,
		ChargeCut:  chargeCut,
		InvID:      id,
	}
}

func (c *Controller) mayExecuteLocked(s *invState, now time.Time, execMode string) (bool, string) {
	if !s.caps.SupportsModeWrite {
		return false, "driver_read_only"
	}
	if !s.hasSnap || now.Sub(s.snapTS).Seconds() > float64(c.Cfg.StaleS) {
		return false, "stale_telemetry"
	}
	if s.snap.ACInV < c.Cfg.GridVMin {
		return false, "grid_event"
	}
	if float64(now.Unix())-c.run.LastExec < float64(c.Cfg.ExecCooldownS) {
		return false, "cooldown"
	}
	if c.Cfg.ModeLockS > 0 && s.lockMode != "" && execMode != "" && execMode != s.lockMode &&
		now.Sub(s.lockTS).Seconds() < float64(c.Cfg.ModeLockS) {
		// Anti-flap: a rule may not flip the mode back within ModeLockS of the
		// last observed mode change (any origin — rule, manual, cloud).
		return false, "mode_lock"
	}
	return true, "ok"
}

// DispatchRuleAlert sends a Telegram/channel alert for a triggered rule if its
// per-rule alert toggle is enabled.
func (c *Controller) DispatchRuleAlert(invID string, r rules.Rule, tel driver.Telemetry, text, detail string, executed bool, execMode string, execRes *driver.WriteResult, extras string) bool {
	if !r.AlertEnabled() {
		return false
	}
	rname := r.DisplayName()
	if executed {
		ver := "NOT verified"
		if execRes != nil && execRes.Verified {
			ver = "verified"
		}
		msg := fmt.Sprintf("🔧 Rule '%s' set %s to %s (%s)", rname, invID, driver.NormalizeMode(execMode), ver)
		if extras != "" {
			msg += " — also: " + extras
		}
		c.Alerts.Alert(msg, "exec")
		return true
	}
	if r.ID == "grid_event" {
		c.Alerts.Alert(fmt.Sprintf("⚡ %s OUT - %s: ac %.0fV, SoC %.0f%%, load %.0fW. Rule writes locked.",
			c.Cfg.GridLabel, invID, tel.ACInV, tel.SoC, tel.LoadW), "grid_out")
		return true
	}
	pfx := "🔔 "
	if execMode != "" && !c.IsReal() {
		pfx = "🔔 [SIM] "
	}
	msg := fmt.Sprintf("%sRule '%s' matched %s: %s", pfx, rname, invID, text)
	if detail != "" {
		msg += fmt.Sprintf(" (%s)", detail)
	}
	c.Alerts.Alert(msg, "rule_match")
	return true
}

func (c *Controller) ruleEdgeClear(invID string, prevID string, tel driver.Telemetry) {
	if prevID == "" {
		return
	}
	c.Logs.Log(map[string]any{
		"inv": invID, "rule": "clear", "prev": prevID,
		"soc": tel.SoC, "load_w": tel.LoadW, "ac_v": tel.ACInV,
	})
	if prevID == "grid_event" {
		gr, found := c.Rules.RuleByID("grid_event")
		if !found || gr.AlertEnabled() {
			c.Alerts.Alert(fmt.Sprintf("✅ %s back - %s: ac %.0fV, SoC %.0f%%",
				c.Cfg.GridLabel, invID, tel.ACInV, tel.SoC), "grid_clear")
		}
	}
}

// GridStateLine builds a concise summary string for test alerts.
func (c *Controller) GridStateLine() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	parts := make([]string, 0, len(c.order))
	for _, id := range c.order {
		s := c.invs[id]
		if s.hasSnap {
			parts = append(parts, fmt.Sprintf("%s ac %.0fV SoC %.0f%%", id, s.snap.ACInV, s.snap.SoC))
		} else {
			parts = append(parts, id+" no data yet")
		}
	}
	return strings.Join(parts, ", ")
}

func (c *Controller) sunAndRain(now time.Time) (int, int, bool, float64) {
	gset := c.Rules.Settings()
	sr, err := rules.TokMin(gset.Sunrise, 0, 0)
	if err != nil {
		sr = 5*60 + 25
	}
	ss, err := rules.TokMin(gset.Sunset, 0, 0)
	if err != nil {
		ss = 17*60 + 50
	}
	rainy := false
	mo := int(now.Month())
	for _, m := range gset.RainyMonths {
		if m == mo {
			rainy = true
			break
		}
	}
	cc := gset.ChargeCut
	if cc <= 0 {
		cc = 95
	}
	return sr, ss, rainy, cc
}

// StepOnce runs one complete polling + evaluation + watchdog cycle (also called in tests).
func (c *Controller) StepOnce(ctx context.Context, cycle int, prevTMin *int) {
	now := c.nowFn()
	tmin := now.Hour()*60 + now.Minute()
	if prevTMin != nil && *prevTMin >= 0 && tmin < *prevTMin {
		c.mu.Lock()
		for _, s := range c.invs {
			s.ruleState.Done = map[string]bool{}
		}
		c.mu.Unlock()
	}
	if prevTMin != nil {
		*prevTMin = tmin
	}

	// 1) Telemetry reads for every inverter
	for idx, id := range c.order {
		s := c.invs[id]
		if idx > 0 && c.Cfg.InterPollGapS > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(c.Cfg.InterPollGapS) * time.Second):
			}
		}
		tel, err := s.drv.ReadTelemetry(ctx)
		if err == nil {
			c.applyTelemetry(id, tel, tmin)
		} else {
			c.mu.Lock()
			s.fails++
			fails := s.fails
			c.mu.Unlock()
			c.Logs.Log(map[string]any{"inv": id, "ev": "read_fail", "fails": fails, "err": err.Error()})
			if fails == 5 {
				c.Alerts.Alert(fmt.Sprintf("⚠️ %s telemetry lost (%d failed reads) — check inverter connection", id, fails), "read_fail")
			}
		}
	}

	// 2) Settings reads (staggered across inverters using driver SettingsEveryCycles)
	numInv := len(c.order)
	for idx, id := range c.order {
		s := c.invs[id]
		every := s.caps.SettingsEveryCycles
		if every <= 0 {
			every = 2
		}
		slot := every * numInv
		shouldRead := !s.hasSet || ((cycle-1)%slot == idx*every)
		if !shouldRead {
			continue
		}
		if snap, err := s.drv.ReadSettings(ctx); err == nil {
			c.applySettings(id, snap)
		} else {
			c.mu.Lock()
			s.setFails++
			sf := s.setFails
			c.mu.Unlock()
			if sf%5 == 1 {
				c.Logs.Log(map[string]any{"inv": id, "ev": "set_read_fail", "fails": sf, "err": err.Error()})
			}
		}
	}

	// 3) Evaluate rules per inverter
	sr, ss, rainy, chargeCut := c.sunAndRain(now)
	for _, id := range c.order {
		c.mu.Lock()
		s := c.invs[id]
		if !s.hasSnap {
			c.mu.Unlock()
			continue
		}
		tel := s.snap
		rctx := c.buildRuleContextLocked(s, id, now, sr, ss, rainy, chargeCut)
		if !s.ruleSeeded {
			s.ruleSeeded = true
			c.seedRuleStreaksLocked(s, id, now, sr, ss, rainy, chargeCut)
		}
		matched, detail := c.Rules.Evaluate(s.ruleState, rctx)
		prevID := s.lastRuleID
		prevK := s.lastRuleK
		gear := s.settings.ChargeGear
		mode := s.settings.Mode
		c.mu.Unlock()

		if matched != nil {
			if prevID != "" && prevID != matched.ID {
				c.ruleEdgeClear(id, prevID, tel)
			}
			acts := rules.PlanActions(gear, *matched)
			text := rules.DescribeActions(acts)
			execMode := ""
			var extraActs []rules.PlannedAction
			for _, a := range acts {
				if a.Kind == "set_mode" && execMode == "" {
					execMode = a.Value
				} else {
					extraActs = append(extraActs, a)
				}
			}

			if c.IsReal() && execMode != "" {
				c.mu.Lock()
				okExec, why := c.mayExecuteLocked(s, now, execMode)
				if okExec && execMode == "battery" && s.battFaultActive {
					// Battery is disconnected/faulted — writing "battery" mode
					// would just trip the inverter's error state again.
					okExec, why = false, "battery_fault"
				}
				c.mu.Unlock()
				if okExec {
					res, err := s.drv.SetMode(ctx, execMode)
					if err == nil {
						if snap, serr := s.drv.ReadSettings(ctx); serr == nil {
							c.applySettings(id, snap)
						}
					}
					c.mu.Lock()
					c.run.LastExec = float64(c.nowFn().Unix())
					// Belt-and-braces: the write just happened — arm the anti-flap
					// window even if the follow-up ReadSettings fails.
					s.lockMode, s.lockTS = execMode, c.nowFn()
					if matched.OncePerDay {
						s.ruleState.Done[matched.ID] = true
					}
					s.lastRuleID = matched.ID
					s.lastRuleK = "exec"
					c.mu.Unlock()
					c.saveRun()

					extras := ""
					if len(extraActs) > 0 {
						extras = rules.DescribeActions(extraActs)
					}
					rec := map[string]any{
						"inv": id, "ev": "exec", "rule": matched.ID,
						"name": matched.DisplayName(), "wrote_mode": execMode,
						"result": res, "soc": tel.SoC, "load_w": tel.LoadW, "ac_v": tel.ACInV,
					}
					if extras != "" {
						rec["also"] = extras
					}
					if err != nil {
						rec["err"] = err.Error()
					}
					c.Logs.Log(rec)
					c.DispatchRuleAlert(id, *matched, tel, text, detail, true, execMode, &res, extras)
				} else {
					blk := "blocked:" + why
					if prevID != matched.ID || prevK != blk {
						c.Logs.Log(map[string]any{
							"inv": id, "rule": matched.ID, "name": matched.DisplayName(),
							"blocked": why, "would": text, "detail": detail,
							"soc": tel.SoC, "load_w": tel.LoadW, "ac_v": tel.ACInV,
						})
						c.mu.Lock()
						s.lastRuleID = matched.ID
						s.lastRuleK = blk
						c.mu.Unlock()
					}
				}
			} else {
				if prevID != matched.ID || prevK != "fired" {
					rec := map[string]any{
						"inv": id, "rule": matched.ID, "name": matched.DisplayName(),
						"would": text, "detail": detail, "mode": mode, "gear": gear,
						"soc": tel.SoC, "load_w": tel.LoadW, "ac_v": tel.ACInV,
					}
					c.Logs.Log(rec)
					c.DispatchRuleAlert(id, *matched, tel, text, detail, false, execMode, nil, "")
					c.mu.Lock()
					s.lastRuleID = matched.ID
					s.lastRuleK = "fired"
					c.mu.Unlock()
				}
				if matched.OncePerDay {
					c.mu.Lock()
					s.ruleState.Done[matched.ID] = true
					c.mu.Unlock()
				}
			}
		} else if prevID != "" {
			c.ruleEdgeClear(id, prevID, tel)
			c.mu.Lock()
			s.lastRuleID = ""
			s.lastRuleK = ""
			c.mu.Unlock()
		} else if cycle%30 == 0 {
			c.mu.RLock()
			slope := math.Round(socSlopeLocked(s)*100) / 100
			ow := math.Round(s.overnightW)
			c.mu.RUnlock()
			c.Logs.Log(map[string]any{
				"inv": id, "ev": "hb", "mode": mode, "gear": gear,
				"slope": slope, "overnight_w": ow,
				"soc": tel.SoC, "load_w": tel.LoadW, "ac_v": tel.ACInV,
			})
		}
	}

	// 4) PV drop watch, weekly calibration, history persistence
	pvSamples := make(map[string]pvwatch.Sample, len(c.order))
	c.mu.RLock()
	for _, id := range c.order {
		s := c.invs[id]
		pvSamples[id] = pvwatch.Sample{
			PVV:   s.snap.PVV,
			Fresh: s.hasSnap && now.Sub(s.snapTS).Seconds() <= float64(c.Cfg.StaleS),
		}
	}
	c.mu.RUnlock()
	c.PVWatch.Tick(tmin, sr, ss, pvSamples)
	c.Calib.Tick(now)
	c.History.Tick()
}

// Run starts the alert worker and the blocking controller loop until ctx is canceled.
func (c *Controller) Run(ctx context.Context) {
	c.Alerts.StartWorker()
	gset := c.Rules.Settings()
	now := c.nowFn()
	_, _, rainy, _ := c.sunAndRain(now)
	c.Logs.Log(map[string]any{
		"ev": "start", "real": c.IsReal(), "rainy": rainy,
		"sunrise": gset.Sunrise, "sunset": gset.Sunset,
		"charge_cut": gset.ChargeCut, "rules": len(c.Rules.Rules()),
		"inverters": c.InverterIDs(),
	})

	prevTMin := -1
	cycle := 0
	for {
		cycle++
		c.StepOnce(ctx, cycle, &prevTMin)
		t := time.NewTimer(time.Duration(c.Cfg.CycleS) * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			c.History.Tick()
			return
		case <-t.C:
		}
	}
}

// BuildState produces the complete JSON object returned by GET /state.
func (c *Controller) BuildState() map[string]any {
	now := c.nowFn()
	sr, ss, rainy, chargeCut := c.sunAndRain(now)

	c.mu.RLock()
	invsOut := make(map[string]any, len(c.order))
	ruleStatusOut := make(map[string]any, len(c.order))
	realMode := c.run.Real
	realSince := c.run.RealSince

	for _, id := range c.order {
		s := c.invs[id]
		slope := socSlopeLocked(s)
		ageData := any(nil)
		if s.hasSnap {
			ageData = int(now.Sub(s.snapTS).Seconds())
		}
		ageSet := any(nil)
		if s.hasSet {
			ageSet = int(now.Sub(s.setTS).Seconds())
		}

		// Determine grid_feed and batt_flow from driver's canonical telemetry
		var gridFeed *bool
		var battFlow string
		pvStr := "night"
		if s.hasSnap {
			if s.snap.GridFeed != nil {
				v := *s.snap.GridFeed
				gridFeed = &v
			} else if s.snap.ACInV < c.Cfg.GridVMin {
				v := false
				gridFeed = &v
			} else if s.snap.ACOutV != nil && math.Abs(s.snap.ACInV-*s.snap.ACOutV) <= 4.0 && s.settings.Mode == "mains" {
				v := true
				gridFeed = &v
			} else if s.settings.Mode == "mains" {
				v := true
				gridFeed = &v
			} else if s.settings.Mode != "" {
				v := false
				gridFeed = &v
			}

			isDay := now.Hour()*60+now.Minute() >= sr && now.Hour()*60+now.Minute() <= ss
			pvw := 0.0
			if s.snap.PVW != nil {
				pvw = *s.snap.PVW
			}
			if pvw > 30 {
				pvStr = "charging"
			} else if isDay {
				pvStr = "idle"
			}

			if pvw > 30 && (gridFeed != nil && *gridFeed || pvw > s.snap.LoadW) {
				battFlow = "charge"
			} else if gridFeed != nil && !*gridFeed && s.snap.LoadW > 10 {
				battFlow = "discharge"
			} else if gridFeed != nil && *gridFeed && s.snap.ChargeW != nil && math.Abs(*s.snap.ChargeW) <= battFlowIdleW {
				// Grid feeds the loads and the battery moves no current: idle.
				// Instantaneous power beats the SoC trend — a real discharge that
				// ended minutes ago still keeps the 90-min slope deeply negative
				// (integer-SoC steps exaggerate it). (zean720 I2, 2026-12-05 evening)
				battFlow = "idle"
			} else if len(s.socHist) < 2 {
				battFlow = "warming"
			} else if slope > 0.3 {
				battFlow = "charge"
			} else if slope < -0.3 {
				battFlow = "discharge"
			} else {
				battFlow = "idle"
			}
		}

		var lastRule any
		if s.lastRuleID != "" {
			rname := s.lastRuleID
			if r, ok := c.Rules.RuleByID(s.lastRuleID); ok {
				rname = r.DisplayName()
			}
			lastRule = []string{rname, s.lastRuleK}
		}

		paramsCopy := map[string]any{}
		if s.hasSet && s.settings.Params != nil {
			for k, v := range s.settings.Params {
				paramsCopy[k] = v
			}
		}

		var soc, loadW, acV any
		if s.hasSnap {
			soc = s.snap.SoC
			loadW = s.snap.LoadW
			acV = s.snap.ACInV
		}
		var battV, faultW any
		if s.hasSnap {
			if s.snap.BattV != nil {
				battV = *s.snap.BattV
			}
			if len(s.snap.FaultW) > 0 {
				faultW = s.snap.FaultW
			}
		}
		var modeVal any
		if s.settings.Mode != "" {
			modeVal = s.settings.Mode
		}

		invsOut[id] = map[string]any{
			"id":            id,
			"name":          s.meta.Name,
			"brand":         s.drv.Brand(),
			"rated_w":       s.meta.RatedW,
			"bank_kwh":      s.meta.BankKWh,
			"capabilities":  s.caps,
			"param_defs":    s.paramDefs,
			"mode":          modeVal,
			"gear":          s.settings.ChargeGear,
			"charge_cut":    s.settings.ChargeCut,
			"discharge_cut": s.settings.DischargeCut,
			"back_gate":     s.settings.BackGate,
			"away_gate":     s.settings.AwayGate,
			"params":        paramsCopy,
			"soc":           soc,
			"load_w":        loadW,
			"ac_v":          acV,
			"batt_v":        battV,
			"fault_w":       faultW,
			"batt_fault":    s.battFaultActive,
			"ac_out_v":      s.snap.ACOutV,
			"op_state":      s.snap.OpState,
			"pv_w":          s.snap.PVW,
			"pv_v":          s.snap.PVV,
			"chg_w":         s.snap.ChargeW,
			"gen_kwh":       s.snap.GenKWh,
			"grid_feed":     gridFeed,
			"batt_flow":     battFlow,
			"pv":            pvStr,
			"slope":         math.Round(slope*100) / 100,
			"overnight_w":   math.Round(s.overnightW),
			"data_age_s":    ageData,
			"set_age_s":     ageSet,
			"last_rule":     lastRule,
		}

		if s.hasSnap {
			rctx := c.buildRuleContextLocked(s, id, now, sr, ss, rainy, chargeCut)
			ruleStatusOut[id] = c.Rules.Status(s.ruleState, rctx)
		} else {
			ruleStatusOut[id] = []rules.StatusEntry{}
		}
	}
	c.mu.RUnlock()

	recent := c.Logs.Tail(80)
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}

	return map[string]any{
		"now":          now.Format("2006-01-02T15:04:05"),
		"real":         realMode,
		"real_since":   realSince,
		"rainy":        rainy,
		"grid_label":   c.Cfg.GridLabel,
		"grid_v_min":   c.Cfg.GridVMin,
		"inverter_ids": c.InverterIDs(),
		"inverters":    invsOut,
		"rule_status":  ruleStatusOut,
		"auth_default": c.Auth.View().Default,
		"calib":        c.Calib.View(),
		"recent":       recent,
	}
}
