package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func recordArrivalWindow() time.Duration {
	return time.Duration(wire.ConvRecordArrivalWindowMillis) * time.Millisecond
}

func (a *App) recordArrivalCode(ctx context.Context, rs archiveRecordStore, actor, sessionID string) string {
	deleted, err := rs.ArchiveDeletedBySession(ctx, sessionID)
	if err != nil {
		return wire.ConvSnapshotDeniedBusy
	}
	if deleted {
		return wire.ConvSnapshotDeniedRecordMissing
	}
	if sess, ok := a.sessions.Get(sessionID); ok {
		if !a.sessionAccessibleTo(actor, sessionID) {
			return wire.ConvSnapshotDeniedSessionGone
		}
		if sess.EndedAt == nil {
			if sess.Running && sess.SuspendedAt == nil {
				return wire.ConvSnapshotDeniedRecordPending
			}
			return wire.ConvSnapshotDeniedRecordFailed
		}
		if a.sessions.now().Before(sess.EndedAt.Add(recordArrivalWindow())) {
			return wire.ConvSnapshotDeniedRecordPending
		}
		return wire.ConvSnapshotDeniedRecordFailed
	}
	if ticket, ok := a.sessions.RecentlyEnded(sessionID); ok {
		if isDevEscapeActor(actor) || (ticket.StartedBy != "" && actor == ticket.StartedBy) {
			return wire.ConvSnapshotDeniedRecordPending
		}
		owned, err := a.ownsMachineStrictChecked(actor, ticket.ArchiveMachine)
		if err != nil {
			return wire.ConvSnapshotDeniedBusy
		}
		if !owned {
			return wire.ConvSnapshotDeniedSessionGone
		}
		return wire.ConvSnapshotDeniedRecordPending
	}
	return wire.ConvSnapshotDeniedRecordMissing
}
