package relay

import (
	"context"
	"database/sql"
	"slices"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (h hostSessions) DoneDurable(sessionID, code string, resumable bool) (bool, bool, error) {
	return h.a.sessions.DoneDurable(sessionID, code, resumable)
}

func (h hostSessions) DeleteDurable(sessionID string) (bool, error) {
	return h.a.sessions.DeleteDurable(sessionID)
}

func (hostSessions) DecisionKinds() []string { return slices.Clone(decisionKinds) }

func (h hostSessions) MachineOf(sessionID string) (string, bool) {
	return h.a.sessions.MachineOf(sessionID)
}

func (h hostSessions) SwitchPermission(ctx context.Context, owner, sessionID string, mode wire.PermissionMode) error {
	return h.a.switchSessionPermission(ctx, owner, sessionID, mode)
}

func (h hostSessions) CardPermissionSwitch(sessionID, cardID string) (ext.CardSwitch, bool) {
	return h.a.cardPermissionSwitch(sessionID, cardID)
}

func (h hostSessions) SessionRuns() ext.SessionRunRepo { return h.a.sessionRuns }

func (h hostSessions) GetSession(sessionID string) (ext.Session, bool) {
	session, ok := h.a.sessions.Get(sessionID)
	session.PermissionSwitch = h.a.permissionSwitchView(sessionID)
	return publicRelaySession(session), ok
}

func (h hostSessions) ListSessions() []ext.Session {
	return publicRelaySessions(h.a.sessions.List())
}

func (h hostSessions) ListMachineSessions(machineID string) []ext.Session {
	return publicRelaySessions(h.a.sessions.ListByMachine(machineID))
}

func publicRelaySessions(sessions []Session) []ext.Session {
	if sessions == nil {
		return nil
	}
	result := make([]ext.Session, len(sessions))
	for i, session := range sessions {
		result[i] = publicRelaySession(session)
	}
	return result
}

func publicRelaySession(s Session) ext.Session {
	session := ext.Session{
		SessionEventSource: ext.SessionEventSource{
			SessionTitleInput: ext.SessionTitleInput{Title: s.Title, TitleSource: s.TitleSource, TaskID: s.TaskID, TaskLane: s.TaskLane},
			ID:                s.ID, MachineID: s.MachineID, TaskRole: s.TaskRole, Goal: s.Goal, Vendor: s.Vendor, TUI: s.TUI,
			DispatchedBySession: s.DispatchedBySession, DispatchedByCredential: s.DispatchedByCredential,
		},
		Agent: s.Agent, Workspace: s.Workspace, Kind: s.Kind, StartedBy: s.StartedBy, StartedAt: s.StartedAt,
		ActionRole: s.ActionRole, Running: s.Running, Attended: attendedSession(s), SecretEligible: s.SecretEligible,
		SecretReason: s.SecretReason, PermissionMode: s.PermissionMode, PermissionSwitch: s.PermissionSwitch,
	}
	if s.EndedAt != nil {
		ended := *s.EndedAt
		session.EndedAt = &ended
	}
	if s.LaneSnapshot != nil {
		for _, norm := range s.LaneSnapshot.TeamNorms {
			session.TeamNorms = append(session.TeamNorms, ext.SessionNormRef{ID: norm.ID, Version: norm.Version})
		}
	}
	return session
}

func (h hostSessions) SessionDisplayTitle(input ext.SessionTitleInput) string {
	return h.a.sessionDisplayTitle(Session{Title: input.Title, TitleSource: input.TitleSource, TaskID: input.TaskID, TaskLane: input.TaskLane})
}

func (h hostSessions) SessionPendingIndexFor(owner string) ext.SessionPendingIndex {
	index := h.a.sessionPendingIndexFor(owner)
	return ext.SessionPendingIndex{Approvals: index.approvals, Reviews: index.reviews}
}

func (h hostSessions) SessionToolViewOf(sessionID string, pending ext.SessionPendingIndex) (ext.SessionToolView, bool) {
	s, ok := h.a.sessions.Get(sessionID)
	if !ok {
		return ext.SessionToolView{}, false
	}
	view := h.a.sessionToolViewOf(s, sessionPendingIndex{approvals: pending.Approvals, reviews: pending.Reviews})
	return publicSessionToolView(view), true
}

func publicSessionToolView(view sessionToolView) ext.SessionToolView {
	result := ext.SessionToolView{MachineName: view.MachineName}
	if waiting := view.Waiting; waiting != nil {
		result.Waiting = &ext.SessionWaiting{Reason: waiting.Reason, BatchID: waiting.BatchID}
		if waiting.Menu != nil {
			result.Waiting.MenuID = waiting.Menu.MenuID
		}
	}
	return result
}

func (h hostSessions) CurrentSessionMenu(sessionID string) (wire.TermMenu, bool) {
	return h.a.currentSessionMenu(sessionID)
}

func (h hostSessions) PublishCurrentPhase(sessionID string) error {
	return h.a.publishCurrentPhase(sessionID)
}

func (h hostSessions) ResolveSessionPermission(actor string, f wire.Frame) (bool, error) {
	return h.a.resolveSessionPermission(actor, f)
}

func (h hostSessions) ResolveSessionReview(actor string, f wire.Frame, via string) bool {
	return h.a.resolveSessionReview(actor, f, via)
}

func (h hostSessions) SessionKeyOf(c *gin.Context) string {
	return h.a.sessionKeyOf(c)
}

func (h hostSessions) SessionLedBy(sessionID, caller string) bool {
	return h.a.sessionLedBy(sessionID, caller)
}

func (h hostSessions) SessionLocaleResolver(owner string) string {
	return h.a.sessionLocaleResolver(owner)
}

func (h hostSessions) DeleteSessionWaitsTx(ctx context.Context, tx *sql.Tx, sid string) error {
	return deleteSessionWaitsTx(ctx, tx, sid)
}

func (h hostSessions) PurgeTerminalInboxMachine(ctx context.Context, tx *sql.Tx, machine string) error {
	return purgeTerminalInboxMachine(ctx, tx, machine)
}

func (h hostSessions) RecordKeyOf(row ext.SessionArchive) string {
	return recordKeyOf(row)
}

func (h hostSessions) RecordObjectKeys(ctx context.Context, row ext.SessionArchive) ([]string, error) {
	return h.a.RecordObjectKeys(ctx, row)
}

func (h hostSessions) SessionCommandSessionID(owner, key string) string {
	return sessionCommandSessionID(owner, key)
}

func (h hostSessions) TruncateTerminalInboxLog(value string) string {
	return ext.TruncateTerminalInboxLog(value)
}

func (h hostSessions) WarnNonNumericLimit(log *zap.Logger, key string) {
	warnNonNumericLimit(log, key)
}

func (h hostSessions) WebIdentityOf(c *gin.Context) (ext.Principal, bool) {
	return webIdentityOf(c)
}

func (h hostSessions) FinalizeAndConvergeEndedSessionLocked(ctx context.Context, sessionID, code, message string, notice ext.FinalizationNotice) error {
	return h.a.finalizeAndConvergeEndedSessionLocked(ctx, sessionID, code, message, finalizationNotice(notice))
}
