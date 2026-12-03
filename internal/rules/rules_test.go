package rules

import (
	"path/filepath"
	"strings"
	"testing"
)

func fptr(v float64) *float64 { return &v }
func iptr(v int) *int         { return &v }

func TestRulesEngineCoreAndPerRuleAlerts(t *testing.T) {
	dir := t.TempDir()
	eng := NewEngine(filepath.Join(dir, "rules.json"), 180.0, nil)

	rs := eng.BuildState()
	if len(rs.Rules) != 7 {
		t.Fatalf("expected 7 default rules, got %d", len(rs.Rules))
	}
	if !rs.Rules[0].Alert || rs.Rules[1].Alert {
		t.Fatalf("expected grid_event alert=true and high_load alert=false")
	}

	// TokMin wraparound
	if m, err := TokMin("sunrise+60", 325, 1070); err != nil || m != 385 {
		t.Fatalf("TokMin sunrise+60: %d %v", m, err)
	}
	if m, err := TokMin("sunset-240", 325, 1070); err != nil || m != 830 {
		t.Fatalf("TokMin sunset-240: %d %v", m, err)
	}

	// Grid event wins over everything
	st := NewRuleState()
	ctx := Context{
		ModeStr: "battery", SoC: fptr(40), LoadW: 4000, LoadPct: fptr(80),
		ACV: fptr(0), GridVMin: 180, TMin: 1200, SunriseMin: 325, SunsetMin: 1070,
		Rainy: true, BankKWh: 22, OvernightW: 1000, ChargeCut: 95,
	}
	r, _ := eng.Evaluate(st, ctx)
	if r == nil || r.ID != "grid_event" {
		t.Fatalf("expected grid_event first, got %+v", r)
	}

	// High load requires 5 consecutive minutes
	ctx.ACV = fptr(232)
	ctx.TMin = 720
	for i := 0; i < 4; i++ {
		if r, _ := eng.Evaluate(st, ctx); r != nil {
			t.Fatalf("high_load fired too early on tick %d: %s", i+1, r.ID)
		}
	}
	r, _ = eng.Evaluate(st, ctx)
	if r == nil || r.ID != "high_load" {
		t.Fatalf("expected high_load on 5th tick, got %+v", r)
	}

	// Topup gear proposal when gear=0
	topupRule, _ := eng.RuleByID("topup")
	acts := PlanActions(iptr(0), topupRule)
	if desc := DescribeActions(acts); desc != "set mode → mains + proposal: gear C0 -> C1 (AC charging) needs your approval" {
		t.Fatalf("unexpected topup actions: %s", desc)
	}

	// toggle_alert + save_rule round-trip
	if out := eng.HandleOp(map[string]any{"op": "toggle_alert", "id": "high_load", "alert": true}); out["ok"] != true {
		t.Fatalf("toggle_alert failed: %+v", out)
	}
	hl, _ := eng.RuleByID("high_load")
	if !hl.AlertEnabled() {
		t.Fatal("high_load alert should be true after toggle_alert")
	}
	if out := eng.HandleOp(map[string]any{
		"op": "save_rule",
		"rule": map[string]any{
			"id": "bad_al", "alert": "yes",
			"when":    []any{map[string]any{"type": "grid_out"}},
			"actions": []any{map[string]any{"type": "notify", "message": "x"}},
		},
	}); out["ok"] != false {
		t.Fatalf("expected non-bool alert rejected, got %+v", out)
	}

	// Live Status does not mutate streaks
	before := st.Streak["high_load.1"]
	status := eng.Status(st, ctx)
	if len(status) != 7 || st.Streak["high_load.1"] != before {
		t.Fatal("Status mutated streaks or wrong length")
	}
}

