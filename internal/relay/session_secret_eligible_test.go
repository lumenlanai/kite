package relay

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 判据 K13：daemon 在 hello 里声明 secret.eligible.v1、在 session.started 里逐会话报可交付位，
// relay 经真实 WS 入口收下后，宿主接口（云版放行读的就是这两处）如实给出：
// 新 daemon 说可以 / 说不可以分得清，旧 daemon 不声明能力位时一律回 false。
// 服务端重启后，这些结论与权限档靠电脑重连的 hello 补回。
func TestSessionSecretEligibleProjection(t *testing.T) {
	db, closeDB := openTestMySQL(t, requireMySQLDSN(t))
	defer closeDB()
	newRelay := func() *App {
		return NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Repo: NewMysqlSessionRepo(db)})
	}
	a := newRelay()
	web, sessions := hostWeb{a}, hostSessions{a}

	const legacy = "m_legacy"
	seedOwnedMachine(a, "userA", legacy, "")
	if web.DaemonSupportsSecretEligible(legacy) {
		t.Fatal("旧 daemon 没声明能力位，却被当成会按会话上报")
	}

	const machine = "m_eligible"
	connect := func(app *App, states ...wire.SessionLiveState) *websocket.Conn {
		t.Helper()
		conn := openDaemonWS(t, app, machine)
		hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{
			MachineID: machine, Hostname: "test", Version: "v0.1.0",
			Caps:               []string{wire.CapSecretEligible, wire.CapSessionResumeModeV1},
			Agents:             []wire.AgentInfo{{Name: "claude", Installed: true, RunIDEcho: true, Caps: &wire.AgentCaps{Resume: true, SecretModes: []string{"auto"}}}},
			HasRunningSessions: true, RunningSessions: []string{"s_yes", "s_no"},
			SessionStates: states,
		})
		writeDaemonFrame(t, conn, hello)
		startDaemonFrameLog(conn)
		return conn
	}
	started := func(conn *websocket.Conn, runID, id string, eligible bool, reason, mode string) {
		t.Helper()
		frame, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{
			SessionID: id, RunID: runID, MachineID: machine, Agent: "claude", Vendor: "claude-code", TUI: true, StartedBy: "userA",
			SecretEligible: eligible, SecretReason: reason, PermissionMode: mode,
		})
		writeDaemonFrame(t, conn, frame)
	}
	expect := func(app *App, id string, eligible bool, reason, mode, when string) {
		t.Helper()
		var got string
		ok := func() bool {
			s, found := hostSessions{app}.GetSession(id)
			got = fmt.Sprintf("found=%v eligible=%v reason=%q mode=%q", found, s.SecretEligible, s.SecretReason, s.PermissionMode)
			return found && s.SecretEligible == eligible && s.SecretReason == reason && s.PermissionMode == mode
		}
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s %s: %s", when, id, got)
			}
		}
	}

	conn := connect(a)
	waitFor(t, func() bool { return web.DaemonSupportsSecretEligible(machine) }, "hello 后能力位未生效")
	started(conn, "", "s_yes", true, "", "bypassPermissions")
	started(conn, "", "s_no", false, "permission_mode", "plan")
	expect(a, "s_yes", true, "", "bypassPermissions", "启动")
	expect(a, "s_no", false, "permission_mode", "plan", "启动")
	if _, ok := sessions.GetSession("s_yes"); !ok {
		t.Fatal("s_yes 未落进会话快照")
	}

	// SyncState 用来确认这次 hello 已应用完。
	synced := func(app *App, id string) {
		t.Helper()
		waitFor(t, func() bool { s, _ := app.sessions.Get(id); return s.SyncState == wire.SyncStatePaused }, "hello 状态未应用")
	}
	silent := func(id string) wire.SessionLiveState {
		return wire.SessionLiveState{SessionID: id, SyncState: wire.SyncStatePaused, SyncObservedAtMs: time.Now().UnixMilli()}
	}
	// 重启后遇到不补报的旧电脑：保持不可以。
	old := newRelay()
	if err := old.sessions.Hydrate(); err != nil {
		t.Fatal(err)
	}
	connect(old, silent("s_no"))
	synced(old, "s_no")
	expect(old, "s_no", false, "", "", "旧电脑不补报")

	restarted := newRelay()
	if err := restarted.sessions.Hydrate(); err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	connect(restarted,
		wire.SessionLiveState{SessionID: "s_yes", SecretEligible: &yes, PermissionMode: "bypassPermissions"},
		wire.SessionLiveState{SessionID: "s_no", SecretEligible: &no, SecretReason: "permission_mode", PermissionMode: "plan"})
	expect(restarted, "s_yes", true, "", "bypassPermissions", "重启后重连")
	expect(restarted, "s_no", false, "permission_mode", "plan", "重启后重连")
	if err := restarted.switchSessionPermission(context.Background(), "userA", "s_yes", "auto"); err != nil {
		t.Fatalf("重启后换权限被拒: %v", err)
	}

	older := restarted.hub.currentDaemon(machine)
	// 没报的重连保持现值，不拿默认值覆盖。
	next := connect(restarted, silent("s_no"))
	synced(restarted, "s_no")
	expect(restarted, "s_no", false, "permission_mode", "plan", "没报")

	// 更新的启动信息生效后，被顶掉的旧连接的 hello 状态不再应用。
	current, _ := restarted.sessions.Get("s_no")
	if current.PhaseLegacy {
		current.RunID = "" // 旧式生命周期的帧不带 runId
	}
	started(next, current.RunID, "s_no", true, "", "auto")
	expect(restarted, "s_no", true, "", "auto", "更新的启动")
	stale := []wire.SessionLiveState{{SessionID: "s_no", SecretEligible: &no, SecretReason: "permission_mode", PermissionMode: "plan"}}
	restarted.applyHelloSessionStatesFrom(machine, older, stale)
	expect(restarted, "s_no", true, "", "auto", "旧连接")

	// 别的电脑、已结束的对话不改；明确「不可以」要改成不可以。
	restarted.applyHelloSessionStates("m_other", stale)
	expect(restarted, "s_no", true, "", "auto", "别的电脑")
	restarted.applyHelloSessionStates(machine, stale)
	expect(restarted, "s_no", false, "permission_mode", "plan", "明确不可以")
	restarted.sessions.Done("s_no", "completed")
	restarted.applyHelloSessionStates(machine, []wire.SessionLiveState{{SessionID: "s_no", SecretEligible: &yes, PermissionMode: "auto"}})
	expect(restarted, "s_no", false, "permission_mode", "plan", "已结束")
}

func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal(msg)
}
