// Package history stores and queries per-day 1-minute energy samples in
// history/YYYY-MM-DD.json, compatible with shadow_controller.py.
package history

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/energon-solar/energon/pkg/driver"
)

const KeepDays = 60

// DayFile matches the JSON schema written to history/YYYY-MM-DD.json.
// Each row is [tmin, soc, load_w, pv_w, chg_w, gen_kwh, mode?].
type DayFile struct {
	Day  string             `json:"day"`
	Rows map[string][][]any `json:"rows"`
}

// DayStats holds daily energy totals for one inverter.
type DayStats struct {
	Day       string   `json:"d,omitempty"`
	PVKWh     *float64 `json:"pv_kwh"`
	LoadKWh   float64  `json:"load_kwh"`
	ChgKWh    float64  `json:"chg_kwh"`
	DisKWhEst float64  `json:"dis_kwh_est"`
}

// QueryResult is the JSON payload returned by GET /history.
type QueryResult struct {
	Inv   string  `json:"inv"`
	Day   string  `json:"day,omitempty"`
	Rows  [][]any `json:"rows,omitempty"`
	Stats any     `json:"stats"`
}

// Store holds in-memory today's rows and persists per-day JSON files.
type Store struct {
	dir     string
	mu      sync.Mutex
	curDay  string
	curRows map[string][][]any
	nowFn   func() time.Time
}

// New initializes a history Store in dir (e.g. <data_dir>/history) and loads today's rows.
func New(dir string) *Store {
	s := &Store{
		dir:     dir,
		curRows: map[string][][]any{},
		nowFn:   time.Now,
	}
	today := s.nowFn().Format("2006-01-02")
	s.curDay = today
	if df := s.loadDayLocked(today); df.Rows != nil {
		s.curRows = df.Rows
	}
	return s
}

func (s *Store) loadDayLocked(day string) DayFile {
	raw, err := os.ReadFile(filepath.Join(s.dir, day+".json"))
	if err != nil {
		return DayFile{Day: day, Rows: map[string][][]any{}}
	}
	var df DayFile
	if json.Unmarshal(raw, &df) != nil || df.Rows == nil {
		return DayFile{Day: day, Rows: map[string][][]any{}}
	}
	return df
}

func (s *Store) saveDayLocked(day string, rows map[string][][]any) {
	if day == "" {
		return
	}
	_ = os.MkdirAll(s.dir, 0o755)
	b, err := json.Marshal(DayFile{Day: day, Rows: rows})
	if err != nil {
		return
	}
	tmp := filepath.Join(s.dir, day+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, filepath.Join(s.dir, day+".json"))
}

// Record appends one 1-minute sample for inverter invID from canonical Telemetry.
func (s *Store) Record(invID string, tel driver.Telemetry, mode string, tmin int) {
	var pvw, chgw, gen any
	if tel.PVW != nil {
		pvw = *tel.PVW
	}
	if tel.ChargeW != nil {
		chgw = *tel.ChargeW
	}
	if tel.GenKWh != nil {
		gen = *tel.GenKWh
	}
	var modeVal any
	if mode != "" {
		modeVal = driver.NormalizeMode(mode)
	}
	// Row layout (append-only: old day files may stop at index 6, readers
	// must treat missing trailing fields as absent):
	// [0 tmin, 1 soc, 2 load_w, 3 pv_w, 4 chg_w, 5 gen_kwh, 6 mode,
	//  7 ac_v, 8 ac_out_v, 9 batt_v, 10 pv_v, 11 op_state, 12 fault_w]
	var acout, battv, pvv, op any
	if tel.ACOutV != nil {
		acout = *tel.ACOutV
	}
	if tel.BattV != nil {
		battv = *tel.BattV
	}
	if tel.PVV != nil {
		pvv = *tel.PVV
	}
	if tel.OpState != nil {
		op = float64(*tel.OpState)
	}
	var fault any
	if len(tel.FaultW) > 0 {
		fw := make([]any, len(tel.FaultW))
		for i, w := range tel.FaultW {
			fw[i] = float64(w)
		}
		fault = fw
	}
	row := []any{float64(tmin), tel.SoC, tel.LoadW, pvw, chgw, gen, modeVal,
		tel.ACInV, acout, battv, pvv, op, fault}

	s.mu.Lock()
	defer s.mu.Unlock()
	today := s.nowFn().Format("2006-01-02")
	if s.curDay != today {
		if s.curDay != "" {
			s.saveDayLocked(s.curDay, s.curRows)
			s.pruneLocked()
		}
		s.curDay = today
		s.curRows = map[string][][]any{}
	}
	rows := s.curRows[invID]
	if len(rows) == 0 || asFloat(rows[len(rows)-1][0]) != float64(tmin) {
		s.curRows[invID] = append(rows, row)
	}
}

