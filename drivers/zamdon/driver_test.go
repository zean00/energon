package zamdon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/energon-solar/energon/pkg/driver"
)

// Live I1 32-word hardware dump captured from Zamdon inverter.
var i1Regs = []int{
	0x0103, 68, 400, 3000, 50, 220, 4, 120,
	140, 135, 170, 153, 148, 112, 117, 122,
	132, 0, 133, 132, 3850, 3850, 2590, 296,
	0, 1, 2, 0, 0, 0x0A00, 0x5F05, 0x3214,
}

func TestParamDefsCountAndPrimary(t *testing.T) {
	d, err := New(driver.InverterMeta{ID: "I1", Brand: DriverName})
	if err != nil {
		t.Fatal(err)
	}
	defs := d.ParamDefs()
	if len(defs) != 23 {
		t.Fatalf("expected 23 params, got %d", len(defs))
	}
	primary := 0
	for _, p := range defs {
		if p.Primary {
			primary++
		}
		if p.ReadOnly {
			t.Fatalf("expected %s writable", p.Key)
		}
	}
	if primary != 6 {
		t.Fatalf("expected 6 primary params, got %d", primary)
	}
}

func TestDecodeSettingsAll23(t *testing.T) {
	snap, err := DecodeSettings(i1Regs)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Mode != "battery" || snap.ChargeGear == nil || *snap.ChargeGear != 0 {
		t.Fatalf("unexpected mode/gear: %+v", snap)
	}
	if snap.ChargeCut == nil || *snap.ChargeCut != 95 || *snap.DischargeCut != 5 || *snap.BackGate != 50 || *snap.AwayGate != 20 {
		t.Fatalf("unexpected primary gates: %+v", snap)
	}
	expect := map[string]any{
		"work_mode": "battery", "charge_gear": "C0",
		"charge_cut": 95, "discharge_cut": 5, "back_gate": 50, "away_gate": 20,
		"avg_charge_v": 14.0, "float_charge_v": 13.5, "low_v_protect": 11.2,
		"low_v_recover": 13.2, "inv_to_batt_v": 13.3, "inv_to_mains_v": 13.2,
		"charge_current": 68, "current_limit": 400, "power_value": 3000,
		"low_v_recover_soc": 10, "charge_cut_alt": 0,
		"output_voltage": "220VAC", "frequency": "50Hz",
		"battery_type":    "(GROWATT)Lithium",
		"battery_restart": "Battery recovery does not turn on",
		"remote_switch":   "Off state",
		"generator_mode":  "Normal mode",
	}
	for k, want := range expect {
		if got := snap.Params[k]; got != want {
			t.Errorf("param %s: got %#v, want %#v", k, got, want)
		}
	}
}

