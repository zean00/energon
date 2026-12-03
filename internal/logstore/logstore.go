// Package logstore manages append-only JSONL event logs (shadow.jsonl).
package logstore

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Store appends timestamped JSON event records to shadow.jsonl and reads recent lines.
type Store struct {
	path string
	mu   sync.Mutex
}

// New creates a Store targeting path (e.g. <data_dir>/shadow.jsonl).
func New(path string) *Store {
	return &Store{path: path}
}

// Log adds a "ts" field (local ISO-8601 seconds) and appends rec as one JSON line.
func (s *Store) Log(rec map[string]any) {
	if s == nil || s.path == "" {
		return
	}
	cp := make(map[string]any, len(rec)+1)
	for k, v := range rec {
		cp[k] = v
	}
	cp["ts"] = time.Now().Format("2006-01-02T15:04:05")
	b, err := json.Marshal(cp)
	if err != nil {
		return
	}
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.MkdirAll(filepath.Dir(s.path), 0o755)
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(b)
	_ = f.Close()
}

// Tail returns up to the last n non-empty lines from the JSONL file.
func (s *Store) Tail(n int) []string {
	if s == nil || s.path == "" || n <= 0 {
		return []string{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.Open(s.path)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	buf := make([]string, 0, n)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		buf = append(buf, line)
		if len(buf) > n {
			buf = buf[1:]
		}
	}
	if buf == nil {
		return []string{}
	}
	return buf
}
