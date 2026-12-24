package relay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/kit/redact"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// What an application reads of a linked session or action. The order for such a
// call is fixed: its arguments first, then the member's permission, then
// linkedScope. Whatever fails the last step is not_found, whether it is missing,
// someone else's or simply not linked.

const (
	appConversationLimit = 30
	appConversationRunes = 2000
	appFilesLimit        = 50
)

func errAppOutOfScope() error { return mcpError{code: "not_found"} }

// appLinksPermitted lets the web page link things only for an application the
// member lets see something.
func (a *App) appLinksPermitted(ctx context.Context, member, installID string) error {
	for _, permission := range []string{"conversations", "action_files"} {
		allowed, err := a.appPermissionAllowed(ctx, member, installID, permission)
		if err != nil || allowed {
			return err
		}
	}
	return addonProblem{Code: wire.AppErrPermissionRequired}
}

type appConversationRequest struct {
	SessionID string `json:"sessionId"`
	BeforeSeq int64  `json:"beforeSeq"`
	Limit     *int   `json:"limit"`
}

// parseAppConversation refuses anything off the list before anything is looked up.
func parseAppConversation(raw json.RawMessage) (wire.ConvSnapshotRequest, error) {
	var in appConversationRequest
	invalid := mcpFailure("mcp_input_invalid", "")
	if decodeActionArguments(raw, &in) != nil || in.SessionID == "" || in.BeforeSeq < 0 {
		return wire.ConvSnapshotRequest{}, invalid
	}
	limit := appConversationLimit
	if in.Limit != nil {
		limit = *in.Limit
	}
	if limit < 1 || limit > appConversationLimit {
		return wire.ConvSnapshotRequest{}, invalid
	}
	return wire.ConvSnapshotRequest{SessionID: in.SessionID, BeforeSeq: in.BeforeSeq, Limit: limit}, nil
}

// linkedScope reports whether any key of this application's table holds the
// session or, for a member task, its action.
func (a *App) linkedScope(ctx context.Context, member, installID, sessionID string) error {
	doc, err := a.loadAppLinks(ctx, member, installID)
	if err != nil {
		return err
	}
	s, ok := a.ownLinkedSession(ctx, member, sessionID)
	if !ok {
		return errAppOutOfScope()
	}
	for _, links := range doc.Values {
		if slices.ContainsFunc(links.Sessions, func(l wire.AppLinkedSession) bool { return l.ID == sessionID }) {
			return nil
		}
	}
	if s.TaskID != "" && doc.holdsAction(s.TaskID) {
		if _, owned, err := a.ownLinkedAction(ctx, member, s.TaskID); err != nil || owned {
			return err
		}
	}
	return errAppOutOfScope()
}

func (doc appLinksDocument) holdsAction(taskID string) bool {
	for _, links := range doc.Values {
		if slices.ContainsFunc(links.Actions, func(l wire.AppLinkedAction) bool { return l.ID == taskID }) {
			return true
		}
	}
	return false
}

