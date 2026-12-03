// Package alerts manages alerts.json and asynchronous channel delivery
// (Telegram built-in; extensible to additional channels).
package alerts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TelegramConfig holds Telegram Bot API channel configuration.
type TelegramConfig struct {
	Enabled bool   `json:"enabled"`
	Token   string `json:"token"`
	ChatID  string `json:"chat_id"`
	Silent  bool   `json:"silent"`
}

// Channels holds all configured alert delivery channels.
type Channels struct {
	Telegram TelegramConfig `json:"telegram"`
}

// Config mirrors alerts.json on disk.
type Config struct {
	Events   map[string]bool `json:"events"`
	Channels Channels        `json:"channels"`
}

// ChatInfo is one discovered Telegram chat from getUpdates.
type ChatInfo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// DefaultConfig returns the baseline alerts configuration.
func DefaultConfig() Config {
	return Config{
		Events: map[string]bool{
			"grid_out":      true,
			"grid_clear":    true,
			"exec":          true,
			"rule_match":    true,
			"read_fail":     false,
			"calib":         true,
			"pv_drop":       true,
			"battery_fault": true,
			"battery_clear": true,
		},
		Channels: Channels{
			Telegram: TelegramConfig{},
		},
	}
}

type queuedMsg struct {
	chanName string
	text     string
}

// Dispatcher gates, queues, and delivers alert notifications.
type Dispatcher struct {
	path      string
	mu        sync.Mutex
	cfg       Config
	q         chan queuedMsg
	failAt    map[string]time.Time
	backoff   time.Duration
	tgBaseURL string
	client    *http.Client
	onLog     func(map[string]any)
	// sendHook lets tests intercept outgoing channel sends.
	sendHook func(chanName, text string, silent bool) error
}

// New creates a Dispatcher backed by path (e.g. <data_dir>/alerts.json).
func New(path string, onLog func(map[string]any)) *Dispatcher {
	d := &Dispatcher{
		path:      path,
		cfg:       DefaultConfig(),
		q:         make(chan queuedMsg, 64),
		failAt:    map[string]time.Time{},
		backoff:   300 * time.Second,
		tgBaseURL: "https://api.telegram.org",
		client:    &http.Client{Timeout: 10 * time.Second},
		onLog:     onLog,
	}
	d.Load()
	return d
}

// StartWorker launches the background delivery goroutine.
func (d *Dispatcher) StartWorker() {
	go func() {
		for item := range d.q {
			d.deliver(item.chanName, item.text)
		}
	}()
}

// Load reads alerts.json, merging into defaults so new event keys get defaults.
func (d *Dispatcher) Load() {
	merged := DefaultConfig()
	raw, err := os.ReadFile(d.path)
	if err == nil {
		var g struct {
			Events   map[string]bool `json:"events"`
			Channels struct {
				Telegram *TelegramConfig `json:"telegram"`
			} `json:"channels"`
		}
		if json.Unmarshal(raw, &g) == nil {
			for k, v := range g.Events {
				if _, known := merged.Events[k]; known {
					merged.Events[k] = v
				}
			}
			if g.Channels.Telegram != nil {
				merged.Channels.Telegram = *g.Channels.Telegram
			}
		}
	}
	d.mu.Lock()
	d.cfg = merged
	d.mu.Unlock()
}

func (d *Dispatcher) save() {
	d.mu.Lock()
	b, err := json.MarshalIndent(d.cfg, "", " ")
	d.mu.Unlock()
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(d.path), 0o755)
	tmp := d.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, d.path)
	_ = os.Chmod(d.path, 0o600)
}

// View returns a masked copy of Config suitable for GET /alerts.
func (d *Dispatcher) View() Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	ev := make(map[string]bool, len(d.cfg.Events))
	for k, v := range d.cfg.Events {
		ev[k] = v
	}
	tg := d.cfg.Channels.Telegram
	if len(tg.Token) >= 8 {
		tg.Token = "..." + tg.Token[len(tg.Token)-4:]
	} else {
		tg.Token = ""
	}
	return Config{Events: ev, Channels: Channels{Telegram: tg}}
}

// Alert enqueues text to all enabled channels if kind is empty or enabled in Events.
func (d *Dispatcher) Alert(text, kind string) bool {
	d.mu.Lock()
	if kind != "" && !d.cfg.Events[kind] {
		d.mu.Unlock()
		return false
	}
	tg := d.cfg.Channels.Telegram
	d.mu.Unlock()
	if !tg.Enabled || tg.Token == "" || tg.ChatID == "" {
		return false
	}
	select {
	case d.q <- queuedMsg{chanName: "telegram", text: text}:
		return true
	default:
		if d.onLog != nil {
			d.onLog(map[string]any{"ev": "alert_drop", "chan": "telegram", "reason": "queue_full"})
		}
		return false
	}
}

func (d *Dispatcher) deliver(chanName, text string) {
	d.mu.Lock()
	tg := d.cfg.Channels.Telegram
	lastFail := d.failAt[chanName]
	backoff := d.backoff
	hook := d.sendHook
	d.mu.Unlock()

	if chanName != "telegram" || !tg.Enabled {
		return
	}
	if !lastFail.IsZero() {
		if wait := backoff - time.Since(lastFail); wait > 0 {
			time.Sleep(wait)
		}
	}
	var err error
	if hook != nil {
		err = hook(chanName, text, tg.Silent)
	} else {
		err = d.tgSend(tg.Token, tg.ChatID, text, tg.Silent)
	}
	if err != nil {
		d.mu.Lock()
		d.failAt[chanName] = time.Now()
		d.mu.Unlock()
		if d.onLog != nil {
			msg := err.Error()
			if len(msg) > 140 {
				msg = msg[:140]
			}
			d.onLog(map[string]any{"ev": "alert_fail", "chan": chanName, "err": msg})
		}
		return
	}
	d.mu.Lock()
	d.failAt[chanName] = time.Time{}
	d.mu.Unlock()
	if d.onLog != nil {
		d.onLog(map[string]any{"ev": "alert_sent", "chan": chanName})
	}
}

