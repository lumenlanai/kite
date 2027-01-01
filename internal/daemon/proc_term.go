package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/termmark"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// termSession 是「真·交互 TUI 进 PTY」会话承载：在 adapter.Session 之上多两手
// 裸字节通道——WriteInput（web 按键写进 PTY stdin）+ Resize（pty.Setsize）。
//
// 它**不解析任何协议**（不像 stream-json adapter 把输出翻成 turn.delta/tool.call/...），只把 PTY
// 渲染好的字节经 term.output 上行、把下行 term.input 字节写进 PTY——三家 agent 的原生 TUI 体验
// （斜杠命令 / shift+Tab 模式 / effort / 审批）全由各自 TUI 原生提供，kite 一概不重造。
//
// 平台分裂：真实 PTY 实现 newTermSession 在 proc_pty.go（!windows，用
// creack/pty + Setpgid 进程组）；Windows 暂占位返回错误（proc_pty_windows.go）——故本接口在无 tag
// 文件声明，supervisor 经接口/类型断言调用，保证 daemon 跨平台仍编译。
type termSession interface {
	adapter.Session
	// WriteInput 把按键 / 粘贴字节写进 PTY stdin。
	WriteInput(data []byte) error
	// Resize 调整 PTY 窗口尺寸（cols 列 / rows 行），agent 收 SIGWINCH 重排。
	Resize(cols, rows uint16) error
	// Snapshot 返回当前终端回滚缓冲（scrollback ring 的拷贝）+ 截止处的 term.output 序号
	// （web 重连/点开时一次性重放补屏，LastSeq 供 web 对后续 live 帧去重）。
	// cols/rows= 快照渲染时刻 VT 模拟器（=PTY）行列，与字节在 emuMu 下
	// 原子取得；0 = 尺寸未知（裸 ring 兜底路），web 回落「fit 后直写」现行为。
	Snapshot() (data []byte, lastSeq int64, cols, rows uint16)
	// AttachFile 把 web 上传的图片/文件落到 <workspace>/.kite-uploads/<name>、把绝对路径注入 PTY stdin
	// 返回落地的绝对路径（供日志）。
	AttachFile(mime, name string, data []byte) (string, error)
	// ComposeDraft 把一整条草稿（正文 + 几个附件）填进输入行，**不提交**。
	// 与 AttachFile 的区别：它一次管一整条、会先换行把草稿与用户已敲的内容分开，且正文与附件同批写入。
	ComposeDraft(text string, attachments []composeAttachment, leadingNewline bool) error
	// AttachFileRef 把 workspace 内**已存在**的文件/目录引用注入 PTY 输入行。
	// 与 AttachFile 区分：不收字节、不落临时文件——拖拽 workspace 已有路径时只需注入引用。root 为会话
	// workspace 绝对路径（relay scope 锚），relPath 为其内相对路径；daemon 侧过同款沙箱解析（防穿越/逃逸）
	// 后调 ttySpec.formatFileRef 按 vendor 注入（裸路径 / @）。返回注入的引用路径（供日志）。
	AttachFileRef(root, relPath string) (string, error)
	// SelectMenu 把 web 的菜单点选翻译成裸字节注入 PTY：编号菜单发数字+回车；箭头菜单据当前
	// 高亮位发若干方向键+回车。注入前重探校验 menuID（防对已变更/消失的菜单误注）。
	SelectMenu(menuID string, optIndex int) error
}

// newTermSession 起一个真·交互 TUI 会话（裸 bin 进 PTY）。平台特定实现：
//   - !windows（proc_pty.go）：creack/pty 真 PTY + Setpgid 进程组 + 输出泵。
//   - windows（proc_pty_windows.go）：M0 暂未支持，返回错误（诚实拒绝，红线 G1 不伪装）。
//
// 不设 cmd.Env 覆盖（继承宿主 HOME → ~/.claude 订阅态）、绝不注入 ANTHROPIC_API_KEY——保「与本地
// 敲 claude 同一订阅计费口径」。tty 携带该 vendor 的三处 TUI 差异（中断键 /
// 文件引用语法 / 裸启动参数），由 ptySession 在 Stop/AttachFile 中据此分流。
var newTermSession func(
	p *ProcSupervisor, sessionID string, tty ttySpec, bin string, args []string, workspace string, extraEnv []string, cols, rows uint16,
) (termSession, error)

// initial prompt readiness —— 首条任务不能按墙钟盲投。Codex/Claude 的冷启动耗时会随机器、版本和
// 登录态变化；过早写进 PTY 的字节可能随后被 TUI 初始化清屏吃掉。先等到 PTY 真有输出，再等一小段
// 静默窗确认首屏落定；极端无输出实现最多等 30s 后兜底投递，避免永久悬空。
const (
	initialPromptPollInterval = 100 * time.Millisecond
	initialPromptSettleWindow = 500 * time.Millisecond
	initialPromptMaxWait      = 30 * time.Second
)

type termOutputSequencer interface {
	outputSeq() int64
}

func termSessionOutputSeq(s termSession) int64 {
	if sequencer, ok := s.(termOutputSequencer); ok {
		return sequencer.outputSeq()
	}
	_, seq, _, _ := s.Snapshot()
	return seq
}

func (p *ProcSupervisor) deliverInitialPrompt(sessionID string, expected termSession, text string) {
	if !p.promptOrder.submit(sessionID, true, func() {
		p.mu.Lock()
		current := p.sessions[sessionID]
		p.mu.Unlock()
		if current == nil || current != expected {
			return
		}
		if err := p.withTUIInputEpoch(sessionID, expected, func() error {
			err := current.Prompt(wire.SessionPrompt{SessionID: sessionID, Text: text})
			if err == nil && text != "" {
				p.armOpencodeEffortReadbackDeadline(sessionID, current)
			}
			return err
		}); err != nil {
			p.log.Warn("TUI 首条任务投递失败", zap.String("session", sessionID), zap.Error(err))
			p.emitSessionError(sessionID, "initial_prompt_failed", "首条任务未能发送到终端："+err.Error(), "")
		}
	}) {
		// 首条任务进不了队就是没送到：这是会话级错误，照实报，不能当成普通输入失败吞掉。
		p.emitSessionError(sessionID, "initial_prompt_failed", "首条任务未能发送到终端：输入排队已满", "")
	}
}

// sendInitialPromptWhenReady 只对这一把已登记的 PTY 投递一次；同 sessionID 若已被替换/结束则直接退出，
// 绝不把旧启动意图误敲进新进程。Prompt 返回错误时上报 session.error，让领队启动失败可见、可诊断。
func (p *ProcSupervisor) sendInitialPromptWhenReady(sessionID string, expected termSession, text string) {
	p.whenInitialPromptReady(sessionID, expected, func() { p.deliverInitialPrompt(sessionID, expected, text) })
}