// TestSaveRuleNumericStringPct is a regression test for the dashboard bug where
// the rule editor posted pct as a JSON string ("60"), producing "pct must be 0..200".
func TestSaveRuleNumericStringPct(t *testing.T) {
	dir := t.TempDir()
	eng := NewEngine(filepath.Join(dir, "rules.json"), 180.0, nil)

	// Numeric strings (as posted by a non-coercing client) must now be accepted.
	out := eng.HandleOp(map[string]any{
		"op": "save_rule",
		"rule": map[string]any{
			"id": "high_load2", "name": "High load 2", "enabled": true, "alert": false,
			"when": []any{
				map[string]any{"type": "mode_is", "value": "battery"},
				map[string]any{"type": "load_above_pct", "pct": "60", "for_min": "5"},
			},
			"actions": []any{map[string]any{"type": "set_mode", "value": "mains"}},
		},
	})
	if out["ok"] != true {
		t.Fatalf("save_rule with numeric-string pct rejected: %+v", out)
	}

	// Out-of-range and non-numeric strings must still fail with the same message.
	for _, pct := range []any{"250", "abc", true, []any{60}} {
		out := eng.HandleOp(map[string]any{
			"op": "save_rule",
			"rule": map[string]any{
				"id": "bad_pct", "name": "Bad pct", "enabled": true, "alert": false,
				"when":    []any{map[string]any{"type": "load_above_pct", "pct": pct, "for_min": 5}},
				"actions": []any{map[string]any{"type": "set_mode", "value": "mains"}},
			},
		})
		if out["ok"] != false || out["error"] != "pct must be 0..200" {
			t.Fatalf("pct=%v (%T): expected 'pct must be 0..200' error, got %+v", pct, pct, out)
		}
	}
}

// TestRuleInverterScoping covers the optional per-rule inverters field:
// empty/absent = all inverters, non-empty = only the listed ids.
func TestRuleInverterScoping(t *testing.T) {
	dir := t.TempDir()
	eng := NewEngine(filepath.Join(dir, "rules.json"), 180.0, nil)

	// Remove default rules so evaluation order is deterministic.
	for _, it := range eng.BuildState().Rules {
		if out := eng.HandleOp(map[string]any{"op": "delete", "id": it.ID}); out["ok"] != true {
			t.Fatalf("delete %s: %+v", it.ID, out)
		}
	}

	// Validation: duplicate (after trim) and empty entries are rejected.
	badCases := []struct {
		inverters []any
		wantErr   string
	}{
		{[]any{"I1", " I1 "}, "duplicate inverter 'I1' in inverters"},
		{[]any{"I1", "  "}, "inverters must be a list of inverter ids"},
	}
	for _, tc := range badCases {
		out := eng.HandleOp(map[string]any{
			"op": "save_rule",
			"rule": map[string]any{
				"id": "x", "enabled": true,
				"inverters": tc.inverters,
				"when":      []any{map[string]any{"type": "mode_is", "value": "battery"}},
				"actions":   []any{map[string]any{"type": "notify", "message": "m"}},
			},
		})
		if out["ok"] != false || out["error"] != tc.wantErr {
			t.Fatalf("inverters=%v: expected %q, got %+v", tc.inverters, tc.wantErr, out)
		}
	}

	mk := func(id string, inverters []any) map[string]any {
		r := map[string]any{
			"id": id, "name": id, "enabled": true, "alert": false,
			"when":    []any{map[string]any{"type": "mode_is", "value": "battery"}},
			"actions": []any{map[string]any{"type": "notify", "message": "m"}},
		}
		if inverters != nil {
			r["inverters"] = inverters
		}
		return r
	}
	if out := eng.HandleOp(map[string]any{"op": "save_rule", "rule": mk("i1_only", []any{"I1"})}); out["ok"] != true {
		t.Fatalf("save scoped: %+v", out)
	}
	if out := eng.HandleOp(map[string]any{"op": "save_rule", "rule": mk("any_inv", nil)}); out["ok"] != true {
		t.Fatalf("save unscoped: %+v", out)
	}

	// Scoped rule fires only for the listed inverter; unscoped fires for both.
	fire := func(invID string) string {
		ctx := Context{ModeStr: "battery", GridVMin: 180, InvID: invID}
		m, _ := eng.Evaluate(NewRuleState(), ctx)
		if m == nil {
			return ""
		}
		return m.ID
	}
	if got := fire("I1"); got != "i1_only" { // saved before any_inv, so it matches first
		t.Fatalf("I1: expected scoped i1_only, got %q", got)
	}
	if got := fire("I2"); got != "any_inv" {
		t.Fatalf("I2: expected unscoped any_inv, got %q", got)
	}
	// Legacy/blank context: scoped rule must be skipped, unscoped still fires.
	if got := fire(""); got != "any_inv" {
		t.Fatalf("blank InvID: expected any_inv, got %q", got)
	}

	// Status marks out-of-scope rules instead of evaluating them.
	ctxI2 := Context{ModeStr: "battery", GridVMin: 180, InvID: "I2"}
	for _, e := range eng.Status(NewRuleState(), ctxI2) {
		if e.ID != "i1_only" {
			continue
		}
		if e.Matched || len(e.Conds) != 1 || !strings.Contains(e.Conds[0].Text, "scope: I1") {
			t.Fatalf("out-of-scope status entry wrong: %+v", e)
		}
	}

	// Persisted rule carries the inverters field.
	r, ok := eng.RuleByID("i1_only")
	if !ok || len(r.Inverters) != 1 || r.Inverters[0] != "I1" {
		t.Fatalf("RuleByID i1_only inverters: %+v ok=%v", r, ok)
	}
}

