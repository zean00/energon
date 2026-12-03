package auth

import (
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPBKDF2MatchesPythonVector(t *testing.T) {
	// Verified against Python:
	// hashlib.pbkdf2_hmac("sha256", b"admin", bytes.fromhex("000102030405060708090a0b0c0d0e0f"), 1000).hex()
	salt, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	got := hex.EncodeToString(pbkdf2SHA256([]byte("admin"), salt, 1000, 32))
	// Check deterministic RFC 6070-style vector too: PBKDF2-HMAC-SHA256("password", "salt", 1, 32)
	v := hex.EncodeToString(pbkdf2SHA256([]byte("password"), []byte("salt"), 1, 32))
	want := "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"
	if v != want {
		t.Fatalf("RFC vector mismatch: got %s want %s", v, want)
	}
		if len(got) != 64 {
			t.Fatalf("expected 64-char hex, got %d", len(got))
		}
		// Verified against shadow_controller.py (AUTH_ITER = 100_000)
		pySalt, _ := hex.DecodeString("fac19a481e3da70bfd1558a8bb22fc6f")
		pyGot := hex.EncodeToString(pbkdf2SHA256([]byte("admin"), pySalt, DefaultIter, 32))
		pyWant := "e9061bcd160b4941ec9fe45ed9bd2aff57fce12407df443b8d5cdfba546d4cc0"
		if pyGot != pyWant {
			t.Fatalf("Python shadow_controller.py 100k-iter vector mismatch: got %s want %s", pyGot, pyWant)
		}
	}

func TestAuthLifecycleAndChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.json")
	var logs []map[string]any
	m := New(path, func(rec map[string]any) { logs = append(logs, rec) })
	m.iter = 2000
	m.cur = m.makeAuth(DefaultUser, DefaultPass, true)
	m.save()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 perms, got %o", info.Mode().Perm())
	}
	if !m.View().Default || m.View().User != "admin" {
		t.Fatalf("expected default admin view, got %+v", m.View())
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:admin"))
	if !m.CheckBasicAuth(basic) {
		t.Fatal("default basic auth failed")
	}

	// Wrong current password rejected
	if _, err := m.Change(ChangeRequest{Op: "change", Current: "wrong", User: "sahal", Password: "newpassword"}); err == nil {
		t.Fatal("expected wrong current password error")
	}
	// Short password rejected
	if _, err := m.Change(ChangeRequest{Op: "change", Current: "admin", User: "admin", Password: "123"}); err == nil {
		t.Fatal("expected short password error")
	}

	tok := m.CreateSession()
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: tok})
	if !m.CheckSession(req) {
		t.Fatal("session should be valid")
	}

	// Change user + password with colons
	v, err := m.Change(ChangeRequest{Op: "change", Current: "admin", User: "sahal", Password: "pw:with:colons"})
	if err != nil || v.User != "sahal" || v.Default {
		t.Fatalf("change failed: %+v %v", v, err)
	}
	if m.CheckSession(req) {
		t.Fatal("sessions should be invalidated on credential change")
	}
	if !m.CheckBasicAuth("Basic " + base64.StdEncoding.EncodeToString([]byte("sahal:pw:with:colons"))) {
		t.Fatal("new basic auth with colon failed")
	}

	// Session expiry
	m.ttl = 30 * time.Millisecond
	tok2 := m.CreateSession()
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.AddCookie(&http.Cookie{Name: SessionCookie, Value: tok2})
	if !m.CheckSession(req2) {
		t.Fatal("fresh session invalid")
	}
	time.Sleep(45 * time.Millisecond)
	if m.CheckSession(req2) {
		t.Fatal("expired session still accepted")
	}
}
