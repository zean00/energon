package eybondrelay

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Logger writes human-readable stdout events and optional per-name JSONL files
// matching tproxy_relay.py's format: {"ts":"YYYY-MM-DD HH:MM:SS","ev":...}.
// Unlike the Python script (which opened and closed a file per frame), it keeps
// one persistent append file handle per dongle name to minimize SD card wear.
//
// With frameLogDays > 0 the active file <name>.jsonl is rotated to a dated
// archive <name>-YYYY-MM-DD.jsonl on day rollover, and archives older than
// frameLogDays days are deleted (SD-card friendly retention). frameLogDays = 0
// keeps the legacy single ever-growing file forever.
type Logger struct {
	dir          string
	frameLog     bool
	frameLogDays int
	stdout       io.Writer
	stdoutMu     sync.Mutex
	mu           sync.Mutex
	files        map[string]*fileWriter
	nowFn        func() time.Time
}

type fileWriter struct {
	mu  sync.Mutex
	f   *os.File
	day string // last day written to fw.f ("" until first open)
}

// NewLogger creates a Logger. If dir is empty, JSONL files are disabled
// (events still print to stdout). If frameLog is false, high-volume "frame"
// events are suppressed from both stdout and disk. frameLogDays > 0 enables
// daily rotation + retention pruning of archived day-files.
func NewLogger(dir string, frameLog bool, frameLogDays int, stdout io.Writer) *Logger {
	if stdout == nil {
		stdout = os.Stdout
	}
	if dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	return &Logger{
		dir:          dir,
		frameLog:     frameLog,
		frameLogDays: frameLogDays,
		stdout:       stdout,
		files:        map[string]*fileWriter{},
		nowFn:        time.Now,
	}
}

// Event logs an event for name (e.g. "I1", "I2", or a source IP).
func (l *Logger) Event(name, ev string, fields map[string]any) {
	if l == nil {
		return
	}
	if ev == "frame" && !l.frameLog {
		return
	}
	now := l.nowFn()
	if fields == nil {
		fields = map[string]any{}
	}
	kwJSON, _ := json.Marshal(fields)
	line := fmt.Sprintf("%s %s %s %s\n", now.Format("15:04:05"), name, ev, kwJSON)
	l.stdoutMu.Lock()
	_, _ = io.WriteString(l.stdout, line)
	l.stdoutMu.Unlock()

	if l.dir == "" {
		return
	}
	obj := make(map[string]any, len(fields)+2)
	obj["ts"] = now.Format("2006-01-02 15:04:05")
	obj["ev"] = ev
	for k, v := range fields {
		obj[k] = v
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return
	}
	b = append(b, '\n')
	fw := l.writerFor(name)
	if fw == nil {
		return
	}
	day := now.Format("2006-01-02")
	fw.mu.Lock()
	defer fw.mu.Unlock()
	path := filepath.Join(l.dir, name+".jsonl")
	if fw.f == nil {
		// First open in this process: an inherited file from a previous run whose
		// last write is on an older day is archived under that day first, so the
		// active <name>.jsonl always starts "today".
		if l.frameLogDays > 0 {
			if st, err := os.Stat(path); err == nil {
				stDay := st.ModTime().Format("2006-01-02")
				if stDay != day {
					_ = os.Rename(path, filepath.Join(l.dir, fmt.Sprintf("%s-%s.jsonl", name, stDay)))
				}
			}
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		fw.f = f
		fw.day = day
		l.pruneArchives(name, day)
	} else if fw.day != day && l.frameLogDays > 0 {
		// Day rollover: archive the finished file under its last-write day.
		_ = fw.f.Close()
		fw.f = nil
		if fw.day != "" {
			_ = os.Rename(path, filepath.Join(l.dir, fmt.Sprintf("%s-%s.jsonl", name, fw.day)))
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fw.day = ""
			return
		}
		fw.f = f
		fw.day = day
		l.pruneArchives(name, day)
	}
	if fw.f == nil {
		return
	}
	if _, err := fw.f.Write(b); err != nil {
		_ = fw.f.Close()
		fw.f = nil
		fw.day = ""
	}
}

// pruneArchives deletes <name>-YYYY-MM-DD.jsonl archives older than
// l.frameLogDays days (keeping the most recent frameLogDays dates incl. today).
func (l *Logger) pruneArchives(name, today string) {
	if l.frameLogDays <= 0 {
		return
	}
	cutoff, err := time.Parse("2006-01-02", today)
	if err != nil {
		return
	}
	cutoff = cutoff.AddDate(0, 0, -(l.frameLogDays - 1))
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	prefix := name + "-"
	for _, e := range entries {
		fn := e.Name()
		if !strings.HasPrefix(fn, prefix) || !strings.HasSuffix(fn, ".jsonl") {
			continue
		}
		datePart := strings.TrimSuffix(strings.TrimPrefix(fn, prefix), ".jsonl")
		d, err := time.Parse("2006-01-02", datePart)
		if err != nil || !d.Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(l.dir, fn))
	}
}

func (l *Logger) writerFor(name string) *fileWriter {
	// Guard against path traversal in unexpected peer names.
	safe := filepath.Base(name)
	if safe == "" || safe == "." || safe == "/" {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	fw, ok := l.files[safe]
	if !ok {
		fw = &fileWriter{}
		l.files[safe] = fw
	}
	return fw
}

// WriteHeartbeat writes the current Unix timestamp to <dir>/heartbeat.
func (l *Logger) WriteHeartbeat() {
	if l == nil || l.dir == "" {
		return
	}
	ts := fmt.Sprintf("%.6f\n", float64(l.nowFn().UnixNano())/1e9)
	tmp := filepath.Join(l.dir, "heartbeat.tmp")
	dst := filepath.Join(l.dir, "heartbeat")
	if err := os.WriteFile(tmp, []byte(ts), 0o644); err == nil {
		_ = os.Rename(tmp, dst)
	}
}

// Close closes all open JSONL file handles.
func (l *Logger) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, fw := range l.files {
		fw.mu.Lock()
		if fw.f != nil {
			_ = fw.f.Close()
			fw.f = nil
		}
		fw.mu.Unlock()
	}
}
