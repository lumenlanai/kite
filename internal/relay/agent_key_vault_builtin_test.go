package relay

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/lib/secrethpke"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func TestPersonalKeyVaultRelease(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, ctx := historyTestMySQL(t)
	b64 := base64.RawURLEncoding
	boxKey := b64.EncodeToString(bytes.Repeat([]byte{7}, 32))
	box, err := NewSecretBox(boxKey, boxKey)
	check(err)
	truncateExtra(t, db, "solo_sessions", "solo_admin")
	t.Cleanup(func() { truncateExtra(t, db, "solo_sessions", "solo_admin") })
	var startup bytes.Buffer
	plugins := composeSolo()
	solo := plugins[0].(*soloPlugin)
	solo.localLog, solo.keyPath = &startup, filepath.Join(t.TempDir(), "key")
	app := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{DB: db, Audit: NewMysqlAudit(db), SecretBox: box, Plugins: plugins})
	router := gin.New()
	app.RegisterRoutes(router)
	password := kitids.RandomHex(16)
	login := relaytestHTTP(router, "").Request("POST", "/solo-auth/setup", gin.H{"code": relaytest.SoloSetupCode(t, startup.String()), "password": password})
	var session struct{ AccessToken string }
	check(json.Unmarshal(login.Body.Bytes(), &session))
	identity, err := solo.VerifyIdentity(ctx, session.AccessToken)
	check(err)
	owner := identity.Actor
	caller := agentCredential{ID: "agent", Owner: owner}
	reply, err := app.agentKeyMCP(ctx, caller, sessiontools.RequestAgentKey, json.RawMessage(`{"agent":"deepseek","intent":"setup"}`))
	check(err)
	decision := reply.(agentKeyRequestReply).DecisionID
	value := kitids.RandomHex(20)
	body, _ := json.Marshal(gin.H{"decisionId": decision, "key": value})
	req := httptest.NewRequest(http.MethodPost, "/v1/agent-keys/deepseek/fill", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+session.AccessToken)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("fill: %d %s", w.Code, w.Body.String())
	}
	var ciphertext []byte
	check(db.db.QueryRowContext(ctx, `SELECT ciphertext FROM personal_agent_key_vault WHERE owner=? AND agent='deepseek'`, owner).Scan(&ciphertext))
	if bytes.Contains(ciphertext, []byte(value)) {
		t.Fatal("stored plaintext")
	}
	machine := "m_" + kitids.RandomHex(8)
	conn := seedOwnedMachine(app, owner, machine, "")
	conn.agentKeyV2, conn.agentKeySealed = true, true
	var ready wire.AgentKeyReady
	peer := &ext.AgentKeyPeer{ID: machine, Owner: owner, Boot: "boot", V2: true, Current: func() bool { return true }, Send: func(f wire.Frame) bool { return f.Type == wire.TypeAgentKeyReady && f.Decode(&ready) == nil }}
	check(app.agentKeys.Hello(ctx, peer))
	plan, code := app.dshKeyPlan(ctx, owner, machine, "session.start")
	if code != "" || plan.Source != wire.AgentKeySourceSaved {
		t.Fatalf("saved plan: %s %s", plan.Source, code)
	}
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	check(err)
	r := wire.AgentKeyRelease{ReqID: "rk_fixture", Agent: "deepseek", BootID: peer.Boot, KeyVersion: plan.Version, RecipientPK: b64.EncodeToString(sk.PublicKey().Bytes()), Verifier: boxKey, Locator: b64.EncodeToString(make([]byte, 16))}
	app.agentKeys.Handle(ctx, peer, mustFrame(t, wire.TypeAgentKeyRelease, r))
	if ready.Sealed == nil {
		t.Fatal("missing sealed release")
	}
	aad, err := secrethpke.RuntimeAAD(ready.ReleaseID, owner, ready.BindingID, ready.AuthSeq, ready.ItemGeneration, machine, peer.Epoch, peer.Boot, r.ReqID)
	check(err)
	enc, err := b64.DecodeString(ready.Sealed.Enc)
	check(err)
	ct, err := b64.DecodeString(ready.Sealed.Ct)
	check(err)
	pt, err := secrethpke.Open(sk.Bytes(), enc, ct, []byte(secrethpke.RuntimeInfo), aad)
	check(err)
	if !bytes.Equal(pt, []byte(value)) {
		t.Fatal("unexpected released value")
	}
	status, err := app.agentKeyMCP(ctx, caller, sessiontools.GetAgentKeyStatus, json.RawMessage(`{"agent":"deepseek"}`))
	check(err)
	account := status.(map[string]any)["agentKey"].(*wire.AgentKeySupport).Account
	if account.State != "A1" || !equalKeyVersion(plan.Version, account.KeyVersion) {
		t.Fatal("status lacks saved version")
	}

	otherBox, err := NewSecretBox(b64.EncodeToString(bytes.Repeat([]byte{8}, 32)), boxKey)
	check(err)
	for _, tc := range []struct {
		box    *SecretBox
		code   string
		status string
	}{
		{nil, "vault_storage_unconfigured", "unsupported"},
		{otherBox, "vault_key_unavailable", "pending"},
	} {
		restarted := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{DB: db, SecretBox: tc.box, Plugins: composeSolo()})
		caller.ID = tc.code // Independent MCP requests against the same persisted binding.
		reply, err := restarted.agentKeyMCP(ctx, caller, sessiontools.RequestAgentKey, json.RawMessage(`{"agent":"deepseek","intent":"replace"}`))
		check(err)
		request := reply.(agentKeyRequestReply)
		view := request.State.(wire.KeySupport).AgentKey
		if view.Account.State != "A2" || view.Account.Code != tc.code || !equalKeyVersion(view.Account.KeyVersion, plan.Version) {
			t.Fatalf("restart with %s: account %+v", tc.code, view.Account)
		}
		want := wire.AgentKeyActions{CanStop: true, CanReplace: tc.box != nil}
		if view.Actions != want || request.Status != tc.status || (request.DecisionID != "") != want.CanReplace {
			t.Fatalf("restart with %s: actions %+v, replace %s", tc.code, view.Actions, request.Status)
		}
		if _, code := restarted.agentKeys.dshKeyPlan(ctx, owner, wire.AgentKeyMachine{State: "M3"}, "session.start"); code != tc.code {
			t.Fatalf("restart with %s: start returned %q", tc.code, code)
		}
	}
}
