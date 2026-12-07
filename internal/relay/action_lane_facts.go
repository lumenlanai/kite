package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// LaneFact carries relay-authenticated facts. It is never decoded from tool args.
type LaneFact struct {
	DefaultPlanned *LaneCarrier
	DeclarationSHA string
	Host           string

	TargetSession *string // source lane attachment captured by a submission

	Owner, TaskID, LaneKey, SessionID string
	Status                            string
	Actual                            *LaneCarrier
	Deliverables                      []LaneDeliverable
	Review                            *LaneReview
	Report                            ActionDoc
	At                                time.Time
}

func applyLaneFact(l ActionLane, f LaneFact) (ActionLane, error) {
	l = cloneLane(l)
	if l.Contract == nil {
		l.Contract = &LaneContract{}
	}
	c := l.Contract
	if f.DefaultPlanned != nil {
		if laneDeclarationSHA(l) != f.DeclarationSHA {
			return l, errors.New("preview_stale")
		}
		planned := *f.DefaultPlanned
		c.Planned = &planned
	}

	if f.Status != "" {
		if c.DispatchKey != "" && c.DispatchKey != f.SessionID {
			return l, errors.New("lane_session_changed")
		}
		if l.SessionID != "" && l.SessionID != f.SessionID {
			return l, errors.New("lane_session_changed")
		}
		// Members own the running/blocked fact, not the host's plan/review state.
		if l.Status == laneStatusRunning || l.Status == laneStatusBlocked {
			if f.Status == laneStatusBlocked {
				l.Status = laneStatusBlocked
			}
			if f.Status == laneStatusRunning && l.Status == laneStatusBlocked {
				l.Status = laneStatusRunning
			}
		}
	}
	if f.Actual != nil {
		c.Actual = f.Actual
	}
	if len(f.Deliverables) > 0 {
		if c.DispatchKey != "" && c.DispatchKey != f.SessionID {
			return l, errors.New("lane_session_changed")
		}
		for _, review := range c.Reviews {
			if review.Verdict == "must_fix" && !f.Report.CreatedAt.After(review.At) {
				return l, errors.New("lane_report_missing")
			}
		}

		if l.SessionID != "" && l.SessionID != f.SessionID {
			return l, errors.New("lane_session_changed")
		}
		if c.DispatchedAt != nil && !f.Report.CreatedAt.After(*c.DispatchedAt) {
			return l, errors.New("lane_report_missing")
		}
		if l.Status != laneStatusDone && l.Status != laneStatusDropped {
			l.Status = laneStatusDelivered
		}
		for _, d := range f.Deliverables {
			exists := false
			for _, old := range c.Deliverables {
				if old.SessionID == d.SessionID && old.Type == d.Type && old.Value == d.Value && old.ReportVersion == d.ReportVersion {
					exists = true
					break
				}
			}
			if !exists {
				c.Deliverables = append(c.Deliverables, d)
			}
		}
	}
	if f.Review != nil {
		if f.TargetSession != nil && l.SessionID != *f.TargetSession {
			return l, errors.New("lane_session_changed")
		}
		duplicate := false
		for _, old := range c.Reviews {
			if digest.JSON(old) == digest.JSON(*f.Review) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			c.Reviews = append(c.Reviews, *f.Review)
		}
	}
	l.UpdatedAt = f.At
	return l, nil
}

func (s *memActionDossierStore) RecordLaneFact(ctx context.Context, f LaneFact) (ActionLane, error) {
	return s.recordLaneFactCA2(ctx, f)
}

func (s *mysqlActionDossierStore) RecordLaneFact(ctx context.Context, f LaneFact) (ActionLane, error) {
	return s.recordLaneFactWriteCA2(ctx, f)
}

func (s *mysqlActionDossierStore) rawRecordLaneFactCA2(ctx context.Context, f LaneFact) (ActionLane, error) {
	tx, err := s.lockTaskTx(ctx, f.Owner, f.TaskID, TaskGuard{Writable: true, Host: f.Host})
	if err != nil {
		return ActionLane{}, err
	}
	defer func() { _ = tx.Rollback() }()
	l, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=? FOR UPDATE`, f.Owner, f.TaskID, f.LaneKey))
	if errors.Is(err, sql.ErrNoRows) {
		return ActionLane{}, errors.New("lane_not_found")
	}
	if err != nil {
		return ActionLane{}, err
	}
	next, err := applyLaneFact(l, f)
	if err != nil {
		return ActionLane{}, err
	}
	if sameDossierLane(l, next) {
		return l, tx.Commit()
	}
	next.Rev, err = advanceDossierCursorTx(ctx, tx, f.Owner, f.TaskID, "relay", f.At)
	if err != nil {
		return ActionLane{}, err
	}
	if f.DefaultPlanned != nil && next.Contract.Planned != nil {
		p := next.Contract.Planned
		if _, err = tx.ExecContext(ctx, `UPDATE agent_task_lanes SET agent=?,model=?,effort=? WHERE owner=? AND task_id=? AND lane_key=?`, p.Agent, p.Model, p.Effort, f.Owner, f.TaskID, f.LaneKey); err != nil {
			return ActionLane{}, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE agent_task_lanes SET rev=?,contract_json=?, status=?, updated_at=? WHERE owner=? AND task_id=? AND lane_key=?`, next.Rev, jsonOrNil(next.Contract), next.Status, next.UpdatedAt.UTC(), f.Owner, f.TaskID, f.LaneKey); err != nil {

		return ActionLane{}, err
	}
	return next, tx.Commit()
}

