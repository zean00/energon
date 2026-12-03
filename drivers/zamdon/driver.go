// Package zamdon implements energon's driver for Zamdon / DessMonitor hybrid
// inverters accessed via a local Eybond TCP/HTTP relay (registers 0x3000..0x3015
// telemetry and 0x4000..0x401F settings).
package zamdon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

const (
	DriverName = "zamdon_eybond"
	teleAddr   = "01043000"
	teleCnt    = 22
	setAddr    = "01034000"
	setCnt     = 32
)

// Config holds Zamdon/Eybond driver-specific settings inside energon.json.
type Config struct {
	RelayURL   string `json:"relay_url"`
	DeviceID   string `json:"device_id"`
	RetryDelay int    `json:"retry_delay_s,omitempty"`
}

// paramSpec extends driver.ParamDef with Zamdon Modbus register metadata.
type paramSpec struct {
	def        driver.ParamDef
	addr       uint16
	byteSlot   string // "", "hi", "lo"
	preserveHi bool
	scale      float64 // 0 or 10
	codeToVal  map[int]string
	valToCode  map[string]int
}

var (
	relayLocksMu sync.Mutex
	relayLocks   = map[string]*sync.Mutex{}
)

func lockForRelay(url string) *sync.Mutex {
	relayLocksMu.Lock()
	defer relayLocksMu.Unlock()
	m, ok := relayLocks[url]
	if !ok {
		m = &sync.Mutex{}
		relayLocks[url] = m
	}
	return m
}

