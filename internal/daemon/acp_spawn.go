package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

func acpRoute(row agentRow, transport wire.SessionTransport) bool {
	return transport == wire.SessionTransportACP && row.acp != nil
}

var errACPPermissionUnsupported = errors.New("permission_mode_unsupported")

type errAgentExited struct{ code int }

func (e *errAgentExited) Error() string {
	return fmt.Sprintf("agent exited during startup (exit code %d)", e.code)
}

type acpStartupError struct {
	code         string
	cause        error
	terminalSent bool
}

func (e acpStartupError) Error() string { return e.cause.Error() }
func (e acpStartupError) Unwrap() error { return e.cause }

// errStartAborted marks a startup the daemon ended itself (permission refused,
// configuration failed, start rejected, draining). It is set before the daemon
// kills the process, so the exit watcher cannot replace the original error with
// agent_exited.
var errStartAborted = errors.New("session startup ended by the daemon")

func startupFailureCode(cause error) string {
	var exited *errAgentExited
	switch {
	case errors.As(cause, &exited):
		return "agent_exited"
	case errors.Is(cause, errStartCancelled):
		return "start_cancelled"
	default:
		return ""
	}
}

// resumeFailureCode is the code a resume run settles with: a cancelled resume
// is resume_cancelled, whichever of the start and the run saw the kill first.
func resumeFailureCode(code string) string {
	if code == "start_cancelled" {
		return "resume_cancelled"
	}
	return code
}

// barrierFailureCode is the session.done code when a reserved start barrier is
// abandoned: the startup failure when there is one, otherwise a cancelled barrier.
func barrierFailureCode(cause error) string {
	if code := startupFailureCode(cause); code != "" {
		return code
	}
	return "start_barrier_cancelled"
}

// acpSessionEnvironment 是 ACP 会话进程环境里与密钥交付有关的三项：会话号、本机 socket、daemon 路径。
// 与终端承载同名同值（proc_term.go），**不含会话凭据**：命令靠进程树身份取值，凭据只用于云鸢工具调用。
func acpSessionEnvironment(sessionID, socket, daemonBin string) []string {
	if sessionID == "" || socket == "" || daemonBin == "" {
		return nil
	}
	return []string{
		waitEventsSessionEnv + "=" + sessionID,
		waitEventsSocketEnv + "=" + socket,
		daemonBinEnv + "=" + daemonBin,
	}
}

func agentUsesACP(vendor string, transport wire.SessionTransport) bool {
	row, _ := rowFor(vendor)
	return acpRoute(row, transport)
}

// acpSessionFor 取已登记的 DSH ACP 对象；不是 DSH ACP 会话（PTY、Kimi 等）返回 nil。
func (p *ProcSupervisor) acpSessionFor(sessionID string) *acpSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, _ := p.sessions[sessionID].(*acpSession)
	return s
}

