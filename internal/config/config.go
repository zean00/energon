// Package config loads energon.json and applies safe defaults.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/energon-solar/energon/pkg/driver"
)

// Config is the top-level runtime configuration for energon.
type Config struct {
	Listen           string                `json:"listen"`
	DataDir          string                `json:"data_dir"`
	CycleS           int                   `json:"cycle_s"`
	StaleS           int                   `json:"stale_s"`
	ExecCooldownS    int                   `json:"exec_cooldown_s"`
	ModeLockS        int                   `json:"mode_lock_s"`
	RefreshCooldownS int                   `json:"refresh_cooldown_s"`
	GridVMin         float64               `json:"grid_v_min"`
	GridLabel        string                `json:"grid_label"`
	InterPollGapS    int                   `json:"inter_poll_gap_s"`
	Inverters        []driver.InverterMeta `json:"inverters"`
}

// Default returns a sane baseline Config (without inverters).
func Default() Config {
	return Config{
		Listen:           ":5027",
		DataDir:          ".",
		CycleS:           60,
		StaleS:           180,
		ExecCooldownS:    900,
		ModeLockS:        3600,
		RefreshCooldownS: 8,
		GridVMin:         180.0,
		GridLabel:        "Grid",
		InterPollGapS:    0,
	}
}

// DefaultMock returns a ready-to-run zero-hardware two-inverter demo configuration.
func DefaultMock() Config {
	cfg := Default()
	cfg.CycleS = 10
	cfg.Inverters = []driver.InverterMeta{
		{
			ID:             "INV1",
			Name:           "Main House (Mock)",
			Brand:          "mock",
			RatedW:         5000,
			BankKWh:        10.0,
			SeedOvernightW: 600,
			Config: json.RawMessage(`{
				"initial_mode": "battery",
				"initial_soc": 78.0,
				"base_load_w": 750.0,
				"peak_pv_w": 2800.0,
				"supports_charge_gear": true
			}`),
		},
		{
			ID:             "INV2",
			Name:           "Workshop (Mock)",
			Brand:          "mock",
			RatedW:         3000,
			BankKWh:        5.0,
			SeedOvernightW: 350,
			Config: json.RawMessage(`{
				"initial_mode": "mains",
				"initial_soc": 55.0,
				"base_load_w": 420.0,
				"peak_pv_w": 1600.0,
				"supports_charge_gear": false
			}`),
		},
	}
	return cfg
}

// Load reads and validates a JSON configuration file.
func Load(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := Default()
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate normalizes defaults and checks required fields.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = ":5027"
	}
	if strings.TrimSpace(c.DataDir) == "" {
		c.DataDir = "."
	}
	if c.CycleS <= 0 {
		c.CycleS = 60
	}
	if c.StaleS <= 0 {
		c.StaleS = 180
	}
	if c.ExecCooldownS < 0 {
		c.ExecCooldownS = 900
	}
	if c.ModeLockS < 0 {
		c.ModeLockS = 3600
	}
	if c.RefreshCooldownS < 0 {
		c.RefreshCooldownS = 8
	}
	if c.GridVMin <= 0 {
		c.GridVMin = 180.0
	}
	if strings.TrimSpace(c.GridLabel) == "" {
		c.GridLabel = "Grid"
	}
	if len(c.Inverters) == 0 {
		return fmt.Errorf("config must define at least one inverter")
	}
	seen := map[string]bool{}
	for i := range c.Inverters {
		inv := &c.Inverters[i]
		inv.ID = strings.TrimSpace(inv.ID)
		if inv.ID == "" {
			return fmt.Errorf("inverters[%d]: id is required", i)
		}
		if seen[inv.ID] {
			return fmt.Errorf("duplicate inverter id %q", inv.ID)
		}
		seen[inv.ID] = true
		if strings.TrimSpace(inv.Name) == "" {
			inv.Name = inv.ID
		}
		if strings.TrimSpace(inv.Brand) == "" {
			return fmt.Errorf("inverter %q: driver is required", inv.ID)
		}
		if inv.RatedW <= 0 {
			return fmt.Errorf("inverter %q: rated_w must be > 0", inv.ID)
		}
		if inv.BankKWh <= 0 {
			return fmt.Errorf("inverter %q: bank_kwh must be > 0", inv.ID)
		}
		if inv.SeedOvernightW <= 0 {
			inv.SeedOvernightW = inv.RatedW * 0.15
		}
	}
	return nil
}
