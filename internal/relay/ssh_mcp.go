package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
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
	if args.ConfirmationToken != "" {
		var keys map[string]json.RawMessage
		if json.Unmarshal(raw, &keys) != nil || len(keys) != 1 {
			return nil, errors.New("invalid_confirmation")
		}
		return a.confirmWorkbench(ctx, caller.Owner, caller.ID, name, args.ConfirmationToken,
			func(frozen json.RawMessage) (any, error) {
				var preview sshMCPArguments
				if jsonx.DecodeStrict(frozen, &preview) != nil {
					return nil, errors.New("invalid_confirmation")
				}
				return a.commitSSHPreview(ctx, caller.Owner, name, preview)
			})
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
	} else if args.Name == nil || args.Host == nil || args.Username == nil || args.IdempotencyKey == "" {
		return nil, errSSHInvalid
	}
	preview["request"] = args
	payload, err := json.Marshal(args)
	if err != nil {
		return nil, errSSHInvalid
	}
	token, err := ids.Random("")
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	expires := a.agentAuth.now().Add(10 * time.Minute)
	err = a.storeAgentPreview(ctx, digest.SHA256Hex(token), agentStartPreview{
		Credential: caller.ID + "/" + caller.Owner, Tool: name, Expires: expires, Desktop: payload,
	})
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	return map[string]any{"preview": preview, "confirmationToken": token}, nil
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