// spawnACPSession 起 `dsh --profile acp`，建对象，握手，登记。resume 为真时用 dsh-state 里记下的 nativeId 做 session/resume，
// 并把 meta.requestID（relay 的 SessionResume.RequestID）回显在 SessionStarted 上。
// 起 TUI 的红线照旧：不注入 API key、不覆盖 HOME。
func (p *ProcSupervisor) spawnACPSession(sessionID string, spec AgentSpec, meta sessionMeta, resume, emitStarted bool) (spawnErr error) {
	meta.finished = make(chan struct{})
	row, _ := rowFor(meta.vendor)
	profile := row.acp
	if profile == nil {
		return errors.New("transport_unsupported")
	}
	sessionKeyed := profile.keyEnv != "" && meta.ephemeralEnv[profile.keyEnv] != ""
	if err := p.prepareSessionApps(sessionID, &meta); err != nil {
		return err
	}
	if profile.startManaged != nil {
		if reason := runtimePlanReason(meta.keyPlan); reason != "" {
			return &runtimeKeyUnavailable{Reason: reason}
		}
	}
	settle := p.markStartingRun(sessionID, meta.lifecycleRunID)
	defer settle()
	startCtx, cancelStart := context.WithCancelCause(p.startContext(sessionID))
	defer cancelStart(nil)
	endStart := func() { cancelStart(errStartAborted) }
	deadline := time.Now().Add(runtimeACPBudget)
	if !meta.startDeadline.IsZero() && meta.startDeadline.Before(deadline) {
		deadline = meta.startDeadline
	}
	meta.startDeadline = time.Time{}
	prepCtx, cancelPrep := context.WithDeadline(startCtx, deadline)
	defer cancelPrep()
	configCtx := context.WithValue(startCtx, startPhaseKey{}, true)
	registered, startedReserved := false, false
	defer func() {
		if spawnErr != nil && !registered {
			spawnErr = p.classifyStartupFailure(sessionID, meta, context.Cause(startCtx), startedReserved, spawnErr)
		}
	}()
	var managed *managedCmd
	var cmd *exec.Cmd
	var err error
	hasAuthKey := false
	releaseProviderKey := func() {}
	providerKeyHanded := false
	defer func() {
		if !providerKeyHanded {
			releaseProviderKey()
		}
	}()
	if profile.startManaged != nil {
		managed, err = profile.startManaged(p.ctx, prepCtx, spec)
		if err != nil {
			return err
		}
		defer func() { _ = managed.closeResolutionLock() }()
		cmd = managed.Cmd
		if len(meta.ephemeralEnv) > 0 {
			cmd.Env = append([]string{}, ptyEnv()...)
			for key, value := range meta.ephemeralEnv {
				managed.ephemeralEnv = append(managed.ephemeralEnv, key+"="+value)
			}
		}
	} else {
		if profile.minVersion != "" {
			_, version := launchBinVersion(prepCtx, spec.Bin, nil, meta.workspace, "")
			if version != "" && semver.Compare(version, "v"+profile.minVersion) < 0 {
				return errors.New("transport_unsupported")
			}
		}
		args := profile.permissions[meta.permissionMode].launchArgs(profile.argv)
		cmd = agentExecCmd(p.ctx, spec.Bin, append(args, spec.ExtraArgs...))
		if profile.keyEnv != "" {
			key := meta.ephemeralEnv[profile.keyEnv]
			if key == "" {
				key = os.Getenv(profile.keyEnv)
			}
			cmd.Env = cmd.Environ()
			if key != "" {
				guard := secretEgressGuard()
				requestID := "acp-provider:" + sessionID + ":" + meta.lifecycleRunID
				value := []byte(key)
				_, guardErr := guard.Add(sessionID, requestID, value)
				clear(value)
				if guardErr != nil {
					return errors.New("ephemeral_env_invalid")
				}
				releaseProviderKey = func() { guard.Remove(requestID) }
				cmd.Env = append(envWithout(cmd.Env, profile.keyEnv), profile.keyEnv+"="+key)
			}
			hasAuthKey = key != ""
		}
	}
	cmd.Dir = meta.workspace
	var mcpServers any
	var mcpDeclared []wire.SessionMCPListingServer
	identityHandedToProcess := false
	releaseHub := func() {}
	defer func() {
		if !identityHandedToProcess {
			appMCPCredentials.release(sessionID)
			releaseHub()
		}
	}()
	var identity *mcpIdentity
	attachTools := meta.purpose != wire.SessionPurposeAutomation
	if !attachTools {
		cap := automationCapsFor(meta.vendor)
		attachTools = cap != nil && cap.Tools
	}
	if attachTools && p.mcpIdentities != nil && p.mcpSocket != "" && p.mcpDaemonBin != "" {
		var ident *mcpIdentity
		var key string
		var err error
		if profile.startManaged != nil {
			ident, key, err = issueDSHMCPIdentity(p.mcpIdentities, sessionID, meta.actionRole)
		} else {
			ident, key, err = p.mcpIdentities.issueWithProfile(sessionID, mcpPeerCredSupported, meta.toolProfile)
			if ident != nil {
				ident.markActionRole(meta.actionRole)
			}
		}
		ident.markAgentLocale(meta.agentLocale)
		if err != nil {
			return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "acp.issue_tool_identity", nil), err)
		}
		// G3：ACP 承载与终端路径同一套判据——插件认可这个形态，且系统 / 权限档 / 版本命中核对记录。
		// 打标之后 request_secret 与取值都只认这份凭据；没有记录的组合不打标，发起时就拒（G4）。
		profile := p.secretEligible != nil && p.secretEligible(meta.vendor, meta.kind, meta.purpose)
		markSecretDelivery(ident, profile, row, runtime.GOOS, meta.permissionMode, "")
		identity = ident
		servers := kiteACPMCPServers(p.mcpSocket, p.mcpDaemonBin, sessionID, key, meta.toolProfile)
		mcpDeclared = append(mcpDeclared, wire.SessionMCPListingServer{Name: mcpServerName, Transport: "stdio", Source: "kite"})
		if meta.appMCP != nil && meta.appMCP.Hub != nil {
			releaseHub = p.plugins.registerSessionHub(prepCtx, sessionID, meta.appMCP, meta.appEnv, meta.vendor)
		}
		if meta.appMCP != nil && meta.appMCP.Hub == nil {
			credentials := make([]appMCPServerCredential, 0, len(meta.appMCP.Servers))
			for _, server := range meta.appMCP.Servers {
				mcpDeclared = append(mcpDeclared, wire.SessionMCPListingServer{Name: server.Name, Transport: "stdio", Source: "app"})
				credentials = append(credentials, appMCPServerCredential{Name: server.Name, Endpoint: server.Endpoint, Token: meta.appEnv[server.TokenEnv]})
				serverEnv := []map[string]string{
					{"name": mcpSessionKeyEnv, "value": key},
					{"name": daemonEditionEnv, "value": string(configuredDaemonEdition())},
				}
				if proxy := daemonext.MCPBridgeProxyFromEnv(); proxy != "" {
					serverEnv = append(serverEnv, map[string]string{"name": daemonext.MCPBridgeProxyEnv, "value": proxy})
				}
				servers = append(servers, map[string]any{"name": server.Name, "command": p.mcpDaemonBin,
					"args": []string{"app-mcp-stdio", "--endpoint", server.Endpoint, "--socket", p.mcpSocket, "--call", sessionID, "--server", server.Name}, "env": serverEnv})
			}
			appMCPCredentials.register(sessionID, credentials)
		}
		mcpServers = servers
	}
	if meta.actionRole == wire.ActionRoleWorker && identity == nil {
		if managed == nil {
			return errKiteToolsNotConnected
		}
		return errors.New(agenttext.T(agenttext.ZH, "acp.report_tools_unavailable", nil))
	}
	defer func() {
		if identity != nil && !identityHandedToProcess {
			p.mcpIdentities.release(identity)
		}
	}()
	_, permissionEnv, _ := permissionSpecFor(meta.vendor).permissionArgs(string(meta.permissionMode))
	if profile.startManaged == nil {
		permissionEnv = profile.permissions[meta.permissionMode].env
	}
	cmd.Env = append(cmd.Environ(), permissionEnv...)
	// G3.2：ACP 进程环境补上会话号、本机 socket 与 daemon 路径（与终端承载同名同值），命令据此
	// 找到 daemon 并以进程树身份取值。**不加会话凭据**：凭据只用于云鸢工具调用，不进子命令环境。
	if identity != nil {
		cmd.Env = append(cmd.Env, acpSessionEnvironment(sessionID, p.mcpSocket, p.mcpDaemonBin)...)
	}
	meta.ephemeralEnv = nil
	for key, value := range meta.appEnv {
		if key == "LUMENLAN_MCP_TOKEN" || (hasAuthKey && key == profile.keyEnv) {
			continue
		}
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	meta.appEnv, meta.appMCP = nil, nil
	meta.appMCPLoaded = false
	var keyResult runtimeKeyResult
	if managed != nil {
		keyResult = p.runtimeKeys.EnvFor(prepCtx, meta.vendor, cmd.Env, spawnACP, meta.keyPlan)
		cmd.Env = keyResult.Env
		keyResult.Env = nil
	}
	if keyResult.Code != "" {
		return &runtimeKeyUnavailable{Reason: keyResult.Reason, RetryAfterSeconds: keyResult.RetryAfter}
	}
	handedKey := false
	cleanupPatch := func() {}
	defer func() {
		if !handedKey {
			cleanupPatch()
			if keyResult.Release != nil {
				keyResult.Release()
			}
		}
	}()
	modelOption, effortOption := meta.model, meta.effort
	var team daemonext.DSHSelection
	var teamModel string
	launchProvider, launchModel, hasLaunch := dshModelPair(meta.launchModel)
	if managed != nil && p.cfg.ContainerChannel == "team" {
		gateway := p.runtimeKeys.gateway.Load()
		if gateway == nil {
			return errors.New("container_channel_unavailable")
		}
		var err error
		team, err = gateway.channelDSHSelection("interactive")
		if err != nil {
			return err
		}
		modelOption = dshTeamStartModel(team, modelOption, resume)
		var model, effort string
		if strings.Contains(modelOption, "/") {
			// The team selection is a catalogue key (route/id). The patch carries the
			// provider; the ACP session still has to be switched to it below.
			model, effort = modelOption, effortOption
			teamModel, modelOption = modelOption, ""
		}
		selection, err := headlessSelectionArgs(meta.vendor, model, effort, "", headlessSelectionSource{
			ctx: prepCtx, bin: spec.Bin, dir: cmd.Dir, env: cmd.Env, extraArgs: spec.ExtraArgs, profile: "acp", team: team, launchModel: meta.launchModel,
		})
		if err != nil {
			return err
		}
		cleanupPatch = selection.cleanup
		cmd.Args = append(cmd.Args, selection.model...)
	} else if managed != nil {
		if !resume && modelOption != "" {
			// 值里自带厂商（数组对）才拼启动补丁；拆不开的不再硬填厂商，交给起好之后的 ACP 选项切换按目录核对。
			if provider, id, ok := dshModelPair(modelOption); ok {
				launchProvider, launchModel, hasLaunch = provider, id, true
			}
		}
		if patch := dshACPPatch(prepCtx, cmd, meta.vendor, spec.ExtraArgs, &managed.launch, keyResult.Identity.Source == "key", hasLaunch, launchProvider, launchModel); len(patch) > 0 {
			var args []string
			args, cleanupPatch, err = stageDSHPatch("", patch)
			if err != nil {
				return err
			}
			cmd.Args = append(cmd.Args, args...)
		}
	}
	if err := prepCtx.Err(); err != nil {
		return err
	}
	setProcGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr lockedBuffer
	stderrGuard := newRuntimeGuardWriter(&stderr)
	cmd.Stderr = stderrGuard
	stream := p.acpConvStream(sessionID, meta.vendor, meta.workspace, managed)
	s := newACPSession(dshOptions{
		HandshakeTimeout: -1,
		Identity:         dshIdentity{ProjectID: meta.actionProjectID, WorkOrderID: meta.actionWorkOrderID, Role: meta.actionRole, Attempt: meta.actionAttempt, PermissionMode: meta.permissionMode, Purpose: meta.purpose},
		SessionID:        sessionID, Workspace: meta.workspace, Agent: meta.agent, Cmd: cmd, Emit: p.emit, Log: p.log,
		LedgerDir: p.deliveryDir(sessionID), RecordsDir: p.acpRecordsDir(profile), RequestID: meta.requestID, MCPServers: mcpServers,
		MCPDeclared: mcpDeclared, AppMCPUnavailable: meta.appMCPUnavailable,
		Vendor: meta.vendor, Profile: profile, AuthKeyPresent: hasAuthKey, ModelKeyOn: p.modelKeysOn,
		EmitTerminal:  p.emitTerminal,
		EmitTimed:     p.snapshotExit(),
		RecordUpload:  p.recordUpload,
		ConvStream:    stream,
		MachineID:     daemonMachineID(p.cfg),
		NoteConvShape: p.noteConvShape,
	})
	s.turnArbiter = p.sessionTurnArbiter(sessionID, meta.vendor)
	s.lifecycleRunID, s.initialClass = meta.lifecycleRunID, meta.initialPromptClass
	deferredTerminal := meta.run != nil && meta.run.runID != ""
	s.terminalOwner.Store(acpTerminalDeferred)
	defer func() {
		if !registered {
			p.releaseUnregisteredACP(s, sessionID, meta, startCtx, endStart)
		}
	}()
	if managed != nil {
		s.runtimeVersion = managed.launch.RuntimeVersion
	}
	if managed != nil && keyResult.Identity.Source == "local" {
		s.onLocalResult = p.runtimeKeys.localObserver(managed.launch.PairID + ":" + managed.launch.NodeDir + ":" + managed.launch.DSHDir)
	}
	if p.dshAskAnswer != nil {
		s.onAskAnswered = func(waitID string, ids []string) error { return p.dshAskAnswer(sessionID, waitID, ids) }
	}
	_, nativeID, rerr := s.restore()
	if rerr != nil {
		return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "acp.read_state_failed", nil), rerr)
	}
	if resume && nativeID == "" {
		return errors.New("dsh: no native session to resume")
	}
	start, wait := cmd.Start, cmd.Wait
	if managed != nil {
		managed.withRuntimeKey(keyResult)
		start, wait = managed.Start, managed.Wait
	}
	commons := p.beginSessionCommons(sessionID, meta)
	defer commons.abort()
	if err := prepCtx.Err(); err != nil {
		return err
	}
	startErr := start()
	cancelPrep()
	clearEnvSecret(cmd)
	if startErr != nil {
		return startErr
	}
	s.openConvStream()
	handedKey = true
	var envNames []string
	if managed != nil {
		envNames = managed.envNames
	}
	argvShape := dshArgvShape(cmd.Args)
	p.mcpIdentities.bindPID(sessionID, cmd.Process.Pid)
	identityHandedToProcess = true
	providerKeyHanded = true
	s.peer = acp.NewPeer(in, out, s.handleRequest, s.handleNotification)
	s.peer.AfterRespond = s.afterACPResponse
	peerDone := make(chan struct{})
	go func() {
		waitErr := wait()
		// Record the exit before releasing anyone waiting on processDone, so a
		// startup error is classified the same way however the goroutines run.
		cancelStart(&errAgentExited{code: s.exitCode()})
		s.markProcessDone()
		cleanupPatch()
		stderrGuard.Close()
		// 进程退出留一条记录（退出码 + stderr 尾部）：对话被关时据此分辨是 DSH 自己退出还是别处关的（rc5 P41）。
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		p.log.Info("DSH ACP 进程退出", zap.String("session", sessionID), zap.Int("exitCode", exitCode),
			zap.Bool("waitErr", waitErr != nil), zap.String("stderrTail", dshStderrTail(sessionID, stderr.String())),
			zap.Strings("lastStdoutMethods", s.peerRecentMethods()), zap.Strings("envNames", envNames), zap.Strings("argv", argvShape))
		appMCPCredentials.release(sessionID)
		releaseHub()
		if identity != nil {
			p.mcpIdentities.release(identity) // 会话进程退出：密钥作废
		}
		s.onProcessExit(waitErr)
		<-peerDone // retain fingerprints until ACP buffered output has drained
		releaseProviderKey()
		if keyResult.Release != nil {
			keyResult.Release()
		}
	}()
	defer killOnStartCancel(startCtx, cmd, s)()
	go func() {
		defer close(peerDone)
		s.serveACP(p.ctx)
	}()
	resumeID := ""
	if resume {
		resumeID = nativeID
	}
	if err := s.handshake(startCtx, resumeID); err != nil {
		if !errors.Is(err, acp.ErrClosed) {
			cancelStart(err)
		}
		s.killProcess()
		if tail := stderr.String(); tail != "" {
			return fmt.Errorf("%w (%s)", err, truncateACPRunes(tail, 300))
		}
		return err
	}
	if managed == nil && (s.permissionUnapplied || s.permissionMetaRejected) {
		if row.permissionDirection(string(meta.permissionMode)) != permissionRelaxing {
			endStart()
			_ = s.ForceKill()
			return errACPPermissionUnsupported
		}
		version := s.permissionCLIVersion
		if version == "" {
			version = meta.permissionVersion
		}
		p.permissionStartFailures.withSandbox(meta.sandboxFingerprint).record(meta.vendor, version, string(meta.permissionMode), permissionRefused)
		if meta.permissionResolve {
			_ = s.ForceKill()
			return resumeSpawnError{code: "permission_mode_unavailable", cause: errACPPermissionUnsupported}
		}
		s.fallBackToDefaultPermission(&meta)
		resetSecretDelivery(identity)
		eligible := p.secretEligible != nil && p.secretEligible(meta.vendor, meta.kind, meta.purpose)
		markSecretDelivery(identity, eligible, row, runtime.GOOS, meta.permissionMode, "")
	}
	if managed != nil {
		if resume && hasLaunch {
			s.mu.Lock()
			current := s.modelNativeLocked()
			s.mu.Unlock()
			if current != meta.launchModel {
				err = s.configureContext(configCtx, meta.launchModel, "")
			}
			if err != nil && !errors.Is(err, errDSHClosed) {
				reason := "not_confirmed"
				if err.Error() == wire.SwitchReasonModelNotListed {
					reason = "not_listed"
				}
				meta.unapplied = append(meta.unapplied, wire.UnappliedDetail{Code: "model", Reason: reason})
				err = nil
			}
		} else if teamModel != "" {
			err = s.configureTeamContext(configCtx, team, teamModel, effortOption)
		} else {
			s.mu.Lock()
			current := s.modelNativeLocked()
			s.mu.Unlock()
			if modelOption == current {
				modelOption = ""
			}
			err = s.configureContext(configCtx, modelOption, effortOption)
		}
	}
	if err != nil {
		endStart()
		s.Close()
		return fmt.Errorf("configure DSH: %w", err)
	}
	if managed == nil {
		requested, effort := meta.model, meta.effort
		var models []string
		s.mu.Lock()
		if acpModelsHandshake(meta.vendor) && !sessionKeyed && p.onACPModelsObserved != nil {
			models = acpModelValues(s.configOptions)
		}
		if resume {
			requested = s.selectedModel
			effort = ""
		}
		current := s.modelNativeLocked()
		s.mu.Unlock()
		if requested == current {
			requested = ""
		}
		if err := s.configureContext(configCtx, requested, effort); err != nil {
			if errors.Is(err, errDSHClosed) {
				s.Close()
				return err
			}
			actual, _ := s.configValues()
			code, reason := "model", "not_confirmed"
			if requested == "" || actual == requested {
				code = "effort"
			}
			if err.Error() == wire.SwitchReasonModelNotListed || err.Error() == wire.SwitchReasonEffortNotListed {
				reason = "not_listed"
			}
			meta.unapplied = append(meta.unapplied, wire.UnappliedDetail{Code: code, Reason: reason})
		}
		if len(models) > 0 {
			p.onACPModelsObserved(meta.agent, models)
		}
	}
	if resume {
		s.mu.Lock()
		selected := s.selectedEffort
		current := s.config[dshOptEffort]
		s.mu.Unlock()
		if selected != "" && selected != current {
			if err := s.configureContext(configCtx, "", selected); err != nil {
				if errors.Is(err, errDSHClosed) {
					s.Close()
					return err
				}
				reason := "not_confirmed"
				if err.Error() == wire.SwitchReasonEffortNotListed {
					reason = "not_listed"
				}
				meta.unapplied = append(meta.unapplied, wire.UnappliedDetail{Code: "effort", Reason: reason})
			}
		}
	}
	if cause := context.Cause(startCtx); cause != nil {
		return cause
	}
	actualModel, actualEffort := s.configValues()
	if managed == nil {
		meta.model, meta.effort = actualModel, actualEffort
	}
	if meta.permissionFallback != nil {
		meta.unapplied = append(meta.unapplied, *meta.permissionFallback)
	}
	if resume && !meta.permissionResolve {
		meta.permissionSource = ""
	}
	meta.mcpIdentity = identity
	if actualModel != "" {
		meta.model = actualModel
	}
	if actualEffort != "" {
		meta.effort = actualEffort
	}
	// ACP echoes are actual evidence, including on resume; do not read machine defaults.
	p.prepareRuntimeOptions(sessionID, meta, false, false)
	// 连接收不了图片要随 session.started 交出去：网页据此在发送前说「这个对话发不了图片」，
	// 提前校验图片能力，避免用户发送图片后整条消息被拒。
	p.recordImageConn(sessionID, s.imageConn())
	p.recordSendNowMode(sessionID, s.sendNowMode, s.steerCap && s.sendNowMode == wire.SendNowTurnEnd)
	p.recordConnCommands(sessionID, s.commands())
	s.mu.Lock()
	if !resume {
		s.lastEchoModel, s.lastEchoEffort = "", ""
	}
	s.selectionLive = !resume
	s.noteSelectionEchoLocked()
	s.selectionLive = true
	startChoices := s.choicesLocked()
	s.mu.Unlock()
	p.recordACPChoices(sessionID, startChoices)
	if emitStarted {
		meta.transport = wire.SessionTransportACP
		frame, ferr := p.sessionStartedFrame(sessionID, meta, false)
		if ferr != nil {
			endStart()
			s.Close()
			return ferr
		}
		if gerr := p.reserveAndAwaitSessionStartedContext(resumeBarrierContext(startCtx, meta.run), frame, 0); gerr != nil {
			var barrier startBarrierFailed
			startedReserved = errors.As(gerr, &barrier)
			endStart()
			if meta.resumeSnapshot == nil {
				_ = s.Close()
			}
			return fmt.Errorf("durable session.started: %w", gerr)
		}
		startedReserved = true
	}
	p.mu.Lock()
	if cause := context.Cause(startCtx); cause != nil {
		p.mu.Unlock()
		return cause
	}
	if meta.run != nil && meta.run.cancelled.Load() {
		p.mu.Unlock()
		endStart()
		_ = s.ForceKill()
		return context.Cause(meta.run.ctx)
	}
	if p.draining.Load() {
		p.mu.Unlock()
		endStart()
		_ = s.ForceKill()
		if emitStarted {
			if deferredTerminal {
				return resumeSpawnError{code: "upgrade_draining", cause: errUpgradeDraining}
			}
			p.rejectSessionStart(meta.requestID, sessionID, meta.lifecycleRunID, "upgrade_draining", errUpgradeDraining.Error(), "")
		}
		return errUpgradeDraining
	}
	if !s.terminalOwner.CompareAndSwap(acpTerminalDeferred, acpTerminalNone) {
		p.mu.Unlock()
		s.mu.Lock()
		message := s.deferredCloseMessage
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", errDSHClosed, message)
	}
	meta.transport = wire.SessionTransportACP
	p.registerSessionLocked(sessionID, s, meta)
	registered = true
	commons.keep()
	p.mu.Unlock()
	s.mu.Lock()
	s.onConfig = func(_, _ string, _ bool) {
		s.mu.Lock()
		model := s.config[dshOptModel]
		effort, hasEffort := s.config[dshOptEffort]
		choices := s.choicesLocked()
		s.mu.Unlock()
		p.recordImageConn(sessionID, s.imageConn())
		p.recordACPChoices(sessionID, choices)
		p.changeSessionOptionsClear(sessionID, model, effort, wire.RuntimeSourceUserSwitch, s.clock.Now(), !hasEffort)
	}
	actualModel, actualEffort = s.config[dshOptModel], s.config[dshOptEffort]
	startChoices = s.choicesLocked()
	s.mu.Unlock()
	p.recordACPChoices(sessionID, startChoices)
	p.observeInitialOptions(sessionID, actualModel, actualEffort, s.clock.Now())
	if emitStarted && p.commitSessionStarted != nil {
		p.commitSessionStarted(sessionID)
	}
	if emitStarted {
		p.emitSessionReady(sessionID, meta)
	}
	// 行动成员登记前就等到了首次列出：那时 onListed 找不到这个会话，记不上，这里按首次列出补报。
	if identity != nil && identity.toolsListedAt.Load() != 0 {
		p.noteKiteToolsAttached(sessionID, identity, true)
	}
	if managed == nil {
		go func() {
			if !errors.Is(awaitAgentToolsReady(p.ctx, s.processDone, identity), errKiteToolsNotConnected) {
				return
			}
			select {
			case <-s.processDone:
			default:
				p.noteKiteToolsAttached(sessionID, identity, false)
			}
		}()
	}
	go func() {
		s.Run()
		p.mu.Lock()
		removed := p.sessions[sessionID] == s
		if removed {
			p.noteRunFinishingLocked(sessionID, meta)
			delete(p.sessions, sessionID)
			delete(p.sessMeta, sessionID)
			delete(p.sessActivity, sessionID)
		}
		p.mu.Unlock()
		defer p.finishRunCleanup(sessionID, meta)
		if removed {
			p.deltas.forget(sessionID)
			s.mu.Lock()
			upgradeStopped := s.upgradeStopped
			s.mu.Unlock()
			p.endSessionCommons(sessionID, upgradeStopped)
		}
		p.noteSessionClosed(removed)
	}()
	// 上一个对象留下的、可能已经写出的送达：握手成功、登记之后对 relay 回报 uncertain（不重发）。
	s.announceRecovered()
	s.reportRestoredShapes()
	if meta.initialPrompt != "" && meta.initialDeliveryID == "" {
		go func() { _, _ = s.submitInitial(meta.initialPrompt, meta.initialPromptClass) }()
	}
	s.mu.Lock()
	agentSession := s.agentID
	s.mu.Unlock()
	p.emitSessionAppsNotice(sessionID, meta)
	p.log.Info("起 DSH ACP 会话", zap.String("session", sessionID), zap.String("agentSession", agentSession), zap.Bool("resumed", resume))
	return nil
}

