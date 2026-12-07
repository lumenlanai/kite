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
	HasUnresolved(string) (bool, error)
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
	_, err = a.upgradeWaiting.db.ExecContext(ctx, `INSERT INTO machine_update_runs (run_id,machine_id,account_id,confirmation_hash,credential_id,receipt_json,target,mode,started_at,dispatched_at,outcome,reason,sessions_json) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, run.RunID, run.MachineID, run.AccountID, token, run.CredentialID, receipt, run.Target, run.Mode, run.StartedAt.UTC(), dispatched, run.Outcome, run.Reason, string(data))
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

// hasUnresolvedMachineUpdate blocks automatic or legacy sends after an
// ambiguous dispatch. Only a new owner-confirmed preview may replace it.
func (a *App) hasUnresolvedMachineUpdate(ctx context.Context, machineID string) (bool, error) {
	if a.upgradeWaiting.db == nil {
		if a.updateRunRepo == nil {
			return false, fmt.Errorf("update database unavailable")
		}
		return a.updateRunRepo.HasUnresolved(machineID)
	}
	var count int
	err := a.upgradeWaiting.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_update_runs WHERE machine_id=? AND outcome IN ('dispatched','unknown')`, machineID).Scan(&count)
	return count != 0, err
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
	// A committed dispatch with no confirmed target by the install deadline is
	// uncertain, not a licence to retransmit.
	for _, timeout := range []struct {
		state, column, outcome, reason string
		cutoff                         time.Time
	}{
		{"dispatched", "dispatched_at", "unknown", "reconnect_timeout", now.Add(-fleetUpdatePolicy.InstallTimeout)},
		{"scheduled", "started_at", "expired", "schedule_expired", now.Add(-fleetUpdatePolicy.ScheduleWindow)},
	} {
		query := `SELECT run_id FROM machine_update_runs WHERE outcome=? AND ` + timeout.column + ` IS NOT NULL AND ` + timeout.column + `<=? ORDER BY ` + timeout.column + ` LIMIT 100`
		rows, err := a.upgradeWaiting.db.QueryContext(ctx, query, timeout.state, timeout.cutoff)
		if err != nil {
			a.log.Warn("machine update timeout probe failed", zap.Error(err))
			return
		}
		ids := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return
			}
			ids = append(ids, id)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return
		}
		rows.Close()
		for _, id := range ids {
			_, err = a.upgradeWaiting.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome=?,reason=?,finished_at=? WHERE run_id=? AND outcome=?`, timeout.outcome, timeout.reason, now, id, timeout.state)
			if err != nil {
				a.log.Warn("machine update timeout write failed", zap.Error(err))
				return
			}
		}
	}
	for _, machine := range a.registry.List() {
		a.dispatchScheduledMachineUpdate(ctx, machine.ID, now)
	}
}

func (a *App) dispatchScheduledMachineUpdate(ctx context.Context, machineID string, now time.Time) {
	unlock := a.lockMachineLifecycle(machineID)
	defer unlock()
	machine, ok := a.registry.Get(machineID)
	if !ok || !a.scheduledUpdateReady(ctx, machine, now) {
		return
	}
	u := &a.upgradeWaiting
	u.mu.Lock()
	rec := u.rows[machineID]
	u.mu.Unlock()
	if rec.ScheduleRunID == "" || rec.ScheduledBy == "" {
		return
	}
	run, found, err := a.loadMachineUpdateRun(ctx, rec.ScheduledBy, machineID, rec.ScheduleRunID)
	if err != nil || !found || run.Outcome != "scheduled" || run.Target != a.manualTargetFor(machineID) {
		return
	}
	if !a.upgradeScheduler.beginDrain(machineID, run.Target) {
		return
	}
	if a.upgradeScheduler.pendingPhaseDeliveries(machineID) != 0 {
		a.upgradeScheduler.clearDrain(machineID)
		return
	}
	committed := false
	defer func() {
		if !committed {
			a.upgradeScheduler.clearDrain(machineID)
		}
	}()
	rows, _ := a.updateRunSessionRows(machineID)
	payload, err := json.Marshal(rows)
	if err != nil {
		return
	}
	frame, err := wire.NewFrame(wire.TypeDaemonUpgrade, wire.DaemonUpgrade{TargetVersion: run.Target, NoDelta: !a.cfg.UpdateDelta, RunID: run.RunID, DelaySeconds: a.upgradeDelaySeconds(), ExpiresAt: now.Add(fleetUpdatePolicy.InstallTimeout).UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return
	}
	frame.MachineID = machineID
	changed, err := u.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='dispatched',dispatched_at=?,sessions_json=? WHERE run_id=? AND account_id=? AND machine_id=? AND outcome='scheduled'`, now, string(payload), run.RunID, run.AccountID, machineID)
	if err != nil {
		a.log.Warn("scheduled update claim failed", zap.Error(err))
		return
	}
	n, err := changed.RowsAffected()
	if err != nil || n != 1 {
		return
	}
	committed = true
	if !a.hub.SendToDaemon(machineID, frame) {
		a.upgradeScheduler.clearDrain(machineID)
		_, err = u.db.ExecContext(ctx, `UPDATE machine_update_runs SET outcome='unknown',reason='send_unavailable',finished_at=? WHERE run_id=? AND outcome='dispatched'`, now, run.RunID)
		if err != nil {
			a.log.Warn("scheduled update unknown result write failed", zap.Error(err))
		}
		return
	}
	a.audit.Log(AuditEntry{Kind: AuditDaemonUpgrade, MachineID: machineID, Actor: run.AccountID, Detail: fmt.Sprintf("scheduled target=%s run=%s", run.Target, run.RunID)})
	a.broadcastFleet()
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
