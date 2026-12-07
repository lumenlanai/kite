package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestTriageIntakeToExistingLane(t *testing.T) {
	a := newTestApp()
	useTestWebAuthn(a, stubWebAuthn{})
	router := gin.New()
	a.RegisterRoutes(router)
	web := relaytestHTTP(router, "intake")
	client := relaytestHTTP(router, web.AgentBearer(t, "intake-test", "machines.read", "sessions.write"))
	ctx := context.Background()
	const owner = "user-intake"
	createAction := func(name string) string {
		t.Helper()
		draft, err := a.createActionDraft(ctx, owner, userActor, createDraftInput{Codename: name, Brief: "测试会话", Goal: "# 目标\n验证插单分拣"})
		if err != nil {
			t.Fatal(err)
		}
		return draft.ID
	}
	actionID, otherID := createAction("处理插单"), createAction("另一会话")
	for _, lane := range []ActionLane{
		{Owner: owner, TaskID: actionID, LaneKey: "IMPL", Title: "实施", Status: laneStatusQueued},
		{Owner: owner, TaskID: actionID, LaneKey: "DONE", Title: "已完成", Status: laneStatusDone},
		{Owner: owner, TaskID: otherID, LaneKey: "FOREIGN", Title: "其它会话成员", Status: laneStatusQueued},
	} {
		lane.UpdatedAt = time.Now()
		if _, err := a.dossier.UpsertLane(ctx, lane); err != nil {
			t.Fatal(err)
		}
	}
	var intake ActionWorkRecord
	if !client.Tool(t, sessiontools.RecordIntake, map[string]any{
		"actionId": actionID, "text": "需要成员处理的新问题", "idempotencyKey": "record",
		"source": map[string]any{"kind": "external", "ref": "fixture:user-request"},
	}, &intake) {
		t.Fatal("record intake failed")
	}
	call := func(args any) (bool, string, json.RawMessage) {
		t.Helper()
		w := client.Request(http.MethodPost, "/v1/mcp", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": sessiontools.TriageIntake, "arguments": args},
		})
		var rpc struct {
			Result struct {
				IsError           bool
				Content           []struct{ Text string }
				StructuredContent json.RawMessage
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rpc) != nil || len(rpc.Result.Content) != 1 {
			t.Fatalf("triage: HTTP %d, %s", w.Code, w.Body)
		}
		return rpc.Result.IsError, rpc.Result.Content[0].Text, rpc.Result.StructuredContent
	}

	failed, message, detail := call(map[string]any{})
	var invalid struct {
		Error   string
		Example map[string]any
	}
	if !failed || json.Unmarshal(detail, &invalid) != nil || invalid.Error != "invalid_arguments" {
		t.Fatalf("empty call: %s / %s", message, detail)
	}
	args := invalid.Example
	triage, _ := args["triage"].(map[string]any)
	if triage["state"] != "to_lane" || triage["laneKey"] != "IMPL" {
		t.Fatalf("minimal example does not specify the target member: %s", detail)
	}
	args["actionId"], args["intakeId"], args["expectedVersion"] = actionID, intake.ID, intake.Version

	for _, tc := range []struct {
		name, key, target, code, hint string
	}{
		{"missing", "MISSING", "", "intake_lane_not_found", "本会话"},
		{"ended", "DONE", "", "intake_lane_ended", "已结束"},
		{"foreign by key", "FOREIGN", "", "intake_lane_not_found", "本会话"},
		{"explicit foreign action", "IMPL", otherID, "intake_lane_wrong_action", "本会话"},
		{"invalid key field", "", "", "invalid_arguments", "triage.laneKey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			triage["laneKey"] = tc.key
			if tc.target != "" {
				args["laneActionId"] = tc.target
				defer delete(args, "laneActionId")
			}
			failed, message, detail := call(args)
			if !failed || !strings.HasPrefix(message, tc.code+"：") || !strings.Contains(message, tc.hint) {
				t.Fatalf("triage rejection: %s / %s", message, detail)
			}
			if tc.code == "invalid_arguments" && !strings.Contains(string(detail), `"path":"triage.laneKey"`) {
				t.Fatalf("missing field-level problem: %s", detail)
			}
		})
	}
	triage["laneKey"] = "IMPL"
	failed, message, _ = call(args)
	var first ActionWorkRecord
	if failed || json.Unmarshal([]byte(message), &first) != nil || first.Version != intake.Version+1 {
		t.Fatalf("triage from minimum example: %s", message)
	}
	stored, found, err := a.dossier.GetActionRecord(ctx, owner, actionID, "intake", intake.ID)
	var saved actionIntake
	if err != nil || !found || stored.Version != first.Version || json.Unmarshal(stored.Data, &saved) != nil ||
		saved.Triage.State != "to_lane" || saved.Triage.LaneKey != "IMPL" {
		t.Fatalf("persisted intake: %+v, triage %+v, err %v", stored, saved.Triage, err)
	}
	var plan struct{ Text string }
	if !client.Tool(t, sessiontools.ReadActionDoc, map[string]any{"actionId": actionID, "path": generatedActionPlanPath}, &plan) ||
		!strings.Contains(plan.Text, "已安排成员 → 成员 IMPL · 需要成员处理的新问题") {
		t.Fatalf("action plan did not show the persisted assignment: %s", plan.Text)
	}

	_, err = a.dossier.UpsertLane(ctx, ActionLane{Owner: owner, TaskID: actionID, LaneKey: "IMPL", Status: laneStatusDropped, UpdatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if failed, replay, _ := call(args); failed || replay != message {
		t.Fatalf("same key must replay the original result after the lane closes: %s", replay)
	}
	var correction struct{ RemovedLane string }
	if !client.Tool(t, sessiontools.RetriageIntake, map[string]any{
		"actionId": actionID, "intakeId": intake.ID, "expectedVersion": first.Version,
		"idempotencyKey": "correct-triage", "reason": "重新安排", "triage": map[string]any{"state": "pending"},
	}, &correction) || correction.RemovedLane != "" {
		t.Fatalf("correcting an assignment must keep the existing member: %+v", correction)
	}
	if lane, found, err := a.dossier.GetLane(ctx, owner, actionID, "IMPL"); err != nil || !found || lane.Status != laneStatusDropped {
		t.Fatalf("correcting the assignment changed the existing member: %+v / %v", lane, err)
	}
}

func TestParseIntakeMergeTargetForms(t *testing.T) {
	cases := []struct {
		raw  string
		kind string
		ref  string
		ok   bool
	}{
		{"J3", "lane", "J3", true},
		{"lane:E1", "lane", "E1", true},
		{"in_abc", "intake", "in_abc", true},
		{"intake:in_abc", "intake", "in_abc", true},
		{"todo:163", "todo", "163", true},
		{"criterion:C3", "criterion", "C3", true},
		{"robin:prj-1:mls-2:C3", "robin", "prj-1:mls-2:C3", true},
		{"action:tk_1", "action", "tk_1", true},
		{"action:智能体顺手", "action", "智能体顺手", true},
		{"robin:prj-1:mls-2", "", "", false},
	}
	for _, c := range cases {
		kind, ref, ok := parseIntakeMergeTarget(c.raw)
		if kind != c.kind || ref != c.ref || ok != c.ok {
			t.Fatalf("%q → (%q,%q,%v)，应为 (%q,%q,%v)", c.raw, kind, ref, ok, c.kind, c.ref, c.ok)
		}
	}
}

func TestIntakeDeclineCardAnswerSettlesIntake(t *testing.T) {
	for _, tc := range []struct{ name, answer, want string }{
		{"这次不做", "intake.decline", "declined"},
		{"继续安排", "intake.continue", "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			ctx := context.Background()
			taskID := seedCodenameTask(t, a, "插单拒收结算")
			c := agentCredential{Owner: "userA", ID: "session:sLead", Source: "session", Scopes: agentScopes}
			call := func(tool string, args any) any {
				t.Helper()
				raw, err := json.Marshal(args)
				if err != nil {
					t.Fatal(err)
				}
				out, err := a.agentToolCall(ctx, c, tool, raw)
				if err != nil {
					t.Fatalf("%s: %v", tool, err)
				}
				return out
			}
			record := func(key string) ActionWorkRecord {
				return call(sessiontools.RecordIntake, recordIntakeArgs{dossierTarget: dossierTarget{ActionID: taskID}, Text: "新增要求", Source: intakeSource{Kind: "user_message", Ref: "user-message"}, IdempotencyKey: key}).(ActionWorkRecord)
			}
			read := func(id string) (ActionWorkRecord, actionIntake) {
				t.Helper()
				r, found, err := a.dossier.GetActionRecord(ctx, c.Owner, taskID, "intake", id)
				if err != nil || !found {
					t.Fatalf("read intake %s: found=%v err=%v", id, found, err)
				}
				var parsed actionIntake
				if err := json.Unmarshal(r.Data, &parsed); err != nil {
					t.Fatal(err)
				}
				return r, parsed
			}
			ask := func(args triageIntakeArgs) string {
				t.Helper()
				out := call(sessiontools.TriageIntake, args).(map[string]any)
				id, _ := out["decisionId"].(string)
				if out["status"] != "needs_user_decision" || id == "" {
					t.Fatalf("expected pending card: %+v", out)
				}
				return id
			}
			finish := func(id, status, answer string, wantChanged bool) {
				t.Helper()
				if _, changed, err := a.finishDecision(ctx, c.Owner, id, status, answer, decisionByUser, "web"); err != nil || changed != wantChanged {
					t.Fatalf("finish %s: changed=%v err=%v", id, changed, err)
				}
			}
			initial := record("record-primary")
			args := triageIntakeArgs{dossierTarget: dossierTarget{ActionID: taskID}, IntakeID: initial.ID, ExpectedVersion: initial.Version, Triage: intakeTriage{State: "declined"}, IdempotencyKey: "ask-primary"}
			id := ask(args)
			finish(id, decisionAnswered, tc.answer, true)
			out := call(sessiontools.WaitEvents, map[string]any{"cursor": "0", "wait_seconds": 0}).(map[string]any)
			events := out["events"].([]map[string]any)
			if !slices.ContainsFunc(events, func(ev map[string]any) bool {
				return ev["kind"] == sessiontools.EventDecisionAnswered && ev["decisionId"] == id
			}) {
				t.Fatalf("host missed answered decision %s: %+v", id, events)
			}
			settled, intake := read(initial.ID)
			if intake.Triage.State != tc.want || (tc.want == "declined" && intake.Triage.DecisionID != id) || (tc.want == "pending" && settled.Version != initial.Version) {
				t.Fatalf("intake settlement = %+v at version %d", intake.Triage, settled.Version)
			}
			already := call(sessiontools.TriageIntake, args).(map[string]any)
			if already["status"] != "already_settled" || already["answer"] != tc.answer || already["decisionId"] != id || already["triage"].(map[string]any)["state"] != tc.want || already["version"] != settled.Version {
				t.Fatalf("same-argument retry = %+v", already)
			}
			finish(id, decisionAnswered, tc.answer, false)
			if after, _ := read(initial.ID); after.Version != settled.Version {
				t.Fatalf("replayed answer changed version: %d → %d", settled.Version, after.Version)
			}

			if tc.answer != "intake.decline" {
				return
			}
			other := record("record-retriage")
			toLane := triageIntakeArgs{dossierTarget: args.dossierTarget, IntakeID: other.ID, ExpectedVersion: other.Version, Triage: intakeTriage{State: "to_lane", LaneKey: "K"}, IdempotencyKey: "assign-lane",
				Lane: &intakeLaneInput{LaneKey: "K", Title: "K", BriefDoc: "任务单/K.md", Covers: []LaneCover{{Kind: "support", LaneKey: "J", Reason: "支持 J"}}}}
			assigned := call(sessiontools.TriageIntake, toLane).(ActionWorkRecord)
			retriage := retriageIntakeArgs{triageIntakeArgs: triageIntakeArgs{dossierTarget: args.dossierTarget, IntakeID: other.ID, ExpectedVersion: assigned.Version, Triage: intakeTriage{State: "declined"}, IdempotencyKey: "retriage-decline"}, Reason: "重新考虑"}
			oldCard := call(sessiontools.RetriageIntake, retriage).(map[string]any)["decisionId"].(string)
			retriage.Triage.State, retriage.IdempotencyKey = "pending", "retriage-pending"
			pending := call(sessiontools.RetriageIntake, retriage).(map[string]any)["intake"].(ActionWorkRecord)
			finish(oldCard, decisionAnswered, "intake.decline", true)
			if after, parsed := read(other.ID); after.Version != pending.Version || parsed.Triage.State != "pending" {
				t.Fatalf("old retriage card changed pending intake: %+v, version %d", parsed.Triage, after.Version)
			}

			interrupted := record("record-interrupted")
			args.IntakeID, args.ExpectedVersion, args.IdempotencyKey = interrupted.ID, interrupted.Version, "ask-interrupted"
			first := ask(args)
			finish(first, decisionWithdrawn, "", true)
			next := ask(args)
			if next == first {
				t.Fatal("retry reused a withdrawn card")
			}
			if _, changed, err := a.decisions.ResolveDecision(ctx, c.Owner, next, decisionAnswered, relayChoiceLabel("intake.decline"), decisionByUser, "web", time.Now()); err != nil || !changed {
				t.Fatalf("persist answer without settlement: changed=%v err=%v", changed, err)
			}
			if _, parsed := read(interrupted.ID); parsed.Triage.State != "pending" {
				t.Fatalf("expected interrupted settlement, got %+v", parsed.Triage)
			}
			already = call(sessiontools.TriageIntake, args).(map[string]any)
			if after, parsed := read(interrupted.ID); already["status"] != "already_settled" || already["triage"].(map[string]any)["state"] != "declined" || parsed.Triage.State != "declined" || parsed.Triage.DecisionID != next || after.Version != interrupted.Version+1 {
				t.Fatalf("retry did not settle the stored answer: %+v, intake %+v at version %d", already, parsed.Triage, after.Version)
			}
		})
	}
}

