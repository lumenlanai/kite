package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) adminRunToolCall(ctx context.Context, owner, credential, name string, raw json.RawMessage) (any, error) {
	c, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok || c.ID == "" || c.ID != credential || c.Owner != owner {
		return nil, errors.New("scope_denied")
	}
	session := callerSessionOf(c)
	if c.Source == "session" {
		s, ok := a.sessions.Get(session)
		if !ok || !attendedSession(s) {
			return nil, errors.New("scope_denied")
		}
	}
	switch name {
	case sessiontools.RequestAdminRun:
		var args struct {
			MachineID string            `json:"machineId"`
			Template  string            `json:"template"`
			Args      map[string]string `json:"args"`
			Key       string            `json:"idempotencyKey"`
		}
		if jsonx.DecodeStrict(raw, &args) != nil {
			return nil, errors.New("invalid_arguments")
		}
		if !a.adminOwns(owner, args.MachineID) {
			return nil, errors.New("not_found")
		}
		if c.MachineMode == machineModeExhausted || !machineInCredentialScope(ctx, args.MachineID) {
			return nil, errors.New("scope_denied")
		}
		if strings.TrimSpace(args.Key) == "" {
			normalized, _ := json.Marshal(args)
			hash := sha256.Sum256(normalized)
			key, err := a.derivedKeys.resolve(ctx, owner, credential, name, hex.EncodeToString(hash[:]))
			if err != nil {
				return nil, err
			}
			args.Key = key.Key
		}
		if !ids.ValidIdemKey(args.Key) {
			return nil, errors.New("invalid_arguments")
		}
		r, failure := a.createAdminRun(owner, args.MachineID, args.Key, string(a.accountAgentLocale(owner)), wire.AdminRunRequest{
			Kind: "template", Template: args.Template, Args: args.Args,
		}, adminInitiator{id: credential, name: orDefault(c.Name, "智能体"), session: session, agent: true})
		if failure != nil {
			return nil, adminMCPError(failure)
		}
		out := map[string]any{"runId": r.id, "state": r.state(), "meaning": adminRunMeaning(r)}
		if id := r.decisionID(); id != "" {
			out["decisionId"] = id
		}
		return out, nil
	case sessiontools.GetAdminRun, sessiontools.CancelAdminRun:
		var args struct {
			RunID       string `json:"runId"`
			WaitSeconds int    `json:"waitSeconds,omitempty"`
		}
		if jsonx.DecodeStrict(raw, &args) != nil || args.WaitSeconds < 0 || args.WaitSeconds > 60 ||
			name == sessiontools.CancelAdminRun && args.WaitSeconds != 0 {
			return nil, errors.New("invalid_arguments")
		}
		r, ok := a.adminRuns.lookup(owner, args.RunID)
		if !ok || !a.adminOwns(owner, r.machineID) {
			return nil, errors.New("not_found")
		}
		if c.MachineMode == machineModeExhausted || !machineInCredentialScope(ctx, r.machineID) {
			return nil, errors.New("scope_denied")
		}
		if name == sessiontools.CancelAdminRun {
			r, failure := a.cancelAdminRun(owner, args.RunID, credential)
			if failure != nil {
				return nil, adminMCPError(failure)
			}
			return map[string]any{"runId": r.id, "state": r.state()}, nil
		}
		if args.WaitSeconds > 0 && !r.result.State.IsTerminal() {
			wait := time.NewTimer(time.Duration(args.WaitSeconds) * time.Second)
			defer wait.Stop()
			select {
			case <-r.changed:
			case <-wait.C:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if r, ok = a.adminRuns.lookup(owner, args.RunID); !ok || !a.adminOwns(owner, r.machineID) {
				return nil, errors.New("not_found")
			}
		}
		if r.result.Reason == "daemon_busy" {
			return nil, adminMCPError(&adminRunError{code: "admin_run_busy"})
		}
		return adminRunProjection(r, r.initiator.id == credential), nil
	default:
		return nil, errors.New("unknown_tool")
	}
}

func adminRunProjection(r adminRun, outputAllowed bool) map[string]any {
	out := map[string]any{
		"runId": r.id, "machineId": r.machineID, "state": r.state(), "kind": r.request.Kind,
		"summary": r.display.Summary, "command": r.display.Command, "full": r.display.Full,
		"initiator": ext.AccessAsker{Name: r.initiator.name}, "createdAt": r.created, "meaning": adminRunMeaning(r),
	}
	if r.request.Template != "" {
		out["template"] = r.request.Template
	}
	if !r.ended.IsZero() {
		out["endedAt"] = r.ended
	}
	if r.result.ExitCode != nil {
		out["exitCode"] = *r.result.ExitCode
	}
	if r.result.Phase != "" {
		out["phase"] = r.result.Phase
	}
	if r.result.Reason != "" {
		out["reason"] = r.result.Reason
	}
	if r.result.ExitConfirmed != nil {
		out["exitConfirmed"] = *r.result.ExitConfirmed
	}
	if r.cancelledBy != "" {
		out["cancelledBy"] = r.cancelledBy
	}
	if r.outcomeKnown != nil {
		out["outcomeKnown"] = *r.outcomeKnown
	}
	if outputAllowed && r.result.OutputTail != "" {
		out["outputTail"] = r.result.OutputTail
	}
	if id := r.decisionID(); id != "" {
		out["decisionId"] = id
	}
	return out
}

func adminRunMeaning(r adminRun) string {
	switch r.state() {
	case wire.AdminRunPreparing:
		return "正在等电脑准备管理员操作。"
	case wire.AdminRunRequested:
		return "请用户到云鸢「等你决定」核对命令并确认。"
	case wire.AdminRunAwaitingPassword:
		return "正在等用户本人在授权终端输入这台电脑的登录密码。"
	case wire.AdminRunRunning:
		if r.unreachable {
			return "电脑已断开，云鸢正在等它重连后报告执行结果。"
		}
		return "管理员操作正在执行。"
	case wire.AdminRunSucceeded:
		return "管理员操作已完成。"
	case wire.AdminRunFailed:
		if r.result.Reason == "no_prompt" {
			return "这台电脑没有出现密码提示，没有执行。"
		}
		return "管理员操作没有完成，查看回执中的原因或结束码。"
	case wire.AdminRunAuthFailed:
		return "密码不对，或这个账号没有管理员权限。请先问用户，再决定是否重新发起。"
	case wire.AdminRunTimeout:
		if r.result.Reason == "no_prompt" {
			return "这台电脑没有出现密码提示，没有执行。"
		}
		if r.result.Phase == "password" {
			return "等密码超时，没有执行。"
		}
		if r.result.ExitConfirmed != nil && *r.result.ExitConfirmed {
			return "执行超时，已让它停下。"
		}
		return "执行超时，没能确认它已停下。"
	case wire.AdminRunCancelled:
		return "管理员操作已取消。请先问用户，再决定是否重新发起。"
	case wire.AdminRunMachineOffline:
		if r.outcomeKnown != nil && *r.outcomeKnown {
			return "电脑断开了，这次没有执行。"
		}
		return "电脑断开了，结果不确定。"
	case wire.AdminRunDaemonRestarted:
		return "电脑上的云鸢重启了，执行结果不确定。"
	case wire.AdminRunExpired:
		return "申请已过期。"
	case wire.AdminRunStale:
		return "电脑上的情况变了，请重新发起。"
	default:
		return "管理员操作状态未知。"
	}
}

func adminMCPError(e *adminRunError) error {
	hint := map[string]string{
		"not_found":             "找不到这台用户本人电脑或这条申请。",
		"machine_offline":       "这台电脑已离线，等它重新接入后再处理。",
		"admin_run_unsupported": "这台电脑当前无法执行管理员操作。",
		"shell_disabled":        "这台电脑在本机关掉了终端。",
		"admin_run_busy":        "这台电脑已有一项管理员操作在处理。",
		"template_unknown":      "先读取 kite_get_machine_settings，只使用列出的模板。",
		"template_args_invalid": "请使用模板列出的参数名和可选值。",
		"idempotency_conflict":  "同一重试键要使用完全一样的参数。",
	}[e.code]
	if e.reason != "" {
		hint += "（" + e.reason + "）"
	}
	if e.field != "" {
		hint += " 参数 " + e.field + "。"
	}
	if e.runID != "" {
		hint += " 当前申请 " + e.runID + "。"
	}
	return hintedError{code: e.code, hint: hint}
}