func (p *ProcSupervisor) whenInitialPromptReady(sessionID string, expected termSession, ready func()) {
	ticker := time.NewTicker(initialPromptPollInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(initialPromptMaxWait)
	defer deadline.Stop()

	var lastSeq int64
	var stableSince time.Time
	for {
		p.mu.Lock()
		current := p.sessions[sessionID]
		p.mu.Unlock()
		if current == nil || current != expected {
			return
		}

		now := time.Now()
		seq := termSessionOutputSeq(expected)
		if seq > 0 {
			if seq != lastSeq {
				lastSeq = seq
				stableSince = now
			} else if !stableSince.IsZero() && now.Sub(stableSince) >= initialPromptSettleWindow {
				ready()
				return
			}
		}

		select {
		case <-p.ctx.Done():
			return
		case <-deadline.C:
			ready()
			return
		case <-ticker.C:
		}
	}
}

// spawnPTYSession 起一个真 TUI 会话并登记：经 newTermSession 把裸 bin 跑进 PTY，
// 挂回 sessions map 复用 ProcSupervisor 生命周期（Stop/Kill/CloseAll），emit session.started(TUI=true)。
//
// spawnSession 将非 ACP 的交互会话交给此处。初始尺寸以 80x24 兜底，
// web TerminalView 挂载后立即发 term.resize 校正真实尺寸。
//
// resumeKey：非空时按 vendor 原生 resume argv 重挂已有会话（daemon 重启续接）；
// 空则新建。cols/rows 让 daemon 重启重挂时恢复上次尺寸（持久化里带）。
// kiteMCPBridgeArgs 生成这条 PTY 会话的 kite MCP 桥参数。
//
// 🔴 整理记忆的那场会话拿**记忆档**，与自动那条一次性调用同一份工具面。
//
// 2026-08-25 生产实况：它手上有 kite_start_action，读不完的归档就被它外包成了一场
// 用户没发起的行动——占并发额度、按用户订阅计费，而用户既没点过，也不知道那是谁起的，
// 只能当故障停掉。工具面按用途收窄是第一道门；relay 对 start_action 的终判是第二道
// （清单不是闸门：模型可以凭训练记忆直接叫工具名，两道都要有）。
func kiteMCPBridgeArgs(socketPath, sessionID, purpose string) []string {
	args := []string{"mcp-stdio", "--socket", socketPath, "--session", sessionID}
	if profile := kiteBridgeToolProfile(purpose); profile != "" {
		args = append(args, "--profile", profile)
	}
	return args
}

// kiteBridgeToolProfile 是这类会话的桥应当绑定的工具档：记忆整理拿记忆档，其余是既有会话工具面（空）。
// 它同时是 daemon 登记进身份表的值——hello 自报的档与之不符就拒绝（牵线 SEC-MCPID）。
func kiteBridgeToolProfile(purpose string) string {
	if purpose == wire.SessionPurposeMemoryGovern {
		return wire.ToolProfileMemory
	}
	return ""
}

func (p *ProcSupervisor) spawnPTYSession(sessionID string, spec AgentSpec, meta sessionMeta, emitStarted bool, resumeKey string, cols, rows uint16) error {
	meta.finished = make(chan struct{})
	row, _ := rowFor(meta.vendor)
	if row.carrier == carrierACP {
		return errors.New(wire.DSHUpdateRequired)
	}
	// 受管的家：起 TUI 前解析云鸢装的那份的绝对入口并钉住它的版本目录（存活引用），后面的版本探测与启动都用它；
	// 没点过受管或受管那份准备不好，就照旧用电脑上自己装的那份。钉子归会话 goroutine，进程退出后才释放。
	managedSpec, ptyPrefix, termPin, pinErr := pinManagedTermLaunch(p.ctx, meta.vendor, spec)
	if pinErr != nil {
		return fmt.Errorf("managed agent runtime unavailable: %w", pinErr)
	}
	spec = managedSpec
	defer func() { termPin.release() }()

	// 从决定起这一刻到登记完（或起不来），会话「在起」：这期间到的送达只等，不判 ended（C21 R1）。
	defer p.markStarting(sessionID)()
	if err := p.prepareSessionApps(sessionID, &meta); err != nil {
		return err
	}
	p.forgetRuntimeObservation(sessionID)
	// sessionMeta 会被部分重启路径整份复制；注入资产只属于上一把子进程，绝不能沿用到新 spawn。
	meta.mcpConfigPath = ""
	meta.mcpConfigDir = ""
	meta.permissionConfigPath = ""
	permissionProfileTransferred := false
	defer func() {
		if !permissionProfileTransferred && meta.permissionConfigPath != "" {
			_ = os.Remove(meta.permissionConfigPath)
		}
	}()
	meta.mcpIdentity = nil
	meta.releaseHub = nil
	meta.completionTempPath = ""
	meta.completionEventFile = ""
	meta.completionContextFile = ""
	meta.completionToken = ""
	meta.completionWatch = nil
	meta.kiteToolsInjected = false
	meta.kiteToolsState = nil
	meta.mcpState = nil
	meta.unapplied = nil
	if meta.permissionFallback != nil {
		meta.unapplied = append(meta.unapplied, *meta.permissionFallback)
	}
	meta.ocStandalone = false
	meta.effortState = ""
	meta.effortEffective = ""
	meta.effortStateSource = ""
	meta.effortDeadlineArmed = false

	tty := ttySpecFor(meta.vendor)
	custom := meta.vendor == "custom"
	if custom {
		tty = customAgentRow().tty
	}
	if tty.programStatus.minVersion != "" {
		_, version := launchBinVersion(p.ctx, spec.Bin, ptyPrefix, meta.workspace, "")
		if !tty.programStatus.enabled(version) {
			tty.programStatus = programStatusSpec{}
		}
	}
	awaitTools := tty.toolsReadyGate && meta.actionRole != "" && emitStarted
	// OpenCode 2.x：这台机器上这个二进制要不要带 --standalone，起进程之前先定。判不出就不起——
	// 在 2.x 上漏掉它会拉起一个带着会话密钥长期驻留的后台服务（opencode_features.go 顶注）。
	var ocFeatures opencodeFeatures
	opencodeCarrier := row.carrierSelect != nil && meta.kind != wire.SessionKindShell
	if opencodeCarrier {
		if f, found := opencodeFeaturesForBin(p.ctx, spec.Bin); found {
			if f.refused() {
				p.log.Warn("OpenCode 能力判定失败，拒绝起会话", zap.String("session", sessionID),
					zap.String("probe", f.Probe), zap.String("version", f.Version))
				p.emitSessionErrorForRequest(meta.requestID, "", opencodeErrUndetermined, opencodeUndeterminedMessage, "")
				return errOpencodeUndetermined
			}
			ocFeatures = f
			meta.ocStandalone = f.usesStandalone()
		}
	}
	// codex 对话走官方接口，只有确认版本低于 --remote 的要求才报升级（规格 YN）。
	codexProto := row.carrier == carrierCodexProto && meta.kind != wire.SessionKindShell
	claudeCarrier := row.carrier == carrierClaudeTx
	meta.codexOrigin = ""
	var versionUnverified bool
	if codexProto {
		started := time.Now()
		if version, verr := codexCLIVersion(p.ctx, spec.Bin, ptyPrefix, meta.workspace); verr != nil {
			versionUnverified = true
			p.log.Warn("codex 版本读不出，改由握手判定", zap.String("session", sessionID), zap.Error(verr), zap.Duration("elapsed", time.Since(started)))
		} else if !codexVersionSupportsAppServer(version) {
			p.log.Warn("codex 版本过低，拒起对话", zap.String("session", sessionID), zap.String("version", version))
			p.emitSessionErrorForRequest(meta.requestID, sessionID, wire.SessionErrCodexUpgradeRequired, (&codexUpgradeError{Version: version}).Error(), "")
			return errCodexUpgradeRequired
		}
	}

	// 续接 + 归档 plumbing：
	// 重挂：resumeKey 非空 + 可重挂 → resume argv；
	// 新建可指定 id 的 vendor（claude）→ **总是**自造 UUID 钉死 --session-id：
	//     与 TUIResume 解耦——归档默认开，靠这个 id 定位 ~/.claude/projects/<cwd>/<id>.jsonl，绝不能因
	//     KITE_DAEMON_TUI_RESUME=0 就不钉 id（否则 claude 自分配随机 id、归档无从定位）。它同时仍是
	//     TUIResume 的 resumeKey 来源（下方持久化沿用）。
	args, dictatedID, resuming := spawnArgvFor(tty, resumeKey, spec.ExtraArgs)
	meta.resumed = &resuming // Observe the selected native path; no argv or permission changes.
	// [F 批] vendor 启动期姿态覆盖（与具体会话无关、与 MCP 注入正交）：当前仅 codex 抑制启动更新弹窗
	// （`-c check_for_update_on_startup=false`）。全局 `-c` 须置于原生子命令（codex resume）之前，故与
	// 下方 MCP 注入参数一样**前置**到 argv。shell 会话不注（tty.startupArgs 为空）。
	if len(tty.startupArgs) > 0 {
		args = append(append([]string{}, tty.startupArgs...), args...)
	}
	if len(tty.trustArgs) > 0 {
		args = append(append([]string{}, tty.trustArgs...), args...)
	}
	// Session-specific -c overrides require embedded mode in newer Codex. Select it
	// explicitly so the native TUI does not warn about falling back from the shared
	// server. Probe support rather than sending a new flag to older installed CLIs.
	// Codex workspace-write makes HOME caches read-only. Give it one dedicated persistent cache
	// root as an additional writable directory and point Go/pnpm there. The lease spans the native
	// process lifetime so periodic maintenance never deletes a cache used by a running build.
	var buildCacheLease *agentBuildCacheLease
	if codexProto && p.buildCache != nil {
		lease, cacheErr := p.buildCache.acquire()
		if cacheErr != nil {
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "build_cache_unavailable",
				"无法准备 Codex 磁盘构建缓存："+cacheErr.Error(), "")
			return cacheErr
		}
		buildCacheLease = lease
		defer func() {
			if buildCacheLease != nil {
				buildCacheLease.Release()
			}
		}()
		args = append(append([]string{}, lease.Args...), args...)
	}
	// 各 agent 默认权限档（机器级设置）：把校验过的档位翻成该 vendor 的启动参数，与 startupArgs 同位置
	// **前置**（全局 flag 须在 resume/--session 等子命令之前）；env 形态（opencode 内联 JSON）随后并入
	// mergeTUIInjectEnv 链。meta.permissionMode 已经 StartAgent 白名单与 CLI preflight 校验；此处
	// permissionArgs 再拦一次（恢复路 meta 重建自持久化记录），未知档不得静默回落。
	// ⚠ 不得重蹈 Model/Effort 覆辙（TUI 主路被静默丢弃）：档位在此真实拼进 argv/env。
	permArgs, permEnv, permOK := tty.permissionArgs(string(meta.permissionMode))
	strictReadOnly := permOK && tty.permissionModes[string(meta.permissionMode)].strictProjectTrust
	if strictReadOnly && !codexProto {
		home, _ := os.UserHomeDir()
		profileArgs, path, profileErr := createCodexReadOnlyProfile(codexHomeDir(home), meta.workspace)
		if profileErr != nil {
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "permission_mode_cli_unsupported", profileErr.Error(), "")
			return profileErr
		}
		meta.permissionConfigPath = path
		permArgs = append(append([]string{}, permArgs...), profileArgs...)
	}
	if permOK && (len(permArgs) > 0 || len(permEnv) > 0) {
		if len(permArgs) > 0 {
			if tty.permissionArgsAfterBase {
				prefix := len(tty.launchBaseArgs())
				args = slices.Insert(args, prefix, permArgs...)
			} else {
				args = append(append([]string{}, permArgs...), args...)
			}
		}
		if tty.permissionModes[string(meta.permissionMode)].strictProjectTrust {
			args = enforceCodexHumanReviewer(args)
		}
		p.log.Info("起会话应用机器级默认权限档", zap.String("session", sessionID),
			zap.String("vendor", meta.vendor), zap.String("permissionMode", string(meta.permissionMode)),
			zap.Strings("permissionArgs", permArgs), zap.Int("permissionEnvKeys", len(permEnv)))
	} else if !permOK {
		err := fmt.Errorf("permission mode %q lost its validated mapping before spawn", meta.permissionMode)
		p.emitSessionErrorForRequest(meta.requestID, sessionID, "permission_mode_unsupported", err.Error(), "")
		return err
	}
	// 默认信任工作目录（用户 11-04 定）：Claude 没有启动参数，登记进它的全局状态文件（见 claude_workspace_trust.go）。
	if tty.legacyWorkspaceTrust && meta.kind != wire.SessionKindShell && !tty.permissionModes[string(meta.permissionMode)].strictProjectTrust {
		home := userHome()
		changed, trustErr := ensureClaudeWorkspaceTrust(claudeGlobalStatePath(home), claudeTrustKeys(meta.workspace, home))
		switch {
		case trustErr != nil && !errors.Is(trustErr, errClaudeStateMissing):
			p.log.Warn("无法登记工作目录为已信任，首屏会照旧询问", zap.String("session", sessionID), zap.Error(trustErr))
		case changed:
			p.log.Info("已登记工作目录为已信任", zap.String("session", sessionID))
		}
	}
	// 思考深度真实落进进程（此前这条路整个丢掉、却在 session.started 里原样回报）。
	// 要求了却没生效就拒起，不静默按智能体默认启动。
	//
	// 形态按家不同：claude/codex 是前置 argv；opencode 2.x 没有启动档位参数，由完成插件在首条
	// 消息发出前 switchModel（这里不拼任何东西，但也不能把 meta.effort 清掉——插件还要用它）。
	var effortInj ttyLaunchInjection
	if meta.kind != wire.SessionKindShell && meta.effort != "" {
		injection, applied := ttyEffortInjection(meta.vendor, meta.effort, ocFeatures)
		if applied {
			effortInj = injection
			if len(injection.args) > 0 {
				args = append(append([]string{}, injection.args...), args...)
			}
			p.log.Info("起会话应用思考深度", zap.String("session", sessionID),
				zap.String("vendor", meta.vendor), zap.String("effort", meta.effort))
		} else {
			p.log.Warn("这一家的交互会话没有已核实的思考深度写法，拒起",
				zap.String("session", sessionID), zap.String("vendor", meta.vendor), zap.String("effort", meta.effort))
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "effort_unsupported",
				fmt.Sprintf("%s 在这台电脑的交互会话里不能指定思考深度，请改用它自己的设置", meta.agent), "")
			return fmt.Errorf("daemon: vendor %q 无法应用指定思考深度", meta.vendor)
		}
	}
	// 模型同样真实落进进程，位置与思考深度一致（全局参数，在原生子命令之前）。
	// opencode 形态是内联配置环境变量（不落文件），稍后并入 mergeTUIInjectEnv 链。
	// 要求了却没生效就拒起，不静默按智能体默认启动。
	var modelInj ttyLaunchInjection
	if meta.kind != wire.SessionKindShell && meta.model != "" {
		injection, applied := ttyModelInjection(meta.vendor, meta.model, ocFeatures)
		if applied {
			modelInj = injection
			if len(injection.args) > 0 {
				args = append(append([]string{}, injection.args...), args...)
			}
			p.log.Info("起会话应用所选模型", zap.String("session", sessionID),
				zap.String("vendor", meta.vendor), zap.String("model", meta.model))
		} else {
			p.log.Warn("这一家的交互会话没有已核实的模型写法，拒起",
				zap.String("session", sessionID), zap.String("vendor", meta.vendor), zap.String("model", meta.model))
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "model_unsupported",
				fmt.Sprintf("%s 在这台电脑的交互会话里不能指定模型，请改用它自己的设置", meta.agent), "")
			return fmt.Errorf("daemon: vendor %q 无法应用指定模型", meta.vendor)
		}
	}

	// 注入 kite MCP server：起真 **agent** TUI 时（shell 会话不注入——它不需要工具面），
	// 按 vendor 生成指向本机 stdio 桥的临时/项目级 MCP 配置参数，**前置**到 argv（--mcp-config / -c 均为全局
	// 参数，置于原生子命令之前有效）。绝不写用户全局、不注入 key（见 ttySpec.mcpInjectArgs）；临时文件记进
	// meta.mcpConfigPath，会话结束由下方收尾 goroutine 删。socket 空（未起 MCP / 显式关）时静默不注入。
	var mcpInj mcpArgsResult
	var mcpInjectErr error
	var gates launchFlags
	mcpSessionKey := ""
	kiteInjected := false
	if !custom && meta.kind != wire.SessionKindShell {
		servers := make([]mcpServerCommand, 0, 3)
		if p.mcpSocket != "" && p.mcpDaemonBin != "" {
			bridgeArgs := kiteMCPBridgeArgs(p.mcpSocket, sessionID, meta.purpose)
			kiteServer := mcpServerCommand{name: mcpServerName, command: p.mcpDaemonBin, args: bridgeArgs}
			if meta.nativeTimersOff {
				kiteServer.denyTools = nativeTimerTools
			}
			// 会话身份密钥（牵线 SEC-MCPID）：签发一把一次性密钥，只交给这个会话的进程。
			// server 定义交给注入器；密钥统一追加进进程环境，文件不含值，也不进 argv。
			// 签发失败不降级成「不带密钥也放行」：本会话没有云鸢工具，如实暴露而不留冒充口子。
			if p.mcpIdentities != nil {
				ident, key, issueErr := p.mcpIdentities.issueWithProfile(sessionID,
					mcpPeerCredSupported, kiteBridgeToolProfile(meta.purpose))
				if issueErr != nil {
					p.log.Warn("签发 MCP 会话密钥失败，本会话不注入云鸢工具", zap.String("session", sessionID), zap.Error(issueErr))
					kiteServer = mcpServerCommand{}
				} else {
					meta.mcpIdentity = ident
					ident.markActionRole(meta.actionRole)
					ident.markAgentLocale(meta.agentLocale)
					mcpSessionKey = key
					kiteServer.env = map[string]string{mcpSessionKeyEnv: key}
					// 密钥交付只开放给输出出口全部核过的会话类型（判据由插件给），且必须命中
					// 「智能体 × 系统 × 权限档 × 版本」的真机核对记录（G1）。判据在这里一次定下，
					// 之后 request_secret 与取值都只认这个标记；没有记录的组合不打标，发起时就拒。
					profile := p.secretEligible != nil && p.secretEligible(meta.vendor, meta.kind, meta.purpose)
					markSecretDelivery(ident, profile, row, runtime.GOOS, meta.permissionMode, secretDeliveryVersion(meta.vendor, ocFeatures))
				}
			}
			if kiteServer.name != "" {
				servers = append(servers, kiteServer)
				kiteInjected = true
			}
		}
		// 生态互联：用户点过「连接云鸢」的应用工具面。
		// 装不上只降级、不 fail closed：这是用户自己的交互会话，第三方连接装不上不该让会话起不来。
		if meta.appMCP != nil && meta.appMCP.Hub != nil {
			meta.releaseHub = p.plugins.registerSessionHub(p.ctx, sessionID, meta.appMCP, meta.appEnv, meta.vendor)
		}
		if meta.appMCP != nil && meta.appMCP.Hub == nil {
			daemonBin := p.daemonBin
			if daemonBin == "" {
				daemonBin = p.mcpDaemonBin
			}
			appServers, buildErr := appMCPCommands(meta.appMCP, daemonBin)
			if buildErr != nil || len(appServers) == 0 {
				p.log.Warn("生成生态互联 MCP 注入配置失败，本会话不装该工具面（降级，不影响会话）",
					zap.String("vendor", meta.vendor), zap.Error(buildErr))
				meta.appMCPUnavailable = true
			} else {
				if p.mcpSocket != "" && mcpSessionKey != "" {
					credentials := make([]appMCPServerCredential, 0, len(meta.appMCP.Servers))
					for i, server := range meta.appMCP.Servers {
						credentials = append(credentials, appMCPServerCredential{Name: server.Name, Endpoint: server.Endpoint, Token: meta.appEnv[server.TokenEnv]})
						appServers[i].args = append(appServers[i].args, "--socket", p.mcpSocket, "--call", sessionID, "--server", server.Name)
						if appServers[i].env == nil {
							appServers[i].env = map[string]string{}
						}
						appServers[i].env[mcpSessionKeyEnv] = mcpSessionKey
					}
					appMCPCredentials.register(sessionID, credentials)
				}
				servers = append(servers, appServers...)
			}
		}
		if len(servers) > 0 {
			inj, injectErr := tty.mcpInjectServers(servers)
			mcpInjectErr = injectErr
			if injectErr != nil || len(inj.args)+len(inj.env) == 0 {
				message := "生成 kite MCP 注入配置失败，本会话不注入（降级，不影响会话）"
				if meta.actionRole == wire.ActionRoleWorker {
					message = "生成 kite MCP 注入配置失败，执行的智能体将拒绝启动"
				}
				p.log.Warn(message, zap.String("vendor", meta.vendor), zap.Error(injectErr))
				if meta.appMCP != nil {
					meta.appMCPUnavailable = true
				}
			} else {
				mcpInj = inj
				meta.mcpConfigPath = inj.cleanupPath
				meta.mcpConfigDir = inj.cleanupDir
				meta.kiteToolsInjected = kiteInjected
				p.log.Info("已注入临时 MCP server", zap.String("vendor", meta.vendor), zap.Int("servers", len(servers)))
			}
		}
	}
	// 普通交互会话允许第三方工具降级，但 Action worker 的完成合同只有这条本机 MCP
	// 回执通道。端点未启动、vendor 无注入形状或临时配置生成失败时继续跑，必然产生
	// “任务做完、工单永远收不到报告”的假运行；在子进程和 session.started 产生前拒绝。
	if err := validateActionReportInjection(
		meta.actionRole, p.mcpSocket, p.mcpDaemonBin, mcpInj, mcpInjectErr,
	); err != nil {
		p.cleanupTTYInjection(sessionID, meta)
		p.emitSessionErrorForRequest(meta.requestID, "", "action_report_channel_unavailable", err.Error(), "")
		return err
	}

	if awaitTools && (!meta.kiteToolsInjected || meta.mcpIdentity == nil) {
		p.cleanupTTYInjection(sessionID, meta)
		p.emitSessionErrorForRequest(meta.requestID, "", errKiteToolsNotConnected.Error(), "", "")
		return errKiteToolsNotConnected
	}

	// 注入各 vendor 官方 turn 完成回调。它与 MCPInject 正交：只要当前 daemon
	// 可执行路径可得，就给六家支持 agent 装单会话旁路；shell 永不装。任何配置生成失败都诚实降级，
	// 不阻断 TUI 启动。Claude 的两份 --settings、OpenCode 的两份 CONFIG_CONTENT 在此合并，防互盖。
	var completionInj completionInjectResult
	interjectEnabled := tty.hookInterject && kiteInjected && envBool("KITE_DAEMON_CLAUDE_INTERJECT_HOOK", true)
	if p.daemonBin != "" && meta.kind != wire.SessionKindShell && !codexProto {
		claudeVersion := ""
		if claudeCarrier {
			claudeVersion = claudeVersionForBin(p.ctx, spec.Bin, meta.workspace)
		}
		if inj, err := completionInjectArgsWith(meta.vendor, p.daemonBin, sessionID, ocFeatures,
			tuiCompletionEffort{Model: meta.model, Effort: meta.effort, Resumed: resuming,
				ObserveFirstPrompt: meta.kiteToolsInjected,
				InterjectHook:      interjectEnabled,
				StopFailure:        stopFailureHooksSupported(claudeVersion),
				PermissionWait:     permissionWaitEnabled(runtime.GOOS, claudeVersion)}); err != nil {
			p.log.Warn("生成真 TUI 完成事件注入失败，本会话完成提醒将降级",
				zap.String("vendor", meta.vendor), zap.Error(err))
		} else {
			if errors.Is(inj.ownerLockErr, errOwnerLockLeftBehind) {
				p.log.Error("TUI 完成事件目录没拿到所有者锁，owner.lock 也删不掉、改不了名；回收器可能把这个仍在使用的目录删了",
					zap.String("session", sessionID), zap.Error(inj.ownerLockErr))
			} else if inj.ownerLockErr != nil {
				p.log.Warn("TUI 完成事件目录没拿到所有者锁，回收器只会按遗弃时间处理它",
					zap.String("session", sessionID), zap.Error(inj.ownerLockErr))
			}
			completionInj = inj
			meta.completionTempPath = inj.cleanupPath
			meta.completionEventFile = inj.eventFile
			meta.completionToken = inj.eventToken
			meta.completionContextFile = inj.contextFile
		}
	}
	// OpenCode 2.x：深度只能由完成插件切档。插件没装上（daemonBin 缺失 / 生成失败）就没有这条能力，
	// 不能把 meta.effort 留着冒充「已请求」——如实按智能体默认启动。
	if meta.effort != "" && ocFeatures.usesStandalone() {
		if completionInj.eventFile == "" {
			p.log.Warn("OpenCode 完成插件未装上，思考深度按智能体默认启动",
				zap.String("session", sessionID))
			meta.effort = ""
		} else if !resuming {
			meta.effortState = effortStateRequested
		}
	}
	clearCompletionEffort := func() {
		if ocFeatures.usesStandalone() {
			meta.effort = ""
			meta.effortState = ""
		}
	}
	injectArgs, err := mergeTUIInjectArgs(mcpInj.args, completionInj.args)
	if err != nil {
		p.log.Warn("合并 TUI 全局注入参数失败，保留 MCP、降级完成提醒", zap.Error(err))
		injectArgs = mcpInj.args
		meta.completionEventFile = ""
		meta.completionContextFile = ""
		clearCompletionEffort()
	}
	var buildCacheEnv []string
	if buildCacheLease != nil {
		buildCacheEnv = buildCacheLease.Env
	}
	managedEnv := managedAgentSessionEnvForOS(meta.vendor, runtime.GOOS)
	injectEnv, err := mergeTUIInjectEnv(
		mcpInj.env, completionInj.env, permEnv, modelInj.env, effortInj.env, managedEnv, buildCacheEnv,
	)
	if err != nil {
		p.log.Warn("合并 TUI 注入环境失败，保留 MCP、降级完成提醒", zap.Error(err))
		fallbackGroups := [][]string{mcpInj.env, modelInj.env, effortInj.env, managedEnv, buildCacheEnv}
		fallbackGroups = append(fallbackGroups, permEnv)
		injectEnv = mergeTUIInjectEnvBestEffort(fallbackGroups...)
		meta.completionEventFile = ""
		meta.completionContextFile = ""
		clearCompletionEffort()
	}
	for key, value := range meta.ephemeralEnv {
		if key == codexOriginEnv {
			continue
		}
		injectEnv = append(injectEnv, key+"="+value)
	}
	// 生态互联凭据进子进程环境。**shell 会话也进**（契约）：裸 shell 没有工具面，但用户在里面手跑
	// claude / codex 时要能直接取到 token，这正是「不用再手工设环境变量」这件事的另一半。
	for key, value := range meta.appEnv {
		if key == "LUMENLAN_MCP_TOKEN" {
			continue
		}
		injectEnv = append(injectEnv, key+"="+value)
	}
	// 会话里的智能体用 `kite-daemon wait-events` 在后台等它派出的会话：命令行据这两项连回本机
	// daemon、以本会话身份等（与注入的 kite MCP 同一条 socket、同一个会话身份）。
	if len(mcpInj.args)+len(mcpInj.env) > 0 && p.mcpSocket != "" && meta.purpose != wire.SessionPurposeMemoryGovern {
		injectEnv = append(injectEnv, waitEventsSessionEnv+"="+sessionID, waitEventsSocketEnv+"="+p.mcpSocket)
		// `kite-daemon secret run` 要用 daemon 可执行文件本身来取值（取值时核对调用方），智能体据这一项找到它。
		// 不是机密：只是一个路径。
		if p.mcpDaemonBin != "" {
			injectEnv = append(injectEnv, daemonBinEnv+"="+p.mcpDaemonBin)
		}
	}
	// 会话密钥统一在这里追加到智能体进程环境，桥与 wait-events 从该进程继承。
	// Claude / CodeBuddy 配置不含密钥值；DSH 仅写环境引用；Codex 按名继承，OpenCode 用内联环境配置。
	// 只有注入成功（桥真会被拉起）才给；密钥原文用完即丢，不进 sessMeta / 恢复记录。
	if mcpSessionKey != "" && len(mcpInj.args)+len(mcpInj.env) > 0 {
		injectEnv = append(injectEnv, mcpSessionKeyEnv+"="+mcpSessionKey)
	}
	// Secret material is used only to construct the child environment. Never retain it in sessMeta
	// or the persisted restore record; resumed sessions must obtain a freshly minted credential.
	meta.ephemeralEnv = nil
	meta.appEnv = nil
	meta.appMCP = nil
	meta.appMCPLoaded = false
	if len(injectArgs) > 0 {
		args = append(append([]string{}, injectArgs...), args...)
	}

	// OpenCode 2.x：每一次云鸢发起的调用都带 --standalone（统一入口 opencodeArgv，站点登记见 opencode_launch.go）。
	if ocFeatures.usesStandalone() {
		site := opencodeSiteTTYStart
		if resuming {
			site = opencodeSiteTTYResume
		}
		standaloneArgs, ok := opencodeArgv(site, ocFeatures, args...)
		if !ok {
			p.cleanupTTYInjection(sessionID, meta)
			p.emitSessionErrorForRequest(meta.requestID, "", opencodeErrUndetermined, opencodeUndeterminedMessage, "")
			return errOpencodeUndetermined
		}
		args = standaloneArgs
	}

	if meta.kind != wire.SessionKindShell && !codexProto && slices.ContainsFunc(row.flagGates, func(g flagGate) bool {
		return findLaunchFlag(args, g.arg) >= 0
	}) {
		gates = newLaunchFlags(p.ctx, row, spec.Bin, ptyPrefix, meta.workspace, "", meta.actionRole != "", "")
		var details []wire.UnappliedDetail
		var refused string
		args, details, refused = gates.filter(args)
		for _, detail := range details {
			// 云鸢工具没装上是会话的工具连接状态，随 session.started 报 ToolsAttached=false，不算「设置没生效」。
			if detail.Code != "kite_tools" {
				meta.unapplied = append(meta.unapplied, detail)
			}
		}
		if refused != "" {
			p.cleanupTTYInjection(sessionID, meta)
			p.emitSessionErrorForRequest(meta.requestID, "", launchFlagRefused, refused, "")
			return fmt.Errorf("%s: %s", launchFlagRefused, refused)
		}
		for _, detail := range details {
			switch detail.Code {
			case "model":
				meta.model = ""
			case "effort":
				meta.effort = ""
			case "kite_tools":
				meta.kiteToolsInjected = false
				detached := false
				meta.kiteToolsState = &detached
			}
		}
	}
	launchArgs := args

	// 首条契约优先随 argv 送入（见 ttySpec.initialPrompt）。位置参数必须排在所有 flag 与
	// 原生子命令之后，故只能在 argv 全部前置完成后追加——这是本函数里 args 的最后一次改动。
	//
	// 只在**首启**用：resume 路的 argv 已被 `codex resume <uuid>` 之类的子命令占住位置参数，把契约再
	// 挂上去会被当成子命令的参数；shell 会话根本没有「首条 prompt」这回事。这两种情况连同未核实的
	// vendor、超长契约一起回落到下方的 PTY 注入路。
	initialArg := meta.initialPrompt
	if meta.initialDeliveryID != "" {
		initialArg = attachmentSpecFor(meta.vendor).body(initialArg, meta.initialAttachments)
	}
	var initialArgs []string
	var promptViaArgv bool
	if emitStarted && !resuming && meta.kind != wire.SessionKindShell && !codexProto && !awaitTools {
		initialArgs, promptViaArgv = tty.initialPromptArgv(initialArg, ocFeatures.usesStandalone())
	}
	if promptViaArgv {
		args = append(append([]string{}, args...), initialArgs...)
		if !ocFeatures.usesStandalone() {
			p.log.Info("首条契约随启动参数送入（不经终端注入）", zap.String("session", sessionID),
				zap.String("vendor", meta.vendor), zap.Int("promptBytes", len(meta.initialPrompt)))
		}
	} else if emitStarted && meta.initialPrompt != "" {
		p.log.Info("首条契约走终端注入回退路", zap.String("session", sessionID),
			zap.String("vendor", meta.vendor), zap.Bool("resuming", resuming),
			zap.Int("promptBytes", len(meta.initialPrompt)))
	}

	// [claude+kimi-api 兼容] claude 指向 Kimi/Moonshot 的 Anthropic 兼容端点时，该端点不支持 claude
	// 内置 ToolSearch（kimi 官方文档明示须 ENABLE_TOOL_SEARCH=false），否则 MCP 工具对模型不可见。
	// 仅本会话生效 baseURL 命中官方 kimi 端点时随进程 env 注入；官方 API 用户的 ToolSearch 不受影响。
	if claudeCarrier {
		if home, herr := os.UserHomeDir(); herr == nil && isKimiAnthropicEndpoint(claudeEffectiveBaseURL(home, meta.workspace)) {
			if _, explicit := claudeEffectiveEnvSetting(home, meta.workspace, "ENABLE_TOOL_SEARCH"); !explicit {
				injectEnv = append(injectEnv, "ENABLE_TOOL_SEARCH=false")
				p.log.Info("claude 会话指向 kimi 端点：注入 ENABLE_TOOL_SEARCH=false（ToolSearch 兼容）",
					zap.String("session", sessionID))
			} else {
				p.log.Info("claude 会话保留用户显式 ENABLE_TOOL_SEARCH 设置",
					zap.String("session", sessionID))
			}
		}
	}

	// archiveID = 该会话 agent 原生 transcript 文件 id（归档定位用）：
	// 新建 claude = dictatedID；重挂 = 原 resumeKey（best-effort，claude 重挂 transcript 仍同名）。
	// codex/opencode 的 resumeKey 非 claude jsonl，但 archiveSession 按 vendor 守门、不会误用。
	meta.archiveID = dictatedID
	if meta.archiveID == "" {
		meta.archiveID = resumeKey
	}
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}

	spawnedAt := timeNow()
	meta.spawnedAt = spawnedAt // Codex origin 精确匹配的日期目录锚；其它 vendor 仍作各自回扫下界。
	// Delegated terminal sessions still observe quiet time without a native completion source.
	if meta.completionEventFile != "" || tty.outcomeShape == shapeKimiJournal || awaitTools {
		// Build the cursor before the child starts. In particular, a resumed Kimi session snapshots
		// its existing journal EOF here, so history can never be mistaken for this process's turn;
		// all sources written after spawn remain available to the deterministic exit scan.
		meta.completionWatch = newTUICompletionWatchState(
			meta.vendor, meta.completionEventFile, meta.completionToken,
			meta.workspace, spawnedAt, resumeKey,
		)
		meta.completionWatch.contextFile = meta.completionContextFile
	}
	p.prepareRuntimeOptions(sessionID, meta, resumeKey != "" || meta.autoRestore, true)
	startedReserved := false
	rejectStart := func(code, message, stderr string) {
		if meta.run != nil && meta.run.runID != "" {
			p.finishResumeRun(meta.run, code, true, message, nil)
		} else {
			p.rejectSessionStart(meta.requestID, sessionID, meta.lifecycleRunID, code, message, stderr)
		}
	}
	if emitStarted {
		frame, frameErr := p.sessionStartedFrame(sessionID, meta, true)
		if frameErr != nil {
			p.cleanupTTYInjection(sessionID, meta)
			return frameErr
		}
		timeout := sessionStartBarrierTimeout
		if meta.autoRestore {
			timeout = 0 // automatic restart replay waits across relay outages; p.ctx still cancels shutdown
		}
		var gateErr error
		if meta.run != nil {
			gateErr = p.reserveAndAwaitSessionStartedContext(resumeBarrierContext(meta.run.ctx, meta.run), frame, timeout)
		} else {
			gateErr = p.reserveAndAwaitSessionStarted(frame, timeout)
		}
		if gateErr != nil {
			p.cleanupTTYInjection(sessionID, meta)
			if meta.run != nil && (meta.run.runID != "" || meta.run.cancelled.Load()) {
				return gateErr
			}
			message := "可靠会话启动通道不可用，已拒绝启动终端：" + gateErr.Error()
			p.log.Error("session.started 无法持久化/建立可路由屏障，拒起 TUI",
				zap.String("session", sessionID), zap.Error(gateErr))
			p.emitSessionErrorForRequest(meta.requestID, "", "session_start_not_durable", message, "")
			return fmt.Errorf("%w: %s", errSessionStartNotDurable, message)
		}
		startedReserved = true
	}
	// 会话基线必须在智能体进程起来之前记下：之后它对工作目录做的任何改动才算「这个会话改的」。
	// 起进程失败（含后面任何一步拒绝启动）就撤销刚记的基线；daemon 重启后重挂的会话沿用原来那份。
	commons := p.beginSessionCommons(sessionID, meta)
	defer commons.abort()
	rejectInitialLedger := func(cause error) error {
		p.cleanupTTYInjection(sessionID, meta)
		message := "首条送达账本不可用，已拒绝启动：" + cause.Error()
		if startedReserved {
			rejectStart("initial_ledger_unavailable", message, "")
		} else {
			p.emitSessionErrorForRequest(meta.requestID, sessionID, "initial_ledger_unavailable", message, "")
		}
		return fmt.Errorf("daemon: %s", message)
	}
	var initialCmd wire.TermDeliver
	if promptViaArgv && meta.initialDeliveryID != "" {
		initialCmd = wire.TermDeliver{SessionID: sessionID, DeliveryID: "delivery:" + deliveryDigest(meta.startedBy+"\x00"+sessionID+"\x00"+meta.initialDeliveryID), Text: meta.initialPrompt, Attachments: meta.initialAttachments, Initial: true}
		dir := p.deliveryDir(sessionID)
		ledger, ledgerErr := loadDeliveryLedger(dir)
		if ledgerErr != nil {
			return rejectInitialLedger(ledgerErr)
		}
		for _, e := range ledger.Entries {
			if e.ID == initialCmd.DeliveryID {
				return rejectInitialLedger(errors.New("initial delivery already reserved"))
			}
		}
		ledger.Entries = append(ledger.Entries, deliveryEntry{ID: initialCmd.DeliveryID, Hash: deliveryHashOf(initialCmd), Text: initialCmd.Text, Stage: "argv_starting", Via: "argv"})
		if ledgerErr = saveDeliveryLedger(dir, ledger); ledgerErr != nil {
			return rejectInitialLedger(ledgerErr)
		}
	}
	// codex：先起这个对话自己的 app-server、建好（或续上）线程，终端再以 --remote 挂上去（规格 YN）。
	// 线程编号当场就是 resumeKey 与归档编号，不再靠起进程后回扫 rollout。
	termArgs, termEnv := append(append([]string(nil), ptyPrefix...), args...), injectEnv
	var codexLaunch codexProtoLaunch
	if codexProto {
		launched, protoErr := p.startCodexProto(sessionID, spec.Bin, ptyPrefix, args, meta.workspace, strictReadOnly, resumeKey, injectEnv, meta.actionRole == "", versionUnverified)
		if protoErr != nil {
			p.cleanupTTYInjection(sessionID, meta)
			p.log.Warn("起 codex 对话失败", zap.String("session", sessionID), zap.Error(protoErr))
			code, message := "pty_spawn_failed", agenttext.T(agenttext.ZH, "codex.start.failed", agenttext.P{"agent": meta.agent, "error": protoErr.Error()})
			var upgradeErr *codexUpgradeError
			if errors.As(protoErr, &upgradeErr) {
				code, message, protoErr = wire.SessionErrCodexUpgradeRequired, upgradeErr.Error(), errCodexUpgradeRequired
			}
			if startedReserved {
				rejectStart(code, message, "")
			} else {
				p.emitSessionErrorForRequest(meta.requestID, "", code, message, "")
			}
			return protoErr
		}
		codexLaunch = launched
		termArgs = append(append([]string(nil), ptyPrefix...), launched.tuiArgs...)
		// 终端只负责显示与本地输入：MCP 会话密钥、构建缓存等都交给了 app-server，终端进程不再拿到。
		termEnv = managedEnv
		dictatedID = launched.threadID
		meta.archiveID = launched.threadID
	}
	codexHandedOver := false
	defer func() {
		if codexLaunch.cs != nil && !codexHandedOver {
			codexLaunch.cs.close()
		}
	}()
	var sess termSession
	if gateErr := opencodeStartGate.wait(p.ctx, ocFeatures); gateErr != nil {
		err = gateErr
	} else {
		sess, err = newTermSession(p, sessionID, tty, spec.Bin, termArgs, meta.workspace, termEnv, cols, rows)
	}
	if ps, ok := sess.(*ptySession); ok && err == nil {
		if len(gates.gates) > 0 {
			// poll-ok: child Wait drives retry. The one-shot deadline releases the launch environment.
			ps.armLaunchAttempt(&ptyLaunchAttempt{flags: gates, args: launchArgs, at: ps.spawnedAt,
				spawn: func(retryArgs []string, retryCols, retryRows uint16) (ptyBackend, error) {
					retryArgv := append(append(append([]string(nil), ptyPrefix...), retryArgs...), initialArgs...)
					return spawnPTYBackend(p, sessionID, tty, spec.Bin, retryArgv, ps.workspace, termEnv, retryCols, retryRows, true)
				}})
		}
		if meta.kind == wire.SessionKindShell {
			ps.terminalMarks = &termmark.Tracker{}
		}
		ps.resumed = resuming
		ps.hookInterject = interjectEnabled && completionInj.eventToken != ""
		ps.lifecycleRunID = meta.lifecycleRunID
		ps.configureConv(meta.vendor, opencodeVersionRe.FindString(ocFeatures.Version))
		if emitStarted && !resuming {
			if meta.initialDeliveryID == "" && meta.initialPrompt != "" {
				ps.expectInitialPrompt(meta.initialPrompt, meta.initialPromptClass)
			} else if initialCmd.DeliveryID == "" {
				// 首条没随启动参数送入（超长、智能体不支持、带暂存附件）：云端随后按送达发来，配对只在那时登记一份。
				// 带暂存附件时启动帧里没有正文和首条编号，只有类别。
				ps.initialClass = meta.initialPromptClass
			} else {
				var asFile []string
				for _, a := range meta.initialAttachments {
					asFile = append(asFile, a.Path)
				}
				ps.pairs.register(initialCmd.DeliveryID)
				if ps.pairer != nil {
					sender := wire.ConvSender{Kind: wire.ConvSenderUser}
					if isKiteInitialClass(meta.initialPromptClass) {
						sender = wire.ConvSender{Kind: wire.ConvSenderSystem, Class: meta.initialPromptClass}
					}
					ps.pairer.Expect(pairExpectation{ID: initialCmd.DeliveryID, Text: initialCmd.Text, Attachments: convAttachmentsOf(initialCmd.Attachments, attachmentSpecFor(meta.vendor), asFile), Sender: sender, Since: ps.spawnedAt})
				}
			}
		}
	}

	if err != nil {
		p.cleanupTTYInjection(sessionID, meta)
		p.log.Warn("起真 TUI 会话失败", zap.String("vendor", meta.vendor), zap.Error(err))
		message := fmt.Sprintf("启动 %s 真 TUI 失败：%v（确认本机已装 %s 且在 PATH 中）", meta.vendor, err, meta.agent)
		if startedReserved {
			rejectStart("pty_spawn_failed", message, "")
		} else {
			p.emitSessionErrorForRequest(meta.requestID, "", "pty_spawn_failed", message, "")
		}
		return err
	}
	// Until Run owns the session, every rejected start must release the child and
	// emulator here. Killing alone leaves an unreaped process and a drain reader.
	runOwnsSession := false
	defer func() {
		if !runOwnsSession {
			abortUnstartedTermSession(sess)
		}
	}()

	p.mu.Lock()
	if meta.run != nil && meta.run.cancelled.Load() {
		p.mu.Unlock()
		p.cleanupTTYInjection(sessionID, meta)
		return context.Cause(meta.run.ctx)
	}
	if p.draining.Load() {
		p.mu.Unlock()
		p.cleanupTTYInjection(sessionID, meta)
		if startedReserved {
			rejectStart("upgrade_draining", errUpgradeDraining.Error(), "")
		}
		return errUpgradeDraining
	}
	codexPS, _ := sess.(*ptySession)
	if codexLaunch.cs != nil && codexPS != nil {
		// 登记前挂上：登记后到的每一条送达都走协议，不会有一条漏进旧的终端写入路径。
		codexPS.codexProto.Store(codexLaunch.cs)
	}
	meta.readyDue = emitStarted                    // session.ready comes from this spawn: hold native turns until it is out
	p.registerSessionLocked(sessionID, sess, meta) // now 种子活跃计时，交给 ptySession 热路径无锁更新
	// 与登记同一把锁下计数：CloseAll 看得见这个会话，就一定等得到它收尾。
	p.sessWG.Add(1)
	countHandedOver := false
	defer func() {
		if !countHandedOver {
			p.sessWG.Done()
		}
	}()
	p.mu.Unlock()
	if codexLaunch.cs != nil && codexPS != nil {
		// 登记之后才开始上报忙闲：上报要按 sessionID 找到这把会话。
		codexLaunch.cs.bind(codexPS)
	}

	// Persist the native restore record before releasing the held session.started entry. Thus a
	// crash after child commit either has a resumable TUI record, or (for non-resumable vendors)
	// will be honestly classified as ended before the next hello. sess.Run has not started yet, so
	// no terminal output can race ahead of this commit point.
	if meta.kind != wire.SessionKindShell || p.cfg.TUIResume {
		key := resumeKey
		if key == "" {
			key = dictatedID
		}
		if stateErr := p.state.upsertChecked(persistedSession{
			SessionID: sessionID, Agent: meta.agent, Vendor: meta.vendor,
			Workspace: meta.workspace, ResumeKey: key, Cols: cols, Rows: rows,
			PermissionMode:  meta.permissionMode, // 权限档随记录持久化：重挂 / resume 按原档重起不丢档
			Effort:          meta.effort,         // 思考深度同样随记录持久化
			Model:           meta.model,          // 所选模型同样随记录持久化：重挂 / resume 不丢
			ActionProjectID: meta.actionProjectID, ActionWorkOrderID: meta.actionWorkOrderID,
			ActionRole: meta.actionRole, ActionAttempt: meta.actionAttempt,
		}); stateErr != nil {
			p.mu.Lock()
			if p.sessions[sessionID] == sess {
				delete(p.sessions, sessionID)
				delete(p.sessMeta, sessionID)
				p.forgetRuntimeObservation(sessionID)
				delete(p.sessActivity, sessionID)
			}
			p.mu.Unlock()
			p.cleanupTTYInjection(sessionID, meta)
			message := "持久化会话恢复记录失败，已拒绝启动：" + stateErr.Error()
			if startedReserved {
				rejectStart("session_state_persist_failed", message, "")
			} else {
				p.emitSessionErrorForRequest(meta.requestID, sessionID, "session_state_persist_failed", message, "")
			}
			return fmt.Errorf("daemon: %s", message)
		}
		if key == "" && vendorNeedsResumeKeyBackfill(meta.vendor) && !meta.ocStandalone {
			go p.backfillResumeKey(sessionID, meta, spawnedAt)
		}
	}
	if initialCmd.DeliveryID != "" {
		dir := p.deliveryDir(sessionID)
		ledger, ledgerErr := loadDeliveryLedger(dir)
		if ledgerErr == nil {
			for i := range ledger.Entries {
				if ledger.Entries[i].ID == initialCmd.DeliveryID {
					ledger.Entries[i].Stage, ledger.Entries[i].Outcome, ledger.Entries[i].Text, ledger.Entries[i].TerminalAt = "entered", wire.DeliverWritten, "", p.deliveryTime()
				}
			}
			ledgerErr = saveDeliveryLedger(dir, ledger)
		}
		if ledgerErr != nil {
			p.mu.Lock()
			if p.sessions[sessionID] == sess {
				delete(p.sessions, sessionID)
				delete(p.sessMeta, sessionID)
				p.forgetRuntimeObservation(sessionID)
				delete(p.sessActivity, sessionID)
			}
			p.mu.Unlock()
			p.state.remove(sessionID)
			return rejectInitialLedger(ledgerErr)
		}
	}
	if startedReserved && p.commitSessionStarted != nil {
		p.commitSessionStarted(sessionID)
	}
	if emitStarted && !awaitTools {
		p.emitSessionReady(sessionID, meta)
	}
	if initialCmd.DeliveryID != "" {
		p.emitDeliveryResult(wire.TermDelivered{SessionID: sessionID, DeliveryID: initialCmd.DeliveryID, Outcome: wire.DeliverWritten, Via: "argv"})
		if ps, ok := sess.(*ptySession); ok {
			p.watchDAB1DeliveryPair(ps, initialCmd, "", wire.DeliverWritten, "", "argv")
		}
	}
	if meta.completionWatch != nil {
		if ps, ok := sess.(*ptySession); ok {
			ps.completionOutput = meta.completionWatch.output
		}
		go p.watchTUICompletion(sessionID, sess, meta.completionWatch)
	}
	if meta.ocStandalone && meta.kiteToolsInjected {
		p.armOpencodeMCPReadbackDeadline(sessionID)
	}

	// 会话智能命名：claude 真 TUI 会话装配 ai-title 探测——产出停顿读 transcript 提取
	// AI 生成会话名上报，relay 把默认标题（agent·工作区）升级为 AI 名。仅 claude（有 ai-title 事件 +
	// 可钉 archiveID 定位 jsonl）；codex/opencode 文件格式待核实、不装配，诚实保现默认标题（web 不回归）。
	if meta.archiveID != "" && claudeCarrier {
		if ps, ok := sess.(*ptySession); ok {
			ps.enableAITitle(meta.archiveID)
		}
	}

	// codex 结构化旁路面板：tail 本会话 rollout jsonl 解析 update_plan / 子智能体活动，
	// 经 todo.update 推给 web 只读面板（xterm 仍是交互唯一真源）。仅 codex agent 会话
	// （shell 会话无 rollout；claude/opencode 对应态待核实、诚实不装配）。
	if codexProto {
		if ps, ok := sess.(*ptySession); ok {
			ps.startCodexPanels(spawnedAt, meta.codexOrigin)
		}
	}
	// claude 任务清单旁路：同理 tail 本会话 transcript jsonl 解析 TodoWrite / Task* 清单，经 todo.update
	// 推给 web 面板——此前只有 codex 能在网页上看到计划，claude 只能靠盯终端里滚过去的那一屏。
	// 靠钉死的 --session-id（archiveID）定位 transcript，取不到就不装配（不猜文件、不冒充）。
	if claudeCarrier && meta.kind != wire.SessionKindShell && meta.archiveID != "" {
		if ps, ok := sess.(*ptySession); ok {
			ps.startClaudeTodoPanel(meta.archiveID, spawnedAt)
			if promptViaArgv {
				ps.wakeClaudeTranscript() // 首句随启动参数送入，没有后续输入来叫醒
			}
		}
	}

	// 行动/委派首条任务的**回退路**：契约没能随 argv 送入时，等这一把 PTY 真有输出且首屏落定后再自动
	// 敲入，等价用户首条输入。固定延时无法覆盖冷启动，过早字节会被 TUI 初始化清掉；本 helper 同时守住
	// session 实例与单次投递。promptViaArgv 时契约已在启动参数里，再敲一遍就成了重复的第二条消息。
	if ps, ok := sess.(*ptySession); ok && custom && meta.initialDeliveryID != "" {
		go p.whenInitialPromptReady(sessionID, sess, func() { ps.customInitialReady.Store(true) })
	}
	if emitStarted && meta.initialDeliveryID == "" && meta.initialPrompt != "" && !promptViaArgv && !awaitTools {
		if ps, ok := sess.(*ptySession); ok && codexLaunch.cs != nil {
			go p.deliverCodexInitialPrompt(ps, codexLaunch.cs, meta.initialPrompt)
		} else {
			go p.sendInitialPromptWhenReady(sessionID, sess, meta.initialPrompt)
		}
	}

	sessionBuildCacheLease := buildCacheLease
	buildCacheLease = nil // ownership transfers to the session goroutine below
	sessionTermPin := termPin
	termPin = nil // 存活引用同样交给会话 goroutine：进程退出之后才释放
	runOwnsSession = true
	commons.keep()
	permissionProfileTransferred = true
	// Run 之后的收尾只做一次：Run 自己返回时做，关闭看门弃置 Run 时（AbandonRun）也做。
	sessionCodex := codexLaunch.cs
	codexHandedOver = true // app-server 交给会话收尾：终端退出 = 对话结束，与之前一致
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			if sessionCodex != nil {
				sessionCodex.close()
			}
			p.finishTermSession(sessionID, sess, meta)
		})
	}
	if ps, ok := sess.(*ptySession); ok {
		ps.finishRun = finish
	}
	var processDone chan struct{}
	if awaitTools {
		processDone = make(chan struct{})
		settleReady := p.markStarting(sessionID)
		go func() {
			defer settleReady()
			if err := awaitAgentToolsReady(p.ctx, processDone, meta.mcpIdentity); err != nil {
				if errors.Is(err, errKiteToolsNotConnected) {
					select {
					case <-processDone:
					default:
						if ps, ok := sess.(*ptySession); ok {
							ps.startupFailure.Store(errKiteToolsNotConnected.Error())
						}
						p.emitSessionErrorForRequest(meta.requestID, sessionID, errKiteToolsNotConnected.Error(), "", "")
						forceKillSession(sess)
					}
				}
				return
			}
			p.emitSessionReady(sessionID, meta)
			if meta.initialDeliveryID == "" && meta.initialPrompt != "" {
				p.sendInitialPromptWhenReady(sessionID, sess, meta.initialPrompt)
			}
		}()
	}

	countHandedOver = true // CloseAll 据此等收尾 goroutine 落完持久化再 clearRunning（确定性收口）
	go func() {
		defer p.sessWG.Done()
		if sessionBuildCacheLease != nil {
			defer sessionBuildCacheLease.Release()
		}
		defer sessionTermPin.release()
		sess.Run() // 泵 PTY 输出 → term.output，直到进程退出 / 被 Close；自身在退出时 emit session.done
		if ps, ok := sess.(*ptySession); ok && meta.permissionSource == wire.RuntimePermissionFactory &&
			time.Since(spawnedAt) < 10*time.Second && ps.waitDone.Load() && !ps.waitOK.Load() &&
			!ps.closed.Load() && ps.lastConvTurn.Load() == nil {
			p.permissionStartFailures.withSandbox(meta.sandboxFingerprint).record(meta.vendor, meta.permissionVersion, string(meta.permissionMode), permissionEarlyExit)
		}
		if processDone != nil {
			close(processDone)
		}
		finish()
	}()
	p.emitSessionAppsNotice(sessionID, meta)
	p.log.Info("起真 TUI 会话（PTY 镜像）", zap.String("session", sessionID),
		zap.String("vendor", meta.vendor), zap.String("ws", meta.workspace), zap.Bool("resuming", resuming))
	return nil
}