// acpConvStream creates the ingest stream of a new ACP session, or nil when no relay link carries conversations.
func (p *ProcSupervisor) acpConvStream(sessionID, vendor, workspace string, managed *managedCmd) *convStream {
	if p.convLink == nil {
		return nil
	}
	version := ""
	if managed != nil {
		version = managed.launch.RuntimeVersion
	}
	return p.convLink.newConvStream(sessionID, vendor, version, "", workspace)
}

// openConvStream starts uploading once the agent process has started.
func (s *acpSession) openConvStream() {
	if s.convStream == nil {
		return
	}
	s.convStream.resyncWith = s.resyncACPConv
	s.convStream.open(s.proj, s.proj.ItemCount() != 0, 0)
}

func (s *acpSession) resyncACPConv(state wire.ConvStreamState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stream := s.convStream
	// A closed session has no live work left to wait for, and nothing would wake the uploader again.
	if s.state != dshClosed && s.proj.HasUnfinalizedWork() {
		stream.deferResync(state)
		return
	}
	stream.beginResync()
	cursor := wire.ConvCursor{Gen: state.Gen}
	if state.Cursor != nil {
		cursor = *state.Cursor
	}
	s.proj.Seed(state.MaxSeq, cursor, state.Committed)
	_, events, _, incomplete := s.rec.replayHistory()
	// The replay counts the recorded patches again.
	s.patchBytes = 0
	s.restoreProjectionHistory(events)
	// Seed dropped the question cards that are still open; they are not in the record.
	for _, ask := range s.asks {
		if w := s.waits[ask.WaitID]; w != nil && ask.ClosedAt.IsZero() {
			s.openWaitLocked(w)
		}
	}
	if incomplete {
		stream.markIncomplete(s.rec.path, "head_skipped")
	}
	if s.state == dshClosed {
		s.proj.DSHProcessExited(s.clock.Now().UnixMilli())
	}
	stream.markCaughtUp()
	stream.finishResync(state)
}

