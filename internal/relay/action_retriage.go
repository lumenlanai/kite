package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
)

type retriageIntakeArgs struct {
	triageIntakeArgs
	Reason     string `json:"reason"`
	DecisionID string `json:"decisionId,omitempty"`
}

func (a *App) retriageIntake(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p retriageIntakeArgs
	if jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || !ids.ValidIdemKey(p.IdempotencyKey) || len(p.IntakeID) > 64 || p.ExpectedVersion < 1 || strings.TrimSpace(p.Reason) == "" || utf8.RuneCountInString(p.Reason) > 500 {
		return nil, errInvalidArguments
	}
	if err := scanDossierText(p.Reason); err != nil {
		return nil, err
	}
	task, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	if err = a.authorizeDossierWrite(task, actor, ""); err != nil {
		return nil, err
	}
	record, found, err := a.dossier.GetActionRecord(ctx, c.Owner, task.ID, "intake", p.IntakeID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("intake_not_found")
	}
	claim := actionRecordKey(actor, "retriage_intake", p.IdempotencyKey, p)
	guard := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession {
		guard.Host = actor.ID
	}
	if record.Version != p.ExpectedVersion {
		// The repository checks the receipt before the version; a retry returns
		// the committed result while an unrelated stale write fails conflict.
		result, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: record, ExpectedVersion: p.ExpectedVersion, Idem: claim, Guard: guard, Now: time.Now()})
		if err != nil {
			return nil, err
		}
		var current actionIntake
		if err := json.Unmarshal(result.Data, &current); err != nil {
			return nil, err
		}
		if current.Triage.State == "merged" && current.Triage.MergedKind == "action" {
			if target, _, ok := splitMergedActionIntake(current.Triage.MergedInto); ok {
				if _, err := a.mergeIntakeIntoAction(ctx, task, actor, result.ID, current, target, p.IdempotencyKey); err != nil {
					return nil, err
				}
			}
		}
		return retriageReceipt(result, current), nil
	}
	var intake actionIntake
	if err := json.Unmarshal(record.Data, &intake); err != nil {
		return nil, err
	}
	if intake.Triage.State == "pending" {
		return nil, errors.New("intake_not_triaged")
	}
	if intake.Triage.State == "declined" {
		decisionID := "av_reopen_" + digest.JSON([]string{task.ID, record.ID, string(record.Data)})[:24]
		if p.DecisionID == "" {
			d := AgentDecision{ID: decisionID, Owner: task.Owner, TaskID: task.ID, IntakeID: record.ID, SessionID: task.MainSessionID, AskerCredential: decisionAskerOf(c), Question: agenttext.T(agenttext.ZH, "intake_reopen.question", nil), Context: intake.Text, Options: relayChoiceLabels("intake_reopen"), Persistent: true, CreatedAt: time.Now().UTC()}
			if s, ok := a.sessions.Get(task.MainSessionID); ok {
				d.MachineID = s.MachineID
			}
			card, created, err := a.decisions.CreateDecision(ctx, d)
			if err != nil {
				return nil, err
			}
			if created {
				a.publishDecisionCard(task, card)
			}
			return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "intakeId": record.ID}, nil
		}
		card, found, err := a.decisions.GetDecision(ctx, task.Owner, p.DecisionID)
		if err != nil {
			return nil, err
		}
		if p.DecisionID != decisionID || !found || card.TaskID != task.ID || card.IntakeID != record.ID || card.Status != decisionAnswered || card.ResolvedBy != decisionByUser || !relayChoiceIs(card, "intake_reopen.reopen") {
			return nil, errors.New("intake_reopen_requires_decision")
		}
	}
	rows, err := a.dossier.ListActionRecords(ctx, c.Owner, task.ID, "intake")
	if err != nil {
		return nil, err
	}
	if p.Triage.State == "declined" {
		id := "av_intake_" + digest.JSON([]string{task.ID, record.ID, string(record.Data), "retriage-decline"})[:24]
		if p.Triage.DecisionID != "" && p.Triage.DecisionID != id {
			return nil, errors.New("intake_decline_requires_decision")
		}
		if p.Triage.DecisionID == "" {
			card, created, err := a.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: task.Owner, TaskID: task.ID, IntakeID: record.ID, SessionID: task.MainSessionID, AskerCredential: decisionAskerOf(c), Question: agenttext.T(agenttext.ZH, "intake_reopen.decline_question", nil), Context: intake.Text, Options: relayChoiceLabels("intake"), Persistent: true, CreatedAt: time.Now().UTC()})
			if err != nil {
				return nil, err
			}
			if created {
				a.publishDecisionCard(task, card)
			}
			return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "intakeId": record.ID}, nil
		}
	}
	var lane *ActionLane
	if p.Triage.State == "pending" {
		if p.Lane != nil || p.Triage != (intakeTriage{State: "pending"}) {
			return nil, errInvalidArguments
		}
	} else {
		lane, err = a.validateIntakeTriage(ctx, task, p.triageIntakeArgs, rows, false)
		if err != nil {
			return nil, err
		}
	}
	old := intake.Triage
	var withdrawal *intakeWithdrawal
	if old.State == "merged" && old.MergedKind == "action" {
		target, id, ok := splitMergedActionIntake(old.MergedInto)
		if !ok {
			return nil, errDossierConflict
		}
		withdrawal = &intakeWithdrawal{TaskID: target, ID: id, Reason: p.Reason}
	}
	intake.History = append(intake.History, intakeHistory{Triage: old, Reason: p.Reason, By: actor.writer(), At: time.Now().UTC()})
	intake.Triage = p.Triage
	intake.Triage.ExistingLane = false
	if intake.Triage.State == "to_next" && intake.Triage.RobinProjectID == "" {
		g, err := governanceOf(task)
		if err != nil {
			return nil, err
		}
		intake.Triage.RobinProjectID = g.Binding.soleProjectID()
	}
	mergeAction := ""
	if intake.Triage.State == "merged" {
		kind, ref, ok := parseIntakeMergeTarget(intake.Triage.MergedInto)
		if !ok {
			return nil, errInvalidArguments
		}
		intake.Triage.MergedKind = kind
		if kind == "action" {
			target, err := a.resolveIntakeMergeAction(ctx, task, ref)
			if err != nil {
				return nil, err
			}
			mergeAction = target.ID
			intake.Triage.MergedInto = mergedActionIntakeRef(target.ID, record.ID)
		} else {
			intake.Triage.MergedInto = kind + ":" + ref
		}
	}
	if withdrawal != nil && mergeAction == withdrawal.TaskID {
		return nil, errInvalidArguments
	}
	record.Data, err = json.Marshal(intake)
	if err != nil {
		return nil, err
	}
	drop := ""
	if old.State == "to_lane" && !old.ExistingLane {
		drop = old.LaneKey
		if !validLaneKey(drop) {
			return nil, errDossierConflict
		}
	}
	result, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: record, ExpectedVersion: p.ExpectedVersion, RetriageFrom: old.State, DropLane: drop, WithdrawTarget: withdrawal, NewLane: lane, Idem: claim, Guard: guard, Now: time.Now()})
	if err != nil {
		return nil, err
	}
	if drop != "" || lane != nil {
		a.invalidateTaskCA2(task.ID)
	}
	if withdrawal != nil {
		a.invalidateTaskCA2(withdrawal.TaskID)
	}
	if mergeAction != "" {
		if _, err := a.mergeIntakeIntoAction(ctx, task, actor, record.ID, intake, mergeAction, p.IdempotencyKey); err != nil {
			return nil, err
		}
	}
	return retriageReceipt(result, intake), nil
}

func retriageReceipt(record ActionWorkRecord, intake actionIntake) map[string]any {
	out := map[string]any{"intake": record}
	if len(intake.History) == 0 {
		return out
	}
	last := intake.History[len(intake.History)-1]
	if last.Triage.State == "to_lane" && !last.Triage.ExistingLane {
		out["removedLane"] = last.Triage.LaneKey
	}
	if last.Triage.State == "merged" && last.Triage.MergedKind == "action" {
		if task, id, ok := splitMergedActionIntake(last.Triage.MergedInto); ok {
			out["withdrawnTarget"] = intakeWithdrawal{TaskID: task, ID: id, Reason: last.Reason}
		}
	}
	return out
}
