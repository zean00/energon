package history

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

func TestHistoryRecordStatsAndPrune(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	s.nowFn = func() time.Time { return fixed }
	s.curDay = "2026-12-03"

	// Record 2 samples 60 min apart: 1000W load, 500W charge, 1.5 kWh PV counter delta, 10% SoC drop
	pvw1, chg1, gen1 := 600.0, 500.0, 100.0
	pvw2, chg2, gen2 := 600.0, 500.0, 101.5
	s.Record("I1", driver.Telemetry{SoC: 80, LoadW: 1000, PVW: &pvw1, ChargeW: &chg1, GenKWh: &gen1}, "0103", 600)
	s.Record("I1", driver.Telemetry{SoC: 70, LoadW: 1000, PVW: &pvw2, ChargeW: &chg2, GenKWh: &gen2}, "battery", 660)
	s.Tick()

	q := s.Query("I1", 10.0, 14, "2026-12-03")
	if len(q.Rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(q.Rows))
	}
	st, ok := q.Stats.(*DayStats)
	if !ok || st == nil {
		t.Fatalf("missing stats: %+v", q)
	}
	if st.PVKWh == nil || *st.PVKWh != 1.5 {
		t.Fatalf("expected pv_kwh=1.5, got %v", st.PVKWh)
	}
	if st.LoadKWh != 1.0 || st.ChgKWh != 0.5 || st.DisKWhEst != 1.0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	// Prune keeps recent and deletes old files
	oldFile := filepath.Join(dir, "2025-01-01.json")
	_ = os.WriteFile(oldFile, []byte(`{"day":"2025-01-01","rows":{}}`), 0o644)
	s.Prune()
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatal("expected old history file to be pruned")
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-12-03.json")); err != nil {
		t.Fatal("today's history file should remain")
	}
}

func TestQuerySamples(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	s.nowFn = func() time.Time { return fixed }
	s.curDay = "2026-12-03"

	pv, chg, gen := 600.0, 500.0, 100.0
	// Today: I1 at 10:00 and 10:01, I2 at 10:00.
	s.Record("I1", driver.Telemetry{SoC: 60, LoadW: 2000, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "battery", 600)
	s.Record("I1", driver.Telemetry{SoC: 61, LoadW: 2100, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "0103", 601)
	s.Record("I2", driver.Telemetry{SoC: 70, LoadW: 3000}, "eco", 600)
	// Yesterday: legacy raw mode code "0103" must canonicalize to battery.
	yd := `{"day":"2026-12-01","rows":{"I1":[[300,55,1000,null,null,null,"0103"]]}}`
	if err := os.WriteFile(filepath.Join(dir, "2026-12-01.json"), []byte(yd), 0o644); err != nil {
		t.Fatal(err)
	}

	flp := func(r []any) string { return r[0].(string) + " " + r[1].(string) }

	// Default: 3 days back, sorted by time then inverter.
	q := s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1})
	if q.Count != 4 || q.From != "2026-12-01" || q.To != "2026-12-03" {
		t.Fatalf("count/from/to = %d %s %s, want 4 2026-12-01 2026-12-03", q.Count, q.From, q.To)
	}
	wantAsc := []string{
		"2026-12-01 05:00 I1",
		"2026-12-03 10:00 I1", "2026-12-03 10:00 I2", "2026-12-03 10:01 I1",
	}
	got := []string{flp(q.Rows[0]), flp(q.Rows[1]), flp(q.Rows[2]), flp(q.Rows[3])}
	if !reflect.DeepEqual(got, wantAsc) {
		t.Fatalf("asc order = %v, want %v", got, wantAsc)
	}

	// desc mirrors asc exactly.
	q = s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1, Sort: "desc"})
	wantDesc := []string{
		"2026-12-03 10:01 I1", "2026-12-03 10:00 I2", "2026-12-03 10:00 I1", "2026-12-01 05:00 I1",
	}
	got = []string{flp(q.Rows[0]), flp(q.Rows[1]), flp(q.Rows[2]), flp(q.Rows[3])}
	if !reflect.DeepEqual(got, wantDesc) {
		t.Fatalf("desc order = %v, want %v", got, wantDesc)
	}

	// desc + small limit keeps the NEWEST rows.
	q = s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1, Sort: "desc", Limit: 2})
	if q.Count != 2 || !q.Truncated {
		t.Fatalf("desc+limit2: count %d truncated %v, want 2 true", q.Count, q.Truncated)
	}
	if flp(q.Rows[0]) != "2026-12-03 10:01 I1" || flp(q.Rows[1]) != "2026-12-03 10:00 I2" {
		t.Fatalf("desc+limit2 kept %v / %v, want newest rows", flp(q.Rows[0]), flp(q.Rows[1]))
	}

	// Inverter filter + canonical mode filter (matches legacy 0103 too).
	q = s.QuerySamples(SamplesQuery{Invs: []string{"I1"}, Mode: "battery", TStart: -1, TEnd: -1})
	if q.Count != 3 {
		t.Fatalf("inv+mode filter count = %d, want 3", q.Count)
	}
	for _, r := range q.Rows {
		if r[1] != "I1" || r[7] != "battery" {
			t.Fatalf("row %v %v, want I1 battery", r[1], r[7])
		}
	}

	// Time-of-day window 10:00..10:00 keeps both 10:00 rows only.
	q = s.QuerySamples(SamplesQuery{TStart: 600, TEnd: 600})
	if q.Count != 2 || flp(q.Rows[0]) != "2026-12-03 10:00 I1" || flp(q.Rows[1]) != "2026-12-03 10:00 I2" {
		t.Fatalf("window filter = %v, want the two 10:00 rows", q.Count)
	}

	// SoC / load bounds.
	q = s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1, SocMin: fptr2(65)})
	if q.Count != 1 || q.Rows[0][1] != "I2" {
		t.Fatalf("soc_min 65 -> %d rows, want only I2", q.Count)
	}
	q = s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1, LoadMin: fptr2(2500)})
	if q.Count != 1 || q.Rows[0][1] != "I2" {
		t.Fatalf("load_min 2500 -> %d rows, want only I2", q.Count)
	}

	// Explicit from/to range (single day).
	q = s.QuerySamples(SamplesQuery{From: "2026-12-01", To: "2026-12-01", TStart: -1, TEnd: -1})
	if q.Count != 1 || flp(q.Rows[0]) != "2026-12-01 05:00 I1" {
		t.Fatalf("explicit range -> %d rows, want the yesterday row", q.Count)
	}
}