func TestMergeParamWordAndValidation(t *testing.T) {
	cases := []struct {
		key  string
		cur  uint16
		val  any
		want uint16
		bad  bool
	}{
		{"work_mode", 0x0203, "mains", 0x0201, false},
		{"work_mode", 0x0103, "eco", 0x0102, false},
		{"work_mode", 0x0103, "bogus", 0, true},
		{"battery_type", 0x0103, "(PYLONTECH -1)Lithium", 0x0303, false},
		{"battery_type", 0x0101, "Lead acid", 0x0001, false},
		{"battery_type", 0x0103, 9, 0, true},
		{"charge_cut", 0x5F05, 90, 0x5A05, false},
		{"discharge_cut", 0x5F05, 10, 0x5F0A, false},
		{"back_gate", 0x3214, 55, 0x3714, false},
		{"away_gate", 0x3214, 25, 0x3219, false},
		{"avg_charge_v", 140, 14.2, 142, false},
		{"avg_charge_v", 140, 14.25, 0, true},
		{"avg_charge_v", 140, 18.0, 0, true},
		{"avg_charge_v", 140, true, 0, true},
		{"charge_current", 68, 80, 80, false},
		{"charge_current", 68, 68.5, 0, true},
		{"low_v_recover_soc", 0x0A05, 15, 0x0F05, false},
		{"charge_cut_alt", 0x0A05, 20, 0x0A14, false},
		{"output_voltage", 220, "230VAC", 230, false},
		{"output_voltage", 220, "120VAC", 120, false},
		{"frequency", 50, "60Hz", 60, false},
		{"frequency", 50, "70Hz", 0, true},
		{"battery_restart", 0, "Battery restart", 1, false},
		{"remote_switch", 0, "Power-on state", 1, false},
		{"generator_mode", 0, "Generator mode", 1, false},
		{"generator_mode", 0, 2, 0, true},
	}
	for _, tc := range cases {
		got, err := MergeParamWord(tc.key, tc.cur, tc.val)
		if tc.bad {
			if err == nil {
				t.Errorf("%s(%v): expected error, got 0x%04x", tc.key, tc.val, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s(%v): unexpected err: %v", tc.key, tc.val, err)
			continue
		}
		if got != tc.want {
			t.Errorf("%s(%v): got 0x%04x, want 0x%04x", tc.key, tc.val, got, tc.want)
		}
	}
}

func TestDecodeTelemetryOpState(t *testing.T) {
	regs := make([]int, 22)
	regs[0] = 2200 // 220.0 V AC in
	regs[1] = 2188 // 218.8 V AC out
	regs[5] = 582  // 582 W load
	regs[10] = 2   // battery mode (not grid feeding)
	regs[13] = 92  // 92% SoC
	regs[14] = 532 // 53.2 V batt
	regs[16] = 100 // 10.0 A charge
	regs[18] = 720 // 72.0 V PV
	regs[19] = 966 // 966 kWh lifetime

	tel, err := DecodeTelemetry(regs)
	if err != nil {
		t.Fatal(err)
	}
	if tel.GridFeed == nil || *tel.GridFeed != false {
		t.Fatalf("expected GridFeed=false for w10=2, got %v", tel.GridFeed)
	}
	if tel.PVW == nil || *tel.PVW != 720.0 || *tel.ChargeW != 532.0 || *tel.PVV != 72.0 {
		t.Fatalf("unexpected pv/chg decode: %+v", tel)
	}

	regs[10] = 1
	tel2, _ := DecodeTelemetry(regs)
	if tel2.GridFeed == nil || *tel2.GridFeed != true {
		t.Fatalf("expected GridFeed=true for w10=1")
	}
}

func TestHTTPRelayReadWriteVerify(t *testing.T) {
	regs := append([]int(nil), i1Regs...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if parts[0] == "read" && parts[2] == setAddr {
			_ = json.NewEncoder(w).Encode(map[string]any{"regs": regs})
			return
		}
		if parts[0] == "write" {
			if r.URL.Query().Get("go") != "yes" {
				http.Error(w, "missing go=yes", 400)
				return
			}
			addr, _ := strconv.ParseUint(strings.TrimPrefix(parts[2], "0106"), 16, 16)
			val, _ := strconv.ParseUint(parts[3], 16, 16)
			regs[int(addr)-0x4000] = int(val)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfgJSON, _ := json.Marshal(Config{RelayURL: srv.URL, DeviceID: "I1", RetryDelay: 0})
	drvIface, err := New(driver.InverterMeta{ID: "I1", Brand: DriverName, Config: cfgJSON})
	if err != nil {
		t.Fatal(err)
	}
	drv := drvIface.(*Driver)
	drv.retryDelay = 0
	drv.verifyWait = 0

	res, err := drv.WriteParam(context.Background(), "charge_cut", 90)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Verified || res.Before != 95 || res.After != 90 {
		t.Fatalf("unexpected write result: %+v", res)
	}
	if regs[30] != 0x5A05 {
		t.Fatalf("expected 0x5A05 preserving lo byte, got 0x%04x", regs[30])
	}

	// SetMode rejects eco (only mains/battery allowed for automated rules)
	if _, err := drv.SetMode(context.Background(), "eco"); err == nil {
		t.Fatal("SetMode(eco) should fail")
	}
	res2, err := drv.SetMode(context.Background(), "mains")
	if err != nil || !res2.Verified || res2.After != "mains" {
		t.Fatalf("SetMode(mains) failed: %+v %v", res2, err)
	}
	if fmt.Sprintf("%04x", regs[0]) != "0101" {
		t.Fatalf("expected 0x0101 preserving hi byte, got 0x%04x", regs[0])
	}
}

func TestDecodeTelemetryBattVFaultW(t *testing.T) {
	regs := make([]int, 22)
	regs[0] = 2200
	regs[1] = 2190
	regs[5] = 582
	regs[10] = 2
	regs[13] = 92
	regs[14] = 528 // 52.8 V battery
	tel, err := DecodeTelemetry(regs)
	if err != nil {
		t.Fatal(err)
	}
	if tel.BattV == nil || *tel.BattV != 52.8 {
		t.Fatalf("BattV = %v, want 52.8", tel.BattV)
	}
	if len(tel.FaultW) != 0 {
		t.Fatalf("healthy words must yield no fault candidates, got %v", tel.FaultW)
	}

	// Battery MCB trip scenario: terminal voltage collapses and fault-candidate
	// words (0x300F, 0x3011, 0x3014 — NOT word 8, which is AC-in frequency)
	// go nonzero.
	regs[14] = 12 // 1.2 V
	regs[15] = 7
	regs[20] = 3
	tel, _ = DecodeTelemetry(regs)
	if tel.BattV == nil || *tel.BattV != 1.2 {
		t.Fatalf("BattV = %v, want 1.2", tel.BattV)
	}
	if len(tel.FaultW) != 2 || tel.FaultW[0] != 7 || tel.FaultW[1] != 3 {
		t.Fatalf("FaultW = %v, want [7 3]", tel.FaultW)
	}

	// Word 8 carries the AC-in frequency (×10), never a fault candidate.
	regs[8] = 500
	tel, _ = DecodeTelemetry(regs)
	if len(tel.FaultW) != 2 || tel.FaultW[0] != 7 || tel.FaultW[1] != 3 {
		t.Fatalf("FaultW = %v, word 8 (AC freq) must be ignored", tel.FaultW)
	}
}
