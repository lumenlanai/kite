package relay

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// botReleaseFails 让收尾里的交还名额出错。
type botReleaseFails struct{ ActionRuntimeRepo }

func (r botReleaseFails) TryAcquireSubjectClaim(ctx context.Context, claim ResourceClaim, now time.Time) (bool, error) {
	return r.ActionRuntimeRepo.(botClaimRepository).TryAcquireSubjectClaim(ctx, claim, now)
}

func (botReleaseFails) ReleaseSubjectClaim(context.Context, string, string) error {
	return errors.New("release failed")
}

// botCancels 取出连接上收到的叫停编号。
func botCancels(dc *wsConn) (ids []string) {
	for _, frame := range collectDaemonFrames(dc) {
		var cancel wire.RemoteAgentCancel
		if frame.Type == wire.TypeRemoteAgentCancel && frame.Decode(&cancel) == nil {
			ids = append(ids, cancel.ReqID)
		}
	}
	return ids
}

type botTestClock struct {
	value atomic.Int64
}

func (c *botTestClock) now() time.Time { return time.UnixMilli(c.value.Load()).UTC() }
func (c *botTestClock) set(t *testing.T, raw string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatal(err)
	}
	c.value.Store(at.UnixMilli())
}

func botTestApp(t *testing.T, raw string) (*App, groupHTTPFixture, *botTestClock, *wsConn) {
	t.Helper()
	a := newTestApp()
	c := new(botTestClock)
	c.set(t, raw)
	a.botClock = c.now
	d := seedOwnedMachine(a, groupTestOwner, "m-bot", "")
	d.botRunCap = true
	a.registry.ApplyReportedAgents("m-bot", []AgentInfo{{
		Name: "claude", Vendor: "claude-code", Installed: true, Caps: &wire.AgentCaps{
			Dispatchable: true,
			Automation:   &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Tools: true, Cost: true},
			AutomationWrite: &wire.AgentAutomationWriteCap{
				Cap: &wire.AgentAutomationCap{Carrier: "oneshot", Files: "write", Tools: true, Cost: true},
			},
		},
	}}, MachineScope{})
	return a, groupHTTPFor(t, a), c, d
}

func botTestCreate(t *testing.T, api groupHTTPFixture, name string, trigger wire.BotTrigger, offline string, limits wire.BotLimits, delivery wire.BotDelivery) wire.BotView {
	t.Helper()
	var bot wire.BotView
	api.json(http.MethodPost, "/v1/bots", botArguments{
		BotView: wire.BotView{Name: name, Brief: "Summarize recent work", Triggers: []wire.BotTrigger{trigger}, MachineID: "m-bot",
			Agent: "claude", Workdir: "/work", Offline: offline, Limits: limits, Deliver: delivery}, IdemKey: name,
	}, &bot)
	if bot.BotID == "" {
		t.Fatal("create automation returned no ID")
	}
	return bot
}

func botTestRuns(t *testing.T, a *App, id string) []botRunRow {
	t.Helper()
	runs, err := a.bots.listRuns(t.Context(), groupTestOwner, id, botRunCursor{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

func botWaitForRun(t *testing.T, a *App, id, want string) botRunRow {
	t.Helper()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for {
		r, err := a.bots.getRun(t.Context(), groupTestOwner, id)
		if err == nil && r.State == want {
			return r
		}
		select {
		case <-deadline.C:
			t.Fatalf("run %s state = %q, want %q (error %v)", id, r.State, want, err)
		case <-poll.C:
		}
	}
}

func TestBotDailyFiresAtAccountLocalTime(t *testing.T) {
	for _, tc := range []struct {
		name, at, before, after, want string
	}{
		{"winter", "08:30", "2026-12-14T16:29:50Z", "2026-12-14T16:30:10Z", "2026-12-14T16:30:00Z"},
		{"summer", "08:30", "2027-03-15T15:29:50Z", "2027-03-15T15:30:10Z", "2027-03-15T15:30:00Z"},
		{"gap", "02:30", "2027-03-14T09:59:50Z", "2027-03-14T10:00:10Z", "2027-03-14T10:00:00Z"},
		{"fold", "01:30", "2027-11-07T08:29:50Z", "2027-11-07T08:30:10Z", "2027-11-07T08:30:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, api, clock, _ := botTestApp(t, tc.before)
			api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "America/Los_Angeles", "source": "user"}, nil)
			a.registry.Disconnect("m-bot")
			b := botTestCreate(t, api, tc.name, wire.BotTrigger{Kind: "daily", Time: tc.at}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
			a.botsTick(t.Context())
			if got := botTestRuns(t, a, b.BotID); len(got) != 0 {
				t.Fatalf("run before due time: %+v", got)
			}
			clock.set(t, tc.after)
			a.botsTick(t.Context())
			a.botsTick(t.Context())
			rows := botTestRuns(t, a, b.BotID)
			if len(rows) != 1 || rows[0].SlotAt == nil || rows[0].SlotAt.Format(time.RFC3339) != tc.want {
				t.Fatalf("run slots = %+v, want %s", rows, tc.want)
			}
		})
	}
	t.Run("change timezone", func(t *testing.T) {
		a, api, clock, _ := botTestApp(t, "2026-12-14T16:00:00Z")
		api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "America/Los_Angeles"}, nil)
		b := botTestCreate(t, api, "timezone", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
		api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Tokyo"}, nil)
		api.json(http.MethodGet, "/v1/bots/"+b.BotID, nil, &b)
		if b.NextAt == nil || b.NextAt.Format(time.RFC3339) != "2026-12-14T23:30:00Z" {
			t.Fatalf("next run after timezone change = %v", b.NextAt)
		}
		clock.set(t, "2026-12-14T16:30:10Z")
		a.botsTick(t.Context())
		if rows := botTestRuns(t, a, b.BotID); len(rows) != 0 {
			t.Fatalf("old timezone still fired: %+v", rows)
		}
	})
	t.Run("move to Los Angeles", func(t *testing.T) {
		a, api, _, _ := botTestApp(t, "2026-12-14T16:00:00Z")
		api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "Asia/Shanghai"}, nil)
		b := botTestCreate(t, api, "nine", wire.BotTrigger{Kind: "daily", Time: "09:00"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
		var saved struct{ Rescheduled, Expired int }
		api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "America/Los_Angeles"}, &saved)
		row, err := a.bots.get(t.Context(), groupTestOwner, b.BotID)
		if err != nil || row.NextAt == nil || row.NextAt.Format(time.RFC3339) != "2026-12-14T17:00:00Z" || saved.Rescheduled != 1 || saved.Expired != 0 {
			t.Fatalf("next run = %v, saved = %+v, err = %v", row.NextAt, saved, err)
		}
	})
}

