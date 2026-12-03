package calib

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

func fptr(v float64) *float64 { return &v }
func iptr(v int) *int         { return &v }

func TestCalibSelectedMultiDayAndAbort(t *testing.T) {
	dir := t.TempDir()
	realMode := true
	snaps := map[string]LiveSnap{
		"I1": {SoC: fptr(70), ChargeCut: iptr(95)},
		"I2": {SoC: fptr(65), ChargeCut: iptr(90)},
	}
	var writes []string
	failNextRestore := false
	mgr := New(
		filepath.Join(dir, "calib.json"),
		[]string{"I1", "I2"},
		func() bool { return realMode },
		func() map[string]LiveSnap { return snaps },
		func(inv string, pct int) (driver.WriteResult, error) {
			if failNextRestore && pct != 100 {
				return driver.WriteResult{}, fmt.Errorf("busy")
			}
			writes = append(writes, fmt.Sprintf("%s=%d", inv, pct))
			prev := 95
			if inv == "I2" {
				prev = 90
			}
			return driver.WriteResult{Verified: true, Before: prev, After: pct}, nil
		},
		nil, nil,
	)

	res := mgr.HandleOp(map[string]any{
		"op": "save",
		"config": map[string]any{
			"enabled": true, "scope": "selected", "inverters": []string{"I2"},
			"dow": 6, "time": "10:00", "max_days": 3, "restore_pct": 95,
		},
	})
	if res["ok"] != true {
		t.Fatalf("save failed: %+v", res)
	}

	// Sunday 10:00 triggers only I2
	sun := time.Date(2026, 12, 13, 10, 0, 0, 0, time.Local)
	mgr.Tick(sun)
	v := mgr.View()
	if !v.State.Active || len(writes) != 1 || writes[0] != "I2=100" || v.State.Targets["I2"].PrevCut != 90 {
		t.Fatalf("unexpected start state: %+v writes=%v", v.State, writes)
	}

	// Day 1 afternoon peaks 88%
	snaps["I2"] = LiveSnap{SoC: fptr(88), ChargeCut: iptr(90)}
	mgr.Tick(sun.Add(5 * time.Hour))
	if !mgr.View().State.Active || mgr.View().State.Targets["I2"].MaxSoC != 88 {
		t.Fatalf("expected active max_soc=88")
	}

	// Day 2 hits 100%, first restore fails, second succeeds
	snaps["I2"] = LiveSnap{SoC: fptr(100), ChargeCut: iptr(90)}
	failNextRestore = true
	mgr.Tick(sun.Add(27 * time.Hour))
	if !mgr.View().State.Active || mgr.View().State.Targets["I2"].Restored {
		t.Fatal("failed restore should keep calibration active for retry")
	}
	failNextRestore = false
	mgr.Tick(sun.Add(27*time.Hour + time.Minute))
	v2 := mgr.View()
	if v2.State.Active || v2.State.LastRun == nil || v2.State.LastRun.Outcome != "done" || writes[len(writes)-1] != "I2=90" {
		t.Fatalf("expected done + restored to 90: %+v writes=%v", v2.State, writes)
	}

	// Abort requires go:true in real mode
	snaps["I2"] = LiveSnap{SoC: fptr(60), ChargeCut: iptr(90)}
	mgr.Tick(sun.AddDate(0, 0, 7))
	if out := mgr.HandleOp(map[string]any{"op": "abort"}); out["ok"] != false {
		t.Fatal("abort without go:true should fail")
	}
	if out := mgr.HandleOp(map[string]any{"op": "abort", "go": true}); out["ok"] != true {
		t.Fatalf("abort with go:true failed: %+v", out)
	}
	if mgr.View().State.Active || mgr.View().State.LastRun.Outcome != "aborted" {
		t.Fatal("expected aborted state")
	}
}
