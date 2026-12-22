package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

const actionWorkRecordColumns = `owner,task_id,kind,id,version,data_json,created_at,updated_at`

func (s *mysqlActionDossierStore) GetActionRecord(ctx context.Context, owner, taskID, kind, id string) (ActionWorkRecord, bool, error) {
	r, err := scanWorkRecord(s.pg.db.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=?`, owner, taskID, kind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ActionWorkRecord{}, false, nil
	}
	return r, err == nil, err
}

// docPathMachineTx reads which computer a document version's local paths were
// explicitly attributed to; empty means the writer's own computer.
func docPathMachineTx(ctx context.Context, tx *sql.Tx, owner, taskID, id string) (string, error) {
	row, err := scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=?`, owner, taskID, docPathMachineKind, id))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return readDocPathMachineRecord(row), err
}

// saveDocPathMachineTx commits with the document version it describes.
func saveDocPathMachineTx(ctx context.Context, tx *sql.Tx, r *ActionWorkRecord) error {
	if r == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES (?,?,?,?,?,?,?,?)`, r.Owner, r.TaskID, r.Kind, r.ID, r.Version, string(r.Data), r.CreatedAt.UTC(), r.UpdatedAt.UTC())
	return err
}

func scanWorkRecord(row rowScanner) (ActionWorkRecord, error) {
	var r ActionWorkRecord
	err := row.Scan(&r.Owner, &r.TaskID, &r.Kind, &r.ID, &r.Version, &r.Data, &r.CreatedAt, &r.UpdatedAt)
	r.CreatedAt, r.UpdatedAt = r.CreatedAt.UTC(), r.UpdatedAt.UTC()
	return r, err
}

func (s *mysqlActionDossierStore) WriteActionRecord(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	return s.writeActionRecordWriteCA2(ctx, in)
}

func (s *mysqlActionDossierStore) rawWriteActionRecordCA2(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	tx, err := s.lockTaskTx(ctx, in.Record.Owner, in.Record.TaskID, in.Guard)
	if err != nil {
		return ActionWorkRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if raw, found, err := claimKeyTx(ctx, tx, in.Record.Owner, in.Record.TaskID, in.Idem, in.Now); err != nil {
		return ActionWorkRecord{}, err
	} else if found {
		var r ActionWorkRecord
		err = json.Unmarshal(raw, &r)
		r.Owner, r.TaskID = in.Record.Owner, in.Record.TaskID
		return r, err
	}
	old, err := scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=? FOR UPDATE`, in.Record.Owner, in.Record.TaskID, in.Record.Kind, in.Record.ID))
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ActionWorkRecord{}, err
	}
	next, err := validateRecordWrite(in, old, found)
	if err != nil {
		return next, err
	}
	if in.ExistingLaneKey != "" {
		lane, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=? FOR UPDATE`, next.Owner, next.TaskID, in.ExistingLaneKey))
		if errors.Is(err, sql.ErrNoRows) {
			return next, errIntakeLaneNotFound
		}
		if err != nil {
			return next, err
		}
		if err := validateIntakeLaneTarget(lane, in.ExistingLaneKey); err != nil {
			return next, err
		}
	}
	if target := in.WithdrawTarget; target != nil {
		prior, err := scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind='intake' AND id=? FOR UPDATE`, next.Owner, target.TaskID, target.ID))
		if errors.Is(err, sql.ErrNoRows) {
			return next, errors.New("intake_merge_target_missing")
		}
		if err != nil {
			return next, err
		}
		withdrawn, err := withdrawnIntakeRecord(in.Record, prior, *target, in.Now)
		if err != nil {
			return next, err
		}
		if _, err = advanceDossierCursorTx(ctx, tx, next.Owner, target.TaskID, "relay", in.Now); err != nil {
			return next, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE agent_task_work_records SET version=?,data_json=?,updated_at=? WHERE owner=? AND task_id=? AND kind='intake' AND id=?`, withdrawn.Version, string(withdrawn.Data), withdrawn.UpdatedAt, withdrawn.Owner, withdrawn.TaskID, withdrawn.ID); err != nil {
			return next, err
		}
	}
	if !found {
		var n int
		query := `SELECT COUNT(*) FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=?`
		if next.Kind == "submission" {
			query = `SELECT COUNT(*) FROM agent_task_work_records r ` + submissionCardJoins + `
				WHERE r.owner=? AND r.task_id=? AND r.kind=? AND ` + submissionUsesQuota
		}
		if err = tx.QueryRowContext(ctx, query, next.Owner, next.TaskID, next.Kind).Scan(&n); err != nil {
			return next, err
		}
		if n >= actionTodosMax {
			return next, dossierFullError{Reason: "todos"}
		}
	}
	var revision uint64
	advance := func() (uint64, error) {
		if revision != 0 {
			return revision, nil
		}
		var err error
		revision, err = advanceDossierCursorTx(ctx, tx, next.Owner, next.TaskID, "relay", in.Now)
		return revision, err
	}
	if in.DropLane != "" {
		lane, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=? FOR UPDATE`, next.Owner, next.TaskID, in.DropLane))
		if errors.Is(err, sql.ErrNoRows) {
			return next, errors.New("lane_not_found")
		}
		if err != nil {
			return next, err
		}
		if !canDropUnsentLane(lane) {
			return next, errors.New("intake_lane_dispatched")
		}
		var inUse bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM agent_task_work_records
			WHERE owner=? AND task_id=? AND kind='intake' AND id<>?
			AND JSON_UNQUOTE(JSON_EXTRACT(data_json, '$.triage.state'))='to_lane'
			AND JSON_UNQUOTE(JSON_EXTRACT(data_json, '$.triage.existingLane'))='true'
			AND BINARY JSON_UNQUOTE(JSON_EXTRACT(data_json, '$.triage.laneKey'))=?
		)`, next.Owner, next.TaskID, next.ID, in.DropLane).Scan(&inUse); err != nil {
			return next, err
		}
		if inUse {
			return next, errIntakeLaneInUse
		}
		if _, err := advance(); err != nil {
			return next, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=?`, next.Owner, next.TaskID, in.DropLane); err != nil {
			return next, err
		}
	}
	if f := in.ReviewFact; f != nil {
		if f.Owner != next.Owner || f.TaskID != next.TaskID || f.Review == nil {
			return next, errInvalidArguments
		}
		lane, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=? FOR UPDATE`, f.Owner, f.TaskID, f.LaneKey))
		if errors.Is(err, sql.ErrNoRows) {
			return next, errors.New("lane_not_found")
		}
		if err != nil {
			return next, err
		}
		oldLane := cloneLane(lane)
		lane, err = applyLaneFact(lane, *f)
		if err != nil {
			return next, err
		}
		if !sameDossierLane(oldLane, lane) {
			lane.Rev, err = advance()
			if err != nil {
				return next, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE agent_task_lanes SET rev=?,contract_json=?,status=?,updated_at=? WHERE owner=? AND task_id=? AND lane_key=?`, lane.Rev, jsonOrNil(lane.Contract), lane.Status, lane.UpdatedAt.UTC(), f.Owner, f.TaskID, f.LaneKey); err != nil {
				return next, err
			}
		}
	}
	if l := in.NewLane; l != nil {
		if l.Owner != next.Owner || l.TaskID != next.TaskID || !validLaneKey(l.LaneKey) || l.Status != laneStatusQueued || l.Role != "" || l.Coordinator != "" || l.RoleUpdate != nil || l.CoordinatorUpdate != nil {
			return next, errInvalidArguments
		}
		var exists, n int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(lane_key=?),0) FROM agent_task_lanes WHERE owner=? AND task_id=?`, l.LaneKey, next.Owner, next.TaskID).Scan(&n, &exists); err != nil {
			return next, err
		}
		if exists > 0 {
			return next, errors.New("lane_already_exists")
		}
		if n >= actionLanesMax {
			return next, dossierFullError{Reason: "lanes"}
		}
		l.Rev, err = advance()
		if err != nil {
			return next, err
		}
		planned := plannedLaneCarrier(*l)
		if _, err = tx.ExecContext(ctx, `INSERT INTO agent_task_lanes (`+actionLaneColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, l.TaskID, l.LaneKey, l.Owner, l.Title, planned.Agent, planned.Model, planned.Effort, l.BriefDoc, l.ReportDoc, l.Status, l.SessionID, jsonOrNil(l.History), l.SortOrder, l.UpdatedAt.UTC(), jsonOrNil(l.Contract), l.Rev, l.Role, l.Coordinator); err != nil {
			return next, err
		}
	}
	if !found || !sameDossierJSON(string(old.Data), string(next.Data)) {
		if _, err = advance(); err != nil {
			return next, err
		}
	} else {
		next = old
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE version=VALUES(version),data_json=VALUES(data_json),updated_at=VALUES(updated_at)`, next.Owner, next.TaskID, next.Kind, next.ID, next.Version, string(next.Data), next.CreatedAt, next.UpdatedAt); err != nil {
		return next, err
	}
	if next.Kind == "submission" {
		if err := storageSyncRefsTx(ctx, tx, next.Owner, next.TaskID, "submission", next.ID, string(next.Data)); err != nil {
			return next, err
		}
	}
	if in.ReturnDelivery != nil {
		if _, err = createSessionDeliveryTx(ctx, tx, *in.ReturnDelivery); err != nil {
			return next, err
		}
	}
	if in.Log != nil {
		if _, err := appendActionLogTx(ctx, tx, *in.Log); err != nil {
			return next, err
		}
	}
	if err = rememberKeyTx(ctx, tx, next.Owner, next.TaskID, in.Idem, next, in.Now); err != nil {
		return next, err
	}
	return next, tx.Commit()
}