func (l *RelayLink) finishOrphanACPConvs() {
	if l.sup.state.path == "" {
		return
	}
	root := filepath.Join(filepath.Dir(l.sup.state.path), "session-deliveries")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, dir := range dirs {
		if l.sup.ctx.Err() != nil {
			return
		}
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(root, dir.Name())
		st, err := loadDSHState(path)
		if err != nil || st.ClosedAt.IsZero() {
			continue
		}
		sid := st.SessionID
		if sid == "" {
			ledger, err := loadDeliveryLedger(path)
			if err != nil {
				continue
			}
			sid = ledger.SessionID
		}
		if sid != "" && deliveryDigest(sid) == dir.Name() {
			l.replayEndedACPConv(sid, st)
		}
	}
}

func (l *RelayLink) replayEndedACPConv(sessionID string, st dshStateDoc) {
	row, ok := rowFor(st.vendorOrLegacy())
	if !ok || row.acp == nil {
		return
	}
	slots := l.convReplaySem()
	select {
	case slots <- struct{}{}:
	case <-l.sup.ctx.Done():
		return
	}
	defer func() { <-slots }()
	rec := newDSHRecorder(l.sup.acpRecordsDir(row.acp), sessionID)
	if rec.size == 0 {
		return
	}
	stream := l.newConvStream(sessionID, st.vendorOrLegacy(), "", "", st.Workspace)
	if stream == nil {
		return
	}
	stream.req.Existing = true
	opt := convproj.Options{SessionID: sessionID, Vendor: acpProjectionVendor, Cwd: st.Workspace, Mask: convMaskBeforeClip}
	stream.options(&opt)
	proj := convproj.New(opt)
	s := &acpSession{id: sessionID, proj: proj}
	_, events, _, incomplete := rec.replayHistory()
	if incomplete {
		stream.markIncomplete(rec.path, "head_skipped")
	}
	stream.resyncWith = func(state wire.ConvStreamState) {
		stream.beginResync()
		cursor := wire.ConvCursor{Gen: state.Gen}
		if state.Cursor != nil {
			cursor = *state.Cursor
		}
		proj.Seed(state.MaxSeq, cursor, state.Committed)
		s.restoreProjectionHistory(events)
		endedAt := st.ClosedAt.UnixMilli()
		proj.DSHProcessExited(endedAt)
		stream.markCaughtUp()
		stream.end(endedAt, wire.ConvRecordOutcome{Code: st.CloseCode}, !incomplete)
		stream.finishResync(state)
	}
	stream.open(proj, false, 0)
	ctx, cancel := context.WithTimeout(l.sup.ctx, 15*time.Minute)
	defer cancel()
	select {
	case <-stream.done:
	case <-ctx.Done():
		stream.mu.Lock()
		stream.mode = convStreamClosed
		stream.mu.Unlock()
		stream.signal()
		<-stream.done
	}
}