// cleanupTTYInjection 清理只由当前 spawn 创建的临时资产。路径均来自 os.CreateTemp/MkdirTemp 的精确返回值；
// 不接用户输入、不展开 glob。重复调用幂等（spawn 失败 / draining / 正常收尾共用）。
// observeTerminalMarks runs on the PTY output loop, outside the viewer gate.
func (s *ptySession) observeTerminalMarks(data []byte) {
	if s.terminalMarks == nil {
		return
	}
	now := time.Now()
	s.terminalMarks.Feed(data, now)
	if command := s.terminalMarks.Take(now); command != nil {
		last := wire.LastCommand(*command)
		s.lastCommand.Store(&last)
		frame, err := wire.NewFrame(wire.TypeSessionLastCommand, wire.SessionLastCommand{
			SessionID: s.sessionID, LastCommand: last,
		})
		if err == nil {
			s.sup.emit(frame)
		}
	}
}

func (p *ProcSupervisor) cleanupTTYInjection(sessionID string, meta sessionMeta) {
	// Stop and join before unlinking any private source. Removal events must never rearm a watch
	// during teardown, including when cleanup wins the race with watcher goroutine scheduling.
	meta.completionWatch.stopWatching()
	appMCPCredentials.release(sessionID)
	if meta.releaseHub != nil {
		meta.releaseHub()
	}
	p.mcpIdentities.release(meta.mcpIdentity) // 会话结束 / spawn 失败：密钥作废（nil 安全，幂等）
	// 完成事件文件随后删掉，不会再有记录要补正文：这个会话留在内存里的正文一并丢掉。
	defer p.tuiBodies.dropSession(sessionID)
	if meta.permissionConfigPath != "" {
		if err := os.Remove(meta.permissionConfigPath); err != nil && !os.IsNotExist(err) {
			p.log.Warn("清理会话临时配置失败", zap.Error(err))
		}
	}
	if meta.mcpConfigPath != "" {
		if err := os.Remove(meta.mcpConfigPath); err != nil && !os.IsNotExist(err) {
			p.log.Warn("清理 kite MCP 临时配置失败", zap.String("path", meta.mcpConfigPath), zap.Error(err))
		}
	}
	if meta.mcpConfigDir != "" {
		if err := os.RemoveAll(meta.mcpConfigDir); err != nil {
			p.log.Warn("remove session tool configuration directory", zap.Error(err))
		}
	}
	if meta.completionTempPath != "" {
		releaseOwnerLock(meta.completionTempPath) // 先放锁再删：回收器不会去抢一个正在被我们删除的目录
		if err := os.RemoveAll(meta.completionTempPath); err != nil && !os.IsNotExist(err) {
			p.log.Warn("清理真 TUI 完成事件临时目录失败", zap.String("path", meta.completionTempPath), zap.Error(err))
		}
	}
}

