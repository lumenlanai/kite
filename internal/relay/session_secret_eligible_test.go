package relay

import (
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 判据 K13：daemon 在 hello 里声明 secret.eligible.v1、在 session.started 里逐会话报可交付位，
// relay 经真实 WS 入口收下后，宿主接口（云版放行读的就是这两处）如实给出：
// 新 daemon 说可以 / 说不可以分得清，旧 daemon 不声明能力位时一律回 false。
func TestSessionSecretEligibleProjection(t *testing.T) {
	a := NewApp(&Config{}, zap.NewNop())
	web, sessions := hostWeb{a}, hostSessions{a}

	const legacy = "m_legacy"
	seedOwnedMachine(a, "userA", legacy, "")
	if web.DaemonSupportsSecretEligible(legacy) {
		t.Fatal("旧 daemon 没声明能力位，却被当成会按会话上报")
	}

	const machine = "m_eligible"
	seedOwnedMachine(a, "userA", machine, "")
	conn := openDaemonWS(t, a, machine)
	hello, _ := wire.NewFrame(wire.TypeHello, wire.Hello{
		MachineID: machine, Hostname: "test", Version: "v0.1.0",
		Caps: []string{wire.CapSecretEligible},
	})
	writeDaemonFrame(t, conn, hello)
	startDaemonFrameLog(conn)
	waitFor(t, func() bool { return web.DaemonSupportsSecretEligible(machine) }, "hello 后能力位未生效")

	for _, s := range []wire.SessionStarted{
		{SessionID: "s_yes", MachineID: machine, Agent: "codex", Vendor: "codex", TUI: true, StartedBy: "userA", SecretEligible: true},
		{SessionID: "s_no", MachineID: machine, Agent: "codex", Vendor: "codex", TUI: true, StartedBy: "userA"},
	} {
		frame, _ := wire.NewFrame(wire.TypeSessionStarted, s)
		writeDaemonFrame(t, conn, frame)
	}
	for id, want := range map[string]bool{"s_yes": true, "s_no": false} {
		waitFor(t, func() bool { _, ok := sessions.GetSession(id); return ok }, id+" 未落进会话快照")
		got, _ := sessions.GetSession(id)
		if got.SecretEligible != want {
			t.Fatalf("%s: SecretEligible=%v，期望 %v", id, got.SecretEligible, want)
		}
	}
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
