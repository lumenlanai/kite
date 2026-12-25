package relay

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/lib/release"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func TestSoloAdministratorSession(t *testing.T) {
	if err := ApplyOptions(Options{DaemonReleasePublicKeyPEM: release.OSSPublicKeyPEM()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	{
		solo := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: composeSolo()})
		for _, id := range []Identity{{Actor: "userA", Kind: credentialWeb}, {Actor: "userA", Kind: credentialDelegated}} {
			w := lifecycleRequest(coreLifecycleRouter(solo, id), "GET", "/v1/tasks?state=open", nil)
			if want := map[bool]int{true: 403, false: 200}[id.IsDelegated()]; w.Code != want || id.IsDelegated() && !strings.Contains(w.Body.String(), "missing_scope") {
				t.Fatalf("solo delegated=%v: %d %s", id.IsDelegated(), w.Code, w.Body)
			}
		}
	}
	pg, ctx := historyTestMySQL(t)
	truncateExtra(t, pg, "solo_sessions", "solo_admin")
	t.Cleanup(func() { truncateExtra(t, pg, "solo_sessions", "solo_admin") })
	var startup bytes.Buffer
	solo := &soloPlugin{localLog: &startup, keyPath: filepath.Join(t.TempDir(), "key")}
	store := NewMysqlNotifyStore(pg)
	audit := NewMysqlAudit(pg)
	a := NewAppWithDeps(&Config{Edition: "solo", AuthLockoutThreshold: 2, WebOrigins: []string{
		"https://kite.example", "https://localhost:8080", "http://localhost:8080", "http://127.0.0.1:8080", "http://[::1]:8080", "http://192.0.2.10:8080"}}, zap.NewNop(), AppDeps{DB: pg, Audit: audit, Notify: store, Plugins: []ext.RelayPlugin{solo}})
	router := gin.New()
	a.RegisterRoutes(router)
	ip := "192.0.2.1:1234"
	var cookie *http.Cookie
	var bearer, csrf string
	browser := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cookie != nil {
			r.AddCookie(cookie)
		}
		r.Header.Set("X-CSRF-Token", csrf)
		router.ServeHTTP(w, r)
	})
	request := func(method, path string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := serveServerJSON(t, browser, bearer, ip, method, path, body)
		if w.Code != want {
			t.Fatalf("%s %s: HTTP %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	password := ids.RandomHex(16)
	input := gin.H{"password": password, "code": "invalid"}
	request("POST", "/solo-auth/setup", input, 401)
	input["code"] = relaytest.SoloSetupCode(t, startup.String())
	rejectAudit := func() {
		t.Helper()
		if _, err := pg.db.ExecContext(ctx, "CREATE TRIGGER fail_solo_audit BEFORE INSERT ON audit_log FOR EACH ROW BEGIN IF NEW.detail IN ('solo_admin_setup','solo_password_reset_local') THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='audit unavailable'; END IF; END"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { cleanupServerSQL(t, pg.db, "DROP TRIGGER IF EXISTS fail_solo_audit") })
	rejectAudit()
	failed := request("POST", "/solo-auth/setup", input, 503)
	var sessions int
	if err := pg.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM solo_sessions").Scan(&sessions); err != nil || sessions != 0 || len(failed.Result().Cookies()) != 0 {
		t.Fatal("failed setup published a session", err)
	}
	cleanupServerSQL(t, pg.db, "DROP TRIGGER fail_solo_audit")
	authenticate := func(path string, body gin.H) {
		w := request("POST", path, body, 200)
		var reply soloAccessReply
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.AccessToken == "" || reply.CSRFToken == "" || reply.ExpiresIn != 900 || len(w.Result().Cookies()) != 1 {
			t.Fatal("missing login credentials")
		}
		bearer, csrf, cookie = reply.AccessToken, reply.CSRFToken, w.Result().Cookies()[0]
		if cookie.Name != soloCookie || !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/solo-auth" {
			t.Fatal("invalid session cookie")
		}
	}
	authenticate("/solo-auth/setup", input)
	// The cookie drops Secure only for a plain-http page on this computer's own
	// address; WebKit would otherwise forget the login on reload.
	for i, tc := range []struct {
		name, host, origin, proto string
		tls, secure               bool
	}{
		{name: "https", host: "localhost:8080", origin: "https://localhost:8080", tls: true, secure: true},
		{name: "https proxy", host: "127.0.0.1:8080", origin: "https://kite.example", proto: "https", secure: true},
		{name: "local name", host: "localhost:8080", origin: "http://localhost:8080", proto: "http"},
		{name: "local v4", host: "127.0.0.1:8080", origin: "http://127.0.0.1:8080"},
		{name: "local v6", host: "[::1]:8080", origin: "http://[::1]:8080"},
		{name: "other http", host: "192.0.2.10:8080", origin: "http://192.0.2.10:8080", secure: true},
		{name: "forged proto", host: "kite.example", origin: "https://kite.example", proto: "http", secure: true},
		{name: "forged host", host: "localhost:8080", origin: "https://kite.example", proto: "http", secure: true},
		{name: "forged origin", host: "kite.example", origin: "http://localhost:8080", proto: "http", secure: true},
		{name: "local behind https", host: "localhost:8080", origin: "http://localhost:8080", proto: "https", secure: true},
	} {
		body, err := json.Marshal(gin.H{"password": password})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/solo-auth/login", bytes.NewReader(body))
		r.Host, r.RemoteAddr = tc.host, "198.51.100."+strconv.Itoa(i+1)+":1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", tc.origin)
		if tc.proto != "" {
			r.Header.Set("X-Forwarded-Proto", tc.proto)
		}
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if got := w.Result().Cookies(); w.Code != 200 || len(got) != 1 || got[0].Secure != tc.secure {
			t.Fatalf("%s: HTTP %d cookies %v, want Secure=%t", tc.name, w.Code, got, tc.secure)
		}
	}
	t.Run("solo install command", func(t *testing.T) {
		now := time.Now()
		store := &serverCodeStore{db: pg.db, now: func() time.Time { return now }}
		var log bytes.Buffer
		plugin := &soloPlugin{localLog: &log}
		solo := NewAppWithDeps(&Config{Edition: "solo", InstallBaseURL: "https://relay.example"}, zap.NewNop(), AppDeps{Plugins: []ext.RelayPlugin{plugin}})
		seedInstallRelease(t, solo, "", false, false, 1)
		r := gin.New()
		solo.RegisterRoutes(r)
		password := uuid.NewString()
		initCode := relaytest.SoloSetupCode(t, log.String())
		startupLines := strings.Split(log.String(), "\n")
		if len(startupLines) < 4 || !strings.HasPrefix(startupLines[2], "没有配置数据库：") || !strings.HasPrefix(startupLines[3], "No database configured:") {
			t.Fatal("expected the database warning immediately after both setup messages")
		}
		w := relaytestHTTP(r, "").Request("POST", "/solo-auth/setup", gin.H{"code": initCode, "password": password})
		var login struct{ AccessToken string }
		if json.Unmarshal(w.Body.Bytes(), &login) != nil || w.Code != 200 {
			t.Fatalf("setup: %d", w.Code)
		}
		client := relaytestHTTP(r, login.AccessToken)
		w = client.Request("POST", "/v1/install-codes", gin.H{"os": "linux"})
		var failure struct{ Error string }
		if json.Unmarshal(w.Body.Bytes(), &failure) != nil || w.Code != 503 || failure.Error != "database_required" {
			t.Fatalf("install without database: HTTP %d, error %q", w.Code, failure.Error)
		}
		solo.installCodes = &codeGate{store: store}
		w = client.Request("POST", "/v1/install-codes", gin.H{"os": "linux"})
		var issued struct {
			Code         string
			Command      string
			Commands     map[string]string
			ExpiresInSec int
		}
		if json.Unmarshal(w.Body.Bytes(), &issued) != nil || w.Code != 201 {
			t.Fatalf("install: %d", w.Code)
		}
		_, after, ok := strings.Cut(issued.Command, "X-Kite-Install-Code: ")
		code, _, _ := strings.Cut(after, "\"")
		if !ok || !validServerCode(code) || code != issued.Code {
			t.Fatal("installation command omitted code")
		}
		if w.Header().Get("Cache-Control") != "no-store" || len(issued.Commands) != 3 || issued.Commands["linux"] != issued.Command || issued.Commands["macos"] != issued.Command || !strings.Contains(issued.Commands["windows"], "'X-Kite-Install-Code' = '"+code+"'") || issued.ExpiresInSec <= 0 || issued.ExpiresInSec > 900 {
			t.Fatal("expected three uncached commands sharing one code and a remaining lifetime")
		}
		admin, _ := plugin.store.read(ctx)
		defer cleanupServerSQL(t, pg.db, "DELETE FROM server_codes WHERE owner=?", admin.actor)
		progress := func(code, state string) EnrollProgressResponse {
			t.Helper()
			w := client.Request("POST", "/v1/install-codes/progress", gin.H{"code": code})
			var got EnrollProgressResponse
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.State != state {
				t.Fatalf("progress: status=%d state=%q, want %q", w.Code, got.State, state)
			}
			return got
		}
		fetch := func(path, code string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("X-Kite-Install-Code", code)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			return w
		}
		checkPS := func(script string) {
			t.Helper()
			script = regexp.MustCompile(`(?m)^\s*#.*$`).ReplaceAllString(script, "")
			exitCode := "1"
			if strings.Contains(script, "function Invoke-KiteInstall") {
				exitCode = "$Code"
			}
			if len(regexp.MustCompile(`\bexit\b`).FindAllString(script, -1)) != 1 || !strings.Contains(script, "if ("+ext.InstallPowerShellNonInteractive+") { exit "+exitCode+" }") || !strings.Contains(script, "$global:LASTEXITCODE = "+exitCode) {
				t.Error("PowerShell installer must exit only for non-interactive failures")
			}
		}
		progress(code, "waiting")
		invalidCode := strings.Repeat("A", 43)
		for path, contentType := range map[string]string{
			"/v1/install/c.sh":  "text/x-shellscript; charset=utf-8",
			"/v1/install/c.ps1": "text/plain; charset=utf-8",
		} {
			w := fetch(path, code)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "KITE_DAEMON_EDITION=solo") || strings.Contains(w.Body.String(), "KITE_DAEMON_ACCOUNT_BASE_URL=") {
				t.Fatalf("unexpected personal installation script %s (HTTP %d)", path, w.Code)
			}
			if path == "/v1/install/c.sh" {
				for _, fragment := range []string{"--verify-relay", `"enrollProblem":"code_rejected"`, "--enroll-code-file"} {
					if !strings.Contains(w.Body.String(), fragment) {
						t.Errorf("rendered installer missing %q", fragment)
					}
				}
			} else {
				checkPS(w.Body.String())
				if !strings.Contains(w.Body.String(), "function Invoke-KiteInstall") || !strings.Contains(w.Body.String(), "已经接入了另一个云鸢站点") {
					t.Error("PowerShell installer is missing the preflight or entry point")
				}
			}
			w = fetch(path, invalidCode)
			script := w.Body.String()
			if w.Code != 200 || w.Header().Get("Content-Type") != contentType || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(script, "这条接入命令已失效") || strings.Contains(script, "KITE_DAEMON_EDITION") {
				t.Errorf("expected an uncached failure script for %s (HTTP %d)", path, w.Code)
			}
			if path == "/v1/install/c.ps1" {
				checkPS(script)
			} else if !strings.HasSuffix(strings.TrimSpace(script), "exit 1") {
				t.Error("failure shell script must exit with status 1")
			}
		}
		now = now.Add(3 * time.Second)
		progress(code, "installing")
		now = now.Add(180 * time.Second)
		progress(code, "stalled")
		fetch("/v1/install/c.sh", code)
		now = now.Add(3 * time.Second)
		progress(code, "installing")
		for range 3 {
			w = fetch("/v1/install/c.sh", code)
		}
		if w.Code != 200 || !strings.Contains(w.Body.String(), "这条接入命令已失效") {
			t.Fatal("sixth fetch must return the expired script")
		}
		now = now.Add(3 * time.Second)
		progress(code, "exhausted")
		issue := func() string {
			t.Helper()
			w := client.Request("POST", "/v1/install-codes", gin.H{"os": "linux"})
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &issued) != nil || !validServerCode(issued.Code) {
				t.Fatalf("sign new install code: %d", w.Code)
			}
			return issued.Code
		}
		const mirror, key = "https://kite.example.test/kite-releases", "KITE_DAEMON_RELEASE_MIRROR="
		for _, base := range []string{release.OSSReleaseBase, "https://GitHub.com/lumenlanai/kite/releases/", "", mirror} {
			solo.cfg.DaemonReleaseBase = base
			mirrorCode := issue()
			for _, path := range []string{"/v1/install/c.sh", "/v1/install/c.ps1"} {
				rendered := fetch(path, mirrorCode)
				script := rendered.Body.String()
				if rendered.Code != 200 || !strings.Contains(script, "|RELEASE_MIRROR)=") ||
					(base == mirror && (strings.Count(script, key) != 1 || !strings.Contains(script, key+mirror))) ||
					(base != mirror && strings.Contains(script, key)) {
					t.Fatalf("%s has incorrect mirror settings for %q", path, base)
				}
			}
		}
		solo.cfg.DaemonReleaseBase = ""
		code = issue()
		for range 5 {
			if _, err := solo.installCodes.Claim(ctx, "192.0.2.44", code, "enroll", func(*sql.Tx, claimedServerCode) (bool, error) { return false, nil }); err == nil {
				t.Fatal("mismatched enrollment claim succeeded")
			}
		}
		progress(code, "exhausted")
		previous := issue()
		code = issue()
		progress(previous, "replaced")
		w = relaytestHTTP(r, "").Request("POST", "/v1/machines/enroll-code", gin.H{"code": code, "reset": true, "hostname": "onboard-test"})
		var enrolled enrollResponse
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &enrolled) != nil || enrolled.MachineID == "" || progress(code, "connecting").MachineID != enrolled.MachineID {
			t.Fatalf("progress must refer to the enrolled machine: HTTP %d", w.Code)
		}
		const identityPath = "/v1/daemon/identity"
		w = relaytestHTTP(r, enrolled.Token).Request(http.MethodGet, identityPath, nil)
		var identity struct {
			MachineID string `json:"machineId"`
			Owner     string `json:"owner"`
		}
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &identity) != nil || identity.MachineID != enrolled.MachineID || identity.Owner != admin.actor {
			t.Fatalf("expected uncached identity for the enrolled machine and administrator: HTTP %d", w.Code)
		}
		w = relaytestHTTP(r, "invalid-machine-token").Request(http.MethodGet, identityPath, nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("invalid machine token: HTTP %d, want 401", w.Code)
		}
		conn := seedOwnedMachine(solo, admin.actor, enrolled.MachineID, "")
		if progress(code, "connected").MachineName == "" {
			t.Fatal("connected computer needs a name")
		}
		solo.hub.removeDaemon(enrolled.MachineID, conn)
		conn.close()
		now = now.Add(60 * time.Second)
		progress(code, "offline")
		w = relaytestHTTP(r, "").Request("POST", "/v1/machines/enroll-code", gin.H{"code": code})
		if w.Code != 403 {
			t.Fatalf("consumed code accepted: %d", w.Code)
		}
		code = issue()
		now = now.Add(15 * time.Minute)
		progress(code, "expired")
		store.progress.limiter = ratelimit.NewKeyed(60, 60)
		store.progress.limiter.Now = store.now
		for range 60 {
			progress(code, "expired")
		}
		w = client.Request("POST", "/v1/install-codes/progress", gin.H{"code": code})
		var failures, fetches int
		err := pg.db.QueryRowContext(ctx, "SELECT failures,script_fetches FROM server_codes WHERE code_hash=?", serverCodeHash(code)).Scan(&failures, &fetches)
		if w.Code != 429 || w.Header().Get("Retry-After") != "10" || err != nil || failures != 0 || fetches != 0 {
			t.Fatalf("progress must have a separate rate limit: HTTP %d; failures=%d fetches=%d err=%v", w.Code, failures, fetches, err)
		}
		solo.installCodes.fetchLimiter = ratelimit.NewKeyed(1, 1)
		solo.installCodes.fetchLimiter.Now = store.now
		fetch("/v1/install/c.sh", code)
		w = fetch("/v1/install/c.sh", code)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "尝试太频繁") {
			t.Fatal("rate limited fetch must explain the retry")
		}
	})
	request("POST", "/solo-auth/setup", input, 410)
	request("GET", "/v1/fleet", nil, 200)
	{ // The administrator can only list and mark their own local notifications.
		var session struct{ Actor string }
		if err := json.Unmarshal(request("GET", "/solo-auth/session", nil, 200).Body.Bytes(), &session); err != nil || session.Actor == "" {
			t.Fatal("missing administrator identity")
		}
		keys := []string{"ntf_" + ids.RandomHex(8), "ntf_" + ids.RandomHex(8)}
		for i, owner := range []string{session.Actor, "other-" + session.Actor} {
			n := &notify.Notification{ID: keys[i], AccountID: owner, Category: notify.CategorySession, Type: "turn.done", Title: "Conversation finished", CreatedAt: time.Now()}
			if added, err := store.Insert(ctx, n); err != nil || !added {
				t.Fatalf("store notification: added=%t err=%v", added, err)
			}
			t.Cleanup(func() {
				_, err := pg.db.ExecContext(context.Background(), "DELETE FROM notify_business_notifications WHERE id=?", n.ID)
				if err != nil {
					t.Error(err)
				}
			})
		}
		checkList := func(read bool) {
			t.Helper()
			var result struct{ Notifications []notify.Notification }
			w := request("GET", "/v1/notifications?category=session", nil, 200)
			if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Notifications) != 1 || result.Notifications[0].ID != keys[0] || result.Notifications[0].Read() != read {
				t.Fatalf("unexpected local notification list: %s", w.Body)
			}
		}
		checkList(false)
		request("POST", "/v1/notifications/"+keys[1]+"/read", nil, 404)
		request("POST", "/v1/notifications/"+keys[0]+"/read", nil, 200)
		checkList(true)
		var outbox int
		if err := pg.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notify_forward_outbox WHERE account_id IN (?,?)", session.Actor, "other-"+session.Actor).Scan(&outbox); err != nil || outbox != 0 {
			t.Fatalf("unexpected outbound notifications: %d err=%v", outbox, err)
		}
	}
	relaytestHTTP(router, bearer).Web(t).Close()
	request("POST", "/solo-auth/token", nil, 200)
	saved, csrf := csrf, ""
	request("POST", "/solo-auth/logout", nil, 403)
	csrf = saved
	request("POST", "/solo-auth/logout", nil, 204)
	request("GET", "/v1/fleet", nil, 401)
	authenticate("/solo-auth/login", gin.H{"password": password})
	request("POST", "/v1/auth/op-password/reset/password", gin.H{"password": password, "pin": "245803"}, 200)
	next := ids.RandomHex(16)
	request("POST", "/solo-auth/password", gin.H{"oldPassword": password, "newPassword": next}, 204)
	request("GET", "/v1/fleet", nil, 401)
	request("POST", "/solo-auth/login", gin.H{"password": password}, 401)
	request("POST", "/solo-auth/login", gin.H{"password": password}, 429)
	request("POST", "/solo-auth/login", gin.H{"password": next}, 429)
	ip = "192.0.2.2:1234"
	authenticate("/solo-auth/login", gin.H{"password": next})
	rejectAudit()
	if err := resetSoloAdmin(ctx, solo.store, password, audit); err == nil || !strings.Contains(err.Error(), "audit unavailable") {
		t.Fatalf("expected audit write failure, got %v", err)
	}
	cleanupServerSQL(t, pg.db, "DROP TRIGGER fail_solo_audit")
	request("GET", "/v1/fleet", nil, 200)
	authenticate("/solo-auth/login", gin.H{"password": next})
	if err := resetSoloAdmin(ctx, solo.store, password, audit); err != nil {
		t.Fatal(err)
	}
	request("GET", "/v1/fleet", nil, 401)
	authenticate("/solo-auth/login", gin.H{"password": password})
}

