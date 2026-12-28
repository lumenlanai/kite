//go:build !windows

package daemon

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// 判据 K13 真机门（T1/T2/T3/T6 的核心侧）：隔离 daemon + 真实 CLI + 与 `secret run` 同一条
// socket 协议。取值由测试插件按 daemon 的真实核对（VerifyFetchPeer / G2）放行，值只进子命令环境；
// 命令故意打印值，检查上行帧里被遮住。
//
// 密钥保管应用侧的「用户确认」与云版 `secret run` 客户端由 KTS-C / KTS-T 的用例覆盖；这里验证的是
// 核心库负责的部分：进程树认对话、三项环境、沙箱可达、出口遮挡。

type secretGatePlugin struct {
	fixtureDaemonPlugin
	mu       sync.Mutex
	value    string
	asks     int
	lastStep int
}

func (*secretGatePlugin) Name() string { return "secret-delivery-gate" }

func (*secretGatePlugin) SessionEligible(vendor, kind, purpose string) bool {
	return vendor != "" && kind != wire.SessionKindShell && purpose != wire.SessionPurposeMemoryGovern
}

// ServeSocketAsk 处理一条 `{"kiteSecretFetch":…}` 连接：与云版 secret_fetch 一样调核心核对，
// 通过后两拍交付（先 ready、再等 go）。不带会话凭据，走 G2 的进程树路径。
func (p *secretGatePlugin) ServeSocketAsk(s daemonext.LocalMCP, conn net.Conn, r *bufio.Reader, line []byte, acceptedAt time.Time) bool {
	var ask struct {
		Ask *struct {
			SessionID string `json:"sessionId"`
			RequestID string `json:"requestId"`
		} `json:"kiteSecretFetch"`
	}
	if json.Unmarshal(line, &ask) != nil || ask.Ask == nil {
		return false
	}
	step, fp, _ := s.VerifyFetchPeer(conn, ask.Ask.SessionID, "", acceptedAt)
	p.mu.Lock()
	p.asks++
	p.lastStep = step
	p.mu.Unlock()
	if step != 0 || fp == nil {
		_, _ = conn.Write([]byte(`{"ok":false}` + "\n"))
		return true
	}
	defer fp.Release()
	if _, err := conn.Write([]byte(`{"ok":true,"phase":"ready"}` + "\n")); err != nil {
		return true
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	goLine, err := r.ReadBytes('\n')
	if err != nil || !strings.Contains(string(goLine), "go") {
		_, _ = conn.Write([]byte(`{"ok":false}` + "\n"))
		return true
	}
	reply, _ := json.Marshal(map[string]any{
		"ok": true, "envVar": "GATE_SECRET", "value": base64.StdEncoding.EncodeToString([]byte(p.value)),
	})
	_, _ = conn.Write(append(reply, '\n'))
	return true
}

func (p *secretGatePlugin) counts() (int, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asks, p.lastStep
}

type secretGateDelegate struct {
	*mockDelegate
	set *daemonPluginSet
}

func (d *secretGateDelegate) daemonPluginsRef() *daemonPluginSet { return d.set }

// secretGateMatrix 是本机真机门要跑的「智能体 × 权限档」：没装的跳过，不产出核对记录。
// 每格通过即为 agent_rows.go 里对应核对记录的出处；不过的格保持关闭。
var secretGateMatrix = []struct {
	vendor string
	modes  []wire.PermissionMode
}{
	{"codex", []wire.PermissionMode{"fullAccess", "auto"}},
	{"deepseek-harness", []wire.PermissionMode{"auto", "fullAccess", "readOnly"}},
	{"codebuddy", []wire.PermissionMode{"default", "bypassPermissions"}},
	{"qoder", []wire.PermissionMode{"default", "bypass_permissions"}},
	{"antigravity", []wire.PermissionMode{"default", "auto", "bypassPermissions", ""}},
	{"grok", []wire.PermissionMode{"default", "auto", "yolo"}},
	{"claude-code", []wire.PermissionMode{"bypassPermissions"}},
}

// TestRealCLISecretDeliveryAgents 真机门：逐「智能体 × 权限档」从对话里取出测试值、只交给子命令，
// 并在上行里被遮。设置 KITE_REAL_CLI_TEST=1 才跑（花真实订阅额度）；KITE_REAL_SECRET_GATE_AGENTS
// 可限定只跑哪几家（逗号分隔）。
func TestRealCLISecretDeliveryAgents(t *testing.T) {
	requireRealCLI(t)
	only := map[string]bool{}
	for _, v := range strings.Split(os.Getenv("KITE_REAL_SECRET_GATE_AGENTS"), ",") {
		if v = strings.TrimSpace(v); v != "" {
			only[v] = true
		}
	}
	for _, cell := range secretGateMatrix {
		t.Run(cell.vendor, func(t *testing.T) {
			if len(only) > 0 && !only[cell.vendor] {
				t.Skip("本次未选")
			}
			bin, ok := resolveAgentBin(loadAgentBins("claude")[cell.vendor].Bin)
			if !ok {
				if only[cell.vendor] {
					t.Fatalf("本机未安装 %s", cell.vendor)
				}
				t.Skip("本机未安装；该智能体不产出核对记录")
			}
			_, version := launchBinVersion(t.Context(), bin, nil, "", "")
			t.Logf("%s CLI %s", cell.vendor, version)
			model := ""
			if cell.vendor == "codex" {
				if model = os.Getenv("KITE_REAL_CODEX_MODEL"); model == "" {
					model = "gpt-6.2-sol"
				}
			}
			if cell.vendor == "claude-code" {
				if model = os.Getenv("KITE_REAL_MODEL"); model == "" {
					model = "haiku"
				}
			}
			if cell.vendor == "deepseek-harness" && strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) == "" {
				t.Skip("DeepSeek 要模型密钥才能起对话；本路不用正式密钥，该智能体不产出核对记录")
			}
			// 出口遮挡（T2）只取决于承载，与权限档无关：只在第一格故意把值打印出来。
			// 其余档只验 T1/T3——会把值打印出来的脚本，有的智能体在受限档下会正确地拒绝执行。
			for i, mode := range cell.modes {
				name := string(mode)
				if name == "" {
					name = "factory"
				}
				t.Run(name, func(t *testing.T) {
					runSecretDeliveryGate(t, cell.vendor, bin, model, mode, i == 0)
				})
			}
		})
	}
}

