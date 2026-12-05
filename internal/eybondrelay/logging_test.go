package eybondrelay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func readAll(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// TestLoggerDayRotationAndRetention verifies frameLogDays > 0: daily archives,
// startup inherit-rename, retention pruning, and same-day restart append.
func TestLoggerDayRotationAndRetention(t *testing.T) {
	dir := t.TempDir()
	l := NewLogger(dir, true, 7, os.Stdout)
	day := func(s string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}

	// Day 1: write an event, then move the clock 2 days ahead and write again
	// (a realistic rollover gap — the finished day must stay within retention).
	l.nowFn = func() time.Time { return day("2026-11-01 10:00:00") }
	l.Event("I1", "frame", map[string]any{"raw": "aa"})
	if got := readAll(t, filepath.Join(dir, "I1.jsonl")); !strings.Contains(got, `"ev":"frame"`) {
		t.Fatalf("day-1 write missing: %q", got)
	}

	l.nowFn = func() time.Time { return day("2026-11-03 10:00:05") }
	l.Event("I1", "frame", map[string]any{"raw": "bb"})

	// Day-1 file must be archived under its last-write day; active file holds only today's line.
	arch := readAll(t, filepath.Join(dir, "I1-2026-11-01.jsonl"))
	if !strings.Contains(arch, `"raw":"aa"`) || strings.Contains(arch, `"raw":"bb"`) {
		t.Fatalf("archive content wrong: %q", arch)
	}
	act := readAll(t, filepath.Join(dir, "I1.jsonl"))
	if strings.Contains(act, `"raw":"aa"`) || !strings.Contains(act, `"raw":"bb"`) {
		t.Fatalf("active file should hold only the new day's line: %q", act)
	}

	// Retention: seed an old archive and a recent one; the Nov-10 event
	// (cutoff = Nov 4) must delete the former and keep the latter.
	old := filepath.Join(dir, "I1-2026-10-31.jsonl")
	recent := filepath.Join(dir, "I1-2026-11-05.jsonl")
	for _, p := range []string{old, recent} {
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l.nowFn = func() time.Time { return day("2026-11-10 10:00:00") } // cutoff = 2026-11-04
	l.Event("I1", "frame", map[string]any{"raw": "cc"})
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("archive older than frameLogDays not deleted (err=%v)", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent archive wrongly deleted: %v", err)
	}

	// Per-name scoping: I1's rotation must not touch I2 archives; I2's own
	// rotation prunes I2's stale archive.
	i2arch := filepath.Join(dir, "I2-2026-10-01.jsonl")
	if err := os.WriteFile(i2arch, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(i2arch); err != nil {
		t.Fatalf("I1 prune deleted I2 archive: %v", err)
	}
	l.Event("I2", "frame", map[string]any{"raw": "x"}) // I2 first open -> prune I2 archives
	if _, err := os.Stat(i2arch); !os.IsNotExist(err) {
		t.Fatalf("I2 archive older than frameLogDays not deleted by I2 rotation (err=%v)", err)
	}
	l.Close()
}

// TestLoggerInheritAndSameDayRestart covers first-open behavior: a stale
// inherited file is archived by mtime day, a fresh one is appended to.
// Times anchor on the real clock: the logger decides "stale" by comparing the
// file's mtime day (set here by WriteFile/Chtimes in real time) against
// nowFn's day, so a hardcoded pretend-date breaks whenever the suite runs on a
// later real day.
func TestLoggerInheritAndSameDayRestart(t *testing.T) {
	dir := t.TempDir()
	l := NewLogger(dir, true, 7, os.Stdout)
	now := time.Now()
	l.nowFn = func() time.Time { return now }
	yday := now.AddDate(0, 0, -1).Format("2006-01-02")

	// Same-day restart: existing file with today's mtime must be appended to.
	p := filepath.Join(dir, "I1.jsonl")
	seed := `{"ts":"` + now.Format("2006-01-02 15:04:05") + `","ev":"frame"}` + "\n"
	if err := os.WriteFile(p, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	l.Event("I1", "frame", map[string]any{"raw": "aa"})
	got := readAll(t, p)
	if strings.Count(got, "\n") != 2 {
		t.Fatalf("same-day restart should append in place: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "I1-"+yday+".jsonl")); !os.IsNotExist(err) {
		t.Fatalf("unexpected archive from same-day restart: %v", err)
	}
	l.Close()

	// Stale inherited file (yesterday's mtime) must be archived on first open.
	l2 := NewLogger(dir, true, 7, os.Stdout)
	l2.nowFn = func() time.Time { return now }
	yesterday := now.AddDate(0, 0, -1)
	if err := os.Chtimes(p, yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	l2.Event("I1", "frame", map[string]any{"raw": "bb"})
	arch := readAll(t, filepath.Join(dir, "I1-"+yday+".jsonl"))
	if !strings.Contains(arch, seed) {
		t.Fatalf("stale inherited file not archived intact: %q", arch)
	}
	if !strings.Contains(readAll(t, p), `"raw":"bb"`) {
		t.Fatal("fresh active file missing new event")
	}
	l2.Close()
}

// TestLoggerDaysZeroKeepsSingleFile verifies the legacy mode: no rotation, no pruning.
func TestLoggerDaysZeroKeepsSingleFile(t *testing.T) {
	dir := t.TempDir()
	l := NewLogger(dir, true, 0, os.Stdout)
	day := func(s string) time.Time {
		tm, _ := time.ParseInLocation("2006-01-02 15:04:05", s, time.Local)
		return tm
	}
	l.nowFn = func() time.Time { return day("2026-11-01 10:00:00") }
	l.Event("I1", "frame", map[string]any{"raw": "aa"})
	l.nowFn = func() time.Time { return day("2026-12-15 10:00:00") } // 44 days later
	l.Event("I1", "frame", map[string]any{"raw": "bb"})

	got := readAll(t, filepath.Join(dir, "I1.jsonl"))
	if !strings.Contains(got, `"raw":"aa"`) || !strings.Contains(got, `"raw":"bb"`) {
		t.Fatalf("days=0 must keep a single ever-growing file: %q", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "I1-") {
			t.Fatalf("days=0 must not create archives, found %s", e.Name())
		}
	}
	l.Close()
}