func TestRetriageIntake(t *testing.T) {
	t.Run("unstarted lane and replay", func(t *testing.T) {
		a, task, _, rec, c := intakeMergeRig(t)
		ctx := context.Background()
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: task.Owner, TaskID: task.ID, LaneKey: "K", Status: laneStatusQueued, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(actionIntake{Text: "original", Source: intakeSource{Kind: "external", Ref: "test"}, Triage: intakeTriage{State: "to_lane", LaneKey: "K"}})
		rec.Data = data
		rec, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: rec, ExpectedVersion: rec.Version, Idem: actionRecordKey(dossierActor{Kind: dossierActorRelay}, "seed", "lane", data), Guard: TaskGuard{Writable: true}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"actionId": task.ID, "intakeId": rec.ID, "expectedVersion": rec.Version, "triage": map[string]any{"state": "pending"}, "reason": "Reconsider", "idempotencyKey": "retriage"})
		out, err := a.agentToolCall(ctx, c, sessiontools.RetriageIntake, raw)
		if err != nil {
			t.Fatal(err)
		}
		row := out.(map[string]any)["intake"].(ActionWorkRecord)
		var intake actionIntake
		if json.Unmarshal(row.Data, &intake) != nil || len(intake.History) != 1 || intake.History[0].Triage.LaneKey != "K" || intake.History[0].Reason != "Reconsider" {
			t.Fatalf("history: %+v", intake)
		}
		if _, found, err := a.dossier.GetLane(ctx, task.Owner, task.ID, "K"); err != nil || found {
			t.Fatalf("lane remains: %v %v", found, err)
		}
		if _, err := a.agentToolCall(ctx, c, sessiontools.RetriageIntake, raw); err != nil {
			t.Fatalf("replay: %v", err)
		}
	})
	t.Run("cross action withdrawal", func(t *testing.T) {
		a, src, target, rec, c := intakeMergeRig(t)
		ctx := context.Background()
		out, err := a.triageIntake(ctx, c, mergeArgs(src.ID, target.ID, rec, rec.Version, "merge", "merge-original"))
		if err != nil {
			t.Fatal(err)
		}
		row := out.(ActionWorkRecord)
		raw, _ := json.Marshal(map[string]any{"actionId": src.ID, "intakeId": row.ID, "expectedVersion": row.Version, "triage": map[string]any{"state": "pending"}, "reason": "Reconsider", "idempotencyKey": "retriage-merged"})
		if _, err := a.agentToolCall(ctx, c, sessiontools.RetriageIntake, raw); err != nil {
			t.Fatal(err)
		}
		copies, err := a.dossier.ListActionRecords(ctx, src.Owner, target.ID, "intake")
		if err != nil || len(copies) != 1 {
			t.Fatalf("copies: %+v %v", copies, err)
		}
		var copyIntake actionIntake
		if json.Unmarshal(copies[0].Data, &copyIntake) != nil || copyIntake.Triage.State != "withdrawn" {
			t.Fatalf("target still active: %+v", copyIntake)
		}
	})
	t.Run("dispatched lane cannot be removed", func(t *testing.T) {
		a, task, _, rec, c := intakeMergeRig(t)
		ctx := context.Background()
		if _, err := a.dossier.UpsertLane(ctx, ActionLane{Owner: task.Owner, TaskID: task.ID, LaneKey: "K", Status: laneStatusRunning, SessionID: "running", UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		rec.Data, _ = json.Marshal(actionIntake{Text: "original", Triage: intakeTriage{State: "to_lane", LaneKey: "K"}})
		rec, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: rec, ExpectedVersion: rec.Version, Idem: actionRecordKey(dossierActor{Kind: dossierActorRelay}, "seed", "running", rec.Data), Guard: TaskGuard{Writable: true}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"actionId": task.ID, "intakeId": rec.ID, "expectedVersion": rec.Version, "triage": map[string]any{"state": "pending"}, "reason": "Reconsider", "idempotencyKey": "running"})
		if _, err := a.agentToolCall(ctx, c, sessiontools.RetriageIntake, raw); err == nil || err.Error() != "intake_lane_dispatched" {
			t.Fatalf("dispatched lane was removed: %v", err)
		}
	})
	t.Run("declined needs user", func(t *testing.T) {
		a, task, _, rec, c := intakeMergeRig(t)
		ctx := context.Background()
		rec.Data, _ = json.Marshal(actionIntake{Text: "original", Triage: intakeTriage{State: "declined", Reason: "not now", DecisionID: "previous"}})
		rec, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: rec, ExpectedVersion: rec.Version, Idem: actionRecordKey(dossierActor{Kind: dossierActorRelay}, "seed", "declined", rec.Data), Guard: TaskGuard{Writable: true}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"actionId": task.ID, "intakeId": rec.ID, "expectedVersion": rec.Version, "triage": map[string]any{"state": "pending"}, "reason": "Reconsider", "idempotencyKey": "reopen"}
		call := func() (any, error) {
			raw, _ := json.Marshal(args)
			return a.agentToolCall(ctx, c, sessiontools.RetriageIntake, raw)
		}
		out, err := call()
		if err != nil {
			t.Fatal(err)
		}
		card := out.(map[string]any)["decisionId"].(string)
		args["decisionId"] = card
		if _, err := call(); err == nil || err.Error() != "intake_reopen_requires_decision" {
			t.Fatalf("pending card allowed: %v", err)
		}
		if _, changed, err := a.decisions.ResolveDecision(ctx, task.Owner, card, decisionAnswered, relayChoiceLabel("intake_reopen.reopen"), decisionByUser, "web", time.Now()); err != nil || !changed {
			t.Fatalf("answer: %v %v", changed, err)
		}
		if _, err := call(); err != nil {
			t.Fatalf("approved reopen: %v", err)
		}
	})
}

