package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// flowVendor stands in for the plugins of an environment: one server and one
// domain. A tool step is named after its risk. Replies go through settleFlowCall.
type flowVendor struct {
	app                      *App
	svc                      mcpService
	tool                     mcpCatalogTool
	sent                     []string
	ip                       string
	lost, unknown, fail, ask string            // step ids
	skew                     time.Duration     // of the release time read back; negative: none
	calls                    map[string]string // the last call id of each step
	release                  int64             // asked for by the last create
	card                     AgentDecision
	asks                     int
}

func (v *flowVendor) call(_ context.Context, run flowRun, _ flowFrozen, step wire.FlowStep, _ []flowRunStep) (opsCall, string, error) {
	call := newOpsCall(run.Owner, "", "", "flow", json.RawMessage(`{}`))
	call.setTool(v.svc, v.tool, json.RawMessage(`{}`))
	call.Risk, call.AddonVersion = step.Tool.Name, "1.0.0"
	return call, "", nil
}

func (v *flowVendor) prepare(ctx context.Context, run flowRun, _ flowFrozen, step wire.FlowStep, callID string) (flowSend, string, error) {
	call, err := v.app.opsCalls().get(ctx, callID)
	if err != nil {
		return flowSend{}, "", err
	}
	if err := v.app.retainAddonOpsArguments(ctx, &call, v.svc, json.RawMessage(`{}`)); err != nil {
		return flowSend{}, "", err
	}
	if step.ID == v.ask { // someone else has to agree first
		v.asks++
		v.card = AgentDecision{ID: opsDecisionPrefix + callID, Owner: run.Owner, Question: "?", Options: []string{"confirm"}, Context: "{}",
			Status: decisionPending, Persistent: true, CreatedAt: time.Now().UTC()}
		err = v.app.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "UPDATE ops_calls SET status='awaiting_confirmation' WHERE id=?", callID); err != nil {
				return err
			}
			return insertOpsDecision(ctx, tx, v.card, callID)
		})
	}
	send := flowSend{argsCT: call.ArgsCT}
	if step.Tool.MaxMinutes > 0 {
		v.release = v.app.flowNow() + int64(step.Tool.MaxMinutes)*time.Minute.Milliseconds()
		send.releaseAt = v.release
	}
	send.send = func(ctx context.Context, _ int64) error {
		v.sent, v.calls[step.ID] = append(v.sent, step.ID), callID
		if step.ID == v.lost {
			return context.DeadlineExceeded // still out: nothing is recorded
		}
		return v.answer(context.WithoutCancel(ctx), callID, step.ID)
	}
	return send, "", err
}

func (v *flowVendor) answer(ctx context.Context, callID, step string) error {
	if step == v.unknown {
		return v.app.settleFlowCall(ctx, callID, nil, http.ErrHandlerTimeout)
	}
	body := gin.H{}
	if step == "boot" {
		body = gin.H{"id": "i-1", "created": []gin.H{{"kind": "server", "id": "i-1"}}}
		if v.skew >= 0 {
			body["releaseAt"] = flowMoment(v.release).Add(v.skew).Format(time.RFC3339)
		}
	}
	v.ip = cmp.Or(map[string]string{"point": "new", "back": "home"}[step], v.ip)
	raw, err := json.Marshal(gin.H{"content": []gin.H{}, "structuredContent": body, "isError": step == v.fail})
	if err != nil {
		return err
	}
	return v.app.settleFlowCall(ctx, callID, raw, nil)
}

func (v *flowVendor) read(context.Context, flowRun, flowFrozen, wire.FlowTool, []flowRunStep) (json.RawMessage, string, error) {
	raw, err := json.Marshal(gin.H{"ip": v.ip, "ok": true})
	return raw, "", err
}

