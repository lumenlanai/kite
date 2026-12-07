package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

// Preview replay is short-lived and local. Durable preview storage is keyed by
// token hash; execution journals must never contain the bearer token.
type sessionControlPreviewCache struct {
	mu      sync.Mutex
	entries map[string]*sessionControlPreviewEntry
}
type sessionControlPreviewEntry struct {
	fingerprint string
	pending     bool
	expires     time.Time
	tokenHash   string
	result      json.RawMessage
}

func (a *App) runSessionControlPreview(ctx context.Context, c agentCredential, name, sessionID, key string, fn func() (any, error)) (any, error) {
	cache := &a.controlPreviews
	id := digest.SHA256Hex(c.Owner + "\x00" + c.ID + "\x00" + key)
	fingerprint := digest.SHA256Hex(name + "\x00" + sessionID)
	for {
		cache.mu.Lock()
		if cache.entries == nil {
			cache.entries = map[string]*sessionControlPreviewEntry{}
		}
		if old := cache.entries[id]; old != nil {
			if old.fingerprint != fingerprint {
				cache.mu.Unlock()
				return nil, errors.New("idempotency_conflict")
			}
			if old.pending {
				cache.mu.Unlock()
				return map[string]any{"status": "preview_in_progress", "sessionId": sessionID, "retryWithSameKey": true}, nil
			}
			cache.mu.Unlock()
			preview, err := a.loadAgentPreview(ctx, old.tokenHash)
			if err == nil && preview.Credential == c.ID && preview.Tool == name && a.agentAuth.now().Before(old.expires) && a.agentAuth.now().Before(preview.Expires) {
				return old.result, nil
			}
			cache.mu.Lock()
			if cache.entries[id] == old {
				delete(cache.entries, id)
			}
			cache.mu.Unlock()
			continue
		}
		for k, e := range cache.entries {
			if !e.pending && !a.agentAuth.now().Before(e.expires) {
				delete(cache.entries, k)
			}
		}
		if len(cache.entries) >= 10000 {
			cache.mu.Unlock()
			return nil, errors.New("preview_unavailable")
		}
		entry := &sessionControlPreviewEntry{fingerprint: fingerprint, pending: true}
		cache.entries[id] = entry
		cache.mu.Unlock()
		result, err := fn()
		raw, marshalErr := json.Marshal(result)
		var ticket struct {
			Token   string    `json:"confirmationToken"`
			Expires time.Time `json:"expiresAt"`
		}
		_ = json.Unmarshal(raw, &ticket)
		cache.mu.Lock()
		// Errors and non-preview outcomes are never memoized.
		if err != nil || marshalErr != nil || ticket.Token == "" || !a.agentAuth.now().Before(ticket.Expires) {
			delete(cache.entries, id)
		} else {
			// Publish immutable cache data only after the whole preview is available.
			cache.entries[id] = &sessionControlPreviewEntry{fingerprint: fingerprint, expires: ticket.Expires, tokenHash: digest.SHA256Hex(ticket.Token), result: raw}
		}
		cache.mu.Unlock()
		if err == nil && marshalErr != nil {
			return nil, errors.New("preview_unavailable")
		}
		return result, err
	}
}