func TestSoloAgentCredentialMCP(t *testing.T) {
	pg, _ := historyTestMySQL(t)
	truncateExtra(t, pg, "solo_admin", "solo_sessions", "agent_credentials")
	t.Cleanup(func() { truncateExtra(t, pg, "solo_admin", "solo_sessions", "agent_credentials") })
	var startup bytes.Buffer
	solo := &soloPlugin{localLog: &startup, keyPath: filepath.Join(t.TempDir(), "key")}
	a := NewAppWithDeps(&Config{Edition: "solo"}, zap.NewNop(), AppDeps{DB: pg, Audit: NewMysqlAudit(pg), Plugins: []ext.RelayPlugin{solo}})
	router := gin.New()
	a.RegisterRoutes(router)
	code := relaytest.SoloSetupCode(t, startup.String())
	w := relaytestHTTP(router, "").Request("POST", "/solo-auth/setup", gin.H{"code": code, "password": ids.RandomHex(16)})
	var login struct{ AccessToken string }
	if json.Unmarshal(w.Body.Bytes(), &login) != nil || w.Code != 200 {
		t.Fatalf("setup: %d", w.Code)
	}
	admin := relaytestHTTP(router, login.AccessToken)
	w = admin.Request("POST", "/v1/agent-auth/credentials", agentGrant{Name: "automation", Scopes: []string{"machines.read"}, Days: 7})
	var grant struct {
		Credential struct{ ID string }
		Token      string `json:"access_token"`
	}
	if json.Unmarshal(w.Body.Bytes(), &grant) != nil || w.Code != 201 || !strings.HasPrefix(grant.Token, "kat_") {
		t.Fatalf("grant: %d", w.Code)
	}
	agent := relaytestHTTP(router, grant.Token)
	if !agent.Tool(t, "kite_list_machines", gin.H{}, nil) {
		t.Fatal("read scope denied")
	}
	{
		keyResponse := admin.Request("POST", "/v1/agent-auth/credentials", agentGrant{Name: "runtime key", Scopes: []string{"secrets.read"}, Days: 7})
		var keyGrant struct {
			Token string `json:"access_token"`
		}
		if err := json.Unmarshal(keyResponse.Body.Bytes(), &keyGrant); err != nil || keyResponse.Code != 201 || keyGrant.Token == "" {
			t.Fatalf("runtime key grant: %d %s", keyResponse.Code, keyResponse.Body.String())
		}
		identity, err := a.webAuthn.VerifyIdentity(t.Context(), login.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		owner := identity.Actor
		keyAgent := relaytestHTTP(router, keyGrant.Token)
		var status struct{ AgentKey wire.AgentKeySupport }
		if !keyAgent.Tool(t, sessiontools.GetAgentKeyStatus, gin.H{"agent": "deepseek"}, &status) || status.AgentKey.Account.State != "A0" {
			t.Fatalf("solo key status: %+v", status.AgentKey.Account)
		}
		dc := seedOwnedMachine(a, owner, "bundle-pc", "")
		if plan, code := a.dshKeyPlan(context.Background(), owner, "bundle-pc", "session.start"); code != "" || plan.Source != wire.AgentKeySourceLocal {
			t.Fatalf("solo local source: %s %s", plan.Source, code)
		}
		session := wire.SessionStarted{SessionID: "bundle-session", MachineID: "bundle-pc", Agent: "codex", StartedBy: owner, TUI: true}
		if err := a.sessions.Start(session); err != nil {
			t.Fatal(err)
		}
		request := wire.ActionToolRequest{ReqID: "bundle-call", SessionID: session.SessionID, Method: sessiontools.GetTeamBundle, Arguments: json.RawMessage(`{"unexpected":true}`)}
		a.handleActionToolRequest(session.MachineID, mustFrame(t, wire.TypeActionToolRequest, request))
		var reply wire.ActionToolResponse
		for _, frame := range collectDaemonFrames(dc) {
			if frame.Type == wire.TypeActionToolResponse {
				if err := frame.Decode(&reply); err != nil {
					t.Fatal(err)
				}
			}
		}
		if reply.ReqID != request.ReqID || reply.Status != wire.ActionToolStatusDenied || reply.ErrorCode != "action_identity_denied" || len(reply.Detail) != 0 {
			t.Errorf("daemon bundle call: %+v", reply)
		}
	}
	call := gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": gin.H{"name": "kite_get_install_command", "arguments": gin.H{"os": "linux"}}}
	w = agent.Request("POST", "/v1/mcp", call)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "scope_denied") {
		t.Fatalf("expected scope denial (HTTP %d)", w.Code)
	}
	if w = admin.Request("DELETE", "/v1/agent-auth/credentials/"+grant.Credential.ID, nil); w.Code != 204 {
		t.Fatalf("revoke: %d", w.Code)
	}
	if w = agent.Request("POST", "/v1/mcp", call); w.Code != 401 {
		t.Fatalf("revoked credential: %d", w.Code)
	}
}
