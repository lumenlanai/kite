package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/tokcount"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type staleBriefFixture struct {
	ActionDossierStore
	changed bool
}

func TestDispatchLaneCoverageReceiptListsEachProblem(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	dc.initialDeliveryCap = true
	id := seedCodenameTask(t, a, "覆盖回执")
	bindResumeScale(t, a, id, "p_scale", "m_bound", 20)
	criteria := seedResumeScale(t, a, id)
	if len(criteria) == 0 {
		t.Fatal("fixture has no local criteria")
	}
	call := func(name string, args map[string]any) (any, error) {
		t.Helper()
		args["actionId"] = id
		raw, _ := json.Marshal(args)
		return a.agentToolCall(ctx, localSessionAgent("userA", "sLead"), name, raw)
	}
	if _, err := call(sessiontools.PutActionDoc, map[string]any{"path": "任务单/K.md", "content": "覆盖校验"}); err != nil {
		t.Fatal(err)
	}
	head := func() AgentTask {
		t.Helper()
		task, err := a.loadCodenameTask(ctx, "userA", id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	declare := func(lane map[string]any) error {
		_, err := call(sessiontools.UpdateActionDossier, map[string]any{"expectedRevision": head().DossierRev,
			"ops": []any{map[string]any{"op": "upsert_lane", "lane": lane}}})
		return err
	}
	revision := head().DossierRev
	update := map[string]any{"expectedRevision": revision + 1, "ops": []any{map[string]any{"op": "set_brief", "text": "覆盖回执修订号"}}}
	_, err := call(sessiontools.UpdateActionDossier, update)
	var ahead struct {
		Revision uint64 `json:"dossierRevision"`
		Example  map[string]any
	}
	if err == nil || json.Unmarshal(toolArgumentDetail(err), &ahead) != nil || ahead.Revision != revision || ahead.Example == nil {
		t.Fatalf("revision repair: %s (%v)", toolArgumentDetail(err), err)
	}
	if _, err := call(sessiontools.UpdateActionDossier, ahead.Example); err != nil {
		t.Fatalf("copy revision example: %v", err)
	}

	misplaced := map[string]any{"actionId": id, "laneKey": "EXAMPLE", "title": "声明示例",
		"brief": map[string]any{"path": "任务单/K.md"}, "covers": []LaneCover{{Kind: "local_criterion", Code: criteria[0].ID}}, "idempotencyKey": "dispatch-misplaced"}
	raw, _ := json.Marshal(misplaced)
	_, _, _, err = a.prepareToolArguments(ctx, sessiontools.DossierTools(), sessiontools.DispatchLane, "userA", "session:sLead", "sLead", raw, false)
	var repair struct {
		ExampleTool string
		Example     map[string]any
	}
	if err == nil || json.Unmarshal(toolArgumentDetail(err), &repair) != nil || repair.ExampleTool != sessiontools.UpdateActionDossier ||
		repair.Example["expectedRevision"] != float64(head().DossierRev) {
		t.Fatalf("dispatch repair: %s (%v)", toolArgumentDetail(err), err)
	}
	if _, err := call(repair.ExampleTool, repair.Example); err != nil {
		t.Fatalf("copy dispatch example: %v", err)
	}
	laneExample, found, err := a.dossier.GetLane(ctx, "userA", id, "EXAMPLE")
	if err != nil || !found || laneExample.Title != "声明示例" || laneExample.BriefDoc != "任务单/K.md" || len(laneExample.Contract.Covers) != 1 {
		t.Fatalf("dispatch example didn't preserve values: %+v %v", laneExample, err)
	}
	delete(misplaced, "laneKey")
	raw, _ = json.Marshal(misplaced)
	_, _, _, err = a.prepareToolArguments(ctx, sessiontools.DossierTools(), sessiontools.DispatchLane, "userA", "session:sLead", "sLead", raw, false)
	repair.Example = nil
	if err == nil || json.Unmarshal(toolArgumentDetail(err), &repair) != nil {
		t.Fatalf("dispatch without lane: %v", err)
	}
	if _, err := call(repair.ExampleTool, repair.Example); err != nil {
		t.Fatalf("copy dispatch example without lane: %v", err)
	}
	if _, found, err := a.dossier.GetLane(ctx, "userA", id, "LANE_KEY"); err != nil || !found {
		t.Fatalf("placeholder lane: %v %v", found, err)
	}
	_, english, _ := strings.Cut(agenttext.T(agenttext.EN, "tool.dispatch_lane.example", sessiontools.DossierPathParams()), sessiontools.PutActionDoc+" ")
	english, _, _ = strings.Cut(english, "\n")
	var briefWrite map[string]any
	if err := json.Unmarshal([]byte(english), &briefWrite); err != nil {
		t.Fatalf("English example %q: %v", english, err)
	}
	brief, err := call(sessiontools.PutActionDoc, briefWrite)
	if err != nil || brief.(map[string]any)["doc"].(actionFileView).Kind != docKindBrief {
		t.Fatalf("copy English brief example: %+v %v", brief, err)
	}
	written, err := call(sessiontools.UpdateActionDossier, map[string]any{"expectedRevision": head().DossierRev,
		"ops": []any{map[string]any{"op": "upsert_lane", "lane": map[string]any{"laneKey": "WARN", "title": "缺覆盖示例", "briefDoc": "任务单/K.md"}}}})
	if err != nil {
		t.Fatal(err)
	}
	warnings, _ := written.(map[string]any)["warnings"].([]*laneCoverageError)
	if len(warnings) != 1 || warnings[0].Code != "lane_coverage_required" || warnings[0].UpsertExample == nil {
		t.Fatalf("missing covers warning: %+v", written)
	}
	if _, err := call(sessiontools.UpdateActionDossier, warnings[0].UpsertExample); err != nil {
		t.Fatalf("copy covers example: %v", err)
	}

	for _, bad := range []struct {
		lane          map[string]any
		suffix, issue string
		allowed       []string
	}{
		{map[string]any{"laneKey": "K", "covers": []LaneCover{{Kind: "local_criterion", Code: "x", EvidenceStage: "merge"}}}, ".evidenceStage", "not_allowed_for_kind", nil},
		{map[string]any{"laneKey": "K\nX"}, ".laneKey", "pattern", nil},
		{map[string]any{"laneKey": "K", "status": "flying"}, ".status", "enum", []string{"planned", "queued", "dispatched", "rework", "blocked", "running", "delivered", "in_review", "done", "dropped"}},
	} {
		err := declare(bad.lane)
		var detail struct {
			Problems []struct {
				Path, Issue string
				Allowed     []string
			}
		}
		if err == nil || err.Error() != "invalid_arguments" || json.Unmarshal(toolArgumentDetail(err), &detail) != nil ||
			len(detail.Problems) != 1 || !strings.HasSuffix(detail.Problems[0].Path, bad.suffix) || detail.Problems[0].Issue != bad.issue {
			t.Fatalf("semantic error for %s: %v %s", bad.suffix, err, toolArgumentDetail(err))
		}
		if bad.allowed != nil {
			slices.Sort(detail.Problems[0].Allowed)
			slices.Sort(bad.allowed)
			if !slices.Equal(detail.Problems[0].Allowed, bad.allowed) {
				t.Fatalf("allowed statuses: %v", detail.Problems[0].Allowed)
			}
		}
	}
	covers := []LaneCover{
		{Kind: "support", Reason: "配合"},
		{Kind: "support", LaneKey: "K", Reason: "配合"},
		{Kind: "local_criterion", Code: "AGY-1"},
		{Kind: "robin_criterion", ProjectID: "p_scale", MilestoneID: "m_missing", Code: "C1"},
		{Kind: "robin_criterion", ProjectID: "p_scale", Code: "C1"},
	}
	lane := map[string]any{"laneKey": "K", "title": "覆盖检查", "briefDoc": "任务单/K.md", "covers": covers}
	if err := declare(lane); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"laneKey": "K", "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "coverage-bad"}
	_, err = call(sessiontools.DispatchLane, args)
	var detail struct {
		Problems      []laneCoverageProblem
		Candidates    laneCoverCandidates
		BoundProjects []laneBoundProject
		BindExample   struct {
			Arguments struct {
				ExpectedRevision uint64
				Binding          ActionBinding
			}
		}
	}
	if err == nil || err.Error() != "lane_coverage_out_of_scope" || json.Unmarshal(toolArgumentDetail(err), &detail) != nil ||
		len(detail.BoundProjects) != 1 || detail.BoundProjects[0].ProjectID != "p_scale" || !slices.Equal(detail.BoundProjects[0].MilestoneIDs, []string{"m_bound"}) || strings.Contains(mcpErrorText(err), "<nil>") ||
		len(detail.Problems) != len(covers) || !strings.Contains(mcpErrorText(err), "第 3 条覆盖（local_criterion）") {
		t.Fatalf("coverage failure: %v %s %s", err, toolArgumentDetail(err), mcpErrorText(err))
	}
	for i, issue := range []string{"support_lane_missing", "support_lane_self", "local_criterion_not_found", "robin_milestone_not_bound", "robin_milestone_missing"} {
		p := detail.Problems[i]
		if p.Index == nil || *p.Index != i || p.Issue != issue {
			t.Fatalf("problem %d: %+v, want %s", i, p, issue)
		}
	}
	binding := detail.BindExample.Arguments
	if len(detail.Candidates.LocalCriteria) == 0 || !strings.HasPrefix(detail.Candidates.LocalCriteria[0]["id"], "c_") ||
		binding.ExpectedRevision != head().DossierRev || len(binding.Binding.Projects) != 1 ||
		binding.Binding.Projects[0].RobinProjectID != "p_scale" ||
		!slices.Equal(binding.Binding.Projects[0].MilestoneIDs, []string{"m_bound", "m_missing"}) {
		t.Fatalf("coverage candidates or binding: %+v", detail)
	}
	argsJSON, _ := json.Marshal(map[string]any{"actionId": id, "expectedRevision": binding.ExpectedRevision, "binding": binding.Binding})
	if _, _, err := checkToolArguments(sessiontools.DossierTools(), sessiontools.BindActionProject, "sLead", argsJSON); err != nil {
		t.Fatalf("binding example cannot be copied into the tool: %v", err)
	}
	_, err = call(sessiontools.AddActionCriteriaRefs, map[string]any{"expectedRevision": head().DossierRev,
		"projectId": "p_scale", "milestoneId": "m_missing", "codes": []string{"C1"}})
	if err == nil || err.Error() != "lane_coverage_out_of_scope" || !strings.Contains(string(toolArgumentDetail(err)), `"field":"milestoneId"`) ||
		!strings.Contains(string(toolArgumentDetail(err)), `"bindExample"`) {
		t.Fatalf("criterion reference detail: %v %s", err, toolArgumentDetail(err))
	}
	// 覆盖没写或写错时，回执给出能照抄的写法：robin 示例取自行动已登记的判据引用。
	wantRobin := LaneCover{Kind: "robin_criterion", ProjectID: "p_scale", MilestoneID: "m_bound", Code: "C1", EvidenceStage: "merge"}
	for _, row := range []struct {
		laneKey, code string
		covers        []LaneCover
	}{
		{"N", "lane_coverage_required", nil},
		{"R", "lane_coverage_unresolved", []LaneCover{{Kind: "robin_criterion", ProjectID: "p_scale", MilestoneID: "m_bound", Code: "C999"}}},
	} {
		declared := map[string]any{"laneKey": row.laneKey, "title": "覆盖示例", "briefDoc": "任务单/K.md"}
		if row.covers != nil {
			declared["covers"] = row.covers
		}
		if err := declare(declared); err != nil {
			t.Fatal(err)
		}
		_, err := call(sessiontools.DispatchLane, map[string]any{"laneKey": row.laneKey, "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "coverage-" + row.laneKey})
		var got struct{ Examples map[string]LaneCover }
		if err == nil || err.Error() != row.code || json.Unmarshal(toolArgumentDetail(err), &got) != nil ||
			got.Examples["robin_criterion"] != wantRobin || !strings.Contains(mcpErrorText(err), "最小正确示例") {
			t.Fatalf("%s examples: %v %s %s", row.laneKey, err, toolArgumentDetail(err), mcpErrorText(err))
		}
		if support := got.Examples["support"]; row.covers == nil && (got.Examples["local_criterion"].Code != criteria[0].ID ||
			support.Kind != "support" || support.LaneKey == "" || support.LaneKey == row.laneKey || support.Reason == "") {
			t.Fatalf("missing coverage should offer every example: %+v", got.Examples)
		}
	}
	lane["covers"] = []LaneCover{{Kind: "support", LaneKey: "J", Reason: "为 J 配合"}, {Kind: "local_criterion", Code: criteria[0].ID}}
	if err := declare(lane); err != nil {
		t.Fatal(err)
	}
	// 用户同意了卡、执行时电脑正在更新；主持的对话随后被更新关掉又自动接回（同一个会话号），会话一度没人主持：
	// 落定事件带凭原卡重试的指引；同一个键再派回放这张卡（结局与指引），不报 not_action_host，也不另发一张；
	// 回到进行中后，在对话里凭接回前发的这张卡重试，能开出成员。
	if err := declare(map[string]any{"laneKey": "R", "title": "重试检查", "briefDoc": "任务单/K.md", "covers": lane["covers"]}); err != nil {
		t.Fatal(err)
	}
	retryArgs := map[string]any{"laneKey": "R", "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "retry-card"}
	first, err := call(sessiontools.DispatchLane, retryArgs)
	cardID, _ := decodeJournalResult(first)["decisionId"].(string)
	if err != nil || !isApprovalRef(cardID) {
		t.Fatalf("dispatch without a grant should ask the user: %v %v", first, err)
	}
	answered, _, err := a.decisions.ResolveDecision(ctx, "userA", cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web", time.Now())
	card, found := a.approvalOf(cardID)
	if err != nil || !found {
		t.Fatalf("approve card: %v %v", err, found)
	}
	a.finishApprovalOutcome(ctx, answered, card, approvalFailure(hintedError{code: "machine_upgrading"}), false)
	events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 500)
	settledHint := ""
	for _, ev := range events {
		if ev.DecisionID == cardID && ev.Kind == sessiontools.EventDecisionSettled {
			settledHint, _ = eventDetail(ev)["hint"].(string)
		}
	}
	if err != nil || !strings.Contains(settledHint, sessiontools.RetryDecision) {
		t.Fatalf("settled event lacks the retry hint: %q %v", settledHint, err)
	}
	a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: "sLead", RunID: "run-after-update", MachineID: "m1", Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, StartedBy: "userA"}))
	a.enterUnhosted(ctx, head())
	if s, _ := a.sessions.Get("sLead"); !s.Running || s.TaskID != id || head().State != actionStateUnhosted {
		t.Fatalf("host was not resumed into an unhosted session: %+v %q", s, head().State)
	}
	replayed, err := call(sessiontools.DispatchLane, retryArgs)
	receipt := decodeJournalResult(replayed)
	outcome, _ := json.Marshal(receipt["outcome"])
	if err != nil || receipt["decisionId"] != cardID || receipt["replayed"] != true || !strings.Contains(fmt.Sprint(receipt["hint"]), sessiontools.RetryDecision) ||
		!strings.Contains(string(outcome), `"code":"machine_upgrading"`) || !strings.Contains(string(outcome), `"retryable":true`) {
		t.Fatalf("same-key dispatch did not replay the card: %v %s %v", receipt, outcome, err)
	}
	if _, again, _ := a.actionGrants.getApproval(ctx, approvalDecisionID("userA", "session:sLead", approvalStartMember+":retry-card#1")); again {
		t.Fatal("same-key dispatch issued a second card")
	}
	a.leaveUnhosted(ctx, head())
	replies := make(chan wire.ActionToolResponse, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-dc.send:
				var start wire.SessionStart
				var reply wire.ActionToolResponse
				if message.json.Type == wire.TypeActionToolResponse && message.json.Decode(&reply) == nil && reply.ReqID == "retry" {
					replies <- reply
					return
				}
				if message.json.Type == wire.TypeSessionStart && message.json.Decode(&start) == nil {
					a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true}))
					a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID}))
				}
			}
		}
	}()
	a.handleActionToolRequest("m1", mustFrame(t, wire.TypeActionToolRequest, wire.ActionToolRequest{ReqID: "retry", SessionID: "sLead", Method: sessiontools.MethodRetryDecision, Arguments: json.RawMessage(`{"decisionId":"` + cardID + `"}`)}))
	select {
	case reply := <-replies:
		if card, _ := a.approvalOf(cardID); reply.ErrorCode != "" || card.Outcome == nil || card.Outcome.Status != "started" {
			t.Fatalf("retry after resume: %+v %+v", reply, card.Outcome)
		}
	case <-ctx.Done():
		t.Fatal("retry after resume got no reply")
	}
	if _, err := a.createActionGrant(ctx, head(), actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"claude"}}, "userA", grantViaWeb, writeGrantReplace); err != nil {
		t.Fatal(err)
	}
	failedID := sessionCommandSessionID("userA", grantedStartKey("sLead", "coverage-failed-start"))
	failed := make(chan error, 1)
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-dc.send:
				if message.json.Type != wire.TypeSessionStart {
					continue
				}
				var start wire.SessionStart
				if message.json.Decode(&start) != nil {
					return
				}
				if start.RequestedSessionID == failedID {
					frame, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{
						SessionID: failedID, RunID: start.RunID, Code: "start_barrier_cancelled",
					})
					if err == nil {
						err = a.applyReliableSessionDone(ctx, TerminalInboxEvent{
							MachineID: "m1", Frame: frame, DeliveryID: "failed-dispatch-done",
						})
					}
					failed <- err
					continue
				}
				started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true})
				a.handleDaemonFrame("m1", started)
				ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
				a.handleDaemonFrame("m1", ready)
				return
			}
		}
	}()
	defer func() { cancel(); <-worker }()
	args["idempotencyKey"] = "coverage-failed-start"
	result, err := call(sessiontools.DispatchLane, args)
	select {
	case doneErr := <-failed:
		if doneErr != nil {
			t.Fatal(doneErr)
		}
	case <-ctx.Done():
		t.Fatal("startup failure did not reach relay")
	}
	reservation, found, loadErr := a.actionGrants.reservationOf(ctx, failedID)
	if loadErr != nil || !found || reservation.State != reservationFenced {
		t.Fatalf("terminal start failure left the member reservation: found=%v state=%q err=%v", found, reservation.State, loadErr)
	}
	if err != nil || decodeJournalResult(result)["status"] != "ended" {
		t.Fatalf("failed startup receipt: %v, %v", result, err)
	}
	args["idempotencyKey"] = "coverage-good"
	result, err = call(sessiontools.DispatchLane, args)
	if err != nil || decodeJournalResult(result)["laneAttached"] != true {
		t.Fatalf("dispatch with valid covers: %v %v", result, err)
	}
	select {
	case <-worker:
	case <-ctx.Done():
		t.Fatal("dispatch did not reach the daemon")
	}
}

