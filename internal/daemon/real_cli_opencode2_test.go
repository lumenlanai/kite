//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

// 真机门 · OpenCode 2.x 接入（C48）。
//
// 全程用**产品代码**拼 argv / env / 插件：交互会话经 StartAgent，无人值守经 runRemoteAgent，
// 桥是真的 `kite-daemon mcp-stdio`，端点是真的 MCP server，只有最后一跳（daemon→relay）换成桩。
// 在 PATH 位置放一个只记 argv 与 cwd 的垫片再 exec 真 opencode，用来断言「每一次起 opencode 都带 --standalone」。
//
// 默认跳过。要求本机装了 opencode 且只用免费模型（用例自己把 XDG 目录隔离到临时目录，只带过去原状态目录里的模型选择；不在这里指定模型、不计费）：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLI_OpenCode2 -v
//
// 1.x 的机器上同一套用例走原路径：断言一条 --standalone 都没有。
func TestRealCLI_OpenCode2(t *testing.T) {
	requireRealCLI(t)
	realBin, ok := resolveAgentBin("opencode")
	if !ok {
		t.Skip("本机没有 opencode，跳过——不猜它的形态")
	}
	// 无模型模式：OpenCode 的免费额度按天用尽，用尽后任何要真调模型的步骤都会卡住。设了它就只验
	// 「不需要模型」的部分（启动参数、接入读回、私有目录回收……），跳过发 prompt / 等轮次 / 一次性调用。
	// 它不替代完整的一遍，只是额度用尽时不丢掉那一部分证据。
	noModel := os.Getenv("KITE_REAL_CLI_NO_MODEL") != ""
	isolateMCPSocketDir(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp) // 完成通道目录落在这里，收尾时好断言零残留
	isolateOpencodeXDG(t)
	useRealOpencodeProbe(t)

	daemonBin := realCLIDaemonBin(context.Background(), t, tmp)

	shim := newOpencodeSpawnShim(t, realBin)
	ctxProbe, cancelProbe := context.WithTimeout(context.Background(), 30*time.Second)
	features, found := opencodeFeaturesForBin(ctxProbe, shim.bin)
	cancelProbe()
	if !found || features.refused() {
		t.Fatalf("真 opencode 经垫片探测应得到明确结论：%+v found=%v", features, found)
	}
	wantStandalone := features.usesStandalone()
	t.Logf("opencode %s 判定 standalone=%s", shim.version(t), features.Standalone)
	// 带模型整套：模型只在命令行（run --model / 交互前置 --model）上指定，凭据留在本机 OpenCode 自己的环境里，
	// 这里不读、不打印、不写。KITE_REAL_CLI_OPENCODE_VARIANT 是思考深度（如 max）。
	var modelDisplayName string
	var err error
	if spec := os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"); spec != "" {
		shim.useModel(t, spec, os.Getenv("KITE_REAL_CLI_OPENCODE_VARIANT"), wantStandalone)
		if wantStandalone && !noModel {
			// 界面展示的是 name，不是 provider/model ID；从同一运行时模型清单取映射。
			probeCtx, cancel := context.WithTimeout(context.Background(), opencodeModelEffortsTimeout)
			out, probeErr := exec.CommandContext(probeCtx, realBin, "api", "--standalone", "GET", "/api/model").Output()
			cancel()
			if probeErr != nil {
				t.Fatalf("读取真机门模型名称映射失败：%v", probeErr)
			}
			modelDisplayName, err = openCode2ModelDisplayName(out, spec)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	baseline := opencodeProcessPIDs(t, realBin)
	logFrom := opencodeLogSize(t) // OpenCode 自己的日志：只看本用例产生的那一段

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	del := &mockDelegate{
		listResp: wire.RemoteListResponse{Machines: []wire.RemoteMachineInfo{
			{MachineID: "PC-OC2-PROBE", Online: true, Agents: []string{"opencode"}},
		}},
		actionResp: wire.ActionToolResponse{
			Status: wire.ActionToolStatusOK,
			Data: []byte(`{"machineId":"PC-OC2-PROBE","path":"` + leadToolsProbeMarker + `",` +
				`"exists":true,"canonicalPath":"` + leadToolsProbeMarker + `"}`),
		},
	}
	endpoint, err := startMCPEndpoint(ctx, del, nil)
	if err != nil {
		t.Fatalf("起 MCP 端点失败：%v", err)
	}
	cfg := &Config{Workspace: t.TempDir(), AgentBins: map[string]AgentSpec{"opencode": {Bin: shim.bin}}}
	rec := &ocFrameRecorder{}
	sup := NewProcSupervisor(ctx, cfg, rec.emit, nil, zap.NewNop())
	sup.daemonBin = daemonBin
	sup.SetMCPEndpoint(endpoint.socketPath, daemonBin)
	sup.SetMCPIdentities(endpoint.identities)
	linkCore, linkLogs := observer.New(zapcore.DebugLevel)
	link := &RelayLink{ctx: ctx, cfg: cfg, sup: sup, log: zap.New(linkCore)}

	t.Run("interactive sessions run in parallel and keep tools attached", func(t *testing.T) {
		ids := make([]string, 2)
		for i := range ids {
			sid, startErr := sup.StartAgent(wire.SessionStart{Agent: "opencode", Cols: 140, Rows: 45})
			if startErr != nil {
				t.Fatalf("起交互会话 %d：%v", i, startErr)
			}
			ids[i] = sid
		}
		t.Cleanup(func() {
			for _, sid := range ids {
				_ = sup.Kill(wire.SessionKill{SessionID: sid})
			}
		})
		keys := map[string]string{}
		for i, sid := range ids {
			ps, _ := sup.reviewInjectTarget(sid)
			if ps == nil {
				t.Fatalf("会话 %d 没有 PTY", i)
			}
			be, isUnix := realDeliveryUnixBackend(ps.be)
			if !isUnix || be.cmd.Process == nil {
				t.Fatal("no unix backend")
			}
			args := psArgs(t, be.cmd.Process.Pid)
			t.Logf("会话 %d 启动参数：%s", i, args)
			if has := strings.Contains(args, "--standalone"); has != wantStandalone {
				t.Fatalf("会话 %d 的 --standalone = %v，want %v：%s", i, has, wantStandalone, args)
			}
			waitOpenCodePrompt(t, ps)
			if noModel {
				continue
			}
			if err := sup.Prompt(wire.SessionPrompt{SessionID: sid, Text: "只回复 OK"}); err != nil {
				t.Fatal(err)
			}
		}
		for i, sid := range ids {
			if !noModel && !rec.waitTurn(sid, "completed", 3*time.Minute) {
				ps, _ := sup.reviewInjectTarget(sid)
				t.Fatalf("会话 %d 没有在 3 分钟内收到 completed；屏幕：\n%s", i, screenText(ps))
			}
			if !noModel && wantStandalone && os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL") != "" {
				ps, _ := sup.reviewInjectTarget(sid)
				assertModelFooter(t, i, ps, os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"), modelDisplayName)
			}
			if !wantStandalone {
				ps, _ := sup.reviewInjectTarget(sid)
				if noModel {
					// 1.x 没有插件读回。无模型就没有会话，侧栏的 "kite Connected" 要等会话建出来才有；
					// 首页页脚的 "1 MCP" 只是配置里有 1 个 MCP（隔离的 XDG 里没有别的，所以就是云鸢注入的 kite），
					// 它**只证明注入的配置被 OpenCode 读到了，不等于已经连上**。connected 以带模型那一轮为准。
					waitScreenContains(t, ps, "1 MCP", 40*time.Second)
				} else {
					// 带模型：会话已建出，侧栏会写 "• kite Connected"（1.18.34 真机原样屏幕见 round-02/ubuntu-1.18.34/02-*.out）。
					waitScreenContains(t, ps, "kite Connected", 40*time.Second)
				}
				continue
			}
			// 2.x：插件读回注入的 server 状态与根会话 id。
			var kite string
			deadline := time.Now().Add(40 * time.Second)
			for time.Now().Before(deadline) {
				sup.mu.Lock()
				kite = sup.sessMeta[sid].mcpState[mcpServerName]
				sup.mu.Unlock()
				if kite != "" {
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if kite != "connected" {
				t.Fatalf("会话 %d 的云鸢工具状态 = %q，want connected", i, kite)
			}
			if rec.hasErrorCode(sid, opencodeToolsNotAttachedCode) {
				t.Fatalf("会话 %d 工具明明连上了，却提示没接上", i)
			}
			if noModel {
				continue // 可续接的会话标识要等第一条消息建出会话，没有模型就没有
			}
			var key string
			for j := 0; j < 20 && key == ""; j++ {
				if record, has := sup.state.get(sid); has {
					key = record.ResumeKey
				}
				if key == "" {
					time.Sleep(500 * time.Millisecond)
				}
			}
			if key == "" {
				t.Fatalf("会话 %d 没有从插件事件取到可续接的会话标识", i)
			}
			if other, dup := keys[key]; dup {
				t.Fatalf("会话 %d 与 %s 取到了同一个会话标识：并发串了", i, other)
			}
			keys[key] = sid
		}
		if wantStandalone {
			// 评审必修 3：读 OpenCode 自己的日志——没有插件加载失败，没有 kite MCP 连接失败，且有连接成功那一行。
			assertOpencodeLogHealthy(t, opencodeLogSince(t, logFrom), "并行会话")
		}
	})

	// 真调模型门（C49）：选两个不同档位并读回生效档位。隔离模式没有模型凭据，host 模式会写用户真实历史，
	// 所以默认不跑；拿到主持/用户的明确方式后，设 KITE_REAL_CLI_OPENCODE_MODEL + KITE_REAL_CLI_OPENCODE_EFFORT 再跑。
	// 这里是两步中的「所选档位被插件确认」那一步；两档轮换由外部按不同 effort 各跑一次。
	t.Run("requested effort is switched before the first prompt and read back", func(t *testing.T) {
		if !wantStandalone {
			t.Skip("1.x has no verified startup effort path")
		}
		model := strings.TrimSpace(os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"))
		if base, _, ok := strings.Cut(model, "#"); ok {
			model = base
		}
		effort := strings.TrimSpace(os.Getenv("KITE_REAL_CLI_OPENCODE_EFFORT"))
		if model == "" || effort == "" {
			t.Skip("真机深度门默认不跑：设 KITE_REAL_CLI_OPENCODE_MODEL 与 KITE_REAL_CLI_OPENCODE_EFFORT 才跑")
		}
		sid, startErr := sup.StartAgent(wire.SessionStart{Agent: "opencode", Model: model, Effort: effort, Cols: 120, Rows: 40})
		if startErr != nil {
			t.Fatalf("起带深度的交互会话：%v", startErr)
		}
		t.Cleanup(func() { _ = sup.Kill(wire.SessionKill{SessionID: sid}) })
		ps, _ := sup.reviewInjectTarget(sid)
		waitOpenCodePrompt(t, ps)
		started := rec.started(sid)
		if started.EffortState != "requested" {
			t.Fatalf("session.started 应如实报 requested（等插件确认），got %+v", started)
		}
		if delayText := os.Getenv("KITE_REAL_CLI_OPENCODE_FIRST_PROMPT_DELAY"); delayText != "" {
			delay, err := time.ParseDuration(delayText)
			if err != nil || delay < 40*time.Second || delay > 2*time.Minute {
				t.Fatal("首句延迟须在 40s 到 2m 之间")
			}
			time.Sleep(delay)
			sup.mu.Lock()
			idle := sup.sessMeta[sid]
			sup.mu.Unlock()
			if idle.effortState != effortStateRequested || idle.effortDeadlineArmed {
				t.Fatalf("首句前 state=%q armed=%v，want requested/false", idle.effortState, idle.effortDeadlineArmed)
			}
			t.Logf("C49 idle=%s state=requested armed=false", delay)
		}
		if err := sup.Prompt(wire.SessionPrompt{SessionID: sid, Text: "只回复 OK"}); err != nil {
			t.Fatal(err)
		}
		if !rec.waitTurn(sid, "completed", 3*time.Minute) {
			t.Fatalf("带深度的会话没有完成；屏幕：\n%s", screenText(ps))
		}
		deadline := time.Now().Add(opencodeReadbackTimeout + 10*time.Second)
		meta, pluginFinal := waitOpenCode2EffortConclusion(func() sessionMeta {
			sup.mu.Lock()
			defer sup.mu.Unlock()
			return sup.sessMeta[sid]
		}, func() bool {
			if !time.Now().Before(deadline) {
				return false
			}
			time.Sleep(500 * time.Millisecond)
			return true
		})
		if !pluginFinal || meta.effortState != effortStateConfirmed || meta.effortEffective != effort {
			t.Fatalf("档位结论 state=%q effective=%q source=%q pluginFinal=%v，want plugin confirmed/%q", meta.effortState, meta.effortEffective, meta.effortStateSource, pluginFinal, effort)
		}
		t.Logf("C49 model=%s requested=%s state=%s effective=%s source=%s frames=%d", model, effort, meta.effortState, meta.effortEffective, meta.effortStateSource, len(rec.effortStates(sid)))
		assertModelFooter(t, 0, ps, model, modelDisplayName)
	})

	t.Run("unattended run works in its directory with the product argv", func(t *testing.T) {
		if noModel {
			t.Skip("无模型模式：一次性调用要真的调模型")
		}
		workdir := t.TempDir()
		workdir, _ = filepath.EvalSymlinks(workdir)
		resp := runRemoteAgentWatched(t, link, wire.RemoteAgentRequest{
			ReqID: "oc2_run_probe", Agent: "opencode", Workdir: workdir,
			PermissionMode: wire.PermissionMode(headlessPermissionWorkspaceWrite),
			Prompt:         "Use the bash tool to run exactly: git init . ; then reply with exactly: DONE-OC2",
		})
		t.Logf("无人值守一次调用 status=%s result=%q", resp.Status, resp.Result)
		if resp.Status != wire.RemoteStatusOK || !strings.Contains(resp.Result, "DONE-OC2") {
			t.Fatalf("无人值守没有跑通：status=%s error=%s result=%q calls=%v logs=%v", resp.Status, resp.Error, resp.Result, shim.calls(t), linkLogs.All())
		}
		// 目录靠进程起点而不是参数：.git 必须落在目标目录（对照 --dir 那次事故）。
		if _, err := os.Stat(filepath.Join(workdir, ".git")); err != nil {
			t.Fatalf(".git 没有落在目标目录：%v", err)
		}
		var seen bool
		for _, call := range shim.calls(t) {
			if len(call.args) == 0 || call.args[0] != "run" {
				continue
			}
			seen = true
			line := strings.Join(call.args, " ")
			if call.cwd != workdir {
				t.Fatalf("run 的工作目录 = %q，want %q", call.cwd, workdir)
			}
			for _, want := range []string{"--format json", "--auto"} {
				if !strings.Contains(line, want) {
					t.Fatalf("run 的参数里缺 %q：%s", want, line)
				}
			}
			hasDir := strings.Contains(line, "--dir")
			switch {
			case wantStandalone && hasDir:
				// 2.x：目录靠进程起点而不是参数（对照 --dir 那次事故）。
				t.Fatalf("2.x 的 run 带了 --dir：%s", line)
			case !wantStandalone && !strings.Contains(line, "--dir "+workdir):
				// 1.x 的启动方式不变：run 带 --dir <目标目录>。
				t.Fatalf("1.x 的 run 应当带 --dir %s（启动方式不变）：%s", workdir, line)
			}
		}
		if !seen {
			t.Fatal("垫片没记到 run 调用")
		}
		for _, call := range shim.effectiveCalls(t) {
			if len(call.args) > 0 && call.args[0] == "run" {
				// 只记命令行里的参数，用来证明指定的模型确实传到了 opencode。
				t.Logf("run 实际执行的命令行（含模型）：%s", strings.Join(call.args[:min(len(call.args), 8)], " "))
			}
		}
	})

	t.Run("permission preflight reads back what was injected", func(t *testing.T) {
		for _, mode := range []wire.PermissionMode{"ask", "allow"} {
			permissionPreflightCache.Range(func(k, _ any) bool { permissionPreflightCache.Delete(k); return true })
			if err := preflightPermissionMode(ctx, AgentSpec{Bin: shim.bin}, "opencode", mode, t.TempDir()); err != nil {
				t.Fatalf("预检 %s：%v", mode, err)
			}
		}
	})

	t.Run("login check leaves nothing behind", func(t *testing.T) {
		svc := newAgentSayHiService(cfg)
		resp := svc.get(ctx, wire.AgentSayHiRequest{
			ReqID: "oc2_sayhi", MachineID: cfg.MachineID, Agent: "opencode", Vendor: "opencode", ScheduleDate: "2026-10-24",
		})
		t.Logf("登录检查 status=%s code=%s（成败都行，要的是不留残余）", resp.Status, resp.ErrorCode)
	})

	t.Run("every launch carries standalone and nothing lists sessions", func(t *testing.T) {
		for _, call := range shim.calls(t) {
			line := strings.Join(call.args, " ")
			if isOpencodeProbeCall(call) {
				continue
			}
			if has := strings.Contains(line, "--standalone"); has != wantStandalone {
				t.Errorf("起 opencode 的参数里 --standalone = %v，want %v：%s", has, wantStandalone, line)
			}
			if wantStandalone && strings.HasPrefix(line, "session list") {
				t.Errorf("2.x 不该再跑 session list：%s", line)
			}
		}
	})

	if wantStandalone {
		t.Run("help unreadable but version is 2.x still launches with standalone", func(t *testing.T) {
			shim.setMode(t, "helpfail")
			opencodeFeatureStore.reset()
			before := len(shim.calls(t))
			sid, startErr := sup.StartAgent(wire.SessionStart{Agent: "opencode", Cols: 120, Rows: 40})
			if startErr != nil {
				t.Fatalf("--help 读不到但版本是 2.x，应当照常起：%v", startErr)
			}
			defer func() { _ = sup.Kill(wire.SessionKill{SessionID: sid}) }()
			time.Sleep(3 * time.Second)
			launched := false
			for _, call := range shim.calls(t)[before:] {
				if isOpencodeProbeCall(call) {
					continue
				}
				launched = true
				if !strings.Contains(strings.Join(call.args, " "), "--standalone") {
					t.Fatalf("判不出 --help 时起的 opencode 缺 --standalone：%v", call.args)
				}
			}
			if !launched {
				t.Fatal("没有看到真正的启动记录")
			}
		})
		t.Run("nothing readable refuses and starts no process", func(t *testing.T) {
			shim.setMode(t, "bothfail")
			opencodeFeatureStore.reset()
			before := len(shim.calls(t))
			if _, startErr := sup.StartAgent(wire.SessionStart{Agent: "opencode", Cols: 120, Rows: 40}); startErr == nil {
				t.Fatal("两样都读不到应当拒绝起会话")
			}
			for _, call := range shim.calls(t)[before:] {
				if !isOpencodeProbeCall(call) {
					t.Fatalf("拒绝时不该拉起任何 opencode：%v", call.args)
				}
			}
			shim.setMode(t, "")
		})
	}

	sup.CloseAll()
	t.Run("no leftover processes or private directories", func(t *testing.T) {
		var left []string
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
			left = left[:0]
			for pid, args := range opencodeProcessPIDs(t, realBin) {
				if _, old := baseline[pid]; !old {
					left = append(left, strconv.Itoa(pid)+" "+args)
				}
			}
			if len(left) == 0 {
				break
			}
		}
		if len(left) > 0 {
			t.Errorf("结束后残留 opencode 进程：%v", left)
		}
		for _, pattern := range []string{"kite-tui-completion-*", "kite-mcp-*", "kite-headless-mcp-*", "kite-sayhi-*"} {
			for _, base := range []string{tmp, os.Getenv("XDG_RUNTIME_DIR")} {
				matches, _ := filepath.Glob(filepath.Join(base, pattern))
				for _, m := range matches {
					if filepath.Base(m) == filepath.Base(endpoint.socketPath) || strings.HasPrefix(m, filepath.Dir(endpoint.socketPath)) {
						continue // 本用例自己的 MCP 端点还开着
					}
					t.Errorf("结束后残留私有目录或文件：%s", m)
				}
			}
		}
	})
}

func newOpencodeSpawnShim(t *testing.T, realBin string) *opencodeSpawnShim {
	t.Helper()
	dir := t.TempDir()
	s := &opencodeSpawnShim{bin: filepath.Join(dir, "opencode"), dir: dir, real: realBin}
	script := "#!/bin/sh\n" +
		"mode=$(cat '" + dir + "/mode' 2>/dev/null)\n" +
		"printf '%s\\t' \"$(pwd -P)\" >> '" + dir + "/calls.log'\n" +
		"for a in \"$@\"; do printf '%s\\037' \"$a\" >> '" + dir + "/calls.log'; done\n" +
		"printf '\\n' >> '" + dir + "/calls.log'\n" +
		"case \"$mode:$1\" in\n" +
		"  helpfail:--help|bothfail:--help|bothfail:--version) exit 1;;\n" +
		"esac\n" +
		// stripstandalone 模拟产品未提供 --standalone 的情形：从参数中移除该选项后再交给 OpenCode。
		"if [ \"$mode\" = stripstandalone ]; then\n" +
		"  n=$#; i=0\n" +
		"  while [ $i -lt $n ]; do a=$1; shift; i=$((i+1)); if [ \"$a\" != \"--standalone\" ]; then set -- \"$@\" \"$a\"; fi; done\n" +
		"fi\n" +
		modelInjectionShell(dir) +
		// 改写之后真正交给 opencode 的命令行（calls.log 记的是产品给的原样，这份是实际执行的）。
		"printf '%s\\t' \"$(pwd -P)\" >> '" + dir + "/effective.log'\n" +
		"for a in \"$@\"; do printf '%s\\037' \"$a\" >> '" + dir + "/effective.log'; done\n" +
		"printf '\\n' >> '" + dir + "/effective.log'\n" +
		"exec '" + realBin + "' \"$@\"\n"
	if err := os.WriteFile(s.bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return s
}

// modelInjectionShell 是垫片里「只在命令行上指定 provider/model」的那一段（真机门带模型时用）。
// 不读、不写任何密钥或配置文件：
//   - run 子命令：前置 --model（2.x 的取值带 #variant；1.x 另有 --variant）；
//   - 交互（无子命令）：1.x 前置 --model；2.x 的交互界面没有 --model 参数，
//     就把 model 键加进产品已经注入的内联配置环境变量（只改内存里的环境变量，不落文件）。
//
// 开关来自 useModel 写下的几个小文件（模型 / variant / 交互写法），没写就整段不起作用。
func modelInjectionShell(dir string) string {
	body := `M=$(cat '@DIR@/model' 2>/dev/null)
if [ -n "$M" ]; then
  case "$1" in
    run)
      shift
      V=$(cat '@DIR@/vflag' 2>/dev/null)
      if [ -n "$V" ]; then set -- run --model "$M" --variant "$V" "$@"; else set -- run --model "$M" "$@"; fi;;
    ""|-*)
      case "$1" in
        --help|-h|--version|-v) ;;
        *)
          if [ "$(cat '@DIR@/tuimode' 2>/dev/null)" = env ]; then
            # 用 node 合并，避免空对象 / 空白对象拼出非法 JSON；没有 node 时退回最小处理（只覆盖真正的 {} / 空值）。
            MERGED=$(node -e 'let c={};try{c=JSON.parse(process.env.OPENCODE_CONFIG_CONTENT||"{}")}catch(e){};c.model=process.argv[1];process.stdout.write(JSON.stringify(c))' "$M" 2>/dev/null)
            if [ -n "$MERGED" ]; then
              export OPENCODE_CONFIG_CONTENT="$MERGED"
            else
              case "$OPENCODE_CONFIG_CONTENT" in
                ""|"{}") export OPENCODE_CONFIG_CONTENT="{\"model\":\"$M\"}";;
                "{"*) export OPENCODE_CONFIG_CONTENT="{\"model\":\"$M\",${OPENCODE_CONFIG_CONTENT#\{}";;
              esac
            fi
          else
            set -- --model "$M" "$@"
          fi;;
      esac;;
  esac
fi
`
	return strings.ReplaceAll(body, "@DIR@", dir)
}

// opencodeSpawnShim 是放在产品配置里当 opencode 用的垫片：记下每一次的 argv 与 cwd，再 exec 真二进制。
// mode 文件控制行为：helpfail = --help 失败；bothfail = --help 与 --version 都失败；
// stripstandalone = 摘掉 --standalone 再交给真 opencode。
type opencodeSpawnShim struct {
	bin, dir, real string
}

func (s *opencodeSpawnShim) version(t *testing.T) string {
	t.Helper()
	out, err := exec.Command(s.real, "--version").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func (s *opencodeSpawnShim) readCalls(t *testing.T, name string) []shimCall {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return nil
	}
	var out []shimCall
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if line == "" {
			continue
		}
		cwd, rest, _ := strings.Cut(line, "\t")
		call := shimCall{cwd: cwd}
		for _, arg := range strings.Split(rest, "\x1f") {
			if arg != "" {
				call.args = append(call.args, arg)
			}
		}
		out = append(out, call)
	}
	return out
}

// effectiveCalls 是改写之后真正交给 opencode 的命令行（带模型时比 calls 多出 --model）。
func (s *opencodeSpawnShim) effectiveCalls(t *testing.T) []shimCall {
	t.Helper()
	return s.readCalls(t, "effective.log")
}

func (s *opencodeSpawnShim) calls(t *testing.T) []shimCall {
	t.Helper()
	return s.readCalls(t, "calls.log")
}

func (s *opencodeSpawnShim) setMode(t *testing.T, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, "mode"), []byte(mode), 0o644); err != nil {
		t.Fatal(err)
	}
}

// useModel 让垫片给 run / 交互启动加上模型（见 modelInjectionShell）。
// 2.x：run 与交互都用 "provider/model#variant"（交互走内联配置）；1.x：--model provider/model，run 另带 --variant。
func (s *opencodeSpawnShim) useModel(t *testing.T, spec, variant string, v2 bool) {
	t.Helper()
	model, vflag, tui := spec, variant, "argv"
	if v2 {
		if variant != "" {
			model = spec + "#" + variant
		}
		vflag, tui = "", "env"
	}
	for name, content := range map[string]string{"model": model, "vflag": vflag, "tuimode": tui} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("带模型整套：垫片在命令行上指定 --model（2.x 交互走内联配置环境变量）= %s（variant=%q，v2=%v）", model, variant, v2)
}

type shimCall struct {
	args []string
	cwd  string
}

type ocFrameRecorder struct {
	mu      sync.Mutex
	turns   map[string][]string
	errors  map[string][]string
	starts  map[string]wire.SessionStarted
	efforts map[string][]wire.SessionEffortState
}

func (r *ocFrameRecorder) hasErrorCode(sid, code string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.errors[sid] {
		if c == code {
			return true
		}
	}
	return false
}

func (r *ocFrameRecorder) waitTurn(sid, code string, within time.Duration) bool {
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		r.mu.Lock()
		for _, c := range r.turns[sid] {
			if c == code {
				r.mu.Unlock()
				return true
			}
		}
		r.mu.Unlock()
	}
	return false
}