func makeEnum(key, label, group string, primary bool, addr uint16, byteSlot string, preserveHi bool, help, regHint string, codes map[int]string) paramSpec {
	keys := make([]int, 0, len(codes))
	for k := range codes {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	opts := make([]string, 0, len(keys))
	v2c := make(map[string]int, len(keys))
	for _, k := range keys {
		v := codes[k]
		opts = append(opts, v)
		v2c[v] = k
	}
	return paramSpec{
		def: driver.ParamDef{
			Key:          key,
			Label:        label,
			Group:        group,
			Primary:      primary,
			Kind:         driver.ParamEnum,
			Options:      opts,
			Help:         help,
			RegisterHint: regHint,
		},
		addr:       addr,
		byteSlot:   byteSlot,
		preserveHi: preserveHi,
		codeToVal:  codes,
		valToCode:  v2c,
	}
}

func makeNum(key, label, group string, primary bool, addr uint16, byteSlot string, scale, lo, hi, step float64, unit, help, regHint string) paramSpec {
	kind := driver.ParamInt
	if scale > 1 || (step > 0 && step != math.Trunc(step)) {
		kind = driver.ParamFloat
	}
	return paramSpec{
		def: driver.ParamDef{
			Key:          key,
			Label:        label,
			Group:        group,
			Primary:      primary,
			Kind:         kind,
			Unit:         unit,
			Min:          driver.FloatPtr(lo),
			Max:          driver.FloatPtr(hi),
			Step:         step,
			Help:         help,
			RegisterHint: regHint,
		},
		addr:     addr,
		byteSlot: byteSlot,
		scale:    scale,
	}
}

var (
	paramList []paramSpec
	paramByK  map[string]paramSpec
)

func init() {
	paramList = []paramSpec{
		// Primary 6 (rule-engine parameters, visible by default)
		makeEnum("work_mode", "Work mode", "", true, 0x4000, "", true,
			"mains = grid carries load; eco = energy-saving; battery = inverter carries load",
			"0x4000 low byte",
			map[int]string{0x0101: "mains", 0x0102: "eco", 0x0103: "battery"}),
		makeEnum("charge_gear", "Charging gear", "", true, 0x4018, "", false,
			"C0 = no AC charging; C1..C6 = stepped AC charge current",
			"0x4018",
			map[int]string{0: "C0", 1: "C1", 2: "C2", 3: "C3", 4: "C4", 5: "C5", 6: "C6"}),
		makeNum("charge_cut", "Charge cut-off SoC", "", true, 0x401E, "hi", 0, 0, 100, 1, "%",
			"stop charging at this SoC (usually 90-95%, 100% for weekly calibration)",
			"0x401E high byte"),
		makeNum("discharge_cut", "Discharge cut-off SoC", "", true, 0x401E, "lo", 0, 0, 100, 1, "%",
			"hard battery floor — inverter switches off battery below this",
			"0x401E low byte"),
		makeNum("back_gate", "Back gate", "", true, 0x401F, "hi", 0, 0, 100, 1, "%",
			"SoC threshold to switch back to battery",
			"0x401F high byte"),
		makeNum("away_gate", "Away gate", "", true, 0x401F, "lo", 0, 0, 100, 1, "%",
			"SoC threshold to fall back to mains",
			"0x401F low byte"),

		// Battery voltage settings (0.1 V single 12V-block equivalent)
		makeNum("avg_charge_v", "Single battery average charge", "Battery voltage", false, 0x4008, "", 10, 11.0, 15.5, 0.1, "V",
			"Bulk/absorption voltage per 12V battery block (×4 for 48V pack)", "0x4008 (×0.1 V)"),
		makeNum("float_charge_v", "Single battery float charge", "Battery voltage", false, 0x4009, "", 10, 11.0, 15.0, 0.1, "V",
			"Float charge voltage per 12V battery block", "0x4009 (×0.1 V)"),
		makeNum("low_v_protect", "Battery low voltage protection", "Battery voltage", false, 0x400D, "", 10, 9.0, 13.5, 0.1, "V",
			"Low battery cut-off voltage per 12V block", "0x400D (×0.1 V)"),
		makeNum("low_v_recover", "Low battery recovery", "Battery voltage", false, 0x4010, "", 10, 10.0, 14.5, 0.1, "V",
			"Recovery voltage after low-voltage cut-off", "0x4010 (×0.1 V)"),
		makeNum("inv_to_batt_v", "Inverter priority → inverter V", "Battery voltage", false, 0x4012, "", 10, 10.5, 15.0, 0.1, "V",
			"Voltage threshold to return to battery/inverter mode", "0x4012 (×0.1 V)"),
		makeNum("inv_to_mains_v", "Inverter priority → mains V", "Battery voltage", false, 0x4013, "", 10, 10.0, 14.5, 0.1, "V",
			"Voltage threshold to transfer to mains bypass", "0x4013 (×0.1 V)"),

		// Power & current
		makeNum("charge_current", "Charging current", "Power & current", false, 0x4001, "", 0, 0, 150, 1, "",
			"DessMonitor charging current setting", "0x4001"),
		makeNum("current_limit", "Current limit", "Power & current", false, 0x4002, "", 0, 0, 1000, 1, "",
			"Maximum current limit parameter", "0x4002"),
		makeNum("power_value", "Power value", "Power & current", false, 0x4003, "", 0, 500, 15000, 1, "W",
			"Inverter rated power setting", "0x4003"),

		// Additional lithium SoC
		makeNum("low_v_recover_soc", "Low voltage recovery SoC", "Lithium SoC", false, 0x401D, "hi", 0, 0, 100, 1, "%",
			"SoC threshold for low-voltage recovery", "0x401D high byte"),
		makeNum("charge_cut_alt", "Charge cut-off SoC (0x401D lo)", "Lithium SoC", false, 0x401D, "lo", 0, 0, 100, 1, "%",
			"Secondary charge cut-off SoC register (low byte of 0x401D)", "0x401D low byte"),

		// Output & system
		makeEnum("output_voltage", "Output voltage", "Output & system", false, 0x4005, "", false,
			"AC inverter output voltage", "0x4005",
			map[int]string{105: "105VAC", 110: "110VAC", 115: "115VAC", 120: "120VAC", 220: "220VAC", 230: "230VAC", 240: "240VAC"}),
		makeEnum("frequency", "Frequency", "Output & system", false, 0x4004, "", false,
			"AC output frequency", "0x4004",
			map[int]string{50: "50Hz", 60: "60Hz"}),
		makeEnum("battery_type", "Battery type", "Output & system", false, 0x4000, "hi", false,
			"BMS / battery chemistry protocol (high byte of 0x4000)", "0x4000 high byte",
			map[int]string{
				0: "Lead acid",
				1: "(GROWATT)Lithium",
				2: "(Voltronic)Lithium",
				3: "(PYLONTECH -1)Lithium",
				4: "(PACEEX)Lithium",
				5: "(PYLONTECH-2)Lithium",
				6: "(PYLONTECH-3)Lithium",
			}),
		makeEnum("battery_restart", "Battery restart", "Output & system", false, 0x4011, "", false,
			"Auto-restart when battery recovers", "0x4011",
			map[int]string{0: "Battery recovery does not turn on", 1: "Battery restart"}),
		makeEnum("remote_switch", "Remote switch", "Output & system", false, 0x401B, "", false,
			"Remote inverter on/off switch", "0x401B",
			map[int]string{0: "Off state", 1: "Power-on state"}),
		makeEnum("generator_mode", "Generator mode", "Output & system", false, 0x401C, "", false,
			"AC input mode (normal grid vs generator)", "0x401C",
			map[int]string{0: "Normal mode", 1: "Generator mode"}),
	}
	paramByK = make(map[string]paramSpec, len(paramList))
	for _, p := range paramList {
		paramByK[p.def.Key] = p
	}

	driver.Register(DriverName, New)
}

// Driver communicates with one Zamdon inverter through an Eybond HTTP relay.
type Driver struct {
	meta       driver.InverterMeta
	cfg        Config
	client     *http.Client
	relayMu    *sync.Mutex
	retryDelay time.Duration
	verifyWait time.Duration
}

// New constructs a Zamdon/Eybond Driver from InverterMeta.
func New(meta driver.InverterMeta) (driver.Driver, error) {
	cfg := Config{
		RelayURL:   "http://127.0.0.1:5026",
		DeviceID:   meta.ID,
		RetryDelay: 6,
	}
	if len(meta.Config) > 0 {
		if err := json.Unmarshal(meta.Config, &cfg); err != nil {
			return nil, fmt.Errorf("zamdon config for %s: %w", meta.ID, err)
		}
	}
	cfg.RelayURL = strings.TrimRight(strings.TrimSpace(cfg.RelayURL), "/")
	if cfg.RelayURL == "" {
		cfg.RelayURL = "http://127.0.0.1:5026"
	}
	if strings.TrimSpace(cfg.DeviceID) == "" {
		cfg.DeviceID = meta.ID
	}
	retry := time.Duration(cfg.RetryDelay) * time.Second
	if cfg.RetryDelay <= 0 {
		retry = 6 * time.Second
	}
	return &Driver{
		meta:       meta,
		cfg:        cfg,
		client:     &http.Client{Timeout: 12 * time.Second},
		relayMu:    lockForRelay(cfg.RelayURL),
		retryDelay: retry,
		verifyWait: 1 * time.Second,
	}, nil
}

func (d *Driver) Brand() string { return DriverName }

func (d *Driver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Modes:               []string{"mains", "eco", "battery"},
		SupportsModeWrite:   true,
		SupportsChargeGear:  true,
		SupportsChargeCut:   true,
		SettingsEveryCycles: 2,
	}
}

