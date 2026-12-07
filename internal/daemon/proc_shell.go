package daemon

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// startShell 起一个「远端机器原生 shell 终端」会话：把用户登录 shell 跑进 PTY、
// 裸字节镜像到网页 xterm，与 agent TUI 同一 transport（复用 ptySession，不另写一套）。
//
// 安全闸（daemon 侧物理闸）：本机 KITE_DAEMON_ALLOW_SHELL 默认 off。未开 →
// **拒起 + emit session.error**「该机未开放 shell 终端」（红线 G1：诚实拒绝、绝不静默起一个无声 RCE
// 通道）。开 → spawn 登录 shell（$SHELL→passwd→/bin/sh）进 PTY，cmd.Dir=workspace，env 同 agent TUI
// （继承宿主、不注入凭据、不覆盖 HOME，见 ptyEnv）。
//
// 注意 relay 侧另有 owner-only + scope 含 shell + open/close 审计三道闸（「这个用户能不能」）；本闸是
// 「这台机愿不愿意」。两道门都必须通过，relay 侧判断由 handleWebCommand 执行。
func (p *ProcSupervisor) startShell(cmd wire.SessionStart) (string, error) {
	if !p.cfg.AllowShell {
		p.log.Warn("shell 会话被拒：本机未开放 shell 终端（KITE_DAEMON_ALLOW_SHELL 默认 off）",
			zap.String("machine", p.cfg.MachineID))
		p.emitSessionErrorForRequest(cmd.RequestID, "", "shell_disabled",
			"该机未开放 shell 终端（需在该机配置 KITE_DAEMON_ALLOW_SHELL=1 显式开启）", "")
		return "", fmt.Errorf("daemon: 本机未开放 shell 终端")
	}

	workspace := cmd.Workspace
	if workspace == "" {
		workspace = p.cfg.Workspace
	}
	// 起 shell 前硬校验工作区（同 agent 会话）：不存在 / 非绝对 / 不可访问 → fail-fast + 上报，
	// 不静默落到错目录。
	canonicalWorkspace, err := canonicalWorkspaceForCommand(workspace, cmd.WorkspacePolicy)
	if err != nil {
		p.log.Warn("shell 会话工作区校验失败，拒起", zap.String("ws", workspace), zap.Error(err))
		p.emitSessionErrorForRequest(cmd.RequestID, "", "workspace_invalid", "工作区无效："+err.Error(), "")
		return "", fmt.Errorf("daemon: %w", err)
	}
	workspace = canonicalWorkspace

	// 空 profile 保持各平台既有登录 shell；Windows 可显式选择 CMD / PowerShell。profile 是 wire
	// 白名单，不接受路径或任意可执行名，避免把 shell.open 再扩成一条命令注入协议。
	spec, err := shellSpecFor(runtime.GOOS, cmd.ShellProfile, os.Getenv, passwdLoginShell)
	if err != nil {
		p.emitSessionErrorForRequest(cmd.RequestID, "", "shell_profile_unsupported", err.Error(), "")
		return "", fmt.Errorf("daemon: %w", err)
	}
	shellBin := spec.Bin

	// Session ids share the relay namespace across machines; retain the UUID's full entropy.
	sessionID := "s_" + uuid.NewString()
	// 伪 vendor=shell → ttySpecFor("shell") 命中 Ctrl-C(0x03) 中断键（区别于 agent TUI 的 Esc）；
	// kind=shell 让 session.started 上报让 web 区分 shell 格。复用 ptySession（spawnPTYSession）——
	// 不要另写 transport。
	meta := sessionMeta{requestID: cmd.RequestID, agent: wire.SessionKindShell, vendor: wire.SessionKindShell, workspace: workspace, kind: wire.SessionKindShell, startedBy: cmd.StartedBy,
		cols: clampDim(cmd.Cols), rows: clampDim(cmd.Rows)}
	// 出生即对宽度（[残影修]）：shell 同样让 PTY 出生即 web 真实尺寸，免初始 80×24→真实宽度跳变（0 → 回落 80×24）。
	if err := p.spawnPTYSession(sessionID, spec, meta, true /*emitStarted*/, "" /*resumeKey*/, meta.cols, meta.rows); err != nil {
		return "", err
	}
	p.log.Info("起 shell 终端会话（登录 shell 进 PTY）",
		zap.String("session", sessionID), zap.String("shell", shellBin),
		zap.String("profile", string(cmd.ShellProfile)), zap.String("ws", workspace))
	return sessionID, nil
}

func shellSpecFor(goos string, profile wire.ShellProfile, getenv func(string) string, passwd func() string) (AgentSpec, error) {
	if !profile.Valid() {
		return AgentSpec{}, fmt.Errorf("不支持的 shell 类型 %q", profile)
	}
	if profile == "" {
		return loginShellSpec(goos, loginShellBinFor(goos, getenv, passwd)), nil
	}
	if goos != "windows" {
		return AgentSpec{}, fmt.Errorf("shell 类型 %q 仅适用于 Windows", profile)
	}
	switch profile {
	case wire.ShellProfileCMD:
		bin := strings.TrimSpace(getenv("COMSPEC"))
		if bin == "" {
			bin = "cmd.exe"
		}
		return AgentSpec{Bin: bin}, nil
	case wire.ShellProfilePowerShell:
		return AgentSpec{Bin: "powershell.exe", ExtraArgs: []string{"-NoLogo"}}, nil
	default:
		return AgentSpec{}, fmt.Errorf("不支持的 shell 类型 %q", profile)
	}
}

func loginShellSpec(goos, bin string) AgentSpec {
	spec := AgentSpec{Bin: bin}
	if goos == "darwin" {
		spec.ExtraArgs = []string{"-l"}
	}
	return spec
}
