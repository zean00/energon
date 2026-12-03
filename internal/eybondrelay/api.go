package eybondrelay

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// Handler returns the HTTP control API handler matching tproxy_relay.py v5.1:
//
//	GET  /status
//	GET  /registers/<name>
//	POST /read/<name>/<addr4hex>/<cnt>[?txn=<hex>]
//	POST /write/<name>/<addr4hex>/<value4hex>?go=yes
func (r *Relay) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodGet:
			r.handleGet(w, req)
		case http.MethodPost:
			r.handlePost(w, req)
		default:
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, obj any) {
	body, err := json.MarshalIndent(obj, "", " ")
	if err != nil {
		http.Error(w, "json encode error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func splitPath(p string) []string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func (r *Relay) handleGet(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/status" {
		writeJSON(w, http.StatusOK, r.Status())
		return
	}
	parts := splitPath(req.URL.Path)
	if len(parts) == 2 && parts[0] == "registers" {
		writeJSON(w, http.StatusOK, r.Registers(parts[1]))
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": "unknown_path",
		"hint": "GET /status, GET /registers/<name>, " +
			"POST /read/<name>/<addr4hex>/<cnt>, " +
			"POST /write/<name>/<addr4hex>/<value4hex>?go=yes",
	})
}

func (r *Relay) handlePost(w http.ResponseWriter, req *http.Request) {
	parts := splitPath(req.URL.Path)
	q := req.URL.Query()

	if len(parts) == 4 && parts[0] == "read" {
		name := parts[1]
		var txnOverride *uint16
		if rawTxn := q.Get("txn"); rawTxn != "" || q.Has("txn") {
			v, err := strconv.ParseUint(rawTxn, 16, 16)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_txn_param"})
				return
			}
			u16 := uint16(v)
			txnOverride = &u16
		}
		addr64, err1 := strconv.ParseUint(parts[2], 16, 32)
		cnt, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_addr_or_cnt"})
			return
		}
		if !r.IsKnownDongle(name) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "unknown_dongle",
				"known": r.KnownDongles(),
			})
			return
		}
		if cnt < 1 || cnt > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "cnt_out_of_range_1_100"})
			return
		}
		writeJSON(w, http.StatusOK, r.DoLocalRead(name, uint32(addr64), cnt, txnOverride))
		return
	}

	if len(parts) == 4 && parts[0] == "write" {
		name := parts[1]
		if q.Get("go") != "yes" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "write_requires_go_yes",
				"note":  "inverter settings changes need explicit user approval",
			})
			return
		}
		addr64, err1 := strconv.ParseUint(parts[2], 16, 32)
		val64, err2 := strconv.ParseUint(parts[3], 16, 64)
		if err1 != nil || err2 != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad_addr_or_value"})
			return
		}
		if !r.IsKnownDongle(name) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": "unknown_dongle",
				"known": r.KnownDongles(),
			})
			return
		}
		if val64 > 0xFFFF {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "value_out_of_range_0_ffff"})
			return
		}
		writeJSON(w, http.StatusOK, r.DoLocalWrite(name, uint32(addr64), uint16(val64)))
		return
	}

	writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown_path"})
}