func (d *Driver) ParamDefs() []driver.ParamDef {
	out := make([]driver.ParamDef, len(paramList))
	for i, p := range paramList {
		out[i] = p.def
	}
	return out
}

type relayResp struct {
	Regs []int  `json:"regs"`
	OK   *bool  `json:"ok,omitempty"`
	Err  string `json:"error,omitempty"`
}

func (d *Driver) apiRead(ctx context.Context, addr string, cnt int) ([]int, error) {
	url := fmt.Sprintf("%s/read/%s/%s/%d", d.cfg.RelayURL, d.cfg.DeviceID, addr, cnt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, err
	}
	d.relayMu.Lock()
	resp, err := d.client.Do(req)
	d.relayMu.Unlock()
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("relay read HTTP %d", resp.StatusCode)
	}
	var rr relayResp
	if err := json.NewDecoder(resp.Body).Decode(&rr); err != nil {
		return nil, err
	}
	return rr.Regs, nil
}

func (d *Driver) apiWrite(ctx context.Context, addr uint16, word uint16) (map[string]any, error) {
	url := fmt.Sprintf("%s/write/%s/0106%04x/%04x?go=yes", d.cfg.RelayURL, d.cfg.DeviceID, addr, word)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, err
	}
	d.relayMu.Lock()
	resp, err := d.client.Do(req)
	d.relayMu.Unlock()
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var raw map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	if resp.StatusCode >= 400 {
		return raw, fmt.Errorf("relay write HTTP %d", resp.StatusCode)
	}
	return raw, nil
}

