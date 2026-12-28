package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

// upgrade_resume.go —— 升级前记名单、升级后按名单恢复（C16 改为关停名单）。
//
// 名单本身在 upgrade_shutdown.go：决定执行升级时把要恢复的会话逐条写进会话行。
// 这里只保留与「这次更新结果」相关的持久记录（machine_update_runs）和逐行结果的判据。

// afterUpdateOf 是「更新后这条对话怎么样」的唯一判据：更新预览、立即更新回执、定时更新记录、更新后的汇总都用它，
// 汇总数由逐行结果现算，使用与关停名单相同的判据。
func (a *App) afterUpdateOf(s Session) (after, reason string) {
	kind, reason := a.shutdownKindOf(s)
	if kind != "" {
		return "auto_resume", ""
	}
	if reason == "" {
		reason = upgradeCannotContinue
	}
	return "not_resumed", reason
}

// updateRunSessionRows 给这台电脑上在跑的每个对话按 afterUpdateOf 记一行，并返回「更新后可继续」的对话编号。
func (a *App) updateRunSessionRows(machineID string) (rows []machineUpdateRunSession, continuable []string) {
	rows, continuable = []machineUpdateRunSession{}, []string{}
	for _, id := range a.sessions.RunningByMachine(machineID) {
		row := machineUpdateRunSession{SessionID: id, AfterUpdate: "not_resumed", NotResumedReason: upgradeCannotContinue}
		if sess, ok := a.sessions.Get(id); ok {
			row.AfterUpdate, row.NotResumedReason = a.afterUpdateOf(sess)
		}
		if row.AfterUpdate == "auto_resume" {
			continuable = append(continuable, id)
		}
		rows = append(rows, row)
	}
	sort.Strings(continuable)
	return rows, continuable
}

// machineUpdateRunRepository allows tests to inject a deterministic store; no
// in-memory repository is installed by the production constructor.
type machineUpdateRunRepository interface {
	Save(machineUpdateRunRecord) error
	LoadByToken(string, string) (machineUpdateRunRecord, bool, error)
	Load(string, string, string) (machineUpdateRunRecord, bool, error)
	MarkUnknown(string, string, json.RawMessage) error
}

func (a *App) hasMachineUpdatePersistence() bool {
	return a.upgradeWaiting.db != nil || a.updateRunRepo != nil
}

// machineUpdateRunRecord is durable evidence for one user-confirmed attempt.
// A dispatched row is written before the network send and is never used to
// automatically re-send after a relay restart.
type machineUpdateRunRecord struct {
	RunID            string                    `json:"runId"`
	MachineID        string                    `json:"-"`
	AccountID        string                    `json:"-"`
	ConfirmationHash string                    `json:"-"`
	CredentialID     string                    `json:"-"`
	Receipt          json.RawMessage           `json:"-"`
	Target           string                    `json:"target"`
	Mode             string                    `json:"mode"`
	StartedAt        time.Time                 `json:"startedAt"`
	DispatchedAt     time.Time                 `json:"dispatchedAt,omitzero"`
	FinishedAt       time.Time                 `json:"finishedAt,omitzero"`
	Outcome          string                    `json:"outcome"`
	Reason           string                    `json:"reason,omitempty"`
	Sessions         []machineUpdateRunSession `json:"sessions"`
}

type machineUpdateRunSession struct {
	SessionID        string `json:"sessionId"`
	AfterUpdate      string `json:"afterUpdate"`
	NotResumedReason string `json:"notResumedReason,omitempty"`
	Result           string `json:"result,omitempty"`
	Reason           string `json:"reason,omitempty"`
}

func (a *App) saveMachineUpdateRun(ctx context.Context, run machineUpdateRunRecord) error {
	if !a.hasMachineUpdatePersistence() || run.RunID == "" || run.MachineID == "" || run.AccountID == "" || run.Target == "" || run.StartedAt.IsZero() || (run.Mode != "now" && run.Mode != "when_idle") {
		return fmt.Errorf("invalid update run or database unavailable")
	}
	if run.Outcome != "scheduled" && run.Outcome != "dispatched" {
		return fmt.Errorf("invalid initial update outcome")
	}
	if a.upgradeWaiting.db == nil {
		return a.updateRunRepo.Save(run)
	}
	return insertMachineUpdateRun(ctx, a.upgradeWaiting.db, run)
}

type machineUpdateRunWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertMachineUpdateRun(ctx context.Context, writer machineUpdateRunWriter, run machineUpdateRunRecord) error {
	rows := run.Sessions
	if rows == nil {
		rows = []machineUpdateRunSession{}
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	var token, dispatched, receipt any
	if len(run.Receipt) != 0 {
		receipt = string(run.Receipt)
	}
	if run.ConfirmationHash != "" {
		token = run.ConfirmationHash
	}
	if !run.DispatchedAt.IsZero() {
		dispatched = run.DispatchedAt.UTC()
	}
	var finished any
	if !run.FinishedAt.IsZero() {
		finished = run.FinishedAt.UTC()
	}
	_, err = writer.ExecContext(ctx, `INSERT INTO machine_update_runs (run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,dispatched_at,finished_at,outcome,reason,sessions_json) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, run.RunID, run.MachineID, run.AccountID, token, run.CredentialID, receipt, run.Target, run.Mode, run.StartedAt.UTC(), dispatched, finished, run.Outcome, run.Reason, string(data))
	return err
}

func (a *App) loadMachineUpdateRunByToken(ctx context.Context, account, hash string) (machineUpdateRunRecord, bool, error) {
	var run machineUpdateRunRecord
	if a.upgradeWaiting.db == nil {
		if a.updateRunRepo == nil {
			return run, false, fmt.Errorf("update database unavailable")
		}
		return a.updateRunRepo.LoadByToken(account, hash)
	}
	var token sql.NullString
	var dispatched, finished sql.NullTime
	var data, receipt []byte
	err := a.upgradeWaiting.db.QueryRowContext(ctx, `SELECT run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,dispatched_at,finished_at,outcome,reason,sessions_json FROM machine_update_runs WHERE account_id=? AND confirmation_hash=?`, account, hash).Scan(&run.RunID, &run.MachineID, &run.AccountID, &token, &run.CredentialID, &receipt, &run.Target, &run.Mode, &run.StartedAt, &dispatched, &finished, &run.Outcome, &run.Reason, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return run, false, nil
	}
	if err != nil {
		return run, false, err
	}
	run.ConfirmationHash, run.DispatchedAt, run.FinishedAt = token.String, dispatched.Time, finished.Time
	run.Receipt = append(json.RawMessage(nil), receipt...)
	if err = json.Unmarshal(data, &run.Sessions); err != nil {
		return run, false, err
	}
	return run, true, nil
}

func (a *App) loadMachineUpdateRun(ctx context.Context, owner, machineID, runID string) (machineUpdateRunRecord, bool, error) {
	var run machineUpdateRunRecord
	if a.upgradeWaiting.db == nil {
		if a.updateRunRepo == nil {
			return run, false, fmt.Errorf("update database unavailable")
		}
		return a.updateRunRepo.Load(owner, machineID, runID)
	}
	query := `SELECT run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,dispatched_at,finished_at,outcome,reason,sessions_json FROM machine_update_runs WHERE account_id=? AND machine_id=? AND mode<>'cancel'`
	args := []any{owner, machineID}
	if runID != "" {
		query += ` AND run_id=?`
		args = append(args, runID)
	}
	query += ` ORDER BY started_at DESC LIMIT 1`
	var token sql.NullString
	var dispatched, finished sql.NullTime
	var data, receipt []byte
	err := a.upgradeWaiting.db.QueryRowContext(ctx, query, args...).Scan(&run.RunID, &run.MachineID, &run.AccountID, &token, &run.CredentialID, &receipt, &run.Target, &run.Mode, &run.StartedAt, &dispatched, &finished, &run.Outcome, &run.Reason, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return run, false, nil
	}
	if err != nil {
		return run, false, err
	}
	run.ConfirmationHash, run.DispatchedAt, run.FinishedAt = token.String, dispatched.Time, finished.Time
	run.Receipt = append(json.RawMessage(nil), receipt...)
	if err = json.Unmarshal(data, &run.Sessions); err != nil {
		return run, false, err
	}
	return run, true, nil
}

// reconcileMachineUpdateHello never retransmits a persisted attempt. The
// daemon's version and run-specific report are the only recovery evidence.
func (a *App) reconcileMachineUpdateHello(machineID string, hello wire.Hello) bool {
	if a.upgradeWaiting.db == nil {
		return true
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !owned || owner == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run, found, err := a.loadMachineUpdateRun(ctx, owner, machineID, "")
	if err != nil {
		return false
	}
	if !found {
		return true
	}
	if run.Outcome == "updated" {
		return true
	}
	if run.Outcome != "dispatched" {
		return false
	}
	outcome, reason := "", ""
	if release.IsAtTarget(release.Baseline(hello.Version), daemonBuildID(hello), run.Target) {
		outcome = "updated"
	} else if hello.UpgradeRunID == run.RunID && hello.UpgradeInProgress {
		return false
	} else if hello.UpgradeRunID == "" {
		outcome, reason = "unknown", "device_missing_run_id"
	} else {
		outcome, reason = "unknown", "device_not_installing_run"
	}
	now := time.Now().UTC()
	if outcome == "updated" {
		for i := range run.Sessions {
			if run.Sessions[i].AfterUpdate == "not_resumed" {
				run.Sessions[i].Result, run.Sessions[i].Reason = "not_resumed", run.Sessions[i].NotResumedReason
			}
		}
	}
	rows, err := json.Marshal(run.Sessions)
	if err != nil {
		return false
	}
	result, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome=?,reason=?,finished_at=?,sessions_json=? WHERE run_id=? AND account_id=? AND machine_id=? AND outcome='dispatched'`, outcome, reason, now, string(rows), run.RunID, owner, machineID)
	if err != nil {
		a.log.Warn("machine update reconciliation failed", zap.Error(err))
		return false
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false
	}
	return outcome == "updated"
}

func (a *App) sweepMachineUpdateRecovery(ctx context.Context, now time.Time) {
	if a.upgradeWaiting.db == nil {
		return
	}
	_, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='unknown',reason='reconnect_timeout',finished_at=? WHERE outcome='dispatched' AND dispatched_at<=? ORDER BY dispatched_at LIMIT 100`, now, now.Add(-a.updatePolicy.InstallTimeout))
	if err != nil {
		a.log.Warn("machine update timeout write failed", zap.Error(err))
	}
	for _, machine := range a.registry.List() {
		rec := a.upgradeWaiting.schedule(machine.ID)
		if rec.ScheduleRunID != "" {
			if now.Before(rec.ScheduledUntil) {
				a.wakeUpgrade(machine.ID)
			} else {
				a.expireScheduledUpgrade(ctx, machine, now)
			}
		}
	}
	a.retryUpgradeScheduleNotices(ctx)
}

func (a *App) settleScheduleTx(ctx context.Context, run machineUpdateRunRecord, outcome, reason string, now time.Time, sessions []machineUpdateRunSession) (bool, error) {
	tx, err := a.upgradeWaiting.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	claimed, err := writeScheduleSettlement(ctx, tx, run, outcome, reason, now, sessions)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	a.clearSettledSchedule(run.MachineID, run.RunID)
	return claimed, nil
}

func writeScheduleSettlement(ctx context.Context, tx *sql.Tx, run machineUpdateRunRecord, outcome, reason string, now time.Time, sessions []machineUpdateRunSession) (bool, error) {
	column := "finished_at"
	if outcome == "dispatched" {
		column = "dispatched_at"
	}
	var payload any
	if sessions != nil {
		data, err := json.Marshal(sessions)
		if err != nil {
			return false, err
		}
		payload = string(data)
	}
	result, err := tx.ExecContext(ctx, `UPDATE machine_update_runs SET outcome=?,reason=?,`+column+`=?,sessions_json=COALESCE(?,sessions_json) WHERE run_id=? AND account_id=? AND machine_id=? AND target=? AND outcome='scheduled'`,
		outcome, reason, now.UTC(), payload, run.RunID, run.AccountID, run.MachineID, run.Target)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET scheduled_by='',scheduled_until=NULL,schedule_run_id='',updated_at=? WHERE machine_id=? AND schedule_run_id=?`, now.UTC(), run.MachineID, run.RunID); err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

var errUpgradeScheduleSettled = errors.New("upgrade schedule already settled")

func (a *App) persistUpgradeAttempt(ctx context.Context, machineID string, attempt *upgradeAttempt) error {
	run := attempt.Schedule
	if attempt.Manual == nil {
		if run.RunID == "" {
			return nil
		}
		reason := "automatic"
		if attempt.Owner == "scheduled" {
			reason = "scheduled"
		}
		rows, _ := a.updateRunSessionRows(machineID)
		changed, err := a.settleScheduleTx(ctx, run, "dispatched", reason, attempt.ReservedAt, rows)
		if err != nil {
			return err
		}
		if !changed {
			return errUpgradeScheduleSettled
		}
		return nil
	}
	if run.RunID == "" {
		return a.saveMachineUpdateRun(ctx, *attempt.Manual)
	}
	tx, err := a.upgradeWaiting.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := writeScheduleSettlement(ctx, tx, run, "cancelled", "replaced_by_now", attempt.ReservedAt, nil); err != nil {
		return err
	}
	if err := insertMachineUpdateRun(ctx, tx, *attempt.Manual); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	a.clearSettledSchedule(machineID, run.RunID)
	return nil
}

func (a *App) cancelPreparedUpgradeRun(machineID string, attempt *upgradeAttempt, reason string) {
	if a.upgradeWaiting.db == nil || attempt.RunOwner == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
	defer cancel()
	if _, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='cancelled',reason=?,finished_at=? WHERE machine_id=? AND run_id=? AND outcome='dispatched'`,
		reason, a.sessions.now().UTC(), machineID, attempt.RunID); err != nil {
		a.log.Warn("prepared update run cancellation failed", zap.Error(err))
	}
}

const upgradeFinishReasonDeviceIdle = "device_not_installing_run"

// finishAbandonedUpgradeRun closes a recorded attempt's run when its computer
// came back on the old version without an install in progress. The relay does
// not know whether anything was applied, so the outcome is unknown rather than
// cancelled.
func (a *App) finishAbandonedUpgradeRun(machineID string, attempt *upgradeAttempt) {
	if attempt.RunOwner == "" {
		return
	}
	if a.upgradeWaiting.db == nil {
		if a.updateRunRepo != nil {
			if err := a.updateRunRepo.MarkUnknown(attempt.RunID, upgradeFinishReasonDeviceIdle, nil); err != nil {
				a.log.Warn("abandoned update run settlement failed", zap.String("machine", machineID), zap.Error(err))
			}
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
	defer cancel()
	if _, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='unknown',reason=?,finished_at=? WHERE machine_id=? AND run_id=? AND outcome='dispatched'`,
		upgradeFinishReasonDeviceIdle, a.sessions.now().UTC(), machineID, attempt.RunID); err != nil {
		a.log.Warn("abandoned update run settlement failed", zap.String("machine", machineID), zap.Error(err))
	}
}