// spawnArgvFor 决定起 TUI 的 argv：重挂 / 首启钉死 id / 裸启动三选一（从 spawnPTYSession
// 抽出为纯函数，使 G1 不变量可被直接断言、不必起真 PTY）。
//
// 返回：args=最终 argv；dictatedID=首启钉死的 session-id（仅 claude，= 其 resumeKey + 归档 jsonl 文件名）；
// resuming=本次是否重挂。
//
// 🔴 红线 G1（不冒充续接）——本函数**刻意不接受任何配置开关**：
//
// 此前判据是 `p.cfg.TUIResume && resumeKey != "" && tty.canResume()`。但 TUIResume 的语义只有一条
// （config.go:70-77）：daemon 重启后是否**自动**重挂。该语义已由唯一的自动路调用方 RestoreTUISessions
// 自查（其开头 `if !p.cfg.TUIResume` 即提前 return），故在此再判纯属冗余；而对**用户主动 resume** 路
// （ResumeSession）它是有害的：ResumeSession 已过全部可恢复性检查（canResume / recordResumable /
// workspace / 登录自检）才带着 rec.ResumeKey 调进来，若 KITE_DAEMON_TUI_RESUME=0 则两个 case 全不命中
// → 掉出 resume 分支 → 用**原 sessionID 起一个空白会话冒充恢复**。默认 on 故此前不触发，配置一关即中招。
//
// 不变量：resumeKey 非空 + vendor 有 resume 原语 ⇒ **必**走 resume argv，与任何配置无关。
func spawnArgvFor(tty ttySpec, resumeKey string, extraArgs []string) (args []string, dictatedID string, resuming bool) {
	switch {
	case resumeKey != "" && tty.canResume():
		return tty.resumeArgv(resumeKey, extraArgs), "", true
	case resumeKey == "" && tty.canDictateID():
		id := newUUID()
		return tty.dictatedIDArgv(id, extraArgs), id, false
	default:
		return tty.argv(extraArgs), "", false
	}
}