func TestBotRunStateFlow(t *testing.T) {
	a, api, clock, daemon := botTestApp(t, "2026-12-14T16:00:00Z")
	b := botTestCreate(t, api, "flow", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	// 模型取值超过键的字节上限：入口拒收，不截断。
	tooLong := botArguments{BotView: wire.BotView{Name: "long-model", Brief: "Summarize recent work", Triggers: []wire.BotTrigger{{Kind: "daily", Time: "08:30"}}, MachineID: "m-bot",
		Agent: "claude", Workdir: "/work", Model: strings.Repeat("m", wire.ModelKeyMaxLen+1), Offline: "skip", Deliver: wire.BotDelivery{Notify: true}}, IdemKey: "long-model"}
	if reply := api.request(groupTestOwner, http.MethodPost, "/v1/bots", tooLong); reply.Code != http.StatusBadRequest || !strings.Contains(reply.Body.String(), `"field":"model"`) {
		t.Fatalf("over-long model must be rejected at the door: %d %s", reply.Code, reply.Body.String())
	}
	var try struct{ Run wire.BotRunView }
	tryPath := "/v1/bots/" + b.BotID + "/try"
	api.json(http.MethodPost, tryPath, map[string]string{"idemKey": "success"}, &try)
	id := try.Run.RunID
	if try.Run.State != "queued" {
		t.Fatalf("try state = %s", try.Run.State)
	}
	exchange := func(status, code, text string, cost *float64) {
		t.Helper()
		var request wire.RemoteAgentRequest
		frame := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest)
		if err := frame.Decode(&request); err != nil {
			t.Fatal(err)
		}
		r := botWaitForRun(t, a, id, "running")
		if request.ContextPolicy != "" || request.Workdir != "/work" || request.ToolProfile != wire.ToolProfileBot ||
			!strings.HasPrefix(request.ReqID, "lead_") || request.ReqID != r.ReqID {
			t.Fatalf("request flags or run correlation do not match: %+v", request)
		}
		a.handleDaemonFrame("m-bot", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
			ReqID: request.ReqID, TargetMachineID: "m-bot", Status: status, ErrorCode: code, Result: text, CostUSD: cost,
		}))
	}
	a.botsTick(t.Context())
	cost := 0.0213
	exchange(wire.RemoteStatusOK, "", "NO_REPLY", &cost)
	r := botWaitForRun(t, a, id, "done")
	if r.CostUSDMicros == nil || *r.CostUSDMicros != 21300 || !r.Quiet || len(r.Delivered) != 0 || r.DurationMs <= 0 {
		t.Fatalf("quiet run = %+v", r)
	}
	if err := a.settleBotRun(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	// 一次性运行的「接着问」：新开一条普通会话，首条消息带上要求与结果，会话号写回运行行。
	var follow struct{ SessionID string }
	api.json(http.MethodPost, "/v1/bots/"+b.BotID+"/runs/"+id+"/follow-up", nil, &follow)
	var start wire.SessionStart
	if err := groupAwaitFrame(t, daemon, wire.TypeSessionStart).Decode(&start); err != nil {
		t.Fatal(err)
	}
	followed, err := a.bots.getRun(t.Context(), groupTestOwner, id)
	if err != nil || follow.SessionID == "" || start.RequestedSessionID != follow.SessionID || start.Purpose != "" ||
		!strings.Contains(start.InitialPrompt, "Summarize recent work") || followed.FollowUpSessionID != follow.SessionID {
		t.Fatalf("follow-up = %+v, start = %+v, run = %+v, %v", follow, start, followed, err)
	}
	// 没登录重试也没用：只派一次，原因如实记下。
	api.json(http.MethodPost, tryPath, map[string]string{"idemKey": "signed-out"}, &try)
	id = try.Run.RunID
	a.botsTick(t.Context())
	exchange(wire.RemoteStatusError, wire.RemoteAgentErrorLoginRequired, "", nil)
	if failed := botWaitForRun(t, a, id, "failed"); failed.Attempt != 1 || failed.Reason != "agent_login_required" {
		t.Fatalf("signed-out run = %+v", failed)
	}
	// 电脑上报的能力原样出现在网页和工具两个入口。
	machine, _ := a.registry.Get("m-bot")
	a.registry.ApplyReportedAgents("m-bot", append(slices.Clone(machine.Agents), AgentInfo{Name: "grok", Vendor: "grok", Installed: true, Caps: &wire.AgentCaps{
		Automation: &wire.AgentAutomationCap{Carrier: "oneshot", Files: "readOnly", Cost: true, Model: true, Effort: true},
	}}), MachineScope{})
	type options struct {
		Machines []struct {
			Agents []struct {
				Agent    string
				AgentCap wire.AgentAutomationCap
			}
		}
	}
	var httpOptions, mcpOptions options
	api.json(http.MethodGet, "/v1/bots/options", nil, &httpOptions)
	api.toolOK(sessiontools.BotOptions, map[string]any{}, &mcpOptions)
	for name, got := range map[string]options{"HTTP": httpOptions, "MCP": mcpOptions} {
		if len(got.Machines) != 1 || len(got.Machines[0].Agents) != 2 || got.Machines[0].Agents[1].Agent != "grok" ||
			got.Machines[0].Agents[1].AgentCap.Tools || !got.Machines[0].Agents[1].AgentCap.Cost {
			t.Fatalf("%s options = %+v", name, got)
		}
	}
	api.json(http.MethodPost, tryPath, map[string]string{"idemKey": "retry"}, &try)
	id = try.Run.RunID
	if reply := api.request(groupTestOwner, http.MethodPost, "/v1/bots/"+b.BotID+"/runs/"+id+"/follow-up", nil); reply.Code != http.StatusConflict ||
		!strings.Contains(reply.Body.String(), sessiontools.CodeBotRunNotFinished) {
		t.Fatalf("follow-up before the run finished = %d %s", reply.Code, reply.Body)
	}
	a.botsTick(t.Context())
	cost1, cost2, cost3 := 0.01, 0.02, 0.04
	exchange(wire.RemoteStatusError, wire.RemoteAgentErrorUnreachable, "", &cost1)
	if r := botWaitForRun(t, a, id, "retrying"); r.RetryAt == nil || r.RetryAt.Format(time.RFC3339) != "2026-12-14T16:01:00Z" {
		t.Fatalf("first retry row = %+v", r)
	}
	clock.set(t, "2026-12-14T16:01:00Z")
	a.botsTick(t.Context())
	a.botsTick(t.Context())
	exchange(wire.RemoteStatusError, wire.RemoteAgentErrorProcessFailed, "", &cost2)
	if r := botWaitForRun(t, a, id, "retrying"); r.RetryAt == nil || r.RetryAt.Format(time.RFC3339) != "2026-12-14T16:05:00Z" {
		t.Fatalf("second retry row = %+v", r)
	}
	clock.set(t, "2026-12-14T16:05:00Z")
	a.botsTick(t.Context())
	a.botsTick(t.Context())
	exchange(wire.RemoteStatusError, wire.RemoteAgentErrorProcessFailed, "", &cost3)
	failed := botWaitForRun(t, a, id, "failed")
	if failed.Attempt != 3 || failed.Reason != "process_failed" || failed.CostUSDMicros == nil || *failed.CostUSDMicros != 70000 {
		t.Fatalf("terminal failure = %+v", failed)
	}
	// 断线后同一份结果再报一遍，花费不重复算；本月合计是先前那次加上这三次尝试。
	a.handleDaemonFrame("m-bot", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
		ReqID: failed.ReqID, TargetMachineID: "m-bot", Status: wire.RemoteStatusError,
		ErrorCode: wire.RemoteAgentErrorProcessFailed, CostUSD: &cost3,
	}))
	if err := a.settleBotRun(t.Context(), failed); err != nil {
		t.Fatal(err)
	}
	var spent wire.BotView
	api.json(http.MethodGet, "/v1/bots/"+b.BotID, nil, &spent)
	if again, err := a.bots.getRun(t.Context(), groupTestOwner, id); err != nil || *again.CostUSDMicros != 70000 || spent.MonthUSDMicros != 91300 {
		t.Fatalf("after repeated report: run = %+v, month = %d, %v", again, spent.MonthUSDMicros, err)
	}
	// 打开着的页面收到的那一份与读接口一致：在线、本月花费、最近一次运行都在。
	page := fakeWebConn(groupTestOwner, false)
	page.userWeb, page.botsCap = true, true
	a.hub.addWeb(page)
	api.json(http.MethodPost, "/v1/bots/"+b.BotID+"/pause", nil, nil)
	collectDaemonFrames(page)
	api.json(http.MethodPost, "/v1/bots/"+b.BotID+"/resume", nil, nil)
	var pushed wire.BotEvent
	if err := groupAwaitFrame(t, page, wire.TypeBotEvent).Decode(&pushed); err != nil {
		t.Fatal(err)
	}
	if got := pushed.Bot; got == nil || !got.MachineOnline || got.MonthUSDMicros != 91300 || !got.CostReported || got.LastRun == nil || spent.LastRun == nil || *got.LastRun != *spent.LastRun {
		t.Fatalf("pushed automation = %+v", got)
	}
	path := "/v1/bots/" + b.BotID + "/runs"
	var httpPage, mcpPage struct {
		Items      []wire.BotRunView
		NextBefore string
	}
	api.json(http.MethodGet, path+"?limit=1", nil, &httpPage)
	api.toolOK(sessiontools.BotListRuns, map[string]any{"botId": b.BotID, "limit": 1}, &mcpPage)
	if len(httpPage.Items) != 1 || len(mcpPage.Items) != 1 || httpPage.Items[0].RunID != mcpPage.Items[0].RunID ||
		httpPage.NextBefore == "" || httpPage.NextBefore != mcpPage.NextBefore {
		t.Fatalf("different HTTP/MCP paging: %+v / %+v", httpPage, mcpPage)
	}
	httpJSON, httpErr := json.Marshal(httpPage)
	mcpJSON, mcpErr := json.Marshal(mcpPage)
	if httpErr != nil || mcpErr != nil || string(httpJSON) != string(mcpJSON) {
		t.Fatalf("HTTP and MCP run pages differ:\n%s\n%s", httpJSON, mcpJSON)
	}
	var second struct{ Items []wire.BotRunView }
	api.json(http.MethodGet, path+"?limit=1&before="+httpPage.NextBefore, nil, &second)
	if len(second.Items) != 1 || second.Items[0].RunID == httpPage.Items[0].RunID {
		t.Fatalf("page second row = %+v", second)
	}
	// 本人在网页上保存「能改文件」直接生效；这种运行没跑成不重试：一次请求、一条通知。
	var writer wire.BotView
	api.json(http.MethodPost, "/v1/bots", botArguments{BotView: wire.BotView{Name: "writer", Brief: "Clean up", MachineID: "m-bot", Agent: "claude",
		Workdir: "/work", Files: "write", Triggers: []wire.BotTrigger{{Kind: "daily", Time: "03:00"}}, Deliver: wire.BotDelivery{Notify: true}}, IdemKey: "writer"}, &writer)
	if writer.BotID == "" || writer.Files != "write" || writer.AgentCap == nil || writer.AgentCap.Files != "write" {
		t.Fatalf("web save = %+v", writer)
	}
	lister := a.notifyStore.(notify.TypeSinceLister)
	failures := func() int {
		t.Helper()
		items, err := lister.ListByTypeSince(t.Context(), groupTestOwner, "bot.failed", time.Time{}, 50)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	// 失败状态先落库，通知随后写：等通知到了再数。
	notified := func(before int) int {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for failures() == before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return failures() - before
	}
	// 发请求前读不出任务状态：记成没跑成并通知，不当成用户停了。
	collectDaemonFrames(daemon)
	before := failures()
	api.json(http.MethodPost, tryPath, map[string]string{"idemKey": "unreadable"}, &try)
	unreadable := make(chan struct{})
	a.bots.runReadFault = func(r botRunRow) error {
		if r.RunID != try.Run.RunID || r.ReqID == "" {
			return nil
		}
		a.bots.runReadFault = nil
		close(unreadable)
		return errors.New("store unavailable")
	}
	a.botsTick(t.Context())
	<-unreadable
	if failed := botWaitForRun(t, a, try.Run.RunID, "failed"); failed.Reason == "stopped" {
		t.Fatalf("unreadable run recorded as stopped: %+v", failed)
	}
	if got := notified(before); got != 1 {
		t.Fatalf("unreadable run notifications = %d, want 1", got)
	}
	collectDaemonFrames(daemon)
	before = failures()
	api.json(http.MethodPost, "/v1/bots/"+writer.BotID+"/try", map[string]string{"idemKey": "write-once"}, &try)
	id = try.Run.RunID
	a.botsTick(t.Context())
	exchange(wire.RemoteStatusError, wire.RemoteAgentErrorUnreachable, "", nil)
	if failed := botWaitForRun(t, a, id, "failed"); failed.Attempt != 1 || failed.Files != "write" {
		t.Fatalf("failed write run = %+v", failed)
	}
	clock.set(t, "2026-12-14T16:30:00Z")
	a.botsTick(t.Context())
	a.botsTick(t.Context())
	for _, frame := range collectDaemonFrames(daemon) {
		if frame.Type == wire.TypeRemoteAgentRequest {
			t.Fatal("a failed write run was sent again")
		}
	}
	if got := notified(before); got != 1 {
		t.Fatalf("failure notifications = %d, want 1", got)
	}
	// 电脑上的云鸢较旧、不上报这项能力：任务原样留着，这次按只看跑并记下来。
	machine, _ = a.registry.Get("m-bot")
	old := slices.Clone(machine.Agents)
	old[0].Caps = &wire.AgentCaps{Dispatchable: true, Automation: old[0].Caps.Automation}
	a.registry.ApplyReportedAgents("m-bot", old, MachineScope{})
	api.json(http.MethodPost, "/v1/bots/"+writer.BotID+"/try", map[string]string{"idemKey": "old-daemon"}, &try)
	a.botsTick(t.Context())
	var request wire.RemoteAgentRequest
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&request); err != nil {
		t.Fatal(err)
	}
	if run := botWaitForRun(t, a, try.Run.RunID, "running"); request.PermissionMode != "automation" || run.Files != "readOnly" {
		t.Fatalf("old daemon got mode %q, run %+v", request.PermissionMode, run)
	}
}

