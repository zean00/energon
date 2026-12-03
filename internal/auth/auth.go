// Package auth implements PBKDF2-HMAC-SHA256 authentication, sliding HttpOnly
// cookie sessions, HTTP Basic Auth, and per-IP login rate limiting, 100%
// compatible with auth.json written by shadow_controller.py.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	DefaultUser    = "admin"
	DefaultPass    = "admin"
	DefaultIter    = 100000
	SessionCookie  = "solar_sid"
	DefaultTTL     = 7 * 24 * time.Hour
	DefaultMaxSess = 64
	LoginWin       = 60 * time.Second
	LoginMaxFails  = 10
)

type storedAuth struct {
	User    string `json:"user"`
	Salt    string `json:"salt"`
	Hash    string `json:"hash"`
	Default bool   `json:"default"`
}

// View is the safe public representation returned by GET /auth.
type View struct {
	User    string `json:"user"`
	Default bool   `json:"default"`
}

// Manager manages credentials, sessions, and login throttling.
type Manager struct {
	path      string
	iter      int
	ttl       time.Duration
	maxSess   int
	cacheKey  []byte
	mu        sync.Mutex
	cur       storedAuth
	cacheMAC  []byte
	sessions  map[string]time.Time
	fails     map[string][]time.Time
	onLog     func(map[string]any)
}

// New creates a Manager backed by path (e.g. <data_dir>/auth.json).
func New(path string, onLog func(map[string]any)) *Manager {
	ck := make([]byte, 32)
	_, _ = rand.Read(ck)
	m := &Manager{
		path:     path,
		iter:     DefaultIter,
		ttl:      DefaultTTL,
		maxSess:  DefaultMaxSess,
		cacheKey: ck,
		sessions: map[string]time.Time{},
		fails:    map[string][]time.Time{},
		onLog:    onLog,
	}
	m.Load()
	return m
}

// pbkdf2SHA256 implements RFC 2898 PBKDF2-HMAC-SHA256 using only Go stdlib,
// producing identical output to Python's hashlib.pbkdf2_hmac("sha256", ...).
func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := func(msg []byte) []byte {
		h := hmac.New(sha256.New, password)
		h.Write(msg)
		return h.Sum(nil)
	}
	hashLen := sha256.Size
	numBlocks := (keyLen + hashLen - 1) / hashLen
	dk := make([]byte, 0, numBlocks*hashLen)
	var blockIdx [4]byte
	for block := 1; block <= numBlocks; block++ {
		binary.BigEndian.PutUint32(blockIdx[:], uint32(block))
		u := prf(append(append([]byte(nil), salt...), blockIdx[:]...))
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			u = prf(u)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func (m *Manager) hashPassword(password, saltHex string) string {
	salt, err := hex.DecodeString(saltHex)
	if err != nil {
		return ""
	}
	dk := pbkdf2SHA256([]byte(password), salt, m.iter, sha256.Size)
	return hex.EncodeToString(dk)
}

func (m *Manager) cacheMac(user, password string) []byte {
	h := hmac.New(sha256.New, m.cacheKey)
	h.Write([]byte(user + "\x00" + password))
	return h.Sum(nil)
}

func (m *Manager) makeAuth(user, password string, isDefault bool) storedAuth {
	sb := make([]byte, 16)
	_, _ = rand.Read(sb)
	saltHex := hex.EncodeToString(sb)
	return storedAuth{
		User:    user,
		Salt:    saltHex,
		Hash:    m.hashPassword(password, saltHex),
		Default: isDefault,
	}
}

// Load reads auth.json or creates the default admin/admin credential file.
func (m *Manager) Load() {
	raw, err := os.ReadFile(m.path)
	if err == nil {
		var g storedAuth
		if json.Unmarshal(raw, &g) == nil && g.User != "" && g.Salt != "" && g.Hash != "" {
			if _, e1 := hex.DecodeString(g.Salt); e1 == nil {
				if _, e2 := hex.DecodeString(g.Hash); e2 == nil {
					m.mu.Lock()
					m.cur = g
					m.cacheMAC = nil
					m.sessions = map[string]time.Time{}
					m.mu.Unlock()
					return
				}
			}
		}
	}
	m.mu.Lock()
	m.cur = m.makeAuth(DefaultUser, DefaultPass, true)
	m.cacheMAC = nil
	m.sessions = map[string]time.Time{}
	m.mu.Unlock()
	m.save()
}

func (m *Manager) save() {
	m.mu.Lock()
	g := m.cur
	m.mu.Unlock()
	b, err := json.MarshalIndent(g, "", " ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(m.path), 0o755)
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, m.path)
	_ = os.Chmod(m.path, 0o600)
}

func (m *Manager) View() View {
	m.mu.Lock()
	defer m.mu.Unlock()
	return View{User: m.cur.User, Default: m.cur.Default}
}

// Verify checks username and password against stored PBKDF2 hash (with HMAC fast-path cache).
func (m *Manager) Verify(user, password string) bool {
	if user == "" {
		return false
	}
	m.mu.Lock()
	cur := m.cur
	cached := m.cacheMAC
	m.mu.Unlock()

	if subtle.ConstantTimeCompare([]byte(user), []byte(cur.User)) != 1 {
		return false
	}
	mac := m.cacheMac(user, password)
	if cached != nil && subtle.ConstantTimeCompare(cached, mac) == 1 {
		return true
	}
	got := m.hashPassword(password, cur.Salt)
	if subtle.ConstantTimeCompare([]byte(got), []byte(cur.Hash)) == 1 {
		m.mu.Lock()
		if m.cur.Hash == cur.Hash && m.cur.Salt == cur.Salt {
			m.cacheMAC = mac
		}
		m.mu.Unlock()
		return true
	}
	return false
}

// CheckBasicAuth verifies an HTTP Authorization: Basic header.
func (m *Manager) CheckBasicAuth(hdr string) bool {
	if hdr == "" {
		return false
	}
	parts := strings.SplitN(strings.TrimSpace(hdr), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "basic") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[1]))
	if err != nil {
		return false
	}
	s := string(raw)
	i := strings.IndexByte(s, ':')
	if i < 0 {
		return false
	}
	return m.Verify(s[:i], s[i+1:])
}

