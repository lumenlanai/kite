package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
)

func TestWorkRecordAndLogCommitTogether(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("mysql=%v", durable), func(t *testing.T) {
			ctx := context.Background()
			a := newTestApp()
			owner := fmt.Sprintf("work-log-%d", time.Now().UnixNano())
			if durable {
				pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				defer pg.Close()
				a.tasks = NewMysqlAgentTaskStore(pg)
				a.dossier = NewMysqlActionDossierStore(pg)
			}
			defer func() { _ = a.tasks.DeleteAccount(ctx, owner) }()
			now := time.Now().UTC()
			task := AgentTask{ID: "tk_" + digest.SHA256Hex(owner)[:24], Owner: owner, Codename: "工作记录", State: actionStateActive, CreatedAt: now, UpdatedAt: now}
			if err := a.tasks.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			data := json.RawMessage(`{"text":"atomic log fixture"}`)
			in := ActionRecordWrite{Record: ActionWorkRecord{Owner: owner, TaskID: task.ID, Kind: "intake", ID: "in_atomic", Data: data}, Idem: &WriteKeyClaim{Key: "test-atomic", Op: "intake", ArgsSHA: digest.JSON(string(data))}, Log: &ActionLogEntry{Owner: owner, TaskID: task.ID, Kind: logKindState, Body: "原子记录", Writer: "test", At: now}, Now: now}
			if _, err := a.dossier.WriteActionRecord(ctx, in); err != nil {
				t.Fatal(err)
			}
			if _, err := a.dossier.WriteActionRecord(ctx, in); err != nil {
				t.Fatal(err)
			}
			in.Idem = &WriteKeyClaim{Key: "test-conflict", Op: "intake", ArgsSHA: digest.JSON(string(data))}
			if _, err := a.dossier.WriteActionRecord(ctx, in); err == nil {
				t.Fatal("stale write was accepted")
			}
			logs, err := a.dossier.ListLogTail(ctx, owner, task.ID, 100)
			count := 0
			for _, log := range logs {
				if log.Body == "原子记录" {
					count++
				}
			}
			if err != nil || count != 1 {
				t.Fatalf("log count after replay/conflict: %+v %v", logs, err)
			}
			if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: owner, TaskID: task.ID, LaneKey: "K", Title: "待派路", Status: laneStatusQueued, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			oldData := json.RawMessage(`{"text":"原话","triage":{"state":"to_lane","laneKey":"K"}}`)
			old, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: ActionWorkRecord{Owner: owner, TaskID: task.ID, Kind: "intake", ID: "in_test", Data: oldData}, Idem: &WriteKeyClaim{Key: "intake-seed", Op: "intake", ArgsSHA: digest.JSON(string(oldData))}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			newData, err := json.Marshal(actionIntake{Text: "原话", Triage: intakeTriage{State: "to_next"}, History: []intakeHistory{{Triage: intakeTriage{State: "to_lane", LaneKey: "K"}, Reason: "changed", By: "test", At: now}}})
			if err != nil {
				t.Fatal(err)
			}
			drop := ActionRecordWrite{Record: ActionWorkRecord{Owner: owner, TaskID: task.ID, Kind: "intake", ID: old.ID, Data: newData}, ExpectedVersion: old.Version, RetriageFrom: "to_lane", DropLane: "K", Idem: &WriteKeyClaim{Key: "intake-retriage", Op: "intake", ArgsSHA: digest.JSON(string(newData))}, Now: now}
			pending := intakeTriage{State: "pending"}
			pendingData, _ := json.Marshal(actionIntake{Text: "另一条插单", Triage: pending})
			linked, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{
				Record: ActionWorkRecord{Owner: owner, TaskID: task.ID, Kind: "intake", ID: "in_linked", Data: pendingData},
				Idem:   &WriteKeyClaim{Key: "record-linked", Op: "intake", ArgsSHA: digest.JSON(string(pendingData))}, Now: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			assignment := intakeTriage{State: "to_lane", LaneKey: "K", ExistingLane: true}
			linked.Data, _ = json.Marshal(actionIntake{Text: "另一条插单", Triage: assignment})
			linked, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{
				Record: linked, ExpectedVersion: linked.Version, PendingIntakeOnly: true, ExistingLaneKey: "K",
				Idem: &WriteKeyClaim{Key: "assign-linked", Op: "intake", ArgsSHA: digest.JSON(string(linked.Data))}, Now: now,
			})
			if err != nil {
				t.Fatalf("assign existing lane: %v", err)
			}
			if _, err = a.dossier.WriteActionRecord(ctx, drop); !errors.Is(err, errIntakeLaneInUse) {
				t.Fatalf("drop lane shared with another intake: %v", err)
			}
			linked.Data, _ = json.Marshal(actionIntake{Text: "另一条插单", Triage: pending, History: []intakeHistory{{Triage: assignment, Reason: "changed", By: "test", At: now}}})
			_, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{
				Record: linked, ExpectedVersion: linked.Version, RetriageFrom: "to_lane",
				Idem: &WriteKeyClaim{Key: "unlink", Op: "intake", ArgsSHA: digest.JSON(string(linked.Data))}, Now: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.dossier.WriteActionRecord(ctx, drop)
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := a.dossier.GetLane(ctx, owner, task.ID, "K"); err != nil || found {
				t.Fatalf("unstarted lane remains: found=%v err=%v", found, err)
			}
			target := AgentTask{ID: "tk_" + digest.SHA256Hex(owner + "-target")[:24], Owner: owner, Codename: "目标", State: actionStateActive, CreatedAt: now, UpdatedAt: now}
			if err := a.tasks.CreateTask(ctx, target); err != nil {
				t.Fatal(err)
			}
			triage := intakeTriage{State: "merged", MergedKind: "action", MergedInto: mergedActionIntakeRef(target.ID, "in_source"), Reason: "merge"}
			_, copyID, _ := splitMergedActionIntake(triage.MergedInto)
			sourceData, _ := json.Marshal(actionIntake{Text: "request", Triage: triage})
			source, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: ActionWorkRecord{Owner: owner, TaskID: task.ID, Kind: "intake", ID: "in_source", Data: sourceData}, Idem: &WriteKeyClaim{Key: "source", Op: "intake", ArgsSHA: digest.JSON(string(sourceData))}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			copyData, _ := json.Marshal(actionIntake{Text: "request", Source: intakeSource{Kind: "external", Ref: "action:" + task.ID + "/intake:in_source"}, Triage: intakeTriage{State: "pending"}})
			_, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: ActionWorkRecord{Owner: owner, TaskID: target.ID, Kind: "intake", ID: copyID, Data: copyData}, Idem: &WriteKeyClaim{Key: "target", Op: "intake", ArgsSHA: digest.JSON(string(copyData))}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			source.Data, _ = json.Marshal(actionIntake{Text: "request", Triage: intakeTriage{State: "pending"}, History: []intakeHistory{{Triage: triage, Reason: "reconsider", By: "test", At: now}}})
			_, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: source, ExpectedVersion: source.Version, RetriageFrom: "merged", WithdrawTarget: &intakeWithdrawal{TaskID: target.ID, ID: copyID, Reason: "reconsider"}, Idem: &WriteKeyClaim{Key: "withdraw", Op: "intake", ArgsSHA: digest.JSON(string(source.Data))}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			copyRecord, found, err := a.dossier.GetActionRecord(ctx, owner, target.ID, "intake", copyID)
			var got actionIntake
			if err != nil || !found || json.Unmarshal(copyRecord.Data, &got) != nil || got.Triage.State != "withdrawn" {
				t.Fatalf("target not withdrawn: %+v %v", got, err)
			}
			current, found, err := a.dossier.GetActionRecord(ctx, owner, task.ID, "intake", "in_source")
			if err != nil || !found {
				t.Fatal(err)
			}
			current.Data = sourceData
			current, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: current, ExpectedVersion: current.Version, Idem: &WriteKeyClaim{Key: "reset-source", Op: "intake", ArgsSHA: digest.JSON(string(current.Data))}, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			attempt := current
			attempt.Data = source.Data
			_, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: attempt, ExpectedVersion: current.Version, RetriageFrom: "merged", WithdrawTarget: &intakeWithdrawal{TaskID: target.ID, ID: copyID, Reason: "reconsider"}, Idem: &WriteKeyClaim{Key: "withdraw-again", Op: "intake", ArgsSHA: digest.JSON(string(attempt.Data))}, Now: now})
			if err == nil || err.Error() != "intake_merge_target_triaged" {
				t.Fatalf("target guard: %v", err)
			}
			after, found, err := a.dossier.GetActionRecord(ctx, owner, task.ID, "intake", "in_source")
			if err != nil || !found || after.Version != current.Version {
				t.Fatalf("source advanced after rejection: %+v %v", after, err)
			}
		})
	}
}