// codexBackfillWaits 是 backfillCodexResumeKey 的轮询间隔（由 4 次 28s 改为覆盖真人节奏）。
//
// 🔴 为何原来的 3/5/8/12s（累计 28s）是错的——本机实测（codex 0.144.1，~/.codex/sessions 156 个真实 rollout）：
// codex 的 rollout 文件是**首个 turn 才落盘**的，文件名里的时间是会话创建时刻，但文件本身晚得多才出现——
// 实测延迟 27s / 33s / 41s / 52s / 148s（最后一条是人手打字节奏的真实会话）。**真人会话全部落在 28s 窗口外**，
// 回扫期间文件在磁盘上根本不存在 → ResumeKey 恒空 → Resumable=false → web「恢复会话」按钮恒灰。
// 这就是「claude 能 resume、codex 不能」的全部根因（分支/参数/gate 一直都是对的）。
//
// 现改为渐进退避、总跨度约 10 分钟，覆盖「起会话后慢慢想、几分钟后才发第一句」的真实节奏。仍非兜底——
// 真正的保证在会话结束前的 finalizeCodexResumeKey 现扫（此刻 rollout 必已落盘）；本轮询只负责让**运行中**
// 的会话尽早点亮按钮，而不必等结束。
// 它是只读的默认值：任何代码（含测试）都不许写它，要改间隔请设 ProcSupervisor.backfillWaits。
var codexBackfillWaits = []time.Duration{
	3 * time.Second, 5 * time.Second, 8 * time.Second, 12 * time.Second, // 保留原短窗（脚本/快节奏会话）
	20 * time.Second, 30 * time.Second, 45 * time.Second, // 覆盖实测 27~52s 主群
	60 * time.Second, 90 * time.Second, 120 * time.Second, 180 * time.Second, 240 * time.Second, // 覆盖 148s 尾部与更慢的真人
}

// latestVendorSessionID 按 vendor 分派「回扫该 vendor 的最新会话 id」。
// 两家实现路数完全不同，故收在此处分派、上层（回扫轮询 / 结束前兜底）不必各自知情：
//   - codex：扫 spawn 日期附近的 rollout jsonl，以进程唯一 origin + ID + cwd + 主线程精确绑定；
//   - opencode：跑 `opencode session list --format json`（**无 jsonl 可扫**，其会话存在 SQLite；
//     仓库既有文档指定的「仿 codex 回扫」方案经实测不成立，详见 proc_resume_opencode.go 顶注）。
//
// 未命中 / 该 vendor 无回扫通路 → 空（诚实降级，按钮保持灰、不冒充）。
func (p *ProcSupervisor) latestVendorSessionID(meta sessionMeta, after time.Time) string {
	switch ttySpecFor(meta.vendor).resumeKeyScan {
	case scanCodexRollout:
		return codexSessionIDForOrigin(after, meta.workspace, meta.codexOrigin)
	case scanOpenCode:
		if meta.ocStandalone {
			return "" // 2.x：resumeKey 取插件事件里的会话 id，不跑 `session list`
		}
		if p.cfg == nil {
			return "" // 无配置 → 解析不出 bin，无从回扫（诚实降级；同 archive「缺它不该影响主路」取向）
		}
		bin := strings.TrimSpace(p.cfg.AgentSpecFor(wire.VendorOf(meta.vendor)).Bin)
		if bin == "" {
			return "" // 未装 / 未解析出 bin → 无从回扫
		}
		ctx, cancel := context.WithTimeout(p.ctx, opencodeSessionListTimeout)
		defer cancel()
		return opencodeLatestSessionID(ctx, runOpencodeCmd(bin), after, meta.workspace)
	case scanKimiState:
		id, _ := kimiLatestSession(after, meta.workspace)
		return id
	case scanNone:
		return ""
	default:
		return ""
	}
}

// vendorNeedsResumeKeyBackfill 报告某 vendor 的 resumeKey 只能靠**起会话后回扫**取得
// （泛化自原 codex-only 判断）。
//
// 判据 = 「有 resume 原语」且「首启不可指定 session id」：claude 可 --session-id 钉死（同步、零回扫），
// 无 resume 原语的 vendor（copilot/qoder/trae/shell）压根不需要 key。落到今天恰是 codex + opencode，
// 但按能力判而非硬编码 vendor 名——新增同类 vendor 时自动纳入。
func vendorNeedsResumeKeyBackfill(vendor string) bool {
	spec := ttySpecFor(vendor)
	return spec.canResume() && !spec.canDictateID()
}

