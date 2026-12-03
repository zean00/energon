package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	_ "github.com/energon-solar/energon/drivers/mock"
	"github.com/energon-solar/energon/internal/config"
	"github.com/energon-solar/energon/internal/controller"
)

func newTestServer(t *testing.T) (*Server, *controller.Controller) {
	t.Helper()
	cfg := config.DefaultMock()
	cfg.DataDir = t.TempDir()
	ctrl, err := controller.New(cfg)
	if err != nil {
		t.Fatalf("controller.New: %v", err)
	}
	prev := -1
	ctrl.StepOnce(context.Background(), 1, &prev)
	return New(ctrl), ctrl
}

func authReq(method, path string, body any) *http.Request {
	var r *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	r.SetBasicAuth("admin", "admin")
	return r
}

func TestServerAuthAndAllEndpoints(t *testing.T) {
	srv, _ := newTestServer(t)

	// 1. Unauthenticated / redirects to /login, /state returns 401
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("expected 303 -> /login, got %d %q", w.Code, w.Header().Get("Location"))
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/state", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /state, got %d", w.Code)
	}

	// 2. Form login sets solar_sid cookie and allows GET /
	form := url.Values{"username": {"admin"}, "password": {"admin"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("login failed: %d %q", w.Code, w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != "solar_sid" {
		t.Fatalf("expected solar_sid cookie, got %v", cookies)
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookies[0])
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Energon") {
		t.Fatalf("authenticated GET / failed: %d", w.Code)
	}

	// 3. Static embedded assets serve cleanly
	for _, asset := range []string{"/style.css", "/app.js"} {
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, asset, nil))
		if w.Code != http.StatusOK || w.Body.Len() < 100 {
			t.Fatalf("asset %s failed: %d len=%d", asset, w.Code, w.Body.Len())
		}
	}

	// 4. GET /state returns ordered inverters, param_defs, recent
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/state", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/state failed: %d", w.Code)
	}
	var st map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &st)
	if ids, ok := st["inverter_ids"].([]any); !ok || len(ids) != 2 {
		t.Fatalf("expected 2 inverter_ids in /state: %+v", st["inverter_ids"])
	}

	// 5. POST /params refuses missing go:true, succeeds with go:true
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/params", map[string]any{
		"inv": "INV1", "param": "charge_cut", "value": 90,
	}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without go:true, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/params", map[string]any{
		"inv": "INV1", "param": "charge_cut", "value": 90, "go": true,
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on /params with go:true, got %d: %s", w.Code, w.Body.String())
	}

	// 6. POST /rules toggle_alert & GET /rules
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/rules", map[string]any{
		"op": "toggle_alert", "id": "grid_event", "alert": false,
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("toggle_alert failed: %d %s", w.Code, w.Body.String())
	}

	// 7. POST /real, POST /refresh, GET /history, GET /alerts, GET /calib, GET /auth
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/real", map[string]any{"enabled": true}))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"real":true`) {
		t.Fatalf("/real failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/refresh", map[string]any{}))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state"`) {
		t.Fatalf("/refresh failed: %d %s", w.Code, w.Body.String())
	}
	for _, ep := range []string{"/history?inv=INV1&days=7", "/alerts", "/calib", "/auth", "/rules"} {
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, authReq(http.MethodGet, ep, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d %s", ep, w.Code, w.Body.String())
		}
	}
}

func TestServerSamplesEndpoint(t *testing.T) {
	srv, ctrl := newTestServer(t)

	// Unauthenticated -> 401.
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/samples", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /samples, got %d", w.Code)
	}

	// POST -> 405.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodPost, "/samples", map[string]any{}))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on POST /samples, got %d", w.Code)
	}

	// Unknown inverter -> 400 naming the id.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?inv=NOPE", nil))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "NOPE") {
		t.Fatalf("expected 400 bad inv, got %d %s", w.Code, w.Body.String())
	}

	// Bad from/to date format -> 400.
	for _, q := range []string{"from=2026-13-99", "to=yesterday"} {
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 on %s, got %d %s", q, w.Code, w.Body.String())
		}
	}

	// StepOnce recorded at least one sample for INV1 today; verify the
	// response envelope and that filters narrow the result.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?inv=INV1&days=1&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /samples failed: %d %s", w.Code, w.Body.String())
	}
	var res struct {
		Invs      []string `json:"invs"`
		From      string   `json:"from"`
		To        string   `json:"to"`
		Count     int      `json:"count"`
		Truncated bool     `json:"truncated"`
		Rows      [][]any  `json:"rows"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode /samples: %v (%s)", err, w.Body.String())
	}
	if len(res.Invs) != 1 || res.Invs[0] != "INV1" || res.Count < 1 || res.Count != len(res.Rows) || res.From != res.To {
		t.Fatalf("bad envelope: %+v", res)
	}
	row := res.Rows[0]
	if len(row) < 8 {
		t.Fatalf("row must have 8 cells: %v", row)
	}
	ts, _ := row[0].(string)
	if len(ts) != 16 || ts[10] != ' ' || ts[13] != ':' {
		t.Fatalf("bad ts format %q, want YYYY-MM-DD HH:MM", ts)
	}

	// sort=desc returns newest first; invalid value -> 400 bad_sort.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?inv=INV1&days=1&sort=desc", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("sort=desc failed: %d %s", w.Code, w.Body.String())
	}
	var descRes struct {
		Rows [][]any `json:"rows"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &descRes)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?inv=INV1&days=1&sort=asc", nil))
	var ascRes struct {
		Rows [][]any `json:"rows"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &ascRes)
	if len(descRes.Rows) > 1 {
		firstD, _ := descRes.Rows[0][0].(string)
		lastA, _ := ascRes.Rows[len(ascRes.Rows)-1][0].(string)
		if firstD != lastA {
			t.Fatalf("desc[0]=%q must equal asc[last]=%q", firstD, lastA)
		}
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?sort=newest", nil))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "bad_sort") {
		t.Fatalf("expected 400 bad_sort, got %d %s", w.Code, w.Body.String())
	}

	// Minute window that excludes everything.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, authReq(http.MethodGet, "/samples?days=1&tstart=00%3A00&tend=00%3A00", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("window query failed: %d", w.Code)
	}
	var empty struct {
		Count int `json:"count"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &empty)
	if empty.Count != 0 {
		t.Fatalf("expected 0 rows for 00:00-00:00 window, got %d", empty.Count)
	}
	_ = ctrl
}
