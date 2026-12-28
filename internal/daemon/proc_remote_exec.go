package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/capwriter"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

// 此文件处理跨机委派请求在目标机上的执行和结果回传。
//
// 本机作为**目标机**收 relay 路由来的一次性请求，起子进程执行、把结果回投发起机：
//   - remote.exec.request  → runRemoteExec ：登录 shell `-c` 跑一条命令，捕 stdout/stderr/exitCode。
//   - remote.agent.request → runRemoteAgent：起一次性 headless agent 委派（claude -p / codex exec /
//     opencode run），提最终结果。
//
// 一次性委派使用 CLI 的非交互入口，按请求返回单次结果。
// 持续交互的会话由 proc_pty*.go 中的 PTY 路径处理。

// ── 执行侧可调参数（var 便于集成测调小）──────────────────────────────────────
var (
	// remoteExecDefaultTimeout 是 remote_exec 未带 TimeoutMs 时的默认执行超时。
	remoteExecDefaultTimeout = wire.RemoteShellDefaultTimeout
	// remoteExecMaxTimeout is the shared bounded shell limit. Relay allows execution plus
	// cleanup/reply slack; the response reports the actual limit even for direct requests.
	remoteExecMaxTimeout = wire.RemoteShellMaxTimeout
	// Shell-free delegated argv is separately bounded by the registry policy (maximum one hour).
	// Preserve that requested bound instead of silently shortening it to the legacy console cap.
	remoteExecArgvMaxTimeout = time.Hour
	// remoteAgentTimeout 是 remote_agent 一次性委派的执行超时（agent 任务可能耗时，给足；仍受 relay 看门狗约束）。
	remoteAgentTimeout = 90 * time.Second
	// remoteProcKillGrace 是超时 / 取消后组杀的宽限：先 SIGTERM 整个进程组，宽限内没退再 SIGKILL 收割
	// 宽限期过后向进程组发 SIGKILL，避免忽略 SIGTERM 的子进程遗留。
	remoteProcKillGrace = 3 * time.Second
	// remoteReapHardSlack 是组杀（SIGKILL）后再等 cmd.Wait() 返回的硬上限 [B10 真机验]：正常 Wait 秒回；
	// 但孙进程 setpgid 逃出进程组、继承 stdout 管道时 io-copy 读不到 EOF → Wait 无界阻塞 → daemon 迟迟不回
	// 响应、relay 看门狗兜底、用户干等 2min。到点即用已捕获输出诚实按超时返回，不被一个逃逸孤儿拖死。
	remoteReapHardSlack = 2 * time.Second
	// maxRemoteOutputBytes 是单条流（stdout / stderr）内联回传的字节上限；超出截断 + 诚实标「已截断」。
	//
	// CLI 可能把整场事件流写到 stdout，因此回传上限也要容纳完整的结构化结果。
	// CodeBuddy 的 --output-format json 会输出一组事件，包括附带的 schema。
	// 截断会让数组无法解析，extractCodeBuddyResult 也就无法取出结构化结果。
	//
	// 截断这件事其实**说了**（String() 会追加「输出已截断：共 N 字节」），
	// 但那句话被追加在 JSON 数组末尾，解析器先崩了——又一次「说了实话，那句话到不了状态机」。
	//
	// 1MB 的依据：给「整场消息流」留一个数量级的余量，同时远低于 relay 的 4MB 单帧上限
	// （conn.go maxMessageSize），JSON 转义膨胀后仍装得下。
	maxRemoteOutputBytes = capwriter.MaxRemoteOutputBytes // 1MB
)

// handleRemoteExec 执行方处理一条 remote.exec.request（在 dispatch 里走 goroutine 调，不堵读循环）。
func (l *RelayLink) handleRemoteExec(req wire.RemoteExecRequest) {
	defer secretEgressGuard().DropScope(req.ReqID)
	resp := l.runRemoteExec(req)
	if f, err := wire.NewFrame(wire.TypeRemoteExecResponse, resp); err == nil {
		l.emit(f)
	}
}

// handleRemoteAgent 执行方处理一条 remote.agent.request（在 dispatch 里走 goroutine 调，不堵读循环）。
func (l *RelayLink) handleRemoteAgent(req wire.RemoteAgentRequest, received ...time.Time) {
	defer secretEgressGuard().DropScope(req.ReqID)
	defer l.releaseRemoteAgent(req.ReqID)
	resp := l.runRemoteAgent(req, received...)
	if f, err := wire.NewFrame(wire.TypeRemoteAgentResponse, resp); err == nil {
		l.emit(f)
	}
}

// runRemoteExec 在目标机执行一次 shell 命令并构造回传响应。
//
// 前置**物理闸**（防御纵深，红线：relay 能 RCE 你全部开发机 → daemon 侧必须再拦一道）：本机
// KITE_DAEMON_ALLOW_SHELL=0 或容器模式 → 直接回 `shell_disabled`，包括 relay 已授权的命令
// （叠在 relay 授权之上，二者都要过）。工作区 = 目标机 workspace（cmd.Dir）。
func (l *RelayLink) runRemoteExec(req wire.RemoteExecRequest) wire.RemoteExecResponse {
	resp := wire.RemoteExecResponse{
		ExitCode:        -1,
		ReqID:           req.ReqID,
		OriginMachineID: req.OriginMachineID, // relay 已以连接身份权威覆盖，此处原样回带
		TargetMachineID: l.cfg.MachineID,
	}
	workID, workCtx := l.beginRemoteWork(wire.RemoteWorkShellSummary)
	if workID == "" {
		resp.Status = wire.RemoteStatusError
		resp.Error = "restart_draining"
		return resp
	}
	defer l.endRemoteWork(workID)

	if l.cfg.ContainerMode || !l.cfg.AllowShell {
		l.log.Warn("跨机 remote_exec 被拒：这台电脑在本机关掉了终端",
			zap.String("origin", req.OriginMachineID), zap.String("reqId", req.ReqID))
		resp.Status = wire.RemoteStatusError
		resp.Error = "shell_disabled"
		return resp
	}

	if strings.TrimSpace(req.Command) == "" && len(req.Argv) == 0 {
		resp.Status = wire.RemoteStatusError
		resp.Error = "empty command"
		return resp
	}
	if strings.TrimSpace(req.Command) != "" && len(req.Argv) > 0 {
		resp.Status = wire.RemoteStatusError
		resp.Error = "command and argv are mutually exclusive"
		return resp
	}
	if len(req.Argv) > 0 && !validRemoteExecArgv(req.Argv) {
		resp.Status = wire.RemoteStatusError
		resp.Error = "invalid argv"
		return resp
	}

	// 工作目录：发起方显式指定（[F 批 workdir]）优先，否则回落目标机默认工作区；两者都过 validateWorkspace。
	workspace, err := l.resolveRemoteWorkdir(req.Workdir, req.WorkspacePolicy)
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "workspace invalid: " + err.Error()
		return resp
	}
	var cmd *exec.Cmd
	if len(req.Argv) > 0 {
		// Delegated execution is intentionally shell-free. The Relay validates the registered argv
		// shape and the daemon preserves that boundary by launching the executable directly.
		cmd = newSysCmd(context.Background(), req.Argv[0], req.Argv[1:]...)
	} else {
		shellBin := loginShellBin()
		cmd = newSysCmd(context.Background(), shellBin, shellExecArgv(shellBin, req.Command)...)
		configureRemoteShellCommandLine(cmd, req.Command)
	}
	cmd.Dir = workspace

	timeout := remoteExecTimeout(req.TimeoutMs)
	if len(req.Argv) > 0 {
		timeout = remoteExecArgvTimeout(req.TimeoutMs)
	}
	resp.EffectiveTimeoutMs = timeout.Milliseconds()
	r := runCappedShellProcess(workCtx, cmd, timeout)
	if r.startErr != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to start command: " + r.startErr.Error()
		return resp
	}
	resp.Stdout = r.stdout
	resp.Stderr = r.stderr
	resp.ExitCode = r.exitCode
	resp.OutputIncomplete = r.outputIncomplete
	if r.cancelled {
		resp.Status = wire.RemoteStatusError
		resp.Error = "command cancelled; process cleanup attempted, detached children may remain"
		return resp
	}
	if r.timedOut {
		// Cleanup is best effort, especially for detached Windows children after parent exit.
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("command timed out after %s; process cleanup attempted, detached children may remain", timeout)
		return resp
	}
	// 命令跑完即视作「目标机执行完成」（ok），非零退出码是正当结果、经 ExitCode 如实回带（不当作 infra 错）。
	resp.Status = wire.RemoteStatusOK
	l.log.Info("跨机 remote_exec 完成", zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID), zap.Int("exit", r.exitCode))
	return resp
}

func validRemoteExecArgv(argv []string) bool {
	if len(argv) == 0 || len(argv) > 128 {
		return false
	}
	total := 0
	for _, token := range argv {
		total += len(token)
		if token == "" || strings.ContainsAny(token, "\x00\n\r") || total > 16<<10 {
			return false
		}
	}
	return true
}

// headlessProgram 把一次性调用要起的程序解析一次，按它的版本判定能力：判定和启动看同一个路径。
// code 非空表示这次起不了；不论成败，返回的 managed 都由调用方 releaseManaged。
func headlessProgram(ctx context.Context, vendor, bin string, features headlessFeatures) (
	managed *managedCmd, _ headlessFeatures, code, message string,
) {
	if isManagedAgentVendor(vendor) {
		var err error
		managed, err = managedRuntimeCommand(ctx, vendor)
		if errors.Is(err, errRuntimeMarkerFailed) {
			return nil, features, "runtime_marker_failed", ""
		}
		if err != nil {
			return nil, features, wire.RemoteAgentErrorStartFailed, "failed to start agent: " + err.Error()
		}
		bin = managed.launch.Exe
	}
	if key := wire.VendorOf(vendor); usesHeadlessFeatures(key) {
		// 查不到版本就不知道参数怎么写，照旧版拼只会换来一句看不懂的报错。
		f, found := agentRows[key].headless.features(ctx, bin)
		if !found {
			return managed, features, wire.RemoteAgentErrorStartFailed, "failed to start agent: program not found on this computer"
		}
		if f.refused() {
			return managed, features, wire.RemoteAgentErrorStartFailed, opencodeUndeterminedRunMessage
		}
		features = f
	}
	return managed, features, "", ""
}

// releaseManaged 放掉受管解析锁；本机自己装的那份没有锁。
func releaseManaged(managed *managedCmd) {
	if managed != nil {
		_ = managed.closeResolutionLock()
	}
}

// headlessRestart 按同一份程序和参数再起一次。
func headlessRestart(ctx context.Context, managed *managedCmd, bin string, args []string, env map[string]string) (
	*exec.Cmd, *managedCmd, error,
) {
	if managed == nil {
		return agentExecCmd(ctx, bin, args), nil, nil
	}
	next, err := managed.launch.command(ctx, args...)
	if err != nil {
		return nil, nil, err
	}
	for key, value := range env {
		next.ephemeralEnv = append(next.ephemeralEnv, key+"="+value)
	}
	return next.Cmd, next, nil
}