func TestTriageMergedInvalidListsFormats(t *testing.T) {
	a := newTestApp()
	taskID := seedCodenameTask(t, a, "并入测试")
	task, _ := a.taskOf(taskID)
	store := a.dossier.(*memActionDossierStore)
	store.mu.Lock()
	store.lanes[taskID] = append(store.lanes[taskID], ActionLane{Owner: task.Owner, TaskID: taskID, LaneKey: "closed", Status: "done"}, ActionLane{Owner: task.Owner, TaskID: taskID, LaneKey: "dropped", Status: "dropped"})
	for i := 0; i < 12; i++ {
		store.lanes[taskID] = append(store.lanes[taskID], ActionLane{Owner: task.Owner, TaskID: taskID, LaneKey: fmt.Sprintf("open%02d", i), Status: "queued"})
	}
	store.mu.Unlock()
	err := a.validateIntakeMergeTarget(context.Background(), task, "in_self", "lane:不存在", nil)
	var he hintedError
	if !errors.As(err, &he) || he.code != "intake_merge_target_not_found" {
		t.Fatalf("应回 intake_merge_target_not_found，得到 %v", err)
	}
	for _, want := range []string{"lane:", "intake:", "todo:", "criterion:", "robin:", "action:"} {
		if !strings.Contains(he.hint, want) {
			t.Fatalf("hint 应列出六种写法，缺 %q：%s", want, he.hint)
		}
	}
	if strings.Contains(he.hint, "closed") || strings.Contains(he.hint, "dropped") || !strings.Contains(he.hint, "open00") || strings.Contains(he.hint, "open10") || !strings.Contains(he.hint, "另有 3 条") {
		t.Fatalf("unexpected open lanes: %s", he.hint)
	}
}