func TestEnergyCoversUsesRecentLoad(t *testing.T) {
	until := map[string]any{"type": "energy_covers", "until": "sunrise+120"}
	// 18:05 -> until 07:25 next day = 13 h; avail = 66% * 22 kWh = 14.52 kWh.
	ctx := Context{
		SoC: ptrF(66), BankKWh: 22, TMin: 18*60 + 5,
		SunriseMin: 5*60 + 25, SunsetMin: 17*60 + 50,
		OvernightW: 1000, RecentAvgW: 3200, InvID: "I2",
	}
	st := &RuleState{}

	// Real recent load (3.2 kW for the last 30 min) -> cannot cover -> false.
	ok, txt := EvalCond(until, st, ctx, "I2:energy_covers")
	if ok {
		t.Fatalf("recent 3200 W must NOT cover until sunrise+120: %s", txt)
	}
	if !strings.Contains(txt, "load 30m ~3200 W") {
		t.Fatalf("status must name the 30-min basis: %s", txt)
	}

	// No recent samples -> falls back to the overnight EWMA (old behavior).
	ctx.RecentAvgW = 0
	ok, txt = EvalCond(until, st, ctx, "I2:energy_covers")
	if !ok {
		t.Fatalf("EWMA fallback 1000 W covers 13 h from 14.52 kWh: %s", txt)
	}
	if !strings.Contains(txt, "overnight ~1000 W") {
		t.Fatalf("status must name the overnight basis: %s", txt)
	}
}

func TestEnergyCoversBatteryFault(t *testing.T) {
	until := map[string]any{"type": "energy_covers", "until": "sunrise+120"}
	// Even a nearly full bank must count as empty while the battery is
	// disconnected — the stale SoC register means nothing then.
	ctx := Context{
		SoC: ptrF(80), BankKWh: 22, TMin: 18*60 + 5,
		SunriseMin: 5*60 + 25, SunsetMin: 17*60 + 50,
		OvernightW: 500, RecentAvgW: 500, InvID: "I2",
		BatteryFault: true,
	}
	ok, txt := EvalCond(until, &RuleState{}, ctx, "I2:energy_covers")
	if ok {
		t.Fatalf("battery fault must fail energy_covers regardless of SoC: %s", txt)
	}
	if !strings.Contains(txt, "battery fault") {
		t.Fatalf("status must name the battery fault: %s", txt)
	}

	// The same numbers without the fault flag evaluate normally (5 kWh load
	// for 13 h = 6.5 kWh needed vs 17.6 kWh available).
	ctx.BatteryFault = false
	if ok, txt = EvalCond(until, &RuleState{}, ctx, "I2:energy_covers"); !ok {
		t.Fatalf("healthy battery with the same numbers must cover: %s", txt)
	}
}

func ptrF(v float64) *float64 { return &v }

