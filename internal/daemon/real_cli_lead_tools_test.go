package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

// leadToolsProbeMarker 是桩发起方回给 check_workspace 的一个**不可能被猜出来**的串。
// 它出现在 CLI 的最终输出里，才说明这条链真的走通了：CLI 拉起了桥、桥连上了端点、
// 端点把调用转给了发起方、结果又回到了模型手里。模型编不出这个串。
const leadToolsProbeMarker = "kite-lead-tools-7f3a91"

// 真机门 · 领队的工具面。
//
// 🔴 这一条是本版新能力**唯一**证明得了的地方。单测能证明 argv 拼得对、工具清单筛得对，
// 但证明不了那家 CLI 真的会去把 server 拉起来、真的会在它那一档放行策略下调用工具——
// 而这恰恰是最容易错的一环：2026-08-23 本机核实发现，claude 的只读档（`--permission-mode plan`）
// 装得上 server、列得出工具，**调用时被 harness 一律拒**（Cannot call mcp__… while in plan mode）。
// argv 全对、清单全对、一调就死。
//
// 它跑的是与生产**逐字一致**的拼法：同一套 headlessPermissionArgs / headlessToolArgs /
// remoteAgentArgv，桥是真的 `kite-daemon mcp-stdio`，端点是真的 MCP server，
// 只有最后一跳（daemon→relay）换成桩——那一跳有它自己的单测。
//
// 默认跳过：要花真实订阅额度，也要求本机装了并登录了对应 CLI。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLILeadTools -v
func TestRealCLILeadToolsAreCallable(t *testing.T) {
	requireRealCLI(t)
	if runtime.GOOS == "windows" {
		t.Skip("桥走 unix socket")
	}
	isolateMCPSocketDir(t)

	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("PATH 无 go，跳过")
	}
	daemonBin := filepath.Join(t.TempDir(), "kite-daemon-leadtools")
	// 🔴 -buildvcs=false 少不得：在 git worktree 里 go 的 VCS 探测会
	// 报 exit 128，编译失败 → 这条真机用例**静默 t.Skip**。2026-09-03 实撞：
	// 它恰恰是唯一能证明「CLI 真的把 kite MCP server 拉起来、真的调得到工具」
	// 的那一条，而本版改的正是 MCP 下发给 CLI 的那段指引。一个因为环境问题被跳过
	// 的门，与一个不存在的门没有区别。测试用的临时二进制不需要 VCS 戳。
	build := exec.Command(goBin, "build", "-buildvcs=false", "-o", daemonBin, ".")
	build.Env = os.Environ()
	if out, buildErr := build.CombinedOutput(); buildErr != nil {
		t.Fatalf("编译 daemon 失败：%v\n%s", buildErr, out)
	}

	for _, target := range realCLITargets() {
		if !wire.HeadlessToolsSupported(target.vendor) {
			continue // 没有已核实注入写法的家：按设计它就没有工具面，没什么可验的。
		}
		t.Run(target.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			runRealCLILeadTools(t, target.vendor, resolved, daemonBin)
		})
	}
}

func runRealCLILeadTools(t *testing.T, vendor, bin, daemonBin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	del := &mockDelegate{
		listResp: wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{
			{MachineID: "PC-LEAD-PROBE", Online: true, Agents: []string{"codex"}},
		}},
		actionResp: wire.ActionToolResponse{
			Status: wire.ActionToolStatusOK,
			Data: []byte(`{"machineId":"PC-LEAD-PROBE","path":"/lab/probe",` +
				`"exists":true,"canonicalPath":"` + leadToolsProbeMarker + `"}`),
		},
	}
	endpoint, err := startMCPEndpoint(ctx, del, nil)
	if err != nil {
		t.Fatalf("起 MCP 端点失败：%v", err)
	}

	// Use the production call path so identity profile, process-tree binding and bridge
	// parameters cannot drift apart. The old probe issued a full-session identity but
	// advertised lead in hello; verifyHello correctly rejected that mismatch.
	core, logs := observer.New(zapcore.DebugLevel)
	cfg := &Config{Workspace: t.TempDir(), AgentBins: map[string]AgentSpec{vendor: {Bin: bin}}}
	sup := NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, zap.New(core))
	sup.SetMCPEndpoint(endpoint.socketPath, daemonBin)
	sup.SetMCPIdentities(endpoint.identities)
	link := &RelayLink{ctx: ctx, cfg: cfg, sup: sup, log: zap.New(core)}
	started := time.Now()
	resp := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
		ReqID: "lead_probe", Agent: vendor, ToolProfile: wire.ToolProfileLead,
		PermissionMode: wire.PermissionMode(headlessPermissionLead),
		Prompt: "调用 kite_check_workspace 工具，machineId 填 PC-LEAD-PROBE，path 填 /lab/probe。" +
			"把它返回的 canonicalPath 字段原样输出，只输出那一个值，不要加任何解释。",
	})
	t.Logf("%s production call took %s, status=%s", vendor, time.Since(started).Round(time.Second), resp.Status)
	if resp.Status != wire.RemoteStatusOK || !strings.Contains(resp.Result, leadToolsProbeMarker) {
		t.Fatalf("%s could not invoke its tool: status=%s error=%s result=%q logs=%v",
			vendor, resp.Status, resp.Error, resp.Result, logs.All())
	}
	if del.actionCalls == 0 {
		t.Fatalf("🔴 输出里有标记但发起方没收到调用，这条链不成立")
	}
	if del.gotActionMethod != memoryMethodCheckWorkspace {
		t.Fatalf("转到发起方的方法不对：%q", del.gotActionMethod)
	}
	// 🔴 桥绑的是这一次调用，不是会话：一次性调用没有会话。
	if del.gotSessionID != "lead_probe" {
		t.Fatalf("调用归属没带到发起方：%q", del.gotSessionID)
	}
}