type failIntakeTargetStore struct {
	ActionDossierStore
	target string
	fail   bool
}

func (s *failIntakeTargetStore) WriteActionRecord(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	if in.Record.TaskID == s.target && in.Record.Kind == "intake" && s.fail {
		s.fail = false
		return ActionWorkRecord{}, errors.New("target_unavailable")
	}
	return s.ActionDossierStore.WriteActionRecord(ctx, in)
}

func intakeMergeRig(t *testing.T) (*App, AgentTask, AgentTask, ActionWorkRecord, agentCredential) {
	t.Helper()
	a := newTestApp()
	ctx := context.Background()
	srcID := seedCodenameTask(t, a, "源行动")
	targetHead, err := a.createActionDraft(ctx, "userA", userActor, createDraftInput{Codename: "目标行动", Brief: "目标", Goal: "# 目标\n合并插单"})
	if err != nil {
		t.Fatal(err)
	}
	src, _ := a.taskOf(srcID)
	target, _ := a.taskOf(targetHead.ID)
	c := agentCredential{Owner: "userA", ID: "remote-owner", Scopes: agentScopes}
	raw, _ := json.Marshal(recordIntakeArgs{dossierTarget: dossierTarget{ActionID: srcID}, Text: "需要跟进的问题", Source: intakeSource{Kind: "external", Ref: "test:source"}, IdempotencyKey: "record-source"})
	result, err := a.recordIntake(ctx, c, raw)
	if err != nil {
		t.Fatal(err)
	}
	rec, ok := result.(ActionWorkRecord)
	if !ok {
		t.Fatalf("intake receipt: %T", result)
	}
	return a, src, target, rec, c
}