func (s *staleBriefFixture) GetDoc(ctx context.Context, owner, taskID, path string, version int) (ActionDoc, bool, error) {
	if !s.changed && path == "任务单/S.md" && version > 0 {
		s.changed = true
		if _, err := s.ActionDossierStore.PutDoc(ctx, ActionDocPut{Owner: owner, TaskID: taskID, Path: path, Kind: docKindOf(path), Content: []byte("主持更新后的正文"), WriterKind: "session", Now: time.Now().UTC()}); err != nil {
			return ActionDoc{}, false, err
		}
	}
	return s.ActionDossierStore.GetDoc(ctx, owner, taskID, path, version)
}

func TestHostDispatchAttachesMatchingRulesToBrief(t *testing.T) {
	budgetSnapshot := newRuleSnapshot("userA")
	for i := 1; i <= 20; i++ {
		budgetSnapshot.Rules = append(budgetSnapshot.Rules, AccountRule{Seq: i, ID: fmt.Sprintf("rule-%d", i), State: ruleStateActive, Scenes: []string{"member"}, OneLine: strings.Repeat("文", 60), Version: 1})
	}
	budgetBlock := renderRulesBlock(budgetSnapshot, ruleTarget{Kind: "lane", Scenes: []string{"member"}}, rulesBlockTokenBudget)
	if budgetBlock.Tokens > rulesBlockTokenBudget || len(budgetBlock.Overflow) == 0 || len(budgetBlock.Items)+len(budgetBlock.Overflow) != 20 {
		t.Fatalf("oversize rules block: %+v", budgetBlock)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	taskID := seedCodenameTask(t, a, "派发守则")
	task, _ := a.taskOf(taskID)
	if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"claude"}}, "userA", grantViaWeb, writeGrantReplace); err != nil {
		t.Fatal(err)
	}
	if err := a.actionGrants.setLimit(ctx, taskID, "userA", 5, "test"); err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "session:sLead", Owner: "userA", Source: "session", Scopes: agentScopes}
	call := func(name string, args any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, caller, name, raw)
	}
	for i, rule := range []struct{ scene, line string }{
		{"merge_ci", "功能分支使用轻量检查"},
		{"ui_copy", "页面词句要让用户看懂"},
		{"host", "主持核对最终交付范围"},
		{"member", "成员提交结果前读回文件"},
	} {
		_, err := call(sessiontools.WriteRule, map[string]any{"oneLine": rule.line, "scenes": []string{rule.scene}, "sources": []map[string]string{{"kind": "action", "id": taskID}}, "idempotencyKey": "rule-" + string(rune('a'+i))})
		if err != nil {
			t.Fatalf("write rule %s: %v", rule.scene, err)
		}
	}
	for _, lane := range []struct{ key, kind, path string }{{"I", "Implement", "任务单/I.md"}, {"U", "ui", "任务单/U.md"}, {"F", "review", "任务单/F.md"}, {"S", "review", "任务单/S.md"}} {
		if _, err := call(sessiontools.PutActionDoc, map[string]any{"actionId": taskID, "path": lane.path, "content": "执行本路任务。"}); err != nil {
			t.Fatalf("write brief: %v", err)
		}
		if lane.key == "I" {
			if _, err := a.dossier.(*memActionDossierStore).finalizeDocs(ctx, "userA", taskID, []string{lane.path}, time.Now()); err != nil {
				t.Fatalf("finalize brief: %v", err)
			}
		}
		current, err := a.loadCodenameTask(ctx, "userA", taskID)
		if err != nil {
			t.Fatal(err)
		}
		op := map[string]any{"op": "upsert_lane", "lane": map[string]any{"laneKey": lane.key, "title": "任务 " + lane.key, "kind": lane.kind, "briefDoc": lane.path, "covers": []map[string]string{{"kind": "support", "laneKey": "J", "reason": "配合现有成员"}}}}
		if _, err := call(sessiontools.UpdateActionDossier, map[string]any{"actionId": taskID, "expectedRevision": current.DossierRev, "ops": []any{op}}); err != nil {
			t.Fatalf("upsert lane: %v", err)
		}
	}
	for _, lane := range []struct{ key, want, absent string }{{"I", "功能分支使用轻量检查", "页面词句要让用户看懂"}, {"U", "页面词句要让用户看懂", "功能分支使用轻量检查"}} {
		preview, err := call(sessiontools.ListRules, map[string]any{"actionId": taskID, "laneKey": lane.key})
		if err != nil {
			t.Fatalf("preview rules %s: %v", lane.key, err)
		}
		encoded, _ := json.Marshal(preview)
		var result struct {
			ForLane struct {
				Text string `json:"text"`
			} `json:"forLane"`
		}
		if json.Unmarshal(encoded, &result) != nil || !strings.Contains(result.ForLane.Text, lane.want) || strings.Contains(result.ForLane.Text, lane.absent) {
			t.Fatalf("wrong preview %s: %s", lane.key, encoded)
		}
	}
	starts := make(chan wire.SessionStart, 2)
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-dc.send:
				if message.json.Type != wire.TypeSessionStart {
					continue
				}
				var start wire.SessionStart
				if message.json.Decode(&start) != nil {
					continue
				}
				started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true})
				a.handleDaemonFrame("m1", started)
				ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
				a.handleDaemonFrame("m1", ready)
				// 两帧处理完才交出：主协程拿到之后会换掉 a.rules / a.dossier，不能和这里的读并发。
				starts <- start
			}
		}
	}()
	defer func() { cancel(); <-worker }()
	for _, lane := range []struct{ key, path, want, absent, other string }{{"I", "任务单/I.md", "功能分支使用轻量检查", "页面词句要让用户看懂", "#2"}, {"U", "任务单/U.md", "页面词句要让用户看懂", "功能分支使用轻量检查", "#1"}} {
		if _, err := call(sessiontools.DispatchLane, map[string]any{"actionId": taskID, "laneKey": lane.key, "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "dispatch-" + lane.key}); err != nil {
			t.Fatalf("dispatch %s: %v", lane.key, err)
		}
		select {
		case start := <-starts:
			doc, found, err := a.dossier.GetDoc(ctx, "userA", taskID, lane.path, 0)
			if err != nil || !found || doc.Version != 2 || !strings.Contains(start.InitialPrompt, "version=2") {
				t.Fatalf("brief/start %s: version=%d found=%v err=%v prompt=%s", lane.key, doc.Version, found, err, start.InitialPrompt)
			}
			text := string(doc.Content)
			if !strings.Contains(text, lane.want) || strings.Contains(text, lane.absent) || strings.Contains(text, "主持核对最终交付范围") || strings.Contains(text, "#3") || !strings.Contains(text, lane.other) || !strings.Contains(text, "成员提交结果前读回文件") || tokcount.Estimate(text) > rulesBlockTokenBudget || (lane.key == "I" && doc.FinalizedAt == nil) {
				t.Fatalf("wrong rules for %s: %s", lane.key, text)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing start for %s", lane.key)
		}
	}
	events, err := a.rules.Events(ctx, "userA", ruleEventInjected)
	if err != nil || len(events) != 4 {
		t.Fatalf("injection events = %d, err=%v", len(events), err)
	}
	// A failed rule store must not prevent dispatch or claim that rules were attached.
	ruleStore := a.rules
	a.rules = nil
	defer func() { a.rules = ruleStore }()
	result, err := call(sessiontools.DispatchLane, map[string]any{"actionId": taskID, "laneKey": "F", "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "dispatch-F"})
	encoded, _ := json.Marshal(result)
	if err != nil || !strings.Contains(string(encoded), "rules_unavailable") {
		t.Fatalf("dispatch with unavailable rules: %s, %v", encoded, err)
	}
	select {
	case start := <-starts:
		doc, found, err := a.dossier.GetDoc(ctx, "userA", taskID, "任务单/F.md", 0)
		if err != nil || !found || doc.Version != 1 || strings.Contains(string(doc.Content), "<!-- kite:rules -->") || !strings.Contains(start.InitialPrompt, "version=1") {
			t.Fatalf("unavailable rules modified brief: %+v found=%v err=%v prompt=%s", doc, found, err, start.InitialPrompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch with unavailable rules did not start")
	}
	a.rules = ruleStore
	originalDossier := a.dossier
	fixture := &staleBriefFixture{ActionDossierStore: originalDossier}
	a.dossier = fixture
	defer func() { a.dossier = originalDossier }()
	_, err = call(sessiontools.DispatchLane, map[string]any{"actionId": taskID, "laneKey": "S", "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "dispatch-S"})
	if err == nil || !strings.Contains(err.Error(), "preview_stale") || !fixture.changed {
		t.Fatalf("stale preview was not rejected: %v", err)
	}
	doc, found, err := originalDossier.GetDoc(ctx, "userA", taskID, "任务单/S.md", 0)
	if err != nil || !found || doc.Version != 2 || string(doc.Content) != "主持更新后的正文" {
		t.Fatalf("host edit was overwritten: %+v found=%v err=%v", doc, found, err)
	}
}

// 派出的 codex 成员首条任务不放在启动参数里，只能在 session.ready 之后由 relay 下发。daemon 紧跟 ready 发出的
// 「应用工具未能全部装载」提示（session.error）可能先于 ready 被处理，此时对话还在准备中——它不能把首条判死。
// 首条最终没送到时，派发者要收到一条提醒。
func TestDispatchLaneCodexInitialDelivery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Run("acp start waits without deadline", func(t *testing.T) {
		const machine, owner = "m-slow-acp", "userA"
		a := newTestApp()
		daemon := seedOwnedMachine(a, owner, machine, "")
		daemon.initialDeliveryCap, daemon.agentACPCap, daemon.runCancelCap = true, true, true
		a.registry.SetDaemonVersion(machine, "v0.50.0", "")
		a.registry.ApplyReportedAgents(machine, []AgentInfo{{Name: "antigravity", Vendor: "antigravity", Installed: true, State: AgentIdle,
			AccountStatus: wire.AgentAccountStatusDetected, RunIDEcho: true,
			Caps: &wire.AgentCaps{ACP: true, Dispatchable: true, Resume: true, Status: "full", PermissionModes: []string{"default"}}}}, MachineScope{})
		web := fakeWebConn(owner, false)
		a.hub.addWeb(web)
		defer a.hub.removeWeb(web)
		base := time.Now().UTC().Truncate(time.Second)
		var elapsed atomic.Int64
		clock := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
		a.deliveries.now, a.sessions.now = clock, clock
		receive := func(dc *wsConn, kind wire.Type, out any) {
			t.Helper()
			deadline := time.After(time.Second)
			for {
				select {
				case msg := <-dc.send:
					if msg.json.Type == kind {
						if err := msg.json.Decode(out); err != nil {
							t.Fatal(err)
						}
						return
					}
				case <-deadline:
					t.Fatalf("missing %s", kind)
				}
			}
		}
		start := func(key string) wire.SessionStart {
			t.Helper()
			a.handleWebCommandCtx(owner, "", "", web, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
				RequestID: key, MachineID: machine, Agent: "antigravity", Workspace: "~/work", Transport: wire.SessionTransportACP,
				InitialPrompt: "first ACP message", InitialDeliveryID: key,
			}))
			var cmd wire.SessionStart
			receive(daemon, wire.TypeSessionStart, &cmd)
			return cmd
		}
		row := func(sid string) sessionDelivery {
			t.Helper()
			initial, err := a.deliveries.initialForSession(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			return initial
		}
		first := start("slow-acp-first")
		elapsed.Store(int64(2 * time.Hour))
		a.retrySessionDeliveryPage(ctx, "")
		for _, job := range a.buildSAJobs() {
			if job.Spec.Name == "session.delivery.unconfirmed" {
				if _, err := job.Run(ctx); err != nil {
					t.Fatal(err)
				}
			}
		}
		if d := row(first.RequestedSessionID); !deliveryPending(d) || d.InitialReadyAt != nil {
			t.Fatalf("initial message expired before startup: %+v", d)
		}
		s, _ := a.sessions.Get(first.RequestedSessionID)
		args, _ := json.Marshal(map[string]string{"sessionId": s.ID})
		out, err := a.sessionToolRead(ctx, owner, sessiontools.Get, args)
		view, _ := out.(map[string]any)
		if err != nil || s.Phase != wire.PhasePreparing || view["state"] != "starting" || view["waitedSeconds"] != int64(7200) {
			t.Fatalf("startup state after two hours: phase=%s view=%v error=%v", s.Phase, view, err)
		}
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: s.ID, RequestID: first.RequestID,
			RunID: first.RunID, MachineID: machine, Agent: first.Agent, Vendor: "antigravity", Workspace: first.Workspace, StartedBy: owner,
			Transport: wire.SessionTransportACP, AwaitReady: true}))
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: s.ID, RequestID: first.RequestID, RunID: first.RunID}))
		var sent wire.TermDeliver
		receive(daemon, wire.TypeTermDeliver, &sent)
		if !sent.Initial || sent.SessionID != s.ID || sent.Text != "first ACP message" {
			t.Fatalf("initial ACP delivery: %+v", sent)
		}
		elapsed.Add(int64(59 * time.Minute))
		a.retrySessionDeliveryPage(ctx, "")
		if d := row(s.ID); !deliveryPending(d) || d.InitialReadyAt == nil || !d.InitialReadyAt.Equal(base.Add(2*time.Hour)) {
			t.Fatalf("initial delivery replay window started at the wrong time: %+v", d)
		}
		second := start("slow-acp-second")
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: second.RequestedSessionID,
			RequestID: second.RequestID, RunID: second.RunID, Code: "agent_exited"}))
		if d := row(second.RequestedSessionID); d.State != "failed" || d.Reason != "agent_exited" {
			t.Fatalf("process exit did not settle the initial delivery: %+v", d)
		}
		third := start("slow-acp-third")
		a.hub.removeDaemon(machine, daemon)
		a.handleWebCommandCtx(owner, "", "", web, mustFrame(t, wire.TypeSessionKill, wire.SessionKill{SessionID: third.RequestedSessionID, RequestID: "user-close"}))
		var receipt wire.SessionKillResult
		receive(web, wire.TypeSessionKillResult, &receipt)
		closed, _ := a.sessions.Get(third.RequestedSessionID)
		if d := row(third.RequestedSessionID); receipt.Status != wire.SessionKillAccepted || closed.EndedAt == nil || d.State != "failed" || d.Reason != "session_ended" {
			t.Fatalf("offline close did not settle the startup: receipt=%+v ended=%v first=%+v", receipt, closed.EndedAt, d)
		}
		ws := openDaemonWS(t, a, machine)
		frames := startDaemonFrameLog(ws)
		writeDaemonFrame(t, ws, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Caps: []string{wire.CapSessionRunCancelV1},
			StartingRuns: []wire.RunningRun{{SessionID: third.RequestedSessionID, RunID: third.RunID}}}))
		var kill wire.SessionKill
		f := frames.wait(t, func(f wire.Frame) bool {
			return f.Type == wire.TypeSessionKill && f.Decode(&kill) == nil && strings.HasPrefix(kill.RequestID, "start-close:")
		}, time.Second)
		if err := f.Decode(&kill); err != nil || kill.SessionID != third.RequestedSessionID || kill.RunID != third.RunID || kill.RunID == "" {
			t.Fatalf("reconnect close: %+v %v", kill, err)
		}
	})
	t.Run("web first message replay", func(t *testing.T) {
		a := newTestApp()
		dc := seedOwnedMachine(a, "userA", "m1", "")
		web := fakeWebConn("userA", false)
		a.hub.addWeb(web)
		defer a.hub.removeWeb(web)
		const raw = "检查 {{kite:machine:m1|测试机}}"
		cmd := wire.SessionStart{RequestID: "same-first-message", MachineID: "m1", Agent: "claude", Workspace: "~/work", InitialPrompt: raw}
		cmd.InitialDeliveryID = cmd.RequestID
		submit := func(cmd wire.SessionStart) {
			a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeSessionStart, cmd))
		}
		receive := func(conn *wsConn, want wire.Type, out any) {
			t.Helper()
			for {
				select {
				case msg := <-conn.send:
					if msg.json.Type == want {
						if err := msg.json.Decode(out); err != nil {
							t.Fatal(err)
						}
						return
					}
				default:
					t.Fatalf("no %s response", want)
				}
			}
		}
		submit(cmd)
		var start wire.SessionStart
		receive(dc, wire.TypeSessionStart, &start)
		sid := sessionCommandSessionID("userA", "web-initial:"+cmd.InitialDeliveryID)
		if start.RequestedSessionID != sid || start.InitialPrompt != "检查 测试机" {
			t.Fatalf("daemon start = %+v", start)
		}
		rows, err := a.deliveries.list(ctx, "userA", sid, true)
		if err != nil || len(rows) != 1 || rows[0].MentionText != raw {
			t.Fatalf("first delivery rows = %+v, %v", rows, err)
		}
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
			SessionID: sid, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: "claude",
			Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true,
		}))
		drain(web)
		drain(dc)
		submit(cmd)
		var replay wire.SessionStarted
		receive(web, wire.TypeSessionStarted, &replay)
		if replay.SessionID != sid || replay.RequestID != cmd.RequestID || len(dc.send) != 0 {
			t.Fatalf("same key did not replay the original session: %+v", replay)
		}

		invalid := cmd
		invalid.RequestID, invalid.InitialDeliveryID = "invalid-mention", "invalid-mention"
		invalid.InitialPrompt = "{{kite:machine:unowned|其他电脑}}"
		submit(invalid)
		var failure wire.SessionError
		receive(web, wire.TypeSessionError, &failure)
		if failure.Code != "invalid_input" || len(dc.send) != 0 {
			t.Fatalf("invalid mention was not rejected: %+v", failure)
		}

		cmd.RequestID, cmd.InitialDeliveryID = "failed-first-message", "failed-first-message"
		submit(cmd)
		receive(dc, wire.TypeSessionStart, &start)
		a.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionError, wire.SessionError{RequestID: start.RequestID, SessionID: start.RequestedSessionID, Code: "start_cancelled"}))
		drain(web)
		drain(dc)
		submit(cmd)
		failure = wire.SessionError{}
		receive(web, wire.TypeSessionError, &failure)
		if failure.Code != "session_ended" || failure.RequestID != cmd.RequestID || len(dc.send) != 0 {
			t.Fatalf("failed start was not replayed: %+v", failure)
		}
	})
	// 网页新建 Claude 对话、首条带一张暂存图：图的落盘路径要等 relay 把暂存件传到机器才知道，
	// 所以正文不随启动参数送入，首条和 codex 一样只能在就绪后由 relay 下发——同一个提示竞态会把它判死，图永远不发。
	t.Run("web claude first message with staged image", func(t *testing.T) {
		pg, err := OpenMySQL(ctx, mysqlDSN(t), zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		defer pg.Close()
		b := newTestApp()
		b.deliveries = newSessionDeliveryStore(pg.db)
		base := time.Now().UTC()
		var elapsed atomic.Int64
		b.deliveries.now = func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
		b.archiveStore = &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
		bdc := seedOwnedMachine(b, "userA", "m1", "")
		bdc.initialDeliveryCap = true
		web := fakeWebConn("userA", false)
		b.hub.addWeb(web)
		image, err := b.atStage(ctx, "userA", "screen.png", "image/png", []byte("\x89PNG fake screenshot"))
		if err != nil {
			t.Fatalf("stage image: %v", err)
		}
		deliveryID := fmt.Sprintf("start-k4-%d", time.Now().UnixNano())
		defer func() {
			_, _ = pg.db.Exec("DELETE FROM staged_attachments WHERE id=?", image.ID)
			_, _ = pg.db.Exec("DELETE FROM session_deliveries WHERE owner=? AND delivery_id=?", "userA", deliveryID)
		}()
		frames := make(chan wire.Frame, 64)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case m := <-bdc.send:
					frames <- m.json
				}
			}
		}()
		sid := ""
		recv := func(want wire.Type, out any) {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case f := <-frames:
					if f.Type == want && f.Decode(out) == nil {
						return
					}
				case <-deadline:
					row, _ := b.deliveries.lookup(ctx, "userA", sid, deliveryID)
					t.Fatalf("relay never sent %s (initial row %+v, web frames %d)", want, row, len(web.send))
				}
			}
		}
		b.handleWebCommand("userA", mustFrame(t, wire.TypeSessionStart, wire.SessionStart{RequestID: deliveryID, MachineID: "m1", Agent: "claude", Workspace: "/home/u/work", InitialPrompt: "看看这张截图", InitialDeliveryID: deliveryID, Attachments: []string{image.ID}}))
		var start wire.SessionStart
		recv(wire.TypeSessionStart, &start)
		sid = start.RequestedSessionID
		if start.InitialPrompt != "" || start.InitialDeliveryID != "" || len(start.Attachments) != 0 {
			t.Fatalf("first message with a staged image must wait for relay delivery: %+v", start)
		}
		// Startup has no fixed limit: while it is still starting, the retry scan
		// keeps the staged image's one-hour lease alive.
		for range 3 {
			elapsed.Add(int64(40 * time.Minute))
			b.retrySessionDeliveryPage(ctx, "")
		}
		var expires time.Time
		if err := pg.db.QueryRowContext(ctx, `SELECT expires_at FROM staged_attachments WHERE id=?`, image.ID).Scan(&expires); err != nil || !expires.After(b.deliveries.timeNow()) {
			t.Fatalf("staged image lease after two hours of startup: %v, %v", expires, err)
		}
		b.sweepATAttachments(ctx, b.deliveries.timeNow())
		b.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: sid, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: "claude", Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true}))
		b.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: sid, Code: "app_mcp_partial", Message: "以下已连接应用的工具未能装载：robin"}))
		if row, err := b.deliveries.lookup(ctx, "userA", sid, deliveryID); err != nil || !deliveryPending(row) {
			t.Fatalf("tool notice before ready settled the first message: %+v %v", row, err)
		}
		b.handleDaemonFrame("m1", mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: sid, RequestID: start.RequestID, RunID: start.RunID}))
		var put wire.FilePutCommit
		recv(wire.TypeFilePutCommit, &put)
		if put.AttachmentSessionID != sid || !strings.HasSuffix(put.RelPath, "screen.png") {
			t.Fatalf("staged image not sent to the session machine: %+v", put)
		}
		b.handleDaemonFrame("m1", mustFrame(t, wire.TypeFilePutResult, wire.FilePutResult{ReqID: put.ReqID, Status: wire.FileStatusOK, RelPath: put.RelPath}))
		var write wire.TermDeliver
		for i := 0; i == 0 || write.Generation == ""; i++ {
			if i == 4 {
				t.Fatalf("first message never carried a turn mark: %+v", write)
			}
			if i > 0 {
				b.noteSessionDelivered("m1", wire.TermDelivered{SessionID: sid, DeliveryID: write.DeliveryID, Outcome: wire.DeliverReady})
			}
			recv(wire.TypeTermDeliver, &write)
		}
		if write.SessionID != sid || !write.Initial || !strings.Contains(write.Text, "看看这张截图") || !strings.Contains(write.Text, "@"+strings.TrimRight(start.Workspace, "/")+"/"+put.RelPath) {
			t.Fatalf("first message did not carry the text and the image path: %+v", write)
		}
	})

	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	dc.initialDeliveryCap = true
	a.registry.ApplyReportedAgents("m1", []AgentInfo{{Name: "codex", Vendor: "codex", Installed: true, State: AgentIdle, AccountStatus: wire.AgentAccountStatusDetected}}, MachineScope{})
	taskID := seedCodenameTask(t, a, "首条送达")
	task, _ := a.taskOf(taskID)
	if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"codex"}}, "userA", grantViaWeb, writeGrantReplace); err != nil {
		t.Fatal(err)
	}
	if err := a.actionGrants.setLimit(ctx, taskID, "userA", 5, "test"); err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "session:sLead", Owner: "userA", Source: "session", Scopes: agentScopes}
	call := func(name string, args any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, caller, name, raw)
	}
	if _, err := call(sessiontools.PutActionDoc, map[string]any{"actionId": taskID, "path": "任务单/K.md", "content": "执行本路任务。"}); err != nil {
		t.Fatalf("write brief: %v", err)
	}
	current, err := a.loadCodenameTask(ctx, "userA", taskID)
	if err != nil {
		t.Fatal(err)
	}
	op := map[string]any{"op": "upsert_lane", "lane": map[string]any{"laneKey": "K", "title": "任务 K", "kind": "Implement", "briefDoc": "任务单/K.md", "covers": []map[string]string{{"kind": "support", "laneKey": "J", "reason": "配合现有成员"}}}}
	if _, err := call(sessiontools.UpdateActionDossier, map[string]any{"actionId": taskID, "expectedRevision": current.DossierRev, "ops": []any{op}}); err != nil {
		t.Fatalf("upsert lane: %v", err)
	}
	starts := make(chan wire.SessionStart, 1)
	delivers := make(chan wire.TermDeliver, 4)
	worker := make(chan struct{})
	go func() {
		defer close(worker)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-dc.send:
				switch message.json.Type {
				case wire.TypeSessionStart:
					var start wire.SessionStart
					if message.json.Decode(&start) != nil {
						continue
					}
					// 生产里的先后：started（等就绪）→ ready → 应用工具降级提示；提示走同步路径，常常先于 ready 生效。
					started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "codex", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true})
					a.handleDaemonFrame("m1", started)
					notice, _ := wire.NewFrame(wire.TypeSessionError, wire.SessionError{SessionID: start.RequestedSessionID, Code: "app_mcp_partial", Message: "以下已连接应用的工具未能装载：robin"})
					a.handleDaemonFrame("m1", notice)
					ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
					a.handleDaemonFrame("m1", ready)
					starts <- start
				case wire.TypeTermDeliver:
					var d wire.TermDeliver
					if message.json.Decode(&d) == nil {
						delivers <- d
					}
				}
			}
		}
	}()
	defer func() { cancel(); <-worker }()
	if _, err := call(sessiontools.DispatchLane, map[string]any{"actionId": taskID, "laneKey": "K", "machineId": "m1", "workspace": "~/work", "agent": "codex", "idempotencyKey": "dispatch-K"}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var start wire.SessionStart
	select {
	case start = <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("codex member was not started")
	}
	if start.InitialDeliveryID == "" || start.InitialPrompt == "" {
		t.Fatalf("initial task not carried as a relay delivery: %+v", start)
	}
	sid := start.RequestedSessionID
	next := func(what string) wire.TermDeliver {
		t.Helper()
		select {
		case d := <-delivers:
			if d.SessionID != sid || !d.Initial || !strings.Contains(d.Text, "任务单/K.md") {
				t.Fatalf("%s: unexpected delivery %+v", what, d)
			}
			return d
		case <-time.After(5 * time.Second):
			initial, _ := a.deliveries.initialForSession(ctx, sid)
			t.Fatalf("%s: initial task never sent to the member (row %+v)", what, initial)
		}
		return wire.TermDeliver{}
	}
	// 就绪后先是不带轮次标记的握手（可能不止一帧），daemon 答「可写」后 relay 才带着轮次标记写入。
	write := next("after ready")
	for i := 0; write.Generation == ""; i++ {
		if i == 3 {
			t.Fatalf("initial write never carried a turn mark: %+v", write)
		}
		a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: sid, DeliveryID: write.DeliveryID, Outcome: wire.DeliverReady, Via: "appserver"})
		write = next("after handshake")
	}
	a.noteSessionDelivered("m1", wire.TermDelivered{SessionID: sid, DeliveryID: write.DeliveryID, Generation: write.Generation, Outcome: wire.DeliverFailed, Reason: "input_unavailable", Via: "appserver"})
	initial, err := a.deliveries.initialForSession(ctx, sid)
	if err != nil || initial.State != "failed" {
		t.Fatalf("initial failure not settled: %+v %v", initial, err)
	}
	events, err := a.agentEvents.ListAgentEvents(ctx, "userA", 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	woke := false
	for _, ev := range events {
		var detail map[string]any
		if ev.Kind != sessiontools.EventSessionDelivery || ev.SessionID != sid || json.Unmarshal(ev.Payload, &detail) != nil {
			continue
		}
		if class, severity := sessiontools.ClassifyEvent(ev.Kind, detail); detail["receipt"] == "failed" && class == sessiontools.ClassDispatcher && severity == sessiontools.SeverityWarn && ev.DispatcherSession == "sLead" {
			woke = true
		}
	}
	if !woke {
		t.Fatalf("host was not woken by the failed initial task: %+v", events)
	}
}

