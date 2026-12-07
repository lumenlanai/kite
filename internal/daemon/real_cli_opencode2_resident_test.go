//go:build !windows

package daemon

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// isolateOpencodeXDG 把 OpenCode 的四个 XDG 目录（数据 / 状态 / 配置 / 缓存）指到临时目录。
// 2.x 把常驻服务的登记（service.json）放在配置目录、会话库放在数据目录：不隔离的话，真机门会在
// 用户真实的目录里起 `serve --service`，可能干扰用户自己的常驻服务，用户本来就有常驻服务时结论也不可信。
//
// 只从原来的状态目录带过去**模型选择**（opencode/model.json）——免费模型要靠它选；
// 用户自己的 MCP、插件、账号一概不带，所以隔离环境里 MCP 只有云鸢注入的那个 kite。
// HOME 和云鸢桥配置也隔离；桥只运行预构建 .test 的 mcp-stdio 入口。
func isolateOpencodeXDG(t *testing.T) {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_XDG") == "host" {
		t.Fatal("OpenCode real gate requires isolated HOME/config/state")
	}
	prevState := os.Getenv("XDG_STATE_HOME")
	if prevState == "" {
		home, _ := os.UserHomeDir()
		prevState = filepath.Join(home, ".local", "state")
	}
	root := t.TempDir()
	hostConf := os.Getenv("KITE_REAL_CLI_HOST_CONF_FILE")
	if hostConf == "" {
		hostConf = defaultConfFile()
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("KITE_REAL_CLI_HOST_CONF_FILE", hostConf)
	t.Setenv("KITE_REAL_CLI_ISOLATED_ROOT", root)
	conf := filepath.Join(root, "kite", "daemon.env")
	if filepath.Clean(conf) == filepath.Clean(hostConf) || !underDir(conf, root) {
		t.Fatal("candidate child configuration must differ from host daemon configuration")
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", conf)
	dirs := map[string]string{}
	for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(root, strings.ToLower(strings.TrimPrefix(k, "XDG_")))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, dir)
		dirs[k] = dir
	}
	if raw, err := os.ReadFile(filepath.Join(prevState, "opencode", "model.json")); err == nil {
		dst := filepath.Join(dirs["XDG_STATE_HOME"], "opencode")
		if mkErr := os.MkdirAll(dst, 0o755); mkErr != nil {
			t.Fatal(mkErr)
		}
		if wErr := os.WriteFile(filepath.Join(dst, "model.json"), raw, 0o644); wErr != nil {
			t.Fatal(wErr)
		}
		t.Logf("XDG 已隔离到 %s（只带过去模型选择 model.json）", root)
	} else {
		t.Logf("XDG 已隔离到 %s（原状态目录里没有 model.json，用 OpenCode 的默认模型）", root)
	}
}

// assertOpencodeLogHealthy：这一段日志里没有插件加载失败、没有 kite MCP 连接失败，且看得到 kite 连接成功。
func assertOpencodeLogHealthy(t *testing.T, log, label string) {
	t.Helper()
	connected, issues := opencodeLogHealth(log)
	for _, issue := range issues {
		t.Errorf("[%s] %s", label, issue)
	}
	if !connected {
		t.Errorf("[%s] OpenCode 日志里没有本次云鸢服务的 mcp connected 记录", label)
	}
}

func opencodeLogHealth(log string) (connected bool, issues []string) {
	for _, line := range strings.Split(log, "\n") {
		kiteServer := false
		for _, field := range strings.Fields(line) {
			if field == "server="+mcpServerName || field == "server=\""+mcpServerName+"\"" {
				kiteServer = true
			}
		}
		switch {
		case strings.Contains(line, `message="configured plugin path must be a directory"`),
			strings.Contains(line, `message="failed to load plugin"`),
			strings.Contains(line, "LoadError"):
			issues = append(issues, "OpenCode 插件加载失败："+trimLogLine(line))
		case strings.Contains(line, `message="mcp transport error"`) && kiteServer:
			issues = append(issues, "云鸢 MCP 连接出错："+trimLogLine(line))
		case strings.Contains(line, "level=ERROR") && kiteServer:
			issues = append(issues, "云鸢 MCP 错误："+trimLogLine(line))
		case strings.Contains(line, `message="mcp connected"`) && kiteServer:
			connected = true
		}
	}
	return connected, issues
}

