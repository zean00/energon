// Package rules implements energon's hot-reloadable policy engine (rules.json),
// 100% compatible with shadow_controller.py's rule format plus per-rule alert flags.
package rules

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

var (
	DOWs      = []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
	CondTypes = []string{
		"dow_is", "energy_covers", "forecast_soc_below", "gear_is", "grid_out",
		"load_above_pct", "load_below_pct", "mode_is", "rainy_season",
		"slope_above", "soc_above", "soc_below", "time_between",
	}
	ActionTypes = []string{"notify", "propose", "propose_gear", "set_mode"}
	idRe        = regexp.MustCompile(`^[a-z0-9_]{1,24}$`)
	tokRe       = regexp.MustCompile(`^(sunrise|sunset)([+-]\d+)?$|^(\d{1,2}):([0-5]\d)$`)
	hhmmRe      = regexp.MustCompile(`^(\d{1,2}):([0-5]\d)$`)
)

// Settings holds global rule timing/season settings inside rules.json.
type Settings struct {
	Sunrise     string  `json:"sunrise"`
	Sunset      string  `json:"sunset"`
	RainyMonths []int   `json:"rainy_months"`
	ChargeCut   float64 `json:"charge_cut"`
}

// Rule is one prioritized policy entry in rules.json.
type Rule struct {
	ID         string           `json:"id"`
	Name       string           `json:"name,omitempty"`
	Enabled    *bool            `json:"enabled"`
	Alert      *bool            `json:"alert,omitempty"`
	OncePerDay bool             `json:"once_per_day,omitempty"`
	Inverters  []string         `json:"inverters,omitempty"` // empty/absent = applies to ALL inverters
	When       []map[string]any `json:"when"`
	Actions    []map[string]any `json:"actions"`
}

// InScope reports whether this rule applies to inverter invID.
// Rules without an explicit inverters list apply to every inverter.
func (r Rule) InScope(invID string) bool {
	if len(r.Inverters) == 0 {
		return true
	}
	for _, id := range r.Inverters {
		if id == invID {
			return true
		}
	}
	return false
}

// IsEnabled returns true unless explicitly set to false.
func (r Rule) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// AlertEnabled returns the per-rule alert flag (legacy rules without the field
// default to true only for grid_event).
func (r Rule) AlertEnabled() bool {
	if r.Alert != nil {
		return *r.Alert
	}
	return r.ID == "grid_event"
}

// DisplayName returns Name if non-empty, otherwise ID.
func (r Rule) DisplayName() string {
	if r.Name != "" {
		return r.Name
	}
	return r.ID
}

// File is the JSON structure persisted to rules.json.
type File struct {
	Settings Settings `json:"settings"`
	Rules    []Rule   `json:"rules"`
}

// RuleState tracks per-inverter condition streaks and once-per-day completion.
type RuleState struct {
	Streak map[string]int  `json:"streak"`
	Done   map[string]bool `json:"done"`
}

// NewRuleState creates an initialized RuleState.
func NewRuleState() *RuleState {
	return &RuleState{
		Streak: map[string]int{},
		Done:   map[string]bool{},
	}
}

// Context holds the normalized per-inverter values passed to rule evaluation.
type Context struct {
	ModeStr    string
	SoC        *float64
	LoadW      float64
	LoadPct    *float64
	ACV        *float64
	GridVMin   float64
	Slope      float64
	Gear       *int
	OvernightW float64
	RecentAvgW float64 // mean load over the last ~30 min (0 = unknown); energy_covers prefers this
	BankKWh    float64
	TMin       int
	DOW        int // Mon=0 .. Sun=6 (matches Python datetime.weekday)
	SunriseMin int
	SunsetMin  int
	Rainy      bool
	ChargeCut  float64
	InvID      string // inverter the context belongs to ("" in legacy/tests)
	// BatteryFault is true when the controller watchdog believes the battery
	// is unavailable (disconnected / MCB tripped: voltage collapsed while
	// running, or a fault register went nonzero). Zero value = OK, so legacy
	// callers and tests that never set it keep the old behavior.
	BatteryFault bool
}

// PlannedAction is one resolved action ready for execution or description.
type PlannedAction struct {
	Kind  string // "set_mode" | "propose" | "notify"
	Value string // canonical mode ("mains"|"battery") for set_mode, or text
}

// CondStatus is one condition's pass/fail status in the dashboard "why?" view.
type CondStatus struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

// StatusEntry is one rule's live evaluation snapshot for one inverter.
type StatusEntry struct {
	ID      string       `json:"id"`
	Enabled bool         `json:"enabled"`
	Done    bool         `json:"done"`
	Matched bool         `json:"matched"`
	Conds   []CondStatus `json:"conds"`
	Would   string       `json:"would,omitempty"`
	NextAt  string       `json:"next_at,omitempty"`
}

// RuleSummaryItem is one entry returned by GET /rules.
type RuleSummaryItem struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Alert   bool   `json:"alert"`
	Once    bool   `json:"once"`
	Summary string `json:"summary"`
	Raw     Rule   `json:"raw"`
}