func (a *App) recordLaneDelivery(ctx context.Context, owner string, sess Session, refs []statusRef) error {
	if sess.TaskID == "" || sess.TaskLane == "" {
		return nil
	}
	task, err := a.loadCodenameTask(ctx, owner, sess.TaskID)
	if errors.Is(err, errActionNotCodenm) {
		return nil
	}
	if err != nil {
		return err
	}
	l, ok, err := a.dossier.GetLane(ctx, owner, task.ID, sess.TaskLane)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("lane_report_missing")
	}
	path := l.ReportDoc
	if path == "" {
		path = "报告/" + l.LaneKey + "/报告.md"
	}
	doc, exists, err := a.dossier.GetDoc(ctx, owner, task.ID, path, 0)
	if err != nil {
		return err
	}
	after := sess.StartedAt
	if l.Contract != nil && l.Contract.DispatchedAt != nil {
		after = *l.Contract.DispatchedAt
	}
	if !exists || !doc.CreatedAt.After(after) {
		return errors.New("lane_report_missing")
	}
	now := time.Now().UTC()
	deliverables := []LaneDeliverable{}
	for _, r := range refs {
		if r.Type == "pr" || r.Type == "commit" || r.Type == "file" {
			deliverables = append(deliverables, LaneDeliverable{Type: r.Type, Value: r.Value, ReportVersion: doc.Version, SessionID: sess.ID, At: now})
		}
	}
	if len(deliverables) == 0 {
		return errors.New("deliverable_ref_required")
	}
	fact := LaneFact{Owner: owner, TaskID: task.ID, LaneKey: l.LaneKey, SessionID: sess.ID, Report: doc, Deliverables: deliverables, At: now}
	if _, err := applyLaneFact(l, fact); err != nil {
		return err
	}
	_, err = a.dossier.RecordLaneFact(ctx, fact)
	return err
}

// A non-enforcing roster must never swallow the independently durable status
// event. Do not relax fact validation or write an inconsistent fact instead.
func (a *App) recordReportedLaneFacts(ctx context.Context, owner string, sess Session, state string, refs []statusRef) ([]string, error) {
	switch state {
	case sessiontools.StatusDelivered, sessiontools.StatusDone, sessiontools.StatusBlocked, sessiontools.StatusProgress:
	default:
		return nil, nil
	}
	if sess.TaskID == "" || sess.TaskLane == "" {
		return nil, nil
	}
	task, err := a.loadCodenameTask(ctx, owner, sess.TaskID)
	if errors.Is(err, errActionNotCodenm) {
		return nil, nil
	}
	if err != nil {
		return a.laneStatusWarning(sess, "unknown", "lane_policy_unavailable", err), nil
	}
	g, err := governanceOf(task)
	if err != nil {
		return a.laneStatusWarning(sess, "unknown", "lane_policy_unavailable", err), nil
	}
	switch state {
	case sessiontools.StatusDelivered, sessiontools.StatusDone:
		err = a.recordLaneDelivery(ctx, owner, sess, refs)
	case sessiontools.StatusBlocked:
		err = a.recordLaneBlockStatus(ctx, owner, sess, laneStatusBlocked)
	case sessiontools.StatusProgress:
		err = a.recordLaneBlockStatus(ctx, owner, sess, laneStatusRunning)
	}
	if err == nil || g.Mode == "enforce" {
		return nil, err
	}
	code := "lane_fact_write_failed"
	switch err.Error() {
	case "lane_session_changed", "lane_report_missing", "deliverable_ref_required", "lane_not_found":
		code = err.Error()
	}
	return a.laneStatusWarning(sess, g.Mode, code, err), nil
}

func (a *App) laneStatusWarning(sess Session, mode, code string, err error) []string {
	a.log.Warn("relay: 分路事实写入失败，保留状态上报", zap.String("task", sess.TaskID), zap.String("lane", sess.TaskLane), zap.String("session", sess.ID), zap.String("mode", mode), zap.Error(err))
	return []string{code}
}

func (a *App) recordLaneBlockStatus(ctx context.Context, owner string, sess Session, state string) error {
	if sess.TaskID == "" || sess.TaskLane == "" {
		return nil
	}
	task, err := a.loadCodenameTask(ctx, owner, sess.TaskID)
	if errors.Is(err, errActionNotCodenm) {
		return nil
	}
	if err != nil {
		return err
	}
	_, ok, err := a.dossier.GetLane(ctx, owner, task.ID, sess.TaskLane)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	_, err = a.dossier.RecordLaneFact(ctx, LaneFact{Owner: owner, TaskID: task.ID, LaneKey: sess.TaskLane, SessionID: sess.ID, Status: state, At: time.Now().UTC()})
	return err
}