func trimLogLine(line string) string {
	if len(line) > 260 {
		return line[:260] + "…"
	}
	return line
}

// opencodeLogSince 取日志从 offset 起新增的部分（本用例自己产生的那一段）。
func opencodeLogSince(t *testing.T, offset int64) string {
	t.Helper()
	raw, err := os.ReadFile(opencodeLogPath())
	if err != nil {
		t.Fatalf("读不到 OpenCode 日志 %s：%v", opencodeLogPath(), err)
	}
	if int64(len(raw)) < offset {
		offset = 0 // 日志被轮转：从头看
	}
	return string(raw[offset:])
}

func opencodeLogPath() string {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "opencode", "log", "opencode.log")
}

func opencodeLogSize(t *testing.T) int64 {
	t.Helper()
	info, err := os.Stat(opencodeLogPath())
	if err != nil {
		return 0
	}
	return info.Size()
}

// 真机门 · OpenCode 2.x 的「常驻服务已经在跑」与「接入程序重启后再开会话」（C48 点名的两种情形）。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLI_OpenCode2ResidentService -v
//
// 2.x 的客户端默认连一个后台常驻服务，那份服务只认它启动时的环境：云鸢后注入的 MCP 配置、完成插件、
// 会话密钥它全都看不到。所以这里**自己起一个**带着不同环境的常驻服务（用例自己把四个 XDG 目录指到
// 临时目录，不碰用户真实的数据 / 配置 / 常驻服务；自选端口，只按自己的 PID 收尾），
// 起之前先断言 `service status` 里没有任何服务（证明不是借到了碰巧在跑的进程），再断言它活着，
// 然后用产品代码开会话：
//   - 会话起在 --standalone 的私有服务上，kite 的 MCP 读回必须是 connected，常驻服务全程不受影响；
//   - 接入程序（supervisor + MCP 端点）整个关掉、换一个新 socket 重来，新会话照样 connected；
//   - OpenCode 自己的日志里：没有插件加载失败，没有 kite MCP 连接失败，且有 kite 连接成功那一行。
//
// 真机层的：KITE_REAL_CLI_REVERT=no-standalone 让垫片把 --standalone 摘掉再交给真 opencode——
// 等价于「产品忘了带这个参数」。会话就会连上那份常驻服务，kite 的读回出不来，本用例必须变红。
func TestRealCLI_OpenCode2ResidentService(t *testing.T) {
	requireRealCLI(t)
	rig := newOC2Rig(t)
	if !rig.features.usesStandalone() {
		t.Skipf("opencode %s 是 1.x：没有常驻服务这一说，走 TestRealCLI_OpenCode2 的 1.x 分支", rig.shim.version(t))
	}
	revert := os.Getenv("KITE_REAL_CLI_REVERT") == "no-standalone"
	if revert {
		rig.shim.setMode(t, "stripstandalone")
		t.Log("Removed --standalone from the test shim to verify the expected failure")
	}

	svc := startResidentOpencodeService(t, rig.realBin)
	t.Logf("常驻服务已起：pid=%d %s（环境标记 KITE_RESIDENT_MARK=%s）", svc.pid, svc.url, residentEnvMark)

	logFrom := opencodeLogSize(t)

	// ── 情形一：常驻服务活着时开会话 ──
	first := rig.newStack(t)
	rig.openConnectedSession(t, first, "常驻服务在跑")
	svc.assertAlive(t, "第一个会话开着时")
	assertOpencodeLogHealthy(t, opencodeLogSince(t, logFrom), "常驻服务在跑")

	// ── 情形二：接入程序重启后再开 ──
	oldSocket := first.endpoint.socketPath
	first.stop(t)
	if exists(oldSocket) {
		t.Fatalf("接入程序停掉后旧 socket 还在：%s", oldSocket)
	}
	second := rig.newStack(t)
	if second.endpoint.socketPath == oldSocket {
		t.Fatalf("重启后的端点应当换一个新 socket，仍是 %s", oldSocket)
	}
	t.Logf("接入程序重启：旧 socket %s → 新 socket %s", oldSocket, second.endpoint.socketPath)
	rig.openConnectedSession(t, second, "接入程序重启后")
	svc.assertAlive(t, "重启后的会话开着时")
	assertOpencodeLogHealthy(t, opencodeLogSince(t, logFrom), "接入程序重启后")
	second.stop(t)

	// 会话全部收尾后，常驻服务仍是原来那个进程（我们没有动它，也没有被它吞掉任何东西）。
	svc.assertAlive(t, "全部会话收尾后")
	if left := rig.leftoverSessions(t); len(left) > 0 {
		t.Errorf("收尾后残留 opencode 进程：%v", left)
	}
}