// 智能体只凭工具：要一个能改文件的任务 → 用户同意前不存在 → 同意后试跑带可改的权限档 → 暂停停掉它。
func TestBotFileAccessFromAgentTools(t *testing.T) {
	a, api, _, daemon := botTestApp(t, "2026-12-14T16:00:00Z")
	config := map[string]any{"name": "清理临时目录", "brief": "删掉三天没动过的临时文件", "machineId": "m-bot", "agent": "claude",
		"workdir": "/tmp", "files": "write", "triggers": []any{map[string]any{"kind": "daily", "time": "03:00"}},
		"deliver": map[string]any{"notify": true, "decide": false}}
	with := func(extra map[string]any) map[string]any {
		out := maps.Clone(config)
		maps.Copy(out, extra)
		return out
	}
	type receipt struct{ Status, DecisionID, BotID, Files string }
	ask := func(name string, args map[string]any) (got receipt) {
		t.Helper()
		api.toolOK(name, args, &got)
		return got
	}
	list := func() []wire.BotView {
		t.Helper()
		var got struct{ Items []wire.BotView }
		api.toolOK(sessiontools.BotList, map[string]any{}, &got)
		return got.Items
	}
	// A refused argument names the field and what it takes.
	refused := api.tool(groupTestOwner, sessiontools.BotCreate, with(map[string]any{"deliver": map[string]any{"notify": false}}))
	if !refused.IsError || len(refused.Content) == 0 || !strings.Contains(refused.Content[0].Text, "bot_invalid：deliver ") ||
		!strings.Contains(refused.Content[0].Text, "notifyWhen=never") {
		t.Fatalf("refusal = %+v", refused)
	}
	approve := func(id string) *actionApprovalOutcome {
		t.Helper()
		api.json(http.MethodPost, "/v1/decisions/"+id+"/answer", map[string]string{"answer": "approval.approve"}, nil)
		card, found := a.approvalOf(id)
		if !found || card.Outcome == nil {
			t.Fatalf("card %s has no outcome", id)
		}
		return card.Outcome
	}

	// The conversation that asks for an automation can take the request back.
	seedTUISession(t, a, "m-bot", "s-asker", "claude-code")
	collectDaemonFrames(daemon)
	inConversation := func(method string, args any) wire.ActionToolResponse {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		a.handleActionToolRequest("m-bot", mustFrame(t, wire.TypeActionToolRequest,
			wire.ActionToolRequest{ReqID: "ask-" + method, SessionID: "s-asker", Method: method, Arguments: raw}))
		var reply wire.ActionToolResponse
		if err := groupAwaitFrame(t, daemon, wire.TypeActionToolResponse).Decode(&reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	var asked receipt
	if reply := inConversation(sessiontools.BotCreate, with(map[string]any{"idemKey": "taken-back"})); json.Unmarshal(reply.Data, &asked) != nil || asked.DecisionID == "" {
		t.Fatalf("request from a conversation = %+v", reply)
	}
	if reply := inConversation(sessiontools.WithdrawDecision, map[string]any{"decisionId": asked.DecisionID}); reply.ErrorCode != "" {
		t.Fatalf("withdrawing its own request = %+v", reply)
	}

	variant := func(id string) string { // 网页按它选「新建」还是「修改」的问法
		t.Helper()
		decision, found, err := a.decisions.GetDecision(t.Context(), groupTestOwner, id)
		if err != nil || !found || a.decisionViewOf(decision).Approval == nil {
			t.Fatalf("card %s: %v %v", id, found, err)
		}
		return a.decisionViewOf(decision).Approval.Variant
	}

	card := ask(sessiontools.BotCreate, with(map[string]any{"idemKey": "clean"}))
	if card.Status != "user_decision_required" || card.DecisionID == "" || len(list()) != 0 {
		t.Fatalf("saved before the user agreed: %+v %+v", card, list())
	}
	if got := variant(card.DecisionID); got != "create" {
		t.Fatalf("new automation card variant = %q", got)
	}
	if outcome := approve(card.DecisionID); outcome.Status != "applied" {
		t.Fatalf("approval = %+v", outcome)
	}
	bots := list()
	if len(bots) != 1 || bots[0].Files != "write" {
		t.Fatalf("approved automation = %+v", bots)
	}
	bot := bots[0]

	var try struct{ Run wire.BotRunView }
	api.toolOK(sessiontools.BotTry, map[string]any{"botId": bot.BotID, "idemKey": "first"}, &try)
	a.botsTick(t.Context())
	var request wire.RemoteAgentRequest
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&request); err != nil {
		t.Fatal(err)
	}
	if request.PermissionMode != "automationWrite" || request.ToolProfile != wire.ToolProfileBot {
		t.Fatalf("write run request = %+v", request)
	}
	botWaitForRun(t, a, try.Run.RunID, "running")
	api.toolOK(sessiontools.BotPause, map[string]any{"botId": bot.BotID}, nil)
	var cancels []string
	for _, frame := range collectDaemonFrames(daemon) {
		var cancel wire.RemoteAgentCancel
		if frame.Type == wire.TypeRemoteAgentCancel && frame.Decode(&cancel) == nil {
			cancels = append(cancels, cancel.ReqID)
		}
	}
	if !slices.Equal(cancels, []string{request.ReqID}) {
		t.Fatalf("pause sent cancels %v, want exactly %q", cancels, request.ReqID)
	}
	if run := botWaitForRun(t, a, try.Run.RunID, "failed"); run.Reason != "stopped" || run.Files != "write" {
		t.Fatalf("stopped run = %+v", run)
	}
	if failed, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.failed", time.Time{}, 5); err != nil || len(failed) != 0 {
		t.Fatalf("stopping on request notified: %d %v", len(failed), err)
	}
	if err := a.settleBotRun(t.Context(), botWaitForRun(t, a, try.Run.RunID, "failed")); err != nil {
		t.Fatal(err)
	}
	// 暂停只停触发：暂停之后点的试跑照样发到电脑上，任务仍是暂停。
	api.toolOK(sessiontools.BotTry, map[string]any{"botId": bot.BotID, "idemKey": "while-paused"}, &try)
	a.botsTick(t.Context())
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&request); err != nil {
		t.Fatal(err)
	}
	a.handleDaemonFrame("m-bot", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
		ReqID: request.ReqID, TargetMachineID: "m-bot", Status: wire.RemoteStatusOK, Result: "NO_REPLY",
	}))
	if err := a.settleBotRun(t.Context(), botWaitForRun(t, a, try.Run.RunID, "done")); err != nil {
		t.Fatal(err)
	}

	// 改已经能改文件的任务还要过卡；发卡后本人改过，旧卡不生效。
	get := func() (got wire.BotView) {
		t.Helper()
		api.toolOK(sessiontools.BotGet, map[string]any{"botId": bot.BotID}, &got)
		return got
	}
	current := get()
	card = ask(sessiontools.BotUpdate, with(map[string]any{"botId": bot.BotID, "rev": current.Rev, "brief": "把整个目录清空"}))
	if card.DecisionID == "" || get().Brief != current.Brief {
		t.Fatalf("edit applied without consent: %+v", card)
	}
	if got := variant(card.DecisionID); got != "update" {
		t.Fatalf("edit card variant = %q", got)
	}
	mine := current
	mine.Brief = "只删日志"
	api.json(http.MethodPost, "/v1/bots/"+bot.BotID, botArguments{BotView: mine}, nil)
	if outcome := approve(card.DecisionID); outcome.Status != "failed" || outcome.Code != "preview_stale" {
		t.Fatalf("stale approval = %+v", outcome)
	}
	if got := get(); got.Brief != "只删日志" {
		t.Fatalf("stale card overwrote the user's edit: %+v", got)
	}
	// 本人恰好在发卡途中存了一版：卡上是核对过的旧版本，同意后同样按过期处理。
	current = get()
	mine = current
	mine.Brief = "只删缓存"
	a.bots.afterGet = func() {
		a.bots.afterGet = nil
		api.json(http.MethodPost, "/v1/bots/"+bot.BotID, botArguments{BotView: mine}, nil)
	}
	card = ask(sessiontools.BotUpdate, with(map[string]any{"botId": bot.BotID, "rev": current.Rev, "brief": "全部删掉"}))
	if outcome := approve(card.DecisionID); outcome.Status != "failed" || outcome.Code != "preview_stale" || get().Brief != "只删缓存" {
		t.Fatalf("card built during the user's save = %+v, automation %+v", outcome, get())
	}
	// 改回只看不弹卡，直接生效。
	back := ask(sessiontools.BotUpdate, with(map[string]any{"botId": bot.BotID, "rev": get().Rev, "files": "readOnly"}))
	if back.DecisionID != "" || back.Files != "readOnly" || get().Files != "readOnly" {
		t.Fatalf("back to read-only = %+v", back)
	}

	// 保存途中刚开跑一次，保存的内容是换一台电脑：原来那台收到叫停，新电脑收不到。
	next := seedOwnedMachine(a, groupTestOwner, "m-next", "")
	next.botRunCap = true
	machine, _ := a.registry.Get("m-bot")
	a.registry.ApplyReportedAgents("m-next", machine.Agents, MachineScope{})
	path := "/v1/bots/" + bot.BotID
	api.json(http.MethodPost, path+"/resume", nil, nil)
	moved := get()
	moved.Files = "write"
	api.json(http.MethodPost, path, botArguments{BotView: moved}, &moved)
	start := func(dc *wsConn, idem string) (string, string) {
		t.Helper()
		api.json(http.MethodPost, path+"/try", map[string]string{"idemKey": idem}, &try)
		a.botsTick(t.Context())
		var sent wire.RemoteAgentRequest
		if err := groupAwaitFrame(t, dc, wire.TypeRemoteAgentRequest).Decode(&sent); err != nil {
			t.Fatal(err)
		}
		botWaitForRun(t, a, try.Run.RunID, "running")
		return try.Run.RunID, sent.ReqID
	}
	var runID, reqID string
	collectDaemonFrames(daemon)
	a.bots.afterGet = func() {
		a.bots.afterGet = nil
		runID, reqID = start(daemon, "while-saving")
	}
	moved.MachineID = "m-next"
	api.json(http.MethodPost, path, botArguments{BotView: moved}, nil)
	if old, fresh := botCancels(daemon), botCancels(next); !slices.Equal(old, []string{reqID}) || len(fresh) != 0 {
		t.Fatalf("moving computers sent cancels %v to the old one and %v to the new one, want %q", old, fresh, reqID)
	}
	if run := botWaitForRun(t, a, runID, "failed"); run.Reason != "stopped" {
		t.Fatalf("run left on the old computer = %+v", run)
	}

	// 暂停时收尾出错：结果已记成停下，叫停照样发出去，错误照常返回。
	runID, reqID = start(next, "release-fails")
	runtime := a.actionRuntime
	a.actionRuntime = botReleaseFails{runtime}
	reply := api.request(groupTestOwner, http.MethodPost, path+"/pause", nil)
	a.actionRuntime = runtime
	if got := botCancels(next); reply.Code != http.StatusServiceUnavailable || !slices.Equal(got, []string{reqID}) {
		t.Fatalf("pause with a failing cleanup = %d, cancels %v, want %q", reply.Code, got, reqID)
	}
	if run := botWaitForRun(t, a, runID, "failed"); run.Reason != "stopped" {
		t.Fatalf("paused run = %+v", run)
	}
	// 等这次的等待者退出，下一轮才会补做刚才没做完的收尾。
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if _, waiting := a.botWaiters.Load(runID); !waiting {
			break
		}
	}
	a.botsTick(t.Context())

	// 电脑很快重连、旧连接还没被发现断开：发往旧连接的可改运行马上判没跑成。
	api.json(http.MethodPost, path+"/resume", nil, nil)
	runID, _ = start(next, "reconnect")
	conn := openDaemonWS(t, a, "m-next")
	startDaemonFrameLog(conn)
	writeDaemonFrame(t, conn, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: "m-next", Version: "v0.53.0", Workspace: "~/work"}))
	if run := botWaitForRun(t, a, runID, "failed"); run.Reason != "bot_daemon_lost" {
		t.Fatalf("run sent on the replaced connection = %+v", run)
	}
	a.cleanupDaemonDisconnect("m-next", next) // 旧连接这时才被发现断开
	lost := func() int {
		items, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.failed", time.Time{}, 5)
		if err != nil {
			t.Fatal(err)
		}
		return len(items)
	}
	for deadline := time.Now().Add(4 * time.Second); lost() == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := get(); lost() != 1 || got.State != "enabled" {
		t.Fatalf("lost run: %d notifications, automation %+v", lost(), got)
	}

	// 别的电脑发来的委派请求带着权限档也不认：转给目标电脑时两项都空。
	seedOwnedMachine(a, groupTestOwner, "m-other", "")
	a.crossAuthz.AddDelegation(Delegation{Owner: groupTestOwner, ControllerMachine: "m-other", TargetMachine: "m-bot"})
	collectDaemonFrames(daemon)
	a.handleDaemonFrame("m-other", mustFrame(t, wire.TypeRemoteAgentRequest, wire.RemoteAgentRequest{ReqID: "forged", TargetMachineID: "m-bot",
		Agent: "claude", Prompt: "清空磁盘", PermissionMode: "automationWrite", ToolProfile: wire.ToolProfileBot}))
	var forwarded wire.RemoteAgentRequest
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&forwarded); err != nil {
		t.Fatal(err)
	}
	if forwarded.ReqID != "forged" || forwarded.PermissionMode != "" || forwarded.ToolProfile != "" {
		t.Fatalf("forwarded = %+v", forwarded)
	}
}

