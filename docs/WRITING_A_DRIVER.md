# Writing an Inverter Driver for Energon

Energon is designed so that adding a new inverter brand (Deye, Growatt, Voltronic, Solis, SunSynk, Victron, SMA, etc.) requires **zero changes to `internal/` or `web/`**.

## How Drivers Plug In

1. Create a new package under `drivers/<yourbrand>/`.
2. Implement the [`driver.Driver`](../pkg/driver/driver.go) interface.
3. Register your constructor in `init()` with `driver.Register("<driver_name>", New)`.
4. Add a blank import `_ "github.com/energon-solar/energon/drivers/<yourbrand>"` in [`cmd/energon/main.go`](../cmd/energon/main.go).

Once registered, users can configure inverters of your brand in `energon.json` using `"driver": "<driver_name>"`.

## The `driver.Driver` Interface

```go
type Driver interface {
    Brand() string
    Capabilities() Capabilities
    ParamDefs() []ParamDef
    ReadTelemetry(ctx context.Context) (Telemetry, error)
    ReadSettings(ctx context.Context) (SettingsSnapshot, error)
    SetMode(ctx context.Context, mode string) (WriteResult, error)
    WriteParam(ctx context.Context, key string, value any) (WriteResult, error)
}
```

### Canonical Concepts

- **Work modes**: normalize your brand's work-mode values into canonical strings `"mains"`, `"battery"`, or `"eco"`. The rule engine and UI only speak canonical modes.
- **Telemetry**: populate `ACInV`, `LoadW`, and `SoC` (required), plus any optional pointers your inverter exposes (`ACOutV`, `PVV`, `PVW`, `ChargeW`, `GenKWh`, `GridFeed`).
  - Set `GridFeed` (`*bool`) whenever your inverter directly reports whether the grid is actively supplying the load; if `nil`, the controller infers it from `ACInV` and `Mode`.
- **Capabilities**: declare what your driver actually supports:
  - `SupportsModeWrite`: set `false` for read-only / monitoring-only drivers.
  - `SupportsChargeGear`: set `false` if your inverter has no discrete `C0..C6` charging gears (the UI automatically renders `n/a`).
  - `SupportsChargeCut`: set `true` if your driver implements `WriteParam(ctx, "charge_cut", pct)` (enables weekly 100% battery calibration).
  - `SettingsEveryCycles`: how often to poll settings (e.g., `2` for slow serial/Modbus links, `1` for fast local APIs).
- **ParamDefs (Single Source of Truth)**:
  - Return a slice of `driver.ParamDef` describing every parameter your driver reads or writes.
  - Set `Primary: true` for the key parameters always shown in the Parameters table; set `Primary: false` + `Group: "..."` for secondary parameters collapsed behind *"Show all parameters (N more)"*.
  - Set `ReadOnly: true` for display-only parameters.
  - The web dashboard automatically builds the table rows, input bounds, dropdown enums, and confirmation modals from `ParamDefs()`.

## Minimal Driver Template

```go
package mybrand

import (
    "context"
    "encoding/json"
    "fmt"

    "github.com/energon-solar/energon/pkg/driver"
)

const DriverName = "mybrand_modbus"

func init() {
    driver.Register(DriverName, New)
}

type Config struct {
    Host string `json:"host"`
    Port int    `json:"port"`
}

type Driver struct {
    meta driver.InverterMeta
    cfg  Config
}

func New(meta driver.InverterMeta) (driver.Driver, error) {
    var cfg Config
    if len(meta.Config) > 0 {
        if err := json.Unmarshal(meta.Config, &cfg); err != nil {
            return nil, fmt.Errorf("parse %s config: %w", DriverName, err)
        }
    }
    if cfg.Host == "" {
        return nil, fmt.Errorf("%s requires config.host", DriverName)
    }
    return &Driver{meta: meta, cfg: cfg}, nil
}

func (d *Driver) Brand() string { return DriverName }

func (d *Driver) Capabilities() driver.Capabilities {
    return driver.Capabilities{
        Modes:               []string{"mains", "battery"},
        SupportsModeWrite:   true,
        SupportsChargeGear:  false,
        SupportsChargeCut:   true,
        SettingsEveryCycles: 2,
    }
}

func (d *Driver) ParamDefs() []driver.ParamDef {
    return []driver.ParamDef{
        {
            Key: "work_mode", Label: "Work mode", Primary: true,
            Kind: driver.ParamEnum, Options: []string{"mains", "battery"},
            RegisterHint: "reg 0x0100",
        },
        {
            Key: "charge_cut", Label: "Charge cut-off SoC", Primary: true,
            Kind: driver.ParamInt, Min: driver.FloatPtr(50), Max: driver.FloatPtr(100), Unit: "%",
            RegisterHint: "reg 0x0101",
        },
    }
}

func (d *Driver) ReadTelemetry(ctx context.Context) (driver.Telemetry, error) {
    // Poll your device via Modbus TCP, RS485, HTTP, MQTT, etc.
    return driver.Telemetry{ACInV: 230.0, LoadW: 500.0, SoC: 80.0}, nil
}

func (d *Driver) ReadSettings(ctx context.Context) (driver.SettingsSnapshot, error) {
    cc := 95
    return driver.SettingsSnapshot{
        Mode:      "battery",
        ChargeCut: &cc,
        Params:    map[string]any{"work_mode": "battery", "charge_cut": cc},
    }, nil
}

func (d *Driver) SetMode(ctx context.Context, mode string) (driver.WriteResult, error) {
    return d.WriteParam(ctx, "work_mode", mode)
}

func (d *Driver) WriteParam(ctx context.Context, key string, value any) (driver.WriteResult, error) {
    // 1. Validate key/value against ParamDefs()
    // 2. Read current value if read-modify-write is needed
    // 3. Write to hardware and re-read to populate Verified, Before, After
    return driver.WriteResult{Verified: true, After: value}, nil
}
```

## Reference Drivers

- **Simple simulator**: [`drivers/mock/driver.go`](../drivers/mock/driver.go)
- **Full real-world hardware driver** (23 parameters, packed high/low byte registers, scaled floats, serialized relay mutex, retry & verify-by-reread): [`drivers/zamdon/driver.go`](../drivers/zamdon/driver.go)