// appConversation returns the latest part of a session linkedScope let through,
// masked and cut down to what an application may have.
func (a *App) appConversation(ctx context.Context, member, installID string, req wire.ConvSnapshotRequest) (wire.AppConversation, error) {
	if err := a.linkedScope(ctx, member, installID, req.SessionID); err != nil {
		return wire.AppConversation{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, convAnswerBy)
	defer cancel()
	snap, source, code := a.navToolSnapshot(ctx, member, req)
	switch code {
	case "":
	case wire.HistoryErrNotFound:
		return wire.AppConversation{}, errAppOutOfScope()
	default:
		return wire.AppConversation{}, mcpFailure(code, "")
	}
	s, live := a.sessions.Get(req.SessionID)
	if source == "store" && req.BeforeSeq == 0 && live && s.EndedAt == nil && s.Phase == wire.PhaseTurnRunning {
		a.addConversationTail(ctx, member, s, &snap)
	}
	out := wire.AppConversation{SessionID: req.SessionID, Items: []wire.AppConversationItem{}, OlderSeq: snap.OlderSeq, LastSeq: snap.LastSeq}
	items := snap.Items
	if len(items) > req.Limit {
		items = items[len(items)-req.Limit:]
		out.OlderSeq = items[0].Seq
	}
	for _, item := range items {
		if view, ok := appConversationItem(item); ok {
			out.Items = append(out.Items, view)
		}
	}
	return out, nil
}

// addConversationTail adds one frame of what the running turn has not stored
// yet, starting before the last stored item so that one is refreshed too. A
// computer that does not answer leaves the stored part as it is.
func (a *App) addConversationTail(ctx context.Context, member string, s Session, snap *wire.ConvSnapshot) {
	if a.daemonLacksConversation(s.MachineID, s.Agent) {
		return
	}
	after := int64(0)
	if n := len(snap.Items); n > 1 {
		after = snap.Items[n-2].Seq
	}
	tail, unavailable := a.readConversationTailFrame(ctx, member, s, after, 0)
	if unavailable != "" {
		return
	}
	items := slices.Clone(snap.Items)
	for _, item := range tail.Items {
		at := slices.IndexFunc(items, func(have wire.ConvItem) bool { return have.ID == item.ID })
		switch {
		case at < 0:
			items = append(items, item)
		case item.Ver >= items[at].Ver:
			items[at] = item
		}
	}
	slices.SortFunc(items, func(x, y wire.ConvItem) int { return cmp.Compare(x.Seq, y.Seq) })
	snap.Items, snap.LastSeq = items, max(snap.LastSeq, tail.LastSeq)
}

// appConversationItem masks an item and keeps only the listed fields. Thinking,
// commands, file paths, changes and attachments never leave, and an item that
// cannot be masked is left out.
func appConversationItem(item wire.ConvItem) (wire.AppConversationItem, bool) {
	if item.Kind == wire.ConvKindThinking || redactConvItem(&item) != nil {
		return wire.AppConversationItem{}, false
	}
	out := wire.AppConversationItem{ID: item.ID, Seq: item.Seq, Kind: item.Kind, Tool: item.Tool, State: item.State, At: item.At}
	// A command the user ran themselves carries it as its text.
	if item.Shell == nil {
		text := []rune(item.Text)
		out.Text = string(text[:min(len(text), appConversationRunes)])
	}
	if s := item.Summary; s != nil {
		view := wire.AppConversationSummary{Server: s.Server, Tool: s.Tool}
		// Without a command beside it, a description may be the command, query or
		// prompt itself: older records were stored that way.
		if s.Command != "" {
			view.Desc = s.Desc
		}
		if view != (wire.AppConversationSummary{}) {
			out.Summary = &view
		}
	}
	return out, true
}

type appFilesRequest struct {
	ActionID string `json:"actionId"`
	Dir      string `json:"dir"`
	After    string `json:"after"`
	Limit    *int   `json:"limit"`
}

func parseAppFiles(raw json.RawMessage) (appFilesRequest, error) {
	var in appFilesRequest
	invalid := mcpFailure("mcp_input_invalid", "")
	if decodeActionArguments(raw, &in) != nil || in.ActionID == "" {
		return in, invalid
	}
	if in.Limit == nil {
		limit := appFilesLimit
		in.Limit = &limit
	}
	if *in.Limit < 1 || *in.Limit > appFilesLimit {
		return in, invalid
	}
	return in, nil
}

// appActionFiles lists one folder of a linked action: names, sizes and times,
// never content or download addresses.
func (a *App) appActionFiles(ctx context.Context, member, installID string, in appFilesRequest) (wire.AppFileLayer, error) {
	var out wire.AppFileLayer
	doc, err := a.loadAppLinks(ctx, member, installID)
	if err != nil {
		return out, err
	}
	if !doc.holdsAction(in.ActionID) {
		return out, errAppOutOfScope()
	}
	page, err := a.listActionFilesLayer(ctx, member, in.ActionID, in.Dir, in.After, *in.Limit, "action_file")
	if errors.Is(err, errActionNotFound) || errors.Is(err, errActionNotCodenm) {
		return out, errAppOutOfScope()
	}
	if err != nil {
		return out, err
	}
	out = wire.AppFileLayer{Folders: []wire.AppFolder{}, Files: []wire.AppFile{}, NextAfter: page.NextAfter}
	for _, f := range page.Folders {
		out.Folders = append(out.Folders, wire.AppFolder{Name: redact.String(f.Name), Path: redact.String(f.Path), Count: f.Count, Bytes: f.Bytes})
	}
	for _, f := range page.Files {
		out.Files = append(out.Files, wire.AppFile{Name: redact.String(f.Name), Path: redact.String(f.Path), Bytes: f.Bytes,
			UpdatedAt: linkedTime(f.UpdatedAt), Version: f.Version})
	}
	return out, nil
}

// appReadCall serves the two core tools an application shares with agents,
// narrowed to what is linked. allowed is asked only once the arguments pass.
func (a *App) appReadCall(ctx context.Context, member, installID, name string, raw json.RawMessage, allowed func() error) (any, error) {
	if name == sessiontools.ListActionFiles {
		in, err := parseAppFiles(raw)
		if err == nil {
			err = allowed()
		}
		if err != nil {
			return nil, err
		}
		return a.appActionFiles(ctx, member, installID, in)
	}
	req, err := parseAppConversation(raw)
	if err == nil {
		err = allowed()
	}
	if err != nil {
		return nil, err
	}
	req.RequestID = uuid.NewString()
	return a.appConversation(ctx, member, installID, req)
}