func sleepCtx(ctx context.Context, dur time.Duration) error {
	if dur <= 0 {
		return nil
	}
	t := time.NewTimer(dur)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DecodeTelemetry decodes a Zamdon 0x3000 22-word register slice into canonical Telemetry.
func DecodeTelemetry(regs []int) (driver.Telemetry, error) {
	if len(regs) < 14 {
		return driver.Telemetry{}, fmt.Errorf("short telemetry response (%d words)", len(regs))
	}
	t := driver.Telemetry{
		ACInV: float64(regs[0]) / 10.0,
		LoadW: float64(regs[5]),
		SoC:   float64(regs[13]),
	}
	if len(regs) >= 2 {
		v := float64(regs[1]) / 10.0
		t.ACOutV = &v
	}
	if len(regs) >= 15 {
		bv := float64(regs[14]) / 10.0
		t.BattV = &bv
	}
	// Fault-candidate words: registers that stayed 0 across every observed
	// operating state (grid present and out, day and night, load 0.6-3.3 kW).
	// When one turns nonzero the controller watchdog treats it as a possible
	// fault code (e.g. battery MCB tripped — comms stay alive but the battery
	// is gone). The exact code map is unknown; raw values are surfaced for
	// calibration. Word 8 (0x3008) is NOT a candidate: it is AC-in frequency
	// ×10 (499-500 with grid, 0 when the grid is out) — it read 0 during the
	// original grid-out mapping window and was briefly mistaken for a fault
	// word until the grid returned and produced a false battery_fault on
	// 2026-12-03.
	if len(regs) >= 21 {
		for _, i := range []int{15, 17, 20} {
			if regs[i] != 0 {
				t.FaultW = append(t.FaultW, regs[i])
			}
		}
	}
	if len(regs) >= 11 {
		op := regs[10]
		t.OpState = &op
		gf := op == 1
		t.GridFeed = &gf
	}
	if len(regs) >= 19 {
		pvw := float64(regs[18]*regs[16]) / 100.0
		chgw := float64(regs[14]*regs[16]) / 100.0
		pvv := float64(regs[18]) / 10.0
		t.PVW = &pvw
		t.ChargeW = &chgw
		t.PVV = &pvv
	}
	if len(regs) >= 20 {
		g := float64(regs[19])
		t.GenKWh = &g
	}
	return t, nil
}

func (d *Driver) ReadTelemetry(ctx context.Context) (driver.Telemetry, error) {
	regs, err := d.apiRead(ctx, teleAddr, teleCnt)
	if err != nil || len(regs) < 14 {
		if err2 := sleepCtx(ctx, d.retryDelay); err2 != nil {
			return driver.Telemetry{}, err2
		}
		regs, err = d.apiRead(ctx, teleAddr, teleCnt)
		if err != nil {
			return driver.Telemetry{}, err
		}
	}
	return DecodeTelemetry(regs)
}

// DecodeParam decodes one named parameter from a 32-word 0x4000..0x401F slice.
func DecodeParam(key string, regs []int) (any, bool) {
	spec, ok := paramByK[key]
	if !ok {
		return nil, false
	}
	idx := int(spec.addr) - 0x4000
	if idx < 0 || idx >= len(regs) {
		return nil, false
	}
	w := regs[idx]
	switch spec.byteSlot {
	case "hi":
		w = (w >> 8) & 0xFF
	case "lo":
		w = w & 0xFF
	}
	if spec.def.Kind == driver.ParamEnum {
		if spec.preserveHi {
			lo := w & 0xFF
			for code, name := range spec.codeToVal {
				if (code & 0xFF) == lo {
					return name, true
				}
			}
			return fmt.Sprintf("0x%04x", w), true
		}
		if name, ok := spec.codeToVal[w]; ok {
			return name, true
		}
		return w, true
	}
	if spec.scale > 1 {
		return math.Round(float64(w)/spec.scale*1000) / 1000, true
	}
	return w, true
}

// DecodeSettings decodes a 32-word 0x4000..0x401F slice into SettingsSnapshot.
func DecodeSettings(regs []int) (driver.SettingsSnapshot, error) {
	if len(regs) < 32 {
		return driver.SettingsSnapshot{}, fmt.Errorf("short settings response (%d words)", len(regs))
	}
	params := make(map[string]any, len(paramList))
	for _, p := range paramList {
		if v, ok := DecodeParam(p.def.Key, regs); ok {
			params[p.def.Key] = v
		}
	}
	snap := driver.SettingsSnapshot{Params: params}
	if m, ok := params["work_mode"].(string); ok {
		snap.Mode = driver.NormalizeMode(m)
	}
	g := regs[24]
	snap.ChargeGear = &g
	cc := (regs[30] >> 8) & 0xFF
	dc := regs[30] & 0xFF
	bg := (regs[31] >> 8) & 0xFF
	ag := regs[31] & 0xFF
	snap.ChargeCut = &cc
	snap.DischargeCut = &dc
	snap.BackGate = &bg
	snap.AwayGate = &ag
	return snap, nil
}

func (d *Driver) readSettingsRegs(ctx context.Context) ([]int, error) {
	var regs []int
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		regs, err = d.apiRead(ctx, setAddr, setCnt)
		if err == nil && len(regs) >= 32 {
			return regs, nil
		}
		if attempt == 0 {
			if err2 := sleepCtx(ctx, d.retryDelay); err2 != nil {
				return nil, err2
			}
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("short settings response (%d words)", len(regs))
}

func (d *Driver) ReadSettings(ctx context.Context) (driver.SettingsSnapshot, error) {
	regs, err := d.readSettingsRegs(ctx)
	if err != nil {
		return driver.SettingsSnapshot{}, err
	}
	return DecodeSettings(regs)
}

// ValidateParam validates a user/API value for key and returns its raw register
// or byte value.
func ValidateParam(key string, value any) (int, error) {
	spec, ok := paramByK[key]
	if !ok {
		return 0, fmt.Errorf("unknown parameter %q", key)
	}
	if spec.def.ReadOnly {
		return 0, fmt.Errorf("%s is read-only", key)
	}
	if _, isBool := value.(bool); isBool {
		return 0, fmt.Errorf("%s: boolean value not allowed", key)
	}
	if spec.def.Kind == driver.ParamEnum {
		switch v := value.(type) {
		case string:
			if code, ok := spec.valToCode[v]; ok {
				return code, nil
			}
			// Also accept hex like "0101" for work_mode
			if key == "work_mode" {
				if code, ok := spec.valToCode[driver.NormalizeMode(v)]; ok {
					return code, nil
				}
			}
			if n, err := strconv.Atoi(v); err == nil {
				if _, ok := spec.codeToVal[n]; ok {
					return n, nil
				}
			}
		case int:
			if _, ok := spec.codeToVal[v]; ok {
				return v, nil
			}
		case float64:
			if v == math.Trunc(v) {
				if _, ok := spec.codeToVal[int(v)]; ok {
					return int(v), nil
				}
			}
		}
		return 0, fmt.Errorf("%s must be one of %v", key, spec.def.Options)
	}

	var f float64
	switch v := value.(type) {
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("%s must be a finite number", key)
		}
		f = v
	case json.Number:
		var err error
		f, err = v.Float64()
		if err != nil {
			return 0, fmt.Errorf("%s must be a number", key)
		}
	case string:
		var err error
		f, err = strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, fmt.Errorf("%s must be a number", key)
		}
	default:
		return 0, fmt.Errorf("%s must be a number", key)
	}

	if spec.def.Min != nil && f < *spec.def.Min-1e-9 {
		return 0, fmt.Errorf("%s must be %v-%v", key, *spec.def.Min, *spec.def.Max)
	}
	if spec.def.Max != nil && f > *spec.def.Max+1e-9 {
		return 0, fmt.Errorf("%s must be %v-%v", key, *spec.def.Min, *spec.def.Max)
	}

	if spec.scale > 1 {
		scaled := f * spec.scale
		rounded := math.Round(scaled)
		if math.Abs(scaled-rounded) > 1e-4 {
			return 0, fmt.Errorf("%s must be in steps of %v", key, spec.def.Step)
		}
		return int(rounded), nil
	}
	if math.Abs(f-math.Round(f)) > 1e-9 {
		return 0, fmt.Errorf("%s must be a whole number", key)
	}
	return int(math.Round(f)), nil
}