// dshResumeState 读出 ACP 对象的续接信息（工作区、智能体名）。没有 nativeId 就不是一个能续接的 ACP 会话。
func (p *ProcSupervisor) dshResumeState(sessionID string) (dshStateDoc, bool, error) {
	if p.state == nil || p.state.path == "" {
		return dshStateDoc{}, false, nil
	}
	// A read must not register the session in the delivery ledger's reverse index.
	dir := filepath.Join(filepath.Dir(p.state.path), "session-deliveries", deliveryDigest(sessionID))
	st, err := loadDSHState(dir)
	if err != nil {
		return dshStateDoc{}, false, fmt.Errorf("%w: %v", errDSHStateCorrupt, err)
	}
	if st.NativeID == "" || st.Workspace == "" {
		return dshStateDoc{}, false, nil
	}
	return st, true, nil
}

// acpResumableIDs 列出本机已结束、能按原 nativeId 接回的 ACP 会话（Hello.ResumableSessions 的 ACP 部分）。
// ACP 会话不写 tui-sessions，续接凭据只在 session-deliveries/<digest>/dsh-state.json；目录名是 sessionID 的摘要，
// 会话 id 取同目录送达账本里记下的 sessionId，并以摘要回核。各情形落的记录：
//   - 升级关停（closeForUpgrade）与普通关闭（Close / CloseAll）：closeLocked 写 dsh-state，带 closedAt、nativeId、workspace；
//   - daemon 崩溃 / 进程被杀：dsh-state 停在运行中的样子（closedAt 为空），关闭时的可恢复判定没有发生，不报；
//   - 升级强杀（ForceKill）：dsh-state 冻结、不写 closedAt，不报；
//   - 用户删除（ForgetSession）：整个账本目录删掉，自然不报。
//
// 超出 endedRecordTTL / maxEndedRecords 的与 TUI 记录同口径不报；仍在跑的会话不报。
func (p *ProcSupervisor) acpResumableIDs() []string {
	found := p.acpResumableStates()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(found))
	for _, c := range found {
		if c.id == "" {
			continue
		}
		if _, running := p.sessions[c.id]; !running {
			out = append(out, c.id)
		}
	}
	return out
}