// Tick persists today's file to disk.
func (s *Store) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.curDay != "" {
		s.saveDayLocked(s.curDay, s.curRows)
	}
}

// Prune deletes history files older than KeepDays.
func (s *Store) Prune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
}

func (s *Store) pruneLocked() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	keep := map[string]bool{}
	today := s.nowFn()
	for i := 0; i < KeepDays; i++ {
		keep[today.AddDate(0, 0, -i).Format("2006-01-02")] = true
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		day := strings.TrimSuffix(name, ".json")
		if !keep[day] {
			_ = os.Remove(filepath.Join(s.dir, name))
		}
	}
}

func asFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

// HasFloat extracts a numeric sample-row column (ok=false when missing/nil).
func HasFloat(row []any, idx int) (float64, bool) { return hasFloat(row, idx) }

func hasFloat(row []any, idx int) (float64, bool) {
	if idx >= len(row) || row[idx] == nil {
		return 0, false
	}
	switch x := row[idx].(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// Stats computes daily energy totals from 1-minute rows.
func Stats(rows [][]any, bankKWh float64) *DayStats {
	if len(rows) == 0 {
		return nil
	}
	var pv *float64
	if g0, ok0 := hasFloat(rows[0], 5); ok0 {
		if g1, ok1 := hasFloat(rows[len(rows)-1], 5); ok1 {
			diff := g1 - g0
			if diff >= 0 && diff <= 200 {
				v := round2(diff)
				pv = &v
			}
		}
	}
	trap := func(ci int) float64 {
		tot := 0.0
		for i := 1; i < len(rows); i++ {
			a, okA := hasFloat(rows[i-1], ci)
			b, okB := hasFloat(rows[i], ci)
			t0, okT0 := hasFloat(rows[i-1], 0)
			t1, okT1 := hasFloat(rows[i], 0)
			if !okA || !okB || !okT0 || !okT1 {
				continue
			}
			dt := t1 - t0
			if dt < 0 {
				dt = 0
			}
			tot += (a + b) / 2.0 * dt
		}
		return tot / 60.0 / 1000.0
	}
	dis := 0.0
	for i := 1; i < len(rows); i++ {
		s0, ok0 := hasFloat(rows[i-1], 1)
		s1, ok1 := hasFloat(rows[i], 1)
		if ok0 && ok1 && s1 < s0 {
			dis += (s0 - s1) / 100.0 * bankKWh
		}
	}
	return &DayStats{
		PVKWh:     pv,
		LoadKWh:   round2(trap(2)),
		ChgKWh:    round2(trap(4)),
		DisKWhEst: round2(dis),
	}
}

// SamplesQuery filters raw 1-minute sample rows for the samples browser.
type SamplesQuery struct {
	Invs     []string // inverter ids to include (empty = all registered)
	From, To string   // YYYY-MM-DD bounds inclusive (From "" => To-(Days-1), To "" => today)
	Days     int      // used only when From == "" (default 3, max KeepDays)
	TStart   int      // minute-of-day window start (-1 = open)
	TEnd     int      // minute-of-day window end (-1 = open)
	Mode     string   // "" = any, else exact canonical mode match on row[6]
	SocMin   *float64 // inclusive bounds on row[1] (nil = open)
	SocMax   *float64
	LoadMin  *float64 // inclusive bounds on row[2]
	LoadMax  *float64
	Limit    int    // max rows returned after sort (default 20000)
	Sort     string // "<field>_<dir>" e.g. "time_asc", "load_desc"; legacy "asc"/"desc" = time
}

// SampleResult is the JSON payload for GET /samples.
// Each row is [ts "YYYY-MM-DD HH:MM", inv, soc, load_w, pv_w, chg_w, gen_kwh, mode?]
// with null for values the inverter did not report.
type SampleResult struct {
	Invs      []string `json:"invs"`
	From      string   `json:"from"`
	To        string   `json:"to"`
	Count     int      `json:"count"`
	Truncated bool     `json:"truncated,omitempty"`
	Rows      [][]any  `json:"rows"`
}

func dayList(from, to string, days int, now time.Time) []string {
	if to == "" {
		to = now.Format("2006-01-02")
	}
	if from == "" {
		if days < 1 {
			days = 3
		}
		if days > KeepDays {
			days = KeepDays
		}
		end, err := time.ParseInLocation("2006-01-02", to, time.Local)
		if err != nil {
			return []string{to}
		}
		from = end.AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	}
	start, err1 := time.ParseInLocation("2006-01-02", from, time.Local)
	end, err2 := time.ParseInLocation("2006-01-02", to, time.Local)
	if err1 != nil || err2 != nil || end.Before(start) {
		return []string{from}
	}
	out := make([]string, 0, int(end.Sub(start).Hours()/24)+1)
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format("2006-01-02"))
	}
	return out
}