func TestStartSessionStandaloneStaysOutOfCallerAction(t *testing.T) {
	for _, tc := range []struct {
		name, caller string
		standalone   bool
	}{
		{"default_member", "sMember", false},
		{"standalone_member", "sMember", true},
		{"standalone_host", "sLead", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			a := newTestApp()
			dc := seedOwnedMachine(a, "userA", "m1", "")
			id := seedCodenameTask(t, a, "独立核对")
			task, _ := a.taskOf(id)
			if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"claude"}}, "userA", grantViaWeb, writeGrantReplace); err != nil {
				t.Fatal(err)
			}
			// The host must succeed even though the one member slot is occupied.
			if err := a.actionGrants.setLimit(ctx, id, "userA", 1, "test"); err != nil {
				t.Fatal(err)
			}
			loadBefore, err := a.actionLoad(ctx, task, "")
			if err != nil {
				t.Fatal(err)
			}
			worker := make(chan struct{})
			go func() {
				defer close(worker)
				for {
					select {
					case <-ctx.Done():
						return
					case message := <-dc.send:
						if message.json.Type != wire.TypeSessionStart {
							continue
						}
						var start wire.SessionStart
						if message.json.Decode(&start) != nil {
							continue
						}
						started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: "userA", TUI: true, AwaitReady: true})
						a.handleDaemonFrame("m1", started)
						ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
						a.handleDaemonFrame("m1", ready)
					}
				}
			}()
			defer func() { cancel(); <-worker }()
			cred := localSessionAgent("userA", tc.caller)
			call := func(args any) (any, error) {
				raw, _ := json.Marshal(args)
				return a.agentToolCall(ctx, cred, sessiontools.Start, raw)
			}
			if tc.standalone {
				_, err := call(map[string]any{"machineId": "m1", "workspace": "~/work", "agent": "claude", "standalone": true, "lane": "J", "idempotencyKey": "conflict"})
				if err == nil || !strings.Contains(err.Error(), "standalone_lane_conflict") {
					t.Fatalf("lane conflict: %v", err)
				}
				_, err = call(map[string]any{"containerId": "c_missing", "standalone": true, "agent": "claude", "idempotencyKey": "container-conflict"})
				if err == nil || !strings.Contains(err.Error(), "standalone_container_conflict") {
					t.Fatalf("container conflict: %v", err)
				}
			}
			result, err := call(map[string]any{"machineId": "m1", "workspace": "~/work", "agent": "claude", "standalone": tc.standalone, "idempotencyKey": "standalone-start"})
			if err != nil {
				t.Fatal(err)
			}
			m := decodeJournalResult(result)
			sid, _ := m["sessionId"].(string)
			if card, _ := m["decisionId"].(string); card != "" {
				if _, _, err := a.finishDecision(ctx, "userA", card, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
					t.Fatal(err)
				}
				if ap, found := a.approvalOf(card); found && ap.Outcome != nil {
					sid = ap.Outcome.SessionID
				}
				// 发卡时调用方看到的起对话结果是卡上的预览。
				m, _ = m["preview"].(map[string]any)
			}
			child, ok := a.sessions.Get(sid)
			if !ok || !child.Running {
				t.Fatalf("start result: %v", m)
			}
			loadAfter, err := a.actionLoad(ctx, task, "")
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, member := range a.taskSessions(id) {
				if member.ID == sid {
					listed = true
				}
			}
			if tc.standalone {
				if child.TaskID == id || child.TaskID == "" || child.TaskRole != taskRoleMain || listed || loadAfter.Total() != loadBefore.Total() || m["standalone"] != true {
					t.Fatalf("standalone child=%+v result=%v load=%v/%v", child, m, loadBefore, loadAfter)
				}
				if child.DispatchedBySession != tc.caller || a.memberRecipient(nil, child) != tc.caller {
					t.Fatalf("dispatcher lost: %+v", child)
				}
				raw, _ := json.Marshal(map[string]any{"actionId": id, "laneKey": "J", "kind": "report", "payload": map[string]any{"title": "结果"}, "idempotencyKey": "unrelated-review"})
				if _, err := a.submitForReview(ctx, localSessionAgent("userA", sid), raw); err == nil {
					t.Fatal("standalone submitted to caller action")
				}
			} else if child.TaskID != id || child.TaskRole != taskRoleMember || !listed {
				t.Fatalf("child was not listed as a member of the caller action: %+v", child)
			}
		})
	}
}