// acpOnResumableList reports whether sessionID's saved ACP state is on the
// resumable list: the same window and count acpResumableIDs reports by. It
// keys by the state directory, so a session that never wrote a delivery
// ledger is judged by the same rule.
func (p *ProcSupervisor) acpOnResumableList(sessionID string) bool {
	digest := deliveryDigest(sessionID)
	for _, c := range p.acpResumableStates() {
		if c.digest == digest {
			return true
		}
	}
	return false
}

type acpResumableState struct {
	digest, id string
	closedAt   time.Time
}

// acpResumableStates lists resumable ACP states inside endedRecordTTL, newest
// first and at most maxEndedRecords. id is empty when the directory has no
// delivery ledger naming the session.
func (p *ProcSupervisor) acpResumableStates() []acpResumableState {
	if p.state == nil || p.state.path == "" {
		return nil
	}
	root := filepath.Join(filepath.Dir(p.state.path), "session-deliveries")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	cutoff := timeNow().Add(-endedRecordTTL)
	var found []acpResumableState
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(root, dir.Name())
		st, err := loadDSHState(path)
		if err != nil || !acpStateResumable(st) || st.ClosedAt.Before(cutoff) {
			continue
		}
		c := acpResumableState{digest: dir.Name(), closedAt: st.ClosedAt}
		if ledger, err := loadDeliveryLedger(path); err == nil && ledger.SessionID != "" && deliveryDigest(ledger.SessionID) == dir.Name() {
			c.id = ledger.SessionID
		}
		found = append(found, c)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].closedAt.After(found[j].closedAt) })
	if len(found) > maxEndedRecords {
		found = found[:maxEndedRecords]
	}
	return found
}