func TestBotMissedWhenMachineOffline(t *testing.T) {
	a, api, clock, daemon := botTestApp(t, "2026-12-14T08:20:00Z")
	api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "UTC"}, nil)
	catchup := botTestCreate(t, api, "catch up", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "catch_up", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	skip := botTestCreate(t, api, "skip", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	a.registry.Disconnect("m-bot")
	other := seedOwnedMachine(a, groupTestOwner, "another-computer", "")
	clock.set(t, "2026-12-14T08:30:10Z")
	a.botsTick(t.Context())
	for _, b := range []wire.BotView{catchup, skip} {
		rows := botTestRuns(t, a, b.BotID)
		if len(rows) != 1 || rows[0].State != "missed" || rows[0].Reason != "machine_offline" {
			t.Fatalf("offline run = %+v", rows)
		}
	}
	if missed, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.missed", time.Time{}, 20); err != nil || len(missed) != 2 {
		t.Fatalf("missed notifications = %d (%v), want one per automation", len(missed), err)
	}
	for _, connection := range []*wsConn{daemon, other} {
		for _, frame := range collectDaemonFrames(connection) {
			if frame.Type == wire.TypeRemoteAgentRequest {
				t.Fatal("automation dispatched while its configured computer was offline")
			}
		}
	}
	a.botsOnMachineOnline(t.Context(), groupTestOwner, "m-bot")
	a.botsOnMachineOnline(t.Context(), groupTestOwner, "m-bot")
	rows := botTestRuns(t, a, catchup.BotID)
	slots := map[string]string{}
	for _, r := range rows {
		slots[r.Source] = r.SlotKey
	}
	if len(rows) != 2 || slots["catch_up"] != "cu:2026-12-14T08:30:00Z" {
		t.Fatalf("catch-up runs = %+v", rows)
	}
	if rows := botTestRuns(t, a, skip.BotID); len(rows) != 1 {
		t.Fatalf("skip policy caught up: %+v", rows)
	}
	expires := botTestCreate(t, api, "expired catch-up", wire.BotTrigger{Kind: "once", At: "2026-12-14T09:00"}, "catch_up",
		wire.BotLimits{}, wire.BotDelivery{Notify: true})
	clock.set(t, "2026-12-14T09:00:10Z")
	a.botsTick(t.Context())
	clock.set(t, "2026-12-14T21:01:00Z")
	a.botsOnMachineOnline(t.Context(), groupTestOwner, "m-bot")
	if rows := botTestRuns(t, a, expires.BotID); len(rows) != 1 || rows[0].Reason != "missed_too_long" {
		t.Fatalf("expired catch-up = %+v", rows)
	}
}