// startResidentOpencodeService 自己起一个 `opencode serve --service`：隔离的 XDG（newOC2Rig 里已指到临时目录）、
// 自选空闲端口、带一个会话里不会有的环境变量；先断言它被客户端侧认得（service status 报出它的地址）。
// 收尾只按自己的 PID（进程组）。
func startResidentOpencodeService(t *testing.T, bin string) *residentService {
	t.Helper()
	// 前提：隔离环境里一个服务都没有。否则后面「它活着」「会话没连到它」的结论借的是别人的进程。
	pre, preErr := exec.Command(bin, "service", "status").CombinedOutput()
	low := strings.ToLower(string(pre))
	if preErr != nil || !strings.Contains(low, "stopped") || strings.Contains(low, "127.0.0.1") || strings.Contains(low, "running") {
		t.Fatalf("起常驻服务之前，隔离环境里应当没有任何服务（service status 应为 stopped），实际：err=%v\n%s", preErr, pre)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	logFile, err := os.Create(filepath.Join(t.TempDir(), "resident-service.out"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "serve", "--service", "--port", strconv.Itoa(port))
	cmd.Env = append(os.Environ(), "KITE_RESIDENT_MARK="+residentEnvMark)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("起常驻服务失败：%v", err)
	}
	svc := &residentService{pid: cmd.Process.Pid, url: "127.0.0.1:" + strconv.Itoa(port), bin: bin, port: port}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-svc.pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-svc.pid, syscall.SIGKILL)
			<-done
		}
		_ = logFile.Close()
	})
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if svc.registered() {
			return svc
		}
	}
	raw, _ := os.ReadFile(logFile.Name())
	t.Fatalf("常驻服务没有被客户端侧认出（service status 里没有 %s）：\n%s", svc.url, raw)
	return nil
}

const residentEnvMark = "resident-old"

type residentService struct {
	pid  int
	url  string
	bin  string
	port int
}

func (s *residentService) assertAlive(t *testing.T, when string) {
	t.Helper()
	if err := syscall.Kill(s.pid, 0); err != nil {
		t.Fatalf("%s：常驻服务（pid %d）已经不在了：%v", when, s.pid, err)
	}
	if !s.registered() {
		t.Fatalf("%s：常驻服务（pid %d）进程在，但客户端侧已经看不到它", when, s.pid)
	}
}

// registered 报告客户端侧（`opencode service status`）能不能看到这个常驻服务。
func (s *residentService) registered() bool {
	out, err := exec.Command(s.bin, "service", "status").CombinedOutput()
	return err == nil && strings.Contains(string(out), s.url)
}

func newOC2Rig(t *testing.T) *oc2Rig {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") == "" {
		t.Skip("真机门：设 KITE_REAL_CLI_TEST=1 才跑")
	}
	realBin, ok := resolveAgentBin("opencode")
	if !ok {
		t.Skip("本机没有 opencode，跳过——不猜它的形态")
	}
	isolateMCPSocketDir(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	isolateOpencodeXDG(t)
	useRealOpencodeProbe(t)

	daemonBin := realCLIDaemonBin(context.Background(), t, tmp)
	shim := newOpencodeSpawnShim(t, realBin)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	features, found := opencodeFeaturesForBin(ctx, shim.bin)
	cancel()
	if !found || features.refused() {
		t.Fatalf("真 opencode 经垫片探测应得到明确结论：%+v found=%v", features, found)
	}
	t.Logf("opencode %s 判定 standalone=%s", shim.version(t), features.Standalone)
	return &oc2Rig{realBin: realBin, daemonBin: daemonBin, shim: shim, features: features,
		baseline: opencodeProcessPIDs(t, realBin), tmp: tmp}
}

type oc2Rig struct {
	realBin, daemonBin string
	shim               *opencodeSpawnShim
	features           opencodeFeatures
	baseline           map[int]string
	tmp                string
}

