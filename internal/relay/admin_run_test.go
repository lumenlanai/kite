package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/wire"
)

const adminFixtureOwner = "user-owner"
const adminFixtureMachine = "admin-fixture-machine"

type adminTestAuth struct{ stubWebAuthn }

func (s adminTestAuth) VerifyIdentity(ctx context.Context, tok string) (Identity, error) {
	if tok == "delegated" {
		return Identity{Actor: adminFixtureOwner, Kind: ext.CredentialDelegated, Scopes: []string{scopeWSConnect}}, nil
	}
	return s.stubWebAuthn.VerifyIdentity(ctx, tok)
}

type adminIntercept struct{ seen atomic.Int32 }

func (*adminIntercept) Name() string { return "admin_test_observer" }

func (i *adminIntercept) InterceptWebCommand(stage ext.FrameStage, _, _, _ string, _ ext.WebConn, f wire.Frame) ext.FrameVerdict {
	if stage == ext.BeforeWebCommand && strings.HasPrefix(string(f.Type), "admin.") {
		i.seen.Add(1)
	}
	return ext.FramePass
}

type adminRelayFixture struct {
	t         *testing.T
	a         *App
	daemon    *wsConn
	router    *gin.Engine
	now       time.Time
	logs      *observer.ObservedLogs
	intercept *adminIntercept
}

func newAdminRelayFixture(t *testing.T, deps ...AppDeps) *adminRelayFixture {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	f := &adminRelayFixture{t: t, router: gin.New(), now: time.Now(), logs: logs, intercept: &adminIntercept{}}
	if len(deps) != 0 {
		f.a = NewAppWithDeps(&Config{}, zap.New(core), deps[0])
	} else {
		f.a = NewApp(&Config{}, zap.New(core))
	}
	useTestWebAuthn(f.a, adminTestAuth{})
	f.a.adminRuns.now = func() time.Time { return f.now }
	f.daemon = seedOwnedMachine(f.a, adminFixtureOwner, adminFixtureMachine, "")
	f.a.registry.SetAdminRun(adminFixtureMachine, "boot-a", &wire.AdminRunAvailability{
		Available: true, Templates: []wire.AdminTemplateInfo{
			{Name: "fixture", Params: []wire.AdminTemplateParam{{Name: "mode", Values: []string{"check"}}}},
		},
	}, true)
	f.a.mounts.interceptors = append(f.a.mounts.interceptors, f.intercept)
	f.a.RegisterRoutes(f.router)
	return f
}

func (f *adminRelayFixture) credential() agentCredential {
	return agentCredential{ID: "admin-fixture-cred", Name: "Fixture", Owner: adminFixtureOwner, Scopes: []string{"machines.read", "remote.exec"}}
}

func (f *adminRelayFixture) call(c agentCredential, name string, args map[string]any) (map[string]any, error) {
	f.t.Helper()
	data, _ := json.Marshal(args)
	out, err := f.a.agentToolCall(context.Background(), c, name, data)
	if err != nil {
		return nil, err
	}
	return out.(map[string]any), nil
}

func (f *adminRelayFixture) request(c agentCredential, key string) (map[string]any, error) {
	return f.call(c, sessiontools.RequestAdminRun, map[string]any{
		"machineId": adminFixtureMachine, "template": "fixture", "args": map[string]string{"mode": "check"}, "idempotencyKey": key,
	})
}

func (f *adminRelayFixture) create(key string) string {
	f.t.Helper()
	out, err := f.request(f.credential(), key)
	if err != nil || out["state"] != wire.AdminRunPreparing {
		f.t.Fatalf("request: %v (%v)", out, err)
	}
	f.expectDown(wire.TypeAdminRunPrepare)
	return out["runId"].(string)
}

func (f *adminRelayFixture) prepared(id string, trial bool) {
	f.a.handleDaemonFrame(adminFixtureMachine, mustFrame(f.t, wire.TypeAdminRunPrepared, wire.AdminRunPrepared{
		RunID: id, Display: wire.AdminRunDisplay{Summary: map[string]string{"zh": "检查", "en": "Check"}, Command: "id -u", Full: "fixture example"},
		Fingerprint: strings.Repeat("e", 64), TimeoutSeconds: 30, NoPasswordTrial: trial,
	}))
}

