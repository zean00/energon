// Package mock provides a zero-hardware diurnal solar/battery inverter driver
// for local demos, development, and automated tests.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

const DriverName = "mock"

// Config configures the simulated inverter's initial state.
type Config struct {
	InitialMode        string  `json:"initial_mode,omitempty"`
	InitialSoC         float64 `json:"initial_soc,omitempty"`
	BaseLoadW          float64 `json:"base_load_w,omitempty"`
	PeakPVW            float64 `json:"peak_pv_w,omitempty"`
	SupportsChargeGear *bool   `json:"supports_charge_gear,omitempty"`
	ACInV              float64 `json:"ac_in_v,omitempty"`
}

func init() {
	driver.Register(DriverName, New)
}

// Driver simulates a hybrid solar inverter with writable parameters.
type Driver struct {
	meta   driver.InverterMeta
	cfg    Config
	mu     sync.Mutex
	mode   string
	soc    float64
	genKWh float64
	params map[string]any
	hasG   bool
	nowFn  func() time.Time
}

// New constructs a mock Driver.
func New(meta driver.InverterMeta) (driver.Driver, error) {
	cfg := Config{
		InitialMode: "battery",
		InitialSoC:  74,
		BaseLoadW:   meta.SeedOvernightW,
		PeakPVW:     meta.RatedW * 0.75,
		ACInV:       234.0,
	}
	if len(meta.Config) > 0 {
		if err := json.Unmarshal(meta.Config, &cfg); err != nil {
			return nil, fmt.Errorf("mock config for %s: %w", meta.ID, err)
		}
	}
	if cfg.InitialMode == "" {
		cfg.InitialMode = "battery"
	}
	if cfg.BaseLoadW <= 0 {
		cfg.BaseLoadW = 450
	}
	if cfg.PeakPVW <= 0 {
		cfg.PeakPVW = 2400
	}
	if cfg.ACInV <= 0 {
		cfg.ACInV = 234.0
	}
	hasG := true
	if cfg.SupportsChargeGear != nil {
		hasG = *cfg.SupportsChargeGear
	}
	params := map[string]any{
		"work_mode":      driver.NormalizeMode(cfg.InitialMode),
		"charge_cut":     95,
		"discharge_cut":  10,
		"max_charge_a":   40,
		"output_voltage": "230VAC",
	}
	if hasG {
		params["charge_gear"] = "C0"
	}
	return &Driver{
		meta:   meta,
		cfg:    cfg,
		mode:   driver.NormalizeMode(cfg.InitialMode),
		soc:    cfg.InitialSoC,
		genKWh: 120.0,
		params: params,
		hasG:   hasG,
		nowFn:  time.Now,
	}, nil
}

func (d *Driver) Brand() string { return DriverName }

func (d *Driver) Capabilities() driver.Capabilities {
	return driver.Capabilities{
		Modes:               []string{"mains", "battery"},
		SupportsModeWrite:   true,
		SupportsChargeGear:  d.hasG,
		SupportsChargeCut:   true,
		SettingsEveryCycles: 1,
	}
}

func (d *Driver) ParamDefs() []driver.ParamDef {
	defs := []driver.ParamDef{
		{
			Key: "work_mode", Label: "Work mode", Primary: true, Kind: driver.ParamEnum,
			Options: []string{"mains", "battery"},
			Help:    "mains = grid carries load; battery = inverter carries load",
		},
	}
	if d.hasG {
		defs = append(defs, driver.ParamDef{
			Key: "charge_gear", Label: "Charging gear", Primary: true, Kind: driver.ParamEnum,
			Options: []string{"C0", "C1", "C2", "C3", "C4", "C5", "C6"},
			Help:    "AC charging step (optional driver capability)",
		})
	}
	defs = append(defs,
		driver.ParamDef{
			Key: "charge_cut", Label: "Charge cut-off SoC", Primary: true, Kind: driver.ParamInt,
			Unit: "%", Min: driver.FloatPtr(0), Max: driver.FloatPtr(100), Step: 1,
			Help: "stop charging at this SoC",
		},
		driver.ParamDef{
			Key: "discharge_cut", Label: "Discharge cut-off SoC", Primary: true, Kind: driver.ParamInt,
			Unit: "%", Min: driver.FloatPtr(0), Max: driver.FloatPtr(100), Step: 1,
			Help: "minimum battery SoC floor",
		},
		driver.ParamDef{
			Key: "max_charge_a", Label: "Max charge current", Group: "Power & current", Primary: false, Kind: driver.ParamInt,
			Unit: "A", Min: driver.FloatPtr(5), Max: driver.FloatPtr(100), Step: 1,
			Help: "simulated battery charge current limit",
		},
		driver.ParamDef{
			Key: "output_voltage", Label: "Output voltage", Group: "Output & system", Primary: false, Kind: driver.ParamEnum,
			Options: []string{"220VAC", "230VAC", "240VAC"},
			Help:    "AC inverter output voltage",
		},
	)
	return defs
}