func (r *oc2Rig) leftoverSessions(t *testing.T) []string {
	t.Helper()
	var left []string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		left = left[:0]
		for pid, args := range opencodeProcessPIDs(t, r.realBin) {
			if _, old := r.baseline[pid]; old {
				continue
			}
			if strings.Contains(args, "serve --service") {
				continue // 本用例自己起的常驻服务，由它的 Cleanup 收
			}
			left = append(left, strconv.Itoa(pid)+" "+args)
		}
		if len(left) == 0 {
			break
		}
	}
	return left
}

// openConnectedSession 用产品代码开一个交互会话，等输入框出现，并要求 kite 的 MCP 读回是 connected。
func (r *oc2Rig) openConnectedSession(t *testing.T, st *oc2Stack, label string) {
	t.Helper()
	sid, err := st.sup.StartAgent(wire.SessionStart{Agent: "opencode", Cols: 140, Rows: 45})
	if err != nil {
		t.Fatalf("[%s] 起交互会话：%v", label, err)
	}
	ps, _ := st.sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatalf("[%s] 会话没有 PTY", label)
	}
	be, isUnix := realDeliveryUnixBackend(ps.be)
	if !isUnix || be.cmd.Process == nil {
		t.Fatalf("[%s] no unix backend", label)
	}
	args := psArgs(t, be.cmd.Process.Pid)
	t.Logf("[%s] 会话启动参数：%s", label, args)
	if os.Getenv("KITE_REAL_CLI_REVERT") != "no-standalone" && !strings.Contains(args, "--standalone") {
		t.Fatalf("[%s] 2.x 的会话必须带 --standalone：%s", label, args)
	}
	waitOpenCodePrompt(t, ps)
	// 不发 prompt：「云鸢的 MCP 桥有没有接上」在会话起来那一刻就定了，与模型无关——不烧免费额度。
	var kite string
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		st.sup.mu.Lock()
		kite = st.sup.sessMeta[sid].mcpState[mcpServerName]
		st.sup.mu.Unlock()
		if kite != "" {
			break
		}
	}
	if kite != "connected" {
		t.Fatalf("[%s] 云鸢工具读回 = %q，want connected（会话错误：tools_not_attached=%v）；屏幕：\n%s",
			label, kite, st.rec.hasErrorCode(sid, opencodeToolsNotAttachedCode), screenText(ps))
	}
	if st.rec.hasErrorCode(sid, opencodeToolsNotAttachedCode) {
		t.Fatalf("[%s] 工具明明连上了，却提示没接上", label)
	}
	t.Logf("[%s] kite 读回 = connected", label)
}

// newStack 起一套新的接入程序：MCP 端点（新 socket）+ supervisor。stop 把它整个关掉。
func (r *oc2Rig) newStack(t *testing.T) *oc2Stack {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	del := &mockDelegate{
		listResp: wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{
			{MachineID: "PC-OC2-PROBE", Online: true, Agents: []string{"opencode"}},
		}},
	}
	endpoint, err := startMCPEndpoint(ctx, del, nil)
	if err != nil {
		cancel()
		t.Fatalf("起 MCP 端点失败：%v", err)
	}
	cfg := &Config{Workspace: t.TempDir(), AgentBins: map[string]AgentSpec{"opencode": {Bin: r.shim.bin}}}
	rec := &ocFrameRecorder{}
	sup := NewProcSupervisor(ctx, cfg, rec.emit, nil, zap.NewNop())
	sup.daemonBin = r.daemonBin
	sup.SetMCPEndpoint(endpoint.socketPath, r.daemonBin)
	sup.SetMCPIdentities(endpoint.identities)
	st := &oc2Stack{sup: sup, rec: rec, endpoint: endpoint, cancel: cancel}
	t.Cleanup(func() { st.stop(t) })
	return st
}

type oc2Stack struct {
	sup      *ProcSupervisor
	rec      *ocFrameRecorder
	endpoint *mcpEndpoint
	cancel   context.CancelFunc
}

// stop 关掉这套接入程序：先收会话，再取消 ctx 让端点关 listener、删 socket。幂等。
func (s *oc2Stack) stop(t *testing.T) {
	t.Helper()
	if s.cancel == nil {
		return
	}
	s.sup.CloseAll()
	s.cancel()
	s.cancel = nil
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && exists(s.endpoint.socketPath); time.Sleep(50 * time.Millisecond) {
	}
}