func TestBackfillStreaks(t *testing.T) {
	newEng := func(t *testing.T) *Engine {
		dir := t.TempDir()
		eng := NewEngine(filepath.Join(dir, "rules.json"), 180.0, nil)
		for _, it := range eng.BuildState().Rules {
			if out := eng.HandleOp(map[string]any{"op": "delete", "id": it.ID}); out["ok"] != true {
				t.Fatalf("delete %s: %+v", it.ID, out)
			}
		}
		out := eng.HandleOp(map[string]any{"op": "save_rule", "rule": map[string]any{
			"id": "hl", "enabled": true, "alert": false,
			"when": []any{
				map[string]any{"type": "mode_is", "value": "battery"},
				map[string]any{"type": "load_above_pct", "pct": 55, "for_min": 5},
			},
			"actions": []any{map[string]any{"type": "notify", "message": "m"}},
		}})
		if out["ok"] != true {
			t.Fatalf("save hl: %+v", out)
		}
		return eng
	}
	baseCtx := func(mode string, loadPct float64) Context {
		return Context{ModeStr: mode, LoadW: 3000, LoadPct: ptrF(loadPct), GridVMin: 180}
	}
	samples := func(spec map[int][2]any) func(int) (Context, bool) {
		return func(m int) (Context, bool) {
			v, ok := spec[m]
			if !ok {
				return Context{}, false
			}
			return baseCtx(v[0].(string), v[1].(float64)), true
		}
	}

	t.Run("full streak capped at for_min and fires immediately", func(t *testing.T) {
		eng := newEng(t)
		st := NewRuleState()
		// 6 qualifying minutes (m=1..6), then a gap: 6 counts but for_min=5.
		eng.BackfillStreaks(st, baseCtx("battery", 66), samples(map[int][2]any{
			1: {"battery", 66.0}, 2: {"battery", 66.0}, 3: {"battery", 66.0},
			4: {"battery", 66.0}, 5: {"battery", 66.0}, 6: {"battery", 66.0},
		}))
		if got := st.Streak["hl.1"]; got != 5 {
			t.Fatalf("hl.1 = %d, want 5 (capped at for_min)", got)
		}
		if _, ok := st.Streak["hl.0"]; ok {
			t.Fatal("mode_is cond must not get a streak key")
		}
		r, _ := eng.Evaluate(st, baseCtx("battery", 66))
		if r == nil || r.ID != "hl" {
			t.Fatalf("rule should match immediately after backfill, got %+v", r)
		}
	})

	t.Run("downtime gap truncates the streak", func(t *testing.T) {
		eng := newEng(t)
		st := NewRuleState()
		eng.BackfillStreaks(st, baseCtx("battery", 66), samples(map[int][2]any{
			1: {"battery", 66.0}, 2: {"battery", 66.0}, // m=3 missing (downtime)
		}))
		if got := st.Streak["hl.1"]; got != 2 {
			t.Fatalf("hl.1 = %d, want 2 (walk stops at the gap)", got)
		}
	})

	t.Run("failing first condition freezes later ones", func(t *testing.T) {
		eng := newEng(t)
		st := NewRuleState()
		// m=1 qualifies; m=2..6 are mains so cond0 fails and cond1 freezes at 1.
		eng.BackfillStreaks(st, baseCtx("battery", 66), samples(map[int][2]any{
			1: {"battery", 66.0}, 2: {"mains", 66.0}, 3: {"mains", 66.0},
			4: {"mains", 66.0}, 5: {"mains", 66.0}, 6: {"mains", 66.0},
		}))
		if got := st.Streak["hl.1"]; got != 1 {
			t.Fatalf("hl.1 = %d, want 1 (frozen while mode_is fails)", got)
		}
	})

	t.Run("low load minutes reset like a live evaluation", func(t *testing.T) {
		eng := newEng(t)
		st := NewRuleState()
		eng.BackfillStreaks(st, baseCtx("battery", 66), samples(map[int][2]any{
			1: {"battery", 40.0}, 2: {"battery", 66.0}, 3: {"battery", 66.0},
			4: {"battery", 66.0}, 5: {"battery", 66.0}, 6: {"battery", 66.0},
		}))
		if got := st.Streak["hl.1"]; got != 5 {
			t.Fatalf("hl.1 = %d, want 5 (only m=2..6 qualify)", got)
		}
	})

	t.Run("done and non-for_min rules skipped, nothing logged", func(t *testing.T) {
		eng := newEng(t)
		out := eng.HandleOp(map[string]any{"op": "save_rule", "rule": map[string]any{
			"id": "done_r", "enabled": true, "alert": false, "once_per_day": true,
			"when":    []any{map[string]any{"type": "load_above_pct", "pct": 90, "for_min": 3}},
			"actions": []any{map[string]any{"type": "notify", "message": "m"}},
		}})
		if out["ok"] != true {
			t.Fatalf("save done_r: %+v", out)
		}
		st := NewRuleState()
		st.Done["done_r"] = true
		eng.BackfillStreaks(st, baseCtx("battery", 66), samples(map[int][2]any{
			1: {"battery", 66.0}, 2: {"battery", 95.0},
		}))
		if _, ok := st.Streak["done_r.0"]; ok {
			t.Fatal("once-per-day done rule must be skipped")
		}
		if got := st.Streak["hl.1"]; got != 2 {
			t.Fatalf("hl.1 = %d, want 2", got)
		}
	})
}
