package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/gin-gonic/gin"
)

type fixedIdentityAuthn struct {
	identityStub
	identity Identity
}

func (fixedIdentityAuthn) Enabled() bool { return true }

func (a fixedIdentityAuthn) VerifyIdentity(_ context.Context, token string) (Identity, error) {
	if token != "fixture-identity" {
		return Identity{}, ErrWebTokenInvalid
	}
	return a.identity, nil
}

func coreLifecycleRouter(a *App, id Identity) http.Handler {
	useTestWebAuthn(a, fixedIdentityAuthn{identity: id})
	r := gin.New()
	a.RegisterRoutes(r)
	return relaytestHTTP(r, "fixture-identity")
}

func lifecycleRequest(r http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	request := httptest.NewRequest(method, path, bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, request)
	return w
}
