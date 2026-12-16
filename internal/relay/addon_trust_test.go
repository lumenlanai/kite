package relay

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lumenlanai/kite/internal/addonsig"
	"github.com/lumenlanai/kite/internal/relay/addon"
)

// C14 exercises the real directory verifier with a detached signature.
func TestAddonSignatureAndRevocation(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	mcpCheck.NoError(t, err)
	body := []byte(`{"reserved":[{"name":"retired-plugin","toolPrefix":"retired"},{"name":"no","toolPrefix":"*"}],
		"revoked":[{"name":"mosaic","versions":["1.0.0"],"reason":{"en":"Revoked"}}]}`)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.json.sig" || r.URL.Path == "/unknown.json.sig" {
			key := "current"
			if r.URL.Path == "/unknown.json.sig" {
				key = "unknown"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{
				"keyId": key, "sig": base64.StdEncoding.EncodeToString(ed25519.Sign(private, body)),
			})
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	keys := addonsig.KeySet{{ID: "current", Public: public}}
	index, err := addon.FetchIndex(t.Context(), server.Client(), server.URL+"/index.json", keys)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []addon.ReservedName{{Name: "retired-plugin", ToolPrefix: "retired"}}, index.Reserved)
	_, revoked := index.Revoked("mosaic", "1.0.0")
	mcpCheck.True(t, revoked)
	_, err = addon.FetchIndex(t.Context(), server.Client(), server.URL+"/unknown.json", keys)
	mcpCheck.ErrorIs(t, err, addonsig.ErrInvalid)
}