// StateResponse is the full payload returned by GET /rules.
type StateResponse struct {
	Settings    Settings          `json:"settings"`
	Rules       []RuleSummaryItem `json:"rules"`
	Example     Rule              `json:"example"`
	CondTypes   []string          `json:"cond_types"`
	ActionTypes []string          `json:"action_types"`
	TimeTokens  string            `json:"time_tokens"`
	Note        string            `json:"note"`
}

func boolPtr(b bool) *bool { return &b }

// normalizeInverters trims entries, drops empties, dedupes, and preserves order.
func normalizeInverters(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// PythonWeekday converts Go's time.Weekday (Sun=0) to Python's (Mon=0..Sun=6).
func PythonWeekday(t time.Time) int {
	return (int(t.Weekday()) + 6) % 7
}

// DefaultFile returns the standard starter policy matching shadow_controller.py.
func DefaultFile() File {
	return File{
		Settings: Settings{
			Sunrise:     "05:25",
			Sunset:      "17:50",
			RainyMonths: []int{11, 12, 1, 2, 3},
			ChargeCut:   95,
		},
		Rules: []Rule{
			{
				ID: "grid_event", Name: "Grid out alert", Enabled: boolPtr(true), Alert: boolPtr(true),
				When:    []map[string]any{{"type": "grid_out"}},
				Actions: []map[string]any{{"type": "notify", "message": "grid out - alert; all writes are locked"}},
			},
			{
				ID: "high_load", Name: "High load → mains", Enabled: boolPtr(true), Alert: boolPtr(false),
				When: []map[string]any{
					{"type": "mode_is", "value": "battery"},
					{"type": "load_above_pct", "pct": float64(70), "for_min": float64(5)},
				},
				Actions: []map[string]any{{"type": "set_mode", "value": "mains"}},
			},
			{
				ID: "load_exit", Name: "Load settled → battery", Enabled: boolPtr(true), Alert: boolPtr(false),
				When: []map[string]any{
					{"type": "mode_is", "value": "mains"},
					{"type": "load_below_pct", "pct": float64(40), "for_min": float64(10)},
				},
				Actions: []map[string]any{{"type": "set_mode", "value": "battery"}},
			},
			{
				ID: "resume", Name: "Solar covers → battery", Enabled: boolPtr(true), Alert: boolPtr(false),
				When: []map[string]any{
					{"type": "mode_is", "value": "mains"},
					{"type": "time_between", "start": "sunrise+60", "end": "sunset-60"},
					{"type": "slope_above", "pct": float64(1.0)},
					{"type": "soc_below", "pct": float64(95)},
				},
				Actions: []map[string]any{{"type": "set_mode", "value": "battery"}},
			},
			{
				ID: "topup", Name: "Top-up before sunset", Enabled: boolPtr(true), Alert: boolPtr(false), OncePerDay: true,
				When: []map[string]any{
					{"type": "time_between", "start": "sunset-240", "end": "sunset-200"},
					{"type": "forecast_soc_below", "pct": float64(90)},
				},
				Actions: []map[string]any{
					{"type": "set_mode", "value": "mains"},
					{"type": "propose_gear", "value": float64(1)},
				},
			},
			{
				ID: "reserve", Name: "Rainy reserve ≥ 50%", Enabled: boolPtr(true), Alert: boolPtr(false),
				When: []map[string]any{
					{"type": "time_between", "start": "sunset+15", "end": "sunrise"},
					{"type": "mode_is", "value": "battery"},
					{"type": "rainy_season"},
					{"type": "soc_below", "pct": float64(50)},
				},
				Actions: []map[string]any{{"type": "set_mode", "value": "mains"}},
			},
			{
				ID: "night", Name: "Night → battery", Enabled: boolPtr(true), Alert: boolPtr(false),
				When: []map[string]any{
					{"type": "time_between", "start": "sunset+15", "end": "sunrise"},
					{"type": "mode_is", "value": "mains"},
					// Stay above the reserve floor: energy_covers only says the
					// bank can reach sunrise; without this guard the night rule
					// drains straight through the 50% rainy reserve and fights
					// the reserve rule all night. (zean720, 2026-12-05)
					{"type": "soc_above", "pct": float64(50)},
					{"type": "energy_covers", "until": "sunrise+120"},
				},
				Actions: []map[string]any{{"type": "set_mode", "value": "battery"}},
			},
		},
	}
}

var exampleRule = Rule{
	ID: "my_rule", Enabled: boolPtr(true), Alert: boolPtr(true),
	When:    []map[string]any{{"type": "mode_is", "value": "battery"}, {"type": "soc_below", "pct": float64(30)}},
	Actions: []map[string]any{{"type": "set_mode", "value": "mains"}},
}

var fallbackNames = map[string]string{
	"grid_event": "Grid out alert",
	"high_load":  "High load → mains",
	"load_exit":  "Load settled → battery",
	"resume":     "Solar covers → battery",
	"topup":      "Top-up before sunset",
	"reserve":    "Rainy reserve ≥ 50%",
	"night":      "Night → battery",
	"weekly_100": "Weekly 100% care",
}

// TokMin resolves a time token ("HH:MM", "sunrise", "sunset+15", "sunset-240")
// into minutes since midnight [0..1439].
func TokMin(tok string, sunrise, sunset int) (int, error) {
	tok = strings.TrimSpace(tok)
	m := tokRe.FindStringSubmatch(tok)
	if m == nil {
		return 0, fmt.Errorf("bad time token %q", tok)
	}
	if m[1] != "" {
		base := sunrise
		if m[1] == "sunset" {
			base = sunset
		}
		off := 0
		if m[2] != "" {
			var err error
			off, err = strconv.Atoi(m[2])
			if err != nil {
				return 0, fmt.Errorf("bad time token %q", tok)
			}
		}
		v := (base + off) % 1440
		if v < 0 {
			v += 1440
		}
		return v, nil
	}
	hh, _ := strconv.Atoi(m[3])
	mm, _ := strconv.Atoi(m[4])
	if hh > 23 {
		return 0, fmt.Errorf("bad time token %q", tok)
	}
	return hh*60 + mm, nil
}

// FmtMin formats minutes since midnight as HH:MM.
func FmtMin(mins int) string {
	m := mins % 1440
	if m < 0 {
		m += 1440
	}
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

func getNum(m map[string]any, key string) (float64, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	if _, isBool := v.(bool); isBool {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		// Accept numeric strings ("60") from clients that skip coercion, e.g. old
		// cached dashboards or scripts; non-numeric strings still fail reqNum.
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func reqNum(m map[string]any, key string, lo, hi float64) error {
	f, ok := getNum(m, key)
	if !ok || f < lo || f > hi {
		return fmt.Errorf("%s must be %v..%v", key, lo, hi)
	}
	return nil
}

func validateTok(tok any) error {
	s, ok := tok.(string)
	if !ok {
		return fmt.Errorf("bad time token %v", tok)
	}
	_, err := TokMin(s, 325, 1070)
	return err
}

func ValidateCond(c map[string]any) error {
	if c == nil {
		return fmt.Errorf("condition must be an object")
	}
	t, _ := c["type"].(string)
	valid := false
	for _, ct := range CondTypes {
		if ct == t {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("unknown condition %q", t)
	}
	switch t {
	case "mode_is":
		v, _ := c["value"].(string)
		if v != "mains" && v != "battery" {
			return fmt.Errorf("mode_is.value must be mains or battery")
		}
	case "soc_below", "soc_above", "forecast_soc_below":
		return reqNum(c, "pct", 0, 100)
	case "load_above_pct", "load_below_pct":
		if err := reqNum(c, "pct", 0, 200); err != nil {
			return err
		}
		if _, exists := c["for_min"]; exists {
			return reqNum(c, "for_min", 1, 120)
		}
	case "slope_above":
		return reqNum(c, "pct", -50, 50)
	case "time_between":
		if err := validateTok(c["start"]); err != nil {
			return err
		}
		return validateTok(c["end"])
	case "energy_covers":
		return validateTok(c["until"])
	case "gear_is":
		return reqNum(c, "value", 0, 6)
	case "dow_is":
		return reqNum(c, "dow", 0, 6)
	}
	return nil
}

func ValidateAction(a map[string]any) error {
	if a == nil {
		return fmt.Errorf("action must be an object")
	}
	t, _ := a["type"].(string)
	valid := false
	for _, at := range ActionTypes {
		if at == t {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("unknown action %q", t)
	}
	switch t {
	case "set_mode":
		v, _ := a["value"].(string)
		if v != "mains" && v != "battery" {
			return fmt.Errorf("set_mode.value must be mains or battery")
		}
	case "notify", "propose":
		msg, _ := a["message"].(string)
		if strings.TrimSpace(msg) == "" {
			return fmt.Errorf("%s needs a message", t)
		}
	case "propose_gear":
		return reqNum(a, "value", 0, 6)
	}
	return nil
}

func ValidateRule(r Rule, existing []Rule, exclude string) error {
	if !idRe.MatchString(r.ID) {
		return fmt.Errorf("id must be a slug [a-z0-9_], max 24 chars")
	}
	for _, x := range existing {
		if x.ID == r.ID && r.ID != exclude {
			return fmt.Errorf("duplicate id '%s'", r.ID)
		}
	}
	seenInv := map[string]bool{}
	for _, inv := range r.Inverters {
		inv = strings.TrimSpace(inv)
		if inv == "" {
			return fmt.Errorf("inverters must be a list of inverter ids")
		}
		if len(inv) > 32 {
			return fmt.Errorf("inverters entries must be ids of max 32 chars")
		}
		if seenInv[inv] {
			return fmt.Errorf("duplicate inverter '%s' in inverters", inv)
		}
		seenInv[inv] = true
	}
	if len(r.When) == 0 {
		return fmt.Errorf("when must be a non-empty list")
	}
	for _, c := range r.When {
		if err := ValidateCond(c); err != nil {
			return err
		}
	}
	if len(r.Actions) == 0 {
		return fmt.Errorf("actions must be a non-empty list")
	}
	for _, a := range r.Actions {
		if err := ValidateAction(a); err != nil {
			return err
		}
	}
	if len([]rune(r.Name)) > 40 {
		return fmt.Errorf("name must be a string of max 40 chars")
	}
	return nil
}

func ValidateSettings(s Settings) error {
	for name, val := range map[string]string{"sunrise": s.Sunrise, "sunset": s.Sunset} {
		m := hhmmRe.FindStringSubmatch(val)
		if m == nil {
			return fmt.Errorf("%s must be HH:MM (00:00-23:59)", name)
		}
		hh, _ := strconv.Atoi(m[1])
		if hh > 23 {
			return fmt.Errorf("%s must be HH:MM (00:00-23:59)", name)
		}
	}
	if len(s.RainyMonths) == 0 {
		return fmt.Errorf("rainy_months must be a list of months 1-12")
	}
	for _, m := range s.RainyMonths {
		if m < 1 || m > 12 {
			return fmt.Errorf("rainy_months must be a list of months 1-12")
		}
	}
	if s.ChargeCut < 50 || s.ChargeCut > 100 {
		return fmt.Errorf("charge_cut must be 50-100")
	}
	return nil
}

// EvalCond evaluates one condition against ctx, updating streaks in state.
func EvalCond(c map[string]any, st *RuleState, ctx Context, skey string) (bool, string) {
	t, _ := c["type"].(string)
	gridMin := ctx.GridVMin
	if gridMin <= 0 {
		gridMin = 180.0
	}
	switch t {
	case "mode_is":
		want, _ := c["value"].(string)
		m := ctx.ModeStr
		if m == "" {
			m = "?"
		}
		return ctx.ModeStr == want, fmt.Sprintf("mode=%s", m)
	case "soc_below":
		pct, _ := getNum(c, "pct")
		if ctx.SoC == nil {
			return false, fmt.Sprintf("soc ? < %g%%", pct)
		}
		return *ctx.SoC < pct, fmt.Sprintf("soc %g%% < %g%%", *ctx.SoC, pct)
	case "soc_above":
		pct, _ := getNum(c, "pct")
		if ctx.SoC == nil {
			return false, fmt.Sprintf("soc ? > %g%%", pct)
		}
		return *ctx.SoC > pct, fmt.Sprintf("soc %g%% > %g%%", *ctx.SoC, pct)
	case "load_above_pct", "load_below_pct":
		if ctx.LoadPct == nil {
			return false, "load ?"
		}
		pct, _ := getNum(c, "pct")
		hold := *ctx.LoadPct >= pct
		op := ">="
		if t == "load_below_pct" {
			hold = *ctx.LoadPct < pct
			op = "<"
		}
		if st.Streak == nil {
			st.Streak = map[string]int{}
		}
		n := st.Streak[skey]
		if hold {
			n++
		} else {
			n = 0
		}
		st.Streak[skey] = n
		need := 1
		if fm, ok := getNum(c, "for_min"); ok && fm >= 1 {
			need = int(fm)
		}
		return n >= need, fmt.Sprintf("load %.0fW (%.0f%% rated) %s %g%% for %d/%d min",
			ctx.LoadW, *ctx.LoadPct, op, pct, n, need)
	case "time_between":
		sTok, _ := c["start"].(string)
		eTok, _ := c["end"].(string)
		a, err1 := TokMin(sTok, ctx.SunriseMin, ctx.SunsetMin)
		b, err2 := TokMin(eTok, ctx.SunriseMin, ctx.SunsetMin)
		if err1 != nil || err2 != nil {
			return false, "bad time"
		}
		var ok bool
		if a <= b {
			ok = a <= ctx.TMin && ctx.TMin <= b
		} else {
			ok = ctx.TMin >= a || ctx.TMin <= b
		}
		return ok, fmt.Sprintf("time %s..%s", FmtMin(a), FmtMin(b))
	case "rainy_season":
		return ctx.Rainy, "rainy season"
	case "grid_out":
		if ctx.ACV == nil {
			return false, fmt.Sprintf("ac_in 0 V < %.0f V", gridMin)
		}
		return *ctx.ACV < gridMin, fmt.Sprintf("ac_in %.0f V < %.0f V", *ctx.ACV, gridMin)
	case "slope_above":
		pct, _ := getNum(c, "pct")
		return ctx.Slope >= pct, fmt.Sprintf("slope %+.1f%%/30min >= %g%%", ctx.Slope, pct)
	case "forecast_soc_below":
		pct, _ := getNum(c, "pct")
		soc := 0.0
		if ctx.SoC != nil {
			soc = *ctx.SoC
		}
		rem := float64(ctx.SunsetMin - ctx.TMin)
		if rem < 0 {
			rem = 0
		}
		fc := math.Min(soc+ctx.Slope*rem/60.0, ctx.ChargeCut)
		return fc < pct, fmt.Sprintf("forecast sunset soc %.0f%% < %g%%", fc, pct)
	case "energy_covers":
		if ctx.BatteryFault {
			// Battery is gone (MCB tripped / disconnected): the bank holds no
			// usable energy no matter what the stale SoC register says.
			return false, "battery fault — assuming 0 kWh available"
		}
		uTok, _ := c["until"].(string)
		until, err := TokMin(uTok, ctx.SunriseMin, ctx.SunsetMin)
		if err != nil {
			return false, "bad until"
		}
		hours := float64(until-ctx.TMin) / 60.0
		if hours <= 0 {
			hours += 24.0
		}
		if hours < 0.5 {
			hours = 0.5
		}
		// Project with the load the inverter ACTUALLY drew recently (30-min
		// average from the history store, restart-proof). Fall back to the
		// slow overnight EWMA only when no recent samples exist yet.
		basis := ctx.OvernightW
		basisTxt := "overnight"
		if ctx.RecentAvgW > 0 {
			basis = ctx.RecentAvgW
			basisTxt = "load 30m"
		}
		need := basis * hours
		soc := 0.0
		if ctx.SoC != nil {
			soc = *ctx.SoC
		}
		avail := soc / 100.0 * ctx.BankKWh * 1000.0
		cmp := "<"
		if avail >= need {
			cmp = ">="
		}
		return avail >= need, fmt.Sprintf("avail %.1f kWh %s need %.1f kWh until %s (%s ~%.0f W)",
			avail/1000, cmp, need/1000, FmtMin(until), basisTxt, basis)
	case "gear_is":
		want, _ := getNum(c, "value")
		if ctx.Gear == nil {
			return false, fmt.Sprintf("gear C? = C%g", want)
		}
		return *ctx.Gear == int(want), fmt.Sprintf("gear C%d = C%g", *ctx.Gear, want)
	case "dow_is":
		want, _ := getNum(c, "dow")
		idx := int(want) % 7
		if idx < 0 {
			idx += 7
		}
		return ctx.DOW == int(want), fmt.Sprintf("day %s", DOWs[idx])
	}
	return false, "unknown cond " + t
}

// PlanActions resolves rule actions into canonical PlannedActions.
func PlanActions(gear *int, r Rule) []PlannedAction {
	out := make([]PlannedAction, 0, len(r.Actions))
	for _, a := range r.Actions {
		t, _ := a["type"].(string)
		switch t {
		case "set_mode":
			v, _ := a["value"].(string)
			out = append(out, PlannedAction{Kind: "set_mode", Value: driver.NormalizeMode(v)})
		case "propose_gear":
			wantF, ok := getNum(a, "value")
			want := 1
			if ok {
				want = int(wantF)
			}
			if gear != nil && *gear < want {
				out = append(out, PlannedAction{
					Kind:  "propose",
					Value: fmt.Sprintf("gear C%d -> C%d (AC charging) needs your approval", *gear, want),
				})
			}
		case "notify", "propose":
			msg, _ := a["message"].(string)
			out = append(out, PlannedAction{Kind: t, Value: msg})
		}
	}
	return out
}

// DescribeActions formats planned actions into a human-readable string.
func DescribeActions(acts []PlannedAction) string {
	if len(acts) == 0 {
		return "no action"
	}
	parts := make([]string, 0, len(acts))
	for _, a := range acts {
		switch a.Kind {
		case "set_mode":
			parts = append(parts, "set mode → "+driver.NormalizeMode(a.Value))
		case "propose":
			parts = append(parts, "proposal: "+a.Value)
		default:
			parts = append(parts, a.Value)
		}
	}
	return strings.Join(parts, " + ")
}

func CondSummary(c map[string]any, sr, ss int, gridMin float64) string {
	t, _ := c["type"].(string)
	if gridMin <= 0 {
		gridMin = 180
	}
	switch t {
	case "mode_is":
		return fmt.Sprintf("mode is %v", c["value"])
	case "soc_below":
		return fmt.Sprintf("SoC < %v%%", c["pct"])
	case "soc_above":
		return fmt.Sprintf("SoC > %v%%", c["pct"])
	case "load_above_pct":
		fm, _ := getNum(c, "for_min")
		if fm > 1 {
			return fmt.Sprintf("load ≥ %v%% rated for %g min", c["pct"], fm)
		}
		return fmt.Sprintf("load ≥ %v%% rated", c["pct"])
	case "load_below_pct":
		fm, _ := getNum(c, "for_min")
		if fm > 1 {
			return fmt.Sprintf("load < %v%% rated for %g min", c["pct"], fm)
		}
		return fmt.Sprintf("load < %v%% rated", c["pct"])
	case "time_between":
		a, _ := TokMin(fmt.Sprint(c["start"]), sr, ss)
		b, _ := TokMin(fmt.Sprint(c["end"]), sr, ss)
		return fmt.Sprintf("%s–%s", FmtMin(a), FmtMin(b))
	case "rainy_season":
		return "rainy season"
	case "grid_out":
		return fmt.Sprintf("grid out (< %.0f V)", gridMin)
	case "slope_above":
		return fmt.Sprintf("charging (≥ %v%%/30m)", c["pct"])
	case "forecast_soc_below":
		return fmt.Sprintf("sunset forecast < %v%%", c["pct"])
	case "energy_covers":
		u, _ := TokMin(fmt.Sprint(c["until"]), sr, ss)
		return fmt.Sprintf("battery covers until %s", FmtMin(u))
	case "gear_is":
		return fmt.Sprintf("gear = C%v", c["value"])
	case "dow_is":
		d, _ := getNum(c, "dow")
		idx := int(d) % 7
		if idx < 0 {
			idx += 7
		}
		return DOWs[idx]
	}
	return t
}

func ActionSummary(a map[string]any) string {
	t, _ := a["type"].(string)
	switch t {
	case "set_mode":
		return fmt.Sprintf("switch to %v", a["value"])
	case "propose_gear":
		return fmt.Sprintf("propose gear C%v if lower", a["value"])
	case "propose":
		return fmt.Sprintf("propose: %v", a["message"])
	case "notify":
		return fmt.Sprintf("alert: %v", a["message"])
	}
	return t
}

func RuleSummary(r Rule, sr, ss int, gridMin float64) string {
	ws := make([]string, 0, len(r.When))
	for _, c := range r.When {
		ws = append(ws, CondSummary(c, sr, ss, gridMin))
	}
	as := make([]string, 0, len(r.Actions))
	for _, a := range r.Actions {
		as = append(as, ActionSummary(a))
	}
	return strings.Join(ws, " · ") + "  →  " + strings.Join(as, " + ")
}

// Engine owns the thread-safe rules.json state.
type Engine struct {
	path    string
	gridMin float64
	mu      sync.RWMutex
	file    File
	onLog   func(map[string]any)
}

// NewEngine loads rules.json from path (creating defaults if missing/invalid).
func NewEngine(path string, gridMin float64, onLog func(map[string]any)) *Engine {
	if gridMin <= 0 {
		gridMin = 180.0
	}
	e := &Engine{path: path, gridMin: gridMin, onLog: onLog}
	e.Load()
	return e
}

func (e *Engine) Load() {
	raw, err := os.ReadFile(e.path)
	if err == nil {
		var f File
		if json.Unmarshal(raw, &f) == nil && ValidateSettings(f.Settings) == nil {
			ids := map[string]bool{}
			valid := true
			for _, r := range f.Rules {
				if ValidateRule(r, nil, "") != nil || ids[r.ID] {
					valid = false
					break
				}
				ids[r.ID] = true
			}
			if valid {
				changed := false
				for i := range f.Rules {
					if f.Rules[i].Name == "" {
						if nm, ok := fallbackNames[f.Rules[i].ID]; ok {
							f.Rules[i].Name = nm
							changed = true
						}
					}
					if f.Rules[i].Enabled == nil {
						f.Rules[i].Enabled = boolPtr(true)
						changed = true
					}
					if f.Rules[i].Alert == nil {
						f.Rules[i].Alert = boolPtr(f.Rules[i].AlertEnabled())
						changed = true
					}
				}
				e.mu.Lock()
				e.file = f
				e.mu.Unlock()
				if changed {
					e.save()
				}
				return
			}
		}
	}
	e.mu.Lock()
	e.file = DefaultFile()
	e.mu.Unlock()
	e.save()
}

func (e *Engine) save() {
	e.mu.RLock()
	b, err := json.MarshalIndent(e.file, "", " ")
	e.mu.RUnlock()
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(e.path), 0o755)
	tmp := e.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, e.path)
}

func (e *Engine) Settings() Settings {
	e.mu.RLock()
	defer e.mu.RUnlock()
	s := e.file.Settings
	s.RainyMonths = append([]int(nil), s.RainyMonths...)
	return s
}

func (e *Engine) Rules() []Rule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Rule, len(e.file.Rules))
	copy(out, e.file.Rules)
	return out
}

func (e *Engine) RuleByID(id string) (Rule, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, r := range e.file.Rules {
		if r.ID == id {
			return r, true
		}
	}
	return Rule{}, false
}

// Evaluate runs the prioritized rule list against st and ctx; first satisfied rule wins.
func (e *Engine) Evaluate(st *RuleState, ctx Context) (*Rule, string) {
	if ctx.GridVMin <= 0 {
		ctx.GridVMin = e.gridMin
	}
	rules := e.Rules()
	for _, r := range rules {
		if !r.IsEnabled() {
			continue
		}
		if r.OncePerDay && st.Done[r.ID] {
			continue
		}
		if !r.InScope(ctx.InvID) {
			continue
		}
		frags := make([]string, 0, len(r.When))
		allOK := true
		for i, c := range r.When {
			ok, frag := EvalCond(c, st, ctx, fmt.Sprintf("%s.%d", r.ID, i))
			frags = append(frags, frag)
			if !ok {
				allOK = false
				break
			}
		}
		if allOK {
			rr := r
			return &rr, strings.Join(frags, "; ")
		}
	}
	return nil, ""
}

// MaxBackfillMin bounds how far back restart seeding walks (matches the
// for_min validation ceiling of 120 minutes).
const MaxBackfillMin = 120

// BackfillStreaks seeds for_min streak counters from recent sample history
// after a restart. For every enabled in-scope rule it replays the last
// minutes minute-by-minute via sampleCtx (ok=false ends the walk — e.g. a
// downtime gap), mirroring Evaluate's update order (a failing condition is
// reset, later conditions freeze while it fails), then caps each streak at
// its for_min. Done/once-per-day state is NOT touched, and streaks for
// conditions without for_min are left alone (they reach need=1 in one live
// cycle anyway).
func (e *Engine) BackfillStreaks(st *RuleState, ctx Context, sampleCtx func(minutesAgo int) (Context, bool)) {
	if ctx.GridVMin <= 0 {
		ctx.GridVMin = e.gridMin
	}
	// tracksForMin reports whether the condition carries a for_min hold.
	tracksForMin := func(c map[string]any) bool {
		fm, ok := getNum(c, "for_min")
		return ok && fm >= 1
	}
	type tracked struct {
		rule   Rule
		counts []int
	}
	var list []tracked
	for _, r := range e.Rules() {
		if !r.IsEnabled() || (r.OncePerDay && st.Done[r.ID]) || !r.InScope(ctx.InvID) {
			continue
		}
		anyFor := false
		for _, c := range r.When {
			if tracksForMin(c) {
				anyFor = true
				break
			}
		}
		if !anyFor {
			continue
		}
		list = append(list, tracked{rule: r, counts: make([]int, len(r.When))})
	}
	if len(list) == 0 {
		return
	}
	scratch := NewRuleState()
	for m := 1; m <= MaxBackfillMin; m++ {
		sc, ok := sampleCtx(m)
		if !ok {
			break
		}
		for ti := range list {
			r := &list[ti].rule
			counts := list[ti].counts
			failIdx := -1
			for i, c := range r.When {
				if failIdx >= 0 {
					continue // frozen while an earlier condition fails
				}
				ret, _ := EvalCond(c, scratch, sc, "bf")
				held := ret
				if tracksForMin(c) {
					// EvalCond returns n>=need, not the hold flag; with the key
					// pre-cleared the scratch counter is exactly 1 iff held.
					held = scratch.Streak["bf"] == 1
				}
				delete(scratch.Streak, "bf")
				if !held {
					failIdx = i
					if tracksForMin(c) {
						counts[i] = 0
					}
				} else if tracksForMin(c) {
					counts[i]++
				}
			}
		}
	}
	for ti := range list {
		r := &list[ti].rule
		for i, c := range r.When {
			if !tracksForMin(c) {
				continue
			}
			fm, _ := getNum(c, "for_min")
			need := int(fm)
			n := list[ti].counts[i]
			if n > need {
				n = need
			}
			if n > 0 {
				st.Streak[fmt.Sprintf("%s.%d", r.ID, i)] = n
			}
		}
	}
}

// Status evaluates every rule without mutating st streaks (for dashboard live status).
func (e *Engine) Status(st *RuleState, ctx Context) []StatusEntry {
	if ctx.GridVMin <= 0 {
		ctx.GridVMin = e.gridMin
	}
	rules := e.Rules()
	out := make([]StatusEntry, 0, len(rules))
	for _, r := range rules {
		shadow := &RuleState{Streak: make(map[string]int, len(st.Streak))}
		for k, v := range st.Streak {
			shadow.Streak[k] = v
		}
		enabled := r.IsEnabled()
		done := r.OncePerDay && st.Done[r.ID]
		matched := enabled && !done
		conds := make([]CondStatus, 0, len(r.When))
		nextAt := ""
		if !r.InScope(ctx.InvID) {
			out = append(out, StatusEntry{
				ID: r.ID, Enabled: enabled, Done: done, Matched: false,
				Conds: []CondStatus{{OK: false, Text: fmt.Sprintf("scope: %s only", strings.Join(r.Inverters, ", "))}},
			})
			continue
		}
		for i, c := range r.When {
			ok, frag := EvalCond(c, shadow, ctx, fmt.Sprintf("%s.%d", r.ID, i))
			conds = append(conds, CondStatus{OK: ok, Text: frag})
			if !ok {
				matched = false
				if ct, _ := c["type"].(string); ct == "time_between" && nextAt == "" {
					if a, err := TokMin(fmt.Sprint(c["start"]), ctx.SunriseMin, ctx.SunsetMin); err == nil {
						nextAt = FmtMin(a)
					}
				}
			}
		}
		would := ""
		if matched {
			would = DescribeActions(PlanActions(ctx.Gear, r))
		}
		out = append(out, StatusEntry{
			ID:      r.ID,
			Enabled: enabled,
			Done:    done,
			Matched: matched,
			Conds:   conds,
			Would:   would,
			NextAt:  nextAt,
		})
	}
	return out
}

// BuildState builds the GET /rules JSON payload.
func (e *Engine) BuildState() StateResponse {
	e.mu.RLock()
	gset := e.file.Settings
	gset.RainyMonths = append([]int(nil), gset.RainyMonths...)
	rules := make([]Rule, len(e.file.Rules))
	copy(rules, e.file.Rules)
	e.mu.RUnlock()

	sr, err := TokMin(gset.Sunrise, 0, 0)
	if err != nil {
		sr = 5*60 + 25
	}
	ss, err := TokMin(gset.Sunset, 0, 0)
	if err != nil {
		ss = 17*60 + 50
	}
	items := make([]RuleSummaryItem, 0, len(rules))
	for _, r := range rules {
		items = append(items, RuleSummaryItem{
			ID:      r.ID,
			Name:    r.DisplayName(),
			Enabled: r.IsEnabled(),
			Alert:   r.AlertEnabled(),
			Once:    r.OncePerDay,
			Summary: RuleSummary(r, sr, ss, e.gridMin),
			Raw:     r,
		})
	}
	cts := append([]string(nil), CondTypes...)
	sort.Strings(cts)
	ats := append([]string(nil), ActionTypes...)
	sort.Strings(ats)
	return StateResponse{
		Settings:    gset,
		Rules:       items,
		Example:     exampleRule,
		CondTypes:   cts,
		ActionTypes: ats,
		TimeTokens:  "HH:MM | sunrise | sunset | sunrise+N | sunset-N",
		Note:        "set_mode is the only inverter write - it still obeys the REAL switch and all interlocks",
	}
}

// HandleOp handles POST /rules operations (toggle, toggle_alert, delete, move,
// save_rule, save_settings).
func (e *Engine) HandleOp(body map[string]any) map[string]any {
	op, _ := body["op"].(string)
	var logID any = body["id"]

	e.mu.Lock()
	var err error
	switch op {
	case "toggle":
		id, _ := body["id"].(string)
		en, _ := body["enabled"].(bool)
		idx := e.indexLocked(id)
		if idx < 0 {
			err = fmt.Errorf("no rule %q", id)
		} else {
			e.file.Rules[idx].Enabled = boolPtr(en)
		}
	case "toggle_alert":
		id, _ := body["id"].(string)
		al, _ := body["alert"].(bool)
		idx := e.indexLocked(id)
		if idx < 0 {
			err = fmt.Errorf("no rule %q", id)
		} else {
			e.file.Rules[idx].Alert = boolPtr(al)
		}
	case "delete":
		id, _ := body["id"].(string)
		kept := e.file.Rules[:0]
		for _, r := range e.file.Rules {
			if r.ID != id {
				kept = append(kept, r)
			}
		}
		e.file.Rules = kept
	case "move":
		id, _ := body["id"].(string)
		dir, _ := body["dir"].(string)
		i := e.indexLocked(id)
		if i < 0 {
			err = fmt.Errorf("no rule %q", id)
		} else {
			j := i + 1
			if dir == "up" {
				j = i - 1
			}
			if j >= 0 && j < len(e.file.Rules) {
				e.file.Rules[i], e.file.Rules[j] = e.file.Rules[j], e.file.Rules[i]
			}
		}
	case "save_rule":
		rawRule, ok := body["rule"].(map[string]any)
		if !ok {
			err = fmt.Errorf("rule must be a JSON object")
			break
		}
		if v, exists := rawRule["alert"]; exists {
			if _, ok := v.(bool); !ok {
				err = fmt.Errorf("alert must be true/false")
				break
			}
		}
		if v, exists := rawRule["once_per_day"]; exists {
			if _, ok := v.(bool); !ok {
				err = fmt.Errorf("once_per_day must be true/false")
				break
			}
		}
		b, _ := json.Marshal(rawRule)
		var r Rule
		if uerr := json.Unmarshal(b, &r); uerr != nil {
			err = uerr
			break
		}
		oldID, _ := body["old_id"].(string)
		if err = ValidateRule(r, e.file.Rules, oldID); err != nil {
			break
		}
		en := r.IsEnabled()
		al := false
		if r.Alert != nil {
			al = *r.Alert
		}
		nr := Rule{
			ID:         r.ID,
			Name:       strings.TrimSpace(r.Name),
			Enabled:    boolPtr(en),
			Alert:      boolPtr(al),
			OncePerDay: r.OncePerDay,
			Inverters:  normalizeInverters(r.Inverters),
			When:       r.When,
			Actions:    r.Actions,
		}
		if len([]rune(nr.Name)) > 40 {
			nr.Name = string([]rune(nr.Name)[:40])
		}
		logID = nr.ID
		if oldID != "" {
			idx := e.indexLocked(oldID)
			if idx < 0 {
				err = fmt.Errorf("no rule %q", oldID)
				break
			}
			e.file.Rules[idx] = nr
		} else {
			e.file.Rules = append(e.file.Rules, nr)
		}
	case "save_settings":
		rawSet, ok := body["settings"].(map[string]any)
		if !ok {
			err = fmt.Errorf("bad settings")
			break
		}
		b, _ := json.Marshal(rawSet)
		var gs Settings
		if uerr := json.Unmarshal(b, &gs); uerr != nil {
			err = uerr
			break
		}
		if err = ValidateSettings(gs); err != nil {
			break
		}
		e.file.Settings = gs
	default:
		err = fmt.Errorf("unknown op %q", op)
	}
	e.mu.Unlock()

	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	e.save()
	if e.onLog != nil {
		e.onLog(map[string]any{"ev": "rule_change", "op": op, "id": logID, "by": "dashboard"})
	}
	return map[string]any{"ok": true}
}

func (e *Engine) indexLocked(id string) int {
	for i, r := range e.file.Rules {
		if r.ID == id {
			return i
		}
	}
	return -1
}