// backfillIntervals 返回回扫间隔：supervisor 上显式注入的优先，没有（字面量构造的 supervisor）就用默认的 codexBackfillWaits。
func (p *ProcSupervisor) backfillIntervals() []time.Duration {
	if p.backfillWaits != nil {
		return p.backfillWaits
	}
	return codexBackfillWaits
}

// backfillResumeKey 在会话启动后异步查找原生记录，并把 resumeKey
// 补到当前会话。用于 Codex 与 OpenCode。
// 两家均「起 TUI + 首 turn 才写盘」，故按 p.backfillWaits（默认 codexBackfillWaits）渐进轮询；命中即回写，会话结束即停
// （结束前的 finalizeResumeKey 会再现扫一次兜底）。
func (p *ProcSupervisor) backfillResumeKey(sessionID string, meta sessionMeta, after time.Time) {
	for _, wait := range p.backfillIntervals() {
		select {
		case <-p.ctx.Done():
			return
		case <-time.After(wait):
		}
		// 会话已结束 → 不必再回扫（结束路的 finalizeCodexResumeKey 接手）。
		p.mu.Lock()
		_, alive := p.sessions[sessionID]
		p.mu.Unlock()
		if !alive {
			return
		}
		// 已被别处（如 finalize）补上 → 收工。
		if rec, ok := p.state.get(sessionID); ok && rec.ResumeKey != "" {
			return
		}
		if id := p.latestVendorSessionID(meta, after); id != "" {
			p.persistNativeSessionID(sessionID, meta.vendor, id)
			return
		}
	}
}

// persistNativeSessionID 把 agent 原生会话 id 落成这个云鸢会话的 resumeKey，并补进活跃 meta.archiveID。
// 回扫（codex / 1.x opencode）与 2.x 插件交回的根会话 id 共用这一处写法。
func (p *ProcSupervisor) persistNativeSessionID(sessionID, vendor, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	// 改 upsert → setResumeKey：upsert **整条覆盖**，与会话结束存在竞态——
	// 调用方的 alive 检查与此处写入之间，会话可能结束并跑完 markEnded，此刻 upsert 带着
	// Ended=false 拍下去会把**已终结记录复活成运行态**（讽刺后果：resumableIDs 要求 Ended，
	// 该会话反而不再被列为可恢复、按钮照样灰），并把 Cols/Rows 倒回 spawn 时的起始尺寸
	// （残影根因家族）。该竞态本就存在，但本 plan 把回扫窗口从 28s 拉到分钟级后暴露面剧增。
	// setResumeKey 只在**已存在**记录上写一个字段，不碰 Ended/尺寸，从根上消除这一类。
	p.state.setResumeKey(sessionID, id)
	// 同步把 codex uuid 补进活跃 meta.archiveID——归档（archiveSessionAsync）据此
	// locateCodexRollout 定位 rollout jsonl。新建 codex 会话 spawn 时 archiveID 为空（resumeKey 空），
	// 回扫拿到 uuid 后补上，会话结束归档才有源可定位。
	p.mu.Lock()
	if m, ok := p.sessMeta[sessionID]; ok {
		m.archiveID = id
		p.sessMeta[sessionID] = m
		// A fast first turn may already be held at the root-identity barrier.
		// No further file append is required, so wake its incremental cursor now.
		if state := m.completionWatch; state != nil {
			select {
			case state.wake <- struct{}{}:
			default:
			}
		}
	}
	p.mu.Unlock()
	p.log.Info("agent 会话 resumeKey 已回扫并持久化（可跨 daemon 重启续接）",
		zap.String("session", sessionID), zap.String("vendor", vendor), zap.String("nativeSessionId", id))
}

// finalizeCodexResumeKey 在 codex 会话**结束前**现扫一次 rollout 并回写 ResumeKey，返回命中的 id（未命中空）。
//
// 这是 codex 可恢复性的**决定性兜底**：codex 启动不可指定 id，key 只能靠回扫；而 rollout 首个 turn 才落盘、
// 真人会话实测延迟 27~148s（见 codexBackfillWaits）。会话结束这一刻 rollout 必已落盘（若这会话产出过 turn），
// 是唯一有确定性的采集时机。
//
// 与 archive.go:55-70 同源：归档路早就为同一现象打过「归档时现扫一次」的补丁（注释明写「会话在首轮命中前
// 结束 → 此前静默漏档」），**但它只把 id 喂给 doArchiveSession、没回写 p.state 的 ResumeKey**，
// 所以 resume 一直没吃到那个兜底。此处提成共用：一次扫描同时喂归档定位与 resume。
//
// Codex 硬校验要求进程唯一 origin + rollout filename/meta ID + cwd + 主线程全部一致；OpenCode/Kimi
// 继续使用各自的原生列表/日志契约。取向不变：宁漏不误归。spawnedAt 零值（无目录锚）不扫。
// state 为 nil 时仍返回扫到的 id、只是不落盘：归档是增值能力（archive.go:33-37「缺它不该影响会话主路」），
// 反之亦然——归档定位不该因持久化未就绪而失效。两者共用扫描但各自独立可用。
func (p *ProcSupervisor) finalizeResumeKey(sessionID string, meta sessionMeta) string {
	if meta.ocStandalone {
		// 2.x 的 resumeKey 由插件事件交回，不再回扫（回扫要跑 `session list`，会碰常驻服务）。
		if p.state != nil {
			if rec, ok := p.state.get(sessionID); ok {
				return rec.ResumeKey
			}
		}
		return ""
	}
	if !vendorNeedsResumeKeyBackfill(meta.vendor) || meta.workspace == "" || meta.spawnedAt.IsZero() {
		return ""
	}
	// 已有 key（回扫早已命中）→ 无需再扫。
	if p.state != nil {
		if rec, ok := p.state.get(sessionID); ok && rec.ResumeKey != "" {
			return rec.ResumeKey
		}
	}
	id := p.latestVendorSessionID(meta, meta.spawnedAt)
	if id == "" {
		// 未产出 turn 的会话本就无 rollout、无从续接——诚实留空（按钮保持灰），不冒充。
		p.log.Debug("agent 会话结束前兜底回扫未命中原生会话记录", zap.String("session", sessionID), zap.String("vendor", meta.vendor))
		return ""
	}
	if p.state != nil {
		p.state.setResumeKey(sessionID, id)
		p.log.Info("agent 会话 resumeKey 经结束前兜底回扫补齐",
			zap.String("session", sessionID), zap.String("vendor", meta.vendor), zap.String("nativeSessionId", id))
	}
	return id
}

// RestoreTUISessions 在 daemon 启动时处理上次留下的持久化记录：**不重挂任何对话**（用户 2026-11-08：
// 「不要拉起来，让用户自己继续」）。未结束的记录一律诚实标 Ended、保留 ResumeKey 与工作区，
// 经 hello.EndedSessions 对账给 relay，网页上显示「继续」，由用户自己决定是否接着聊。
// 崩溃重启与更新重启同口径，避免把已关闭却没来得及收尾的对话凭空拉起。
func (p *ProcSupervisor) RestoreTUISessions() {
	p.restoreTUISessions(nil)
}

// RestoreTUISessionsWithPolicy is the relay-connected production entry. The hello.ack policy is
// token-scope authoritative; persisted cwd is canonicalized and contained again before spawn.
func (p *ProcSupervisor) RestoreTUISessionsWithPolicy(policy *wire.WorkspacePolicy) {
	p.restoreTUISessions(policy)
}

func (p *ProcSupervisor) restoreTUISessions(_ *wire.WorkspacePolicy) {
	// 启动不重挂任何对话：未结束的记录一律标结束并上报，由用户在网页上点「继续」接着聊。
	p.PrepareTUISessionRestore()
}

// PrepareTUISessionRestore performs the no-process classification synchronously before the first
// hello. This preserves EndedSessions reconciliation for vendors/configurations that cannot be
// honestly auto-restored, while actual process creation remains deferred until hello.ack.
func (p *ProcSupervisor) PrepareTUISessionRestore() {
	p.restorePrepareOnce.Do(func() {
		for _, record := range p.state.loadAll() {
			if record.Ended {
				continue
			}
			if wire.VendorOf(record.Vendor) == "shell" {
				p.state.remove(record.SessionID)
			} else {
				p.state.markEnded(record.SessionID, false)
			}
			p.mu.Lock()
			p.endedOnRestore = append(p.endedOnRestore, record.SessionID)
			p.mu.Unlock()
		}
		// 还会继续的会话才留基线；其余（会话已不在）整目录清掉。
		p.sweepSessionBaselines()
	})
}

// ResumeSession 用户主动重开一个**已终结、未删除**的会话（缺口2 处理侧）。
//
// 查本机 tui-sessions.json 记录 → vendor 原生 resume 原语（有 resumeKey + canResume + 上下文已落盘）同
// workspace 重挂 PTY、**沿用原 sessionID** → 走既有 session.started 上报（web 复用激活路切回活终端）；
// 任一条件不满足回 session.error，区分三类原因码（web 可显）：
//   - resume_no_record：记录不存在（超窗 / 已清 / 智能体重装）。
//   - resume_unsupported：智能体无原生 resume 原语（copilot/qoder/trae）/ 无 bin。
//   - resume_no_context：有 resume 原语但上下文未落盘（claude 异常 kill 未 flush jsonl / codex 无 resumeKey）
//     → 恢复只会得空白会话，诚实拒绝（红线 G1，绝不冒充续接）。
//
// 起进程红线沿用主路：不注入 API key、不覆盖 HOME（保订阅计费）；resume 视同起会话过登录自检。
func (p *ProcSupervisor) ResumeSession(cmd wire.SessionResume) error {
	return p.resumeSessionAt(cmd, time.Now())
}

func validResumePermissionMode(vendor string, mode wire.PermissionMode) bool {
	return slices.Contains(wire.PermissionModeVocabulary(vendor), string(mode)) ||
		slices.Contains(wire.PermissionModeUniversal, string(mode))
}

func (p *ProcSupervisor) resumeSessionAt(cmd wire.SessionResume, receivedAt time.Time, registered ...*resumeRun) error {
	var run *resumeRun
	if len(registered) != 0 {
		run = registered[0]
	} else {
		var duplicate bool
		run, duplicate = p.registerResumeRun(cmd)
		if duplicate {
			return nil
		}
	}
	defer p.settleResumeRun(run)
	if !p.waitForSupersededRun(run) {
		p.abortSessionStart(run, "run_conflict")
		return errors.New("run_conflict")
	}
	if run.cancelled.Load() {
		p.abortSessionStart(run, "resume_cancelled")
		return context.Cause(run.ctx)
	}
	sid := cmd.SessionID
	fail := func(code, message string) {
		p.finishResumeRun(run, code, true, message, nil)
	}
	// DSH 的 ACP 会话：续接信息在账本目录的 dsh-state 里（只有 ACP 承载写它），按原 nativeId 做 session/resume。
	st, ok, serr := p.dshResumeState(sid)
	if serr != nil {
		fail("resume_state_corrupt", "该会话的续接记录已损坏，无法恢复。")
		return serr
	}
	// An ACP session whose state is no longer on the resumable list has no record to resume.
	acp := ok
	if acp && p.acpOnResumableList(sid) {
		return p.resumeACP(cmd, st, receivedAt.Add(runtimeACPBudget), run)
	}
	rec, ok := p.state.get(sid)
	if acp || !ok || !rec.Ended {
		fail("resume_no_record",
			"该会话的续接记录已不存在（超出可恢复窗口 / 记录已清 / 智能体重装），无法恢复。")
		return fmt.Errorf("daemon: resume 记录缺失或非终结态 %s", sid)
	}
	if err := run.ctx.Err(); err != nil {
		p.abortSessionStart(run, "resume_cancelled")
		return err
	}
	if cmd.PermissionMode != "" && !cmd.PermissionResolve {
		if !validResumePermissionMode(rec.Vendor, cmd.PermissionMode) {
			fail("permission_mode_invalid", "")
			return errors.New("permission_mode_invalid")
		}
		rec.PermissionMode = cmd.PermissionMode
	}
	if !ttySpecFor(rec.Vendor).canResume() {
		fail("resume_unsupported",
			fmt.Sprintf("智能体 %s 暂不支持恢复会话（无原生 resume 原语）。", rec.Agent))
		return fmt.Errorf("daemon: vendor %q 无 resume 原语", rec.Vendor)
	}
	if !recordResumable(rec) {
		fail("resume_no_context",
			"该会话上下文未落盘（异常终止 / 未产生可恢复记录），恢复只会得到空白会话——故诚实拒绝，不冒充续接。")
		return fmt.Errorf("daemon: 会话 %s 上下文未落盘、不可恢复", sid)
	}
	spec := p.cfg.AgentSpecFor(rec.Vendor)
	if spec.Bin == "" && !isManagedAgentVendor(rec.Vendor) {
		fail("resume_unsupported", fmt.Sprintf("智能体 %s 未配置可执行，无法恢复。", rec.Agent))
		return fmt.Errorf("daemon: vendor %q 无 bin", rec.Vendor)
	}
	if err := run.ctx.Err(); err != nil {
		p.abortSessionStart(run, "resume_cancelled")
		return err
	}
	workspace, err := canonicalWorkspaceForCommand(rec.Workspace, cmd.WorkspacePolicy)
	if err != nil {
		fail("resume_no_context", "会话工作区已不可用（被删除 / 移动），无法恢复。")
		return fmt.Errorf("daemon: resume workspace 无效 %s: %w", sid, err)
	}
	// 登录自检（同 StartAgent 主路红线 G1）：resume 视同起真 TUI，未登录不静默起。
	if st := probeVendorLogin(rec.Vendor, workspace); !st.loggedIn {
		fail("agent_not_logged_in", fmt.Sprintf("该机 %s 未登录，%s", rec.Agent, st.hint))
		return fmt.Errorf("daemon: 该机 %s 未登录", rec.Vendor)
	}
	if err := run.ctx.Err(); err != nil {
		p.abortSessionStart(run, "resume_cancelled")
		return err
	}
	var permission permissionResolution
	var fingerprint string
	if cmd.PermissionResolve {
		spec, permission, fingerprint, err = p.resolveSwitchPermission(run.ctx, sid, rec.Vendor, wire.SessionTransportPTY, cmd.PermissionMode, workspace)
		if err != nil {
			fail(permission.errorCode, "")
			return fmt.Errorf("daemon: resume permission mode: %w", err)
		}
	} else if err := preflightPermissionModeFn(run.ctx, spec, rec.Vendor, rec.PermissionMode, workspace); err != nil {
		fail("permission_mode_cli_unsupported",
			fmt.Sprintf("当前安装的 %s 无法安全恢复权限档 %q：%v", rec.Agent, rec.PermissionMode, err))
		return fmt.Errorf("daemon: resume permission mode preflight: %w", err)
	}
	if err := run.ctx.Err(); err != nil {
		p.abortSessionStart(run, "resume_cancelled")
		return err
	}
	meta := sessionMeta{
		nativeTimersOff: cmd.NativeTimers == wire.NativeTimersOff,
		run:             run, lifecycleRunID: cmd.RunID,
		requestID: cmd.RequestID,
		appMCP:    cmd.AppMCP, appEnv: cmd.AppEnv, appMCPLoaded: true, appMCPUnavailable: cmd.AppMCPUnavailable,
		agent: rec.Agent, vendor: rec.Vendor, workspace: workspace,
		cols: rec.Cols, rows: rec.Rows, permissionMode: rec.PermissionMode, effort: rec.Effort, model: rec.Model,
		actionProjectID: rec.ActionProjectID, actionWorkOrderID: rec.ActionWorkOrderID,
		actionRole: rec.ActionRole, actionAttempt: rec.ActionAttempt,
	}
	if cmd.PermissionResolve {
		meta.applyResolvedPermission(permission, fingerprint)
	}
	if err := p.bindArbiterResume(sid, rec.Vendor, cmd.RunID); err != nil {
		fail("arbiter_unavailable", err.Error())
		return err
	}
	// spawnPTYSession 复用原 sessionID + resumeKey 重挂、emit session.started（既有激活路），并 upsert
	// 覆盖 Ended 记录为运行态（Ended 自动清）。
	if err := p.spawnPTYSession(sid, spec, meta, true /*emitStarted*/, rec.ResumeKey, rec.Cols, rec.Rows); err != nil {
		p.finishResumeSpawnFailure(run, err, fmt.Sprintf("恢复会话失败：%v", err))
		return err
	}
	p.log.Info("已恢复会话（用户主动 resume）", zap.String("session", sid),
		zap.String("vendor", rec.Vendor), zap.String("ws", rec.Workspace))
	return nil
}