// QuerySamples returns filtered raw sample rows across inverters and days,
// sorted by time then inverter id, capped at Limit rows.
func (s *Store) QuerySamples(q SamplesQuery) SampleResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowFn()
	toDay := q.To
	if toDay == "" {
		toDay = now.Format("2006-01-02")
	}
	days := dayList(q.From, toDay, q.Days, now)
	invs := q.Invs
	if len(invs) == 0 {
		for id := range s.curRows {
			invs = append(invs, id)
		}
		sort.Strings(invs)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20000
	}

	rows := make([][]any, 0, 1024)
	for _, day := range days {
		var df DayFile
		if day == s.curDay {
			df = DayFile{Day: day, Rows: s.curRows}
		} else {
			df = s.loadDayLocked(day)
		}
		for _, inv := range invs {
			for _, r := range df.Rows[inv] {
				tmin := int(asFloat(r[0]))
				if q.TStart >= 0 && tmin < q.TStart {
					continue
				}
				if q.TEnd >= 0 && tmin > q.TEnd {
					continue
				}
				mode := ""
				if len(r) > 6 {
					mode, _ = r[6].(string)
				}
				// Legacy day files store raw Modbus mode codes ("0103");
				// canonicalize so filtering and display match new rows.
				if mode != "" {
					mode = driver.NormalizeMode(mode)
				}
				if q.Mode != "" && mode != q.Mode {
					continue
				}
				if q.SocMin != nil || q.SocMax != nil {
					v, ok := hasFloat(r, 1)
					if !ok || (q.SocMin != nil && v < *q.SocMin) || (q.SocMax != nil && v > *q.SocMax) {
						continue
					}
				}
				if q.LoadMin != nil || q.LoadMax != nil {
					v, ok := hasFloat(r, 2)
					if !ok || (q.LoadMin != nil && v < *q.LoadMin) || (q.LoadMax != nil && v > *q.LoadMax) {
						continue
					}
				}
				out := make([]any, 0, 14)
				out = append(out, day+" "+fmtMinOfDay(tmin), inv)
				out = append(out, anyAt(r, 1), anyAt(r, 2), anyAt(r, 3), anyAt(r, 4), anyAt(r, 5))
				if mode != "" {
					out = append(out, mode)
				} else {
					out = append(out, nil)
				}
				// Extended telemetry fields (nil for legacy day files that
				// predate them): ac_v, ac_out_v, batt_v, pv_v, op_state, fault_w.
				out = append(out, anyAt(r, 7), anyAt(r, 8), anyAt(r, 9), anyAt(r, 10), anyAt(r, 11), anyAt(r, 12))
				rows = append(rows, out)
			}
		}
	}
	// Column sort; direction is baked into the comparator, so capping the
	// result afterwards keeps the leading rows of the requested order.
	fi, desc := 0, false
	if q.Sort != "" {
		if idx, d, ok := ParseSort(q.Sort); ok {
			fi, desc = idx, d
		}
	}
	sort.Slice(rows, func(i, j int) bool { return smpLess(rows[i], rows[j], fi, desc) })
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	return SampleResult{
		Invs: invs, From: days[0], To: days[len(days)-1],
		Count: len(rows), Truncated: truncated, Rows: rows,
	}
}

func anyAt(row []any, idx int) any {
	if idx < len(row) {
		return row[idx]
	}
	return nil
}

// sortFields maps sort tokens to flattened sample-result columns
// [ts, inv, soc, load, pv, chg, gen, mode, ac_v, ac_out_v, batt_v, pv_v, op_state, fault_w].
// fault_w is intentionally not sortable (free-form list).
var sortFields = map[string]int{
	"time": 0, "inv": 1, "soc": 2, "load": 3,
	"pv": 4, "chg": 5, "gen": 6, "mode": 7,
	"ac_v": 8, "ac_out_v": 9, "batt_v": 10, "pv_v": 11, "op_state": 12,
}

// cutLast is strings.Cut at the LAST separator, so multi-word field names
// ("op_state_desc" -> "op_state" + "desc") parse correctly.
func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

// ParseSort splits a /samples sort token ("<field>_<dir>"; legacy bare
// "asc"/"desc" mean time) into a column index and direction. ok=false for
// unknown tokens.
func ParseSort(s string) (idx int, desc, ok bool) {
	if s == "asc" || s == "desc" {
		return 0, s == "desc", true
	}
	f, d, found := cutLast(s, "_")
	if !found {
		return 0, false, false
	}
	i, known := sortFields[f]
	if !known || (d != "asc" && d != "desc") {
		return 0, false, false
	}
	return i, d == "desc", true
}

// ValidSort reports whether s is an accepted /samples sort token.
func ValidSort(s string) bool {
	_, _, ok := ParseSort(s)
	return ok
}