// restoreClaimedSchedule undoes a claim whose attempt failed the final recheck: in one
// transaction the run returns to scheduled and the waiting row points at it again (CR F1).
// When the waiting row already holds another schedule the claimed run is cancelled instead.
func (a *App) restoreClaimedSchedule(machineID string, run machineUpdateRunRecord, reasons []wire.UpdateWaitReason) {
	u := &a.upgradeWaiting
	if u.db == nil {
		return
	}
	until := run.StartedAt.Add(a.updatePolicy.ScheduleWindow)
	ctx, cancel := context.WithTimeout(context.Background(), a.updatePolicy.Heartbeat)
	defer cancel()
	restored, err := func() (bool, error) {
		sessions := run.Sessions
		if sessions == nil {
			sessions = []machineUpdateRunSession{}
		}
		data, err := json.Marshal(sessions)
		if err != nil {
			return false, err
		}
		tx, err := u.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer func() { _ = tx.Rollback() }()
		now := a.sessions.now().UTC()
		result, err := tx.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='scheduled',reason='',dispatched_at=NULL,sessions_json=? WHERE run_id=? AND account_id=? AND machine_id=? AND outcome='dispatched'`,
			string(data), run.RunID, run.AccountID, machineID)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
		result, err = tx.ExecContext(ctx, `UPDATE machine_upgrade_waiting SET scheduled_by=?,scheduled_until=?,schedule_run_id=?,updated_at=? WHERE machine_id=? AND schedule_run_id=''`,
			run.AccountID, until.UTC(), run.RunID, now, machineID)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
		return true, tx.Commit()
	}()
	if err != nil || !restored {
		a.log.Warn("claimed update schedule could not be restored", zap.String("machine", machineID), zap.String("run", run.RunID), zap.Error(err))
		a.cancelPreparedUpgradeRun(machineID, &upgradeAttempt{RunID: run.RunID, RunOwner: run.AccountID}, "state_changed")
		return
	}
	u.mu.Lock()
	if u.rows == nil {
		u.rows = map[string]upgradeWaitRecord{}
	}
	rec := u.rows[machineID]
	if rec.ScheduleRunID == "" {
		rec.ScheduledBy, rec.ScheduledUntil, rec.ScheduleRunID, rec.ScheduleMode = run.AccountID, until, run.RunID, run.Mode
		u.rows[machineID] = rec
	}
	u.mu.Unlock()
	for i := range reasons {
		reasons[i].RunID, reasons[i].Target = run.RunID, run.Target
	}
	if len(reasons) != 0 {
		a.noteUpdateWait(machineID, "scheduled", reasons)
	}
}

func (a *App) clearSettledSchedule(machineID, runID string) {
	u := &a.upgradeWaiting
	u.mu.Lock()
	rec := u.rows[machineID]
	if rec.ScheduleRunID == runID {
		rec.ScheduledBy, rec.ScheduleRunID, rec.ScheduleMode, rec.ScheduledUntil = "", "", "", time.Time{}
		u.rows[machineID] = rec
	}
	u.mu.Unlock()
	a.noteUpdateWait(machineID, "scheduled", nil, func() bool {
		state := a.upgradeWaiting.reasons[machineID]
		if state == nil {
			return true
		}
		for _, reason := range state.current {
			if reason.Scope == "scheduled" && reason.RunID != runID {
				return false
			}
		}
		return true
	})
}

// observeMachineUpdateStatus attributes terminal failures only to a matching
// daemon-reported run. A replacement event is not proof of the target version.
func (a *App) observeMachineUpdateStatus(machineID string, status wire.DaemonUpgradeStatus) {
	if a.upgradeWaiting.db == nil || status.RunID == "" {
		return
	}
	outcome, reason := "failed", status.Event
	switch status.Event {
	case "expired":
		outcome, reason = "unknown", "frame_expired"
	case "lost":
		outcome, reason = "unknown", "lost"
	case "signature-invalid", "artifact-mismatch", "version-mismatch", "downgrade-request", "no-write-permission", "known-bad-version-skip":
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome=?,reason=?,finished_at=? WHERE run_id=? AND machine_id=? AND target=? AND outcome='dispatched'`, outcome, reason, time.Now().UTC(), status.RunID, machineID, status.TargetVersion)
	if err != nil {
		a.log.Warn("update status persistence failed", zap.Error(err))
		return
	}
	_, _ = result.RowsAffected()
}