// 派活被这台电脑的授权范围拒绝时，按稳定码 scope_denied 透出，并说明是智能体还是工作目录不在范围内、
// 允许的取值是什么——不能被收成看不出原因的 request_unavailable。
func TestDispatchLaneScopeDeniedNamesAgentOrWorkspace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := newTestApp()
	scope := MachineScope{Agents: []string{"claude"}, Workspaces: []string{"/home/u/work"}}
	// 与 seedOwnedMachine 同一套在线电脑，只是带上授权范围。
	dc := seedOwnedMachine(a, "userA", "m1", "")
	if ok, err := updateMachineScope(a.authn, "m1", scope); !ok || err != nil {
		t.Fatalf("设置授权范围失败：ok=%v err=%v", ok, err)
	}
	a.registry.Connect("m1", "host-m1", "/home/u/work", []AgentInfo{{Name: "claude", Installed: true, State: AgentIdle, Conversation: &wire.ConvSupport{Vendor: "claude", Version: "2.1.307", Supported: true}}}, scope)
	taskID := seedCodenameTask(t, a, "派活范围")
	task, _ := a.taskOf(taskID)
	if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"claude"}}, "userA", grantViaWeb, writeGrantReplace); err != nil {
		t.Fatal(err)
	}
	if err := a.actionGrants.setLimit(ctx, taskID, "userA", 5, "test"); err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "session:sLead", Owner: "userA", Source: "session", Scopes: agentScopes}
	call := func(name string, args any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, caller, name, raw)
	}
	for _, key := range []string{"A", "W", "C"} {
		path := "任务单/" + key + ".md"
		if _, err := call(sessiontools.PutActionDoc, map[string]any{"actionId": taskID, "path": path, "content": "执行本路任务。"}); err != nil {
			t.Fatalf("write brief: %v", err)
		}
		current, err := a.loadCodenameTask(ctx, "userA", taskID)
		if err != nil {
			t.Fatal(err)
		}
		op := map[string]any{"op": "upsert_lane", "lane": map[string]any{"laneKey": key, "title": "任务 " + key, "kind": "Implement", "briefDoc": path, "covers": []map[string]string{{"kind": "support", "laneKey": "J", "reason": "配合现有成员"}}}}
		if _, err := call(sessiontools.UpdateActionDossier, map[string]any{"actionId": taskID, "expectedRevision": current.DossierRev, "ops": []any{op}}); err != nil {
			t.Fatalf("upsert lane: %v", err)
		}
	}
	for _, tc := range []struct{ lane, agent, workspace, want string }{
		// 行动授权按厂商认 claude-code 与 claude 是同一家，电脑的授权范围只认实例名 claude。
		{"A", "claude-code", "/home/u/work", "允许的智能体：claude"},
		{"W", "claude", "/etc/elsewhere", "允许的工作目录：/home/u/work"},
	} {
		_, err := call(sessiontools.DispatchLane, map[string]any{"actionId": taskID, "laneKey": tc.lane, "machineId": "m1", "workspace": tc.workspace, "agent": tc.agent, "idempotencyKey": "dispatch-" + tc.lane})
		if err == nil {
			t.Fatalf("%s：越出授权范围的派活应被拒绝", tc.lane)
		}
		text := mcpErrorText(err)
		if err.Error() != "scope_denied" || !strings.Contains(text, tc.want) {
			t.Fatalf("%s：应按 scope_denied 透出并说明允许取值，实际 code=%q text=%q", tc.lane, err.Error(), text)
		}
	}
	var customSetFrames int
	t.Run("owner can use a custom agent while agent launches require terminal permission", func(t *testing.T) {
		const customID = "c0123abcd"
		const custom = "custom:" + customID
		request := map[string]any{
			"actionId": taskID, "laneKey": "C", "machineId": "m1",
			"workspace": "/home/u/work", "agent": custom, "idempotencyKey": "dispatch-custom",
		}
		if _, err := call(sessiontools.DispatchLane, request); err == nil || err.Error() != "agent_not_dispatchable" {
			t.Fatalf("custom agent must be unavailable to dispatch, got %v", err)
		}
		for _, initial := range []wire.SessionStart{
			{Agent: custom, StartedBy: "userA", ActionRole: wire.ActionRoleWorker},
			{Agent: custom, StartedBy: "userA", InitialPromptClass: wire.ConvClassDispatch},
		} {
			frame, err := wire.NewFrame(wire.TypeSessionStart, initial)
			if err != nil {
				t.Fatal(err)
			}
			if route := a.routeSessionStart("m1", frame); route.Routed || route.KindCode != "agent_not_dispatchable" {
				t.Fatalf("custom dispatch reached final routing: %+v", route)
			}
		}
		rev := int64(0)
		enabled := true
		dc.workspaceJailCap = true
		a.registry.Connect("m1", "host-m1", "/home/u/work", []AgentInfo{{Name: "claude", Installed: true}}, scope, &rev)
		a.registry.SetShellEnabled("m1", &enabled, true)
		registerCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		registered := make(chan error, 1)
		go func() {
			_, err := a.applyCustomAgentChange(registerCtx, "userA", customAgentChange{
				MachineID: "m1", Key: "register-custom", Op: "upsert", Name: "Aider", Command: []string{"aider"},
			}, auditOrigin{Via: "test"})
			registered <- err
		}()
		select {
		case outbound := <-dc.send:
			var req wire.CustomAgentSet
			if outbound.json.Type != wire.TypeCustomAgentSet || outbound.json.Decode(&req) != nil {
				t.Fatalf("unexpected custom agent registration frame: %s", outbound.json.Type)
			}
			customSetFrames++
			a.handleDaemonFrame("m1", mustFrame(t, wire.TypeCustomAgentResult, wire.CustomAgentResult{RequestID: req.RequestID, OK: true, Rev: 1, ID: customID}))
		case err := <-registered:
			t.Fatalf("registration returned before forwarding: %v", err)
		case <-registerCtx.Done():
			t.Fatal("registration did not reach daemon")
		}
		if err := <-registered; err != nil {
			t.Fatalf("owner registration failed: %v", err)
		}
		rev = 1
		dispatchDaemonFixtureFrame(t, a, "m1", dc, mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{
			CustomAgentsRev: &rev,
			Agents: []wire.AgentInfo{{Name: "claude", Installed: true}, {Name: custom, Tier: "custom", Installed: true,
				Custom: &wire.CustomAgent{ID: customID, Display: "Aider", Argv: []string{"aider"}}}},
		}))
		fleet := a.buildFleetSnapshotFor("userA")
		if !slices.ContainsFunc(fleet.Machines, func(m Machine) bool {
			return m.ID == "m1" && slices.ContainsFunc(m.Agents, func(ag AgentInfo) bool { return ag.Name == custom })
		}) {
			t.Fatal("daemon-reported custom agent absent from owner's fleet")
		}
		frame := mustFrame(t, wire.TypeSessionStart, wire.SessionStart{
			Agent: custom, StartedBy: "userA", Workspace: "/home/u/work", RequestID: "owner-custom-chat",
		})
		if route := a.routeSessionStart("m1", frame); !route.Routed {
			t.Fatalf("owner custom agent launch failed: %+v", route)
		}
		if _, err := call(sessiontools.Start, map[string]any{
			"machineId": "m1", "workspace": "/home/u/work", "agent": custom, "standalone": true, "idempotencyKey": "custom-chat",
		}); err == nil || err.Error() != "agent_shell_not_allowed" {
			t.Fatalf("agent launch without terminal permission: %v", err)
		}
		rows := a.audit.Query(AuditQuery{MachineID: "m1", Kind: AuditShellOpen, Result: "denied", Target: "custom_agent"})
		if len(rows) != 1 {
			t.Fatalf("only the agent launch denial should be audited: %+v", rows)
		}
	})
	var startFrames int
	for _, m := range collectDaemonFrames(dc) {
		switch m.Type {
		case wire.TypeSessionStart:
			startFrames++
		case wire.TypeCustomAgentSet:
			customSetFrames++
		}
	}
	if startFrames != 1 || customSetFrames != 1 {
		t.Fatalf("expected one owner start and registration, got %d starts and %d registrations", startFrames, customSetFrames)
	}
}

