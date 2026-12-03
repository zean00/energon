// Package server serves the HTTP API and embedded web dashboard for energon.
package server

import (
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/energon-solar/energon/internal/auth"
	"github.com/energon-solar/energon/internal/controller"
	"github.com/energon-solar/energon/internal/history"
	"github.com/energon-solar/energon/web"
)

// Server wires HTTP routes to the Controller and embedded web assets.
type Server struct {
	ctrl *controller.Controller
	mux  *http.ServeMux
}

// New creates an HTTP Server for ctrl.
func New(ctrl *controller.Controller) *Server {
	s := &Server{ctrl: ctrl, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if s.ctrl.Auth.IsAuthenticated(r) {
		return true
	}
	if r.URL.Path == "/" && r.Method == http.MethodGet {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return false
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="Energon"`)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
	return false
}

func (s *Server) routes() {
	s.mux.HandleFunc("/login", s.handleLogin)
	s.mux.HandleFunc("/logout", s.handleLogout)
	s.mux.HandleFunc("/style.css", s.handleAsset("style.css", "text/css; charset=utf-8"))
	s.mux.HandleFunc("/app.js", s.handleAsset("app.js", "application/javascript; charset=utf-8"))
	s.mux.HandleFunc("/", s.handleRoot)
	s.mux.HandleFunc("/state", s.handleState)
	s.mux.HandleFunc("/rules", s.handleRules)
	s.mux.HandleFunc("/real", s.handleReal)
	s.mux.HandleFunc("/refresh", s.handleRefresh)
	s.mux.HandleFunc("/alerts", s.handleAlerts)
	s.mux.HandleFunc("/calib", s.handleCalib)
	s.mux.HandleFunc("/auth", s.handleAuth)
	s.mux.HandleFunc("/params", s.handleParams)
	s.mux.HandleFunc("/history", s.handleHistory)
	s.mux.HandleFunc("/samples", s.handleSamples)
}

func (s *Server) handleAsset(name, ct string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := web.Assets.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		if s.ctrl.Auth.IsAuthenticated(r) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		data, _ := web.Assets.ReadFile("login.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = r.ParseForm()
	user := r.FormValue("username")
	pw := r.FormValue("password")
	ip := clientIP(r)
	if s.ctrl.Auth.RateLimited(ip) {
		http.Redirect(w, r, "/login?e=1", http.StatusSeeOther)
		return
	}
	if s.ctrl.Auth.Verify(user, pw) {
		tok := s.ctrl.Auth.CreateSession()
		s.ctrl.Logs.Log(map[string]any{"ev": "auth_login", "ip": ip})
		s.ctrl.Auth.SetSessionCookie(w, tok)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.ctrl.Auth.RecordLoginFail(ip)
	http.Redirect(w, r, "/login?e=1", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.ctrl.Auth.ClearSession(r)
	s.ctrl.Auth.ClearSessionCookie(w)
	http.Redirect(w, r, "/login?o=1", http.StatusSeeOther)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if !s.requireAuth(w, r) {
		return
	}
	data, _ := web.Assets.ReadFile("index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, s.ctrl.BuildState())
}

func (s *Server) handleRules(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.ctrl.Rules.BuildState())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad_json"})
		return
	}
	out := s.ctrl.Rules.HandleOp(body)
	code := http.StatusOK
	if ok, _ := out["ok"].(bool); !ok {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, out)
}

func (s *Server) handleReal(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_request"})
		return
	}
	realVal := s.ctrl.SetReal(*body.Enabled)
	writeJSON(w, http.StatusOK, map[string]any{"real": realVal})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Inv string `json:"inv"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.Inv == "" {
		body.Inv = "all"
	}
	out := s.ctrl.Refresh(r.Context(), body.Inv)
	code := http.StatusOK
	if ok, _ := out["ok"].(bool); !ok {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, out)
}

func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.ctrl.Alerts.View())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad_json"})
		return
	}
	out := s.ctrl.Alerts.HandleOp(body, s.ctrl.GridStateLine())
	code := http.StatusOK
	if ok, _ := out["ok"].(bool); !ok {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, out)
}

