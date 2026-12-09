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
	"github.com/lumenlanai/kite/kit/agenttext"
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
		}, adminInitiator{id: credential, name: orDefault(c.Name, agenttext.T(agenttext.ZH, "admin_run.initiator_agent", nil)), session: session, agent: true})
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
		return agenttext.T(agenttext.ZH, "admin_run.meaning.preparing", nil)
	case wire.AdminRunRequested:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.requested", nil)
	case wire.AdminRunAwaitingPassword:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.awaiting_password", nil)
	case wire.AdminRunRunning:
		if r.unreachable {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.unreachable", nil)
		}
		return agenttext.T(agenttext.ZH, "admin_run.meaning.running", nil)
	case wire.AdminRunSucceeded:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.succeeded", nil)
	case wire.AdminRunFailed:
		if r.result.Reason == "no_prompt" {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.no_prompt", nil)
		}
		return agenttext.T(agenttext.ZH, "admin_run.meaning.failed", nil)
	case wire.AdminRunAuthFailed:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.auth_failed", nil)
	case wire.AdminRunTimeout:
		if r.result.Reason == "no_prompt" {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.no_prompt", nil)
		}
		if r.result.Phase == "password" {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.password_timeout", nil)
		}
		if r.result.ExitConfirmed != nil && *r.result.ExitConfirmed {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.run_timeout_confirmed", nil)
		}
		return agenttext.T(agenttext.ZH, "admin_run.meaning.run_timeout_unconfirmed", nil)
	case wire.AdminRunCancelled:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.cancelled", nil)
	case wire.AdminRunMachineOffline:
		if r.outcomeKnown != nil && *r.outcomeKnown {
			return agenttext.T(agenttext.ZH, "admin_run.meaning.offline_known", nil)
		}
		return agenttext.T(agenttext.ZH, "admin_run.meaning.offline_unknown", nil)
	case wire.AdminRunDaemonRestarted:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.daemon_restarted", nil)
	case wire.AdminRunExpired:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.expired", nil)
	case wire.AdminRunStale:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.stale", nil)
	default:
		return agenttext.T(agenttext.ZH, "admin_run.meaning.unknown", nil)
	}
}

func adminMCPError(e *adminRunError) error {
	key := "admin_run.error." + e.code
	hint := agenttext.T(agenttext.ZH, key, nil)
	if hint == key {
		hint = ""
	}
	if e.reason != "" {
		hint += "（" + e.reason + "）"
	}
	if e.field != "" {
		hint += agenttext.T(agenttext.ZH, "admin_run.error.field", agenttext.P{"field": e.field})
	}
	if e.runID != "" {
		hint += agenttext.T(agenttext.ZH, "admin_run.error.run_id", agenttext.P{"runId": e.runID})
	}
	return hintedError{code: e.code, hint: hint}
}
