package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

var permissionPreflightCache sync.Map

var preflightPermissionModeFn = preflightPermissionMode

// preflightPermissionMode asks the installed CLI parser to accept the exact enhanced permission
// shape before a durable session.started is emitted. Native/default modes need no probe. Success is
// cached for this daemon process except strict profiles, which resolve their actual runtime
// permission context on every start. Failures are never cached.
func preflightPermissionMode(ctx context.Context, spec AgentSpec, vendor string, mode wire.PermissionMode, workspaces ...string) error {
	mode = wire.PermissionMode(strings.TrimSpace(string(mode)))
	if mode == "" || mode == wire.PermissionMode("default") {
		return nil
	}
	tty := permissionSpecFor(vendor)
	workspace := ""
	if len(workspaces) > 0 {
		workspace = workspaces[0]
	}
	args, env, ok := tty.permissionArgs(string(mode))
	if !ok {
		return fmt.Errorf("permission mode %q has no safe CLI mapping", mode)
	}
	if err := preflightPermissionVersion(ctx, spec, tty.permissionModes[string(mode)].minVersion, workspace); err != nil {
		return err
	}
	if len(args) == 0 && len(env) == 0 {
		return nil
	}
	if tty.permissionModes[string(mode)].strictProjectTrust {
		if _, err := codexReadOnlyProfileContent(workspace); err != nil {
			return err
		}
		// Do not cache: user or managed config can change between starts.
		return preflightCodexStrictApproval(ctx, spec, args, workspace)
	}
	// OpenCode 2.x：预检也不能走默认模式（会连或拉起常驻服务，读到别人环境里的配置），且它的
	// `debug config` 没有 --standalone（实测 E37），改读 `api --standalone GET /api/config`。
	row, _ := rowFor(vendor)
	probeEnvPermission := row.carrierSelect != nil && len(env) > 0
	var ocFeatures opencodeFeatures
	if probeEnvPermission {
		if f, found := opencodeFeaturesForBin(ctx, spec.Bin); found {
			if f.refused() {
				return errOpencodeUndetermined
			}
			ocFeatures = f
		}
	}
	// spec.Bin 多半是裸名：先解析成真正启动的那个文件再取指纹，程序换过版本才会重试。认不出文件就不缓存。
	stamp := ""
	if resolved, ok := resolveAgentBin(spec.Bin); ok {
		stamp = modelsBinaryStamp(resolved)
	}
	key := spec.Bin + "\x00" + stamp + "\x00" + wire.VendorOf(vendor) + "\x00" + string(mode) + "\x00" + string(ocFeatures.Standalone)
	if _, ok := permissionPreflightCache.Load(key); ok && !isManagedAgentVendor(vendor) {
		return nil
	}
	var probeArgs []string
	if probeEnvPermission {
		probeArgs = []string{"debug", "config"}
		if ocFeatures.usesStandalone() {
			argv, ok := opencodeArgv(opencodeSitePreflight, ocFeatures, probeArgs...)
			if !ok {
				return errOpencodeUndetermined
			}
			probeArgs = argv
		}
	} else {
		probeArgs = append(append([]string{}, args...), "--help")
		if tty.permissionArgsAfterBase {
			probeArgs = append(append([]string{}, tty.launchBaseArgs()...), probeArgs...)
		}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	var managed *managedCmd
	if isManagedAgentVendor(vendor) {
		var err error
		managed, err = managedRuntimeCommand(probeCtx, vendor, probeArgs...)
		if err != nil {
			return err
		}
		defer func() { _ = managed.closeResolutionLock() }()
		cmd = managed.Cmd
	} else {
		cmd = agentExecCmd(probeCtx, spec.Bin, probeArgs)
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := opencodeStartGate.wait(probeCtx, ocFeatures); err != nil {
		return fmt.Errorf("permission capability probe could not start: %w", err)
	}
	result := runCappedProcess(probeCtx, cmd, 5*time.Second, managed)
	if result.startErr != nil {
		return fmt.Errorf("permission capability probe could not start: %w", result.startErr)
	}
	if result.timedOut {
		return errors.New("permission capability probe timed out")
	}
	if result.exitCode != 0 {
		return fmt.Errorf("installed %s rejected permission mode %q (exit %d): %s", wire.VendorOf(vendor), mode, result.exitCode, summarizePermissionProbe(result.stderr))
	}
	if probeEnvPermission {
		applied := opencodePermissionApplied(result.stdout, mode)
		if ocFeatures.usesStandalone() {
			applied = opencodePermissionApplied2(result.stdout, mode)
		}
		if !applied {
			return fmt.Errorf("installed opencode did not apply permission mode %q in debug config", mode)
		}
	}
	if stamp != "" {
		permissionPreflightCache.Store(key, struct{}{})
	}
	return nil
}

func preflightPermissionVersion(ctx context.Context, spec AgentSpec, minimum, workspace string) error {
	if minimum == "" {
		return nil
	}
	_, version := launchBinVersion(ctx, spec.Bin, nil, workspace, "")
	if version == "" || semver.Compare(version, "v"+minimum) < 0 {
		return fmt.Errorf("permission mode requires CLI version %s", minimum)
	}
	return nil
}

func preflightACPPermission(ctx context.Context, spec AgentSpec, profile *acpProfile, mode wire.PermissionMode, workspace string) error {
	form := profile.permissions[mode]
	if err := preflightPermissionVersion(ctx, spec, form.minVersion, workspace); err != nil {
		return err
	}
	if len(form.args) == 0 {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append(form.launchArgs(profile.argv), "--help")
	cmd := agentExecCmd(probeCtx, spec.Bin, args)
	cmd.Dir = workspace
	result := runCappedProcess(probeCtx, cmd, 5*time.Second, nil)
	if result.startErr != nil || result.timedOut || result.exitCode != 0 {
		return fmt.Errorf("installed CLI could not preflight permission mode %q", mode)
	}
	return nil
}

func opencodePermissionApplied(stdout string, mode wire.PermissionMode) bool {
	want := "ask"
	if mode == wire.PermissionMode("allow") {
		want = "allow"
	}
	var cfg struct {
		Permission json.RawMessage `json:"permission"`
	}
	if json.Unmarshal([]byte(stdout), &cfg) != nil || len(cfg.Permission) == 0 {
		return false
	}
	var scalar string
	if json.Unmarshal(cfg.Permission, &scalar) == nil {
		return scalar == want
	}
	var rules map[string]json.RawMessage
	if json.Unmarshal(cfg.Permission, &rules) != nil {
		return false
	}
	raw, ok := rules["*"]
	if !ok || json.Unmarshal(raw, &scalar) != nil {
		return false
	}
	return scalar == want
}

// opencodePermissionApplied2 读 2.x `api GET /api/config` 的回显：一个按来源排序的文档数组，后面的覆盖前面
// 的；取最后一份带 permissions 的文档，要求其中 `*`/`*` 的效果就是想要的那一档（实测 E36）。
// 只解析、不记录原文——回显里可能带用户自己配置里的路径与命令。
func opencodePermissionApplied2(stdout string, mode wire.PermissionMode) bool {
	want := "ask"
	if mode == wire.PermissionMode("allow") {
		want = "allow"
	}
	var sources []struct {
		Info struct {
			Permissions []struct {
				Action   string `json:"action"`
				Resource string `json:"resource"`
				Effect   string `json:"effect"`
			} `json:"permissions"`
		} `json:"info"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &sources) != nil {
		return false
	}
	for i := len(sources) - 1; i >= 0; i-- {
		rules := sources[i].Info.Permissions
		if len(rules) == 0 {
			continue
		}
		effect := ""
		for _, rule := range rules {
			if rule.Action == "*" && rule.Resource == "*" {
				effect = rule.Effect // 同一份文档里后写的优先
			}
		}
		return effect == want
	}
	return false
}

func summarizePermissionProbe(value string) string {
	value = sanitizeACPText(value, 300)
	if value == "" {
		return "no diagnostic output"
	}
	return value
}

// resolveSwitchPermission 是换权限的续接与预检共用的解析：与新建对话同一套（含沙箱副本），
// 结果是退回默认的算没换成，不悄悄降档；唯一例外是停前预检放行过的回滚（续回原样）。返回的 spec 用来起进程。
func (p *ProcSupervisor) resolveSwitchPermission(ctx context.Context, sessionID, vendor string, transport wire.SessionTransport, requested wire.PermissionMode, workspace string) (AgentSpec, permissionResolution, string, error) {
	spec := p.cfg.AgentSpecFor(vendor)
	bin, sandbox := p.permissionStartFailures.sandboxFS.orSystem().sandboxLaunchBin(vendor, spec.Bin)
	spec.Bin = bin
	permission, err := p.resolveStartPermission(ctx, spec, vendor, transport, requested, workspace, sandbox.fingerprint)
	_, rollback := p.permissionRollback.Load(sessionID)
	if err == nil && permission.source == wire.RuntimePermissionFallback && !(rollback && requested == "") {
		permission.errorCode = "permission_mode_unavailable"
		err = fmt.Errorf("%s cannot apply permission mode %q", vendor, requested)
	}
	return spec, permission, sandbox.fingerprint, err
}

func (m *sessionMeta) applyResolvedPermission(permission permissionResolution, fingerprint string) {
	m.permissionResolve = true
	m.permissionMode, m.permissionSource = permission.mode, permission.source
	m.permissionVersion, m.sandboxFingerprint = permission.version, fingerprint
}

// preflightSwitchModes 在停掉原进程之前确认新档与回滚档都起得来。
func (p *ProcSupervisor) preflightSwitchModes(ctx context.Context, cmd wire.SessionKill, sess adapter.Session, meta sessionMeta) error {
	p.permissionRollback.Delete(cmd.SessionID)
	if cmd.PermissionResolve {
		asBefore := false
		transport := wire.SessionTransportPTY
		if _, acp := sess.(*acpSession); acp {
			transport = wire.SessionTransportACP
		}
		for i, mode := range []wire.PermissionMode{cmd.PreflightMode, cmd.FallbackMode} {
			_, permission, _, err := p.resolveSwitchPermission(ctx, "", meta.vendor, transport, mode, meta.workspace)
			// 回滚档是默认、原对话本来就退回默认跑着：续得回原样即可。目标档退回默认仍算没换成。
			// 看进程实际跑的档：普通续接不带来由。
			unchanged := i == 1 && mode == "" && (meta.permissionMode == "" || meta.permissionMode == "default") &&
				permission.source == wire.RuntimePermissionFallback
			if err != nil && !unchanged || ctx.Err() != nil {
				return errKillPermissionMode
			}
			asBefore = asBefore || unchanged
		}
		if asBefore {
			p.permissionRollback.Store(cmd.SessionID, true)
		}
	} else {
		spec := p.cfg.AgentSpecFor(meta.vendor)
		for _, mode := range []wire.PermissionMode{cmd.PreflightMode, meta.permissionMode} {
			if ctx.Err() != nil || preflightPermissionModeFn(ctx, spec, meta.vendor, mode, meta.workspace) != nil {
				return errKillPermissionMode
			}
		}
	}
	return nil
}