// CreateSession issues a new opaque session token with sliding expiration.
func (m *Manager) CreateSession() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, exp := range m.sessions {
		if !exp.After(now) {
			delete(m.sessions, k)
		}
	}
	for len(m.sessions) >= m.maxSess {
		var oldestK string
		var oldestT time.Time
		for k, exp := range m.sessions {
			if oldestK == "" || exp.Before(oldestT) {
				oldestK, oldestT = k, exp
			}
		}
		if oldestK == "" {
			break
		}
		delete(m.sessions, oldestK)
	}
	m.sessions[tok] = now.Add(m.ttl)
	return tok
}

// CheckSession validates the solar_sid cookie and extends its sliding expiry.
func (m *Manager) CheckSession(r *http.Request) bool {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	exp, ok := m.sessions[c.Value]
	if !ok {
		return false
	}
	if !exp.After(now) {
		delete(m.sessions, c.Value)
		return false
	}
	m.sessions[c.Value] = now.Add(m.ttl)
	return true
}

// ClearSession removes the request's session cookie from the active map.
func (m *Manager) ClearSession(r *http.Request) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return
	}
	m.mu.Lock()
	delete(m.sessions, c.Value)
	m.mu.Unlock()
}

// SetSessionCookie writes the HttpOnly SameSite=Lax cookie on w.
func (m *Manager) SetSessionCookie(w http.ResponseWriter, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    tok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(m.ttl.Seconds()),
	})
}

// ClearSessionCookie expires the cookie in the browser.
func (m *Manager) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

// IsAuthenticated checks either a valid session cookie or Basic Auth header.
func (m *Manager) IsAuthenticated(r *http.Request) bool {
	return m.CheckSession(r) || m.CheckBasicAuth(r.Header.Get("Authorization"))
}

// RateLimited reports whether ip has exceeded LoginMaxFails within LoginWin.
func (m *Manager) RateLimited(ip string) bool {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.fails[ip]
	kept := list[:0]
	for _, t := range list {
		if now.Sub(t) < LoginWin {
			kept = append(kept, t)
		}
	}
	m.fails[ip] = kept
	return len(kept) >= LoginMaxFails
}

// RecordLoginFail logs a failed login attempt for ip.
func (m *Manager) RecordLoginFail(ip string) {
	m.mu.Lock()
	m.fails[ip] = append(m.fails[ip], time.Now())
	m.mu.Unlock()
}

// ChangeRequest is the POST /auth payload.
type ChangeRequest struct {
	Op       string `json:"op"`
	Current  string `json:"current"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// Change updates username and/or password after verifying the current password,
// invalidating all active sessions.
func (m *Manager) Change(req ChangeRequest) (View, error) {
	if req.Op != "change" {
		return View{}, fmt.Errorf("bad op")
	}
	if req.Current == "" {
		return View{}, fmt.Errorf("current password is required")
	}
	m.mu.Lock()
	curUser := m.cur.User
	m.mu.Unlock()

	if !m.Verify(curUser, req.Current) {
		return View{}, fmt.Errorf("current password is incorrect")
	}
	newUser := strings.TrimSpace(req.User)
	if newUser == "" {
		newUser = curUser
	}
	if len(newUser) > 64 || strings.Contains(newUser, ":") {
		return View{}, fmt.Errorf("username must be 1-64 chars, no spaces or ':'")
	}
	for _, r := range newUser {
		if r < 32 || r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return View{}, fmt.Errorf("username must be 1-64 chars, no spaces or ':'")
		}
	}
	pwToSet := req.Password
	if pwToSet != "" {
		if len(pwToSet) < 4 || len(pwToSet) > 128 {
			return View{}, fmt.Errorf("new password must be 4-128 characters")
		}
	} else {
		if newUser == curUser {
			return View{}, fmt.Errorf("enter a new username or new password")
		}
		pwToSet = req.Current
	}
	isDef := newUser == DefaultUser && pwToSet == DefaultPass
	fresh := m.makeAuth(newUser, pwToSet, isDef)
	m.mu.Lock()
	m.cur = fresh
	m.cacheMAC = nil
	m.sessions = map[string]time.Time{}
	m.mu.Unlock()
	m.save()
	if m.onLog != nil {
		m.onLog(map[string]any{"ev": "auth_change", "user": newUser})
	}
	return m.View(), nil
}
