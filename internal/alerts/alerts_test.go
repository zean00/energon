package alerts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlertsSaveMaskGateAndDeliver(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "alerts.json")
	var logs []map[string]any
	d := New(path, func(r map[string]any) { logs = append(logs, r) })

	sentCh := make(chan string, 4)
	d.sendHook = func(ch, text string, silent bool) error {
		sentCh <- ch + ":" + text
		return nil
	}

	res := d.HandleOp(map[string]any{
		"op": "save",
		"config": map[string]any{
			"events": map[string]any{
				"grid_out": true, "exec": true, "rule_match": true, "read_fail": false,
			},
			"channels": map[string]any{
				"telegram": map[string]any{
					"enabled": true, "token": "123456:ABCDEFGH", "chat_id": "999", "silent": false,
				},
			},
		},
	}, "grid OK")
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("save failed: %+v", res)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 perms, got %o", info.Mode().Perm())
	}
	view := d.View()
	if view.Channels.Telegram.Token != "...EFGH" {
		t.Fatalf("expected masked token ...EFGH, got %q", view.Channels.Telegram.Token)
	}
	// Saving with masked token preserves real token
	d.HandleOp(map[string]any{
		"op": "save",
		"config": map[string]any{
			"channels": map[string]any{
				"telegram": map[string]any{"token": "...EFGH", "silent": true},
			},
		},
	}, "")
	if d.View().Channels.Telegram.Token != "...EFGH" || !d.View().Channels.Telegram.Silent {
		t.Fatalf("masked token overwrite bug: %+v", d.View())
	}

	// Event gating
	if d.Alert("dropped", "read_fail") {
		t.Fatal("disabled event kind should not enqueue")
	}
	if !d.Alert("hello sim", "rule_match") {
		t.Fatal("enabled rule_match should enqueue")
	}
	d.StartWorker()
	select {
	case msg := <-sentCh:
		if !strings.Contains(msg, "hello sim") {
			t.Fatalf("unexpected delivered message: %s", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not deliver")
	}
}
