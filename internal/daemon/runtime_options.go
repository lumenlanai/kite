package daemon

import (
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// All readers are bounded and read-only. Failure is an absence of evidence, never a session error.
func readRunOptionsFile(path string) ([]byte, error) {
	return fsCall(500*time.Millisecond, func() ([]byte, error) {
		f, err := os.Open(path) //nolint:gosec // local CLI configuration, read-only
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if !st.Mode().IsRegular() || st.Size() > 1<<20 {
			return nil, io.ErrUnexpectedEOF
		}
		return io.ReadAll(io.LimitReader(f, (1<<20)+1))
	})
}

func readAgentDefaults(vendor string, workspace ...string) (model, effort string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	defaults := agentRows[wire.VendorOf(vendor)].models.defaults
	if defaults == nil {
		return "", ""
	}
	model, effort = defaults(home, workspace...)
	if !wire.ConcreteModelValue(model) {
		model = ""
	}
	if !wire.ConcreteEffortValue(effort) {
		effort = ""
	}
	return model, effort
}

// effortAfterEnvOverride 是会话启动时能确定的深度：Claude Code 里启动环境的 CLAUDE_CODE_EFFORT_LEVEL 优先于
// --effort，设了它请求的深度就不是事实。取值是具体档位就回报它，不是具体档位（auto 等）则未知，回空。
func effortAfterEnvOverride(vendor, requested string) string {
	key := agentRows[wire.VendorOf(vendor)].models.effortEnv
	if key == "" {
		return requested
	}
	env := strings.TrimSpace(os.Getenv(key))
	if env == "" {
		return requested
	}
	if wire.ConcreteEffortValue(env) {
		return env
	}
	return ""
}

// An environment override is observable startup evidence, not the requested flag.
func startupEffortReason(vendor, requested string) string {
	if key := agentRows[wire.VendorOf(vendor)].models.effortEnv; key != "" {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" && value != requested {
			return "env_override"
		}
	}
	return ""
}

// One daemon-owned snapshot per process. Ordinary observations are consumed once,
// for startup correction; subsequent changes require an explicit event.
type sessionRunOptions struct {
	options          wire.RuntimeOptions
	initialChecked   bool
	imageConnChanged bool
	choicesChanged   bool
	vendor           string
}

// Preparation is memory-only: no configuration I/O, no guessed default (I-4).
func (p *ProcSupervisor) prepareRuntimeOptions(sessionID string, meta sessionMeta, resumed, tui bool) {
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	if p.runtimeOptions == nil {
		p.runtimeOptions = make(map[string]*sessionRunOptions)
	}
	vendor := meta.vendor
	if vendor == "" {
		vendor = meta.agent
	}
	state := &sessionRunOptions{initialChecked: resumed || meta.autoRestore || meta.kind == wire.SessionKindShell, vendor: vendor}
	if !state.initialChecked {
		effort := effortAfterEnvOverride(meta.vendor, meta.effort)
		if meta.ocStandalone {
			// OpenCode 2.x 的档位由插件在首条消息前切；启动参数里没有它，runtime_options 里
			// 此刻的 effort 只是「请求」，不是「实际」。实际档位等插件读回后再写（单一真相源）。
			effort = ""
		}
		if options := wire.CopyRuntimeOptionsForAgent(&wire.RuntimeOptions{Model: startedModel(meta, tui), Effort: effort, EffortReason: startupEffortReason(meta.vendor, meta.effort), Source: "startup", At: time.Now().UTC()}, vendor); options != nil {
			state.options = *options
		} else {
			// 智能体默认：先如实记「未知（第一轮还没出现）」。等承载实际报出取值（observed）再改写；
			// 不读配置文件推测，也不把空值说成「默认」。
			state.options = wire.RuntimeOptions{
				Source:        wire.RuntimeSourceUnknown,
				ModelUnknown:  wire.RuntimeUnknownEvidencePending,
				EffortUnknown: wire.RuntimeUnknownEvidencePending,
				At:            time.Now().UTC(),
			}
		}
	}
	// 续接默认沿用服务端记着的档；按新建规则解析过的续接要带上这次的结果。
	if meta.permissionSource != "" && (meta.permissionResolve || !state.initialChecked && (meta.resumed == nil || !*meta.resumed)) {
		if state.options.At.IsZero() {
			// 续接没有启动快照：按「只带变化项」发，服务端保留模型与深度，不冲成未知。
			state.options = wire.RuntimeOptions{Source: wire.RuntimeSourceUserSwitch, At: time.Now().UTC()}
		}
		state.options.Permission = string(meta.permissionMode)
		if state.options.Permission == "" {
			state.options.Permission = "default"
		}
		state.options.PermissionSource = meta.permissionSource
	}
	p.runtimeOptions[sessionID] = state
}

