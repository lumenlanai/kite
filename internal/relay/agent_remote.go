package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) agentRemote(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (any, error) {
	var p struct {
		Machine        string  `json:"machineId"`
		Command        string  `json:"command"`
		Prompt         string  `json:"prompt"`
		Agent          string  `json:"agent"`
		Workdir        string  `json:"workdir"`
		TimeoutSeconds float64 `json:"timeout_seconds,omitempty"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 65536 || d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid_arguments")
	}
	p.Machine, _ = a.resolveTargetAlias(c.Owner, p.Machine)
	if !a.agentMachineAllowed(c, p.Machine) {
		return nil, errors.New("machine_denied")
	}
	if tool == "kite_run_remote_shell" && (p.Command == "" || p.Prompt != "" || p.Agent != "") || tool == "kite_run_remote_agent" && (p.Prompt == "" || p.Command != "") {
		return nil, errors.New("invalid_arguments")
	}
	if p.TimeoutSeconds > 3600 || (p.TimeoutSeconds > 0 && p.TimeoutSeconds < 0.001) || (tool != "kite_run_remote_shell" && p.TimeoutSeconds != 0) {
		return nil, errors.New("invalid_shell_timeout")
	}
	shellTimeout := wire.RemoteShellDefaultTimeout
	if p.TimeoutSeconds > 0 {
		shellTimeout = time.Duration(p.TimeoutSeconds * float64(time.Second))
	}
	id, err := ids.Random("ar_")
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	waitBudget := 12 * time.Minute
	if tool == "kite_run_remote_shell" {
		waitBudget = shellTimeout + wire.RemoteShellReplySlack + 2*time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, waitBudget)
	defer cancel()
	results := make(chan any, 1)
	send := func(v any) {
		select {
		case results <- v:
		default:
		}
	}
	// 没说目录：请求创建时就定下默认目录，scope 校验、审批等待、最终下发共用这一个值——等审批期间默认目录被改，也不会改投。
	workdir := a.withDefaultWorkspace(p.Machine, p.Workdir)
	w := remoteWriteReq{reqID: id, originMachine: c.ID, target: p.Machine, claimedActor: c.Name, external: &c, externalContext: ctx, targetPath: workdir, agentScoped: true,
		snap: PendingSnapshot{Workdir: snapOf(p.Workdir), ResolvedWorkdir: snapOf(workdir)}}
	w.reply = func(status, code string) {
		out := map[string]any{"status": status, "error": code}
		if message := shellDenialMessage(code, agenttext.EN); message != "" {
			out["message"] = message
		}
		send(out)
	}
	if tool == "kite_run_remote_shell" {
		w.action = wire.RemoteActionExec
		w.command = p.Command
		w.auditKind = AuditRemoteExec
		w.deniedOp = "remote.exec"
		w.respType = wire.TypeRemoteExecResponse
		w.targetAgent = wire.SessionKindShell
		w.forward = func(_ string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			f, e := wire.NewFrame(wire.TypeRemoteExecRequest, wire.RemoteExecRequest{ReqID: id, OriginMachineID: c.ID, OriginActor: c.Name, TargetMachineID: p.Machine, Command: p.Command, Workdir: workdir, TimeoutMs: shellTimeout.Milliseconds(), WorkspacePolicy: policy})
			return f, e == nil
		}
		w.externalReply = func(f wire.Frame) {
			var result wire.RemoteExecResponse
			if f.Decode(&result) != nil {
				send(map[string]any{"status": "error"})
				return
			}
			send(map[string]any{"status": result.Status, "stdout": result.Stdout, "stderr": result.Stderr, "exitCode": result.ExitCode, "error": result.Error, "effectiveTimeoutMs": result.EffectiveTimeoutMs, "outputIncomplete": result.OutputIncomplete})
		}
	} else {
		w.action = wire.RemoteActionAgent
		w.command = p.Prompt
		w.auditKind = AuditRemoteAgent
		w.deniedOp = "remote.agent"
		w.respType = wire.TypeRemoteAgentResponse
		w.targetAgent = p.Agent
		w.snap.Agent = snapOf(p.Agent)
		w.forward = func(agent string, policy *wire.WorkspacePolicy) (wire.Frame, bool) {
			f, e := wire.NewFrame(wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{ReqID: id, OriginMachineID: c.ID, OriginActor: c.Name, TargetMachineID: p.Machine, Agent: agent, Prompt: p.Prompt, Workdir: workdir, MaxRuntimeSeconds: 120, WorkspacePolicy: policy})
			return f, e == nil
		}
		w.externalReply = func(f wire.Frame) {
			var result wire.RemoteAgentResponse
			if f.Decode(&result) != nil {
				send(map[string]any{"status": "error"})
				return
			}
			send(map[string]any{"status": result.Status, "result": result.Result})
		}
	}
	canonical, _ := json.Marshal(p)
	w.command = string(canonical) // Approval binds target agent, workdir and the exact operation.
	a.dispatchRemoteWrite(w)
	defer a.parkedRemote.dropReqID(id)
	select {
	case result := <-results:
		return result, nil
	case <-ctx.Done():
		return nil, agentRequestContextError(ctx)
	}
}

// Cancellation is not an authorization decision. Only the authorization gate
// may report op_password_required; both remote entry points share this rule.
func agentRequestContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errors.New("request_timeout")
	}
	return errors.New("request_cancelled")
}