// Stopping, waiting for what left, cleanup and the deadlines, with MySQL.
func flowFinishCases(t *testing.T, app *App, web relaytest.Client, v *flowVendor, plugin func(gin.H, string)) {
	vendor := func(unread bool) { plugin(gin.H{"status": "unknown", "notCreated": !unread}, "") }
	ctx := t.Context()
	mcpCheck.NoError(t, app.flowStore().purgeOwner(ctx, "user-alice"))
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(app)
	app.flow.tools = v
	// Runs tell this conversation how they end.
	db := app.opsCalls().db
	session, _ := app.sessions.Get("s-mcp-fixture")
	mcpCheck.NoError(t, NewMysqlSessionRepo(app.db.(*MySQLStore)).SaveSession(session))
	app.watch, app.deliveries = newWatchService(app, db), newSessionDeliveryStore(db)
	tool := func(id, risk string) wire.FlowStep {
		return wire.FlowStep{ID: id, Kind: wire.FlowStepTool, TimeoutSec: 60, Tool: &wire.FlowTool{Name: risk}}
	}
	boot, release := tool("boot", "cost"), tool("release", "delete")
	boot.Tool.Cap, boot.Tool.MaxMinutes = &wire.Money{AmountMinor: 100, Currency: "CNY"}, 30
	release.Tool.Deletes, release.Tool.Args = &wire.FlowDeletes{Kinds: []string{"server"}, Max: 1}, json.RawMessage(`{"id":{"$from":"boot.id"}}`)
	env := flowTestDefinition("env", boot, tool("point", "write"),
		wire.FlowStep{ID: "open", Kind: wire.FlowStepHold, TimeoutSec: 7200, Hold: &wire.FlowHold{MaxMinutes: 360}})
	env.Kind = wire.FlowKindEnvironment
	env.Always = []wire.FlowStep{tool("flaky", "write"), tool("back", "write"), {ID: "home", Kind: wire.FlowStepCheck, TimeoutSec: 600,
		Check: &wire.FlowCheck{Tool: &wire.FlowTool{}, Path: "ip", Equals: json.RawMessage(`"home"`), EverySec: 10}}, release,
		{ID: "after", Kind: wire.FlowStepCheck, TimeoutSec: 600,
			Check: &wire.FlowCheck{Tool: &wire.FlowTool{}, Path: "ok", Equals: json.RawMessage(`true`), EverySec: 10}}}
	defs := map[string]wire.FlowDefinition{}
	flowTestPlanner(app, defs)

	var id string
	start := func(name string, def wire.FlowDefinition) {
		t.Helper()
		def.Product.ID = name
		defs[name] = def
		text, err := json.Marshal(def)
		mcpCheck.NoError(t, err)
		_, err = app.opsCalls().db.ExecContext(ctx, "REPLACE INTO app_flow_versions (flow_id,version,digest,definition,author,created_at_ms) VALUES (?,1,'d',?,'{}',0)", name, text)
		mcpCheck.NoError(t, err)
		v.sent, v.ip, v.lost, v.unknown, v.fail, v.ask, v.skew, v.calls, v.asks = nil, "home", "", "", "", "", 0, map[string]string{}, 0
		run, err := app.flowRequest(ctx, flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice", SessionID: session.ID}, flowTestRequest(name))
		mcpCheck.NoError(t, err)
		id = run.RunID
		_, err = app.decideFlowRun(ctx, "user-alice", id, "digest-"+name, true)
		mcpCheck.NoError(t, err)
	}
	turn := func(times int) flowRun {
		t.Helper()
		for range times {
			clock.pass(11 * time.Second)
			flowTickOnce(t, app)
		}
		run, _ := flowTestRead(t, app, id)
		return run
	}
	control := func(kind flows.CallerKind, action string) error {
		t.Helper()
		run, _ := flowTestRead(t, app, id)
		_, err := app.flowControl(ctx, flows.Caller{Kind: kind, Owner: "user-alice"}, id, action, run.Rev)
		return err
	}
	told := func() (n int) {
		t.Helper()
		mcpCheck.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM session_hold_wakes WHERE kind='flow' AND ref_id=?", id).Scan(&n))
		return n
	}
	// over is for a run that also paused on the way, and was told each time.
	over := func(run flowRun, state string, sent ...string) {
		t.Helper()
		mcpCheck.Equal(t, state, run.State)
		mcpCheck.NotEqual(t, int64(0), run.FinishedAt)
		mcpCheck.Equal(t, sent, v.sent)
	}
	landed := func(run flowRun, state string, sent ...string) {
		t.Helper()
		if state != wire.FlowRunStopped {
			mcpCheck.Equal(t, 1, told())
		}
		over(run, state, sent...)
	}
	refused := func(code string, kind flows.CallerKind, actions ...string) {
		t.Helper()
		for _, action := range actions {
			mcpCheck.Equal(t, code, fmt.Sprint(control(kind, action)), action)
		}
	}
	again := func(name string) error {
		request := flowTestRequest(name)
		request.IdempotencyKey += "-again"
		_, err := app.flowRequest(ctx, flowWebCaller("user-alice"), request)
		return err
	}

	// A release time that is missing, or over a minute late, ends the run at once.
	for name, skew := range map[string]time.Duration{"unread": -1, "late": 2 * time.Minute} {
		start(name, env)
		v.skew = skew
		run := turn(3)
		landed(run, wire.FlowRunFailed, "boot", "flaky", "back", "release")
		mcpCheck.Equal(t, wire.FlowReasonCheckMismatch, run.Code)
	}

	// Stopped with a write out: cleanup waits for it, so the domain ends at home.
	// The first cleanup step fails and the rest still run.
	start("write-out", env)
	v.lost, v.fail = "point", "flaky"
	turn(2)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	mcpCheck.Equal(t, wire.FlowRunFinishing, turn(2).State)
	mcpCheck.Equal(t, []string{"boot", "point"}, v.sent)
	mcpCheck.NoError(t, v.answer(ctx, v.calls["point"], "point"))
	run := turn(3)
	mcpCheck.Equal(t, []string{wire.FlowRunCleanupFailed, "home"}, []string{run.State, v.ip})
	mcpCheck.Equal(t, []string{"boot", "point", "flaky", "back", "release"}, v.sent)
	// Reading it stands at the cleanup step that went wrong, which no main step counts.
	view, err := app.flowReadRun(ctx, flowWebCaller("user-alice"), id, false)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []any{"flaky", 0}, []any{view.Current.StepID, view.Current.Index})
	mcpCheck.True(t, view.Current.Reason != nil && slices.ContainsFunc(view.Steps, func(s wire.FlowStepView) bool {
		return s.StepID == "flaky" && s.Reason != nil
	}), view.Steps)
	// Only a reader who cannot do it is told that the user can.
	agents, err := app.flowReadRun(ctx, flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, false)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, []bool{false, false, true, true}, []bool{view.NeedsUser, view.Current.NeedsUser, agents.NeedsUser, agents.Current.NeedsUser})
	mcpCheck.Equal(t, wire.FlowErrRunActive, again("write-out").Error())
	mcpCheck.Equal(t, wire.FlowErrUserOnly, control(flows.CallerAgent, wire.FlowActionRetry).Error())
	// Retries on their own stay quiet; failing after the user's retry is told.
	for range 2 {
		clock.pass(flowRetryEvery)
		turn(3)
	}
	mcpCheck.Equal(t, 1, told())
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionRetry))
	turn(3)
	mcpCheck.Equal(t, 2, told())
	v.fail = ""
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionRetry))
	landed(turn(2), wire.FlowRunStopped, "boot", "point", "flaky", "back", "release", "flaky", "flaky", "flaky", "flaky")

	// A check that passes proves a write, never that a release happened.
	start("release-fails", env)
	v.fail = "release"
	turn(2)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	mcpCheck.Equal(t, wire.FlowRunCleanupFailed, turn(4).State)
	v.fail = ""
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionRetry))
	mcpCheck.Equal(t, wire.FlowRunStopped, turn(3).State)

	// A write waiting for another approver is asked for once: its check waits, the
	// release goes on, and the card expires ten minutes after the release time.
	start("back-asks", env)
	v.ask = "back"
	turn(2)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	run = turn(8)
	mcpCheck.Equal(t, []any{wire.FlowRunFinishing, 1}, []any{run.State, v.asks})
	mcpCheck.Equal(t, []string{"boot", "point", "flaky", "release"}, v.sent)
	clock.pass(45 * time.Minute)
	mcpCheck.Equal(t, wire.FlowRunCleanupFailed, turn(6).State)
	clock.pass(flowRetryEvery)
	mcpCheck.Equal(t, []any{wire.FlowRunCleanupFailed, 1, 1}, []any{turn(4).State, v.asks, told()})
	expired, _, err := app.decisions.GetDecision(ctx, "user-alice", v.card.ID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, decisionWithdrawn, expired.Status)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionHandled))

	// A call waiting for another approver is taken back with its card, not waited for.
	start("asking", env)
	v.ask = "point"
	turn(2)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	landed(turn(3), wire.FlowRunStopped, "boot", "flaky", "back", "release")
	card, _, err := app.decisions.GetDecision(ctx, "user-alice", v.card.ID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, decisionWithdrawn, card.Status)

	// Stopped while the server is being created: the late one is released.
	start("boot-out", env)
	v.lost = "boot"
	turn(1)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	turn(2)
	mcpCheck.Equal(t, []string{"boot"}, v.sent)
	mcpCheck.NoError(t, v.answer(ctx, v.calls["boot"], "boot"))
	landed(turn(3), wire.FlowRunStopped, "boot", "flaky", "back", "release")

	// An unknown create holds the slot until the release time has passed and the
	// vendor, once it can be read, has no such server.
	start("unknown", env)
	v.unknown = "boot"
	turn(2)
	vendor(false)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	run = turn(3)
	mcpCheck.Equal(t, []string{wire.FlowRunFinishing, wire.FlowReasonResultUnknown}, []string{run.State, run.Code})
	mcpCheck.Equal(t, wire.FlowErrRunActive, again("unknown").Error())
	vendor(true)
	clock.pass(40 * time.Minute)
	mcpCheck.Equal(t, wire.FlowReasonVendorUnreachable, turn(2).Code)
	vendor(false)
	clock.pass(flowProbeLate)
	landed(turn(2), wire.FlowRunStopped, "boot", "flaky", "back")
	mcpCheck.NoError(t, again("unknown"))

	// Back up only after the release time: straight to cleanup.
	start("outage", env)
	turn(2)
	clock.pass(3 * time.Hour)
	landed(turn(3), wire.FlowRunSucceeded, "boot", "point", "flaky", "back", "release")

	// Retries: an agent has what the step declares, also after a restart; the
	// user has no limit.
	write := tool("point", "write")
	write.Retry = 1
	start("retries", flowTestDefinition("retries", write))
	v.fail = "point"
	turn(2)
	mcpCheck.NoError(t, control(flows.CallerAgent, wire.FlowActionRetry))
	turn(2)
	restarted := NewAppWithDeps(app.cfg, app.log, AppDeps{DB: app.db.(*MySQLStore), SecretBox: app.box})
	run, _ = flowTestRead(t, app, id)
	_, err = restarted.flowControl(ctx, flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}, id, wire.FlowActionRetry, run.Rev)
	mcpCheck.Equal(t, wire.FlowErrUserOnly, err.Error())
	v.fail = ""
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionRetry))
	over(turn(3), wire.FlowRunSucceeded, "point", "point", "point")

	// A create with an unknown result is never made again, also after the
	// vendor said it has no server: the run can only be stopped and cleaned up.
	start("lost-boot", env)
	v.unknown = "boot"
	turn(2)
	vendor(false)
	clock.pass(flowSendWindow + flowProbeSettle)
	turn(2)
	refused(wire.FlowErrActionNotAllowed, flows.CallerWeb, wire.FlowActionRetry, wire.FlowActionApplied, wire.FlowActionNotApplied)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	turn(3) // the last check has been read before the clock jumps
	clock.pass(40 * time.Minute)
	over(turn(3), wire.FlowRunStopped, "boot", "flaky", "back")

	// Ending the hold early closes an environment as a success.
	start("early", env)
	turn(3)
	mcpCheck.NoError(t, control(flows.CallerAgent, wire.FlowActionEndHold))
	landed(turn(6), wire.FlowRunSucceeded, "boot", "point", "flaky", "back", "release")

	// An unknown write is the user's to judge, once the engine had an answer read
	// after the call could no longer be on its way. No answer is not one.
	start("unsure", flowTestDefinition("unsure", tool("point", "write")))
	v.unknown = "point"
	turn(2)
	clock.pass(flowProbeSettle)
	turn(2)
	refused(wire.FlowErrActionNotAllowed, flows.CallerWeb, wire.FlowActionApplied)
	plugin(gin.H{}, "timeout")
	clock.pass(flowSendWindow)
	turn(2)
	refused(wire.FlowErrActionNotAllowed, flows.CallerWeb, wire.FlowActionRetry, wire.FlowActionApplied, wire.FlowActionNotApplied)
	vendor(false)
	clock.pass(flowProbeEvery)
	turn(2)
	refused(wire.FlowErrActionNotAllowed, flows.CallerWeb, wire.FlowActionRetry)
	refused(wire.FlowErrUserOnly, flows.CallerAgent, wire.FlowActionApplied, wire.FlowActionNotApplied)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionNotApplied))
	turn(20) // made again, unknown again, and looked up once it cannot be on its way
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionApplied))
	over(turn(2), wire.FlowRunSucceeded, "point", "point")

	// Once something was seen to be made it is not made again, and a result a
	// later hold reads cannot be taken as given.
	start("made", flowTestDefinition("made", tool("point", "write"), wire.FlowStep{ID: "watch", Kind: wire.FlowStepHold, TimeoutSec: 600,
		Hold: &wire.FlowHold{MaxMinutes: 5, While: &wire.FlowCheck{Tool: &wire.FlowTool{}, Path: "ok", Equals: json.RawMessage(`{"$from":"point.ok"}`)}}}))
	v.unknown = "point"
	turn(2)
	plugin(gin.H{"status": "unknown", "result": gin.H{"created": []gin.H{{"kind": "server", "id": "a"}}}}, "")
	clock.pass(flowSendWindow + flowProbeSettle)
	turn(2)
	refused(wire.FlowErrActionNotAllowed, flows.CallerWeb, wire.FlowActionRetry, wire.FlowActionApplied, wire.FlowActionNotApplied)
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionStop))
	over(turn(3), wire.FlowRunStopped, "point")

	// An agent only asks to roll back: the run goes on until the user agrees,
	// and a run that ends first takes the card back.
	held := flowTestDefinition("held", tool("point", "write"),
		wire.FlowStep{ID: "open", Kind: wire.FlowStepHold, TimeoutSec: 7200, Hold: &wire.FlowHold{MaxMinutes: 360}})
	held.Undo = []wire.FlowStep{tool("back", "write")}
	asked := func() (AgentDecision, wire.FlowDecision) {
		t.Helper()
		turn(2)
		mcpCheck.NoError(t, control(flows.CallerAgent, wire.FlowActionRequestUndo))
		mcpCheck.Equal(t, wire.FlowErrUserOnly, control(flows.CallerAgent, wire.FlowActionRequestUndo).Error())
		run = turn(2)
		mcpCheck.Equal(t, wire.FlowRunRunning, run.State)
		card, _, err := app.decisions.GetDecision(ctx, "user-alice", run.DecisionID)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, card.Status == decisionPending && card.ExpiresAt != nil, card)
		var answer wire.FlowDecision
		mcpCheck.NoError(t, json.Unmarshal([]byte(card.Context), &answer))
		answer.Approve = true
		return card, answer
	}
	decide := func(answer wire.FlowDecision, status int) {
		t.Helper()
		reply := web.Request(http.MethodPost, "/v1/flow-runs/"+id+"/decide", answer)
		mcpCheck.Equal(t, status, reply.Code, reply.Body.String())
	}
	closed := func(card AgentDecision, status string) {
		t.Helper()
		got, _, err := app.decisions.GetDecision(ctx, "user-alice", card.ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, status, got.Status)
	}
	start("agreed", held)
	card, answer := asked()
	decide(answer, http.StatusOK)
	decide(answer, http.StatusOK)
	closed(card, decisionAnswered)
	over(turn(3), wire.FlowRunUndone, "point", "back")
	start("ends-first", held)
	card, answer = asked()
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionEndHold))
	landed(turn(3), wire.FlowRunSucceeded, "point")
	closed(card, decisionWithdrawn)
	decide(answer, http.StatusConflict)

	// Unanswered, the card runs out and the run is left as it was.
	long := flowTestDefinition("long", wire.FlowStep{ID: "wait", Kind: wire.FlowStepCheck, TimeoutSec: 200000,
		Check: &wire.FlowCheck{Tool: &wire.FlowTool{}, Path: "ip", Equals: json.RawMessage(`"never"`)}})
	long.Limits.Minutes, long.Undo = 3000, held.Undo
	start("unanswered", long)
	card, answer = asked()
	clock.pass(flowUndoTTL)
	mcpCheck.Equal(t, wire.FlowRunRunning, turn(2).State)
	closed(card, decisionExpired)
	decide(answer, http.StatusConflict)
	// The user's own request needs no card.
	mcpCheck.NoError(t, control(flows.CallerWeb, wire.FlowActionRequestUndo))
	over(turn(3), wire.FlowRunUndone) // nothing was changed, so nothing to undo
}