// MergeParamWord computes the full 16-bit holding register word to write for key,
// preserving untouched bytes when the register packs two fields.
func MergeParamWord(key string, curWord uint16, value any) (uint16, error) {
	raw, err := ValidateParam(key, value)
	if err != nil {
		return 0, err
	}
	spec := paramByK[key]
	switch spec.byteSlot {
	case "hi":
		return (uint16(raw&0xFF) << 8) | (curWord & 0x00FF), nil
	case "lo":
		return (curWord & 0xFF00) | uint16(raw&0xFF), nil
	}
	if spec.preserveHi {
		return (curWord & 0xFF00) | uint16(raw&0xFF), nil
	}
	return uint16(raw & 0xFFFF), nil
}

// SetMode switches the inverter between "mains" and "battery" (strict whitelist
// for automated rules), preserving the battery_type high byte on 0x4000.
func (d *Driver) SetMode(ctx context.Context, mode string) (driver.WriteResult, error) {
	m := driver.NormalizeMode(mode)
	if m != "mains" && m != "battery" {
		return driver.WriteResult{}, fmt.Errorf("automated SetMode only permits mains or battery, got %q", mode)
	}
	return d.WriteParam(ctx, "work_mode", m)
}

// WriteParam performs a read-modify-write + verify-by-reread for any of the 23
// verified Zamdon/DessMonitor parameters.
func (d *Driver) WriteParam(ctx context.Context, key string, value any) (driver.WriteResult, error) {
	spec, ok := paramByK[key]
	if !ok {
		return driver.WriteResult{}, fmt.Errorf("unknown parameter %q", key)
	}
	if _, err := ValidateParam(key, value); err != nil {
		return driver.WriteResult{}, err
	}
	regs, err := d.readSettingsRegs(ctx)
	if err != nil {
		return driver.WriteResult{}, fmt.Errorf("could not read current settings before write: %w", err)
	}
	idx := int(spec.addr) - 0x4000
	cur := uint16(regs[idx])
	beforeVal, _ := DecodeParam(key, regs)

	target, err := MergeParamWord(key, cur, value)
	if err != nil {
		return driver.WriteResult{}, err
	}
	wraw, err := d.apiWrite(ctx, spec.addr, target)
	if err != nil {
		return driver.WriteResult{
			Before: beforeVal,
			Raw:    map[string]any{"addr": fmt.Sprintf("%04x", spec.addr), "before_word": cur, "target_word": target, "write": wraw},
		}, err
	}
	_ = sleepCtx(ctx, d.verifyWait)
	regs2, err2 := d.readSettingsRegs(ctx)
	verified := false
	var afterVal any
	var afterWord any
	if err2 == nil && len(regs2) > idx {
		afterWord = regs2[idx]
		afterVal, _ = DecodeParam(key, regs2)
		verified = uint16(regs2[idx]) == target
	}
	return driver.WriteResult{
		Verified: verified,
		Before:   beforeVal,
		After:    afterVal,
		Raw: map[string]any{
			"addr":        fmt.Sprintf("%04x", spec.addr),
			"before_word": cur,
			"target_word": target,
			"after_word":  afterWord,
		},
	}, nil
}