func (d *Dispatcher) tgAPI(token, method string, body any) (map[string]any, error) {
	u := fmt.Sprintf("%s/bot%s/%s", strings.TrimRight(d.tgBaseURL, "/"), token, method)
	var req *http.Request
	var err error
	if body != nil {
		b, _ := json.Marshal(body)
		req, err = http.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	} else {
		req, err = http.NewRequest(http.MethodGet, u, nil)
	}
	if err != nil {
		return nil, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode >= 400 {
		return out, fmt.Errorf("telegram HTTP %d", resp.StatusCode)
	}
	return out, nil
}

func (d *Dispatcher) tgSend(token, chatID, text string, silent bool) error {
	_, err := d.tgAPI(token, "sendMessage", map[string]any{
		"chat_id":              chatID,
		"text":                 text,
		"disable_notification": silent,
	})
	return err
}

// LookupChats calls Telegram getUpdates to find recent chat IDs.
func (d *Dispatcher) LookupChats() ([]ChatInfo, error) {
	d.mu.Lock()
	tok := d.cfg.Channels.Telegram.Token
	d.mu.Unlock()
	if tok == "" {
		return nil, fmt.Errorf("save a bot token first")
	}
	out, err := d.tgAPI(tok, "getUpdates", nil)
	if err != nil {
		return nil, err
	}
	seen := map[string]string{}
	results, _ := out["result"].([]any)
	for _, raw := range results {
		u, _ := raw.(map[string]any)
		var msg map[string]any
		for _, k := range []string{"message", "channel_post", "my_chat_member"} {
			if m, ok := u[k].(map[string]any); ok {
				msg = m
				break
			}
		}
		if msg == nil {
			continue
		}
		chat, _ := msg["chat"].(map[string]any)
		if chat == nil {
			continue
		}
		idVal := chat["id"]
		if idVal == nil {
			continue
		}
		idStr := fmt.Sprintf("%.0f", toFloat(idVal))
		title, _ := chat["title"].(string)
		if title == "" {
			fn, _ := chat["first_name"].(string)
			un, _ := chat["username"].(string)
			title = strings.TrimSpace(fn + " " + un)
		}
		if title == "" {
			title = idStr
		}
		seen[idStr] = title
	}
	chats := make([]ChatInfo, 0, len(seen))
	for id, title := range seen {
		chats = append(chats, ChatInfo{ID: id, Title: title})
	}
	return chats, nil
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	}
	return 0
}

// HandleOp processes POST /alerts operations (save, lookup, test).
func (d *Dispatcher) HandleOp(body map[string]any, testLine string) map[string]any {
	op, _ := body["op"].(string)
	switch op {
	case "save":
		cfgMap, ok := body["config"].(map[string]any)
		if !ok {
			return map[string]any{"ok": false, "error": "bad config"}
		}
		d.mu.Lock()
		if evMap, ok := cfgMap["events"].(map[string]any); ok {
			for k := range d.cfg.Events {
				if v, exists := evMap[k]; exists {
					if b, ok := v.(bool); ok {
						d.cfg.Events[k] = b
					}
				}
			}
		}
		if chMap, ok := cfgMap["channels"].(map[string]any); ok {
			if tgMap, ok := chMap["telegram"].(map[string]any); ok {
				if v, ok := tgMap["enabled"].(bool); ok {
					d.cfg.Channels.Telegram.Enabled = v
				}
				if v, ok := tgMap["silent"].(bool); ok {
					d.cfg.Channels.Telegram.Silent = v
				}
				if v, ok := tgMap["chat_id"].(string); ok {
					d.cfg.Channels.Telegram.ChatID = strings.TrimSpace(v)
				}
				if v, ok := tgMap["token"].(string); ok {
					tok := strings.TrimSpace(v)
					if tok != "" && !strings.HasPrefix(tok, "...") {
						d.cfg.Channels.Telegram.Token = tok
					}
				}
			}
		}
		d.mu.Unlock()
		d.save()
		if d.onLog != nil {
			d.onLog(map[string]any{"ev": "alert_change"})
		}
		return map[string]any{"ok": true, "config": d.View()}

	case "lookup":
		chats, err := d.LookupChats()
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		return map[string]any{"ok": true, "chats": chats}

	case "test":
		d.mu.Lock()
		tg := d.cfg.Channels.Telegram
		hook := d.sendHook
		d.mu.Unlock()
		if !tg.Enabled || tg.Token == "" || tg.ChatID == "" {
			return map[string]any{"ok": false, "error": "enable telegram and fill token + chat id first"}
		}
		msg := "Test alert from energon controller — " + testLine
		var err error
		if hook != nil {
			err = hook("telegram", msg, tg.Silent)
		} else {
			err = d.tgSend(tg.Token, tg.ChatID, msg, tg.Silent)
		}
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		return map[string]any{"ok": true}
	}
	return map[string]any{"ok": false, "error": "bad op"}
}