func TestDossierFullStillDispatchesMember(t *testing.T) {
	old := dossierBaseBytes
	dossierBaseBytes = 1 << 20
	t.Cleanup(func() { dossierBaseBytes = old })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := newTestApp()
	dc := seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "满档案派成员")
	task, _ := a.taskOf(id)
	if _, err := a.createActionGrant(ctx, task, actionGrantSpec{Machines: []string{"m1"}, Agents: []string{"claude"}}, task.Owner, grantViaWeb, writeGrantReplace); err != nil {
		t.Fatal(err)
	}
	if err := a.actionGrants.setLimit(ctx, id, task.Owner, 5, "test"); err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "session:sLead", Owner: task.Owner, Source: "session", Scopes: agentScopes}
	call := func(tool string, args map[string]any) (any, error) {
		t.Helper()
		if tool != sessiontools.WriteRule {
			args["actionId"] = id
		}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, caller, tool, raw)
	}
	mustCall := func(tool string, args map[string]any) map[string]any {
		t.Helper()
		out, err := call(tool, args)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return out.(map[string]any)
	}
	textBytes := func(size int) string { return strings.Repeat("文", size/3) + strings.Repeat(" ", size%3) }
	put := func(path, content string) map[string]any {
		t.Helper()
		return mustCall(sessiontools.PutActionDoc, map[string]any{"path": path, "content": content})
	}
	expectFull := func(path, content, reason string) {
		t.Helper()
		_, err := call(sessiontools.PutActionDoc, map[string]any{"path": path, "content": content})
		if !strings.Contains(mcpErrorText(err), "dossier_full") || !strings.Contains(mcpErrorText(err), "reason="+reason) ||
			reason == "bytes" && !strings.Contains(mcpErrorText(err), "1.00 MiB") {
			t.Fatalf("%s full reason=%s: %s", path, reason, mcpErrorText(err))
		}
	}
	goal, found, err := a.dossier.GetDoc(ctx, task.Owner, id, "目标.md", 0)
	if err != nil || !found {
		t.Fatalf("goal: found=%t err=%v", found, err)
	}
	put("报告/A/证据/x.bin", textBytes(512<<10))
	put("报告/A/证据/首批日志.txt", textBytes((512<<10)-goal.Size))
	expectFull("报告/A/证据/y.bin", "证据", "bytes")
	write := put("任务单/B.md", "核对目标与证据")
	if !slices.Contains(write["warnings"].([]string), "dossier_near_full") {
		t.Fatalf("missing near-full warning: %v", write)
	}
	if again := put("任务单/B.md", "核对目标与证据"); again["doc"].(actionFileView).Version != 1 {
		t.Fatalf("identical write created another version: %v", again)
	}
	mustCall(sessiontools.UpdateActionDossier, map[string]any{"expectedRevision": write["dossierRevision"],
		"ops": []map[string]any{{"op": "set_goal", "text": "# 新目标\n满档案时也能更新目标"}}})
	expectFull("报告/A/x.md", "日志\x00字节", "bytes")
	const rule = "成员提交报告前核对目标"
	if _, err := call(sessiontools.WriteRule, map[string]any{"oneLine": rule, "scenes": []string{"member"},
		"sources": []map[string]string{{"kind": "action", "id": id}}, "idempotencyKey": "full-dossier-rule"}); err != nil {
		t.Fatal(err)
	}
	const briefPath = "任务单/C.md"
	brief := put(briefPath, textBytes(512<<10))
	mustCall(sessiontools.UpdateActionDossier, map[string]any{"expectedRevision": brief["dossierRevision"],
		"ops": []map[string]any{{"op": "upsert_lane", "lane": map[string]any{"laneKey": "C", "title": "核对",
			"kind": "Implement", "briefDoc": briefPath, "covers": []map[string]string{{"kind": "support", "laneKey": "J", "reason": "配合现有成员"}}}}}})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case message := <-dc.send:
				if message.json.Type != wire.TypeSessionStart {
					continue
				}
				var start wire.SessionStart
				if message.json.Decode(&start) != nil {
					continue
				}
				started, _ := wire.NewFrame(wire.TypeSessionStarted, wire.SessionStarted{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID, MachineID: "m1", Agent: start.Agent, Vendor: "claude-code", Workspace: start.Workspace, StartedBy: task.Owner, TUI: true, AwaitReady: true})
				a.handleDaemonFrame("m1", started)
				ready, _ := wire.NewFrame(wire.TypeSessionReady, wire.SessionReady{SessionID: start.RequestedSessionID, RequestID: start.RequestID, RunID: start.RunID})
				a.handleDaemonFrame("m1", ready)
				return
			}
		}
	}()
	defer func() { cancel(); <-done }()
	mustCall(sessiontools.DispatchLane, map[string]any{"laneKey": "C", "machineId": "m1", "workspace": "~/work", "agent": "claude", "idempotencyKey": "dispatch-full"})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch did not reach the daemon")
	}
	doc, found, err := a.dossier.GetDoc(ctx, task.Owner, id, briefPath, 0)
	if err != nil || !found || doc.Version != 2 || doc.Size <= 512<<10 || !strings.Contains(string(doc.Content), rule) {
		t.Fatalf("materialized brief: found=%t version=%d size=%d err=%v", found, doc.Version, doc.Size, err)
	}
	retro := put("报告/复盘.md", "待补足的复盘")
	checkRetro := func(wantFull bool) {
		t.Helper()
		gate, err := a.taskEndGate(ctx, task, false)
		if err != nil || slices.Contains(forceGateCodes(gate), endBlockRetroDossierFull) != wantFull {
			t.Fatalf("retro ceiling blocker want %t: %v, %v", wantFull, forceGateCodes(gate), err)
		}
	}
	checkRetro(false)
	used := retro["dossier"].(ext.DossierUsage).UsedBytes
	warned := false
	for i := 0; used < (8<<20)-1024; i++ {
		n := min(int64(512<<10), (8<<20)-1024-used)
		out := put(fmt.Sprintf("报告/归档%d.md", i), textBytes(int(n)))
		used = out["dossier"].(ext.DossierUsage).UsedBytes
		warned = warned || slices.Contains(out["warnings"].([]string), "dossier_essential_large")
	}
	if !warned {
		t.Fatal("essential usage warning missing")
	}
	expectFull("报告/新报告.md", textBytes(2048), "ceiling")
	checkRetro(true)
	lanes, err := a.dossier.ListLanes(ctx, task.Owner, id)
	if err != nil {
		t.Fatal(err)
	}
	for count := len(lanes) + 1; count <= 301; count++ {
		_, err := a.upsertLane(ctx, ActionLane{TaskID: id, Owner: task.Owner, LaneKey: fmt.Sprintf("成员%d", count), Title: "实现", UpdatedAt: time.Now()})
		if count <= 300 && err != nil {
			t.Fatalf("lane %d: %v", count, err)
		}
		var full dossierFullError
		if count == 301 && (!errors.Is(err, errDossierFull) || !errors.As(err, &full) || full.Reason != "lanes") {
			t.Fatalf("lane 301: %#v", err)
		}
	}
}

