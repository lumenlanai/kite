package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// startRealOpenCode 按生产路径起一个装了插件桥的 OpenCode 2.x 对话（KZ2 v3 裁定 7：真实 RelayLink + MCP 端点，
// 守护进程用执行器预编译的 KITE_PREBUILT_DAEMON），等到桥的问候帧被收下（W3 / W8）再返回。缺前提一律失败，不跳过。
func startRealOpenCode(t *testing.T, ctx context.Context, start wire.SessionStart) (*ProcSupervisor, *ptySession, string) {
	t.Helper()
	bin, ok := resolveAgentBin("opencode")
	exe := strings.TrimSpace(os.Getenv("KITE_PREBUILT_DAEMON"))
	if !ok || !filepath.IsAbs(exe) {
		t.Fatalf("需要 OpenCode 2.x（%v）与 KITE_PREBUILT_DAEMON 绝对路径（%q）", ok, exe)
	}
	useRealOpencodeProbe(t)
	if features, _ := opencodeFeaturesForBin(ctx, bin); !features.usesStandalone() {
		t.Fatal("OpenCode 2.x standalone is required")
	}
	isolateMCPSocketDir(t)
	if start.Workspace == "" {
		start.Workspace = t.TempDir()
	}
	start.Agent, start.Cols, start.Rows = "opencode", 140, 45
	cfg := &Config{Workspace: start.Workspace, AgentBins: map[string]AgentSpec{"opencode": {Bin: bin}}}
	sup := NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, zap.NewNop())
	sup.daemonBin, sup.state = exe, &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	endpoint, err := startMCPEndpoint(ctx, &RelayLink{ctx: ctx, cfg: cfg, sup: sup, log: zap.NewNop(), remote: newRemoteInitiator()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sup.SetMCPEndpoint(endpoint.socketPath, exe)
	sup.SetMCPIdentities(endpoint.identities)
	sid, err := sup.StartAgent(start)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("native PTY missing")
	}
	t.Cleanup(func() { _ = ps.ForceKill() })
	for end := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if ready, _ := openCodeInputState(ps); ready {
			return sup, ps, sid
		}
		if time.Now().After(end) {
			r, _, _, _ := ps.Snapshot()
			t.Fatalf("插件桥 90 s 内没连上；屏幕：%q", stripANSI(r))
		}
	}
}

// realOpenCodeOptions 读这个对话此刻的运行选项快照。
func realOpenCodeOptions(sup *ProcSupervisor, sid string) wire.RuntimeOptions {
	sup.runtimeOptionsMu.Lock()
	defer sup.runtimeOptionsMu.Unlock()
	if st := sup.runtimeOptions[sid]; st != nil {
		return st.options
	}
	return wire.RuntimeOptions{}
}
