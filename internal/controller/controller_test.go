package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/energon-solar/energon/drivers/mock"
	_ "github.com/energon-solar/energon/drivers/zamdon"
	"github.com/energon-solar/energon/internal/config"
	"github.com/energon-solar/energon/pkg/driver"
)

func fakeEybondServer() *httptest.Server {
	regs4000 := make([]int, 32)
	regs4000[0x00] = 0x0103 // battery mode, battery_type=1
	regs4000[0x18] = 0      // C0
	regs4000[0x1E] = (95 << 8) | 20
	regs4000[0x1F] = (50 << 8) | 30

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 4 && parts[0] == "read" {
			if strings.HasSuffix(strings.ToLower(parts[2]), "3000") {
				words := make([]int, 22)
				words[0] = 2280 // 228.0 V AC-in
				words[1] = 2295 // 229.5 V AC-out
				words[5] = 1120 // 1120 W load
				words[10] = 3   // Battery carrying load (GridFeed=false)
				words[13] = 42  // 42% SoC
				words[14] = 532 // 53.2 V batt
				words[16] = 150 // 15.0 A
				words[18] = 740 // 74.0 V PV
				words[19] = 1234
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": words})
				return
			}
			if strings.HasSuffix(strings.ToLower(parts[2]), "4000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": regs4000})
				return
			}
		}
		if len(parts) >= 4 && parts[0] == "write" {
			var addr, val int
			_, _ = fmt.Sscanf(strings.TrimPrefix(strings.ToLower(parts[2]), "0106"), "%x", &addr)
			_, _ = fmt.Sscanf(parts[3], "%x", &val)
			if addr >= 0x4000 && addr < 0x4020 {
				regs4000[addr-0x4000] = val
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		http.NotFound(w, r)
	}))
}

func TestMultiBrandControllerAndRuleAlerts(t *testing.T) {
	relay := fakeEybondServer()
	defer relay.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.GridLabel = "PLN grid"
	cfg.ExecCooldownS = 900
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "I1",
			Name:    "Zamdon Main",
			Brand:   "zamdon_eybond",
			RatedW:  5000,
			BankKWh: 10.0,
			Config:  json.RawMessage(fmt.Sprintf(`{"relay_url":%q,"device_id":"1"}`, relay.URL)),
		},
		{
			ID:      "MOCK1",
			Name:    "Simulated Garage",
			Brand:   "mock",
			RatedW:  3000,
			BankKWh: 5.0,
			Config:  json.RawMessage(`{"initial_mode":"battery","initial_soc":25,"base_load_w":600,"supports_charge_gear":false}`),
		},
	}

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	c.nowFn = func() time.Time { return now }

	// Step once in simulation mode
	prev := -1
	c.StepOnce(context.Background(), 1, &prev)

	st := c.BuildState()
	ids := st["inverter_ids"].([]string)
	if len(ids) != 2 || ids[0] != "I1" || ids[1] != "MOCK1" {
		t.Fatalf("unexpected inverter_ids: %v", ids)
	}
	invs := st["inverters"].(map[string]any)
	i1 := invs["I1"].(map[string]any)
	m1 := invs["MOCK1"].(map[string]any)
	if i1["brand"] != "zamdon_eybond" || m1["brand"] != "mock" {
		t.Fatalf("unexpected brands: I1=%v MOCK1=%v", i1["brand"], m1["brand"])
	}
	if len(i1["param_defs"].([]driver.ParamDef)) != 23 {
		t.Fatalf("expected 23 zamdon param_defs, got %d", len(i1["param_defs"].([]driver.ParamDef)))
	}
	if m1["capabilities"].(driver.Capabilities).SupportsChargeGear {
		t.Fatal("expected MOCK1 supports_charge_gear=false")
	}

	// Replace rules with one muted rule and one alerting rule
	c.Rules.HandleOp(map[string]any{
		"op": "save_rule",
		"rule": map[string]any{
			"id":      "low_soc_alert",
			"name":    "Low SoC Test",
			"enabled": true,
			"alert":   true,
			"when":    []map[string]any{{"type": "soc_below", "pct": 30}},
			"actions": []map[string]any{{"type": "set_mode", "value": "mains"}},
		},
	})
	// Move it to the top so it wins on MOCK1 (SoC ~25%)
	for i := 0; i < 10; i++ {
		c.Rules.HandleOp(map[string]any{"op": "move", "id": "low_soc_alert", "dir": "up"})
	}

	// Enable Telegram channel config so Alert() returns true (no worker started, checks queue/enqueue)
	c.Alerts.HandleOp(map[string]any{
		"op": "save",
		"config": map[string]any{
			"events": map[string]any{"rule_match": true, "exec": true},
			"channels": map[string]any{
				"telegram": map[string]any{"enabled": true, "token": "111:AAA", "chat_id": "222"},
			},
		},
	}, "")

	// Enable Real mode and run a step: MOCK1 (SoC ~25%) should execute set_mode -> mains!
	c.SetReal(true)
	now = now.Add(time.Minute)
	c.StepOnce(context.Background(), 2, &prev)

	st2 := c.BuildState()
	m1After := st2["inverters"].(map[string]any)["MOCK1"].(map[string]any)
	if m1After["mode"] != "mains" {
		t.Fatalf("expected MOCK1 mode to flip to mains in real mode, got %v", m1After["mode"])
	}

	// WriteParam on Zamdon I1 (charge_cut 95 -> 90) verifies by re-read and updates state
	res, err := c.WriteParam(context.Background(), "I1", "charge_cut", 90)
	if err != nil || !res.Verified || res.After != 90 {
		t.Fatalf("WriteParam charge_cut failed: res=%+v err=%v", res, err)
	}
	st3 := c.BuildState()
	i1After := st3["inverters"].(map[string]any)["I1"].(map[string]any)
	if *i1After["charge_cut"].(*int) != 90 {
		t.Fatalf("expected cached I1 charge_cut=90, got %v", i1After["charge_cut"])
	}

	// Refresh cooldown check
	r1 := c.Refresh(context.Background(), "all")
	if r1["ok"] != true {
		t.Fatalf("first refresh failed: %+v", r1)
	}
	r2 := c.Refresh(context.Background(), "all")
	if r2["ok"] != false {
		t.Fatalf("second immediate refresh should hit cooldown: %+v", r2)
	}
}