func (f *adminRelayFixture) state(id string, ev wire.AdminRunState) {
	ev.RunID, ev.BootID = id, "boot-a"
	f.a.handleDaemonFrame(adminFixtureMachine, mustFrame(f.t, wire.TypeAdminRunState, ev))
}

func (f *adminRelayFixture) view(id string, state wire.AdminRunStateName) adminRun {
	f.t.Helper()
	r, ok := f.a.adminRuns.lookup(adminFixtureOwner, id)
	if !ok || r.state() != state {
		f.t.Fatalf("run %s: state %s, want %s", id, r.state(), state)
	}
	return r
}

func (f *adminRelayFixture) expectDown(kind wire.Type) wire.Frame {
	f.t.Helper()
	select {
	case message := <-f.daemon.send:
		if message.json.Type != kind {
			f.t.Fatalf("down frame %s, want %s", message.json.Type, kind)
		}
		return message.json
	case <-time.After(5 * time.Second):
		f.t.Fatalf("missing down frame %s", kind)
		return wire.Frame{}
	}
}

func (f *adminRelayFixture) noDown() {
	f.t.Helper()
	select {
	case msg := <-f.daemon.send:
		f.t.Fatalf("unexpected daemon frame %s", msg.json.Type)
	default:
	}
}

func (f *adminRelayFixture) web(method, path, token, raw string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func (f *adminRelayFixture) openFake(conn *wsConn, id string, want string) {
	f.t.Helper()
	who := Identity{Actor: adminFixtureOwner, Kind: ext.CredentialWeb}
	if code := f.a.openAdminRun(context.Background(), who, conn, wire.AdminOpen{RunID: id}); code != want {
		f.t.Fatalf("open: %q, want %q", code, want)
	}
	if want == "" {
		f.expectDown(wire.TypeAdminRunStart)
		f.state(id, wire.AdminRunState{State: wire.AdminRunAwaitingPassword})
	}
}

func TestAdminRunCardAndMCP(t *testing.T) {
	t.Run("input_path", func(t *testing.T) {
		var pg *MySQLStore
		var deps []AppDeps
		if testMySQLConfigured() {
			store, done := openTestMySQL(t, requireMySQLDSN(t))
			t.Cleanup(done)
			pg = store
			deps = append(deps, AppDeps{DB: pg, Audit: NewMysqlAudit(pg)})
		}
		f := newAdminRelayFixture(t, deps...)
		var vaultMu sync.Mutex
		var vaultCalls [][]any
		record := func(args ...any) {
			vaultMu.Lock()
			defer vaultMu.Unlock()
			vaultCalls = append(vaultCalls, args)
		}
		vault := &countingKeytail{agentKeyStub: &agentKeyStub{
			onRelease: func(_ context.Context, owner, binding string, body ext.AgentKeyReleaseBody) (ext.RuntimeReleased, error) {
				record("Release", owner, binding, body)
				return ext.RuntimeReleased{}, nil
			},
			onConfirm: func(_ context.Context, owner, binding, release string) (ext.RuntimeConfirmed, error) {
				record("Confirm", owner, binding, release)
				return ext.RuntimeConfirmed{}, nil
			},
			onClose: func(_ context.Context, owner, binding, release string) error {
				record("Close", owner, binding, release)
				return nil
			},
			onRevoke: func(_ context.Context, owner, binding string, version uint64) (ext.RuntimeRetired, error) {
				record("Revoke", owner, binding, version)
				return ext.RuntimeRetired{}, nil
			},
		}}
		f.a.agentKeys.kt = vault
		f.a.opPassword.required = true
		nSessions := len(f.a.sessions.List())
		id := f.create("input")
		f.prepared(id, false)
		server := httptest.NewServer(f.router)
		defer server.Close()
		connect := func(token string) *websocket.Conn {
			t.Helper()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/web/connect?caps=decision-kinds&token="+token, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ws.Close() })
			return ws
		}
		send := func(ws *websocket.Conn, typ wire.Type, payload any) {
			t.Helper()
			if err := ws.WriteJSON(mustFrame(t, typ, payload)); err != nil {
				t.Fatal(err)
			}
		}
		open := func(ws *websocket.Conn, target, code string) {
			t.Helper()
			send(ws, wire.TypeAdminOpen, wire.AdminOpen{RunID: target, RequestID: "open-fixture"})
			_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
			for {
				var frame wire.Frame
				if err := ws.ReadJSON(&frame); err != nil {
					t.Fatal(err)
				}
				if frame.Type != wire.TypeAdminOpenResult {
					continue
				}
				var got wire.AdminOpenResult
				if err := frame.Decode(&got); err != nil || got.OK != (code == "") || got.Code != code || got.RunID != target {
					t.Fatalf("open reply = %+v (%v), want %q", got, err, code)
				}
				return
			}
		}
		viewer := connect("owner")
		nonViewer := connect("owner")
		foreign := connect("foreign")
		delegated := connect("delegated")
		open(viewer, id, "op_password_required")
		f.a.opPassword.Grant(adminFixtureOwner)
		open(viewer, id, "")
		f.expectDown(wire.TypeAdminRunStart)
		f.state(id, wire.AdminRunState{State: wire.AdminRunAwaitingPassword})
		var suffix [4]byte
		if _, err := rand.Read(suffix[:]); err != nil {
			t.Fatal(err)
		}
		sentinel := fmt.Sprintf("test-admin-key-sentinel-%x", suffix)
		encoded := base64.StdEncoding.EncodeToString([]byte(sentinel))
		payload := wire.AdminInput{RunID: id, DataB64: encoded}
		send(viewer, wire.TypeAdminInput, payload)
		var forwarded wire.AdminInput
		if err := f.expectDown(wire.TypeAdminInput).Decode(&forwarded); err != nil || forwarded != payload {
			t.Fatalf("unexpected administrator input forwarded: %v", err)
		}
		for _, denied := range []*websocket.Conn{nonViewer, foreign, delegated} {
			send(denied, wire.TypeAdminInput, payload)
			open(denied, "invalid", "not_found")
			f.noDown()
		}
		open(delegated, id, "not_found")
		f.a.hub.removeDaemon(adminFixtureMachine, f.daemon)
		send(viewer, wire.TypeAdminInput, payload)
		open(viewer, "invalid", "not_found")
		f.a.hub.addDaemon(adminFixtureMachine, f.daemon)
		f.noDown()
		r := f.view(id, wire.AdminRunAwaitingPassword)
		checkEvidence := func(label string, data []byte) {
			t.Helper()
			if bytes.Contains(data, []byte(sentinel)) || bytes.Contains(data, []byte(encoded)) {
				t.Errorf("administrator input appeared in %s", label)
			}
		}
		checkJSON := func(label string, value any) {
			t.Helper()
			data, err := json.Marshal(value)
			if err != nil {
				t.Errorf("encode %s: %v", label, err)
				return
			}
			checkEvidence(label, data)
		}
		audit := f.a.audit.Query(AuditQuery{Actor: adminFixtureOwner})
		dv, _ := f.a.accessDecisionView(adminFixtureOwner, r.decisionID())
		sessions := f.a.sessions.List()
		if f.intercept.seen.Load() != 0 || len(sessions) != nSessions {
			t.Fatal("administrator input appeared outside the dedicated route")
		}
		checkJSON("relay logs", f.logs.All())                                          // C3 relay 日志
		checkJSON("audit and decision", []any{audit, dv, adminRunProjection(r, true)}) // C3 审计与申请回执
		checkEvidence("administrator request", []byte(fmt.Sprintf("%+v", r)))          // C3 申请记录
		checkJSON("session snapshots", sessions)                                       // C3-2 会话快照
		checkEvidence("session snapshots", []byte(fmt.Sprintf("%+v", sessions)))       // C3-2 会话内部字段
		f.a.deliveries.mu.Lock()
		checkEvidence("drafts and deliveries", []byte(fmt.Sprintf("%+v %+v", f.a.deliveries.drafts, f.a.deliveries.deliveries))) // C3-3 投递记录
		f.a.deliveries.mu.Unlock()
		f.a.staged.mu.Lock()
		for key, staged := range f.a.staged.mem {
			checkJSON("staged deliveries", []any{key, staged.list, staged.undispatched}) // C3-3 暂存记录
		}
		f.a.staged.mu.Unlock()
		f.a.noticeRefs.mu.Lock()
		checkEvidence("delivery notice references", []byte(fmt.Sprintf("%+v", f.a.noticeRefs.rows))) // C3-3 通知引用
		f.a.noticeRefs.mu.Unlock()
		vaultMu.Lock()
		// C3-4 授权通道全程不调用守狸。
		if count := vault.states + len(vaultCalls); count != 0 {
			t.Errorf("administrator input touched the key vault (%d calls)", count)
		}
		checkJSON("key vault arguments", vaultCalls) // C3-4 守狸调用参数
		vaultMu.Unlock()
		if pg != nil {
			ctx := dbpolicytest.FixtureContext(t.Context())
			rows, err := pg.db.QueryContext(ctx, `SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE
				FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND DATA_TYPE IN
				('char','varchar','tinytext','text','mediumtext','longtext','json','binary','varbinary','tinyblob','blob','mediumblob','longblob')`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			type column struct{ table, name, dataType string }
			var columns []column
			for rows.Next() {
				var col column
				if err := rows.Scan(&col.table, &col.name, &col.dataType); err != nil {
					t.Fatal(err)
				}
				columns = append(columns, col)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			// C3-2/C3-3/C3-4 避免没有可扫描列的空断言。
			if len(columns) == 0 {
				t.Fatal("no MySQL columns eligible for the administrator input scan")
			}
			quote := func(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }
			for _, col := range columns {
				value := quote(col.name)
				if col.dataType == "json" {
					value = "CAST(" + value + " AS CHAR)"
				}
				query := fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE
					LOCATE(CAST(? AS BINARY), %s) > 0 OR LOCATE(CAST(? AS BINARY), %s) > 0)`, quote(col.table), value, value)
				var found bool
				if err := pg.db.QueryRowContext(ctx, query, sentinel, encoded).Scan(&found); err != nil {
					t.Fatalf("scan MySQL %s.%s: %v", col.table, col.name, err)
				}
				// C3-2/C3-3/C3-4 全库会话历史、投递记录与保险箱。
				if found {
					t.Errorf("administrator input appeared in MySQL %s.%s", col.table, col.name)
				}
			}
		}
	})
	t.Run("agent_cannot_write", func(t *testing.T) {
		f := newAdminRelayFixture(t)
		id := f.create("no-write")
		f.prepared(id, false)
		for _, name := range []string{"kite_send_session_input", "kite_send_session_message"} {
			c := f.credential()
			c.Scopes = append(c.Scopes, "sessions.write")
			if _, err := f.call(c, name, map[string]any{"sessionId": id, "text": "test", "idempotencyKey": "no-write"}); err == nil || err.Error() != "not_found" {
				t.Fatalf("%s: %v", name, err)
			}
		}
		rec := f.web("POST", "/v1/decisions/"+accessAdminPrefix+id+"/answer", "owner", `{"answer":"confirm"}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "decision_kind_mismatch") {
			t.Fatalf("answer status %d: %s", rec.Code, rec.Body.String())
		}
		f.noDown()
	})
	t.Run("trial_paths", func(t *testing.T) {
		for _, tc := range []struct {
			key             string
			trial, password bool
		}{
			{"success", true, false}, {"needs-password", true, true}, {"always-card", false, false},
		} {
			f := newAdminRelayFixture(t)
			id := f.create(tc.key)
			f.prepared(id, tc.trial)
			if !tc.trial {
				f.noDown()
				f.view(id, wire.AdminRunRequested)
				continue
			}
			var start wire.AdminRunStart
			if f.expectDown(wire.TypeAdminRunStart).Decode(&start) != nil || start.Mode != "trial" {
				t.Fatalf("wrong trial start: %+v", start)
			}
			if tc.password {
				f.state(id, wire.AdminRunState{State: wire.AdminRunNeedsPassword})
				f.view(id, wire.AdminRunRequested)
				continue
			}
			f.state(id, wire.AdminRunState{State: wire.AdminRunRunning})
			f.state(id, wire.AdminRunState{State: wire.AdminRunSucceeded})
			if r := f.view(id, wire.AdminRunSucceeded); r.card || !r.nopasswd {
				t.Fatalf("successful trial has wrong card/audit view: %+v", r)
			}
			audit := f.a.audit.Query(AuditQuery{Actor: adminFixtureOwner})
			if !slices.ContainsFunc(audit, func(entry AuditEntry) bool {
				return entry.Kind == AuditAdminRunStarted && strings.Contains(entry.Detail, "nopasswd=true")
			}) {
				t.Fatal("trial start audit missing")
			}
			notices, err := f.a.notifyStore.(notify.LocalCenterStore).List(context.Background(), adminFixtureOwner, notify.CategorySecurity, "", 10)
			if err != nil || len(notices) != 1 || notices[0].Type != notify.TypeAdminRunExecuted {
				t.Fatalf("trial notification: %v (%v)", notices, err)
			}
		}
	})
	t.Run("state", func(t *testing.T) {
		f := newAdminRelayFixture(t)
		owner := Identity{Actor: adminFixtureOwner, Kind: ext.CredentialWeb}
		viewer, other := fakeDaemonConn(), fakeDaemonConn()
		viewer.userWeb, other.userWeb = true, true
		closeViewer := func(c *wsConn, id string) {
			f.a.handleAdminWebFrame(context.Background(), owner, c, mustFrame(t, wire.TypeAdminClose, wire.AdminClose{RunID: id}))
		}
		expectClose := func(id string) {
			var cancel wire.AdminRunCancel
			if f.expectDown(wire.TypeAdminRunCancel).Decode(&cancel) != nil || cancel.RunID != id || cancel.Reason != "closed" {
				t.Fatalf("dialog close cancel: %+v", cancel)
			}
		}
		id := f.create("expiry")
		f.prepared(id, false)
		f.now = f.now.Add(30 * time.Minute)
		f.a.sweepAdminRunsOnce()
		f.view(id, wire.AdminRunExpired)

		id = f.create("close-view")
		replayed, err := f.request(f.credential(), "close-view")
		if err != nil || replayed["runId"] != id {
			t.Fatalf("same key: %v (%v)", replayed, err)
		}
		f.noDown()
		if _, err := f.request(f.credential(), "busy"); err == nil || err.Error() != "admin_run_busy" {
			t.Fatalf("second run: %v", err)
		}
		f.prepared(id, false)
		f.openFake(viewer, id, "")
		closeViewer(other, id)
		f.view(id, wire.AdminRunAwaitingPassword)
		f.noDown()
		closeViewer(viewer, id)
		expectClose(id)
		f.view(id, wire.AdminRunRequested)
		f.openFake(viewer, id, "")
		f.a.adminRunsOnWebDisconnect(owner, viewer)
		expectClose(id)
		f.view(id, wire.AdminRunRequested)
		f.openFake(viewer, id, "")
		closeViewer(viewer, id)
		expectClose(id)
		f.openFake(viewer, id, "run_not_openable")

		f = newAdminRelayFixture(t)
		id = f.create("same-boot")
		f.prepared(id, false)
		f.openFake(viewer, id, "")
		f.state(id, wire.AdminRunState{State: wire.AdminRunRunning})
		closeViewer(viewer, id)
		f.view(id, wire.AdminRunRunning)
		f.noDown()
		f.a.adminRunsOnDaemonDisconnect(adminFixtureMachine)
		f.a.adminRunsOnDaemonHello(adminFixtureMachine, "boot-a")
		f.state(id, wire.AdminRunState{State: wire.AdminRunSucceeded, Resync: true})
		f.view(id, wire.AdminRunSucceeded)
		checkMCP := func(id string, want wire.AdminRunStateName, outcome any, meaning string) {
			t.Helper()
			out, err := f.call(f.credential(), sessiontools.GetAdminRun, map[string]any{"runId": id})
			gotOutcome, present := out["outcomeKnown"]
			// C2-1 离线与重启的回执区分已知、未知和仍待确认。
			if err != nil || out["state"] != want || present != (outcome != nil) || gotOutcome != outcome ||
				out["meaning"] != agenttext.T(agenttext.ZH, "admin_run.meaning."+meaning, nil) {
				t.Errorf("MCP %s receipt with outcomeKnown=%v: %v (%v)", meaning, outcome, out, err)
			}
			// C2-1 离线和重启的模拟状态帧没有执行输出。
			if _, present := out["outputTail"]; present {
				t.Errorf("MCP %s receipt unexpectedly exposes outputTail", meaning)
			}
		}
		for _, mode := range []string{"password", "restarted", "unreachable"} {
			f = newAdminRelayFixture(t)
			id = f.create(mode)
			f.prepared(id, false)
			f.openFake(viewer, id, "")
			if mode != "password" {
				f.state(id, wire.AdminRunState{State: wire.AdminRunRunning})
			}
			f.a.adminRunsOnDaemonDisconnect(adminFixtureMachine)
			switch mode {
			case "restarted":
				f.a.adminRunsOnDaemonHello(adminFixtureMachine, "boot-b")
				f.view(id, wire.AdminRunDaemonRestarted)
				checkMCP(id, wire.AdminRunDaemonRestarted, false, "daemon_restarted")
			case "unreachable":
				checkMCP(id, wire.AdminRunRunning, nil, "unreachable")
				f.now = f.now.Add(5*time.Minute + 30*time.Second)
				f.a.sweepAdminRunsOnce()
				if r := f.view(id, wire.AdminRunMachineOffline); r.outcomeKnown == nil || *r.outcomeKnown {
					t.Fatalf("offline execution outcome: %+v", r)
				}
				checkMCP(id, wire.AdminRunMachineOffline, false, "offline_unknown")
			case "password":
				if r := f.view(id, wire.AdminRunMachineOffline); r.outcomeKnown == nil || !*r.outcomeKnown {
					t.Fatalf("offline password outcome: %+v", r)
				}
				checkMCP(id, wire.AdminRunMachineOffline, true, "offline_known")
			}
		}
		f = newAdminRelayFixture(t)
		id = "adm_0123456789012345678901"
		f.state(id, wire.AdminRunState{State: wire.AdminRunRunning, Resync: true, Target: "fixture"})
		var orphan wire.AdminRunCancel
		if f.expectDown(wire.TypeAdminRunCancel).Decode(&orphan) != nil || orphan.Reason != "orphan" {
			t.Fatalf("orphan cancellation: %+v", orphan)
		}
		f.state(id, wire.AdminRunState{State: wire.AdminRunSucceeded, Resync: true, Target: "fixture"})
		found := false
		for _, e := range f.a.audit.Query(AuditQuery{Actor: adminFixtureOwner}) {
			found = found || e.Kind == AuditAdminRunFinished && strings.Contains(e.Detail, "orphan=true")
		}
		if !found {
			t.Fatal("orphan completion audit missing")
		}
		id = f.create("daemon-busy")
		f.state(id, wire.AdminRunState{State: wire.AdminRunFailed, Reason: "daemon_busy"})
		if _, err := f.call(f.credential(), sessiontools.GetAdminRun, map[string]any{"runId": id}); err == nil || err.Error() != "admin_run_busy" {
			t.Fatalf("daemon busy tool response: %v", err)
		}
	})
	t.Run("mcp", func(t *testing.T) {
		f := newAdminRelayFixture(t)
		c := f.credential()
		reader := c
		reader.Scopes = []string{"machines.read"}
		if _, err := f.request(reader, "denied"); err == nil || err.Error() != "scope_denied" {
			t.Fatalf("read-only request: %v", err)
		}
		id := f.create("mcp")
		f.prepared(id, false)
		foreign := c
		foreign.Owner = "user-foreign"
		get := map[string]any{"runId": id}
		if _, err := f.call(foreign, sessiontools.GetAdminRun, get); err == nil || err.Error() != "not_found" {
			t.Fatalf("foreign get: %v", err)
		}
		cancelled, err := f.call(c, sessiontools.CancelAdminRun, get)
		if err != nil || cancelled["state"] != wire.AdminRunCancelled {
			t.Fatalf("cancelled: %v (%v)", cancelled, err)
		}
		id = f.create("mcp-output")
		f.prepared(id, false)
		viewer := fakeDaemonConn()
		viewer.userWeb = true
		f.openFake(viewer, id, "")
		f.state(id, wire.AdminRunState{State: wire.AdminRunRunning})
		f.state(id, wire.AdminRunState{State: wire.AdminRunSucceeded, OutputTail: "completed"})
		get = map[string]any{"runId": id, "waitSeconds": 1}
		out, err := f.call(c, sessiontools.GetAdminRun, get)
		if err != nil || out["outputTail"] != "completed" || out["meaning"] == "" || out["decisionId"] != accessAdminPrefix+id {
			t.Fatalf("initiator projection: %v (%v)", out, err)
		}
		reader.ID = "another-credential"
		out, err = f.call(reader, sessiontools.GetAdminRun, get)
		if err != nil || out["outputTail"] != nil {
			t.Fatalf("other credential projection: %v (%v)", out, err)
		}
		web := f.web("GET", "/v1/admin-runs/"+id, "owner", "")
		if web.Code != http.StatusOK || !strings.Contains(web.Body.String(), "completed") {
			t.Fatalf("owner HTTP projection %d: %s", web.Code, web.Body.String())
		}
		for _, tc := range []struct {
			meaning string
			event   wire.AdminRunState
			want    map[string]any
		}{
			{"auth_failed", wire.AdminRunState{State: wire.AdminRunAuthFailed, OutputTail: "leak-tail"},
				map[string]any{"state": wire.AdminRunAuthFailed}},
			{"password_timeout", wire.AdminRunState{State: wire.AdminRunTimeout, Phase: "password", OutputTail: "leak-tail"},
				map[string]any{"state": wire.AdminRunTimeout, "phase": "password"}},
			{"no_prompt", wire.AdminRunState{State: wire.AdminRunTimeout, Phase: "password", Reason: "no_prompt", OutputTail: "leak-tail"},
				map[string]any{"state": wire.AdminRunTimeout, "phase": "password", "reason": "no_prompt"}},
			{"run_timeout_confirmed", wire.AdminRunState{State: wire.AdminRunTimeout, Phase: "run", ExitConfirmed: new(true)},
				map[string]any{"state": wire.AdminRunTimeout, "phase": "run", "exitConfirmed": true}},
		} {
			id = f.create("mcp-" + tc.meaning)
			f.prepared(id, false)
			f.openFake(viewer, id, "")
			if tc.meaning == "run_timeout_confirmed" {
				f.state(id, wire.AdminRunState{State: wire.AdminRunRunning})
			}
			f.state(id, tc.event)
			out, err := f.call(c, sessiontools.GetAdminRun, map[string]any{"runId": id})
			// C2-1 密码错误和两种超时的回执含义及字段。
			if err != nil || out["meaning"] != agenttext.T(agenttext.ZH, "admin_run.meaning."+tc.meaning, nil) {
				t.Errorf("MCP %s receipt: %v (%v)", tc.meaning, out, err)
			}
			for _, field := range []string{"state", "phase", "reason", "exitConfirmed", "outcomeKnown", "outputTail", "exitCode"} {
				want, expected := tc.want[field]
				if got, present := out[field]; present != expected || got != want {
					t.Errorf("MCP %s receipt field %s = %v (present=%t), want %v (present=%t)", tc.meaning, field, got, present, want, expected)
				}
			}
		}
		f.a.hub.removeDaemon(adminFixtureMachine, f.daemon)
		// C2-1 发起时离线回错误码。
		if out, err := f.request(c, "mcp-offline"); err == nil || err.Error() != "machine_offline" {
			t.Fatalf("MCP request with offline daemon: %v (%v)", out, err)
		}
	})
}