func (d *Driver) ReadTelemetry(ctx context.Context) (driver.Telemetry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.nowFn()
	hour := float64(now.Hour()) + float64(now.Minute())/60.0
	pvFrac := 0.0
	if hour >= 6.0 && hour <= 18.0 {
		pvFrac = math.Sin((hour - 6.0) / 12.0 * math.Pi)
	}
	pvw := math.Round(d.cfg.PeakPVW * pvFrac)
	pvv := 0.0
	if pvFrac > 0.02 {
		pvv = math.Round((55.0+25.0*pvFrac)*10) / 10
	}
	loadW := math.Round(d.cfg.BaseLoadW * (0.85 + 0.35*math.Sin((hour-8.0)/24.0*2*math.Pi)))
	if loadW < 50 {
		loadW = 50
	}

	// Nudge simulated SoC slightly based on net power.
	chargeCut := 95
	if v, ok := d.params["charge_cut"].(int); ok {
		chargeCut = v
	}
	chgw := pvw * 0.92
	if d.soc >= float64(chargeCut) {
		chgw = 0
	}
	netW := chgw
	if d.mode == "battery" {
		netW -= loadW
	}
	d.soc += (netW / (d.meta.BankKWh * 1000.0)) * (100.0 / 60.0)
	if d.soc > float64(chargeCut) {
		d.soc = float64(chargeCut)
	}
	if d.soc < 5 {
		d.soc = 5
	}
	d.genKWh += pvw / 1000.0 / 60.0

	acOut := 230.0
	gf := d.mode == "mains"
	gen := math.Round(d.genKWh*100) / 100
	return driver.Telemetry{
		ACInV:    d.cfg.ACInV,
		ACOutV:   &acOut,
		LoadW:    loadW,
		SoC:      math.Round(d.soc),
		PVV:      &pvv,
		PVW:      &pvw,
		ChargeW:  &chgw,
		GenKWh:   &gen,
		GridFeed: &gf,
	}, nil
}

func (d *Driver) ReadSettings(ctx context.Context) (driver.SettingsSnapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := make(map[string]any, len(d.params))
	for k, v := range d.params {
		cp[k] = v
	}
	snap := driver.SettingsSnapshot{
		Mode:   d.mode,
		Params: cp,
	}
	if d.hasG {
		if gs, ok := d.params["charge_gear"].(string); ok && len(gs) == 2 && gs[0] == 'C' {
			g := int(gs[1] - '0')
			snap.ChargeGear = &g
		}
	}
	if v, ok := d.params["charge_cut"].(int); ok {
		cc := v
		snap.ChargeCut = &cc
	}
	if v, ok := d.params["discharge_cut"].(int); ok {
		dc := v
		snap.DischargeCut = &dc
	}
	return snap, nil
}

func (d *Driver) SetMode(ctx context.Context, mode string) (driver.WriteResult, error) {
	m := driver.NormalizeMode(mode)
	if m != "mains" && m != "battery" {
		return driver.WriteResult{}, fmt.Errorf("mock: invalid mode %q", mode)
	}
	return d.WriteParam(ctx, "work_mode", m)
}

func (d *Driver) WriteParam(ctx context.Context, key string, value any) (driver.WriteResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var def *driver.ParamDef
	for _, p := range d.ParamDefs() {
		if p.Key == key {
			pp := p
			def = &pp
			break
		}
	}
	if def == nil {
		return driver.WriteResult{}, fmt.Errorf("mock: unknown parameter %q", key)
	}
	before := d.params[key]
	if def.Kind == driver.ParamEnum {
		s, ok := value.(string)
		if !ok {
			return driver.WriteResult{}, fmt.Errorf("%s must be string", key)
		}
		if key == "work_mode" {
			s = driver.NormalizeMode(s)
		}
		found := false
		for _, o := range def.Options {
			if o == s {
				found = true
				break
			}
		}
		if !found {
			return driver.WriteResult{}, fmt.Errorf("%s must be one of %v", key, def.Options)
		}
		d.params[key] = s
		if key == "work_mode" {
			d.mode = s
		}
		return driver.WriteResult{Verified: true, Before: before, After: s}, nil
	}
	var iv int
	switch v := value.(type) {
	case int:
		iv = v
	case float64:
		if v != math.Trunc(v) {
			return driver.WriteResult{}, fmt.Errorf("%s must be integer", key)
		}
		iv = int(v)
	default:
		return driver.WriteResult{}, fmt.Errorf("%s must be integer", key)
	}
	if def.Min != nil && float64(iv) < *def.Min || def.Max != nil && float64(iv) > *def.Max {
		return driver.WriteResult{}, fmt.Errorf("%s out of range", key)
	}
	d.params[key] = iv
	return driver.WriteResult{Verified: true, Before: before, After: iv}, nil
}