func (r *ocFrameRecorder) started(sid string) wire.SessionStarted {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts[sid]
}

func (r *ocFrameRecorder) effortStates(sid string) []wire.SessionEffortState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]wire.SessionEffortState(nil), r.efforts[sid]...)
}

func (r *ocFrameRecorder) emit(f wire.Frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch f.Type {
	case wire.TypeTurnDone:
		var d wire.TurnDone
		if f.Decode(&d) == nil {
			if r.turns == nil {
				r.turns = map[string][]string{}
			}
			r.turns[d.SessionID] = append(r.turns[d.SessionID], d.Code)
		}
	case wire.TypeSessionError:
		var e wire.SessionError
		if f.Decode(&e) == nil {
			if r.errors == nil {
				r.errors = map[string][]string{}
			}
			r.errors[e.SessionID] = append(r.errors[e.SessionID], e.Code)
		}
	case wire.TypeSessionStarted:
		var started wire.SessionStarted
		if f.Decode(&started) == nil {
			if r.starts == nil {
				r.starts = map[string]wire.SessionStarted{}
			}
			r.starts[started.SessionID] = started
		}
	case wire.TypeSessionEffortState:
		var state wire.SessionEffortState
		if f.Decode(&state) == nil {
			if r.efforts == nil {
				r.efforts = map[string][]wire.SessionEffortState{}
			}
			r.efforts[state.SessionID] = append(r.efforts[state.SessionID], state)
		}
	}
}

