package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

func sessionCommandSupport(snap Session) []wire.ConvCommand {
	if snap.RuntimeOptions == nil {
		return nil
	}
	return snap.RuntimeOptions.Commands
}

func sessionCommandText(text string) (name, args string, valid bool) {
	if utf8.RuneCountInString(text) > 4096 || strings.IndexFunc(text, func(r rune) bool {
		return r != '\t' && unicode.IsControl(r)
	}) >= 0 {
		return "", "", false
	}
	return wire.ParseSlashCommand(text)
}

// A stopped or unsupported session can return a status only if the caller
// also passes the input scope and ownership checks.
func (a *App) sessionCommandAccess(actor, sessionID string) (Session, bool) {
	s, code := a.deliverySession(actor, sessionID, true)
	switch code {
	case "unsupported_session", "session_unavailable":
		_, code = a.guardTermInput(actor, sessionID)
	}
	return s, code == ""
}

func sessionCommandPreflight(s Session, reqID, name, args string) wire.SessionCommandResponse {
	resp := wire.SessionCommandResponse{ReqID: reqID, SessionID: s.ID, Command: name, Args: args}
	commands := sessionCommandSupport(s)
	switch {
	case len(commands) == 0:
		resp.State, resp.Reason = "unavailable", "not_supported"
	case !s.Running:
		resp.State, resp.Reason = "unavailable", "not_running"
	case !slices.ContainsFunc(commands, func(cmd wire.ConvCommand) bool { return cmd.Name == name }):
		resp.State, resp.Commands = "unknown_command", commands
	}
	return resp
}

func (a *App) onSessionCommandWeb(actor string, origin *wsConn, req wire.SessionCommandRequest) {
	if origin == nil || req.ReqID == "" || len(req.ReqID) > 64 {
		return
	}
	s, allowed := a.sessionCommandAccess(actor, req.SessionID)
	if !allowed {
		return
	}
	name, args, ok := sessionCommandText(req.Text)
	if !ok {
		return
	}
	a.audit.Log(AuditEntry{Kind: "session.command", MachineID: s.MachineID, SessionID: s.ID, Actor: actor, Target: name})
	resp := sessionCommandPreflight(s, req.ReqID, name, args)
	if resp.State != "" {
		if frame, err := wire.NewFrame(wire.TypeSessionCommandResponse, resp); err == nil {
			origin.enqueue(frame)
		}
		return
	}
	req.MachineID = s.MachineID
	a.fileReqs.record(req.ReqID, origin, actor, s.MachineID, s.Workspace)
	if registration, ok := a.fileReqs.get(req.ReqID); !ok || registration.conn != origin {
		return
	}
	if frame, err := wire.NewFrame(wire.TypeSessionCommandRequest, req); err == nil {
		a.routeToDaemon(s.MachineID, frame)
	}
}

func (a *App) onSessionCommandResponse(machineID string, ev wire.SessionCommandResponse) {
	origin, ok := a.fileReqs.get(ev.ReqID)
	if !ok || origin.machineID != machineID {
		return
	}
	s, allowed := a.sessionCommandAccess(origin.actor, ev.SessionID)
	if !allowed || s.MachineID != machineID || s.Workspace != origin.root {
		return
	}
	a.deliverFileResponse(machineID, ev.ReqID, wire.TypeSessionCommandResponse, ev, true)
}

func (a *App) sessionCommandTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var req struct {
		SessionID string `json:"sessionId"`
		Text      string `json:"text"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || req.SessionID == "" || len(req.SessionID) > 160 {
		return nil, errors.New("invalid_input")
	}
	name, args, valid := sessionCommandText(req.Text)
	if !valid {
		return nil, errors.New("invalid_input")
	}
	s, allowed := a.sessionCommandAccess(owner, req.SessionID)
	if !allowed {
		return nil, errors.New("not_found")
	}
	a.audit.Log(AuditEntry{Kind: "session.command", MachineID: s.MachineID, SessionID: s.ID, Actor: owner, Target: name})
	resp := sessionCommandPreflight(s, "", name, args)
	if resp.State == "" {
		reply, err := a.sessionDataRoundTrip(ctx, owner, s, nil, func(id string, _ *wire.WorkspacePolicy) {
			command := wire.SessionCommandRequest{ReqID: id, SessionID: s.ID, MachineID: s.MachineID, Text: req.Text}
			if frame, err := wire.NewFrame(wire.TypeSessionCommandRequest, command); err == nil {
				a.routeToDaemon(s.MachineID, frame)
			}
		})
		switch {
		case err != nil && err.Error() == "daemon_timeout":
			resp.State, resp.Reason = "unavailable", "daemon_timeout"
		case err != nil:
			return nil, err
		case reply.Type != wire.TypeSessionCommandResponse || reply.Decode(&resp) != nil || resp.SessionID != s.ID:
			return nil, errors.New("request_unavailable")
		}
	}
	return struct {
		wire.SessionCommandResponse
		ReqID string `json:"reqId,omitempty"`
	}{SessionCommandResponse: resp}, nil
}
