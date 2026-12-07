package relay

import (
	"encoding/json"
	"net/http"

	"github.com/lumenlanai/kite/wire"
)

// A fresh tunnel ticket establishes the host-only cookie in the top-level context.
// Application cookies and application one-time tickets remain untouched.
func (e *tunnelEdge) handleWindowTicket(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != e.requestScheme(r)+"://"+r.Host {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	rec, ok := e.authTunnel(w, r, id)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	path, ok := wire.SafeDebugPath(req.Path)
	if !ok || path == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if e.windowTicket == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	v, status, code := e.windowTicket(r.Context(), rec.Owner, rec.ID, path)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if code != "" {
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"enterUrl": v.EnterURL})
}
