package relay

import "net/http"

const tunnelReviewFocusPath = "/__kite/review-focus"

// The loaded toolbar reads the same live record as the authenticated tunnel list.
// No account token, ticket or owner metadata is exposed to the debug page.
func (e *tunnelEdge) handleReviewFocus(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rec, ok := e.authTunnel(w, r, id)
	if !ok {
		return
	}
	cookie, _ := r.Cookie(tunnelCookieName) // authTunnel already verified it.
	if e.store.CookieStale(cookie.Value, rec) {
		e.setSessionCookie(w, r, rec)
	}
	e.store.Touch(id)
	// null explicitly removes an earlier focus in an already loaded page.
	writeJSON(w, http.StatusOK, map[string]any{
		"reviewFocus": rec.Focus, "focusKey": rec.FocusKey, "expiresAt": rec.ExpiresAt,
	})
}