func TestRuleStreakBackfillOnRestart(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().Round(time.Minute)
	tminNow := base.Hour()*60 + base.Minute()
	if tminNow < 8 {
		t.Skip("too close to midnight for same-day backfill rows")
	}

	// rules.json with a single high_load rule (mode battery + load >= 30% for 5 min)
	// so evaluation order is deterministic. 30% (900 W) sits below the mock
	// driver's all-hours load floor (base*0.5 = 33.3% of rated), so the live
	// evaluation never resets the backfilled streak regardless of test time.
	rulesJSON := `{"settings":{"sunrise":"05:25","sunset":"17:50","rainy_months":[11,12,1,2,3],"charge_cut":95},
"rules":[{"id":"high_load","name":"High load","enabled":true,"alert":false,
"when":[{"type":"mode_is","value":"battery"},{"type":"load_above_pct","pct":30,"for_min":5}],
"actions":[{"type":"set_mode","value":"mains"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), []byte(rulesJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	// History: 6 one-minute battery samples at 66% load ending 1 min before `base`
	// — exactly what a restart in the middle of a high_load streak looks like.
	histDir := filepath.Join(dir, "history")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	today := base.Format("2006-01-02")
	rows := make([][]any, 0, 6)
	for i := 6; i >= 1; i-- {
		rows = append(rows, []any{float64(tminNow - i), 42.0, 2000.0, 0.0, 0.0, 100.0, "battery"})
	}
	dayFile, _ := json.Marshal(map[string]any{"day": today, "rows": map[string][][]any{"M1": rows}})
	if err := os.WriteFile(filepath.Join(histDir, today+".json"), dayFile, 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.ExecCooldownS = 900
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "M1",
			Name:    "Mock Battery",
			Brand:   "mock",
			RatedW:  3000,
			BankKWh: 5.0,
			Config:  json.RawMessage(`{"initial_mode":"battery","initial_soc":42,"base_load_w":2000,"supports_charge_gear":false}`),
		},
	}

	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	c.nowFn = func() time.Time { return base }

	prev := -1
	c.StepOnce(context.Background(), 1, &prev)

	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.invs["M1"]
	if !s.ruleSeeded {
		t.Fatal("ruleSeeded flag not set after first cycle")
	}
	if got := s.ruleState.Streak["high_load.1"]; got < 5 {
		t.Fatalf("high_load.1 streak = %d, want >= 5 seeded from history", got)
	}
	if s.lastRuleID != "high_load" {
		t.Fatalf("rule should match immediately after restart, lastRuleID=%q", s.lastRuleID)
	}
}

func TestBatteryFaultWatchdog(t *testing.T) {
	// Telemetry words shared with the fake relay so the test can flip the
	// battery voltage / fault registers between controller cycles.
	words := make([]int, 22)
	words[0] = 2280
	words[1] = 2295
	words[5] = 1120
	words[10] = 3
	words[13] = 42
	words[14] = 532 // 53.2 V — healthy
	regs4000 := make([]int, 32)
	regs4000[0x00] = 0x0103
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 4 && parts[0] == "read" {
			if strings.HasSuffix(strings.ToLower(parts[2]), "3000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": words})
				return
			}
			if strings.HasSuffix(strings.ToLower(parts[2]), "4000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": regs4000})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "I1",
			Name:    "Zamdon Main",
			Brand:   "zamdon_eybond",
			RatedW:  5000,
			BankKWh: 10.0,
			Config:  json.RawMessage(fmt.Sprintf(`{"relay_url":%q,"device_id":"1"}`, relay.URL)),
		},
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.Local)
	c.nowFn = func() time.Time { return now }

	state := func() map[string]any {
		st := c.BuildState()
		return st["inverters"].(map[string]any)["I1"].(map[string]any)
	}
	logContains := func(ev string) bool {
		b, rerr := os.ReadFile(filepath.Join(dir, "shadow.jsonl"))
		return rerr == nil && strings.Contains(string(b), `"`+ev+`"`)
	}
	ctx := context.Background()
	prev := -1

	// Healthy cycle: no fault, battery voltage surfaced.
	c.StepOnce(ctx, 1, &prev)
	inv := state()
	if inv["batt_fault"].(bool) {
		t.Fatal("healthy telemetry must not latch battery_fault")
	}
	if v, ok := inv["batt_v"].(float64); !ok || v != 53.2 {
		t.Fatalf("batt_v = %v, want 53.2", inv["batt_v"])
	}
	if inv["fault_w"] != nil {
		t.Fatalf("fault_w = %v, want nil when healthy", inv["fault_w"])
	}

	// MCB trip: battery voltage collapses while the load keeps running.
	words[14] = 120 // 12.0 V
	c.StepOnce(ctx, 2, &prev)
	if state()["batt_fault"].(bool) {
		t.Fatal("one suspect cycle must not latch yet")
	}
	c.StepOnce(ctx, 3, &prev)
	if state()["batt_fault"].(bool) {
		t.Fatal("two suspect cycles must not latch yet")
	}
	c.StepOnce(ctx, 4, &prev)
	inv = state()
	if !inv["batt_fault"].(bool) {
		t.Fatal("three suspect cycles must latch battery_fault")
	}
	if v, _ := inv["batt_v"].(float64); v != 12.0 {
		t.Fatalf("batt_v = %v, want 12.0", inv["batt_v"])
	}
	if !logContains("battery_fault") {
		t.Fatal("battery_fault event missing from shadow.jsonl")
	}

	// Recovery: three clean cycles to clear the latch.
	words[14] = 532
	c.StepOnce(ctx, 5, &prev)
	c.StepOnce(ctx, 6, &prev)
	if !state()["batt_fault"].(bool) {
		t.Fatal("two clean cycles must not clear yet")
	}
	c.StepOnce(ctx, 7, &prev)
	if state()["batt_fault"].(bool) {
		t.Fatal("fault must clear after three clean cycles")
	}
	if !logContains("battery_fault_clear") {
		t.Fatal("battery_fault_clear event missing from shadow.jsonl")
	}
}

func TestBatteryFaultBlocksBatteryModeWrite(t *testing.T) {
	words := make([]int, 22)
	words[0] = 2280
	words[1] = 2295
	words[5] = 1120
	words[10] = 3
	words[13] = 42
	words[14] = 532
	regs4000 := make([]int, 32)
	regs4000[0x00] = 0x0101 // currently mains
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 4 && parts[0] == "read" {
			if strings.HasSuffix(strings.ToLower(parts[2]), "3000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": words})
				return
			}
			if strings.HasSuffix(strings.ToLower(parts[2]), "4000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": regs4000})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	dir := t.TempDir()
	// Rule that switches to battery when load is high — it must stay blocked
	// while the battery-fault latch is active.
	rulesJSON := `{"settings":{"sunrise":"05:25","sunset":"17:50","rainy_months":[11,12,1,2,3],"charge_cut":95},
"rules":[{"id":"to_batt","name":"To battery","enabled":true,"alert":false,
"when":[{"type":"load_above_pct","pct":10}],
"actions":[{"type":"set_mode","value":"battery"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), []byte(rulesJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.ExecCooldownS = 0
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "I1",
			Name:    "Zamdon Main",
			Brand:   "zamdon_eybond",
			RatedW:  5000,
			BankKWh: 10.0,
			Config:  json.RawMessage(fmt.Sprintf(`{"relay_url":%q,"device_id":"1"}`, relay.URL)),
		},
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	c.SetReal(true)
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.Local)
	c.nowFn = func() time.Time { return now }

	// Force the watchdog into the latched fault state directly.
	c.mu.Lock()
	c.invs["I1"].battFaultActive = true
	c.mu.Unlock()

	ctx := context.Background()
	prev := -1
	c.StepOnce(ctx, 1, &prev)

	// The rule matches (load 1120 W = 22% > 10%), but the write must be blocked.
	if regs4000[0x00] != 0x0101 {
		t.Fatalf("battery-mode write executed while battery_fault active: regs4000[0]=%04x", regs4000[0x00])
	}
	c.mu.RLock()
	k := c.invs["I1"].lastRuleK
	c.mu.RUnlock()
	if k != "blocked:battery_fault" {
		t.Fatalf("lastRuleK = %q, want blocked:battery_fault", k)
	}
}

// TestBattFlowIdleOverridesSoCSlope replays the zean720 I2 incident (2026-12-05
// evening): a genuine battery discharge ended minutes ago, the grid took over
// and the SoC went flat — but the 90-minute slope window still holds the drop,
// so the trend says "discharging" while the battery physically moves no
// current. Instantaneous power (grid feeding, charge ≈ 0 A) must win.
func TestBattFlowIdleOverridesSoCSlope(t *testing.T) {
	words := make([]int, 22)
	words[0] = 2280 // 228.0 V AC-in
	words[1] = 2295
	words[5] = 400 // 400 W load
	words[10] = 1  // grid feeding the loads (GridFeed=true)
	words[14] = 532
	words[16] = 0 // 0.0 A battery charge current → ChargeW = 0 W
	words[18] = 0 // no PV (night)
	regs4000 := make([]int, 32)
	regs4000[0x00] = 0x0103
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 4 && parts[0] == "read" {
			if strings.HasSuffix(strings.ToLower(parts[2]), "3000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": words})
				return
			}
			if strings.HasSuffix(strings.ToLower(parts[2]), "4000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": regs4000})
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "I2",
			Name:    "Zamdon I2",
			Brand:   "zamdon_eybond",
			RatedW:  5000,
			BankKWh: 10.0,
			Config:  json.RawMessage(fmt.Sprintf(`{"relay_url":%q,"device_id":"1"}`, relay.URL)),
		},
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	now := time.Date(2026, 12, 5, 19, 0, 0, 0, time.Local)
	c.nowFn = func() time.Time { return now }

	ctx := context.Background()
	prev := -1
	// Real discharge 60% → 48% over 30 min, then the grid takes over and the
	// SoC stays flat for another 15 minutes (integer-quantized SoC, like live).
	socSeq := []int{60, 58, 56, 54, 52, 50, 48, 48, 48, 48}
	for i, soc := range socSeq {
		words[13] = soc
		c.StepOnce(ctx, i+1, &prev)
		now = now.Add(5 * time.Minute)
	}

	// The trend is still deeply negative — the old chain would say "discharge".
	c.mu.RLock()
	slope := socSlopeLocked(c.invs["I2"])
	c.mu.RUnlock()
	if slope > -0.3 {
		t.Fatalf("test setup: slope = %v, want < -0.3 to exercise the stale trend", slope)
	}

	inv := c.BuildState()["inverters"].(map[string]any)["I2"].(map[string]any)
	if inv["batt_flow"] != "idle" {
		t.Fatalf("batt_flow = %v with grid feeding and 0 A charge, want idle", inv["batt_flow"])
	}
}