func fptr2(v float64) *float64 { return &v }

func TestRecentAvgLoad(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	// 00:10 — the 30-minute window reaches back into yesterday's file.
	now := time.Date(2026, 12, 4, 0, 10, 0, 0, time.Local)
	s.nowFn = func() time.Time { return now }
	s.curDay = "2026-12-04"

	pv, chg, gen := 1.0, 1.0, 100.0
	s.Record("I1", driver.Telemetry{SoC: 50, LoadW: 1000, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "0103", 5)
	s.Record("I1", driver.Telemetry{SoC: 50, LoadW: 3000, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "0103", 9)

	// Yesterday: two rows inside the window (23:40, 23:55) and one outside (23:20),
	// with a nil load that must be skipped.
	yd := `{"day":"2026-12-03","rows":{"I1":[[1400,60,null],[1420,60,300],[1435,60,500]]}}`
	if err := os.WriteFile(filepath.Join(dir, "2026-12-03.json"), []byte(yd), 0o644); err != nil {
		t.Fatal(err)
	}

	got := s.RecentAvgLoad("I1", 30, now)
	if want := (1000 + 3000 + 300 + 500) / 4.0; got != want {
		t.Fatalf("RecentAvgLoad = %v, want %v (cross-midnight window, nil skipped)", got, want)
	}

	// Fewer than 3 samples -> 0 (caller falls back to the overnight EWMA).
	if got := s.RecentAvgLoad("I2", 30, now); got != 0 {
		t.Fatalf("I2 has no samples, want 0, got %v", got)
	}
	s.Record("I2", driver.Telemetry{SoC: 40, LoadW: 800}, "0101", 9)
	s.Record("I2", driver.Telemetry{SoC: 40, LoadW: 800}, "0101", 10)
	if got := s.RecentAvgLoad("I2", 30, now); got != 0 {
		t.Fatalf("2 samples must still yield 0, got %v", got)
	}
}

func TestSampleAt(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	now := time.Date(2026, 12, 4, 10, 30, 0, 0, time.Local)
	s.nowFn = func() time.Time { return now }
	s.curDay = "2026-12-04"

	pv, chg, gen := 1.0, 1.0, 100.0
	s.Record("I1", driver.Telemetry{SoC: 80, LoadW: 1200, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "battery", 628)
	s.Record("I1", driver.Telemetry{SoC: 79, LoadW: 1300, PVW: &pv, ChargeW: &chg, GenKWh: &gen}, "battery", 630)

	// Exact-minute hit from today's in-memory rows.
	row, ok := s.SampleAt("I1", time.Date(2026, 12, 4, 10, 30, 20, 0, time.Local))
	if !ok {
		t.Fatal("expected a sample at 10:30")
	}
	if v, _ := HasFloat(row, 2); v != 1300 {
		t.Fatalf("load at 10:30 = %v, want 1300", v)
	}
	// Miss: minute never recorded.
	if _, ok := s.SampleAt("I1", time.Date(2026, 12, 4, 10, 29, 0, 0, time.Local)); ok {
		t.Fatal("10:29 has no sample, got one")
	}
	// Unknown inverter.
	if _, ok := s.SampleAt("I9", time.Date(2026, 12, 4, 10, 30, 0, 0, time.Local)); ok {
		t.Fatal("I9 has no samples, got one")
	}

	// Previous-day lookup from the day file (crossing midnight backwards).
	yd := `{"day":"2026-12-03","rows":{"I1":[[1420,60,300],[1422,60,400]]}}`
	if err := os.WriteFile(filepath.Join(dir, "2026-12-03.json"), []byte(yd), 0o644); err != nil {
		t.Fatal(err)
	}
	row, ok = s.SampleAt("I1", time.Date(2026, 12, 3, 23, 42, 0, 0, time.Local))
	if !ok {
		t.Fatal("expected yesterday 23:42 sample")
	}
	if v, _ := HasFloat(row, 2); v != 400 {
		t.Fatalf("load at yesterday 23:42 = %v, want 400", v)
	}
	if _, ok := s.SampleAt("I1", time.Date(2026, 12, 3, 23, 41, 0, 0, time.Local)); ok {
		t.Fatal("23:41 has no sample, got one")
	}
}

func TestQuerySamplesSortColumns(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	s.nowFn = func() time.Time { return fixed }
	s.curDay = "2026-12-03"

	// Yesterday's file carries a null load (file rows may have nils);
	// today gets three recorded rows with loads 300 / 0 / 500.
	yd := `{"day":"2026-12-02","rows":{"I1":[[1439,60,null,null,null,null,"battery"]]}}`
	if err := os.WriteFile(filepath.Join(dir, "2026-12-02.json"), []byte(yd), 0o644); err != nil {
		t.Fatal(err)
	}
	s.Record("I1", driver.Telemetry{SoC: 80, LoadW: 300}, "battery", 600)
	s.Record("I1", driver.Telemetry{SoC: 79}, "battery", 601) // no load reported
	s.Record("I1", driver.Telemetry{SoC: 81, LoadW: 500}, "eco", 602)

	col := func(r []any, i int) any { return r[i] }
	loads := func(q SampleResult) []any {
		out := make([]any, len(q.Rows))
		for i, r := range q.Rows {
			out[i] = col(r, 3)
		}
		return out
	}

	// load_desc: 500, 300, 0, then the null row last.
	q := s.QuerySamples(SamplesQuery{Days: 2, Sort: "load_desc", TStart: -1, TEnd: -1, Limit: 100})
	if q.Count != 4 {
		t.Fatalf("count = %d, want 4", q.Count)
	}
	got := loads(q)
	if got[0] != 500.0 || got[1] != 300.0 || got[3] != nil {
		t.Fatalf("load_desc = %v, want [500 300 0 nil]", got)
	}
	// load_asc: 0 first, null still last.
	q = s.QuerySamples(SamplesQuery{Days: 2, Sort: "load_asc", TStart: -1, TEnd: -1, Limit: 100})
	got = loads(q)
	if got[0] != 0.0 || got[1] != 300.0 || got[3] != nil {
		t.Fatalf("load_asc = %v, want [0 300 500 nil]", got)
	}

	// soc_asc: 60 (yesterday), 79, 80, 81.
	q = s.QuerySamples(SamplesQuery{Days: 2, Sort: "soc_asc", TStart: -1, TEnd: -1, Limit: 100})
	socs := []float64{col(q.Rows[0], 2).(float64), col(q.Rows[1], 2).(float64),
		col(q.Rows[2], 2).(float64), col(q.Rows[3], 2).(float64)}
	if socs[0] != 60 || socs[1] != 79 || socs[2] != 80 || socs[3] != 81 {
		t.Fatalf("soc_asc = %v, want [60 79 80 81]", socs)
	}

	// mode_desc: strings sort descending, eco first.
	q = s.QuerySamples(SamplesQuery{Days: 2, Sort: "mode_desc", TStart: -1, TEnd: -1, Limit: 100})
	if col(q.Rows[0], 7) != "eco" || col(q.Rows[3], 7) != "battery" {
		t.Fatalf("mode_desc first/last = %v / %v, want eco / battery", col(q.Rows[0], 7), col(q.Rows[3], 7))
	}

	// Desc + limit keeps the leading rows of the sorted order.
	q = s.QuerySamples(SamplesQuery{Days: 2, Sort: "soc_desc", TStart: -1, TEnd: -1, Limit: 1})
	if q.Count != 1 || col(q.Rows[0], 2) != 81.0 {
		t.Fatalf("soc_desc + limit 1: count %d soc %v, want the 81%% row", q.Count, col(q.Rows[0], 2))
	}

	// Token grammar.
	for _, tok := range []string{"time_asc", "load_desc", "mode_asc", "gen_desc", "asc", "desc",
		"ac_v_desc", "ac_out_v_asc", "batt_v_desc", "pv_v_asc", "op_state_desc"} {
		if !ValidSort(tok) {
			t.Fatalf("ValidSort(%q) = false, want true", tok)
		}
	}
	for _, tok := range []string{"load_up", "soc", "desc_asc", "time_asc_desc", "", "_asc", "fault_w_asc"} {
		if ValidSort(tok) {
			t.Fatalf("ValidSort(%q) = true, want false", tok)
		}
	}

	// Every result row carries the extended columns; the legacy file row
	// (stored before they existed) has them as nils.
	q = s.QuerySamples(SamplesQuery{Days: 2, Sort: "time_asc", TStart: -1, TEnd: -1, Limit: 100})
	if q.Count != 4 {
		t.Fatalf("count = %d, want 4", q.Count)
	}
	for i, r := range q.Rows {
		if len(r) != 14 {
			t.Fatalf("row %d has %d cells, want 14", i, len(r))
		}
	}
	if q.Rows[0][8] != nil || q.Rows[0][9] != nil || q.Rows[0][12] != nil {
		t.Fatalf("legacy row extended cells = %v %v %v, want nils", q.Rows[0][8], q.Rows[0][9], q.Rows[0][12])
	}
}

func TestSamplesExtendedFields(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	fixed := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	s.nowFn = func() time.Time { return fixed }
	s.curDay = "2026-12-03"

	pv, chg, gen := 600.0, 500.0, 100.0
	op := 2
	s.Record("I1", driver.Telemetry{
		SoC: 80, LoadW: 1200, PVW: &pv, ChargeW: &chg, GenKWh: &gen,
		ACInV: 230, ACOutV: driver.FloatPtr(229.5), BattV: driver.FloatPtr(52.8),
		PVV: driver.FloatPtr(72), OpState: &op, FaultW: []int{7, 3},
	}, "battery", 600)
	// A second row with no optional telemetry at all (ACInV still stored: 0).
	s.Record("I1", driver.Telemetry{SoC: 79, LoadW: 1300}, "battery", 601)
	s.Tick()

	q := s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1})
	if q.Count != 2 {
		t.Fatalf("count = %d, want 2", q.Count)
	}
	full, bare := q.Rows[0], q.Rows[1]
	if full[8] != 230.0 || full[9] != 229.5 || full[10] != 52.8 || full[11] != 72.0 || full[12] != 2.0 {
		t.Fatalf("extended cells = %v %v %v %v %v, want 230 229.5 52.8 72 2",
			full[8], full[9], full[10], full[11], full[12])
	}
	fw, ok := full[13].([]any)
	if !ok || len(fw) != 2 || fw[0] != 7.0 || fw[1] != 3.0 {
		t.Fatalf("fault_w cell = %v, want [7 3]", full[13])
	}
	if bare[8] != 0.0 || bare[9] != nil || bare[10] != nil || bare[13] != nil {
		t.Fatalf("bare row extended cells = %v %v %v %v, want 0 nil nil nil", bare[8], bare[9], bare[10], bare[13])
	}

	// batt_v sort puts the voltage-carrying row first, the bare one last.
	q = s.QuerySamples(SamplesQuery{TStart: -1, TEnd: -1, Sort: "batt_v_desc"})
	if q.Rows[0][10] != 52.8 || q.Rows[1][10] != nil {
		t.Fatalf("batt_v_desc = %v %v, want 52.8 then nil", q.Rows[0][10], q.Rows[1][10])
	}

	// Stored file row keeps the extended layout on disk.
	b, err := os.ReadFile(filepath.Join(dir, "2026-12-03.json"))
	if err != nil {
		t.Fatal(err)
	}
	var df struct {
		Rows map[string][][]any `json:"rows"`
	}
	if err := json.Unmarshal(b, &df); err != nil {
		t.Fatal(err)
	}
	rows := df.Rows["I1"]
	if len(rows[0]) != 13 {
		t.Fatalf("stored row width = %d, want 13", len(rows[0]))
	}
	if v, ok := rows[0][9].(float64); !ok || v != 52.8 {
		t.Fatalf("stored batt_v = %v (%T), want 52.8", rows[0][9], rows[0][9])
	}
	if fw, ok := rows[0][12].([]any); !ok || len(fw) != 2 {
		t.Fatalf("stored fault_w = %v, want [7 3]", rows[0][12])
	}
}
