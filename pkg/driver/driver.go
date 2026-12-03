// Package driver defines the brand-agnostic inverter driver contract for energon.
//
// To add support for a new inverter brand (e.g. Deye, Growatt, Voltronic, Solis),
// implement the Driver interface in a package under drivers/<brand> and register
// a factory via Register in an init() function.
package driver

import (
	"context"
	"encoding/json"
)

// ParamKind describes how a parameter value is encoded and rendered in the UI.
type ParamKind string

const (
	ParamInt   ParamKind = "int"
	ParamFloat ParamKind = "float"
	ParamEnum  ParamKind = "enum"
)

// ParamDef describes one readable (and optionally writable) inverter parameter.
// Drivers return their full slice of ParamDef via ParamDefs(); the core engine
// and web UI render tables, validation, and edit modals directly from this schema.
type ParamDef struct {
	Key          string    `json:"key"`
	Label        string    `json:"label"`
	Group        string    `json:"group,omitempty"`
	Primary      bool      `json:"primary"`
	Kind         ParamKind `json:"kind"`
	Unit         string    `json:"unit,omitempty"`
	Min          *float64  `json:"min,omitempty"`
	Max          *float64  `json:"max,omitempty"`
	Step         float64   `json:"step,omitempty"`
	Options      []string  `json:"options,omitempty"`
	ReadOnly     bool      `json:"readonly,omitempty"`
	Help         string    `json:"help,omitempty"`
	RegisterHint string    `json:"reg,omitempty"`
}

// Capabilities tells the core engine and dashboard which optional features
// this inverter brand/model supports.
type Capabilities struct {
	Modes               []string `json:"modes"`
	SupportsModeWrite   bool     `json:"supports_mode_write"`
	SupportsChargeGear  bool     `json:"supports_charge_gear"`
	SupportsChargeCut   bool     `json:"supports_charge_cut"`
	SettingsEveryCycles int      `json:"settings_every_cycles,omitempty"`
}

// Telemetry holds one normalized live telemetry sample from an inverter.
type Telemetry struct {
	ACInV    float64  `json:"ac_v"`
	ACOutV   *float64 `json:"ac_out_v,omitempty"`
	LoadW    float64  `json:"load_w"`
	SoC      float64  `json:"soc"`
	BattV    *float64 `json:"batt_v,omitempty"`  // battery terminal voltage (V)
	FaultW   []int    `json:"fault_w,omitempty"` // fault-candidate raw registers (0 = healthy)
	PVV      *float64 `json:"pv_v,omitempty"`
	PVW      *float64 `json:"pv_w,omitempty"`
	ChargeW  *float64 `json:"chg_w,omitempty"`
	GenKWh   *float64 `json:"gen_kwh,omitempty"`
	GridFeed *bool    `json:"grid_feed,omitempty"`
	OpState  *int     `json:"op_state,omitempty"`
}

// SettingsSnapshot holds normalized settings read from an inverter.
type SettingsSnapshot struct {
	// Mode is the canonical work mode: "mains", "battery", "eco", or "".
	Mode string `json:"mode"`
	// ChargeGear is an optional discrete AC charging gear (e.g. 0..6 for C0..C6).
	ChargeGear *int `json:"gear,omitempty"`
	// ChargeCut is an optional battery charge cut-off percentage (0..100).
	ChargeCut *int `json:"charge_cut,omitempty"`
	// DischargeCut, BackGate, AwayGate are optional common battery SoC gates.
	DischargeCut *int `json:"discharge_cut,omitempty"`
	BackGate     *int `json:"back_gate,omitempty"`
	AwayGate     *int `json:"away_gate,omitempty"`
	// Params holds all driver-decoded parameter values keyed by ParamDef.Key.
	Params map[string]any `json:"params"`
}

// WriteResult describes the outcome of a hardware mode or parameter write.
type WriteResult struct {
	Verified  bool           `json:"verified"`
	Unchanged bool           `json:"unchanged,omitempty"`
	Before    any            `json:"before,omitempty"`
	After     any            `json:"after,omitempty"`
	Raw       map[string]any `json:"raw,omitempty"`
}

// InverterMeta carries static identity and sizing metadata passed to drivers.
type InverterMeta struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Brand          string          `json:"driver"`
	RatedW         float64         `json:"rated_w"`
	BankKWh        float64         `json:"bank_kwh"`
	SeedOvernightW float64         `json:"seed_overnight_w"`
	BattVFloor     float64         `json:"batt_v_floor,omitempty"` // below this while running = battery disconnected (0 = 40 V default)
	Config         json.RawMessage `json:"config,omitempty"`
}

// Driver is the single interface each inverter brand implements.
type Driver interface {
	Brand() string
	Capabilities() Capabilities
	ParamDefs() []ParamDef
	ReadTelemetry(ctx context.Context) (Telemetry, error)
	ReadSettings(ctx context.Context) (SettingsSnapshot, error)
	SetMode(ctx context.Context, mode string) (WriteResult, error)
	WriteParam(ctx context.Context, key string, value any) (WriteResult, error)
}

// NormalizeMode maps legacy Zamdon hex strings ("0101", "0102", "0103") or
// canonical names into canonical mode strings ("mains", "eco", "battery").
func NormalizeMode(v string) string {
	switch v {
	case "mains", "0101":
		return "mains"
	case "eco", "0102":
		return "eco"
	case "battery", "0103":
		return "battery"
	default:
		return v
	}
}

// FloatPtr is a tiny convenience helper for ParamDef Min/Max bounds.
func FloatPtr(v float64) *float64 { return &v }