// smpLess orders two flattened sample rows by column idx; nils sort last in
// both directions, ties fall back to time then inverter following the sort
// direction (so desc is an exact mirror of asc, as before).
func smpLess(a, b []any, idx int, desc bool) bool {
	va, vb := a[idx], b[idx]
	switch {
	case va == nil && vb == nil:
	case va == nil:
		return false
	case vb == nil:
		return true
	default:
		if c := compareVal(va, vb); c != 0 {
			if desc {
				return c > 0
			}
			return c < 0
		}
	}
	if a[0] != b[0] {
		if desc {
			return a[0].(string) > b[0].(string)
		}
		return a[0].(string) < b[0].(string)
	}
	if desc {
		return a[1].(string) > b[1].(string)
	}
	return a[1].(string) < b[1].(string)
}

func compareVal(a, b any) int {
	if as, aok := a.(string); aok {
		bs, _ := b.(string)
		return strings.Compare(as, bs)
	}
	af, bf := asFloat(a), asFloat(b)
	switch {
	case af < bf:
		return -1
	case af > bf:
		return 1
	}
	return 0
}

func fmtMinOfDay(tmin int) string {
	if tmin < 0 {
		tmin = 0
	}
	if tmin > 1440 {
		tmin = 1440
	}
	return fmt.Sprintf("%02d:%02d", tmin/60, tmin%60)
}

// RecentAvgLoad returns the mean load_w over the last `minutes` of samples for
// invID (0 when fewer than 3 samples exist in the window). It reads today's
// in-memory rows plus the previous day's file when the window crosses midnight,
// so the estimate is restart-proof and survives the day boundary.
func (s *Store) RecentAvgLoad(invID string, minutes int, now time.Time) float64 {
	if minutes <= 0 {
		minutes = 30
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	windowStart := now.Add(-time.Duration(minutes) * time.Minute)
	sum, n := 0.0, 0
	scan := func(day string) {
		dayBase, err := time.ParseInLocation("2006-01-02", day, time.Local)
		if err != nil {
			return
		}
		var rows [][]any
		if day == s.curDay {
			rows = s.curRows[invID]
		} else {
			rows = s.loadDayLocked(day).Rows[invID]
		}
		for _, r := range rows {
			ts := dayBase.Add(time.Duration(int(asFloat(r[0]))) * time.Minute)
			if ts.Before(windowStart) || ts.After(now) {
				continue
			}
			if v, ok := hasFloat(r, 2); ok {
				sum += v
				n++
			}
		}
	}
	today := now.Format("2006-01-02")
	scan(today)
	if windowStart.Format("2006-01-02") != today {
		scan(now.AddDate(0, 0, -1).Format("2006-01-02"))
	}
	if n < 3 {
		return 0
	}
	return sum / float64(n)
}

// SampleAt returns the raw sample row for invID at the minute containing t
// (ok=false when no sample exists for that minute, e.g. during downtime).
// It reads today's in-memory rows or the matching day file, so lookups work
// immediately after a restart.
func (s *Store) SampleAt(invID string, t time.Time) ([]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	day := t.Format("2006-01-02")
	var rows [][]any
	if day == s.curDay {
		rows = s.curRows[invID]
	} else {
		rows = s.loadDayLocked(day).Rows[invID]
	}
	tmin := t.Hour()*60 + t.Minute()
	lo, hi := 0, len(rows) // rows are appended in ascending minute order
	for lo < hi {
		mid := (lo + hi) / 2
		if int(asFloat(rows[mid][0])) < tmin {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(rows) && int(asFloat(rows[lo][0])) == tmin {
		return rows[lo], true
	}
	return nil, false
}

// Query returns either one day's 1-minute rows + stats, or a multi-day summary list.
func (s *Store) Query(invID string, bankKWh float64, days int, day string) QueryResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if day != "" {
		var rows [][]any
		if day == s.curDay {
			rows = append([][]any(nil), s.curRows[invID]...)
		} else {
			rows = s.loadDayLocked(day).Rows[invID]
		}
		if rows == nil {
			rows = [][]any{}
		}
		return QueryResult{Inv: invID, Day: day, Rows: rows, Stats: Stats(rows, bankKWh)}
	}
	if days < 1 {
		days = 14
	}
	if days > 60 {
		days = 60
	}
	out := make([]DayStats, 0, days)
	today := s.nowFn()
	for i := days - 1; i >= 0; i-- {
		d := today.AddDate(0, 0, -i).Format("2006-01-02")
		var rows [][]any
		if d == s.curDay {
			rows = s.curRows[invID]
		} else {
			rows = s.loadDayLocked(d).Rows[invID]
		}
		if st := Stats(rows, bankKWh); st != nil {
			st.Day = d
			out = append(out, *st)
		}
	}
	return QueryResult{Inv: invID, Stats: out}
}