// ResumableSessionIDs 返回本机「已终结但可恢复」的会话集（Hello.ResumableSessions 上报用）：
// TUI 会话读 tui-sessions 记录，ACP 会话读各自账本目录里的 dsh-state（续接凭据只落在那里）。
func (p *ProcSupervisor) ResumableSessionIDs() []string {
	ids := p.state.resumableIDs()
	for _, id := range p.acpResumableIDs() {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// sessionResumable 计算某会话「若以 cleanExit 方式此刻结束」是否可恢复（session.done 实时 hint 用）。
// 读该会话持久记录的 resumeKey + vendor 判定；无记录 → false。emitDone 在标 Ended 前调，
// 故不依赖 record.Ended（recordResumable 的其余条件此刻已知）。
func (p *ProcSupervisor) sessionResumable(sessionID string, cleanExit bool) bool {
	rec, ok := p.state.get(sessionID)
	if !ok {
		return false
	}
	rec.CleanExit = cleanExit // 用此刻退出方式（记录里可能还是零值，尚未 markEnded）
	return recordResumable(rec)
}

// WriteTermInput 把 web 下行的按键字节写进某会话的 PTY。
// 仅真 TUI 会话（termSession）受理；非 TUI / 已结束会话静默忽略。
func (p *ProcSupervisor) WriteTermInput(cmd wire.TermInput, data []byte) {
	if p.submitClaudeForceInput(cmd, data, time.Now()) {
		return
	}
	p.writeTermInput(cmd, data, nil)
}

func (p *ProcSupervisor) writeTermInput(cmd wire.TermInput, data []byte, beforeSubmit func()) (result string) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	vendor := p.sessMeta[cmd.SessionID].vendor
	p.mu.Unlock()
	result = "session_unavailable"
	// report is set when the caller asked for a receipt; a branch that answers later takes it over.
	var report func(string)
	defer func() {
		if report != nil {
			report(result)
		}
	}()
	if cmd.RequestID != "" && len(cmd.RequestID) <= 96 {
		report = func(result string) {
			receiptResult := result
			if result == "buffered" {
				receiptResult = "written"
			}
			p.log.Info("term.input.write", zap.String("session", cmd.SessionID), zap.String("request", cmd.RequestID), zap.Int("bytes", len(data)), zap.String("result", receiptResult))
			ev := wire.TermInputResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Result: "failed", Reason: receiptResult}
			if receiptResult == "written" {
				ev.Result = "written"
				ev.Reason = ""
			}
			if f, err := wire.NewFrame(wire.TypeTermInputResult, ev); err == nil {
				p.emit(f)
			}
		}
	}
	if ps, ok := sess.(*ptySession); ok && cmd.Via != wire.ConvViaAgent && len(data) > 0 {
		ps.preemptQuestionDrive()
	}
	if acp, ok := sess.(*acpSession); ok && cmd.Intent == wire.TermInputIntentForceQueued {
		later := report
		report = nil
		acp.ForceHeld(func(answer string) {
			if later != nil {
				later(answer)
			}
		})
		return
	}
	ts, ok := sess.(termSession)
	if !ok {
		// 会话已结束（或不是真 TUI）：网页本地早已显示「已结束」，无 requestId 的输入静默丢弃；
		// 带 requestId 的由上面的回执告知。不发 session.error——那会写进会话历史并广播。
		return
	}
	if ps, ok := sess.(*ptySession); ok && cmd.Intent == wire.TermInputIntentForceQueued {
		if cs := p.codexProtoOf(ps); cs != nil {
			// 强制送达不往终端写 ESC：打断当前一轮，再把 codex 排队里的第一条单独送出（codex_proto_deliver.go）。
			result = "written"
			go p.codexForceQueued(ps, cs)
			return
		}
		if carrierFor(vendor) == carrierClaudeTx && string(data) == "\x1b" {
			// 受理时没有这次强制送达的承载，不能把它降成普通按键。
			return
		}
	}
	if cmd.Paste {
		ps, isPTY := ts.(*ptySession)
		if cmd.Submit {
			if !isPTY {
				result = wire.TermInputCodePasteUnavailable
				return
			}
			result = p.writeTermPasteAndSubmit(cmd, ps, data, beforeSubmit)
			return
		}
		if isPTY && ps.bracketedPasteOn() && (bytes.ContainsAny(data, "\r\n\t") || ps.tty.promptSingleLinePaste) {
			data = []byte(bracketedPasteStart + string(data) + bracketedPasteEnd)
		}
	}
	// 送达事务持锁期间：按键不进 PTY、也不丢，按原序缓冲，放回草稿后重放（(a)，I20）。
	if ps, ok := sess.(*ptySession); ok && ps.bufferViewerInput(data) {
		result = "buffered"
		return
	}
	if ps, ok := sess.(*ptySession); ok {
		p.noteViewerStashKey(ps, data)
		ps.noteQuestionInputSource(cmd, data)
	}
	ran := false
	if err := p.withTUIInputEpoch(cmd.SessionID, ts, func() error { ran = true; return ts.WriteInput(data) }); err != nil {
		result = "write_failed"
		p.log.Warn("写 PTY 输入失败", zap.String("session", cmd.SessionID), zap.Error(err))
		if cmd.RequestID == "" {
			p.emitLimitedInputResult(cmd.SessionID, "write_failed")
		}
		return
	}
	if ran {
		result = "written"
	}
	return
}

func (p *ProcSupervisor) writeTermPasteAndSubmit(cmd wire.TermInput, ps *ptySession, data []byte, beforeSubmit func()) string {
	result := "session_unavailable"
	err := p.withTUIInputEpoch(cmd.SessionID, ps, func() error {
		ps.inputLock.mu.Lock()
		defer ps.inputLock.mu.Unlock()
		if ps.inputLock.held {
			result = "input_busy"
			return errors.New(result)
		}
		result = "write_failed"
		if _, err := ps.writeSubmitBody(string(data)); err != nil {
			if err.Error() == wire.TermInputCodePasteUnavailable {
				result = wire.TermInputCodePasteUnavailable
			}
			return err
		}
		ps.noteQuestionInputSource(cmd, data)
		time.Sleep(ps.tty.enterSettle()) // poll-ok: PTY write completed, allow the CLI paste window to close
		if beforeSubmit != nil {
			beforeSubmit()
		}
		if err := ps.WriteInput([]byte{'\r'}); err != nil {
			return err
		}
		result = "written"
		return nil
	})
	if err != nil && result == "write_failed" {
		p.log.Warn("终端粘贴提交失败", zap.String("session", cmd.SessionID), zap.Error(err))
	}
	return result
}

// 无 requestId 的输入（单键、鼠标）没送到时的告知间隔：同一会话同一原因最多一条。
const inputNoticeInterval = 5 * time.Second

// emitLimitedInputResult 回一条无 requestId 的 term.input.result(failed)：不是会话错误，不落库，不广播，
// relay 只把它送给最近敲键的那条网页连接。
func (p *ProcSupervisor) emitLimitedInputResult(sessionID, reason string) {
	now := time.Now()
	key := sessionID + "\x00" + reason
	p.inputNoticeMu.Lock()
	if last, ok := p.inputNoticeAt[key]; ok && now.Sub(last) < inputNoticeInterval {
		p.inputNoticeMu.Unlock()
		return
	}
	if p.inputNoticeAt == nil {
		p.inputNoticeAt = make(map[string]time.Time)
	}
	for k, at := range p.inputNoticeAt {
		if now.Sub(at) >= inputNoticeInterval {
			delete(p.inputNoticeAt, k)
		}
	}
	p.inputNoticeAt[key] = now
	p.inputNoticeMu.Unlock()
	if p.log != nil {
		p.log.Warn("term.input.notice", zap.String("session", sessionID), zap.String("reason", reason))
	}
	if f, err := wire.NewFrame(wire.TypeTermInputResult, wire.TermInputResult{SessionID: sessionID, Result: "failed", Reason: reason}); err == nil {
		p.emit(f)
	}
}

// menuAnswerer 是能走多步作答（自由输入 / Chat / 多选）的会话；没实现的只收点选。
type menuAnswerer interface {
	AnswerMenu(menuID string, a menuAnswer) error
}

// SelectTermMenu 把 web 下行的菜单点选路由到对应会话的注入路径（仿 WriteTermInput）。
// 仅真 TUI 会话（termSession）受理；注入 / stale 校验在 ptySession.SelectMenu 内。
// 带 requestId 的点选一定有结局回给发起方（term.menu.result）：按下去了回 applied，否则回 failed + 原因码，不再静默。
func (p *ProcSupervisor) SelectTermMenu(cmd wire.TermMenuSelect) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		p.emitMenuResult(cmd, "", wire.MenuReasonSessionGone)
		return
	}
	ran := false
	err := p.withTUIInputEpoch(cmd.SessionID, ts, func() error {
		ran = true
		if ans, ok := ts.(menuAnswerer); ok {
			return ans.AnswerMenu(cmd.MenuID, menuAnswer{index: cmd.OptionIndex, text: cmd.Text, picks: cmd.Picks})
		}
		if cmd.Text != "" || len(cmd.Picks) > 0 {
			return menuErr(wire.MenuReasonUnsupported, "这家智能体的菜单只能点选")
		}
		return ts.SelectMenu(cmd.MenuID, cmd.OptionIndex)
	})
	switch {
	case err != nil:
		p.log.Warn("菜单点选注入失败/作废", zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitMenuResult(cmd, "", menuSelectCode(err))
	case !ran:
		p.emitMenuResult(cmd, "", wire.MenuReasonSessionGone) // 会话在这一刻换了 / 没了，一个键也没按
	default:
		p.emitMenuResult(cmd, wire.TermMenuApplied, "")
	}
}

// emitMenuResult 回 term.menu.result；没带 requestId（旧网页 / 旧 relay）的点选照旧不回。
func (p *ProcSupervisor) emitMenuResult(cmd wire.TermMenuSelect, result, reason string) {
	if cmd.RequestID == "" || p.emit == nil {
		return
	}
	if result == "" {
		result = wire.TermMenuFailed
	}
	if f, err := wire.NewFrame(wire.TypeTermMenuResult, wire.TermMenuResult{SessionID: cmd.SessionID, MenuID: cmd.MenuID, RequestID: cmd.RequestID, Result: result, Reason: reason}); err == nil {
		p.emit(f)
	}
}

// ResizeTerm 调整某真 TUI 会话的 PTY 尺寸。负值 / 越界由实现兜底，非 TUI 会话忽略。
func (p *ProcSupervisor) ResizeTerm(cmd wire.TermResize) {
	if cmd.Cols <= 0 || cmd.Rows <= 0 {
		return
	}
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		return
	}
	if err := ts.Resize(uint16(cmd.Cols), uint16(cmd.Rows)); err != nil {
		p.log.Warn("调 PTY 尺寸失败", zap.String("session", cmd.SessionID), zap.Error(err))
		return
	}
	// 回写持久尺寸（[修桌面 CJK 输入行重复·根因]）：让 daemon 自更新 RestoreTUISessions 按 web 校正后的**真实**
	// 尺寸重挂 PTY，而非 spawn 兜底 80×24（否则重挂后 claude readline 按 80 列 wrap、xterm 渲染 ~180 列 →
	// 输入行同句重复残影）。记录缺失（shell 且未开自动重挂 / 非 TUI）时 updateSize 自身 no-op。
	p.state.updateSize(cmd.SessionID, uint16(cmd.Cols), uint16(cmd.Rows))
}

// SnapshotTerm 回某真 TUI 会话的终端回滚缓冲给 web 补屏。非 TUI / 已结束会话忽略。
func (p *ProcSupervisor) SnapshotTerm(cmd wire.TermSnapshotRequest) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		return
	}
	data, lastSeq, cols, rows := ts.Snapshot()
	if f, err := wire.NewFrame(wire.TypeTermSnapshotResp, wire.TermSnapshotResponse{
		SessionID: cmd.SessionID,
		DataB64:   base64.StdEncoding.EncodeToString(redact.Terminal(data)),
		LastSeq:   lastSeq,
		Cols:      cols,
		Rows:      rows,
	}); err == nil {
		p.emit(f)
	}
}

