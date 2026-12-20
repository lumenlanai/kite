package relay

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/wire"
)

func (a *App) archivedSessionVisibleTo(ctx context.Context, actor string, s Session) bool {
	if isDevEscapeActor(actor) {
		return true
	}
	if s.TaskID == "" || a.tasks == nil {
		return false
	}
	task, found, err := a.tasks.GetTask(ctx, s.TaskID)
	return err == nil && found && task.DeletedAt == nil && task.Owner == actor
}

func (a *App) visibleArchivedSession(ctx context.Context, actor, sid string) (Session, bool) {
	s, found, err := a.sessions.GetArchived(ctx, sid)
	if err != nil || !found || !a.archivedSessionVisibleTo(ctx, actor, s) {
		return Session{}, false
	}
	return s, true
}

func (a *App) archivedSessionPage(ctx context.Context, p sessionToolArgs, limit int) ([]Session, error) {
	if p.MachineID == "" {
		return a.sessions.ListArchivedByTask(ctx, p.ActionID, p.After, limit)
	}
	var matching []Session
	pageSize := max(50, limit)
	for after := p.After; ; {
		page, err := a.sessions.ListArchivedByTask(ctx, p.ActionID, after, pageSize)
		if err != nil {
			return nil, err
		}
		for _, s := range page {
			if s.MachineID == p.MachineID {
				matching = append(matching, s)
				if len(matching) == limit {
					return matching, nil
				}
			}
		}
		if len(page) < pageSize {
			return matching, nil
		}
		after = page[len(page)-1].ID
	}
}

func (a *App) archivedSessionContent(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	limit := p.MaxFrames
	if limit == 0 {
		limit = historyWindowDefaultFrames
	}
	snap, code := a.recordSnapshotForTool(ctx, owner, wire.ConvSnapshotRequest{
		SessionID: s.ID,
		BeforeSeq: p.BeforeSeq,
		Limit:     min(limit, historyWindowMaxFrames),
	})
	if code == wire.HistoryErrNotFound {
		// The action owner can see the session row even when the underlying record
		// is in Trash or the archive itself cannot be disclosed.
		code = wire.HistoryErrRecordMissing
	}
	if code != "" {
		return nil, errors.New(code)
	}
	items := snap.Items
	if items == nil {
		items = []wire.ConvItem{}
	}
	recent, err := a.deliveries.recent(ctx, owner, s.ID, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"sessionId": s.ID,
		"archived":  true,
		"source":    "record",
		"conversation": wire.ConversationRead{
			SessionID: s.ID,
			Source:    "record",
			Items:     embedRefsForAgent(items),
			LastSeq:   snap.LastSeq,
			OlderSeq:  snap.OlderSeq,
			Record:    snap.Record,
		},
		"complete":         snap.Record != nil && snap.Record.Complete && snap.OlderSeq == 0,
		"throughSeq":       snap.LastSeq,
		"recentDeliveries": recent,
		"summary":          nil,
	}, nil
}

func (a *App) archivedSessionGet(_ context.Context, _ string, s Session) map[string]any {
	return map[string]any{"session": a.archivedSessionToolView(s), "source": "relay_archived_session"}
}

func (a *App) archivedSessionToolView(s Session) sessionToolView {
	view := Session{
		ID: s.ID, MachineID: s.MachineID, Agent: s.Agent, Vendor: s.Vendor,
		Workspace: s.Workspace, Title: s.Title, Phase: wire.PhaseEnded,
		StartedAt: s.StartedAt, UpdatedAt: s.UpdatedAt, EndedAt: s.EndedAt,
		Code: s.Code, ArchivedAt: s.ArchivedAt, Goal: s.Goal, LastNotice: s.LastNotice,
		TaskID: s.TaskID, TaskRole: s.TaskRole, TaskLane: s.TaskLane,
	}
	restoreSessionActivityTime(&view)
	return sessionToolView{
		Session:     a.decorateSessionTask(nil, view),
		TitleAuto:   s.TitleSource == "default" || s.TitleSource == "ai",
		MachineName: a.machineNameOnly(s.MachineID),
	}
}