// permissionSynonyms 是指同一种权限的档位名。
var permissionSynonyms = [][]wire.PermissionMode{
	{"manual", wire.PermissionModeAttended},
	{"readOnly", "plan"},
	{"fullAccess", "yolo"},
}

// observePermission 记下读回的权限档。启动时的档与读回值同义就用启动时的名字；
// tracked=false 表示读到了认不出的取值。
func (p *ProcSupervisor) observePermission(sessionID, live string, tracked bool) {
	p.mu.Lock()
	launched := p.sessMeta[sessionID].permissionMode
	p.mu.Unlock()
	for _, group := range permissionSynonyms {
		if slices.Contains(group, wire.PermissionMode(live)) && slices.Contains(group, launched) {
			live = string(launched)
		}
	}
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	state := p.runtimeOptions[sessionID]
	if state == nil {
		return
	}
	previous := state.options.PermissionTracked
	if previous != nil && *previous == tracked && state.options.PermissionLive == live {
		return
	}
	// 续接的会话没有启动快照：按「只带变化项」发，服务端保留模型与深度。
	if state.options.At.IsZero() {
		state.options.Source = wire.RuntimeSourceUserSwitch
	}
	state.options.PermissionLive, state.options.PermissionTracked = live, &tracked
	state.options.At = time.Now().UTC()
	if options := wire.CopyRuntimeOptionsForAgent(&state.options, state.vendor); options != nil {
		p.emitRuntimeOptions(sessionID, *options)
	}
}

// observeClaudePermission 把 Claude Code 记录里的权限档换成启动时用的叫法再记下。逐条确认在它的记录里
// 写作 default：没指定档启动的对话照记 default，指定过档的记 manual。
func (p *ProcSupervisor) observeClaudePermission(sessionID, native string) {
	p.mu.Lock()
	launched := p.sessMeta[sessionID].permissionMode
	p.mu.Unlock()
	if native == "default" {
		if launched != "" && launched != "default" {
			native = "manual"
		}
		p.observePermission(sessionID, native, true)
		return
	}
	if !slices.Contains(wire.PermissionModeVocabulary("claude-code"), native) {
		p.observePermission(sessionID, "", false)
		return
	}
	p.observePermission(sessionID, native, true)
}

func (p *ProcSupervisor) emitRuntimeOptions(sessionID string, options wire.RuntimeOptions) {
	if p.emit != nil {
		if frame, err := wire.NewFrame(wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: sessionID, Options: options}); err == nil {
			p.emit(frame)
		}
	}
}

func (p *ProcSupervisor) observeInitialOptions(sessionID, model, effort string, at time.Time) {
	p.changeSessionOptions(sessionID, model, effort, "startup_correction", at)
}

func (p *ProcSupervisor) changeSessionOptions(sessionID, model, effort, source string, at time.Time) {
	p.changeSessionOptionsClear(sessionID, model, effort, source, at, false)
}