func TestBotSkipsWhilePreviousRuns(t *testing.T) {
	a, api, clock, _ := botTestApp(t, "2026-12-14T08:20:00Z")
	api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "UTC"}, nil)
	b := botTestCreate(t, api, "busy", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	var try struct{ Run wire.BotRunView }
	path := "/v1/bots/" + b.BotID + "/try"
	api.json(http.MethodPost, path, map[string]string{"idemKey": "active"}, &try)
	if _, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"2026-12-14T08:30:10Z", "2026-12-15T08:30:10Z"} {
		clock.set(t, raw)
		if err := a.dueScheduled(t.Context(), clock.now()); err != nil {
			t.Fatal(err)
		}
	}
	reply := api.request(groupTestOwner, http.MethodPost, path, map[string]string{"idemKey": "try-busy"})
	rows := botTestRuns(t, a, b.BotID)
	if reply.Code != http.StatusConflict || !strings.Contains(reply.Body.String(), "bot_busy") ||
		len(rows) != 2 || rows[0].State != "skipped" || rows[0].Reason != "previous_running" || rows[0].MergedCount != 1 {
		t.Fatalf("busy reply = %d %s, runs = %+v", reply.Code, reply.Body, rows)
	}
	// 上一次占用留下的跳过行不并入下一次占用期间的跳过。
	oldSkip := rows[0]
	active, err := a.bots.getRun(t.Context(), groupTestOwner, try.Run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.finishBotRun(t.Context(), active, "failed", "process_failed", "", nil, nil, clock.now()); err != nil {
		t.Fatal(err)
	}
	api.json(http.MethodPost, path, map[string]string{"idemKey": "active-again"}, &try)
	if _, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"2026-12-16T08:30:10Z", "2026-12-17T08:30:10Z"} {
		clock.set(t, raw)
		if err := a.dueScheduled(t.Context(), clock.now()); err != nil {
			t.Fatal(err)
		}
	}
	var skips []botRunRow
	for _, r := range botTestRuns(t, a, b.BotID) {
		if r.State == "skipped" {
			skips = append(skips, r)
		}
	}
	if len(skips) != 2 || skips[0].RunID == oldSkip.RunID || skips[0].MergedCount != 1 || skips[1].RunID != oldSkip.RunID || skips[1].MergedCount != 1 {
		t.Fatalf("skips across two busy periods = %+v", skips)
	}
}