// TestModeFlapLock verifies the anti-flap window: any observed mode change
// (rule write, manual dashboard write, cloud write) arms a ModeLockS window in
// which rules may not write the opposite mode. Same-mode rule writes stay
// allowed, the window expires into normal operation, and a later manual flip
// re-arms the lock over an earlier rule-armed one (the user always wins).
func TestModeFlapLock(t *testing.T) {
	words := make([]int, 22)
	words[0] = 2280
	words[1] = 2295
	words[5] = 400
	words[10] = 1
	words[13] = 60
	words[14] = 532
	regs4000 := make([]int, 32)
	regs4000[0x00] = 0x0103 // battery
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) >= 4 && parts[0] == "read" {
			if strings.HasSuffix(strings.ToLower(parts[2]), "3000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": words})
				return
			}
			if strings.HasSuffix(strings.ToLower(parts[2]), "4000") {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "regs": regs4000})
				return
			}
		}
		if len(parts) >= 4 && parts[0] == "write" {
			var addr, val int
			_, _ = fmt.Sscanf(strings.TrimPrefix(strings.ToLower(parts[2]), "0106"), "%x", &addr)
			_, _ = fmt.Sscanf(parts[3], "%x", &val)
			if addr >= 0x4000 && addr < 0x4020 {
				regs4000[addr-0x4000] = val
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	dir := t.TempDir()
	rulesJSON := `{"settings":{"sunrise":"05:25","sunset":"17:50","rainy_months":[11,12,1,2,3],"charge_cut":95},
"rules":[{"id":"to_batt","name":"To battery","enabled":true,"alert":false,
"when":[{"type":"mode_is","value":"mains"}],
"actions":[{"type":"set_mode","value":"battery"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), []byte(rulesJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.DataDir = dir
	cfg.ExecCooldownS = 0 // isolate the mode lock from the global cooldown
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:      "I2",
			Name:    "Zamdon I2",
			Brand:   "zamdon_eybond",
			RatedW:  5000,
			BankKWh: 10.0,
			Config:  json.RawMessage(fmt.Sprintf(`{"relay_url":%q,"device_id":"1"}`, relay.URL)),
		},
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatalf("New controller: %v", err)
	}
	c.SetReal(true)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.Local)
	c.nowFn = func() time.Time { return now }

	lastK := func() string {
		c.mu.RLock()
		defer c.mu.RUnlock()
		return c.invs["I2"].lastRuleK
	}
	modeReg := func() int { return regs4000[0x00] }

	ctx := context.Background()
	prev := -1

	// 1) Baseline cycle: first settings read, no prior mode — no lock armed.
	c.StepOnce(ctx, 1, &prev)

	// 2) Manual/external mode flip battery → mains: arms the lock (user wins).
	now = now.Add(time.Minute)
	regs4000[0x00] = 0x0101
	c.StepOnce(ctx, 3, &prev) // zamdon reads settings on odd cycles

	// 3) Within the window the opposite-mode rule write must be blocked.
	now = now.Add(time.Minute)
	c.StepOnce(ctx, 5, &prev)
	if modeReg() != 0x0101 {
		t.Fatalf("rule wrote battery mode while mode_lock active: regs4000[0]=%04x", modeReg())
	}
	if k := lastK(); k != "blocked:mode_lock" {
		t.Fatalf("lastRuleK = %q, want blocked:mode_lock", k)
	}

	// 4) After the window expires the same rule executes normally.
	now = now.Add(3700 * time.Second)
	c.StepOnce(ctx, 7, &prev)
	if modeReg() != 0x0103 {
		t.Fatalf("rule write after lock expiry missing: regs4000[0]=%04x, want 0x0103", modeReg())
	}
	if k := lastK(); k != "exec" {
		t.Fatalf("lastRuleK = %q, want exec", k)
	}

	// 5) Manual flip back to mains re-arms the lock over the rule-armed one:
	//    the battery rule is blocked again even though a rule exec just happened.
	now = now.Add(time.Minute)
	regs4000[0x00] = 0x0101
	c.StepOnce(ctx, 9, &prev)
	if modeReg() != 0x0101 {
		t.Fatalf("manual flip lost: regs4000[0]=%04x, want 0x0101", modeReg())
	}
	if k := lastK(); k != "blocked:mode_lock" {
		t.Fatalf("lastRuleK = %q after manual re-arm, want blocked:mode_lock", k)
	}
}