func (s *mysqlActionDossierStore) ListActionRecords(ctx context.Context, owner, taskID, kind string) ([]ActionWorkRecord, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? ORDER BY created_at,id`, owner, taskID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ActionWorkRecord{}
	for rows.Next() {
		r, err := scanWorkRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// A forwarded submission keeps shown_to_user after delivery. Its linked card
// holds the user's verdict. Missing cards and unknown states still use quota.
const submissionCardJoins = `
	LEFT JOIN agent_decisions d ON d.id=r.data_json->>'$.decisionId' AND d.owner=r.owner AND d.task_id=r.task_id AND r.data_json->>'$.kind'<>'debug_page'
	LEFT JOIN agent_view_requests v ON v.id=r.data_json->>'$.decisionId' AND v.owner=r.owner AND r.data_json->>'$.kind'='debug_page'`

const submissionUsesQuota = `NOT (
	COALESCE(r.data_json->>'$.state' IN ('host_passed','host_returned'), FALSE) OR
	(COALESCE(r.data_json->>'$.state'='shown_to_user', FALSE) AND
	 (COALESCE(d.status='answered' AND d.resolved_by='user', FALSE) OR
	  COALESCE(v.status IN ('answered','withdrawn') AND v.resolved_by='user', FALSE))))`

func checkTodoQuotaTx(ctx context.Context, tx *sql.Tx, owner, taskID string, fresh int, noticeID string) error {
	if fresh == 0 {
		return nil
	}
	var used int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_task_todos t
		LEFT JOIN agent_task_work_records r ON r.task_id=BINARY t.task_id AND r.owner=BINARY t.owner AND r.kind='submission' AND r.id=BINARY t.submission_id `+
		submissionCardJoins+` WHERE t.owner=? AND t.task_id=? AND `+submissionUsesQuota, owner, taskID).Scan(&used)
	if err != nil {
		return err
	}
	if used+fresh <= actionTodosMax {
		return nil
	}
	if noticeID != "" {
		// A verdict may commit before a delayed notice is retried.
		var decided bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_task_work_records r `+submissionCardJoins+
			` WHERE r.owner=? AND r.task_id=? AND r.kind='submission' AND r.id=? AND NOT (`+submissionUsesQuota+`))`, owner, taskID, noticeID).Scan(&decided)
		if err != nil || decided {
			return err
		}
	}
	return dossierFullError{Reason: "todos"}
}