func TestDossierExpandCardGrantsOnceAndCaps(t *testing.T) {
	old := dossierBaseBytes
	dossierBaseBytes = 1 << 20
	t.Cleanup(func() { dossierBaseBytes = old })
	ctx := t.Context()
	a := newTestApp()
	useTestWebAuthn(a, fixedIdentityAuthn{identity: Identity{Actor: "userA", Kind: credentialWeb}})
	seedOwnedMachine(a, "userA", "m1", "")
	id := seedCodenameTask(t, a, "档案加大")
	host := agentCredential{ID: "session:sLead", Owner: "userA", Source: "session", Scopes: agentScopes}
	member := host
	member.ID = "session:sMember"
	call := func(c agentCredential, tool string, args map[string]any) (any, error) {
		t.Helper()
		args["actionId"] = id
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, c, tool, raw)
	}
	request := func(c agentCredential, wantCode string) (string, ext.DossierUsage) {
		t.Helper()
		out, err := call(c, sessiontools.RequestDossierExpansion, map[string]any{"reason": "补齐演练证据"})
		if wantCode != "" {
			if err == nil || err.Error() != wantCode {
				t.Fatalf("expansion want %s: %v, %v", wantCode, out, err)
			}
			return "", ext.DossierUsage{}
		}
		if err != nil {
			t.Fatal(err)
		}
		result := out.(map[string]any)
		return result["decisionId"].(string), result["dossier"].(ext.DossierUsage)
	}
	put := func(n int, wantFull bool) {
		t.Helper()
		_, err := call(host, sessiontools.PutActionDoc, map[string]any{"path": fmt.Sprintf("证据/演练%d.txt", n), "content": strings.Repeat("文", (450<<10)/3)})
		if wantFull && (err == nil || err.Error() != "dossier_full") || !wantFull && err != nil {
			t.Fatalf("write %d, want full=%t: %s", n, wantFull, mcpErrorText(err))
		}
	}
	router := gin.New()
	web := router.Group("/v1", a.auditContext(), a.webAuth())
	a.installActionCodenameRoutes(web)
	web.GET("/decisions", a.getDecisions)
	web.POST("/decisions/:id/answer", func(c *gin.Context) {
		if c.GetHeader("X-Test-Agent") == "1" {
			c.Set("agentCredential", true)
		}
		a.postDecisionAnswer(c)
	})
	httpCall := func(method, path, body string, status int, agent bool) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer fixture-identity")
		req.Header.Set("Content-Type", "application/json")
		if agent {
			req.Header.Set("X-Test-Agent", "1")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s: HTTP %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	answer := func(id, choice string, status int, agent bool) {
		t.Helper()
		httpCall("POST", "/v1/decisions/"+id+"/answer", fmt.Sprintf(`{"answer":%q}`, choice), status, agent)
	}
	expand := func(next int64, status int) ext.DossierUsage {
		t.Helper()
		raw := httpCall("POST", "/v1/tasks/"+id+"/dossier/expand", fmt.Sprintf(`{"nextLimitBytes":%d}`, next), status, false)
		var out struct {
			Dossier ext.DossierUsage `json:"dossier"`
			Error   string           `json:"error"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || status == 409 && out.Error != "dossier_expand_stale" {
			t.Fatalf("web expansion: %s %v", raw, err)
		}
		return out.Dossier
	}
	request(host, "dossier_expand_not_needed")
	put(1, false)
	put(2, false)
	put(3, true)
	request(member, "not_action_host")
	if raw := httpCall("GET", "/v1/decisions?kind=dossier_expand", "", 200, false); !strings.Contains(string(raw), `"decisions":[]`) {
		t.Fatalf("rejected requests stored cards: %s", raw)
	}
	first, usage := request(host, "")
	if again, _ := request(host, ""); again != first || usage.ExpandDecisionID != first || usage.NextLimitBytes != 2<<20 {
		t.Fatalf("idempotent pending card: first=%s again=%s usage=%+v", first, again, usage)
	}
	answer(first, "dossier_expand.approve", 403, true)
	answer(first, "dossier_expand.cleanup", 200, false)
	second, usage := request(host, "")
	if second == first || usage.LimitBytes != 1<<20 || usage.ExpandDecisionID != second {
		t.Fatalf("cleanup should allow a new pending card at the old limit: %s %+v", second, usage)
	}
	a.sweepDueDecisions(ctx, time.Now().Add(8*24*time.Hour))
	if expired, found, err := a.decisions.GetDecision(ctx, host.Owner, second); err != nil || !found || expired.Status != decisionExpired {
		t.Fatalf("unanswered card did not expire: %+v %v", expired, err)
	}
	third, _ := request(host, "")
	if third == first || third == second {
		t.Fatalf("new request reused resolved card %s", third)
	}
	answer(third, "dossier_expand.approve", 200, false)
	put(3, false)
	put(4, false)
	if usage = expand(3<<20, 200); usage.LimitBytes != 3<<20 || usage.ExpandDecisionID != "" {
		t.Fatalf("web expansion to third tier: %+v", usage)
	}
	var inbox struct {
		Decisions []ext.DecisionView `json:"decisions"`
	}
	raw := httpCall("GET", "/v1/decisions?kind=dossier_expand&status=all", "", 200, false)
	if err := json.Unmarshal(raw, &inbox); err != nil || len(inbox.Decisions) != 4 {
		t.Fatalf("expansion inbox: %s (%v)", raw, err)
	}
	webID := ""
	for _, card := range inbox.Decisions {
		if card.DossierExpand != nil && card.DossierExpand.NextLimitBytes == 3<<20 &&
			card.Status == decisionAnswered && card.AnsweredBy == decisionByUser &&
			card.AnswerCode == "dossier_expand.approve" && card.Asker.Name == "" {
			webID = card.ID
		}
	}
	events, err := a.agentEvents.ListAgentEvents(ctx, host.Owner, 0, 100)
	if err != nil || webID == "" || !slices.ContainsFunc(events, func(event AgentEvent) bool {
		return event.DecisionID == webID && event.Kind == sessiontools.EventDecisionAnswered
	}) {
		t.Fatalf("web expansion missing answered card or decision event: %s, %v", raw, err)
	}
	if stale := expand(3<<20, 409); stale.LimitBytes != 3<<20 {
		t.Fatalf("stale response: %+v", stale)
	}
	put(5, false)
	put(6, false)
	pending, _ := request(host, "")
	expand(4<<20, 200)
	if card, found, err := a.decisions.GetDecision(ctx, host.Owner, pending); err != nil || !found || card.Status != decisionAnswered || card.ResolvedBy != decisionByUser {
		t.Fatalf("web expansion did not reuse the pending card: %+v, %v", card, err)
	}
	request(host, "dossier_expand_at_ceiling")
}