// acpStateResumable checks the saved context. Third-party peers still need
// to advertise a profile-approved method on the next handshake.
func acpStateResumable(st dshStateDoc) bool {
	if st.ClosedAt.IsZero() || st.NativeID == "" || st.Workspace == "" {
		return false
	}
	row, ok := rowFor(st.vendorOrLegacy())
	return ok && row.acp != nil &&
		(row.acp.startManaged != nil || st.ResumeMethod != "" || row.acp.resume != 0)
}

// resumeACP 用 relay 的 SessionResume 续接一个 ACP 会话：新建对象、新 runId，SessionStarted.RequestID 回显
// relay 带来的值；旧对象留下的未决送达判 uncertain、不重发。
func (p *ProcSupervisor) resumeACP(cmd wire.SessionResume, st dshStateDoc, deadline time.Time, run *resumeRun) error {
	snapshot := st
	vendor := st.vendorOrLegacy()
	if st.Identity.Purpose == wire.SessionPurposeAutomation && cmd.Purpose == "" {
		st.Identity.Purpose = ""
		st.Identity.PermissionMode = ""
		st.Asks = nil
	}
	if cmd.PermissionMode != "" && !cmd.PermissionResolve {
		if !validResumePermissionMode(vendor, cmd.PermissionMode) {
			p.finishResumeRun(run, "permission_mode_invalid", true, "", nil)
			return errors.New("permission_mode_invalid")
		}
		st.Identity.PermissionMode = cmd.PermissionMode
	}
	spec := p.cfg.AgentSpecFor(vendor)
	workspace, err := canonicalWorkspaceForCommand(st.Workspace, cmd.WorkspacePolicy)
	if err != nil {
		p.finishResumeRun(run, "resume_no_context", true, agenttext.T(agenttext.ZH, "acp.resume_workspace_missing", nil), nil)
		return fmt.Errorf("%s %s: %w", agenttext.T(agenttext.ZH, "acp.resume_workspace_invalid", nil), cmd.SessionID, err)
	}
	var permission permissionResolution
	var fingerprint string
	if cmd.PermissionResolve {
		spec, permission, fingerprint, err = p.resolveSwitchPermission(run.ctx, cmd.SessionID, vendor, wire.SessionTransportACP, cmd.PermissionMode, workspace)
		if err != nil {
			p.finishResumeRun(run, permission.errorCode, true, "", nil)
			return fmt.Errorf("daemon: resume permission mode: %w", err)
		}
		st.Identity.PermissionMode = permission.mode
	}
	resumed := true
	meta := sessionMeta{run: run, resumeSnapshot: &snapshot, lifecycleRunID: cmd.RunID, appMCP: cmd.AppMCP, appEnv: cmd.AppEnv, appMCPLoaded: true, appMCPUnavailable: cmd.AppMCPUnavailable, keyPlan: runtimePlan(cmd.KeySource, cmd.KeyVersion), startDeadline: deadline, actionProjectID: st.Identity.ProjectID, actionWorkOrderID: st.Identity.WorkOrderID, actionRole: st.Identity.Role, actionAttempt: st.Identity.Attempt, permissionMode: st.Identity.PermissionMode, purpose: st.Identity.Purpose, agent: st.Agent, vendor: vendor, workspace: workspace, launchModel: st.SelectedModel, requestID: cmd.RequestID, transport: wire.SessionTransportACP, resumed: &resumed, initialPromptClass: st.InitialPromptClass}
	if cmd.PermissionResolve {
		meta.applyResolvedPermission(permission, fingerprint)
	}
	if err := p.bindArbiterResume(cmd.SessionID, vendor, cmd.RunID); err != nil {
		p.finishResumeRun(run, "arbiter_unavailable", true, err.Error(), nil)
		return err
	}
	if err := p.spawnACPSession(cmd.SessionID, spec, meta, true, true); err != nil {
		var startup acpStartupError
		if errors.As(err, &startup) {
			// A resume settles through its run even before the start
			// reservation: a durable session.done carrying the run ID.
			if code := resumeFailureCode(startup.code); !startup.terminalSent {
				p.finishResumeRun(run, code, code != "resume_cancelled", startup.Error(), nil)
			}
			return err
		}
		if errors.Is(err, errRuntimeMarkerFailed) {
			p.finishResumeRun(run, "runtime_marker_failed", true, "", nil)
			return err
		}
		var keyErr *runtimeKeyUnavailable
		if errors.As(err, &keyErr) {
			p.finishResumeRun(run, keyErr.sessionErrorCode(), true, "", keyErr.RetryAfterSeconds)
			return err
		}
		p.finishResumeSpawnFailure(run, err, agenttext.T(agenttext.ZH, "acp.resume_failed", agenttext.P{"error": err}))
		return err
	}
	return nil
}