// SetSessionViewers 应用 relay 下发的会话观众态（边沿触发）。
//
// hasViewer=false → 该会话的 term.output 停止上推（仍喂模拟器 + ring：屏幕模型/菜单探测/AI 名提取/
// agent 本身全部照常，只是不占 daemon→relay 带宽、relay 也不再为零投递的字节计费）。
// false→true → **先开门再补屏**：顺序反了 snapshot 自己会被 emitTermOutputFrame 的门挡掉。
// 补屏走与 web 重连同一条路（SnapshotTerm → renderScreenSnapshot 自包含序列），无观众期间屏幕模型
// 一直在喂，故快照即当前真实屏、不会花屏。
//
// 非 TUI / 已结束会话忽略（同 SnapshotTerm）。
func (p *ProcSupervisor) SetSessionViewers(cmd wire.SessionViewers) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	ps, ok := sess.(*ptySession)
	if !ok {
		return // 非真 TUI 会话（headless / shell）：无 PTY 镜像可省，忽略
	}
	wasNoViewer := ps.noViewer.Swap(!cmd.HasViewer)
	ps.setConvAudience(p, cmd)
	if wasNoViewer == !cmd.HasViewer {
		return // 无跳变（relay 已边沿触发，这里再幂等一道：重连补发全量态时不重复补屏）
	}
	if cmd.HasViewer {
		// 观众回来：门已在上面 Swap 开好，补一屏当前态。
		p.SnapshotTerm(wire.TermSnapshotRequest{SessionID: cmd.SessionID})
	}
}

// AttachTerm 把 web 上传的图片/文件落到某真 TUI 会话的 workspace、注入路径到 PTY。
//
// 两条字节来源：
//   - inline：cmd.DataB64 直接 base64 解码（小文件路）。
//   - blob：cmd.DataRef 非空时经出站 HTTPS fetchBlob 取回（大文件路，绕 4MB 帧上限）。
//
// 任一步失败（解码失败 / 取 blob 失败 / 落地失败）都 emit session.error（不静默——用户以为文件发了
// 其实没发，红线 G1）。非 TUI 会话忽略。
func (p *ProcSupervisor) AttachTerm(cmd wire.TermAttach) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	meta, metaOK := p.sessMeta[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		return
	}
	var canonicalRoot string
	if cmd.WorkspacePolicy != nil {
		if !metaOK {
			p.emitSessionError(cmd.SessionID, "workspace_scope_denied", "附件被拒绝：会话工作区元数据缺失。", "")
			return
		}
		var scopeErr error
		canonicalRoot, scopeErr = canonicalWorkspaceWithinPolicy(meta.workspace, cmd.WorkspacePolicy)
		if scopeErr != nil {
			p.emitSessionError(cmd.SessionID, "workspace_scope_denied", "附件被拒绝：工作区未获 relay 授权。", "")
			return
		}
	}
	data, mime, err := p.resolveAttachBytes(cmd)
	if err != nil {
		p.log.Warn("终端附件取回失败", zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitSessionError(cmd.SessionID, "attach_failed", "图片/文件上传失败，未注入："+err.Error(), "")
		return
	}
	var path string
	if cmd.WorkspacePolicy != nil {
		canonicalAttacher, supported := ts.(interface {
			AttachFileAt(string, string, string, []byte) (string, error)
		})
		if !supported {
			err = fmt.Errorf("会话终端不支持 canonical 附件落盘")
		} else {
			path, err = canonicalAttacher.AttachFileAt(canonicalRoot, mime, cmd.Name, data)
		}
	} else {
		path, err = ts.AttachFile(mime, cmd.Name, data)
	}
	if err != nil {
		p.log.Warn("终端附件落地失败", zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitSessionError(cmd.SessionID, "attach_failed", "图片/文件上传失败，未注入："+err.Error(), "")
		return
	}
	p.log.Info("终端附件已落地并注入路径", zap.String("session", cmd.SessionID), zap.String("path", path))
}

// AttachTermPath 把 workspace 内已存在文件/目录的引用注入某真 TUI 会话的 PTY 输入行。
//
// 与 AttachTerm（上传字节落临时文件再注入）区分：本路不收字节，只把已有相对路径经沙箱解析后注入引用。
// 沙箱解析失败（穿越 / 逃逸 / 不存在）诚实 emit session.error（红线 G1，不静默——用户以为引用进去了其实没）。
// 非 TUI / 已结束会话忽略。
func (p *ProcSupervisor) AttachTermPath(cmd wire.TermAttachPath) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	meta, metaOK := p.sessMeta[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		return
	}
	root := cmd.Root
	if root == "" && metaOK {
		root = meta.workspace
	}
	if cmd.WorkspacePolicy != nil {
		if !metaOK {
			p.emitSessionError(cmd.SessionID, "workspace_scope_denied", "文件引用被拒绝：会话工作区元数据缺失。", "")
			return
		}
		canonicalRoot, scopeErr := canonicalWorkspaceWithinPolicy(root, cmd.WorkspacePolicy)
		if scopeErr != nil {
			p.emitSessionError(cmd.SessionID, "workspace_scope_denied", "文件引用被拒绝：工作区未获 relay 授权。", "")
			return
		}
		root = canonicalRoot
	}
	path, err := ts.AttachFileRef(root, cmd.RelPath)
	if err != nil {
		p.log.Warn("终端文件引用注入失败", zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitSessionError(cmd.SessionID, "attach_failed", "文件引用注入失败："+err.Error(), "")
		return
	}
	p.log.Info("终端文件引用已注入", zap.String("session", cmd.SessionID), zap.String("ref", path))
}

// resolveAttachBytes 把一条 term.attach 解析成原始字节 + mime。
//   - DataRef 非空（大文件 blob 路）：经 fetchBlob 出站取回，mime 优先用 blob 回的 Content-Type。
//   - 否则走 inline base64（小文件路）。
//
// 取不到（无 fetch 能力 / 网络错 / base64 坏）一律返回 error，由调用方 emit session.error（红线 G1，
// 绝不静默丢——对标 headless Prompt 的 resolveAttachments「取图失败拒发不静默」）。
func (p *ProcSupervisor) resolveAttachBytes(cmd wire.TermAttach) (data []byte, mime string, err error) {
	mime = cmd.Mime
	if cmd.DataRef != "" {
		if p.fetch == nil {
			return nil, mime, fmt.Errorf("daemon 无 blob 取回能力，大文件未注入（dataRef=%s）", cmd.DataRef)
		}
		fetchedMime, b64, ferr := p.fetch(cmd.DataRef)
		if ferr != nil {
			return nil, mime, fmt.Errorf("回取大文件 blob 失败：%w", ferr)
		}
		raw, derr := base64.StdEncoding.DecodeString(b64)
		if derr != nil {
			return nil, mime, fmt.Errorf("大文件 blob 解码失败：%w", derr)
		}
		if mime == "" {
			mime = fetchedMime
		}
		if verr := verifyAttachDigest(raw, cmd.Digest); verr != nil {
			return nil, mime, verr
		}
		return raw, mime, nil
	}
	raw, derr := base64.StdEncoding.DecodeString(cmd.DataB64)
	if derr != nil {
		return nil, mime, fmt.Errorf("内联附件 base64 解码失败：%w", derr)
	}
	if verr := verifyAttachDigest(raw, cmd.Digest); verr != nil {
		return nil, mime, verr
	}
	return raw, mime, nil
}

// verifyAttachDigest 校 term.attach 附件字节的 sha256 digest：不符 → error，由调用方
// emit session.error（红线 G1，绝不静默落错字节）。空 digest = 旧 web → 跳过（向后兼容，非「校验通过」）。
func verifyAttachDigest(raw []byte, digest string) error {
	if digest == "" {
		return nil
	}
	got, derr := release.SHA256Hex(bytes.NewReader(raw))
	if derr != nil || !strings.EqualFold(got, digest) {
		return fmt.Errorf("附件完整性校验失败（sha256 不符），拒绝注入")
	}
	return nil
}

// ComposeTerm 把一整条草稿（正文 + 几张图）填进某真 TUI 会话的输入行，**不提交**。
//
// 与 AttachTerm 的区别不只是「一次多张」：
//   - 它先在输入行里换一行，把这条草稿与用户已经敲了一半的内容分开（换行怎么换由会话按 TUI
//     当前的粘贴模式定，裸 \n 在没开 bracketed paste 的 TUI 里就是提交键）；
//   - 正文与所有附件同批写入，落一半失败不会在输入行里留下半截路径；
//   - 全程不写回车——这是「不主动发送」的字面意思，用户在终端里看一眼再自己发。
//
// 任一步失败都 emit session.error（红线 G1：不静默，用户以为填进去了其实没有）。
func (p *ProcSupervisor) ComposeTerm(cmd wire.TermCompose) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	ts, ok := sess.(termSession)
	if !ok {
		return
	}
	attachments := make([]composeAttachment, 0, len(cmd.Attachments))
	for _, a := range cmd.Attachments {
		data, err := base64.StdEncoding.DecodeString(a.DataB64)
		if err != nil {
			p.emitSessionError(cmd.SessionID, "compose_failed", "截图没能填进输入行：附件解码失败。", "")
			return
		}
		if a.Digest != "" {
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) != a.Digest {
				p.emitSessionError(cmd.SessionID, "compose_failed", "截图没能填进输入行：附件校验不符。", "")
				return
			}
		}
		attachments = append(attachments, composeAttachment{Name: a.Name, Mime: a.Mime, Data: data})
	}
	if err := ts.ComposeDraft(cmd.Text, attachments, cmd.LeadingNewline); err != nil {
		p.log.Warn("草稿填入输入行失败", zap.String("session", cmd.SessionID), zap.Error(err))
		p.emitSessionError(cmd.SessionID, "compose_failed", "截图没能填进输入行："+err.Error(), "")
		return
	}
	p.log.Info("草稿已填进输入行（未提交）",
		zap.String("session", cmd.SessionID), zap.Int("attachments", len(attachments)))
}

// finishTermSession 是真 TUI 会话 Run 之后的收尾：删登记表、触发升级复检、标本机记录结束。
// 调用方保证每个会话只调一次（spawn 时的 finish once）。
func (p *ProcSupervisor) finishTermSession(sessionID string, sess adapter.Session, meta sessionMeta) {
	if ps, ok := sess.(*ptySession); ok && ps.openCodeConv != nil {
		ps.openCodeConv.closeBridge() // 对话结束：daemon 关掉插件桥的连接，桥随即退出（KZ2 B5 / W9）
	}
	p.cleanupTTYInjection(sessionID, meta)
	p.mu.Lock()
	// 同 spawnSession：仅当 map 里仍是这把 sess 才清（防误删后续占位的新会话）。
	stillMine := p.sessions[sessionID] == sess
	// 在同一把 p.mu 下快照 draining（CloseAllForUpgrade 也在 p.mu 下先置 draining 再强杀触发本 EOF，故本
	// goroutine 后取锁必观测到 true）：自更新强制清理在途时**绝不移除持久化**——见下方 state.remove 注。
	drainingNow := p.draining.Load()
	if stillMine {
		p.noteRunFinishingLocked(sessionID, meta)
		delete(p.sessions, sessionID)
		delete(p.sessMeta, sessionID)
		p.forgetRuntimeObservation(sessionID)
		delete(p.sessActivity, sessionID) // 同点删活跃计时
		delete(p.turnDoneSeen, sessionID)
		delete(p.tuiBlocked, sessionID)
		delete(p.tuiOutcomeLatches, sessionID)
		delete(p.tuiClosing, sessionID)
	}
	p.mu.Unlock()
	defer p.finishRunCleanup(sessionID, meta)
	p.noteSessionClosed(stillMine) // 会话真结束 → 触发在途避让升级复检（非 draining 时）
	// 会话真结束（进程退出 / kill）→ 不再删持久化记录、改标 Ended（保留 ResumeKey/Workspace/
	// 尺寸），供用户后续点「恢复会话」按原 sessionID 重挂。cleanExit = 进程**真·正常退出**（非 kite kill
	// 且退出码为 0。崩溃、OOM 和外部强杀不算正常退出）。Claude Code 仅
	// 退出码只作兼容提示，恢复能力以钉死 sid 对应 transcript 已真实落盘为权威证据（红线 G1，见
	// contextPersistedForRecord）。仅当清的是「自己这把」才标（9C 重启换 sess 时旧 goroutine 不该误标新会话）。
	// **draining 时跳过**：CloseAllForUpgrade 保留 p.state 供升级后 RestoreTUISessions
	// 重挂，此刻标 Ended 会与 os.Exit 竞态、且升级重挂的会话不该被标终结。仅正常结束（非升级强杀）才标。
	// **shell 会话改删不标**：shell 无恢复语义（canResume 恒 false），标 Ended 只会
	// 挤占 tui-sessions.json 的 Ended LRU 配额（maxEndedRecords）、把真可恢复记录逐出——终结即删记录。
	if stillMine && !drainingNow {
		if meta.kind == wire.SessionKindShell {
			if p.cfg.TUIResume { // shell 仅自动重挂开时才会有记录。
				p.state.remove(sessionID)
			}
		} else {
			cleanExit := false
			if ps, ok := sess.(*ptySession); ok {
				cleanExit = ps.cleanExit() // 非 kite kill 且退出码==0 才 clean
			}
			// codex 结束前兜底回扫补 ResumeKey——**必须在 markEnded 之前**：
			// markEnded 只翻 Ended/EndedAt/CleanExit 三个字段、保留其余（含 ResumeKey），故此刻补上即随
			// 记录落定；补晚了记录已是终态、resumableIDs 与 session.done 的 Resumable hint 都会漏报 false。
			// 这是 codex 可恢复性的决定性一环：其 rollout 首个 turn 才落盘、真人会话实测延迟 27~148s，
			// 远超运行中回扫窗口——结束这一刻才是唯一有确定性的采集时机。
			p.finalizeResumeKey(sessionID, meta)
			p.state.markEnded(sessionID, cleanExit)
		}
		// 会话真结束：基线随之清掉（用户再「恢复会话」时会在重新起进程前记一份新的）。
		// 升级强杀（drainingNow）保留，重挂的会话还要接着用它。
		p.endSessionCommons(sessionID, false)
	}
}