// opencodeProcessPIDs 列出命令行里含这份 opencode 二进制路径的全部进程（pid → 命令行）。
// 基线取在用例开始前：用户自己的 OpenCode 进程在基线里，收尾只看「这一轮多出来的」，绝不碰别人的。
func opencodeProcessPIDs(t *testing.T, bin string) map[int]string {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "pid=,args=").Output()
	if err != nil {
		t.Fatalf("ps：%v", err)
	}
	res := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			continue
		}
		pid, convErr := strconv.Atoi(line[:sp])
		args := strings.TrimSpace(line[sp:])
		if convErr == nil && strings.Contains(args, bin) {
			res[pid] = args
		}
	}
	return res
}

func screenText(ps *ptySession) string {
	if ps == nil {
		return ""
	}
	raw, _, _, _ := ps.Snapshot()
	var b strings.Builder
	for _, line := range splitVisibleLines(raw) {
		b.WriteString(line.text)
		b.WriteByte('\n')
	}
	return b.String()
}

// waitScreenContains 等屏幕里出现某段文字，超时就把屏幕全文带进失败信息。
func waitScreenContains(t *testing.T, ps *ptySession, want string, within time.Duration) {
	t.Helper()
	if realCLIWait(t, ps, within, 300*time.Millisecond, func() bool { return strings.Contains(screenText(ps), want) }) {
		return
	}
	t.Fatalf("屏幕上没有出现 %q：\n%s", want, screenText(ps))
}

