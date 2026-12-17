package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.uber.org/zap"
)

var errSessionNotFound = errors.New("session_not_found")
var errSessionTaskConflict = errors.New("session_task_conflict")

type sessionTaskConflict struct{ task, role string }

func (e *sessionTaskConflict) Error() string { return errSessionTaskConflict.Error() }
func (e *sessionTaskConflict) Unwrap() error { return errSessionTaskConflict }

type sessionUpdate uint8

const (
	sessionUpdateTitle sessionUpdate = iota
	sessionUpdateTask
	sessionUpdateLane
	sessionUpdateNotice
	sessionUpdateTerminal
	sessionUpdatePendingResume
	sessionUpdateAutoUpgradeResume
)

// Serialize metadata with lifecycle writes, persist only the owned columns, then publish.
func (s *SessionStore) updateSession(id string, update sessionUpdate, apply func(*Session) bool) (bool, error) {
	return s.updateSessionContext(context.Background(), id, update, apply)
}

func (s *SessionStore) updateSessionContext(ctx context.Context, id string, update sessionUpdate, apply func(*Session) bool) (bool, error) {
	lock := s.sessionWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	next, exists := s.Get(id)
	previousTitle := next.Title
	next.taskUpdateFrom = next.TaskID
	if !exists || !apply(&next) {
		return false, nil
	}
	if update == sessionUpdateTitle && next.EndedAt == nil {
		next.UpdatedAt = s.now()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var err error
	if repo, ok := s.repo.(*mysqlSessionRepo); ok && update == sessionUpdateAutoUpgradeResume {
		err = repo.updateSessionContext(ctx, next, update)
	} else {
		err = s.repo.UpdateSession(next, update)
	}
	if err != nil {
		var conflict *sessionTaskConflict
		if errors.As(err, &conflict) {
			s.mu.Lock()
			if current := s.sessions[id]; current != nil {
				current.TaskID, current.TaskRole = conflict.task, conflict.role
			}
			s.mu.Unlock()
		}
		return false, err
	}
	if update == sessionUpdateTitle {
		s.syncLightActionTitle(next, previousTitle)
	}
	s.mu.Lock()
	if current := s.sessions[id]; current != nil {
		applySessionUpdate(current, next, update)
	}
	s.mu.Unlock()
	return true, nil
}

func applySessionUpdate(dst *Session, src Session, update sessionUpdate) {
	switch update {
	case sessionUpdateTitle:
		dst.Title, dst.TitleSource, dst.UpdatedAt = src.Title, src.TitleSource, src.UpdatedAt
	case sessionUpdateTask:
		dst.TaskID, dst.TaskRole = src.TaskID, src.TaskRole
		if src.taskFreshLight {
			dst.TaskLane = ""
		}
	case sessionUpdateLane:
		dst.TaskLane = src.TaskLane
	case sessionUpdateNotice:
		dst.LastNotice = src.LastNotice
	case sessionUpdateTerminal:
		dst.TermSnapshot, dst.TermSnapshotSeq, dst.termSnapshotClean = src.TermSnapshot, src.TermSnapshotSeq, src.termSnapshotClean
	case sessionUpdatePendingResume:
		dst.PendingResumeRequestID, dst.PendingResumeAt = src.PendingResumeRequestID, src.PendingResumeAt
	case sessionUpdateAutoUpgradeResume:
		dst.AutoUpgradeResume = src.AutoUpgradeResume
	}
}

func (r *memSessionRepo) UpdateSession(s Session, update sessionUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.sessions[s.ID]
	if !ok {
		return fmt.Errorf("%w: %s", errSessionNotFound, s.ID)
	}
	if update == sessionUpdateTask && current.TaskID != "" && current.TaskID != s.taskUpdateFrom && current.TaskID != s.TaskID {
		return &sessionTaskConflict{current.TaskID, current.TaskRole}
	}
	applySessionUpdate(&current, s, update)
	r.sessions[s.ID] = current
	return nil
}

func (r *mysqlSessionRepo) UpdateSession(s Session, update sessionUpdate) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.updateSessionContext(ctx, s, update)
}

func (r *mysqlSessionRepo) updateSessionContext(ctx context.Context, s Session, update sessionUpdate) error {
	var columns string
	var args []any
	switch update {
	case sessionUpdateTitle:
		return r.updateLightSessionTitle(s)
	case sessionUpdateTask:
		columns, args = "task_id=?, task_role=?", []any{s.TaskID, s.TaskRole}
	case sessionUpdateLane:
		columns, args = "task_lane=?", []any{s.TaskLane}
	case sessionUpdateNotice:
		columns, args = "last_notice_json=?", []any{encodeSessionNotice(s.LastNotice)}
	case sessionUpdateTerminal:
		columns, args = "term_snapshot=?, term_snapshot_seq=?", []any{s.TermSnapshot, s.TermSnapshotSeq}
	case sessionUpdatePendingResume:
		columns, args = "pending_resume_request_id=?, pending_resume_at=?", []any{s.PendingResumeRequestID, pendingResumeAtColumn(s.PendingResumeAt)}
	case sessionUpdateAutoUpgradeResume:
		columns, args = "auto_upgrade_resume_json=?", []any{jsonOrNil(s.AutoUpgradeResume)}
	default:
		return fmt.Errorf("invalid session update: %d", update)
	}
	where := " WHERE id=?"
	args = append(args, s.ID)
	if update == sessionUpdateTask {
		where += " AND task_id IN ('', ?)"
		args = append(args, s.taskUpdateFrom)
	}
	return r.sessionResidentCL().Write(ctx, func(ctx context.Context) error {
		result, err := r.pg.db.ExecContext(ctx, "UPDATE sessions SET "+columns+where, args...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count > 0 {
			return nil
		}
		if update == sessionUpdateTask {
			var task, role string
			err := r.pg.db.QueryRowContext(ctx, `SELECT task_id,task_role FROM sessions WHERE id=?`, s.ID).Scan(&task, &role)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s", errSessionNotFound, s.ID)
			}
			if err != nil {
				return err
			}
			if task != s.TaskID || role != s.TaskRole {
				return &sessionTaskConflict{task, role}
			}
			return nil
		}
		// The default MySQL DSN counts changed rows, so a repeated value can also return zero.
		var exists bool
		if err := r.pg.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)", s.ID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: %s", errSessionNotFound, s.ID)
		}
		return nil
	})
}

func (a *App) reportSessionPersistenceFailure(machineID, sessionID string, err error) {
	a.log.Warn("session persistence failed", zap.String("machine", machineID), zap.String("session", sessionID), zap.Error(err))
}