func mergeArgs(src, target string, rec ActionWorkRecord, version int, reason, key string) json.RawMessage {
	raw, _ := json.Marshal(triageIntakeArgs{dossierTarget: dossierTarget{ActionID: src}, IntakeID: rec.ID, ExpectedVersion: version, Triage: intakeTriage{State: "merged", MergedInto: "action:" + target, Reason: reason}, IdempotencyKey: key})
	return raw
}

func TestCrossActionMergeSourceConflictCreatesNoTarget(t *testing.T) {
	a, src, target, rec, c := intakeMergeRig(t)
	_, err := a.triageIntake(context.Background(), c, mergeArgs(src.ID, target.ID, rec, rec.Version+1, "并入目标", "triage-conflict"))
	if !errors.Is(err, errDossierConflict) {
		t.Fatalf("expected source version conflict, got %v", err)
	}
	rows, err := a.dossier.ListActionRecords(context.Background(), "userA", target.ID, "intake")
	if err != nil || len(rows) != 0 {
		t.Fatalf("orphan target after source conflict: %+v %v", rows, err)
	}
}

func TestCrossActionMergeRecoversTargetAfterSourceCommit(t *testing.T) {
	a, src, target, rec, c := intakeMergeRig(t)
	ctx := context.Background()
	store := &failIntakeTargetStore{ActionDossierStore: a.dossier, target: target.ID, fail: true}
	a.dossier = store
	_, err := a.triageIntake(ctx, c, mergeArgs(src.ID, target.ID, rec, rec.Version, "先记源", "triage-recover"))
	if err == nil {
		t.Fatal("injected target failure not reached")
	}
	saved, ok, err := a.dossier.GetActionRecord(ctx, "userA", src.ID, "intake", rec.ID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	var intake actionIntake
	if err := json.Unmarshal(saved.Data, &intake); err != nil {
		t.Fatal(err)
	}
	if intake.Triage.State != "merged" || intake.Triage.MergedInto != mergedActionIntakeRef(target.ID, rec.ID) {
		t.Fatalf("source lacks durable destination: %+v", intake)
	}
	// A new retry reason/key repairs the same semantic merge; it does not create another target.
	if _, err := a.triageIntake(ctx, c, mergeArgs(src.ID, target.ID, rec, rec.Version, "重试补建", "triage-recover-new-reason")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.triageIntake(ctx, c, mergeArgs(src.ID, target.ID, rec, rec.Version, "再次重试", "triage-recover-third")); err != nil {
		t.Fatal(err)
	}
	rows, err := a.dossier.ListActionRecords(ctx, "userA", target.ID, "intake")
	if err != nil || len(rows) != 1 {
		t.Fatalf("target not exactly once: %+v %v", rows, err)
	}
	var merged actionIntake
	if err := json.Unmarshal(rows[0].Data, &merged); err != nil {
		t.Fatal(err)
	}
	if merged.Text != "需要跟进的问题" || merged.Source.Ref != "action:"+src.ID+"/intake:"+rec.ID {
		t.Fatalf("target source changed: %+v", merged)
	}
}

func TestIntakeMergeRejectsOwnActionAndReturnsFormats(t *testing.T) {
	a, src, _, rec, _ := intakeMergeRig(t)
	for _, target := range []string{"action:" + src.ID, "intake:" + rec.ID} {
		err := a.validateIntakeMergeTarget(context.Background(), src, rec.ID, target, nil)
		var he hintedError
		if !errors.As(err, &he) || he.code != "intake_merge_into_self" || !strings.Contains(he.hint, "不能并进自己，请改用 lane:<路>") {
			t.Fatalf("self merge %s: %v", target, err)
		}
	}
	err := a.validateIntakeMergeTarget(context.Background(), src, rec.ID, "lane:missing", nil)
	var detail map[string]any
	if json.Unmarshal(toolArgumentDetail(err), &detail) != nil {
		t.Fatalf("missing structured detail: %s", toolArgumentDetail(err))
	}
	formats, ok := detail["validFormats"].([]any)
	if !ok || len(formats) != 6 {
		t.Fatalf("missing structured formats: %s", toolArgumentDetail(err))
	}
}

func TestTriageMergedIntoTargets(t *testing.T) {
	for _, kind := range []string{"todo", "criterion", "bare_lane"} {
		t.Run(kind, func(t *testing.T) {
			a, src, _, rec, caller := intakeMergeRig(t)
			ctx := context.Background()
			target := "J"
			switch kind {
			case "todo":
				todo, ok, err := upsertTodoForTest(ctx, a.dossier, ActionTodo{Owner: "userA", TaskID: src.ID, Body: "真实待办目标", Who: "user", State: "open", CreatedAt: time.Now(), UpdatedAt: time.Now()})
				if err != nil || !ok {
					t.Fatalf("todo fixture: %+v %v %v", todo, ok, err)
				}
				target = fmt.Sprintf("todo:%d", todo.ID)
			case "criterion":
				result, err := a.dossier.ApplyCriteria(ctx, CriteriaApply{Owner: "userA", TaskID: src.ID, Ops: []CriteriaOp{{Op: criteriaOpAdd, Title: ptrStr("真实判据目标")}}, ByKind: dossierActorUser, Now: time.Now()})
				if err != nil || len(result.Changes) != 1 || result.Changes[0].After == nil {
					t.Fatalf("criterion fixture: %+v %v", result, err)
				}
				target = "criterion:" + result.Changes[0].After.ID
			}
			expectedTarget := target
			if kind == "bare_lane" {
				expectedTarget = "lane:J"
			}
			checkTriageMergeTarget(t, a, src, rec, caller, target, expectedTarget, nil)
		})
	}
}

func checkTriageMergeTarget(t *testing.T, a *App, src AgentTask, rec ActionWorkRecord, caller agentCredential, target, expectedTarget string, expectedErr error) {
	t.Helper()
	ctx := context.Background()
	raw, _ := json.Marshal(triageIntakeArgs{dossierTarget: dossierTarget{ActionID: src.ID}, IntakeID: rec.ID, ExpectedVersion: rec.Version, Triage: intakeTriage{State: "merged", MergedInto: target, Reason: "已覆盖"}, IdempotencyKey: "triage-target"})
	_, err := a.triageIntake(ctx, caller, raw)
	if expectedErr != nil {
		if !errors.Is(err, expectedErr) {
			t.Fatalf("unavailable Robin: %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	saved, ok, readErr := a.dossier.GetActionRecord(ctx, "userA", src.ID, "intake", rec.ID)
	if readErr != nil || !ok {
		t.Fatal(readErr)
	}
	var intake actionIntake
	if err := json.Unmarshal(saved.Data, &intake); err != nil {
		t.Fatal(err)
	}
	if expectedErr != nil {
		if intake.Triage.State != "pending" || saved.Version != rec.Version {
			t.Fatalf("failed read consumed intake: %+v", intake)
		}
	} else {
		if intake.Triage.State != "merged" || intake.Triage.MergedInto != expectedTarget {
			t.Fatalf("merge target not durable: %+v", intake)
		}
		if _, err := a.triageIntake(ctx, caller, raw); err != nil {
			t.Fatalf("same request replay: %v", err)
		}
		again, _, _ := a.dossier.GetActionRecord(ctx, "userA", src.ID, "intake", rec.ID)
		if again.Version != saved.Version {
			t.Fatal("replay mutated source twice")
		}
	}
}

type intakeProjectFixture struct {
	ext.DisconnectedProjects
	unavailable bool
}

func (f intakeProjectFixture) Milestones(context.Context, string, string, string) ([]ext.ProjectMilestone, error) {
	if f.unavailable {
		return nil, errors.New("fixture project unavailable")
	}
	return []ext.ProjectMilestone{{ID: "m1", Criteria: []ext.ProjectCriterion{{Code: "C1"}}}}, nil
}

func TestIntakeMergeRobinTarget(t *testing.T) {
	for _, kind := range []string{"robin", "unavailable_robin"} {
		t.Run(kind, func(t *testing.T) {
			a, src, _, rec, caller := intakeMergeRig(t)
			unavailable := kind == "unavailable_robin"
			a.projectDocuments = intakeProjectFixture{unavailable: unavailable}
			var expectedErr error
			if unavailable {
				expectedErr = errRobinUnavailable
			}
			const target = "robin:p-kite:m1:C1"
			checkTriageMergeTarget(t, a, src, rec, caller, target, target, expectedErr)
		})
	}
}