func TestSubmissionQuotaAfterReview(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("mysql=%v", durable), func(t *testing.T) {
			ctx := context.Background()
			a := newTestApp()
			if durable {
				pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
				if err != nil {
					t.Fatal(err)
				}
				defer pg.Close()
				a.tasks = NewMysqlAgentTaskStore(pg)
				a.dossier = NewMysqlActionDossierStore(pg)
			}
			now := time.Now().UTC()
			owner := fmt.Sprintf("review-quota-%d", now.UnixNano())
			defer func() { _ = a.tasks.DeleteAccount(ctx, owner) }()
			defer func() { _ = a.dossier.DeleteAccount(ctx, owner) }()
			task, err := a.createActionDraft(ctx, owner, userActor, createDraftInput{Codename: "交审名额", Brief: "quota"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: owner, TaskID: task.ID, LaneKey: "J", Status: laneStatusRunning, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			caller := agentCredential{ID: "quota-member", Owner: owner, Scopes: agentScopes}
			submit := func(i int) (any, error) {
				raw, err := json.Marshal(submitReviewArgs{dossierTarget: dossierTarget{ActionID: task.ID}, LaneKey: "J", Kind: "report", Audience: "host", Payload: submissionPayload{Question: "请评审"}, IdempotencyKey: fmt.Sprintf("submit-%d", i)})
				if err != nil {
					t.Fatal(err)
				}
				return a.submitForReview(ctx, caller, raw)
			}
			var ids []string
			for i := 0; i < actionTodosMax; i++ {
				out, err := submit(i)
				if err != nil {
					t.Fatalf("submit %d: %v", i, err)
				}
				ids = append(ids, out.(map[string]any)["submissionId"].(string))
			}
			if _, err := submit(actionTodosMax); !errors.Is(err, errDossierFull) {
				t.Fatalf("500 pending reviews: got %v, want dossier_full", err)
			}
			for i, id := range ids {
				decision := "pass"
				if i%2 == 1 {
					decision = "must_fix"
				}
				raw, err := json.Marshal(decideSubmissionArgs{dossierTarget: dossierTarget{ActionID: task.ID}, SubmissionID: id, ExpectedVersion: 1, Decision: decision, Note: "已评审", IdempotencyKey: fmt.Sprintf("decide-%d", i)})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := a.decideSubmission(ctx, caller, raw); err != nil {
					t.Fatalf("decide %d: %v", i, err)
				}
			}
			if _, err := submit(actionTodosMax); err != nil {
				t.Fatalf("new submission after 500 verdicts: %v", err)
			}
			// A completed ordinary todo still occupies a slot, even if it cites a verdict.
			ordinary := dossierOp{Op: dossierOpUpsertTodo, Todo: &dossierTodoIn{Body: "跟进", Who: "host", State: "done", Refs: []string{"submission:" + ids[0]}}}
			actor := a.dossierActorOf(caller)
			current, err := a.loadCodenameTask(ctx, owner, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			rev := current.DossierRev
			for remaining := actionTodosMax - 1; remaining > 0; {
				n := min(50, remaining)
				ops := make([]dossierOp, n)
				for i := range ops {
					ops[i] = ordinary
				}
				result, err := a.updateActionDossier(ctx, owner, actor, task.ID, rev, ops)
				if err != nil {
					t.Fatalf("add %d ordinary todos: %v", n, err)
				}
				rev = result.Revision
				remaining -= n
			}
			if _, err := a.updateActionDossier(ctx, owner, actor, task.ID, rev, []dossierOp{ordinary}); !errors.Is(err, errDossierFull) {
				t.Fatalf("ordinary todo at quota: %v", err)
			}
			if _, err := submit(actionTodosMax + 1); !errors.Is(err, errDossierFull) {
				t.Fatalf("submission notice at todo quota: %v", err)
			}

		})
	}
}