// runRemoteAgent 在目标机启动一次性非交互委派并构造回传响应。
//
// **安全关键**：headless 委派**绝不加 `--dangerously-skip-permissions`**（见 remoteAgentArgv 注）——跑目标
// 机的**默认权限姿态**，需人工批准的危险操作应被目标 agent 拒/失败而非自动执行。这把 remote_agent 的实权
// 边界钉在「agent 无人工批准也肯做的事」，配合 relay 四粒度授权判定双保险。工作区 = 目标机 workspace。
func (l *RelayLink) runRemoteAgent(req wire.RemoteAgentRequest, received ...time.Time) wire.RemoteAgentResponse {
	receivedAt := time.Now()
	if len(received) > 0 {
		receivedAt = received[0]
	}
	resp := wire.RemoteAgentResponse{
		ReqID:           req.ReqID,
		OriginMachineID: req.OriginMachineID,
		TargetMachineID: l.cfg.MachineID,
	}
	var containerErr error
	req, containerErr = containerHeadlessRequest(l.cfg, req)
	if containerErr != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = containerErr.Error()
		return resp
	}
	// 见到 model.key.v1 时 req.Model 是规范键：先按目录还原成原生值再往下用；目录里没有就拒绝。
	var keyOK bool
	if req, keyOK = l.remoteAgentNative(req); !keyOK {
		resp.Status = wire.RemoteStatusError
		resp.ErrorCode = wire.SwitchReasonModelNotListed
		resp.Error = wire.SwitchReasonModelNotListed
		return resp
	}
	if isSelfRuntime(wire.VendorOf(req.Agent)) {
		started := false
		resp.DSHStarted = &started
	}
	workID, workCtx := l.beginRemoteWork(wire.RemoteWorkAgentSummary)
	if workID == "" {
		resp.Status = wire.RemoteStatusError
		resp.Error = "restart_draining"
		return resp
	}
	defer l.endRemoteWork(workID)

	if strings.TrimSpace(req.Prompt) == "" {
		resp.Status = wire.RemoteStatusError
		resp.Error = "empty prompt"
		return resp
	}
	if req.MaxRuntimeSeconds < 0 || req.MaxRuntimeSeconds > l.maxRemoteAgentSeconds() {
		resp.Status = wire.RemoteStatusError
		resp.Error = "maxRuntimeSeconds out of range"
		return resp
	}
	if req.ContextPolicy != "" && req.ContextPolicy != "minimal" {
		resp.Status = wire.RemoteStatusError
		resp.Error = "unsupported context policy"
		return resp
	}
	timeout := remoteAgentTimeout
	if req.MaxRuntimeSeconds > 0 {
		timeout = time.Duration(req.MaxRuntimeSeconds) * time.Second
	}

	childCtx, cancel := context.WithDeadline(workCtx, receivedAt.Add(timeout))
	defer cancel()
	if l.bindRemoteAgentStop(req.ReqID, cancel) {
		resp.Status, resp.Error = wire.RemoteStatusError, "cancelled"
		return resp
	}

	agent := req.Agent
	if agent == "" {
		agent = legacyDefaultAgent
	}
	vendor := wire.VendorOf(agent)
	if usesPlanKey(vendor) {
		if reason := runtimePlanReason(runtimePlan(req.KeySource, req.KeyVersion)); reason != "" && !l.runtimeKeys.platformGatewayActive(req.Agent) {
			resp.Status = wire.RemoteStatusError
			resp.ErrorCode = runtimeUnavailable(reason).Code
			resp.Error = reason
			return resp
		}
	}
	// 先解析工作区，再组装 argv。图像需要保存到解析后的工作区，
	// 而走正文的那一家（claude）需要在组 argv 之前就把图的路径写进 prompt。
	// 这个函数只读 req、无副作用，提前调用不改变任何既有语义。
	workspace, err := l.resolveRemoteWorkdir(req.Workdir, req.WorkspacePolicy)
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "workspace invalid: " + err.Error()
		return resp
	}
	// 用户贴的图：先取回落到工作区里，再按各家已核实的写法交给它看。
	// 取不回来不算这次调用失败——如实回报「这一项没生效」，活照做（红线：做不到就说，不静默丢）。
	imagePaths, imagesApplied := l.stageRemoteAgentImages(req, workspace)
	prompt := req.Prompt
	if len(imagePaths) > 0 {
		prompt += headlessImagePromptSuffix(vendor, imagePaths)
	}
	row, _ := rowFor(vendor)
	headless := row.headless
	if headless == nil || headless.oneShot == nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("unsupported agent %q (vendor %q) for remote delegation", agent, vendor)
		return resp
	}
	if req.ToolProfile == wire.ToolProfileBot || isAutomationPermission(req.PermissionMode) {
		cap := automationCapForMode(vendor, req.PermissionMode)
		if !isAutomationPermission(req.PermissionMode) || cap == nil || cap.Carrier != "oneshot" || req.ContextPolicy != "" {
			resp.Status, resp.ErrorCode = wire.RemoteStatusError, "bot_agent_unsupported"
			return resp
		}
		req.AppMCP, req.AppEnv = nil, nil
		if !cap.Tools {
			req.ToolProfile = ""
		}
	}
	sealed := req.PermissionMode == headlessPermissionAutomation && headless.sealedAutomation
	if req.MaxBudgetUSD > 0 {
		resp.UnappliedOptions = append(resp.UnappliedOptions, "maxBudget")
	}
	invocation := headless.oneShot
	promptFailure := func(code string) wire.RemoteAgentResponse {
		resp.Status = wire.RemoteStatusError
		resp.ErrorCode = code
		resp.Error = "agent prompt exceeds the supported command-line format or size"
		if code == wire.RemoteAgentErrorPromptShortRead {
			resp.Error = "agent closed stdin before receiving the full prompt"
		}
		return resp
	}
	if invocation.promptVia == headlessPromptArgv && runtime.GOOS == "linux" {
		if code := checkPromptTransport(runtime.GOOS, false, []string{prompt}); code != "" {
			return promptFailure(code)
		}
	}
	promptArg := prompt
	protectPrompt := invocation.promptVia == headlessPromptArgv && len(row.flagGates) > 0
	const promptSlot = "\x00kite-prompt"
	if protectPrompt {
		// Keep caller text out of startup option lookup and removal. A NUL
		// marks the product-inserted prompt slot until it reaches exec.
		promptArg = promptSlot
	}
	commandArgs := func(argv []string) []string {
		if !protectPrompt {
			return argv
		}
		args := slices.Clone(argv)
		if index := slices.Index(args, promptSlot); index >= 0 {
			args[index] = prompt
		}
		return args
	}
	argvTail, cleanupPrompt, err := invocation.promptArguments(promptArg)
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to stage agent prompt"
		resp.ErrorCode = wire.RemoteAgentErrorPromptTransport
		return resp
	}
	defer cleanupPrompt()
	if req.ContextPolicy == "minimal" {
		minimalArgv, ok := minimalRemoteAgentArgv(vendor, argvTail)
		if !ok {
			resp.Status = wire.RemoteStatusError
			resp.Error = fmt.Sprintf("agent %q cannot enforce minimal context", vendor)
			return resp
		}
		argvTail = minimalArgv
	}
	// 非交互调用显式设置放行档位。不同 CLI 的默认行为不同：
	// opencode 会自动拒绝所有权限请求，codex/trae 会停在审批上。未知档明确拒绝，不悄悄用原生默认。
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(vendor, string(req.PermissionMode))
	if !permissionOK {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("no verified permission form for %q at mode %q", vendor, req.PermissionMode)
		return resp
	}
	// 先收集各类参数，再由 assembleHeadlessArgv 按子命令约定放置。
	//
	// 调用方不再自行 prepend：opencode 的每一项参数都属于 `run` 子命令，前置会让它打印
	// 顶层 usage 并 exit 1——生产上表现为执行体 0.6 秒退出、零报告（行动 ap_87da7940）。
	// 落点判断只此一处，真机门与 argv 断言都从那里取 argv。
	parts := headlessArgvParts{permission: permissionArgs}
	// CLI 的只读档无法禁止写入时，在响应中报告该限制。
	//
	// claude 能真只读的那一档（plan）在无人值守里做不成事，所以跑的是 auto——
	// 它允许写。不说出来，用户看到的就是一步「声明只读」的活按只读跑完了，而那是假的。
	if headlessReadOnlyIsBestEffort(vendor, string(req.PermissionMode)) {
		resp.UnappliedOptions = append(resp.UnappliedOptions, "strictReadOnly")
	}
	// 仅在请求需要工具且 CLI 支持注入时，挂载工具。
	//
	// 装不上不算失败——调用照常跑，领队只是少了「按需查一句」这条路。但也不静默：
	// relay 那侧按同一张表（wire.HeadlessToolsSupported）决定提示词里提不提工具，
	// 两处一致地降级，绝不出现「提示词让它用工具、进程里根本没有工具」。
	toolSocket, toolDaemonBin := "", ""
	if l.sup != nil { // 隔离用的 RelayLink 字面量没有 supervisor：那时就是没有工具面。
		toolSocket, toolDaemonBin = l.sup.mcpSocket, l.sup.mcpDaemonBin
	}
	// 生态连接使用与 PTY 会话相同的工具访问校验。
	//
	// 坏的连接只丢弃它自己（appMCPSkipped），绝不因此让整次调用失败——第三方连接出问题
	// 不该赔上这次调用。被丢弃的 server 连它的凭据一起丢：拒绝一条连接的全部意义
	// 就是不把任何东西交给这一方。
	appEnv := validateAppEnv(req.AppEnv)
	appMCP, appMCPSkipped := validateAppMCPAccess(req.AppMCP, appEnv, l.plugins.textOverlay().Unit("eco.rt.daemon.app_mcp_invalid", nil))
	appEnv = narrowAppEnvToAcceptedServers(appEnv, appMCP, req.AppMCP != nil)
	if len(appMCPSkipped) > 0 {
		l.log.Warn("daemon: 一次性调用里有生态连接未能装载（调用照常跑）",
			zap.Strings("skipped", appMCPSkipped), zap.String("reqId", req.ReqID))
	}
	// 登记桥接凭据，供桥启动时按调用和服务查询。
	// 与这次调用同生共死——下面 defer 注销，调用一结束谁都取不到了。
	if appMCP != nil && appMCP.Hub != nil {
		defer l.plugins.registerSessionHub(childCtx, req.ReqID, appMCP, appEnv, vendor)()
	}
	if appMCP != nil && len(appMCP.Servers) > 0 {
		credentials := make([]appMCPServerCredential, 0, len(appMCP.Servers))
		for _, server := range appMCP.Servers {
			credentials = append(credentials, appMCPServerCredential{
				Name: server.Name, Endpoint: server.Endpoint, Token: appEnv[server.TokenEnv],
			})
		}
		appMCPCredentials.register(req.ReqID, credentials)
		defer appMCPCredentials.release(req.ReqID)
	}
	// CLI 参数里有注入配置时，仍须核对工具的实际连接状态。
	//
	// 各家 agent 加载 MCP server 失败时都是静默跳过；daemon 这边此前也没人负责确认。
	// 两头都不吭声的结果就是 2026-08-26 行动 ap_852718c8 那一幕：argv 里 5 个桥全在，
	// 工具池里一个都没有，而日志里一个字都没有。这里替它把这句话说出来。
	//
	// 探不通不让整件活失败，只如实标一句「这一项没生效」——与「做不到就如实说，
	// 绝不静默丢」同一条红线。
	// 准备同样计入入口 childCtx 的总 deadline，而探测自带 appMCPProbeTimeout 的硬上界。
	if len(probeAppMCPServers(childCtx, l.log, appMCP, appEnv, req.ReqID)) > 0 {
		resp.UnappliedOptions = append(resp.UnappliedOptions, appMCPUnappliedCode)
	}
	// 调用身份密钥（牵线 SEC-MCPID）：桥 hello 里的 `hl_…` 也要出示，同机别的进程不能冒充这次调用。
	// 与调用同生共死；签发不出来就不装工具面（宁可没有，也不留可冒充的口子）。
	toolSessionKey := ""
	if l.sup != nil && l.sup.mcpIdentities != nil && toolSocket != "" && toolDaemonBin != "" && req.ToolProfile != "" {
		if ident, key, issueErr := l.sup.mcpIdentities.issueWithProfile(req.ReqID, mcpPeerCredSupported, req.ToolProfile); issueErr == nil {
			toolSessionKey = key
			defer l.sup.mcpIdentities.release(ident)
		} else {
			toolSocket = ""
			l.log.Warn("签发一次性调用的 MCP 身份密钥失败，本次调用不装云鸢工具面",
				zap.String("reqId", req.ReqID), zap.Error(issueErr))
		}
	}
	var toolEnv []string
	if injection, injected := headlessToolArgsKeyed(
		vendor, req.ToolProfile, toolSocket, toolDaemonBin, req.ReqID, toolSessionKey, appMCP,
	); injected {
		parts.tools = injection.args
		toolEnv = injection.env
		if injection.cleanupPath != "" {
			defer func() { _ = os.Remove(injection.cleanupPath) }()
		}
	}
	spec := l.cfg.AgentSpecFor(vendor)
	if spec.Bin == "" && !isManagedAgentVendor(vendor) {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("vendor %q has no bin configured", vendor)
		return resp
	}
	// 工作目录：发起方显式指定（[F 批 workdir]）优先，否则回落目标机默认工作区。cmd.Dir 即 agent 起点，
	// 无需再向 codex 传 -C（headless argv 只钉「跳过 git 仓信任门 / 抑制更新弹窗」这类与 dir 正交的开关）。
	runDir, cleanupRunDir, err := remoteAgentWorkingDir(req.ContextPolicy, workspace)
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to isolate classifier workspace"
		return resp
	}
	defer cleanupRunDir()
	ephemeralEnv, err := validateEphemeralEnv(req.EphemeralEnv, "")
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "invalid ephemeral credential channel"
		return resp
	}

	// agentExecCmd 复用跨平台 launcher（Windows .cmd/.bat shim 兜底）+ 无窗口 + 绑 l.ctx。
	// **不注入 API key、不覆盖 HOME**：继承宿主环境（含 ~/.claude 订阅凭证），与本地敲 agent 同一订阅计费口径。
	if !l.registerRemoteAgentCancel(req.ReqID, cancel) {
		cancel()
		resp.Status = wire.RemoteStatusError
		resp.Error = "duplicate remote agent request"
		return resp
	}
	defer func() { l.unregisterRemoteAgentCancel(req.ReqID); cancel() }()
	processEnv := envWithout(withoutDeerlightTaskEnv(os.Environ()), codexOriginEnv)
	processEnv = append(processEnv, permissionEnv...)
	// 为子进程补全 Git 所需的环境配置。user namespace 中的系统 SSH 配置
	// 属主看起来是 nobody 而整份被拒，gh 的 keyring 因 DBus 不可达而回退到过期文件。
	// 详见 vcs_credentials.go 的开头。补不上的如实往上报，不静默。
	if !sealed {
		creds := vcsCredentialEnvFor(childCtx, l.log, processEnv)
		processEnv = append(processEnv, creds.env...)
		resp.UnappliedOptions = append(resp.UnappliedOptions, creds.missing...)
	}
	if originEnv := processOriginFor(wire.VendorOf(vendor)); originEnv != nil {
		processEnv = originEnv(processEnv, "remote-"+req.ReqID)
	}
	// 只传入通过校验的生态连接令牌。
	for key, value := range appEnv {
		if key == "LUMENLAN_MCP_TOKEN" {
			continue
		}
		processEnv = append(processEnv, key+"="+value)
	}
	processEnv = append(processEnv, toolEnv...)
	if len(ephemeralEnv) > 0 {
		for key, value := range ephemeralEnv {
			processEnv = append(processEnv, key+"="+value)
		}
		// Do not keep a second credential reference alive for the rest of the invocation.
		req.EphemeralEnv = nil
	}

	processEnv = automationProcessEnv(processEnv, sealed)

	keyPlan := runtimePlan(req.KeySource, req.KeyVersion)
	keyResult, ok := l.acquireRemoteAgentKey(childCtx, vendor, processEnv, keyPlan, &resp)
	if !ok {
		return resp
	}
	keyHanded := false
	defer func() {
		if !keyHanded && keyResult.Release != nil {
			keyResult.Release()
		}
	}()

	// Select after building the final environment so DSH reads the same HOME/profile.
	selectionSource := headlessSelectionSource{ctx: childCtx, bin: spec.Bin, dir: runDir, env: processEnv, extraArgs: spec.ExtraArgs, ephemeral: ephemeralEnv, savedKey: keyResult.Identity.Source == "key"}
	if l.cfg.ContainerChannel == "team" && usesPlanKey(vendor) {
		gateway := l.runtimeKeys.gateway.Load()
		if gateway == nil {
			resp.Status, resp.ErrorCode = wire.RemoteStatusError, "container_channel_unavailable"
			return resp
		}
		team, err := gateway.channelDSHSelection("unattended")
		if err != nil {
			resp.Status, resp.ErrorCode = wire.RemoteStatusError, "container_channel_unavailable"
			return resp
		}
		selectionSource.team = team
	} else if l.cfg.ContainerMode && req.Model == "" {
		cs, _ := containerspec.For(vendor)
		req.Model = cs.Model
	}
	selection, err := headlessSelectionArgs(vendor, req.Model, req.Effort, "", selectionSource)
	if err != nil {
		resp.Status = wire.RemoteStatusError
		resp.ErrorCode = "model_config_failed"
		if errors.Is(err, errHeadlessEffortUnsupported) {
			resp.ErrorCode = "effort_unsupported"
		}
		resp.Error = err.Error()
		return resp
	}
	defer selection.cleanup()
	resp.ErrorCode = selection.unappliedCode
	parts.model, parts.effort = selection.model, selection.effort
	resp.UnappliedOptions = append(resp.UnappliedOptions, selection.unapplied...)

	// 只有四家能按给定 JSON Schema 约束最终响应；其余五家收到 schema 也只是不用——
	// 形状由 relay 侧的自校验与重试保证，绝不默认模型会照格式输出。
	schemaArgs, cleanupSchema, schemaOK := headlessSchemaArgs(vendor, req.OutputSchema, "")
	if !schemaOK {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to stage output schema"
		return resp
	}
	defer cleanupSchema()
	parts.schema = schemaArgs
	// 大多数 CLI 采用 cmd.Dir，OpenCode 还需要显式工作目录参数。
	// 这一项与 model / effort 不同——放不下去不是降级，是「在别人的目录里动手」，
	// 所以它走 assembleHeadlessArgv 的失败路径当场拒绝，不进 UnappliedOptions。
	//
	// OpenCode 2.x 例外：`run --standalone` 认进程 cwd（实测 E25），没有 `--dir`——工作目录改由下面的
	// cmd.Dir 承担，并且 runDir 放不下去时 cmd.Start 本身就会失败，同样不会在别的目录里动手。
	var features headlessFeatures = noHeadlessFeatures{}
	// 受管的家本机没有一版能用（低于 minVersion 或损坏）时先在预算内装好；要在判定能力之前，
	// 判定看的必须是真正要起的那一份。装不上就照旧用电脑上自己装的那份。
	if err := prepareManagedLaunch(childCtx, vendor); err != nil {
		l.log.Warn("受管版本没有准备好，照旧用本机已有的那份", zap.String("vendor", vendor), zap.Error(err))
	}
	managed, features, code, message := headlessProgram(childCtx, vendor, spec.Bin, features)
	defer releaseManaged(managed)
	if code != "" {
		resp.Status, resp.ErrorCode, resp.Error = wire.RemoteStatusError, code, message
		return resp
	}
	if workdirArgs, needed := headlessWorkdirArgs(vendor, runDir); needed && !features.ownWorkdir() {
		parts.workdir = workdirArgs
	}
	// 各类参数在这里一次落位。放不下去（这一家的锚点在 argv 里找不到）说明 argv 形态与
	// 分派表不符，属于必须当场暴露的缺陷——不猜一个位置放上去，那正是 opencode 那次
	// 「秒级退出、零报告」的来路。
	argvTail, failedKind, placedOK := assembleHeadlessArgv(vendor, argvTail, parts)
	if !placedOK {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("failed to place %s argument for %q", failedKind, vendor)
		return resp
	}
	// 图进 argv（走参数的那一家）。这一家没有已核实的写法时不拒绝整次调用——
	// 与 model / effort 同一条纪律：照常跑完，把「这一项没生效」如实带回。
	if len(imagePaths) > 0 {
		if withImages, applied := applyHeadlessImageArgs(vendor, argvTail, imagePaths); applied {
			argvTail = withImages
		} else {
			imagesApplied = false
		}
	}
	if !imagesApplied {
		resp.UnappliedOptions = append(resp.UnappliedOptions, "images")
	}

	// 支持事件流的 CLI 用事件输出回传进度，沿用放行档位、schema 和 prompt。
	// 未验证事件输出的 CLI 保持原输出格式。
	var reporter *remoteAgentProgressReporter
	streamed := false
	if streamArgv, ok := headlessStreamArgs(vendor, argvTail); ok {
		argvTail = streamArgv
		streamed = true
		reporter = newRemoteAgentProgressReporter(l, req, vendor)
	}

	if features.ownWorkdir() {
		standaloneTail, ok := features.wrapArgv(argvTail)
		if !ok {
			resp.Status = wire.RemoteStatusError
			resp.ErrorCode = wire.RemoteAgentErrorStartFailed
			resp.Error = opencodeUndeterminedRunMessage
			return resp
		}
		argvTail = standaloneTail
	}

	extraArgs := spec.ExtraArgs
	if sealed && len(extraArgs) > 0 {
		extraArgs = nil
		l.log.Info("自动运行没有带上这台电脑配置的启动参数",
			zap.String("reqId", req.ReqID), zap.String("vendor", vendor))
	}
	launchArgv := append(append([]string(nil), argvTail...), extraArgs...)
	var gates launchFlags
	if slices.ContainsFunc(row.flagGates, func(g flagGate) bool { return findLaunchFlag(launchArgv, g.arg) >= 0 }) {
		schemaFlag := ""
		if req.OutputSchema != "" && row.headless != nil {
			schemaFlag = row.headless.schemaArg
		}
		gates = newLaunchFlags(childCtx, row, spec.Bin, nil, runDir, "", req.ToolProfile == wire.ToolProfileLead || req.ToolProfile == wire.ToolProfileWorker, schemaFlag)
	}
	addUnapplied := func(detail wire.UnappliedDetail) {
		if !slices.Contains(resp.UnappliedOptions, detail.Code) {
			resp.UnappliedOptions = append(resp.UnappliedOptions, detail.Code)
		}
		if !slices.Contains(resp.UnappliedDetails, detail) {
			resp.UnappliedDetails = append(resp.UnappliedDetails, detail)
		}
	}
	rejectFlag := func(arg string) wire.RemoteAgentResponse {
		resp.Status, resp.ErrorCode, resp.Error = wire.RemoteStatusError, launchFlagRefused, arg
		resp.Detail = &wire.LaunchFlagRefusalDetail{Arg: arg}
		return resp
	}
	argv, details, rejected := gates.filter(launchArgv)
	for _, detail := range details {
		addUnapplied(detail)
	}
	if rejected != "" {
		return rejectFlag(rejected)
	}

	// 重起和首次启动用同一份程序。
	attempt := func() (*exec.Cmd, *managedCmd, error) {
		return headlessRestart(childCtx, managed, spec.Bin, commandArgs(argv), ephemeralEnv)
	}
	var cmd *exec.Cmd
	var owner *managedCmd
	if managed != nil {
		cmd, owner = managed.Cmd, managed
		cmd.Args = append(cmd.Args, commandArgs(argv)...)
		for key, value := range ephemeralEnv {
			managed.ephemeralEnv = append(managed.ephemeralEnv, key+"="+value)
		}
	} else {
		cmd = agentExecCmd(childCtx, spec.Bin, commandArgs(argv))
	}
	cmd.Dir = runDir

	// 在事件流收到最终结果时就保存它，避免后续输出截断造成丢失。
	//
	// 事后从 r.stdout 里捞有个致命前提：那份 stdout 是完整的。而它不是——内联回传封顶 64KB
	// （maxRemoteOutputBytes，这个封顶本身对：几 MB 输出不该塞进 WS 帧），截断保留**头部**，
	// 而事件流的最终消息在**末尾**。领队调研跑十几条命令就越过 64KB，最终消息必被截掉。
	// 实拍证据：三次调用的 stdoutBytes 都恰好 65605——同一个位置截的。
	//
	// capWriter 的逐行回调不受那个封顶影响，所以在这里边写边抓，多长的事件流都不会丢结果。
	var streamedFinal string
	var streamedCost *float64
	var streamedCostSeen bool
	var grok grokStream
	var onLine func(string)
	if reporter != nil || streamed {
		onLine = func(line string) {
			if reporter != nil {
				reporter.onLine(line)
			}
			if streamed {
				if cost, result := claudeResultCost(vendor, line, true); result {
					streamedCost = cost
					streamedCostSeen = true
				}
				if text, ok := headlessStreamResultLine(vendor, line); ok {
					streamedFinal = text
				}
				if headlessStreamFor(vendor) == headlessStreamGrok {
					grok.onLine(line)
				}
			}
		}
	}
	// 保留执行方在当前轮通过 ask_to_show 登记的调试服务。
	defer l.forgetKeptServingPorts(req.ReqID)
	stallWindow := headlessStallWindow(vendor, req.OutputSchema != "")
	if l.headlessStallWindowForTest > 0 && stallWindow > 0 {
		stallWindow = l.headlessStallWindowForTest
	}
	runOnce := func(c *exec.Cmd, owner *managedCmd, key *runtimeKeyResult) cappedProcResult {
		keyHanded = true
		c.Env = envWithPWD(key.Env, c.Dir) // OpenCode 2.x 按 $PWD 定工作目录，见 proc_env_pwd.go
		key.Env = nil
		defer clearEnvSecret(c)
		release := func() {
			if key.Release != nil {
				key.Release()
			}
		}
		if invocation.promptVia == headlessPromptArgv {
			if code := checkPromptTransport(runtime.GOOS, isCmdShimInvocation(c.Args), c.Args, c.Env...); code != "" {
				release()
				return cappedProcResult{promptError: code}
			}
		}
		var stdin io.WriteCloser
		var inputDone chan bool
		if invocation.promptVia == headlessPromptStdin {
			var pipeErr error
			stdin, pipeErr = c.StdinPipe()
			if pipeErr != nil {
				release()
				return cappedProcResult{startErr: pipeErr}
			}
			defer func() { _ = stdin.Close() }()
			inputDone = make(chan bool, 1)
			c.WaitDelay = 10 * time.Second
		}
		start, wait := func() error { return startRuntimeCommand(c, *key) }, c.Wait
		if owner != nil {
			owner.withRuntimeKey(*key)
			start, wait = owner.Start, owner.Wait
		}
		runCtx, lineFn := childCtx, onLine
		var watch *stallWatch
		if stallWindow > 0 && owner == nil {
			attemptCtx, cancelAttempt := context.WithCancel(childCtx)
			defer cancelAttempt()
			watch = newStallWatch(stallWindow, cancelAttempt)
			defer watch.close()
			runCtx = attemptCtx
			lineFn = func(line string) {
				watch.onLine(line)
				if onLine != nil {
					onLine(line)
				}
			}
		}
		r := runCappedProcessManaged(runCtx, c, time.Until(startDeadline(childCtx)), lineFn, func() []int {
			return l.keptServingPorts(req.ReqID)
		}, func(pid int) {
			if stdin != nil {
				go func() {
					n, err := io.WriteString(stdin, prompt)
					_ = stdin.Close()
					inputDone <- err == nil && n == len(prompt)
				}()
			}
			l.reportContainerRunStarted(req)
			if resp.DSHStarted != nil {
				*resp.DSHStarted = true
			}
			// 这次调用的进程树根：桥 / app 桥回连 socket 时据此核对对端（牵线 SEC-MCPID）。
			if toolSessionKey != "" {
				l.sup.mcpIdentities.bindPID(req.ReqID, pid)
			}
		}, release, start, wait)
		if watch != nil {
			watch.close()
			r.stalled, r.stalledAfterWork = watch.result()
		}
		if stdin != nil && r.startErr == nil {
			_ = stdin.Close()
			if complete := <-inputDone; !complete && !r.timedOut && !r.stalled {
				r.promptError = wire.RemoteAgentErrorPromptShortRead
			}
		}
		return r
	}
	if err := features.waitStart(childCtx); err != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to start agent: " + err.Error()
		resp.ErrorCode = wire.RemoteAgentErrorStartFailed
		return resp
	}
	launchAt := time.Now()
	r := runOnce(cmd, owner, &keyResult)
	flagRetried := false
	for managed == nil && r.exitCode > 0 && !r.timedOut && childCtx.Err() == nil && time.Since(launchAt) <= flagRefusalWindow {
		gate, reason := gates.refused(argv, r.stderrTail)
		if reason == "" {
			break
		}
		addUnapplied(wire.UnappliedDetail{Code: gate.unapplied, Reason: reason})
		if flagRetried || gates.required(gate) || !envBool("KITE_DAEMON_FLAG_REFUSAL_RETRY", true) {
			return rejectFlag(gate.arg)
		}
		// Only a startup argument rejection with no process output can safely restart.
		if strings.TrimSpace(r.stdout) != "" || streamedFinal != "" {
			return rejectFlag(gate.arg)
		}
		flagRetried = true
		argv = removeLaunchFlag(argv, gate)
		attemptKey, ok := l.acquireRemoteAgentKey(childCtx, vendor, processEnv, keyPlan, &resp)
		if !ok {
			return resp
		}
		retry := agentExecCmd(childCtx, spec.Bin, commandArgs(argv))
		retry.Dir = cmd.Dir
		launchAt = time.Now()
		r = runOnce(retry, nil, &attemptKey)
	}
	// 2.x 的服务在启动那一刻被别的启动挤掉（共用数据库的锁），进程一句话都没处理就退出：
	// 这时 prompt 没有被消费，原样再起一次是安全的。三条必须同时成立才重跑：stderr 里是那一句、
	// 退出码非零、stdout 里还没有任何事件（已有事件 = prompt 已被消费，重跑会让它做第二遍）。
	if !flagRetried && r.promptError == "" && features.ownWorkdir() && r.exitCode != 0 &&
		strings.Contains(r.stderr, opencodeServerNotReady) && strings.TrimSpace(r.stdout) == "" &&
		features.waitStart(childCtx) == nil {
		l.log.Info("OpenCode 的服务被并发启动挤掉，prompt 尚未被消费，原样重起一次",
			zap.String("req", req.ReqID), zap.Int("exit", r.exitCode))
		attemptKey, ok := l.acquireRemoteAgentKey(childCtx, vendor, processEnv, keyPlan, &resp)
		if !ok {
			return resp
		}
		retry, retryOwner, err := attempt()
		if err != nil {
			if attemptKey.Release != nil {
				attemptKey.Release()
			}
			return promptFailure(wire.RemoteAgentErrorProcessFailed)
		}
		retry.Dir = cmd.Dir
		r = runOnce(retry, retryOwner, &attemptKey)
	}
	// 结构化输出收不了尾（headless_stall.go）：还没开始干活（只有开场事件、没调过工具）就原样重跑一次，
	// prompt 只是被读了、什么都没做；已经动过手的不重跑，免得同一件事做两遍。
	if !flagRetried && r.promptError == "" && r.stalled && !r.stalledAfterWork && childCtx.Err() == nil {
		l.log.Warn("结构化输出长时间没有任何进展，收掉后原样重跑一次",
			zap.String("req", req.ReqID), zap.String("vendor", vendor),
			zap.Duration("window", stallWindow))
		attemptKey, ok := l.acquireRemoteAgentKey(childCtx, vendor, processEnv, keyPlan, &resp)
		if !ok {
			return resp
		}
		retry, retryOwner, err := attempt()
		if err != nil {
			if attemptKey.Release != nil {
				attemptKey.Release()
			}
			return promptFailure(wire.RemoteAgentErrorProcessFailed)
		}
		retry.Dir = cmd.Dir
		streamedFinal = ""
		streamedCost = nil
		streamedCostSeen = false
		r = runOnce(retry, retryOwner, &attemptKey)
	}
	if r.promptError != "" {
		return promptFailure(r.promptError)
	}
	resp.CostUSD = streamedCost
	if !streamedCostSeen {
		resp.CostUSD = extractAgentCost(vendor, r.stdout)
	}
	if invocation.promptVia == headlessPromptArgv && errors.Is(r.startErr, syscall.E2BIG) {
		return promptFailure(wire.RemoteAgentErrorPromptTransport)
	}
	if r.stalled {
		resp.Status = wire.RemoteStatusError
		resp.ErrorCode = wire.RemoteAgentErrorTimeout
		resp.Error = fmt.Sprintf("agent produced no progress for %s while writing a structured result (进程组已收割)", stallWindow)
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	if r.startErr != nil {
		resp.Status = wire.RemoteStatusError
		resp.Error = "failed to start agent: " + r.startErr.Error()
		resp.ErrorCode = wire.RemoteAgentErrorStartFailed
		var keyErr *runtimeKeyUnavailable
		if errors.As(r.startErr, &keyErr) {
			resp.ErrorCode = wire.RemoteAgentErrorDSHKeyUnavailable
			resp.Error = keyErr.Reason
		} else if errors.Is(r.startErr, errRuntimeMarkerFailed) {
			resp.ErrorCode = "runtime_marker_failed"
			resp.Error = ""
		}
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	if r.timedOut {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("agent delegation timed out after %s (进程组已收割)", timeout)
		resp.ErrorCode = wire.RemoteAgentErrorTimeout
		// 进程超时前可能已经产出最后一条消息。
		//
		// 把已收到的最后一条智能体消息作为 Result 回传，由 relay 决定是否接收。
		// Error 仍只放诊断；Result 里只会是目标进程自己说的话。
		if text, ok := normalizeHeadlessStreamResult(strings.TrimSpace(streamedFinal)); ok {
			resp.Result = text
		}
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	// Grok 退出码 0 不等于成功（工具被拒时整轮取消，照样退 0），成败看结果行，要赶在按退出码判之前。
	if headlessStreamFor(vendor) == headlessStreamGrok {
		return l.finishGrokAgent(req, vendor, resp, r, &grok)
	}
	// agent 的 stdout 才是业务结果通道；stderr 是 CLI 诊断，绝不能在失败时冒充 Result。
	// RC2 的真实 Codex 进程因代理不可达 exit 1、没有 assistant/stdout，但 stderr 非空；
	// 旧逻辑仍回 Status=ok，令上游把基础设施失败误报成 invalid_task_result。
	if r.exitCode != 0 {
		resp.Status = wire.RemoteStatusError
		resp.Error = fmt.Sprintf("agent exited %d without a successful result", r.exitCode)
		resp.ErrorCode = wire.RemoteAgentErrorProcessFailed
		if code := headlessFailureCode(streamed, r.stderr, r.stdout); code != "" {
			resp.ErrorCode = code
		}
		// 把 CLI 输出的失败原因写入诊断。见 remoteAgentDiagnostic。
		if diagnostic := remoteAgentDiagnostic(r.stderr); diagnostic != "" {
			resp.Error += "：" + diagnostic
		}
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	if streamed {
		// 换成事件流之后结果不在老地方了：取错地方会把一整篇事件流当成答复交上去。
		// 边写边抓到的那份优先——它不受 stdout 64KB 封顶影响（见上面 onLine 的注释）；
		// 抓不到时再从收集到的 stdout 里找一遍，兜住「输出很短、没走到回调」这类情形。
		result, ok := normalizeHeadlessStreamResult(streamedFinal)
		if !ok {
			result, ok = headlessStreamResult(vendor, r.stdout)
		}
		if !ok {
			// 无法提取结果时，报告结果缺失，避免把完整 stdout 当作结果。
			//
			// streamed 是我们自己加的 --json / --output-format stream-json，输出必然是逐行事件；
			// 而 extractAgentResult 对 codex 根本没有分支，末尾一句 `return stdout` 会把
			// 「Reading additional input from stdin…」加一整篇 thread.started/turn.started 交上去。
			// 发起方拿到它只会报 `unknown field "type"`——一句与真相无关的话：
			// 真相是**这次调用没有产出最终消息**，而不是它产出的形状不对。
			//
			// 2026-08-24 实验场实拍的代价：领队连着三次撞在这上面、耗掉 662 秒，
			// 每一次都被记成「形状不合法」重试，而重试改变不了「没有结果」这件事。
			resp.Status = wire.RemoteStatusError
			resp.Error = "agent completed without a final message in its event stream"
			resp.ErrorCode = wire.RemoteAgentErrorResultMissing
			// 有的 CLI 把失败写成事件、照样退 0：认得出原因就说原因。
			if code := headlessFailureCode(streamed, r.stderr, r.stdout); code != "" {
				resp.ErrorCode, resp.NoFinalMessage = code, true
			}
			if diagnostic := remoteAgentDiagnostic(r.stderr); diagnostic != "" {
				resp.Error += "：" + diagnostic
			}
			// 头部足够看出这是什么（事件流？一句提示语？空的？），不必灌整篇进日志。
			l.log.Warn("跨机 remote_agent 事件流里没有最终结果",
				zap.String("reqId", req.ReqID), zap.String("vendor", vendor),
				zap.Int("stdoutBytes", len(r.stdout)),
				zap.String("stdoutHead", redact.String(headlessStdoutHead(r.stdout))))
			l.logRemoteAgentFailure(req, vendor, resp.Error, r)
			return resp
		}
		resp.Result = result
	}
	if strings.TrimSpace(resp.Result) == "" {
		resp.Result = extractAgentResult(vendor, r.stdout)
	}
	if strings.TrimSpace(resp.Result) == "" {
		resp.Status = wire.RemoteStatusError
		resp.Error = "agent completed without a stdout result"
		resp.ErrorCode = wire.RemoteAgentErrorResultMissing
		if diagnostic := remoteAgentDiagnostic(r.stderr); diagnostic != "" {
			resp.Error += "：" + diagnostic
		}
		l.logRemoteAgentFailure(req, vendor, resp.Error, r)
		return resp
	}
	resp.Status = wire.RemoteStatusOK
	l.log.Info("跨机 remote_agent 完成", zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID), zap.String("vendor", vendor), zap.Int("exit", r.exitCode))
	return resp
}

// acquireRemoteAgentKey 取这一次尝试的运行密钥，沿用首启的错误码与剩余时间检查。
func (l *RelayLink) acquireRemoteAgentKey(ctx context.Context, vendor string, processEnv []string, plan runtimeKeyPlan, resp *wire.RemoteAgentResponse) (runtimeKeyResult, bool) {
	key := l.runtimeKeys.EnvFor(ctx, vendor, processEnv, headlessRun, plan)
	if key.Code == "" && key.Identity.Source == "key" && time.Until(startDeadline(ctx)) < 10*time.Second {
		key.Code, key.Reason = wire.RemoteAgentErrorDSHKeyUnavailable, "insufficient_runtime"
	}
	if key.Code == "" && ctx.Err() != nil {
		key.Code, key.Reason = wire.RemoteAgentErrorTimeout, "preparation deadline exceeded"
	}
	if key.Code != "" {
		if key.Release != nil {
			key.Release()
		}
		resp.Status, resp.ErrorCode, resp.Error = wire.RemoteStatusError, key.Code, key.Reason
		return runtimeKeyResult{}, false
	}
	return key, true
}

func withoutDeerlightTaskEnv(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		key, _, found := strings.Cut(value, "=")
		if found && (key == "DEERLIGHT_CONTEXT_TOKEN" || key == "DEERLIGHT_WRITE_TOKEN") {
			continue
		}
		out = append(out, value)
	}
	return out
}

// remoteAgentWorkingDir 让 minimal 分类器从一个全新的空目录启动。CLI 参数负责关掉用户级
// 规则／skill／插件；空 cwd 则补上项目级 AGENTS.md / CLAUDE.md 的物理隔离，避免分类阶段仅因
// 落在真实仓库目录就预读整套工程说明。普通执行仍从调用方授权的 workspace 启动。
func remoteAgentWorkingDir(contextPolicy, workspace string) (string, func(), error) {
	if contextPolicy != "minimal" {
		return workspace, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "kite-route-classifier-")
	if err != nil {
		return "", func() {}, err
	}
	return dir, func() { _ = os.RemoveAll(dir) }, nil
}

func (l *RelayLink) registerRemoteAgentCancel(reqID string, cancel context.CancelFunc) bool {
	if reqID == "" {
		return false
	}
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	if l.remoteAgentCancel == nil {
		l.remoteAgentCancel = make(map[string]context.CancelFunc)
	}
	if _, exists := l.remoteAgentCancel[reqID]; exists {
		return false
	}
	l.remoteAgentCancel[reqID] = cancel
	return true
}

func (l *RelayLink) unregisterRemoteAgentCancel(reqID string) {
	l.remoteAgentMu.Lock()
	delete(l.remoteAgentCancel, reqID)
	l.remoteAgentMu.Unlock()
}

// remoteAgentStop 是一次委派的停止开关。收帧时就登记，取消帧先于起进程、甚至先于请求帧到达都不丢。
type remoteAgentStop struct {
	ctx    context.Context
	cancel context.CancelFunc
	write  bool // 能改文件的自动化：连接一断就停
	at     time.Time
}

// remoteAgentStopTTL 是「请求还没到、取消先到」那条记录的保留时长。
const remoteAgentStopTTL = 10 * time.Minute

// remoteAgentStopLocked 取或建一条停止记录；调用方持有 remoteAgentMu。
func (l *RelayLink) remoteAgentStopLocked(reqID string) *remoteAgentStop {
	if stop := l.remoteAgentStops[reqID]; stop != nil {
		return stop
	}
	if l.remoteAgentStops == nil {
		l.remoteAgentStops = make(map[string]*remoteAgentStop)
	}
	for id, old := range l.remoteAgentStops {
		if old.ctx.Err() != nil && time.Since(old.at) > remoteAgentStopTTL {
			delete(l.remoteAgentStops, id)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	stop := &remoteAgentStop{ctx: ctx, cancel: cancel, at: time.Now()}
	l.remoteAgentStops[reqID] = stop
	return stop
}

func (l *RelayLink) admitRemoteAgent(req wire.RemoteAgentRequest) {
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	if req.ReqID != "" {
		l.remoteAgentStopLocked(req.ReqID).write = req.PermissionMode == wire.PermissionModeAutomationWrite
	}
}

// bindRemoteAgentStop 把这次运行接到它的停止开关上；已经叫停的返回 true。
// 开关由 releaseRemoteAgent 在运行结束时关掉并删除。
func (l *RelayLink) bindRemoteAgentStop(reqID string, cancel context.CancelFunc) bool {
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	stop := l.remoteAgentStops[reqID]
	if stop == nil {
		return false
	}
	if stop.ctx.Err() != nil {
		return true
	}
	context.AfterFunc(stop.ctx, cancel)
	return false
}

func (l *RelayLink) releaseRemoteAgent(reqID string) {
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	if _, running := l.remoteAgentCancel[reqID]; running {
		return // 同号的重复请求退出时，不动还在跑的那一次
	}
	if stop := l.remoteAgentStops[reqID]; stop != nil {
		stop.cancel()
		delete(l.remoteAgentStops, reqID)
	}
}

// stopAutomationWrites 在连接断开时停掉所有能改文件的自动化：断线后没人能再叫停它。
func (l *RelayLink) stopAutomationWrites() {
	l.remoteAgentMu.Lock()
	defer l.remoteAgentMu.Unlock()
	for _, stop := range l.remoteAgentStops {
		if stop.write {
			stop.cancel()
		}
	}
}

func (l *RelayLink) cancelRemoteAgent(reqID string) {
	l.remoteAgentMu.Lock()
	cancel := l.remoteAgentCancel[reqID]
	if reqID != "" {
		l.remoteAgentStopLocked(reqID).cancel()
	}
	l.remoteAgentMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// remoteAgentArgv 拼某 vendor 的**一次性非交互 headless 委派** argv 尾（拼在 bin 之后、ExtraArgs 之前）。
//
// 常见 CLI 的非交互入口：
//   - claude ：`-p <prompt> --output-format json` —— 一次性 print，输出单个 JSON（提 result 字段）。
//   - codex  ：`exec <prompt>` —— 非交互执行，结果打到 stdout。
//   - opencode：`run <prompt>` —— 非交互执行，结果打到 stdout。
//
// **安全关键（钉死不可回归）**：此处**绝不含** `--dangerously-skip-permissions` / 任何绕过审批的 flag——
// 使用目标机的权限配置，由目标智能体判定操作是否获准。
//
// codex 两处非绕审批的启动开关（[F 批]）：
//   - `--skip-git-repo-check`：headless `codex exec` 在「非 git 仓且未标信任」目录默认拒跑（回
//     `Not inside a trusted directory`）。云鸢里工作目录合法性由 relay 授权目录 scope 把关，不该再受
//     codex 的 git-repo 启发式二次否决；此 flag 只跳过「是不是项目目录」的本地猜测，**不动 sandbox /
//     审批姿态**（sandbox 仍是 codex 默认 workspace-write + approval never 之外的原生姿态）。
//   - `-c check_for_update_on_startup=false`：抑制启动期「有新版本」交互弹窗——否则一次性委派可能被弹窗
//     吞掉 prompt / 卡住（真机实测，[F 批]）。key 为 codex 官方文档所载配置项，非未知键。
func remoteAgentArgv(vendor, prompt string) ([]string, bool) {
	spec := agentRows[vendor].headless
	if spec == nil || spec.oneShot == nil {
		return nil, false
	}
	return spec.oneShot.argvPrompt(prompt), true
}

func (invocation headlessOneShot) argvPrompt(prompt string) []string {
	if invocation.promptFlag == "" {
		return invocation.withPromptArgs([]string{prompt})
	}
	return invocation.withPromptArgs([]string{invocation.promptFlag, prompt})
}

func (invocation headlessOneShot) withPromptArgs(promptArgs []string) []string {
	args := make([]string, 0, len(invocation.args)+len(promptArgs)+len(invocation.outputArgs))
	args = append(args, invocation.args...)
	args = append(args, promptArgs...)
	return append(args, invocation.outputArgs...)
}

func (invocation headlessOneShot) promptArguments(prompt string) ([]string, func(), error) {
	noop := func() {}
	switch invocation.promptVia {
	case headlessPromptArgv:
		return invocation.argvPrompt(prompt), noop, nil
	case headlessPromptStdin:
		return invocation.withPromptArgs(invocation.stdinArgs), noop, nil
	case headlessPromptFile:
		file, err := os.CreateTemp("", "kite-agent-prompt-*")
		if err != nil {
			return nil, noop, err
		}
		path := file.Name()
		cleanup := func() { _ = os.Remove(path) }
		_, writeErr := io.WriteString(file, prompt)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			cleanup()
			return nil, noop, err
		}
		return invocation.withPromptArgs([]string{invocation.fileFlag, path}), cleanup, nil
	default:
		return nil, noop, errors.New("unknown agent prompt transport")
	}
}

func checkPromptTransport(goos string, shim bool, argv []string, env ...string) string {
	const rejected = wire.RemoteAgentErrorPromptTransport
	switch goos {
	case "linux":
		for _, arg := range argv {
			if len(arg) >= 128*1024 || strings.ContainsRune(arg, '\x00') {
				return rejected
			}
		}
	case "darwin":
		size := 0
		for _, arg := range argv {
			size += len(arg) + 1
		}
		for _, value := range env {
			size += len(value) + 1
		}
		if size > 1024*1024 {
			return rejected
		}
	case "windows":
		if shim {
			if !isCmdShimInvocation(argv) {
				return rejected
			}
			line, err := winCmdShimLine(argv[0], argv[2:])
			if err != nil || len(utf16.Encode([]rune(line))) > 8191 {
				return rejected
			}
			break
		}
		units := 0
		for _, arg := range argv {
			if strings.ContainsRune(arg, '\x00') {
				return rejected
			}
			units += nativeWindowsArgUnits(arg) + 1 // separators plus the final NUL
		}
		if units > 32767 {
			return rejected
		}
	}
	return ""
}

func nativeWindowsArgUnits(arg string) int {
	units := len(utf16.Encode([]rune(arg)))
	quoted := arg == "" || strings.ContainsAny(arg, " \t")
	slashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			slashes++
			continue
		case '"':
			units += slashes + 1
		}
		slashes = 0
	}
	if quoted {
		units += 2 + slashes
	}
	return units
}

// minimalRemoteAgentArgv 把一次性调用收窄成「只看显式 prompt」的轻量分类器。
// 这里只使用已经在本仓 say-hi / quota 隔离链路实测过的官方参数；没有已核实写法的 vendor
// fail closed，绝不嘴上说“不加载 skill”，进程却照常吞完整用户配置。
func minimalRemoteAgentArgv(vendor string, argv []string) ([]string, bool) {
	spec := agentRows[vendor].headless
	if spec == nil || spec.minimalArgs == nil {
		return nil, false
	}
	if len(spec.minimalGlobalArgs) == 0 {
		return append(argv, spec.minimalArgs...), true
	}
	subcommand := spec.argAnchors[headlessArgContext]
	index := slices.Index(argv, subcommand)
	if index < 0 {
		return nil, false
	}
	out := append([]string(nil), argv[:index]...)
	out = append(out, spec.minimalGlobalArgs...)
	out = append(out, argv[index:]...)
	return placeHeadlessArgs(vendor, headlessArgContext, out, spec.minimalArgs, headlessPlacePrefix)
}

// codexNoUpdateCheck 是抑制 codex 启动更新检查的 `-c` 覆盖值（headless 与真 TUI 共用同一常量，
// 一处可改；见 ttySpec codex 注）。
const codexNoUpdateCheck = "check_for_update_on_startup=false"

// resolveRemoteWorkdir 定跨机执行的工作目录（[F 批 workdir]）：发起方显式指定非空 → 用之；否则回落
// 目标机默认工作区。两者都过 validateWorkspace（存在 + 是目录），非法一律诚实报错、不静默落别处。
func (l *RelayLink) resolveRemoteWorkdir(reqWorkdir string, policy *wire.WorkspacePolicy) (string, error) {
	ws := strings.TrimSpace(reqWorkdir)
	if ws == "" {
		ws = l.cfg.Workspace
	}
	return canonicalWorkspaceForCommand(ws, policy)
}

// headlessStdoutHead 取 stdout 头部做诊断样本：一眼看得出这是一篇事件流、一句提示语，还是空的。
const headlessStdoutHeadRunes = 240

func headlessStdoutHead(stdout string) string {
	text := strings.TrimSpace(stdout)
	if text == "" {
		return "(空)"
	}
	// 先遮再截（E4）：这是写日志的诊断样本，值跨在切点上时前半截认不出来。
	text, _ = secretEgressGuard().String(text)
	runes := []rune(text)
	if len(runes) > headlessStdoutHeadRunes {
		return string(runes[:headlessStdoutHeadRunes]) + "…"
	}
	return text
}

// extractAgentResult 从 headless 输出提「最终结果文本」：claude `--output-format json` 是单个 JSON
// 对象（取其 `result` 最终消息）；codex/opencode 无结构化 json，直接回 stdout（trim）。
// stderr 始终是诊断通道，不能作为业务结果回传。
// copilotModelBanner 是 copilot 自动挑模型（Copilot Fusion，free 档默认）时打在答复前的一段说明。
// 1.0.106 实测（2026-11-06，ubuntu，free 档）：stdout 依次是「 ● Copilot Fusion selected <模型> because
// it was the best choice out of the models\n   available in your plan.」、一个空行、答复本身。
// 原先核实的形态是「stdout 只有答复本身」，这段说明让领队取回的计划解析失败。
const copilotModelBanner = "● Copilot Fusion selected "

// stripCopilotModelBanner 只剥掉开头那段已核实的模型说明（到第一个空行为止），其余原样保留。
func stripCopilotModelBanner(stdout string) string {
	trimmed := strings.TrimLeft(stdout, " \t\r\n")
	if !strings.HasPrefix(trimmed, copilotModelBanner) {
		return stdout
	}
	if i := strings.Index(trimmed, "\n\n"); i >= 0 {
		return trimmed[i+2:]
	}
	return ""
}

func extractAssistantHistory(stdout string) string {
	var history []struct {
		Type    string
		Role    string
		Outcome struct {
			Type  string
			Cause string
		}
		Content []struct {
			Type string
			Text string
		}
	}
	if json.Unmarshal([]byte(stdout), &history) != nil {
		return ""
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.Type != "message" || (msg.Role != "" && msg.Role != "assistant") ||
			(msg.Outcome.Type == "discarded" && msg.Outcome.Cause != "interrupt") {
			continue
		}
		var text []string
		for _, block := range msg.Content {
			if block.Type == "text" {
				text = append(text, block.Text)
			}
		}
		if result := strings.TrimSpace(strings.Join(text, "\n\n")); result != "" {
			return result
		}
	}
	return ""
}

func extractAgentResult(vendor, stdout string) string {
	// 🔴 codebuddy 的 `--output-format json` **不是**单个对象，是整场消息流的**数组**；
	// 带 --json-schema 时结构化结果落在末元素的 structured_output，result 字段是空串
	// （CodeBuddy 2.137.1）。直接回传 stdout 会把事件数组当作结果，
	// 导致上游的结构校验失败。
	spec := agentRows[vendor].headless
	if spec == nil {
		return strings.TrimSpace(stdout)
	}
	switch spec.resultShape {
	case resultCodeBuddyJSON, resultJSONList:
		if result, ok := extractCodeBuddyResult(stdout); ok {
			return result
		}
	case resultClaudeJSON:
		var r struct {
			Result           string          `json:"result"`
			StructuredOutput json.RawMessage `json:"structured_output"`
		}
		if json.Unmarshal([]byte(stdout), &r) == nil && strings.TrimSpace(r.Result) == "" &&
			len(r.StructuredOutput) > 0 && string(r.StructuredOutput) != "null" {
			// 带 schema 跑时 result 与 structured_output 同时有值；只有前者空了才回落后者，
			// 免得平时的自由文本答复被这条兜底改写。
			return string(r.StructuredOutput)
		}
		if json.Unmarshal([]byte(stdout), &r) == nil && strings.TrimSpace(r.Result) != "" {
			result := strings.TrimSpace(r.Result)
			// Claude 2.1.215 can acknowledge a successful MCP write in prose and then place the
			// requested sole result object in one json fence. Keep the agent-facing prompt strict,
			// but normalize this one observed serializer shape before the relay's fail-closed schema
			// validation. Multiple/invalid fences remain untouched and are rejected upstream.
			if candidate, ok := unwrapSingleJSONFence(result, true); ok {
				return candidate
			}
			return result
		}
	case resultCopilotBanner:
		stdout = stripCopilotModelBanner(stdout)
	case resultAssistantHistory:
		if result := extractAssistantHistory(stdout); result != "" {
			return result
		}
	case resultOpenCodeFence:
		trimmed := strings.TrimSpace(stdout)
		if candidate, ok := unwrapSingleJSONFence(trimmed, false); ok {
			return candidate
		}
	}
	return strings.TrimSpace(stdout)
}

// extractCodeBuddyResult 从 codebuddy 的事件数组里取最终结果。
//
// 形态（2.137.1 实测）：stdout 是一个 JSON 数组，最后一个 type=result 的元素带
// `result`（自由文本）与 `structured_output`（给了 --json-schema 时的结构化结果）。
// 给了 schema 时 result 是空串——所以 structured_output 优先。
func extractCodeBuddyResult(stdout string) (string, bool) {
	var events []struct {
		Type             string          `json:"type"`
		Result           string          `json:"result"`
		StructuredOutput json.RawMessage `json:"structured_output"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &events); err != nil {
		return "", false
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "result" {
			continue
		}
		if raw := events[i].StructuredOutput; len(raw) > 0 && string(raw) != "null" {
			return string(raw), true
		}
		if text := strings.TrimSpace(events[i].Result); text != "" {
			if candidate, ok := unwrapSingleJSONFence(text, true); ok {
				return candidate, true
			}
			return text, true
		}
	}
	return "", false
}

func unwrapSingleJSONFence(value string, allowSurroundingText bool) (string, bool) {
	trimmed := strings.TrimSpace(value)
	const open = "```json\n"
	if strings.Count(trimmed, "```") != 2 {
		return "", false
	}
	start := strings.Index(trimmed, open)
	if start < 0 {
		return "", false
	}
	bodyStart := start + len(open)
	endOffset := strings.Index(trimmed[bodyStart:], "\n```")
	if endOffset < 0 {
		return "", false
	}
	end := bodyStart + endOffset
	if !allowSurroundingText &&
		(strings.TrimSpace(trimmed[:start]) != "" || strings.TrimSpace(trimmed[end+len("\n```"):]) != "") {
		return "", false
	}
	candidate := strings.TrimSpace(trimmed[bodyStart:end])
	if !json.Valid([]byte(candidate)) {
		return "", false
	}
	return candidate, true
}

// remoteExecTimeout 据发起方 TimeoutMs 算目标机侧执行超时：未带（≤0）→ 默认；带 → 用之，但封顶 maxTimeout。
func remoteExecTimeout(reqMs int64) time.Duration {
	d := remoteExecDefaultTimeout
	if reqMs >= remoteExecMaxTimeout.Milliseconds() {
		return remoteExecMaxTimeout
	}
	if reqMs > 0 {
		d = time.Duration(reqMs) * time.Millisecond
	}
	if d > remoteExecMaxTimeout {
		d = remoteExecMaxTimeout
	}
	return d
}

func remoteExecArgvTimeout(reqMs int64) time.Duration {
	d := remoteExecDefaultTimeout
	if reqMs >= remoteExecArgvMaxTimeout.Milliseconds() {
		return remoteExecArgvMaxTimeout
	}
	if reqMs > 0 {
		d = time.Duration(reqMs) * time.Millisecond
	}
	if d > remoteExecArgvMaxTimeout {
		d = remoteExecArgvMaxTimeout
	}
	return d
}

// shellExecArgv 拼「登录 shell 跑一条命令」的 argv（不含 shell 本身）。按 shell 基名选 flag：
//   - cmd.exe          → `/c <command>`
//   - powershell / pwsh → `-NoProfile -Command <command>`
//   - 其余（类 Unix sh/bash/zsh…）→ `-c <command>`
//
// 类 Unix 用 `-c`（而非 `-lc`）：可预测的干净 stdout，不受登录 profile 打印的 banner/MOTD 污染回传结果。
func shellExecArgv(shellBin, command string) []string {
	// 手动取基名：兼容两种分隔符（`/`、`\`），不依赖 filepath.Base 的宿主 OS 语义
	// （Linux 上跑 Windows 路径判定也需正确，便于跨平台测试）。
	low := strings.ToLower(shellBin)
	if i := strings.LastIndexAny(low, `/\`); i >= 0 {
		low = low[i+1:]
	}
	switch {
	case strings.HasPrefix(low, "cmd"):
		return []string{"/c", command}
	case strings.HasPrefix(low, "powershell"), strings.HasPrefix(low, "pwsh"):
		return []string{"-NoProfile", "-Command", command}
	default:
		return []string{"-c", command}
	}
}

// cappedProcResult 是一次带超时 + 组杀 + 输出封顶的子进程执行结果。
type cappedProcResult struct {
	promptError      string
	stdout           string
	stderr           string
	stderrTail       string
	exitCode         int  // 正常退出码；被信号杀 / 未取到时为 -1
	timedOut         bool // 是否因超时被组杀收割
	startErr         error
	outputIncomplete bool
	cancelled        bool
	// stalled：结构化输出长时间没有任何事件，被看门狗收掉（headless_stall.go）；
	// stalledAfterWork：收掉之前已经开始干活（出现过 item.* 事件），不能原样重跑。
	stalled          bool
	stalledAfterWork bool
}

// runCappedProcess 起一个子进程并：捕获封顶后的 stdout/stderr；到 timeout 或 ctx 取消时**进程组**
// 先发 SIGTERM，宽限期后发 SIGKILL，避免遗留子进程。返回退出码和超时状态。
//
// 调用方须已备好 cmd（bin/args/Dir/env）；本函数接管 Stdout/Stderr（capWriter）+ 进程组标志 + 生命周期。
func runCappedProcess(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, managed ...*managedCmd) cappedProcResult {
	return runCappedProcessStreaming(ctx, cmd, timeout, nil, managed...)
}

// runCappedProcessStreaming 与 runCappedProcess 相同，但把 stdout 的每一行同时交给 onLine
// 用于回传事件流进度。onLine 为 nil 时等同于 runCappedProcess。
func runCappedProcessStreaming(
	ctx context.Context,
	cmd *exec.Cmd,
	timeout time.Duration,
	onLine func(string),
	managed ...*managedCmd,
) cappedProcResult {
	return runCappedProcessSparing(ctx, cmd, timeout, onLine, nil, managed...)
}

// runCappedProcessSparing 与 runCappedProcessStreaming 相同，但收割那一刻问一次 spare：
// 保留指定端口上的监听进程，见 proc_reap_spare.go。spare 为 nil 或返回空集时，
// 终止整个进程组。
func runCappedProcessSparing(
	ctx context.Context,
	cmd *exec.Cmd,
	timeout time.Duration,
	onLine func(string),
	spare func() []int,
	managed ...*managedCmd,
) cappedProcResult {
	return runCappedProcessNotify(ctx, cmd, timeout, onLine, spare, nil, managed...)
}

// runCappedProcessNotify 同 runCappedProcessSparing，另在进程刚起来、尚未读任何输出时回调一次 onStart(pid)：
// 一次性调用据此把进程 PID 登记给 MCP 身份表，桥连回 socket 时才能核对它在这次调用的进程树内
// （牵线 SEC-MCPID）。onStart 为 nil 时逐字等同 runCappedProcessSparing。
func runCappedProcessNotify(
	ctx context.Context,
	cmd *exec.Cmd,
	timeout time.Duration,
	onLine func(string),
	spare func() []int,
	onStart func(pid int),
	managed ...*managedCmd,
) cappedProcResult {
	if len(managed) > 0 && managed[0] != nil {
		owner := managed[0]
		defer func() { _ = owner.closeResolutionLock() }()
		return runCappedProcessManaged(ctx, cmd, timeout, onLine, spare, onStart, nil, owner.Start, owner.Wait)
	}
	return runCappedProcessManaged(ctx, cmd, timeout, onLine, spare, onStart, nil)
}

func runCappedProcessManaged(ctx context.Context, cmd *exec.Cmd, timeout time.Duration, onLine func(string), spare func() []int, onStart func(int), onReaped func(), start ...func() error) cappedProcResult {
	outW := capwriter.New(maxRemoteOutputBytes, onLine)
	errW := capwriter.New(maxRemoteOutputBytes, nil)
	errTail := &codexTailBuffer{}
	outGuard, errGuard := newRuntimeGuardWriter(outW), newRuntimeGuardWriter(io.MultiWriter(errW, errTail))
	cmd.Stdout = outGuard
	cmd.Stderr = errGuard
	setProcGroup(cmd) // 平台相关：Unix Setpgid（子进程自成组，可 kill(-pgid) 整组收割）/ Windows CREATE_NEW_PROCESS_GROUP

	var startErr error
	if len(start) > 0 {
		startErr = start[0]()
	} else {
		startErr = cmd.Start()
	}
	clearEnvSecret(cmd)
	if startErr != nil {
		if onReaped != nil {
			onReaped()
		}
		return cappedProcResult{exitCode: -1, startErr: startErr}
	}
	if onStart != nil && cmd.Process != nil {
		onStart(cmd.Process.Pid)
	}

	done := make(chan struct{})
	var timedOut atomic.Bool
	// 宽限在 spawn 前快照成局部值：收割 goroutine 可比本函数活得久，若在 goroutine 里读包级变量，
	// 会与测试的桩恢复写形成数据竞争（-race 门禁抓过）；快照读发生在调用方同步路径上，天然有序。
	killGrace := remoteProcKillGrace
	go func() {
		select {
		case <-done:
			return // 正常结束：不发信号
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				timedOut.Store(true)
			}
			// daemon 关停 / 上层取消：组杀收割（防孤儿）。不算「超时」，由调用方按 ctx.Err 诚实归因。
		case <-time.After(timeout):
			timedOut.Store(true)
		}
		// 组杀收割：先 SIGTERM 整个进程组给宽限自清，宽限内没退再 SIGKILL 强收（治 SIGTERM-ignoring 子进程孤儿）。
		var spared []int
		if spare != nil {
			spared = spare()
		}
		termProcGroupSparing(cmd, spared)
		select {
		case <-done:
		case <-time.After(killGrace):
			killProcGroupSparing(cmd, spared)
		}
	}()

	// Wait 放 goroutine：正常路径它秒回；但 [B10 真机验] 孙进程逃出进程组 + 继承 stdout 管道时，os/exec 的
	// io-copy 读不到 EOF → Wait 无界阻塞。主流程不被无界拖住（否则 daemon 迟迟不回响应 → relay 2min 兜底）。
	waitCh := make(chan error, 1)
	wait := cmd.Wait
	if len(start) > 1 {
		wait = start[1]
	}
	go func() {
		err := wait()
		outGuard.Close()
		errGuard.Close()
		if onReaped != nil {
			onReaped()
		}
		waitCh <- err
	}()

	var waitErr error
	hardTimer := time.NewTimer(timeout + killGrace + remoteReapHardSlack)
	defer hardTimer.Stop()
	select {
	case waitErr = <-waitCh:
		// 正常退出 / 被组杀收割后 Wait 返回（含被 SIGKILL 的进程组内子进程，stdout 管道随之关闭）。
	case <-ctx.Done():
		// Explicit cancellation must not inherit the original (possibly one-hour) task timeout.
		// Give the process-group reaper only its bounded grace/slack window.
		select {
		case waitErr = <-waitCh:
		case <-time.After(killGrace + remoteReapHardSlack):
			timedOut.Store(true)
		}
	case <-hardTimer.C:
		// 组杀（SIGKILL）已发但 Wait 仍未返回——极可能有孙进程逃出进程组、继承 stdout 管道致 io-copy 不 EOF。
		// 诚实按超时返回已捕获输出（capWriter 加锁并发安全），不把 daemon 拖死等一个逃逸孤儿。
		timedOut.Store(true)
	}
	// 预算到点时 Go 自己的 CommandContext 也会同时杀进程，Wait 可能先于上面收割 goroutine 的 timedOut.Store 返回
	// （机器忙时窗口会拉大，同一用例在整包并发里偶发被判成 process_failed）。进程是被信号杀掉的（waitErr != nil）
	// 且预算已经到期，就是被预算收割：按超时归因，不依赖两个 goroutine 谁先跑。
	if waitErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		timedOut.Store(true)
	}
	close(done)

	return cappedProcResult{
		stdout:     outW.String(),
		stderr:     errW.String(),
		stderrTail: errTail.String(),
		exitCode:   exitCodeOf(waitErr), // 逃逸孤儿路径 waitErr=nil → exitCode 0；但 timedOut=true 已诚实标错
		timedOut:   timedOut.Load(),
	}
}

// exitCodeOf 从 cmd.Wait() 的 err 取退出码：nil=0；ExitError=其退出码；被信号杀 / 其它=-1。
func exitCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// remoteAgentDiagnosticRunes 是回传给发起方的 stderr 摘要上限。
//
// 够放下一条 CLI 报错（含 API 打回的那段 JSON），又不至于把整篇启动日志搬回 relay。
const remoteAgentDiagnosticRunes = 600

// remoteAgentSecretPattern 屏蔽 stderr 里可能出现的凭据形态。
//
// CLI 的诊断输出正常不打凭据，但这段文本会一路走到 relay 的调用记录与审计里，
// 而治理红线写明「证据引用不得包含可复用凭据」——所以不赌它不打，先掩掉再说。
var remoteAgentSecretPattern = regexp.MustCompile(
	`(?i)(sk-[A-Za-z0-9_-]{8,}|bearer\s+[A-Za-z0-9._-]{8,}|eyJ[A-Za-z0-9._-]{16,}|gh[pousr]_[A-Za-z0-9]{16,})`,
)

// remoteAgentDiagnostic 从 CLI 的 stderr 里取一段能诊断的尾巴。
//
// 保留 CLI 输出的具体失败原因，例如 invalid_json_schema，
// 便于从响应和日志里定位问题。
//
// stderr 始终是诊断通道：它只进错误文本与日志，绝不冒充 Result（那条边界见 extractAgentResult 注）。
func remoteAgentDiagnostic(stderr string) string {
	trimmed := strings.TrimSpace(stderr)
	if trimmed == "" {
		return ""
	}
	trimmed = remoteAgentSecretPattern.ReplaceAllString(trimmed, "[已隐去]")
	// 一行化：CLI 的多行诊断进日志字段与错误文本时，换行只会把它切碎。
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	// 取尾巴——失败原因通常打在最后一段。按 rune 截，不切坏多字节字符。
	if runes := []rune(trimmed); len(runes) > remoteAgentDiagnosticRunes {
		trimmed = "…" + string(runes[len(runes)-remoteAgentDiagnosticRunes:])
	}
	return trimmed
}

// headlessFailureCode 从 CLI 自己的失败输出里认出原因类别；认不出回空。
// 宁可不认，不要认错：认错会不再重试，还让用户去登录。所以只看事件流的家——别家的 stdout 是模型正文，
// 也判断不了它有没有开始干活。事件流里只看错误事件的说明字段；stderr 混着工具进度和命令原文，
// 只在没有错误事件、也还没有任何模型或工具事件时才看。
func headlessFailureCode(streamed bool, stderr, stdout string) string {
	if !streamed {
		return ""
	}
	var reported []string
	working := false
	for line := range strings.SplitSeq(stdout, "\n") {
		var event struct {
			Type    string          `json:"type"`
			IsError bool            `json:"is_error"`
			Error   json.RawMessage `json:"error"`
			Message json.RawMessage `json:"message"`
			Result  json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		switch {
		case event.Type == "error" || event.Type == "turn.failed" || event.IsError && event.Type == "result":
			reported = append(reported, string(event.Error), string(event.Message), string(event.Result))
		case event.Type != "system" && event.Type != "thread.started" && event.Type != "turn.started":
			working = true
		}
	}
	text := strings.Join(reported, " ")
	if len(reported) == 0 {
		if working {
			return ""
		}
		text = remoteAgentDiagnostic(stderr)
	}
	switch classifySayHiFailureText(strings.ToLower(text)).errorCode {
	case wire.AgentSayHiErrorUnsafeCLIVersion:
		return wire.RemoteAgentErrorVersionUnsupported
	case wire.AgentSayHiErrorAgentNotLoggedIn:
		return wire.RemoteAgentErrorLoginRequired
	case wire.AgentSayHiErrorQuotaExhausted:
		return wire.RemoteAgentErrorQuotaExhausted
	case wire.AgentSayHiErrorAgentUnavailable:
		return wire.RemoteAgentErrorUnreachable
	}
	return ""
}

// logRemoteAgentFailure 让失败在目标机上留痕。
//
// 成功路径一直有 Info，失败路径一行都没有——于是「这台机上到底有没有跑过、为什么没跑成」
// 只能靠发起方的记录反推。诊断只进日志与错误文本，不进业务结果。
func (l *RelayLink) logRemoteAgentFailure(
	req wire.RemoteAgentRequest,
	vendor, reason string,
	r cappedProcResult,
) {
	l.log.Warn("跨机 remote_agent 失败",
		zap.String("origin", req.OriginMachineID),
		zap.String("reqId", req.ReqID),
		zap.String("vendor", vendor),
		zap.Int("exit", r.exitCode),
		zap.Bool("timedOut", r.timedOut),
		zap.String("reason", reason),
	)
}

// stageRemoteAgentImages 把随本次调用下发的图取回来，落到目标工作区的 .kite-uploads/。
//
// 🔴 与会话贴图落的是同一个地方（同一套沙箱、同一份 .gitignore、同一条 TTL 清理），
// 不另起一套：那里已经处理过路径穿越、重名覆盖与体积回收，重写一遍只会多一处出错的地方。
//
// 返回 (落地路径, 是否整批都拿到了)。**取不回来不是这次调用的失败**——用户贴图是为了把话
// 说清楚，图没到只是这一项没生效；活照做，由调用方把它写进 UnappliedOptions 如实回报。
func (l *RelayLink) stageRemoteAgentImages(
	req wire.RemoteAgentRequest,
	workspace string,
) ([]string, bool) {
	if len(req.Images) == 0 {
		return nil, true
	}
	if workspace == "" {
		l.log.Warn("跨机调用带了图但没有工作区可落地", zap.String("reqId", req.ReqID))
		return nil, false
	}
	dir, err := resolveInWorkspace(workspace, ".kite-uploads")
	if err != nil {
		l.log.Warn("跨机调用的图落地目录不可用", zap.String("reqId", req.ReqID), zap.Error(err))
		return nil, false
	}
	if err := prepareUploadDirectory(dir); err != nil {
		return nil, false
	}
	paths := make([]string, 0, len(req.Images))
	applied := true
	for _, image := range req.Images {
		if image.GetURL == "" {
			applied = false
			continue
		}
		data, err := l.httpGetURL(image.GetURL)
		if err != nil {
			l.log.Warn("跨机调用的图取不回来", zap.String("reqId", req.ReqID), zap.Error(err))
			applied = false
			continue
		}
		mime := image.Mime
		base, ext := safeAttachName(image.Name, mime)
		f, err := os.CreateTemp(dir, base+"-*"+ext)
		if err != nil {
			l.log.Warn("跨机调用的图写不下去", zap.String("reqId", req.ReqID), zap.Error(err))
			applied = false
			continue
		}
		path := f.Name()
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			l.log.Warn("跨机调用的图写不完整", zap.String("reqId", req.ReqID), zap.Error(err))
			applied = false
			continue
		}
		if err := f.Close(); err != nil {
			applied = false
			continue
		}
		paths = append(paths, path)
	}
	return paths, applied
}

// capWriter preserves existing daemon construction while sharing the bounded writer.
type capWriter struct {
	limit  int
	onLine func(string)
	once   sync.Once
	writer *capwriter.Writer
}

func (w *capWriter) shared() *capwriter.Writer {
	w.once.Do(func() { w.writer = capwriter.New(w.limit, w.onLine) })
	return w.writer
}
func (w *capWriter) Write(p []byte) (int, error) { return w.shared().Write(p) }
func (w *capWriter) String() string              { return w.shared().String() }

func (l *RelayLink) maxRemoteAgentSeconds() int64 {
	if l.cfg.ContainerMode {
		return 7200
	}
	return 3600
}