func (p *ProcSupervisor) restoreACPResumeRecord(sid string, snapshot dshStateDoc) error {
	dir := filepath.Join(filepath.Dir(p.state.path), "session-deliveries", deliveryDigest(sid))
	current, err := loadDSHState(dir)
	if err == nil {
		snapshot.NativeIDs = slices.Clone(snapshot.NativeIDs)
		for _, id := range current.NativeIDs {
			if !slices.Contains(snapshot.NativeIDs, id) {
				snapshot.NativeIDs = append(snapshot.NativeIDs, id)
			}
		}
	}
	return saveDurableJSON(dir, dshStateFile, snapshot)
}

func dshTeamStartModel(team daemonext.DSHSelection, selected string, resume bool) string {
	if selected == "" && !resume {
		if model, ok := team.Default(); ok {
			return model
		}
	}
	return selected
}

// issueDSHMCPIdentity 为 DeepSeek 对话签发云鸢 MCP 身份：签发、标行动角色、标可走原生提问，三步一处完成。
// 🔴 真机门也调这一处：DSH 的 MCP 客户端会探 resources/list，只有带「可提问」标记的身份才答空清单；
// 答 method not found 时 DSH 会在 ACP 标准输出写调试行，破坏协议连接。
func issueDSHMCPIdentity(ids *mcpIdentityRegistry, sessionID string, role wire.ActionRole) (*mcpIdentity, string, error) {
	ident, key, err := ids.issue(sessionID, mcpPeerCredSupported)
	if err != nil {
		return nil, "", err
	}
	ident.markActionRole(role)
	ident.markDSHAskEligible()
	return ident, key, nil
}

// dshStderrTail 取 stderr 最后 300 个字符：先整体遮密钥再截，切点不会留下半截密钥。
func dshStderrTail(sessionID, text string) string {
	masked, _ := secretEgressGuard().String(strings.TrimSpace(text))
	runes := []rune(secretText(sessionID, masked))
	if len(runes) > 300 {
		return "…" + truncateACPRunes(string(runes[len(runes)-300:]), 300)
	}
	return string(runes)
}

// dshArgvShape 是 argv 的形态：可执行文件只留文件名，以 - 开头的选项原样保留，其余取值一律换成 <value>。
// 只用于诊断日志（rc6 P57），不带路径与取值。
func dshArgvShape(args []string) []string {
	out := make([]string, 0, len(args))
	for i, arg := range args {
		switch {
		case i == 0:
			out = append(out, filepath.Base(arg))
		case strings.HasPrefix(arg, "-"):
			name, _, _ := strings.Cut(arg, "=")
			out = append(out, name)
		default:
			out = append(out, "<value>")
		}
	}
	return out
}

// classifyStartupFailure turns a failed start whose context records why it
// ended (the agent exited, or the start was cancelled) into an acpStartupError.
// Once session.started was reserved the run's terminal is sent here, so the
// caller only reports it.
func (p *ProcSupervisor) classifyStartupFailure(sessionID string, meta sessionMeta, cause error, startedReserved bool, spawnErr error) error {
	var settled acpStartupError
	if errors.As(spawnErr, &settled) {
		return spawnErr
	}
	code := startupFailureCode(cause)
	if code == "" {
		return spawnErr
	}
	if startedReserved {
		if meta.run != nil && meta.run.runID != "" {
			p.finishResumeRun(meta.run, resumeFailureCode(code), false, cause.Error(), nil)
		} else {
			p.emitStartupDone(sessionID, meta.lifecycleRunID, code, cause.Error())
		}
	}
	return acpStartupError{code: code, cause: cause, terminalSent: startedReserved}
}

// releaseUnregisteredACP closes a session that never registered. A cancelled
// start also kills the process group; a failed resume restores its record.
func (p *ProcSupervisor) releaseUnregisteredACP(s *acpSession, sessionID string, meta sessionMeta, startCtx context.Context, endStart func()) {
	if s.cmd != nil && s.cmd.Process != nil {
		endStart()
		if errors.Is(context.Cause(startCtx), errStartCancelled) {
			killProcGroup(s.cmd)
		}
		_ = s.Close()
	} else {
		s.closeOutWith(nil)
	}
	if meta.resumeSnapshot == nil {
		return
	}
	s.mu.Lock()
	s.recordReleased = true
	s.mu.Unlock()
	if err := p.restoreACPResumeRecord(sessionID, *meta.resumeSnapshot); err != nil {
		p.log.Error("ACP 续接失败后未能写回原始记录", zap.String("session", sessionID), zap.Error(err))
	}
}

// killOnStartCancel kills the starting process as soon as the start is
// cancelled, without waiting for the step in progress. Call the result to stop.
func killOnStartCancel(startCtx context.Context, cmd *exec.Cmd, s *acpSession) func() bool {
	return context.AfterFunc(startCtx, func() {
		if errors.Is(context.Cause(startCtx), errStartCancelled) {
			killProcGroup(cmd)
			s.killProcess()
		}
	})
}