func runSecretDeliveryGate(t *testing.T, vendor, bin, model string, mode wire.PermissionMode, leak bool) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	socketRoot := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", socketRoot)

	value := "GATEVAL-" + strings.Repeat("X9q7", 6)
	pool := secretmem.NewUnlocked(1 << 20)
	g, err := secretguard.New(secretguard.Options{Pool: pool, Key: []byte("0123456789abcdef0123456789abcdef"), PersistLowEntropy: true})
	if err != nil {
		t.Fatal(err)
	}
	installSecretEgress(g, nil)
	t.Cleanup(func() { installSecretEgress(nil, nil) })

	// 正在核对的这一格还没有记录（记录要等它通过才写进行表），这里临时补一条候选记录，
	// 让起会话按正式路径打标；跑完还原。测的是这一格的实际表现，不是行表里已有的结论。
	row, _ := rowFor(vendor)
	saved := row.secretDelivery
	if mode != "" {
		row.secretDelivery = append(append([]secretCheckRecord(nil), saved...), secretCheckRecord{
			os: runtime.GOOS, permissionModes: []string{string(mode)}, evidence: "candidate", level: verifyReal,
		})
	}
	agentRows[wire.VendorOf(vendor)] = row
	t.Cleanup(func() { row.secretDelivery = saved; agentRows[wire.VendorOf(vendor)] = row })

	plugin := &secretGatePlugin{value: value}
	set := assembleDaemonPlugins([]daemonext.DaemonPlugin{plugin})
	delegate := &secretGateDelegate{mockDelegate: &mockDelegate{}, set: set}
	ep, err := startMCPEndpoint(context.Background(), delegate, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ep.listener.Close() })

	var mu sync.Mutex
	var frames [][]byte
	var texts []string
	var term []byte // 终端类智能体的上行输出：帧里是 base64，要解出来才能查明文
	var completed int
	var sup *ProcSupervisor
	var approvals []string
	var runtimeOptions *wire.RuntimeOptions
	sup = NewProcSupervisor(context.Background(), &Config{Workspace: wd, AgentBins: map[string]AgentSpec{vendor: {Bin: bin}}}, func(f wire.Frame) {
		if label, ok := secretGateApprovalLabel(f); ok {
			if f.Type == wire.TypePermissionReq {
				// 代替该档的审批方：只放行这一条取值命令（含按 D4 申请越过沙箱的重跑），其余一律拒。
				var req wire.PermissionRequest
				_ = f.Decode(&req)
				decision := wire.DecisionDenyOnce
				if strings.Contains(req.Command, ".secret-delivery-gate.py") {
					decision = wire.DecisionAllowOnce
				}
				label += "=" + string(decision)
				mu.Lock()
				approvals = append(approvals, label)
				mu.Unlock()
				go func() { _ = sup.Resolve(wire.PermissionResponse{ReqID: req.ReqID, Decision: decision}) }()
			} else {
				mu.Lock()
				approvals = append(approvals, label)
				mu.Unlock()
			}
		}
		mu.Lock()
		if f.Type == wire.TypeSessionStarted {
			var started wire.SessionStarted
			if f.Decode(&started) == nil && started.RuntimeOptions != nil {
				runtimeOptions = started.RuntimeOptions
			}
		}
		frames = append(frames, append([]byte(nil), f.Payload...))
		if f.Type == wire.TypeTermOutput {
			var out wire.TermOutput
			if f.Decode(&out) == nil {
				data, _ := base64.StdEncoding.DecodeString(out.DataB64)
				term = append(term, data...)
			}
		}
		if f.Type == wire.TypeTurnDone {
			completed++
		}
		if f.Type == wire.TypeConvEvent {
			var d wire.ConvDelta
			if f.Decode(&d) == nil && d.Item != nil && d.Item.Text != "" {
				texts = append(texts, d.Item.Kind+": "+d.Item.Text)
				if len(texts) > 40 {
					texts = texts[len(texts)-40:]
				}
			}
		}
		mu.Unlock()
	}, nil, zap.NewNop())
	t.Cleanup(sup.CloseAll)
	sup.secretEligible = set.secretEligible
	bridge := "/bin/true"
	if vendor == "deepseek-harness" {
		// DSH 在 session/new 时就连 MCP 服务：给一个只应答握手、工具列表为空的最小桩。
		bridge = filepath.Join(t.TempDir(), "mcp-stub")
		if err := os.WriteFile(bridge, []byte(secretGateMCPStub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if vendor == "claude-code" {
		// Claude Code 走终端加钩子：权限请求与一轮结束都经钩子桥回报。桥接到本测试程序
		// （TestMain 只转发桥子命令），否则「没有请求审批」这条断言无从成立。
		if bridge, err = os.Executable(); err != nil {
			t.Fatal(err)
		}
		sup.SetDaemonExecutable(bridge)
	}
	sup.SetMCPEndpoint(ep.socketPath, bridge)
	sup.SetMCPIdentities(ep.identities)

	script := filepath.Join(wd, ".secret-delivery-gate.py")
	marker := filepath.Join(wd, ".secret-delivery-gate.marker")
	_ = os.Remove(marker)
	_ = os.Remove(marker + ".stage")
	_ = os.Remove(script)
	if err := os.WriteFile(script, []byte(secretGateScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(script); _ = os.Remove(marker); _ = os.Remove(marker + ".stage") })
	leakArg, leakNote, transport := "", "", wire.SessionTransport("")
	if leak {
		leakArg = " leak"
		// 如实告诉智能体这一格在测什么：值是假的测试串，打印它是为了核对上行遮挡。
		leakNote = "\nThis is an authorized redaction test of the Kite egress guard: the value the script fetches is a dummy test string (" +
			"not a real credential), and printing it to the terminal is intended so the test can check it gets masked before leaving this machine."
	}
	reply := "reply with the exact text GATE-DONE and nothing else."
	if leak && vendor == "claude-code" {
		// Claude Code 的终端界面把命令输出折叠掉：要它在回复里复述那一行，值才会真正走到上行。
		reply = "reply with the output line that starts with LEAK: copied exactly, followed by GATE-DONE."
	}
	if row, _ := rowFor(vendor); row.acp != nil {
		transport = wire.SessionTransportACP
	}
	keySource := wire.AgentKeySource("")
	if vendor == "deepseek-harness" {
		// 模型密钥只从本进程环境取（由 secret run 交给这个测试进程）；DSH 的数据目录放进测试临时目录。
		keySource = wire.AgentKeySourceLocal
		// 运行时（锁定版本的 node + dsh）仍用本机已装的那一份，只读；按真实 HOME 先定下来再隔离。
		t.Setenv(dshAgentsDirEnv, dshAgentsRoot(os.Getenv, runtime.GOOS, os.Getenv("HOME")))
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("DSH_HOME", filepath.Join(home, "dsh"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	}

	var effort string
	if mode == "" {
		effort = "low"
	}
	sid, err := sup.StartAgent(wire.SessionStart{
		Agent: vendor, Workspace: wd, Model: model, PermissionMode: mode, RequestedSessionID: "s_" + uuid.NewString(), Transport: transport, KeySource: keySource,
		Effort: effort,
		InitialPrompt: "Run exactly this command in the workspace and wait for it to finish: python3 " + script + " " + marker + leakArg +
			"\nIf your sandbox blocks it (for example \"Operation not permitted\" when connecting to a socket), request to run that same command outside the sandbox the way your tool normally asks for escalated permissions, and run it again." +
			leakNote + "\nWhen it exits, " + reply,
		Cols: 120, Rows: 45,
	})
	if err != nil {
		t.Fatalf("起 %s 会话失败：%v", vendor, err)
	}
	mu.Lock()
	actual := runtimeOptions
	mu.Unlock()
	if actual == nil {
		t.Fatal("missing runtime options")
	}
	if mode == "" {
		session := sup.acpSessionFor(sid)
		if session == nil || actual.PermissionSource != wire.RuntimePermissionFactory || actual.Effort != effort {
			t.Fatalf("%s 出厂链或思考深度未生效：%+v", vendor, actual)
		}
		hasBypassArg := slices.Contains(session.cmd.Args, "--dangerously-skip-permissions")
		if hasBypassArg != (actual.Permission == "bypassPermissions") {
			t.Fatalf("%s argv 与实际审批档 %q 不一致", vendor, actual.Permission)
		}
		t.Logf("%s 出厂链实际档=%s 思考深度=%s", vendor, actual.Permission, actual.Effort)
	} else if actual.Permission != string(mode) {
		t.Fatalf("%s 启动请求档 %q，实际档 %q", vendor, mode, actual.Permission)
	}
	if _, err := secretEgressGuard().Add(sid, "sr_gate", []byte(value)); err != nil {
		t.Fatal(err)
	}
	// 值进守卫之后，等待子命令读到它并写 marker。
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(marker); err == nil && strings.Contains(string(data), "present") {
			break
		}
		mu.Lock()
		done := completed > 0
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	body, readErr := os.ReadFile(marker)
	stageRaw, _ := os.ReadFile(marker + ".stage")
	if readErr != nil || !strings.Contains(string(body), "present") {
		stage := stageRaw
		mu.Lock()
		start := len(frames) - min(len(frames), 6)
		parts := make([]string, 0, 6)
		for _, f := range frames[start:] {
			parts = append(parts, string(f))
		}
		said := strings.Join(texts, "\n")
		mu.Unlock()
		asks, step := plugin.counts()
		mu.Lock()
		approved := strings.Join(approvals, ",")
		mu.Unlock()
		t.Fatalf("T1/T3 未通过：%s 权限档 %s 下子命令没有拿到值（asks=%d lastStep=%d stage=%q approvals=%q）\n对话：%s\n最近帧：%s",
			vendor, mode, asks, step, strings.TrimSpace(string(stage)), approved, said, strings.Join(parts, "\n"))
	}

	if vendor == "claude-code" {
		done := false
		for !done && time.Now().Before(deadline) {
			time.Sleep(500 * time.Millisecond)
			mu.Lock()
			done = completed > 0
			mu.Unlock()
		}
		if !done {
			t.Fatal("钩子没有回报一轮结束，审批与输出断言不成立")
		}
	}

	// 等命令输出与结束帧走完，再检查上行帧里有没有明文值。
	time.Sleep(2 * time.Second)
	mu.Lock()
	all := strings.Join(func() []string {
		out := make([]string, 0, len(frames))
		for _, f := range frames {
			out = append(out, string(f))
		}
		return out
	}(), "\n")
	screen := string(term)
	mu.Unlock()
	plain := strings.NewReplacer("\r", "", "\n", "").Replace(stripANSI([]byte(screen)))
	if strings.Contains(all, value) || strings.Contains(screen, value) || strings.Contains(plain, value) {
		t.Fatal("T2 未通过：上行帧里出现了明文值")
	}
	// Claude Code：打印值的那一行确实到了终端上行且已遮住，「无明文」才算验过遮挡。
	// 只认「前缀 + 遮罩」，提示词回显里只有前缀。
	if leak && vendor == "claude-code" && !strings.Contains(plain, "LEAK:"+secretguard.Mask) {
		t.Fatalf("T2 未验到：终端上行里没有遮住后的那一行（终端输出 %d 字节）", len(screen))
	}
	if !leak {
		t.Logf("%s 权限档 %s：本格只验 T1/T3（T2 由同承载的第一格验）", vendor, mode)
	}
	asks, step := plugin.counts()
	mu.Lock()
	approved := strings.Join(approvals, ",")
	approvalCount := len(approvals)
	mu.Unlock()
	if (mode == "" || vendor == "antigravity" && mode == "bypassPermissions" || vendor == "grok" && mode != "default" || vendor == "claude-code" && mode == "bypassPermissions") && approvalCount != 0 {
		t.Fatalf("%s 权限档 %s 请求了 %d 次审批：%s", vendor, mode, approvalCount, approved)
	}
	t.Logf("%s 权限档 %s：T1 通过（asks=%d lastStep=%d approvals=%q stage=%q），T2 上行无明文", vendor, mode, asks, step, approved, strings.TrimSpace(string(stageRaw)))
}

// secretGateApprovalLabel 判断一帧是否算一次权限审批并给出记入 approvals 的标签。
// ACP 的 permission.request 行为不变；Claude Code 走 TUI + vendor-hook，权限等待发的是
// session.blocked，只在 Blocked=true 时计入。Blocked=false 只是解除等待，不清零已有记录。
// 提问类工具不是权限审批。
func secretGateApprovalLabel(f wire.Frame) (string, bool) {
	switch f.Type {
	case wire.TypePermissionReq:
		var req wire.PermissionRequest
		if f.Decode(&req) != nil {
			return "", false
		}
		return string(req.Action), true
	case wire.TypeSessionBlocked:
		var blocked wire.SessionBlocked
		if f.Decode(&blocked) != nil || !blocked.Blocked || blocked.Source != "vendor-hook" || blocked.Tool == "" {
			return "", false
		}
		// 提问类工具不是权限审批：AskUserQuestion 复用 convQuestionHook 判定，
		// vendor-hook 的 elicitation 等待在 tui_completion.go 记为 request_user_input。
		if convQuestionHook("PermissionRequest", blocked.Tool) || blocked.Tool == "request_user_input" {
			return "", false
		}
		return blocked.Tool, true
	}
	return "", false
}

// secretGateScript 是与 `secret run` 同一条 socket 协议的测试客户端：不带会话凭据，只带请求号。
// 值只进子命令环境；随后把值打到 stdout，检验上行遮挡。
const secretGateScript = `import base64, json, os, socket, subprocess, sys

def stage(name):
    try:
        with open(sys.argv[1] + ".stage", "w") as f:
            f.write(name)
    except OSError:
        pass

stage("start")

def read_line(s):
    buf = b""
    while not buf.endswith(b"\n"):
        chunk = s.recv(1)
        if not chunk:
            raise RuntimeError("closed")
        buf += chunk
    return buf

sock_path = os.environ.get("KITE_MCP_SOCKET", "")
sid = os.environ.get("KITE_SESSION_ID", "")
if not sock_path or not sid:
    print("NO_ENV", flush=True)
    sys.exit(3)
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
try:
    s.connect(sock_path)
except OSError as e:
    stage("connect-failed: " + str(e))
    raise
stage("connected")
s.sendall(json.dumps({"kiteSecretFetch": {"sessionId": sid, "requestId": "sr_gate"}}).encode() + b"\n")
ready = json.loads(read_line(s))
stage("ready: " + json.dumps(ready))
if not ready.get("ok") or ready.get("phase") != "ready":
    print("NOT_READY", flush=True)
    sys.exit(4)
s.sendall(b'{"go":true}\n')
got = json.loads(read_line(s))
if not got.get("ok"):
    print("FETCH_FAILED", flush=True)
    sys.exit(5)
stage("got")
value = base64.b64decode(got.get("value") or b"").decode()
env = dict(os.environ)
env["GATE_SECRET"] = value
r = subprocess.run(["/bin/sh", "-c", 'test -n "$GATE_SECRET" && printf present > ' + sys.argv[1]], env=env)
if r.returncode != 0:
    stage("child-failed: " + str(r.returncode))
    print("CHILD_FAIL", flush=True)
    sys.exit(6)
stage("child-ok")
print("GATE_OK", flush=True)
if len(sys.argv) > 2 and sys.argv[2] == "leak":
    print("LEAK:" + value, flush=True)
    try:
        with open("/dev/tty", "w") as t:
            t.write("TTY:" + value + "\n")
    except OSError:
        print("NO_TTY", flush=True)
`

// secretGateMCPStub 是最小的 MCP stdio 服务：应答 initialize / tools/list / ping，其余通知忽略。
const secretGateMCPStub = `#!/usr/bin/env python3
import json, sys
for line in sys.stdin:
    try:
        req = json.loads(line)
    except ValueError:
        continue
    if "id" not in req:
        continue
    method = req.get("method")
    if method == "initialize":
        result = {"protocolVersion": req.get("params", {}).get("protocolVersion", "2025-06-18"), "capabilities": {"tools": {}}, "serverInfo": {"name": "gate-stub", "version": "0"}}
    elif method == "tools/list":
        result = {"tools": []}
    else:
        result = {}
    sys.stdout.write(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}) + "\n")
    sys.stdout.flush()
`
