package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type sshMCPArguments struct {
	Server             string               `json:"server,omitempty"`
	ExpectedVersion    uint64               `json:"expectedVersion,omitempty"`
	Name               *string              `json:"name,omitempty"`
	Host               *string              `json:"host,omitempty"`
	Port               *int                 `json:"port,omitempty"`
	Username           *string              `json:"username,omitempty"`
	AuthMethod         string               `json:"authMethod,omitempty"`
	Scope              *wire.SSHServerScope `json:"scope,omitempty"`
	HostKeyFingerprint string               `json:"hostKeyFingerprint,omitempty"`
	State              string               `json:"state,omitempty"`
	IdempotencyKey     string               `json:"idempotencyKey,omitempty"`
	ConfirmationToken  string               `json:"confirmationToken,omitempty"`
	Cursor             string               `json:"cursor,omitempty"`
}

func (a *App) sshCredentialURL(serverID string) string {
	return strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/devices?sshServer=" + url.QueryEscape(serverID) + "&credential=1"
}

func (a *App) resolveSSHServer(ctx context.Context, actor, ref string) (sshServerRecord, any, error) {
	if ref == "" {
		return sshServerRecord{}, nil, errSSHInvalid
	}
	if sshServerID(ref) {
		s, err := findSSHServer(ctx, a.sshDB, ref, false)
		if err != nil {
			return s, nil, err
		}
		s.Access, err = a.sshAccessFor(ctx, actor, s)
		if err != nil {
			return s, nil, err
		}
		if !s.Access.Manage && !s.Access.Terminal && !s.Access.Delegate {
			return s, nil, errSSHServerNotFound
		}
		return s, nil, nil
	}
	var matches []string
	for cursor := ""; ; {
		page, err := a.sshList(ctx, actor, cursor, 100)
		if err != nil {
			return sshServerRecord{}, nil, err
		}
		for _, s := range page.Servers {
			if strings.EqualFold(s.Name, ref) {
				matches = append(matches, s.ServerID)
			}
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if len(matches) == 1 {
		return a.resolveSSHServer(ctx, actor, matches[0])
	}
	if len(matches) > 1 {
		return sshServerRecord{}, map[string]any{"error": "ssh_name_ambiguous", "serverIds": matches}, nil
	}
	return sshServerRecord{}, nil, errSSHServerNotFound
}

const approvalSSHServer = "ssh_server"

type frozenSSHServer struct {
	Tool string          `json:"tool"`
	Args sshMCPArguments `json:"args"`
}

func (a *App) callSSHServerTool(ctx context.Context, caller agentCredential, name string, raw json.RawMessage) (any, error) {
	if !a.sshServersOn || a.sshDB == nil {
		return nil, errSSHUnavailable
	}
	if isDevEscapeActor(caller.Owner) || caller.MachineMode == machineModeExhausted || len(caller.Machines) != 0 {
		return nil, errors.New("scope_denied")
	}
	if name == sessiontools.RunSSHCommand {
		if a.isDemoActor(caller.Owner) {
			return nil, errors.New("demo_denied")
		}
		return a.runSSHCommand(ctx, caller, raw)
	}
	var input consentInput
	var id string
	if sessiontools.IsConsentTool(name) {
		var err error
		input, err = a.consentToolInput(ctx, caller, name, raw)
		if err != nil {
			return nil, err
		}
		cardID, replay, err := a.lookupConsent(ctx, caller, approvalSSHServer, input)
		if err != nil || replay != nil {
			return replay, err
		}
		id, raw = cardID, input.Raw
	}
	var args sshMCPArguments
	if jsonx.DecodeStrict(raw, &args) != nil {
		return nil, errSSHInvalid
	}
	if name == sessiontools.ListSSHServers {
		if len(args.Cursor) > 64 {
			return nil, errSSHInvalid
		}
		return a.sshList(ctx, caller.Owner, args.Cursor, 50)
	}
	if a.isDemoActor(caller.Owner) {
		return nil, errors.New("demo_denied")
	}
	preview := map[string]any{}
	if name != sessiontools.AddSSHServer {
		s, ambiguous, err := a.resolveSSHServer(ctx, caller.Owner, strings.TrimSpace(args.Server))
		if err != nil || ambiguous != nil {
			return ambiguous, err
		}
		if !s.Access.Manage {
			return nil, errSSHManage
		}
		switch name {
		case sessiontools.RequestSSHCredential:
			return map[string]any{"credentialUrl": a.sshCredentialURL(s.ServerID)}, nil
		case sessiontools.TrustSSHHostKey:
			return a.requestSSHHostKeyDecision(ctx, caller, s)
		}
		if args.ExpectedVersion == 0 || s.Version != args.ExpectedVersion {
			return nil, errSSHVersion
		}
		if args.Scope != nil {
			return nil, errSSHScopeImmutable
		}
		if name == sessiontools.SetSSHServerState && args.State != "active" && args.State != "disabled" {
			return nil, errSSHInvalid
		}
		args.Server = s.ServerID
		preview["server"] = s.SSHServerView
		if name == sessiontools.UpdateSSHServer &&
			(args.Host != nil && s.Host != strings.TrimSpace(*args.Host) || args.Port != nil && s.Port != *args.Port ||
				args.Username != nil && s.Username != strings.TrimSpace(*args.Username)) {
			preview["message"] = agenttext.T(agenttext.ZH, "sshsrv.edit.credential_reset", nil)
		}
	} else if args.Name == nil || args.Host == nil || args.Username == nil {
		return nil, errSSHInvalid
	}
	variant := map[string]string{
		sessiontools.AddSSHServer: "add", sessiontools.UpdateSSHServer: "update",
		sessiontools.SetSSHServerState: "disable", sessiontools.RemoveSSHServer: "remove",
	}[name]
	if args.State == "active" {
		variant = "enable"
	}
	subject := args.Server
	if args.Name != nil {
		subject = *args.Name
	}
	verb := map[string]string{"add": "添加", "update": "修改", "disable": "停用", "enable": "启用", "remove": "移除"}[variant]
	preview["request"] = args
	args.IdempotencyKey = id
	ap := actionApproval{Kind: approvalSSHServer, Payload: actionApprovalPayload{
		Kind: approvalSSHServer, Subject: subject, Variant: variant,
	}}
	return a.createConsent(ctx, caller, id, input, ap, frozenSSHServer{Tool: name, Args: args}, preview,
		"要"+verb+"服务器「"+subject+"」的连接记录吗？", "")
}

func (a *App) executeSSHServerApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenSSHServer](ap)
	if err != nil {
		return approvalFailure(err)
	}
	result, err := a.commitSSHPreview(ctx, d.Owner, frozen.Tool, frozen.Args)
	if err != nil {
		return approvalFailure(err)
	}
	out := decodeJournalResult(result)
	var receipt map[string]string
	if server, ok := out["server"].(wire.SSHServerView); ok {
		receipt = map[string]string{"serverId": server.ServerID}
	}
	return actionApprovalOutcome{Status: "applied", Receipt: receipt}
}