func (s *Server) handleCalib(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.ctrl.Calib.View())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad_json"})
		return
	}
	out := s.ctrl.Calib.HandleOp(body)
	code := http.StatusOK
	if ok, _ := out["ok"].(bool); !ok {
		code = http.StatusBadRequest
	}
	writeJSON(w, code, out)
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.ctrl.Auth.View())
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req auth.ChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad_json"})
		return
	}
	v, err := s.ctrl.Auth.Change(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auth": v})
}

func (s *Server) handleParams(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Inv   string `json:"inv"`
		Param string `json:"param"`
		Value any    `json:"value"`
		Go    bool   `json:"go"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad_json"})
		return
	}
	if !s.ctrl.HasInverter(body.Inv) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "bad inv"})
		return
	}
	if !body.Go {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "missing go:true - write refused"})
		return
	}
	res, err := s.ctrl.WriteParam(r.Context(), body.Inv, body.Param, body.Value)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"verified":  res.Verified,
		"unchanged": res.Unchanged,
		"before":    res.Before,
		"after":     res.After,
		"raw":       res.Raw,
	})
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	q := r.URL.Query()
	inv := q.Get("inv")
	if inv == "" {
		ids := s.ctrl.InverterIDs()
		if len(ids) > 0 {
			inv = ids[0]
		}
	}
	if !s.ctrl.HasInverter(inv) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad inv"})
		return
	}
	days := 14
	if ds := q.Get("days"); ds != "" {
		if n, err := strconv.Atoi(ds); err == nil {
			days = n
		}
	}
	day := strings.TrimSpace(q.Get("day"))
	writeJSON(w, http.StatusOK, s.ctrl.History.Query(inv, s.ctrl.BankKWh(inv), days, day))
}

// parseHHMM accepts "HH:MM" or plain minutes ("600") and returns minute-of-day.
func parseHHMM(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if hh, mm, ok := strings.Cut(s, ":"); ok {
		h, err1 := strconv.Atoi(strings.TrimSpace(hh))
		m, err2 := strconv.Atoi(strings.TrimSpace(mm))
		if err1 != nil || err2 != nil || h < 0 || h > 24 || m < 0 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 1440 {
		return 0, false
	}
	return n, true
}

func (s *Server) handleSamples(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuth(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	invParam := strings.TrimSpace(q.Get("inv"))
	var invs []string
	if invParam != "" && invParam != "all" {
		for _, id := range strings.Split(invParam, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if !s.ctrl.HasInverter(id) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad inv", "inv": id})
				return
			}
			invs = append(invs, id)
		}
	}
	sq := history.SamplesQuery{Invs: invs, TStart: -1, TEnd: -1, Mode: strings.TrimSpace(q.Get("mode"))}
	if ds := q.Get("days"); ds != "" {
		if n, err := strconv.Atoi(ds); err == nil {
			sq.Days = n
		}
	} else {
		sq.Days = 3
	}
	sq.From = strings.TrimSpace(q.Get("from"))
	sq.To = strings.TrimSpace(q.Get("to"))
	for fromTo, dst := range map[string]*string{"from": &sq.From, "to": &sq.To} {
		v := strings.TrimSpace(q.Get(fromTo))
		if v == "" {
			continue
		}
		if _, err := time.ParseInLocation("2006-01-02", v, time.Local); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_" + fromTo, "want": "YYYY-MM-DD"})
			return
		}
		*dst = v
	}
	if v, ok := parseHHMM(q.Get("tstart")); ok {
		sq.TStart = v
	}
	if v, ok := parseHHMM(q.Get("tend")); ok {
		sq.TEnd = v
	}
	num := func(name string) *float64 {
		v := strings.TrimSpace(q.Get(name))
		if v == "" {
			return nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil
		}
		return &f
	}
	sq.SocMin, sq.SocMax = num("soc_min"), num("soc_max")
	sq.LoadMin, sq.LoadMax = num("load_min"), num("load_max")
	if v := strings.TrimSpace(q.Get("sort")); v != "" {
		if !history.ValidSort(v) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_sort",
				"want": "<field>_asc|<field>_desc (time inv soc load pv chg gen mode ac_v ac_out_v batt_v pv_v op_state)"})
			return
		}
		sq.Sort = v
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			sq.Limit = n
		}
	}
	writeJSON(w, http.StatusOK, s.ctrl.History.QuerySamples(sq))
}