// changeSessionOptionsClear 同 changeSessionOptions；clearEffort 只对 user_switch 有意义：新模型不能调深度，
// 快照里的深度清空（不沿用旧深度），帧上带 clearEffort 让 relay 同样清掉。
func (p *ProcSupervisor) changeSessionOptionsClear(sessionID, model, effort, source string, at time.Time, clearEffort bool) {
	if at.IsZero() {
		return
	}
	clearEffort = clearEffort && source == "user_switch"
	if source == "user_switch" {
		defer func() {
			if ps, _ := p.deliveryTarget(sessionID); ps != nil {
				p.mu.Lock()
				vendor := p.sessMeta[sessionID].vendor
				p.mu.Unlock()
				p.reportSwitchApproval(ps, vendor, ps.switchApproval.Load())
			}
		}()
	}
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	state := p.runtimeOptions[sessionID]
	if state == nil || source == "startup_correction" && state.initialChecked {
		return
	}
	if source == "user_switch" {
		// 评审必改 3：读回来的取值同时进恢复记录，走和事务收尾同一个入口。原生确认框超时（没能确认）之后用户才点了确认，
		// 迟到的回显走的是这里，不经事务——只更新快照的话，续接时还是拿旧模型起。
		persistModel, persistEffort := "", ""
		if wire.RuntimeModelValueValid(state.vendor, model) {
			persistModel = model
		}
		if wire.ConcreteEffortValue(effort) {
			persistEffort = effort
		}
		p.persistSwitchedOptions(sessionID, persistModel, persistEffort, clearEffort)
	}
	options := state.options
	if wire.RuntimeModelValueValid(state.vendor, model) {
		options.Model = model
		state.initialChecked = true
	}
	if clearEffort {
		options.Effort = ""
		state.initialChecked = true
	} else if wire.ConcreteEffortValue(effort) {
		options.Effort = effort
		state.initialChecked = true
	}

	if options.Model == state.options.Model && options.Effort == state.options.Effort && !state.imageConnChanged && !state.choicesChanged {
		return
	}
	options.Source, options.At = source, at
	previous := state.options
	state.imageConnChanged = false
	state.choicesChanged = false
	state.options = options
	if source == "user_switch" {
		// 清深度的帧必须带上模型：只剩 clearEffort 的帧在 relay 侧是空快照，会被整个丢掉。
		if options.Model == previous.Model && !clearEffort {
			options.Model = ""
		}
		if options.Effort == previous.Effort {
			options.Effort = ""
		}
	}
	// clearEffort 是帧上的一次性指令，不进 daemon 自己存的快照（上面 state.options 已经存完）。
	options.ClearEffort = clearEffort
	p.emitRuntimeOptions(sessionID, options)
}

// persistSwitchedOptions 把换过的模型与深度写进恢复记录（恢复时按它起 TUI）。model / effort 为空保持原值，
// clearEffort 把深度置空。事务收尾与迟到的回显（claude 的 /model 回显、codex 的 thread_settings_applied）都走这里。
func (p *ProcSupervisor) persistSwitchedOptions(sessionID, model, effort string, clearEffort bool) {
	if p.state == nil || model == "" && effort == "" && !clearEffort {
		return
	}
	p.state.setModelEffort(sessionID, model, effort, clearEffort)
}

func (p *ProcSupervisor) forgetRuntimeObservation(sessionID string) {
	p.runtimeOptionsMu.Lock()
	delete(p.runtimeOptions, sessionID)
	p.runtimeOptionsMu.Unlock()
}

// recordImageConn 写入当前模型的图片能力，随 session.started 或下一帧 runtime_options 上报。
func (p *ProcSupervisor) recordImageConn(sessionID string, conn *bool) {
	if conn == nil {
		return
	}
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	if state := p.runtimeOptions[sessionID]; state != nil {
		v := *conn
		if state.options.ImageConn != nil && *state.options.ImageConn != v {
			state.imageConnChanged = true
		}
		state.options.ImageConn = &v
	}
}

func (p *ProcSupervisor) recordSendNowMode(sessionID, mode string) {
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	if state := p.runtimeOptions[sessionID]; state != nil {
		state.options.SendNowMode = mode
	}
}

func (p *ProcSupervisor) recordConnCommands(sessionID string, commands []wire.ConvCommand) {
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	if state := p.runtimeOptions[sessionID]; state != nil {
		state.options.Commands = slices.Clone(commands)
	}
}

func (p *ProcSupervisor) recordACPChoices(sessionID string, choices *wire.RuntimeChoices) {
	p.runtimeOptionsMu.Lock()
	defer p.runtimeOptionsMu.Unlock()
	state := p.runtimeOptions[sessionID]
	if state == nil {
		return
	}
	prev := state.options.Choices
	if prev == choices || prev != nil && choices != nil && slices.Equal(prev.Models, choices.Models) && slices.Equal(prev.Efforts, choices.Efforts) {
		return
	}
	state.options.Choices = choices
	state.choicesChanged = true
	if choices != nil && state.options.Source == wire.RuntimeSourceUnknown {
		state.options.Source = wire.RuntimeSourceStartup
	}
}