func (a *App) reconcileSSHServerApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenSSHServer](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	args := frozen.Args
	if frozen.Tool == sessiontools.AddSSHServer {
		// The underlying create is keyed by the card and returns its original record.
		return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
	}
	server, _, err := a.resolveSSHServer(ctx, d.Owner, args.Server)
	if frozen.Tool == sessiontools.RemoveSSHServer && errors.Is(err, errSSHServerNotFound) {
		return actionApprovalOutcome{Status: "applied"}, true
	}
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if frozen.Tool == sessiontools.SetSSHServerState && server.State == args.State ||
		frozen.Tool == sessiontools.UpdateSSHServer && (args.Name == nil || server.Name == strings.TrimSpace(*args.Name)) &&
			(args.Host == nil || server.Host == strings.TrimSpace(*args.Host)) && (args.Port == nil || server.Port == *args.Port) &&
			(args.Username == nil || server.Username == strings.TrimSpace(*args.Username)) {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"serverId": args.Server}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

func (a *App) commitSSHPreview(ctx context.Context, owner, name string, args sshMCPArguments) (any, error) {
	h := sshServerRecord{}
	var err error
	switch name {
	case sessiontools.AddSSHServer:
		if args.Name == nil || args.Host == nil || args.Username == nil {
			return nil, errSSHInvalid
		}
		req := wire.SSHServerCreateRequest{IdempotencyKey: args.IdempotencyKey,
			Name: *args.Name, Host: *args.Host, Username: *args.Username, AuthMethod: args.AuthMethod,
			Scope: wire.SSHServerScope{Kind: "personal"}, HostKeyFingerprint: args.HostKeyFingerprint}
		if args.Port != nil {
			req.Port = *args.Port
		}
		if args.Scope != nil {
			req.Scope = *args.Scope
		}
		h.SSHServerView, err = a.createSSHServer(ctx, owner, req)
	case sessiontools.UpdateSSHServer:
		var retargeted bool
		h, retargeted, err = a.updateSSHServer(ctx, owner, args.Server, wire.SSHServerUpdateRequest{
			ExpectedVersion: args.ExpectedVersion, Name: args.Name, Host: args.Host, Port: args.Port, Username: args.Username,
		})
		if err == nil {
			a.audit.Log(AuditEntry{Kind: ext.AuditSSHServerUpdate, Actor: owner, Target: h.ServerID, Result: "ok"})
			if retargeted {
				a.closeHostedServer(h.ServerID, "server_disabled")
			}
		}
	case sessiontools.SetSSHServerState, sessiontools.RemoveSSHServer:
		state, op := args.State, ext.AuditSSHServerState
		if name == sessiontools.RemoveSSHServer {
			state, op = "deleted", ext.AuditSSHServerDelete
		}
		h, err = a.setSSHServerState(ctx, owner, args.Server, args.ExpectedVersion, state)
		if err == nil {
			a.audit.Log(AuditEntry{Kind: op, Actor: owner, Target: h.ServerID, Result: "ok"})
			if state != "active" {
				a.closeHostedServer(h.ServerID, "server_disabled")
			}
		}
	default:
		return nil, errors.New("invalid_confirmation")
	}
	if err != nil {
		var code sshAPIError
		if errors.As(err, &code) {
			return nil, err
		}
		return nil, errors.New("request_unavailable")
	}
	return map[string]any{"server": h.SSHServerView, "credentialUrl": a.sshCredentialURL(h.ServerID)}, nil
}