func TestBotLeaderTakeoverAppliesCatchUpOnce(t *testing.T) {
	a, api, clock, daemon := botTestApp(t, "2026-12-14T08:20:00Z")
	api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "UTC"}, nil)
	b := botTestCreate(t, api, "takeover", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "catch_up", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	late := botTestCreate(t, api, "late", wire.BotTrigger{Kind: "once", At: "2026-12-16T08:55"}, "skip", wire.BotLimits{}, wire.BotDelivery{Notify: true})
	clock.set(t, "2026-12-16T09:00:00Z")
	if err := a.botsOnLeaderStart(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.botsOnLeaderStart(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := botTestRuns(t, a, b.BotID)
	var missed, catchUp int
	for _, r := range rows {
		if r.State == "missed" && r.Reason == "server_paused" && r.MissedCount == 3 {
			missed++
		}
		if r.Source == "catch_up" && r.SlotKey == "cu:2026-12-16T08:30:00Z" {
			catchUp++
		}
	}
	if len(rows) != 2 || missed != 1 || catchUp != 1 {
		t.Fatalf("takeover rows = %+v", rows)
	}
	rows = botTestRuns(t, a, late.BotID)
	if len(rows) != 1 || rows[0].State != "queued" || rows[0].LateMs != 300000 {
		t.Fatalf("late run = %+v", rows)
	}
	var stale struct{ Run wire.BotRunView }
	staleBot := botTestCreate(t, api, "stale", wire.BotTrigger{Kind: "daily", Time: "09:30"}, "skip",
		wire.BotLimits{RunMinutes: 5}, wire.BotDelivery{Notify: true})
	api.json(http.MethodPost, "/v1/bots/"+staleBot.BotID+"/try", map[string]string{"idemKey": "stale"}, &stale)
	bot, err := a.bots.get(t.Context(), groupTestOwner, staleBot.BotID)
	if err != nil {
		t.Fatal(err)
	}
	now := clock.now()
	active, changed, err := a.bots.casRun(t.Context(), groupTestOwner, stale.Run.RunID, "queued", "running", func(r *botRunRow) {
		r.ClaimID, r.StartedAt = "stale-claim", &now
	})
	if err != nil || !changed {
		t.Fatalf("could not seed stale run: %+v %v", active, err)
	}
	if acquired, err := a.acquireBotClaim(t.Context(), bot, active, active.ClaimID, now); err != nil || !acquired {
		t.Fatalf("could not seed stale lease: %v", err)
	}
	if err := a.botsOnLeaderStart(t.Context()); err != nil {
		t.Fatal(err)
	}
	staleRun := botWaitForRun(t, a, active.RunID, "retrying")
	updated, err := a.bots.get(t.Context(), groupTestOwner, staleBot.BotID)
	if err != nil || staleRun.Reason != "bot_daemon_lost" || updated.ActiveRunID != "" {
		t.Fatalf("takeover left stale state: %+v %+v %v", staleRun, updated, err)
	}
	if acquired, err := a.acquireBotClaim(t.Context(), updated, active, "replacement", now); err != nil || !acquired {
		t.Fatalf("stale claim still held: %v", err)
	}
	if err := a.releaseBotClaim(t.Context(), groupTestOwner, "replacement"); err != nil {
		t.Fatal(err)
	}
	// 接管还要：交还排队行已取的名额、结束 ACP 运行的会话、投递中的运行重入后结果卡与通知各一份。
	seed := func(name string, delivery wire.BotDelivery, to string, patch func(*botRunRow)) (botRow, botRunRow) {
		t.Helper()
		view := botTestCreate(t, api, name, wire.BotTrigger{Kind: "daily", Time: "23:30"}, "skip", wire.BotLimits{RunMinutes: 5}, delivery)
		var tried struct{ Run wire.BotRunView }
		api.json(http.MethodPost, "/v1/bots/"+view.BotID+"/try", map[string]string{"idemKey": name}, &tried)
		row, err := a.bots.get(t.Context(), groupTestOwner, view.BotID)
		run, changed, casErr := a.bots.casRun(t.Context(), groupTestOwner, tried.Run.RunID, "queued", to, patch)
		if err != nil || casErr != nil || !changed {
			t.Fatalf("seed %s: %v %v", name, err, casErr)
		}
		return row, run
	}
	claimedBot, claimed := seed("claimed", wire.BotDelivery{Notify: true}, "queued", func(r *botRunRow) { r.ClaimID = "queued-claim" })
	if acquired, err := a.acquireBotClaim(t.Context(), claimedBot, claimed, claimed.ClaimID, now); err != nil || !acquired {
		t.Fatalf("could not seed queued lease: %v", err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: "s-acp-takeover", MachineID: "m-bot", Agent: "claude", StartedBy: groupTestOwner,
		Purpose: wire.SessionPurposeAutomation}); err != nil {
		t.Fatal(err)
	}
	_, acpRun := seed("acp", wire.BotDelivery{Notify: true}, "running", func(r *botRunRow) {
		r.Carrier, r.SessionID, r.StartedAt = "acp", "s-acp-takeover", &now
	})
	_, delivering := seed("delivering", wire.BotDelivery{Decide: true, Notify: true}, "delivering", func(r *botRunRow) { r.Summary = "Takeover result" })
	collectDaemonFrames(daemon)
	for range 2 {
		if err := a.botsOnLeaderStart(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if run, err := a.bots.getRun(t.Context(), groupTestOwner, claimed.RunID); err != nil || run.State != "queued" || run.ClaimID != "" {
		t.Fatalf("queued lease after takeover = %+v %v", run, err)
	}
	if acquired, err := a.acquireBotClaim(t.Context(), claimedBot, claimed, "after-takeover", now); err != nil || !acquired {
		t.Fatalf("queued lease still held after takeover: %v", err)
	}
	killed := 0
	for _, frame := range collectDaemonFrames(daemon) {
		var kill wire.SessionKill
		if frame.Type == wire.TypeSessionKill && frame.Decode(&kill) == nil && kill.SessionID == "s-acp-takeover" {
			killed++
		}
	}
	if run, err := a.bots.getRun(t.Context(), groupTestOwner, acpRun.RunID); err != nil || killed == 0 || run.Reason != "bot_daemon_lost" {
		t.Fatalf("ACP run after takeover = %+v, kill frames %d, %v", run, killed, err)
	}
	if run := botWaitForRun(t, a, delivering.RunID, "done"); len(run.Delivered) != 2 {
		t.Fatalf("delivery receipts after takeover = %+v", run.Delivered)
	}
	decision, ok, err := a.decisions.GetDecision(t.Context(), groupTestOwner, "bk_"+delivering.RunID)
	notices, listErr := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.result", time.Time{}, 10)
	if err != nil || !ok || decision.ID == "" || listErr != nil || len(notices) != 1 {
		t.Fatalf("result card %v/%v, notifications %+v %v", ok, err, notices, listErr)
	}
	// 能改文件的运行接管后直接判没跑成：叫停原电脑上的进程、一条通知、不再发请求。
	// 另起一套应用：上面的场景还占着这台电脑的运行名额。
	a, api, _, daemon = botTestApp(t, "2026-12-16T09:00:00Z")
	writer := botTestCreate(t, api, "takeover write", wire.BotTrigger{Kind: "daily", Time: "09:30"}, "skip",
		wire.BotLimits{RunMinutes: 5}, wire.BotDelivery{Notify: true})
	writer.Files = "write"
	api.json(http.MethodPost, "/v1/bots/"+writer.BotID, botArguments{BotView: writer}, nil)
	api.json(http.MethodPost, "/v1/bots/"+writer.BotID+"/try", map[string]string{"idemKey": "lost"}, &stale)
	// 从真实入口开跑：请求发出去、还没回话时换了服务端。
	a.botsTick(t.Context())
	var sent wire.RemoteAgentRequest
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&sent); err != nil {
		t.Fatal(err)
	}
	botWaitForRun(t, a, stale.Run.RunID, "running")
	collectDaemonFrames(daemon)
	a.botWaiters.Delete(stale.Run.RunID) // 换了服务端进程：没有人在等这次的回话了
	// 接管时收尾出错：叫停不看收尾成败，错误照常返回，收尾下一轮补上。
	runtime := a.actionRuntime
	a.actionRuntime = botReleaseFails{runtime}
	if err := a.botsOnLeaderStart(t.Context()); err == nil {
		t.Fatal("takeover swallowed the cleanup error")
	}
	a.actionRuntime = runtime
	botWaitForRun(t, a, stale.Run.RunID, "failed")
	a.botsTick(t.Context())
	cancels, requests := 0, 0
	for _, frame := range collectDaemonFrames(daemon) {
		var cancel wire.RemoteAgentCancel
		if frame.Type == wire.TypeRemoteAgentCancel && frame.Decode(&cancel) == nil && cancel.ReqID == sent.ReqID {
			cancels++
		}
		var request wire.RemoteAgentRequest
		if frame.Type == wire.TypeRemoteAgentRequest && frame.Decode(&request) == nil {
			requests++
		}
	}
	items, err := a.notifyStore.(notify.TypeSinceLister).ListByTypeSince(t.Context(), groupTestOwner, "bot.failed", time.Time{}, 20)
	if err != nil || cancels != 1 || requests != 0 || len(items) != 1 {
		t.Fatalf("lost write run: cancels %d, requests %d, notifications %d (%v)", cancels, requests, len(items), err)
	}
}

func TestBotSpendLimitsPauseAndNotify(t *testing.T) {
	a, api, clock, daemon := botTestApp(t, "2026-12-29T18:00:00Z")
	api.json(http.MethodPost, "/v1/account/timezone", map[string]string{"tz": "America/Los_Angeles"}, nil)
	b := botTestCreate(t, api, "spend", wire.BotTrigger{Kind: "daily", Time: "08:30"}, "skip",
		wire.BotLimits{MonthUSDMicros: 1000000, RunMinutes: 30}, wire.BotDelivery{Notify: true})
	path := "/v1/bots/" + b.BotID
	for _, idem := range []string{"first", "second"} {
		var try struct{ Run wire.BotRunView }
		api.json(http.MethodPost, path+"/try", map[string]string{"idemKey": idem}, &try)
		r, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
		if err != nil {
			t.Fatal(err)
		}
		cost := int64(600000)
		if err := a.finishBotRun(t.Context(), r, "delivering", "", "NO_REPLY", &cost, nil, clock.now()); err != nil {
			t.Fatal(err)
		}
		if err := a.settleBotRun(t.Context(), botWaitForRun(t, a, r.RunID, "done")); err != nil {
			t.Fatal(err)
		}
	}
	api.json(http.MethodGet, path, nil, &b)
	if b.MonthUSDMicros != 1200000 || b.MonthRuns != 2 || b.State != "paused_limit" || b.PauseKind != "month" ||
		b.ResumeAt == nil || b.ResumeAt.Format(time.RFC3339) != "2027-01-01T08:00:00Z" {
		t.Fatalf("monthly cap = %+v", b)
	}
	clock.set(t, "2026-12-30T16:30:10Z")
	a.botsTick(t.Context())
	if rows := botTestRuns(t, a, b.BotID); len(rows) != 2 {
		t.Fatalf("paused automation ran: %+v", rows)
	}
	clock.set(t, "2027-01-01T08:00:15Z")
	a.botsTick(t.Context())
	api.json(http.MethodGet, path, nil, &b)
	if b.State != "enabled" || b.MonthUSDMicros != 0 || b.MonthRuns != 0 {
		t.Fatalf("new month = %+v", b)
	}
	// 跑满单次时长：失败原因 run_time_cap，自动化按单次超限暂停，通知各一条。
	capped := botTestCreate(t, api, "time cap", wire.BotTrigger{Kind: "daily", Time: "23:30"}, "skip",
		wire.BotLimits{RunMinutes: 30}, wire.BotDelivery{Notify: true})
	var try struct{ Run wire.BotRunView }
	api.json(http.MethodPost, "/v1/bots/"+capped.BotID+"/try", map[string]string{"idemKey": "time-cap"}, &try)
	a.botsTick(t.Context())
	var request wire.RemoteAgentRequest
	if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&request); err != nil {
		t.Fatal(err)
	}
	botWaitForRun(t, a, try.Run.RunID, "running")
	a.handleDaemonFrame("m-bot", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
		ReqID: request.ReqID, TargetMachineID: "m-bot", Status: wire.RemoteStatusError, ErrorCode: wire.RemoteAgentErrorTimeout,
	}))
	if r := botWaitForRun(t, a, try.Run.RunID, "failed"); r.Reason != "run_time_cap" || r.Attempt != 1 {
		t.Fatalf("time-capped run = %+v", r)
	}
	api.json(http.MethodGet, "/v1/bots/"+capped.BotID, nil, &capped)
	if capped.State != "paused_limit" || capped.PauseKind != "run" {
		t.Fatalf("time cap did not pause: %+v", capped)
	}
	// 不报花费的家按次数封顶：第 2 次结算后暂停，第 3 次不再落行。
	counted := botTestCreate(t, api, "by count", wire.BotTrigger{Kind: "daily", Time: "23:45"}, "skip",
		wire.BotLimits{MonthRuns: 2, RunMinutes: 30}, wire.BotDelivery{Notify: true})
	for _, idem := range []string{"count-1", "count-2"} {
		api.json(http.MethodPost, "/v1/bots/"+counted.BotID+"/try", map[string]string{"idemKey": idem}, &try)
		r, _, err := a.bots.casRun(t.Context(), groupTestOwner, try.Run.RunID, "queued", "running", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.finishBotRun(t.Context(), r, "delivering", "", "NO_REPLY", nil, nil, clock.now()); err != nil {
			t.Fatal(err)
		}
		if err := a.settleBotRun(t.Context(), botWaitForRun(t, a, r.RunID, "done")); err != nil {
			t.Fatal(err)
		}
	}
	api.json(http.MethodGet, "/v1/bots/"+counted.BotID, nil, &counted)
	third := api.request(groupTestOwner, http.MethodPost, "/v1/bots/"+counted.BotID+"/try", map[string]string{"idemKey": "count-3"})
	if counted.State != "paused_limit" || counted.PauseKind != "month" || counted.MonthRuns != 2 ||
		!strings.Contains(third.Body.String(), sessiontools.CodeBotPaused) || len(botTestRuns(t, a, counted.BotID)) != 2 {
		t.Fatalf("count cap = %+v, third try %d %s", counted, third.Code, third.Body)
	}
	lister := a.notifyStore.(notify.TypeSinceLister)
	paused, pausedErr := lister.ListByTypeSince(t.Context(), groupTestOwner, "bot.paused", time.Time{}, 20)
	failed, failedErr := lister.ListByTypeSince(t.Context(), groupTestOwner, "bot.failed", time.Time{}, 20)
	if pausedErr != nil || failedErr != nil || len(paused) != 3 || len(failed) != 1 {
		t.Fatalf("pause notifications %d, failure notifications %d (%v %v)", len(paused), len(failed), pausedErr, failedErr)
	}
	// 单次上限同样按各次尝试之和判断：两次各 0.03，合计超过 0.05。
	retried := botTestCreate(t, api, "retried", wire.BotTrigger{Kind: "daily", Time: "23:50"}, "skip",
		wire.BotLimits{RunUSDMicros: 50000, RunMinutes: 30}, wire.BotDelivery{Notify: true})
	api.json(http.MethodPost, "/v1/bots/"+retried.BotID+"/try", map[string]string{"idemKey": "retried"}, &try)
	attempt := func(status, code, text string) {
		t.Helper()
		a.botsTick(t.Context())
		var request wire.RemoteAgentRequest
		if err := groupAwaitFrame(t, daemon, wire.TypeRemoteAgentRequest).Decode(&request); err != nil {
			t.Fatal(err)
		}
		botWaitForRun(t, a, try.Run.RunID, "running")
		spent := 0.03
		a.handleDaemonFrame("m-bot", mustFrame(t, wire.TypeRemoteAgentResponse, wire.RemoteAgentResponse{
			ReqID: request.ReqID, TargetMachineID: "m-bot", Status: status, ErrorCode: code, Result: text, CostUSD: &spent,
		}))
	}
	attempt(wire.RemoteStatusError, wire.RemoteAgentErrorUnreachable, "")
	botWaitForRun(t, a, try.Run.RunID, "retrying")
	clock.set(t, "2027-01-01T08:01:30Z")
	a.botsTick(t.Context())
	attempt(wire.RemoteStatusOK, "", "NO_REPLY")
	if r := botWaitForRun(t, a, try.Run.RunID, "failed"); r.Reason != "bot_limit_reached" || r.CostUSDMicros == nil || *r.CostUSDMicros != 60000 {
		t.Fatalf("retried run over its cap = %+v", r)
	}
}
