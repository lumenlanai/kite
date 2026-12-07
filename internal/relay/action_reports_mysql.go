package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
)

const workReportCols = `owner, project_id, work_order_id, attempt, session_id, schema_name,
	completion_state, summary, result_json, changes_json, evidence_refs_json, decision_requests_json,
	follow_ups_json, idempotency_key, revision, created_at, updated_at, summary_total_runes,
	review_decision, summary_full`

func nullableWorkReportResult(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

func scanWorkReport(row interface{ Scan(...any) error }) (WorkReport, error) {
	var report WorkReport
	var changesJSON, evidenceJSON, decisionsJSON, followUpsJSON []byte
	var resultJSON, summaryFull sql.NullString
	if err := row.Scan(
		&report.Owner, &report.ProjectID, &report.WorkOrderID, &report.Attempt,
		&report.SessionID, &report.Schema, &report.CompletionState, &report.Summary,
		&resultJSON, &changesJSON, &evidenceJSON, &decisionsJSON, &followUpsJSON,
		&report.IdempotencyKey, &report.Revision, &report.CreatedAt, &report.UpdatedAt,
		// 存量行是 0（见 0093）：0 = 没截断，界面因此对老数据一个字都不多说。
		&report.SummaryTotalRunes,
		// 存量行是 ''（见 0096）：空 = 这一步不是评审，空值不参与任何判定。
		&report.ReviewDecision,
		// 存量行是 NULL（见 0106）：只有真的截过的报告才有全文。
		&summaryFull,
	); err != nil {
		return WorkReport{}, err
	}
	if resultJSON.Valid {
		report.Result = json.RawMessage(resultJSON.String)
	}
	if summaryFull.Valid {
		report.SummaryFull = summaryFull.String
	}
	for _, item := range []struct {
		raw []byte
		dst any
	}{
		{changesJSON, &report.Changes},
		{evidenceJSON, &report.EvidenceRefs},
		{decisionsJSON, &report.DecisionRequests},
		{followUpsJSON, &report.FollowUps},
	} {
		if err := json.Unmarshal(item.raw, item.dst); err != nil {
			return WorkReport{}, fmt.Errorf("decode work report JSON: %w", err)
		}
	}
	if report.Revision == 0 || !validWorkReport(report) {
		return WorkReport{}, errActionRuntimeInvalid
	}
	return report, nil
}

func encodeWorkReportJSON(report WorkReport) ([]byte, []byte, []byte, []byte, error) {
	changesJSON, err := encodeActionJSON(report.Changes)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	evidenceJSON, err := encodeActionJSON(report.EvidenceRefs)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	decisionsJSON, err := encodeActionJSON(report.DecisionRequests)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	followUpsJSON, err := encodeActionJSON(report.FollowUps)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return changesJSON, evidenceJSON, decisionsJSON, followUpsJSON, nil
}

const decisionInboxCols = `seq, id, owner, project_id, work_order_id, attempt, event_type,
	payload_json, idempotency_key, acked_at, acked_by_session_id, created_at`

func scanDecisionInboxEvent(row interface{ Scan(...any) error }) (DecisionInboxEvent, error) {
	var event DecisionInboxEvent
	var workOrderID sql.NullString
	var payloadJSON []byte
	var ackedAt sql.NullTime
	if err := row.Scan(
		&event.Seq, &event.ID, &event.Owner, &event.ProjectID, &workOrderID,
		&event.Attempt, &event.Type, &payloadJSON, &event.IdempotencyKey,
		&ackedAt, &event.AckedBySessionID, &event.CreatedAt,
	); err != nil {
		return DecisionInboxEvent{}, err
	}
	event.WorkOrderID = workOrderID.String
	if ackedAt.Valid {
		value := ackedAt.Time
		event.AckedAt = &value
	}
	if err := json.Unmarshal(payloadJSON, &event.Payload); err != nil {
		return DecisionInboxEvent{}, fmt.Errorf("decode decision inbox payload: %w", err)
	}
	if event.Seq == 0 ||
		!ids.ValidOpaqueID(event.ID, 64) ||
		!ids.ValidOpaqueID(event.Owner, 191) ||
		!ids.ValidOpaqueID(event.ProjectID, 64) ||
		(event.WorkOrderID != "" && !ids.ValidOpaqueID(event.WorkOrderID, 64)) ||
		!ids.ValidOpaqueID(event.Type, 64) ||
		!ids.ValidOpaqueID(event.IdempotencyKey, 191) {
		return DecisionInboxEvent{}, errActionRuntimeInvalid
	}
	return event, nil
}

func getInboxEventByIdempotencyTx(
	ctx context.Context,
	tx *sql.Tx,
	owner, projectID, key string,
) (DecisionInboxEvent, bool, error) {
	event, err := scanDecisionInboxEvent(tx.QueryRowContext(ctx,
		`SELECT `+decisionInboxCols+`
		   FROM action_decision_inbox
		  WHERE owner=? AND project_id=? AND idempotency_key=?
		  FOR UPDATE`,
		owner, projectID, key,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return DecisionInboxEvent{}, false, nil
	}
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	return event, true, nil
}

func insertInboxEventTx(
	ctx context.Context,
	tx *sql.Tx,
	event DecisionInboxEvent,
) (DecisionInboxEvent, error) {
	payloadJSON, err := encodeActionJSON(event.Payload)
	if err != nil {
		return DecisionInboxEvent{}, err
	}
	var ackedAt any
	if event.AckedAt != nil {
		ackedAt = *event.AckedAt
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO action_decision_inbox
		   (id, owner, project_id, work_order_id, attempt, event_type, payload_json,
		    idempotency_key, acked_at, acked_by_session_id, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		event.ID, event.Owner, event.ProjectID, nullableActionID(event.WorkOrderID),
		event.Attempt, event.Type, payloadJSON, event.IdempotencyKey, ackedAt,
		event.AckedBySessionID, event.CreatedAt,
	)
	if err != nil {
		return DecisionInboxEvent{}, err
	}
	seq, err := result.LastInsertId()
	if err != nil || seq <= 0 {
		return DecisionInboxEvent{}, fmt.Errorf("read action inbox seq: %w", err)
	}
	event.Seq = uint64(seq)
	return event, nil
}

func (r *mysqlActionRuntimeRepo) SubmitWorkReport(
	ctx context.Context,
	report WorkReport,
	expectedWorkOrderRevision, expectedReportRevision uint64,
) (WorkReport, DecisionInboxEvent, bool, error) {
	report = cloneWorkReportInput(report)
	if !workReportCollectionsPresent(report) ||
		!normalizeWorkReport(&report) || report.Revision != 0 ||
		expectedWorkOrderRevision == 0 || !validWorkReport(report) {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	project, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		report.ProjectID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project.Owner != report.Owner) {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		report.WorkOrderID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != report.Owner) {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	existing, err := scanWorkReport(tx.QueryRowContext(ctx,
		`SELECT `+workReportCols+`
		   FROM action_work_reports
		  WHERE owner=? AND work_order_id=? AND attempt=? AND idempotency_key=?
		  FOR UPDATE`,
		report.Owner, report.WorkOrderID, report.Attempt, report.IdempotencyKey,
	))
	if err == nil {
		if !workReportIntentEqual(existing, report) {
			return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		eventKey := "report:" + existing.WorkOrderID + ":" + uint32String(existing.Attempt) +
			":" + uint64String(existing.Revision)
		event, found, eventErr := getInboxEventByIdempotencyTx(
			ctx, tx, existing.Owner, existing.ProjectID, eventKey,
		)
		if eventErr != nil || !found {
			if eventErr == nil {
				eventErr = errActionRuntimeConflict
			}
			return WorkReport{}, DecisionInboxEvent{}, false, eventErr
		}
		if err := tx.Commit(); err != nil {
			return WorkReport{}, DecisionInboxEvent{}, false, err
		}
		return existing, event, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	if order.ProjectID != report.ProjectID || order.SessionID != report.SessionID ||
		order.Attempt != report.Attempt || order.ResultSchema != report.Schema ||
		order.Revision != expectedWorkOrderRevision {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
	default:
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	current, err := scanWorkReport(tx.QueryRowContext(ctx,
		`SELECT `+workReportCols+`
		   FROM action_work_reports
		  WHERE work_order_id=? AND attempt=?
		  ORDER BY revision DESC LIMIT 1 FOR UPDATE`,
		report.WorkOrderID, report.Attempt,
	))
	var currentRevision uint64
	if err == nil {
		currentRevision = current.Revision
	} else if !errors.Is(err, sql.ErrNoRows) {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	if currentRevision != expectedReportRevision {
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	now := time.Now().UTC()
	report.Revision = currentRevision + 1
	report.CreatedAt = now
	report.UpdatedAt = now
	changesJSON, evidenceJSON, decisionsJSON, followUpsJSON, err := encodeWorkReportJSON(report)
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO action_work_reports
		   (owner, project_id, work_order_id, attempt, session_id, schema_name,
		    completion_state, summary, result_json, changes_json, evidence_refs_json,
		    decision_requests_json, follow_ups_json, idempotency_key, revision,
		    created_at, updated_at, summary_total_runes, review_decision, summary_full)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		report.Owner, report.ProjectID, report.WorkOrderID, report.Attempt, report.SessionID,
		report.Schema, report.CompletionState, report.Summary, nullableWorkReportResult(report.Result), changesJSON, evidenceJSON,
		decisionsJSON, followUpsJSON, report.IdempotencyKey, report.Revision,
		report.CreatedAt, report.UpdatedAt, report.SummaryTotalRunes, report.ReviewDecision,
		nullableActionString(report.SummaryFull),
	); err != nil {
		if actionRuntimeDuplicate(err) {
			return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE work_orders
		    SET state=?, revision=revision+1, updated_at=?
		  WHERE id=? AND owner=? AND revision=?`,
		WorkOrderReported, now, order.ID, order.Owner, order.Revision,
	)
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	if affected, rowsErr := result.RowsAffected(); rowsErr != nil || affected != 1 {
		if rowsErr != nil {
			return WorkReport{}, DecisionInboxEvent{}, false, rowsErr
		}
		return WorkReport{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	reported := order
	reported.State = WorkOrderReported
	if err := syncBoundPlanNodeTx(ctx, tx, reported, now); err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	eventKey := "report:" + report.WorkOrderID + ":" + uint32String(report.Attempt) +
		":" + uint64String(report.Revision)
	event, err := insertInboxEventTx(ctx, tx, newInboxEvent(
		report.Owner, report.ProjectID, report.WorkOrderID, report.Attempt,
		InboxWorkReportSubmitted,
		DecisionInboxPayload{
			ReportRevision: report.Revision, CompletionState: report.CompletionState,
			Summary: report.Summary, DecisionRequests: report.DecisionRequests,
		},
		eventKey, now,
	))
	if err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkReport{}, DecisionInboxEvent{}, false, err
	}
	return report, event, true, nil
}

func (r *mysqlActionRuntimeRepo) GetLatestWorkReport(
	ctx context.Context,
	owner, workOrderID string,
	attempt uint32,
) (WorkReport, bool, error) {
	report, err := scanWorkReport(r.pg.db.QueryRowContext(ctx,
		`SELECT `+workReportCols+`
		   FROM action_work_reports
		  WHERE owner=? AND work_order_id=? AND attempt=?
		  ORDER BY revision DESC LIMIT 1`,
		owner, workOrderID, attempt,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkReport{}, false, nil
	}
	if err != nil {
		return WorkReport{}, false, err
	}
	return report, true, nil
}

func normalizeWorkReportDecision(decision *WorkReportDecision) bool {
	decision.Owner = strings.TrimSpace(decision.Owner)
	decision.ProjectID = strings.TrimSpace(decision.ProjectID)
	decision.WorkOrderID = strings.TrimSpace(decision.WorkOrderID)
	decision.OrchestratorSessionID = strings.TrimSpace(decision.OrchestratorSessionID)
	decision.Decision = strings.TrimSpace(decision.Decision)
	decision.Reason = strings.TrimSpace(decision.Reason)
	decision.IdempotencyKey = strings.TrimSpace(decision.IdempotencyKey)
	return ids.ValidOpaqueID(decision.Owner, 191) &&
		ids.ValidOpaqueID(decision.ProjectID, 64) &&
		ids.ValidOpaqueID(decision.WorkOrderID, 64) &&
		validWorkReportDecisionSession(*decision) &&
		validActionText(
			decision.Reason, 2048,
			decision.Decision == WorkReportDecisionRequestChanges,
		) &&
		ids.ValidOpaqueID(decision.IdempotencyKey, maxInboxCallerIdempotencyRunes) &&
		decision.ReportRevision > 0 && decision.ExpectedWorkOrderRevision > 0 &&
		!decision.Now.IsZero() &&
		(decision.Decision == WorkReportDecisionAccept ||
			decision.Decision == WorkReportDecisionRequestChanges)
}

func (r *mysqlActionRuntimeRepo) DecideWorkReport(
	ctx context.Context,
	decision WorkReportDecision,
) (WorkOrder, DecisionInboxEvent, bool, error) {
	if !normalizeWorkReportDecision(&decision) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	project, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		decision.ProjectID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project.Owner != decision.Owner) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		decision.WorkOrderID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != decision.Owner) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	eventKey := actionReportDecisionEventKey(decision.IdempotencyKey)
	existing, found, err := getInboxEventByIdempotencyTx(
		ctx, tx, decision.Owner, decision.ProjectID, eventKey,
	)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	wantType := InboxWorkReportAccepted
	if decision.Decision == WorkReportDecisionRequestChanges {
		wantType = InboxChangesRequested
	}
	if found {
		if existing.Type != wantType || existing.WorkOrderID != decision.WorkOrderID ||
			existing.Payload.ReportRevision != decision.ReportRevision ||
			existing.Payload.Reason != decision.Reason {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := tx.Commit(); err != nil {
			return WorkOrder{}, DecisionInboxEvent{}, false, err
		}
		return order, existing, false, nil
	}
	if order.ProjectID != decision.ProjectID ||
		project.OrchestratorSessionID != decision.OrchestratorSessionID ||
		order.State != WorkOrderReported ||
		order.Revision != decision.ExpectedWorkOrderRevision {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	report, err := scanWorkReport(tx.QueryRowContext(ctx,
		`SELECT `+workReportCols+`
		   FROM action_work_reports
		  WHERE owner=? AND work_order_id=? AND attempt=?
		  ORDER BY revision DESC LIMIT 1 FOR UPDATE`,
		decision.Owner, order.ID, order.Attempt,
	))
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	if report.Revision != decision.ReportRevision {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	order.State = WorkOrderAccepted
	if decision.Decision == WorkReportDecisionRequestChanges {
		order.State = WorkOrderChangesRequested
	}
	order.Revision++
	order.UpdatedAt = decision.Now.UTC()
	result, err := tx.ExecContext(ctx,
		`UPDATE work_orders SET state=?, revision=?, updated_at=?
		  WHERE id=? AND owner=? AND revision=? AND state=?`,
		order.State, order.Revision, order.UpdatedAt, order.ID, order.Owner,
		decision.ExpectedWorkOrderRevision, WorkOrderReported,
	)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	if affected, rowsErr := result.RowsAffected(); rowsErr != nil || affected != 1 {
		if rowsErr != nil {
			return WorkOrder{}, DecisionInboxEvent{}, false, rowsErr
		}
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	if err := syncBoundPlanNodeTx(ctx, tx, order, order.UpdatedAt); err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	ackedAt := decision.Now.UTC()
	event := newInboxEvent(
		decision.Owner, decision.ProjectID, decision.WorkOrderID, order.Attempt,
		wantType,
		DecisionInboxPayload{ReportRevision: decision.ReportRevision, Reason: decision.Reason},
		eventKey, decision.Now,
	)
	event.AckedAt = &ackedAt
	event.AckedBySessionID = decision.OrchestratorSessionID
	event, err = insertInboxEventTx(ctx, tx, event)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	return order, event, true, nil
}

func (r *mysqlActionRuntimeRepo) RequestDecision(
	ctx context.Context,
	request ActionDecisionRequest,
) (ActionProject, DecisionInboxEvent, bool, error) {
	// 问话要么给文本选项（领队/执行体自己写的），
	// 要么给选项码（云鸢自己发的问，句子在界面那边）。两个都没有才是真的没给出路。
	if request.Options == nil && request.OptionCodes == nil {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	request.Options = append([]string(nil), request.Options...)
	request.OptionCodes = append([]string(nil), request.OptionCodes...)
	if !normalizeDecisionRequest(&request) || !validDecisionRequest(request) {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	project, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		request.ProjectID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project.Owner != request.Owner) {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	eventKey := actionDecisionRequestEventKey(request.IdempotencyKey)
	event := newInboxEvent(
		request.Owner, request.ProjectID, request.WorkOrderID, request.Attempt,
		InboxDecisionRequested,
		DecisionInboxPayload{
			Question: request.Question, Options: request.Options, AnswerKind: request.AnswerKind,
			QuestionCode: request.QuestionCode, QuestionParams: request.QuestionParams,
			OptionCodes: request.OptionCodes, ReviewReqID: request.ReviewReqID,
			ExpiresAt: request.ExpiresAt,
		},
		eventKey, request.Now,
	)
	existing, found, err := getInboxEventByIdempotencyTx(
		ctx, tx, request.Owner, request.ProjectID, eventKey,
	)
	if err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	if found {
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt ||
			!reflect.DeepEqual(existing.Payload, event.Payload) {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := tx.Commit(); err != nil {
			return ActionProject{}, DecisionInboxEvent{}, false, err
		}
		return project, existing, false, nil
	}
	// 等名额时也可能需要问人：这道门认全部活跃状态，只拒暂停与终态。
	if !actionProjectDispatchable(project.State) && project.State != ActionProjectWaitingDecision {
		return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	if request.WorkOrderID == "" {
		if project.OrchestratorSessionID != request.SessionID || request.Attempt != 0 {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
	} else {
		order, orderErr := scanWorkOrder(tx.QueryRowContext(ctx,
			`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
			request.WorkOrderID,
		))
		if errors.Is(orderErr, sql.ErrNoRows) {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
		}
		if orderErr != nil {
			return ActionProject{}, DecisionInboxEvent{}, false, orderErr
		}
		if order.Owner != request.Owner || order.ProjectID != request.ProjectID ||
			order.SessionID != request.SessionID || order.Attempt != request.Attempt {
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		switch order.State {
		case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
		default:
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
		}
	}
	if actionDecisionTakesOverProject(project) {
		// 迁出状态要按**读到的那一个**写进 WHERE：在跑是 running，永远等不到的那种等待
		// 是 waiting_resource。写死 running 会让后一种每次都判冲突，
		// 于是问发出去了、状态却没跟着改——正是本版要修的那个死锁。
		fromState := project.State
		project.State = ActionProjectWaitingDecision
		project.Revision++
		project.UpdatedAt = request.Now.UTC()
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE action_projects SET state=?, revision=?, updated_at=?
			  WHERE id=? AND owner=? AND revision=? AND state=?`,
			project.State, project.Revision, project.UpdatedAt, project.ID, project.Owner,
			project.Revision-1, fromState,
		)
		if updateErr != nil {
			return ActionProject{}, DecisionInboxEvent{}, false, updateErr
		}
		if affected, rowsErr := result.RowsAffected(); rowsErr != nil || affected != 1 {
			if rowsErr != nil {
				return ActionProject{}, DecisionInboxEvent{}, false, rowsErr
			}
			return ActionProject{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
	}
	event, err = insertInboxEventTx(ctx, tx, event)
	if err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return ActionProject{}, DecisionInboxEvent{}, false, err
	}
	return project, event, true, nil
}

func (r *mysqlActionRuntimeRepo) MarkWorkOrderNeedsReview(
	ctx context.Context,
	mark WorkOrderReviewMark,
) (WorkOrder, DecisionInboxEvent, bool, error) {
	normalizeWorkOrderReviewMark(&mark)
	if !validWorkOrderReviewMark(mark) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	project, err := scanActionProject(tx.QueryRowContext(ctx,
		`SELECT `+actionProjectCols+` FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`,
		mark.ProjectID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && project.Owner != mark.Owner) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		mark.WorkOrderID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != mark.Owner) {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	eventKey := actionNeedsReviewEventKey(mark.IdempotencyKey)
	event := newInboxEvent(
		mark.Owner, mark.ProjectID, mark.WorkOrderID, mark.Attempt,
		InboxWorkerNeedsReview, DecisionInboxPayload{Reason: mark.Reason},
		eventKey, mark.Now,
	)
	existing, found, err := getInboxEventByIdempotencyTx(
		ctx, tx, mark.Owner, mark.ProjectID, eventKey,
	)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	if found {
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt ||
			!reflect.DeepEqual(existing.Payload, event.Payload) {
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := tx.Commit(); err != nil {
			return WorkOrder{}, DecisionInboxEvent{}, false, err
		}
		return order, existing, false, nil
	}
	if order.ProjectID != mark.ProjectID || order.Attempt != mark.Attempt ||
		order.SessionID != mark.SessionID {
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	switch order.State {
	case WorkOrderRunning, WorkOrderReported, WorkOrderChangesRequested:
		previousRevision, previousState := order.Revision, order.State
		order.State = WorkOrderNeedsReview
		order.Revision++
		order.UpdatedAt = mark.Now.UTC()
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE work_orders SET state=?, revision=?, updated_at=?
			  WHERE id=? AND owner=? AND revision=? AND state=?`,
			order.State, order.Revision, order.UpdatedAt, order.ID, order.Owner,
			previousRevision, previousState,
		)
		if updateErr != nil {
			return WorkOrder{}, DecisionInboxEvent{}, false, updateErr
		}
		if affected, rowsErr := result.RowsAffected(); rowsErr != nil || affected != 1 {
			if rowsErr != nil {
				return WorkOrder{}, DecisionInboxEvent{}, false, rowsErr
			}
			return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := syncBoundPlanNodeTx(ctx, tx, order, order.UpdatedAt); err != nil {
			return WorkOrder{}, DecisionInboxEvent{}, false, err
		}
	case WorkOrderNeedsReview:
	default:
		return WorkOrder{}, DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	event, err = insertInboxEventTx(ctx, tx, event)
	if err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkOrder{}, DecisionInboxEvent{}, false, err
	}
	return order, event, true, nil
}

func (r *mysqlActionRuntimeRepo) AppendWorkerSignal(
	ctx context.Context,
	signal WorkerSignal,
) (DecisionInboxEvent, bool, error) {
	normalizeWorkerSignal(&signal)
	if !validWorkerSignal(signal) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	order, err := scanWorkOrder(tx.QueryRowContext(ctx,
		`SELECT `+workOrderCols+` FROM work_orders WHERE id=? FOR UPDATE`,
		signal.WorkOrderID,
	))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && order.Owner != signal.Owner) {
		return DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	if order.ProjectID != signal.ProjectID || order.Attempt != signal.Attempt ||
		order.SessionID != signal.SessionID {
		return DecisionInboxEvent{}, false, errActionRuntimeConflict
	}
	if !workerSignalWorthReporting(order.State) {
		return DecisionInboxEvent{}, false, nil
	}
	eventKey := actionWorkerSignalEventKey(signal.Type, signal.IdempotencyKey)
	event := newInboxEvent(
		signal.Owner, signal.ProjectID, signal.WorkOrderID, signal.Attempt,
		signal.Type, DecisionInboxPayload{Reason: signal.Reason}, eventKey, signal.Now,
	)
	existing, found, err := getInboxEventByIdempotencyTx(
		ctx, tx, signal.Owner, signal.ProjectID, eventKey,
	)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	if found {
		if existing.ID != event.ID || existing.WorkOrderID != event.WorkOrderID ||
			existing.Attempt != event.Attempt || existing.Type != event.Type ||
			!reflect.DeepEqual(existing.Payload, event.Payload) {
			return DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := tx.Commit(); err != nil {
			return DecisionInboxEvent{}, false, err
		}
		return existing, false, nil
	}
	event, err = insertInboxEventTx(ctx, tx, event)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return DecisionInboxEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlActionRuntimeRepo) AppendUserMessage(
	ctx context.Context,
	message ActionUserMessage,
) (DecisionInboxEvent, bool, error) {
	normalizeActionUserMessage(&message)
	if !validActionUserMessage(message) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// 行锁读状态：收话与否的判据必须与「这一刻它是什么状态」在同一个事务里，
	// 否则一次并发的继续/取消就能让一句本该被拒的话落进来。
	var owner, state, mode string
	if err := tx.QueryRowContext(ctx,
		`SELECT owner, state, COALESCE(delegate_mode, '') FROM action_projects WHERE id=? AND storage_deleting=0 FOR UPDATE`, message.ProjectID,
	).Scan(&owner, &state, &mode); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DecisionInboxEvent{}, false, errActionRuntimeNotFound
		}
		return DecisionInboxEvent{}, false, err
	}
	if owner != message.Owner {
		return DecisionInboxEvent{}, false, errActionRuntimeNotFound
	}
	if !actionProjectHasMessageLead(ActionProject{DelegateMode: mode}) {
		return DecisionInboxEvent{}, false, errActionRuntimeNoLead
	}
	if !actionUserMessageAcceptable(state) {
		return DecisionInboxEvent{}, false, errActionRuntimeInvalid
	}
	eventKey := actionUserMessageEventKey(
		message.Owner, message.ProjectID, message.Text, message.Now,
	)
	event := newInboxEvent(
		message.Owner, message.ProjectID, "", 0,
		InboxUserMessage, DecisionInboxPayload{Text: message.Text}, eventKey, message.Now,
	)
	existing, found, err := getInboxEventByIdempotencyTx(
		ctx, tx, message.Owner, message.ProjectID, eventKey,
	)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	if found {
		if existing.ID != event.ID || existing.Type != event.Type ||
			!reflect.DeepEqual(existing.Payload, event.Payload) {
			return DecisionInboxEvent{}, false, errActionRuntimeConflict
		}
		if err := tx.Commit(); err != nil {
			return DecisionInboxEvent{}, false, err
		}
		return existing, false, nil
	}
	event, err = insertInboxEventTx(ctx, tx, event)
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return DecisionInboxEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlActionRuntimeRepo) CountPendingActionDecisions(
	ctx context.Context,
	owner string,
	limit int,
) ([]PendingActionDecisionCount, error) {
	if !ids.ValidOpaqueID(owner, 191) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	// 一次查询回全部计数。逐项目各查一遍收件箱在一个账号有上百场行动时会把导航红点
	// 变成上百次往返——那条路本身就是这一版要拆掉的东西。
	//
	// 提问所属工单已经进终态时不计入：那条问题已经没有意义，不该继续挡着红点。
	// 🔴 状态过滤必须**下推进 SQL**，不能拿回来再筛。
	//
	// 已结束的行动名下那些没人答过的提问会永久留在收件箱里；把它们也查出来再在内存里丢掉，
	// LIMIT 就先被它们占满了——一个用了很久的账号，真正在等人的那场行动会被挤出窗口，
	// 红点反而是灭的。那正是这一版要修的「红点说了假话」，方向还反了过来。
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT p.id, p.state, COUNT(*)
		   FROM action_decision_inbox i
		   JOIN action_projects p ON p.id=i.project_id AND p.owner=i.owner
		   LEFT JOIN work_orders w ON w.id=i.work_order_id
		  WHERE i.owner=? AND i.event_type=? AND i.acked_at IS NULL
		    AND p.state NOT IN (?,?,?,?)
		    AND (i.work_order_id IS NULL OR w.state IS NULL OR w.state NOT IN (?,?,?))
		  GROUP BY p.id, p.state
		  ORDER BY p.id
		  LIMIT ?`,
		owner, InboxDecisionRequested,
		ActionProjectCompleted, ActionProjectFailed, ActionProjectCancelled, ActionProjectPaused,
		WorkOrderAccepted, WorkOrderFailed, WorkOrderCancelled,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]PendingActionDecisionCount, 0)
	for rows.Next() {
		var row PendingActionDecisionCount
		if err := rows.Scan(&row.ProjectID, &row.State, &row.Pending); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListDecisionInbox(
	ctx context.Context,
	owner, projectID string,
	afterSeq uint64,
	includeAcked bool,
	limit int,
) ([]DecisionInboxEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	query := `SELECT ` + decisionInboxCols + `
		FROM action_decision_inbox
		WHERE owner=? AND project_id=? AND seq>?`
	if !includeAcked {
		query += ` AND acked_at IS NULL`
	}
	query += ` ORDER BY seq LIMIT ?`
	rows, err := r.pg.db.QueryContext(ctx, query, owner, projectID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DecisionInboxEvent, 0)
	for rows.Next() {
		event, scanErr := scanDecisionInboxEvent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) ListDecisionInboxByType(
	ctx context.Context,
	owner, projectID, eventType string,
	includeAcked bool,
	limit int,
) ([]DecisionInboxEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	query := `SELECT ` + decisionInboxCols + `
		FROM action_decision_inbox
		WHERE owner=? AND project_id=? AND event_type=?`
	if !includeAcked {
		query += ` AND acked_at IS NULL`
	}
	query += ` ORDER BY seq LIMIT ?`
	rows, err := r.pg.db.QueryContext(ctx, query, owner, projectID, eventType, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DecisionInboxEvent, 0)
	for rows.Next() {
		event, scanErr := scanDecisionInboxEvent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) GetDecisionInboxEvent(
	ctx context.Context,
	owner, projectID string,
	seq uint64,
) (DecisionInboxEvent, bool, error) {
	event, err := scanDecisionInboxEvent(r.pg.db.QueryRowContext(ctx,
		`SELECT `+decisionInboxCols+`
		   FROM action_decision_inbox
		  WHERE seq=? AND owner=? AND project_id=?`,
		seq, owner, projectID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return DecisionInboxEvent{}, false, nil
	}
	if err != nil {
		return DecisionInboxEvent{}, false, err
	}
	return event, true, nil
}

func (r *mysqlActionRuntimeRepo) LatestDecisionInboxSeq(
	ctx context.Context,
	owner, projectID string,
) (uint64, error) {
	var latest sql.NullInt64
	if err := r.pg.db.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM action_decision_inbox WHERE owner=? AND project_id=?`,
		owner, projectID,
	).Scan(&latest); err != nil {
		return 0, err
	}
	if !latest.Valid || latest.Int64 <= 0 {
		return 0, nil
	}
	return uint64(latest.Int64), nil
}

func (r *mysqlActionRuntimeRepo) AckDecisionInbox(
	ctx context.Context,
	owner, projectID, sessionID string,
	seqs []uint64,
	answer string,
	now time.Time,
) (int, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		!ids.ValidOpaqueID(sessionID, 64) || len(seqs) == 0 || len(seqs) > maxInboxAckBatch ||
		now.IsZero() {
		return 0, errActionRuntimeInvalid
	}
	seen := make(map[uint64]struct{}, len(seqs))
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	acked := 0
	for _, seq := range seqs {
		if seq == 0 {
			return 0, errActionRuntimeInvalid
		}
		if _, duplicate := seen[seq]; duplicate {
			return 0, errActionRuntimeInvalid
		}
		seen[seq] = struct{}{}
		event, scanErr := scanDecisionInboxEvent(tx.QueryRowContext(ctx,
			`SELECT `+decisionInboxCols+`
			   FROM action_decision_inbox
			  WHERE seq=? FOR UPDATE`,
			seq,
		))
		if errors.Is(scanErr, sql.ErrNoRows) ||
			(scanErr == nil && (event.Owner != owner || event.ProjectID != projectID)) {
			return 0, errActionRuntimeNotFound
		}
		if scanErr != nil {
			return 0, scanErr
		}
		if event.AckedAt != nil {
			continue
		}
		// 答复原文与 ack 同一条 UPDATE 落下去：两次写会留下「答了但没记住」的窗口。
		payloadJSON, payloadErr := encodeActionJSON(event.Payload)
		if answer != "" {
			event.Payload.Answer = answer
			payloadJSON, payloadErr = encodeActionJSON(event.Payload)
		}
		if payloadErr != nil {
			return 0, payloadErr
		}
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE action_decision_inbox
			    SET acked_at=?, acked_by_session_id=?, payload_json=?
			  WHERE seq=? AND owner=? AND project_id=? AND acked_at IS NULL`,
			now.UTC(), sessionID, payloadJSON, seq, owner, projectID,
		)
		if updateErr != nil {
			return 0, updateErr
		}
		affected, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return 0, rowsErr
		}
		acked += int(affected)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return acked, nil
}

func (r *mysqlActionRuntimeRepo) SupersedeDecisionInbox(
	ctx context.Context,
	owner, projectID string,
	questionCodes []string,
	now time.Time,
) ([]string, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		len(questionCodes) == 0 || now.IsZero() {
		return nil, errActionRuntimeInvalid
	}
	for _, code := range questionCodes {
		if code == "" {
			return nil, errActionRuntimeInvalid
		}
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// 未 ack 的那些先取出来：payload 要逐条改（打 Superseded），不能一条 UPDATE 扫完。
	// 数量天然很小——同一轮等待只问一次，一场行动手上不会攒着几十条没答的问。
	rows, queryErr := tx.QueryContext(ctx,
		`SELECT `+decisionInboxCols+`
		   FROM action_decision_inbox
		  WHERE owner=? AND project_id=? AND event_type=? AND acked_at IS NULL
		  ORDER BY seq
		  FOR UPDATE`,
		owner, projectID, InboxDecisionRequested,
	)
	if queryErr != nil {
		return nil, queryErr
	}
	wanted := make(map[string]struct{}, len(questionCodes))
	for _, code := range questionCodes {
		wanted[code] = struct{}{}
	}
	var pending []DecisionInboxEvent
	for rows.Next() {
		event, scanErr := scanDecisionInboxEvent(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if _, hit := wanted[event.Payload.QuestionCode]; !hit {
			continue
		}
		pending = append(pending, event)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return nil, rowsErr
	}
	if closeErr := rows.Close(); closeErr != nil {
		return nil, closeErr
	}
	superseded := []string{}
	for _, event := range pending {
		event.Payload.Superseded = true
		payloadJSON, payloadErr := encodeActionJSON(event.Payload)
		if payloadErr != nil {
			return nil, payloadErr
		}
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE action_decision_inbox
			    SET acked_at=?, payload_json=?
			  WHERE seq=? AND owner=? AND project_id=? AND acked_at IS NULL`,
			now.UTC(), payloadJSON, event.Seq, owner, projectID,
		)
		if updateErr != nil {
			return nil, updateErr
		}
		affected, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if affected == 1 {
			superseded = append(superseded, event.ID)
		}
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return nil, commitErr
	}
	return superseded, nil
}

func (r *mysqlActionRuntimeRepo) VoidDecisionInboxEvents(
	ctx context.Context,
	owner, projectID string,
	seqs []uint64,
	reason string,
	now time.Time,
) (int, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) ||
		len(seqs) == 0 || len(seqs) > maxInboxAckBatch || strings.TrimSpace(reason) == "" || now.IsZero() {
		return 0, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	voided := 0
	for _, seq := range seqs {
		event, scanErr := scanDecisionInboxEvent(tx.QueryRowContext(ctx,
			`SELECT `+decisionInboxCols+`
			   FROM action_decision_inbox
			  WHERE seq=? FOR UPDATE`,
			seq,
		))
		if errors.Is(scanErr, sql.ErrNoRows) ||
			(scanErr == nil && (event.Owner != owner || event.ProjectID != projectID)) {
			return 0, errActionRuntimeNotFound
		}
		if scanErr != nil {
			return 0, scanErr
		}
		if event.AckedAt != nil || event.Type != InboxDecisionRequested {
			continue
		}
		event.Payload.Superseded = true
		event.Payload.Reason = reason
		payloadJSON, payloadErr := encodeActionJSON(event.Payload)
		if payloadErr != nil {
			return 0, payloadErr
		}
		result, updateErr := tx.ExecContext(ctx,
			`UPDATE action_decision_inbox
			    SET acked_at=?, acked_by_session_id=?, payload_json=?
			  WHERE seq=? AND owner=? AND project_id=? AND acked_at IS NULL`,
			now.UTC(), actionDecisionVoidedBySystem, payloadJSON, seq, owner, projectID,
		)
		if updateErr != nil {
			return 0, updateErr
		}
		affected, rowsErr := result.RowsAffected()
		if rowsErr != nil {
			return 0, rowsErr
		}
		voided += int(affected)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return voided, nil
}

func (r *mysqlActionRuntimeRepo) ListDecisionInboxClaims(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]DecisionInboxEvent, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) {
		return nil, errActionRuntimeInvalid
	}
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	// 走 idx_action_inbox_unacked (owner, project_id, acked_at, seq)：只扫这个行动里已结清的那一段。
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+decisionInboxCols+`
		   FROM action_decision_inbox
		  WHERE owner=? AND project_id=? AND event_type=? AND acked_at IS NOT NULL
		    AND acked_by_session_id LIKE ?
		  ORDER BY seq LIMIT ?`,
		owner, projectID, InboxDecisionRequested, actionDecisionClaimPrefix+"%", limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DecisionInboxEvent, 0)
	for rows.Next() {
		event, scanErr := scanDecisionInboxEvent(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		if actionDecisionClaimInFlight(event) {
			out = append(out, event)
		}
	}
	return out, rows.Err()
}

func (r *mysqlActionRuntimeRepo) FinishDecisionInboxClaim(
	ctx context.Context,
	owner, projectID string,
	seq uint64,
	claim, settledBy string,
	release bool,
) (bool, error) {
	if !ids.ValidOpaqueID(owner, 191) || !ids.ValidOpaqueID(projectID, 64) || seq == 0 ||
		!actionDecisionClaimToken(claim) || (!release && !ids.ValidOpaqueID(settledBy, 64)) {
		return false, errActionRuntimeInvalid
	}
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	event, scanErr := scanDecisionInboxEvent(tx.QueryRowContext(ctx,
		`SELECT `+decisionInboxCols+`
		   FROM action_decision_inbox
		  WHERE seq=? FOR UPDATE`,
		seq,
	))
	if errors.Is(scanErr, sql.ErrNoRows) ||
		(scanErr == nil && (event.Owner != owner || event.ProjectID != projectID)) {
		return false, errActionRuntimeNotFound
	}
	if scanErr != nil {
		return false, scanErr
	}
	if event.AckedAt == nil || event.AckedBySessionID != claim {
		return false, nil
	}
	var result sql.Result
	if release {
		event.Payload.Answer = ""
		payloadJSON, payloadErr := encodeActionJSON(event.Payload)
		if payloadErr != nil {
			return false, payloadErr
		}
		result, err = tx.ExecContext(ctx,
			`UPDATE action_decision_inbox
			    SET acked_at=NULL, acked_by_session_id='', payload_json=?
			  WHERE seq=? AND owner=? AND project_id=? AND acked_by_session_id=?`,
			payloadJSON, seq, owner, projectID, claim,
		)
	} else {
		result, err = tx.ExecContext(ctx,
			`UPDATE action_decision_inbox
			    SET acked_by_session_id=?
			  WHERE seq=? AND owner=? AND project_id=? AND acked_by_session_id=?`,
			settledBy, seq, owner, projectID, claim,
		)
	}
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return affected == 1, nil
}

// LatestWorkReports fetches only the latest revision for each displayed attempt.
func (r *mysqlActionRuntimeRepo) LatestWorkReports(ctx context.Context, owner string, orders []WorkOrder) (map[string]WorkReport, error) {
	out := map[string]WorkReport{}
	for start := 0; start < len(orders); start += 256 {
		end := min(start+256, len(orders))
		pairs := []string{}
		args := []any{owner}
		for _, o := range orders[start:end] {
			if o.Attempt > 0 {
				pairs = append(pairs, "(?,?)")
				args = append(args, o.ID, o.Attempt)
			}
		}
		if len(pairs) == 0 {
			continue
		}
		rows, err := r.pg.db.QueryContext(ctx, `SELECT `+qualifyActionColumns(workReportCols, "r")+` FROM action_work_reports r JOIN (SELECT work_order_id,attempt,MAX(revision) revision FROM action_work_reports WHERE owner=? AND (work_order_id,attempt) IN (`+strings.Join(pairs, ",")+`) GROUP BY work_order_id,attempt) latest ON r.work_order_id=latest.work_order_id AND r.attempt=latest.attempt AND r.revision=latest.revision WHERE r.owner=?`, append(args, owner)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			report, err := scanWorkReport(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[report.WorkOrderID] = report
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