// 2.x 页脚按 API 同一映射的显示名严格比较；1.x 仍以启动参数为证据。
func assertModelFooter(t *testing.T, idx int, ps *ptySession, want, displayName string) {
	t.Helper()
	if ps == nil || !openCode2FooterHasModel(screenText(ps), displayName) {
		t.Fatalf("会话 %d 页脚没有所选模型 %q 对应的显示名 %q", idx, want, displayName)
	}
	t.Logf("会话 %d 的模型显示名匹配 %q", idx, displayName)
}

func openCode2FooterHasModel(screen, displayName string) bool {
	if displayName == "" {
		return false
	}
	for _, line := range strings.Split(screen, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "·")
		if len(fields) >= 2 && (strings.TrimSpace(fields[0]) == "Build" || strings.TrimSpace(fields[0]) == "Plan") && strings.TrimSpace(fields[1]) == displayName {
			return true
		}
	}
	return false
}

// openCode2ModelDisplayName 只接受精确 provider/model 映射，不能拿另一家的同名 ID 充数。
func openCode2ModelDisplayName(out []byte, want string) (string, error) {
	want, _, _ = strings.Cut(want, "#")
	var payload struct {
		Data []struct {
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
			ProviderID string `json:"providerID"`
			Name       string `json:"name"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &payload) != nil {
		return "", fmt.Errorf("模型名称映射不是有效 API 响应")
	}
	for _, model := range payload.Data {
		id := model.ModelID
		if id == "" {
			id = model.ID
		}
		if model.ProviderID+"/"+id == want && strings.TrimSpace(model.Name) != "" {
			return model.Name, nil
		}
	}
	return "", fmt.Errorf("API 模型清单没有所选模型 %q 的显示名", want)
}

func waitOpenCodePrompt(t *testing.T, ps *ptySession) {
	t.Helper()
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		// opencode 的输入框没有登记进 tuiInputBox，认它自己的占位提示。
		if strings.Contains(screenText(ps), "Ask anything") {
			time.Sleep(time.Second)
			return
		}
	}
	raw, _, _, _ := ps.Snapshot()
	plain := stripANSI(raw)
	if len(plain) > 1500 {
		plain = plain[len(plain)-1500:]
	}
	t.Fatalf("OpenCode 的输入框没有出现：\n屏幕：\n%s\n快照字节数=%d，去转义后尾部：\n%s", screenText(ps), len(raw), plain)
}

// isOpencodeProbeCall：只读 --help / --version，不起服务，允许不带 --standalone。
func isOpencodeProbeCall(c shimCall) bool {
	return len(c.args) == 1 && (c.args[0] == "--help" || c.args[0] == "--version")
}

// psArgs 读某个进程的完整命令行（macOS 与 Linux 通用，不依赖 /proc）。
func psArgs(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		t.Fatalf("ps -p %d：%v", pid, err)
	}
	return strings.TrimSpace(string(out))
}

// daemon 兜底不是插件最终结论。即便先看到 rejected，也继续等插件回执或等待上限。
func waitOpenCode2EffortConclusion(read func() sessionMeta, wait func() bool) (sessionMeta, bool) {
	for {
		meta := read()
		if meta.effortStateSource == opencodeEffortSourcePlugin && (meta.effortState == effortStateConfirmed || meta.effortState == effortStateRejected) {
			return meta, true
		}
		if !wait() {
			return meta, false
		}
	}
}
