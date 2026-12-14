package relay

import (
	"context"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// groupPlanDouble stands in for a plugin that keeps project plans elsewhere.
type groupPlanDouble struct {
	mu    sync.Mutex
	saved []ext.PlanWrite
}

func (*groupPlanDouble) Name() string                          { return "group-plan-double" }
func (*groupPlanDouble) Configure(func(string) string) error   { return nil }
func (*groupPlanDouble) Migrations() (string, fs.FS)           { return "", nil }
func (*groupPlanDouble) Start(context.Context, ext.Host) error { return nil }
func (p *groupPlanDouble) ProjectPlans() ext.ProjectPlans      { return p }

func (p *groupPlanDouble) SavePlan(_ context.Context, _ string, in ext.PlanWrite) (ext.PlanReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.saved = append(p.saved, in)
	return ext.PlanReceipt{PlanID: in.PlanID, Version: 7, Created: true}, nil
}

func (p *groupPlanDouble) ListPlans(context.Context, string, string, string, int) ([]ext.PlanSummary, string, error) {
	return nil, "", nil
}

func (p *groupPlanDouble) ReadPlan(_ context.Context, _, id string, version int) (ext.PlanDoc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, in := range p.saved {
		if in.PlanID == id {
			return ext.PlanDoc{PlanSummary: ext.PlanSummary{PlanID: id, Project: in.Project, Title: in.Title, Version: version}, Markdown: in.Markdown}, nil
		}
	}
	return ext.PlanDoc{}, ext.ErrPlanNotFound
}

func (*groupPlanDouble) Projects(context.Context, string) ([]string, error) { return nil, nil }

func TestEndTopicMinutesToDraftAndPlan(t *testing.T) {
	for _, backend := range []string{"local", "s3"} {
		t.Run(backend, func(t *testing.T) {
			store, _ := groupFileTestStore(t, backend)
			app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{ObjectStore: store})
			const machine = "group-minutes"
			daemon := seedOwnedMachine(app, groupTestOwner, machine, "")
			seedTUISession(t, app, machine, "group-minutes-a", "claude-code")
			seedTUISession(t, app, machine, "group-minutes-b", "claude-code")
			api := groupHTTPFor(t, app)
			group := api.create("group-minutes-a", "group-minutes-b")
			path := "/v1/groups/" + group.GroupID
			topicID := group.Topic.TopicID
			var ending wire.GroupTopicView
			api.json(http.MethodPost, path+"/topic/end", map[string]any{"writer": "owner"}, &ending)
			if ending.State != "ending" {
				t.Fatalf("end topic = %+v", ending)
			}
			markdown := "## 摘要\n- 继续试用\n* 费用需观察\n1. 执笔待定\n- 约定复核\n\n## 结论\n保留预案。\n\n## 分歧\n无。\n\n## 待定\n检查预算。\n" + strings.Repeat("- 复核每一项验收要求，确认预算和负责人，并记录本轮讨论结论。\n", 25) + "- 等待复核。"
			var ended wire.GroupTopicView
			api.json(http.MethodPost, path+"/topic/minutes", map[string]any{"topicId": topicID, "markdown": markdown}, &ended)
			if ended.State != "ended" || ended.MinutesLink == "" {
				t.Fatalf("minutes topic = %+v", ended)
			}
			var current wire.GroupView
			api.toolOK("kite_group_get", map[string]any{"groupId": group.GroupID}, &current)
			if current.LatestMinutes == nil || strings.Join(current.LatestMinutes.Summary, "|") != "继续试用|费用需观察|执笔待定|约定复核" {
				t.Fatalf("summary = %+v", current.LatestMinutes)
			}
			var seen struct{ Groups []wire.GroupView }
			api.json(http.MethodGet, "/v1/groups", nil, &seen)
			if len(seen.Groups) != 1 || seen.Groups[0].LatestMinutes == nil ||
				strings.Join(seen.Groups[0].LatestMinutes.Summary, "|") != strings.Join(current.LatestMinutes.Summary, "|") {
				t.Fatalf("list summary = %+v", seen.Groups)
			}
			draftPath := path + "/topics/" + topicID + "/draft"
			var draft, replay struct{ ActionID string }
			api.json(http.MethodPost, draftPath, map[string]string{"codename": "群纪要草稿"}, &draft)
			api.json(http.MethodPost, draftPath, map[string]string{"codename": "群纪要草稿"}, &replay)
			if draft.ActionID == "" || draft != replay {
				t.Fatalf("draft = %+v, replay = %+v", draft, replay)
			}
			goal := api.request(groupTestOwner, http.MethodGet, "/v1/tasks/"+draft.ActionID+"/docs/download?"+url.Values{"path": {"目标.md"}, "version": {"1"}}.Encode(), nil)
			if goal.Code != http.StatusOK || !strings.Contains(goal.Body.String(), markdown) {
				t.Fatalf("draft goal does not carry the minutes: %d %s", goal.Code, goal.Body)
			}
			planPath := path + "/topics/" + topicID + "/plan"
			var p1, p2 struct {
				PlanID  string
				Version int
			}
			for _, out := range []any{&p1, &p2} {
				api.json(http.MethodPost, planPath, map[string]string{"project": "群组功能", "title": "群纪要预案"}, out)
			}
			if p1.PlanID == "" || p1.Version != 1 || p1 != p2 {
				t.Fatalf("plan = %+v, replay = %+v", p1, p2)
			}
			var plan wire.PlanDocView
			api.json(http.MethodGet, "/v1/plans/"+p1.PlanID, nil, &plan)
			resp := api.request(groupTestOwner, http.MethodGet, "/v1/plans/"+p1.PlanID+"/download?version="+strconv.Itoa(p1.Version), nil)
			if plan.Markdown != markdown || resp.Code != http.StatusOK || resp.Body.String() != markdown || resp.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
				t.Fatalf("plan = %+v, download = %s", plan, resp.Body)
			}
			var plans struct {
				Plans []wire.PlanSummaryView
			}
			api.toolOK("kite_list_project_plans", map[string]any{"project": "群组功能"}, &plans)
			if len(plans.Plans) != 1 || plans.Plans[0].PlanID != p1.PlanID {
				t.Fatalf("project plan list = %+v", plans.Plans)
			}

			// With a plugin providing project plans, the same conversion goes to it.
			double := &groupPlanDouble{}
			pluginApp := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{ObjectStore: store, Plugins: []ext.RelayPlugin{double}})
			seedOwnedMachine(pluginApp, groupTestOwner, machine, "")
			seedTUISession(t, pluginApp, machine, "group-minutes-a", "claude-code")
			seedTUISession(t, pluginApp, machine, "group-minutes-b", "claude-code")
			pluginAPI := groupHTTPFor(t, pluginApp)
			pluginGroup := pluginAPI.create("group-minutes-a", "group-minutes-b")
			pluginPath := "/v1/groups/" + pluginGroup.GroupID
			pluginAPI.json(http.MethodPost, pluginPath+"/topic/end", map[string]any{"writer": "owner"}, nil)
			pluginAPI.json(http.MethodPost, pluginPath+"/topic/minutes", map[string]any{"topicId": pluginGroup.Topic.TopicID, "markdown": markdown}, nil)
			var viaPlugin struct {
				PlanID  string
				Version int
			}
			pluginAPI.json(http.MethodPost, pluginPath+"/topics/"+pluginGroup.Topic.TopicID+"/plan", map[string]string{"project": "群组功能", "title": "群纪要预案"}, &viaPlugin)
			var pluginPlan wire.PlanDocView
			pluginAPI.json(http.MethodGet, "/v1/plans/"+viaPlugin.PlanID, nil, &pluginPlan)
			double.mu.Lock()
			saved := append([]ext.PlanWrite(nil), double.saved...)
			double.mu.Unlock()
			if len(saved) != 1 || saved[0].Markdown != markdown || saved[0].Project != "群组功能" || saved[0].SourceKind != "group_topic" ||
				viaPlugin.Version != 7 || viaPlugin.PlanID != saved[0].PlanID || pluginPlan.Markdown != markdown {
				t.Fatalf("plugin plans received %+v, receipt %+v, read %+v", saved, viaPlugin, pluginPlan)
			}
			for _, example := range []struct{ title, body, want string }{
				{"结论回退", "## 说明\n忽略\n## 结论\n- 保留结论\n## 待定\n忽略", "保留结论"},
				{"正文回退", "# 说明\n" + strings.Repeat("正", 180), strings.Repeat("正", 150)},
			} {
				var topic wire.GroupTopicView
				api.json(http.MethodPost, path+"/topics", map[string]string{"title": example.title}, &topic)
				api.json(http.MethodPost, path+"/topic/end", map[string]string{"writer": "owner"}, nil)
				api.json(http.MethodPost, path+"/topic/minutes", map[string]string{"topicId": topic.TopicID, "markdown": example.body}, &topic)
				api.toolOK("kite_group_get", map[string]any{"groupId": group.GroupID}, &current)
				if topic.State != "ended" || current.LatestMinutes == nil ||
					strings.Join(current.LatestMinutes.Summary, "|") != example.want {
					t.Fatalf("summary fallback for %s: %+v", example.title, current.LatestMinutes)
				}
			}

			go app.runGroupWorker(t.Context())
			drain(daemon)
			seedTUISession(t, app, machine, "group-writer-a", "claude-code")
			seedTUISession(t, app, machine, "group-writer-b", "claude-code")
			withWriter := api.create("group-writer-a", "group-writer-b")
			writerPath := "/v1/groups/" + withWriter.GroupID
			ordinary := groupReadDelivery(t, daemon)
			ordinary = groupReadyDelivery(t, app, daemon, machine, ordinary)
			var writerID string
			for _, member := range withWriter.Members {
				if member.SessionID == ordinary.SessionID {
					writerID = member.MemberID
				}
			}
			app.noteSessionDelivered(machine, wire.TermDelivered{
				SessionID: ordinary.SessionID, DeliveryID: ordinary.DeliveryID, Generation: ordinary.Generation, Outcome: wire.DeliverDelivered,
			})
			groupWaitView(t, api, writerPath, func(view wire.GroupView) bool {
				for _, member := range view.Members {
					if member.MemberID == writerID {
						return member.State == "thinking"
					}
				}
				return false
			})
			api.json(http.MethodPost, writerPath+"/topic/end", map[string]string{"writer": "member", "writerMemberId": writerID}, &ending)
			if ending.State != "ending" || len(termDelivers(daemon)) != 0 {
				t.Fatalf("minutes should wait for the writer's current turn: %+v", ending)
			}
			const ordinaryReply = "这条普通回复应出现在讨论记录里"
			groupFinishDelivery(t, app, daemon, machine, ordinary, ordinaryReply)
			minutes := groupReadDelivery(t, daemon)
			if minutes.SessionID != ordinary.SessionID || !strings.Contains(minutes.Text, "记录/第一个话题.md") {
				t.Fatalf("minutes request missing transcript reference: %+v", minutes)
			}
			recordQuery := url.Values{"path": {"记录/第一个话题.md"}, "version": {"1"}}.Encode()
			record := api.request(groupTestOwner, http.MethodGet, writerPath+"/files/content?"+recordQuery, nil)
			if record.Code != http.StatusOK || !strings.Contains(record.Body.String(), ordinaryReply) {
				t.Fatalf("transcript missing the ordinary reply: %d %s", record.Code, record.Body)
			}
			minutes = groupReadyDelivery(t, app, daemon, machine, minutes)
			app.noteSessionDelivered(machine, wire.TermDelivered{
				SessionID: minutes.SessionID, DeliveryID: minutes.DeliveryID, Generation: minutes.Generation, Outcome: wire.DeliverDelivered,
			})
			groupDaemonFrame(t, app, daemon, machine, wire.TypeTurnDone, wire.TurnDone{
				SessionID: minutes.SessionID, Generation: minutes.Generation, Code: "success", Message: "Only a summary",
			})
			groupWaitView(t, api, writerPath, func(view wire.GroupView) bool {
				state, err := app.groups.store.get(t.Context(), groupTestOwner, view.GroupID)
				if err != nil {
					t.Fatal(err)
				}
				return state.Asks[writerID].Failure == "minutes_missing"
			})
			var failed wire.GroupView
			api.json(http.MethodGet, writerPath, nil, &failed)
			if failed.Topic.State != "ending" || failed.LatestMinutes != nil {
				t.Fatalf("failed minutes were committed: %+v", failed.Topic)
			}
			who := groupCaller{Owner: groupTestOwner, SessionID: minutes.SessionID}
			_, err := app.groupSetNickname(t.Context(), who, withWriter.GroupID, "执笔人")
			mcpCheck.NoError(t, err)
			submit := func(topic string) wire.ActionToolResponse {
				return mcpTestCall(t, app, daemon, who.SessionID, "kite_group_submit_minutes", map[string]any{
					"groupId": withWriter.GroupID, "topicId": topic, "markdown": markdown,
				})
			}
			if submit("gt_wrong").Status == wire.ActionToolStatusOK || submit(withWriter.Topic.TopicID).Status != wire.ActionToolStatusOK ||
				submit(withWriter.Topic.TopicID).Status == wire.ActionToolStatusOK {
				t.Fatal("minutes accepted a wrong topic, lost the complete submission, or accepted it twice")
			}
			body := api.request(groupTestOwner, http.MethodGet, writerPath+"/files/content?"+url.Values{
				"path": {"纪要/第一个话题.md"}, "version": {"1"},
			}.Encode(), nil)
			mcpCheck.Equal(t, http.StatusOK, body.Code)
			mcpCheck.Equal(t, markdown, body.Body.String())
		})
	}
}

func TestGroupMinutesClosesOnlyDedicatedConversations(t *testing.T) {
	app := newTestApp()
	store, _ := groupFileTestStore(t, "local")
	app.groupObjects = newObjectStorage(store, "")
	ctx := t.Context()
	const online, offline, picked = "dedicated-online", "dedicated-offline", "picked"
	daemon := seedOwnedMachine(app, groupTestOwner, online, "")
	disconnected := seedOwnedMachine(app, groupTestOwner, offline, "")
	for _, sid := range []string{online, offline, picked} {
		machine := online
		if sid == offline {
			machine = offline
		}
		seedTUISession(t, app, machine, sid, "claude-code")
	}
	api := groupHTTPFor(t, app)
	group := api.create(online, offline, picked)
	who := groupCaller{Owner: groupTestOwner}
	_, err := app.groupMutate(ctx, who.Owner, group.GroupID, func(tx *groupTransaction) error {
		for _, sid := range []string{online, offline} {
			m := groupMemberBySession(*tx.state, sid)
			m.Start.MachineID, m.Name = m.MachineID, sid
			tx.state.Members[m.ID] = m
		}
		return nil
	})
	mcpCheck.NoError(t, err)
	app.hub.removeDaemon(offline, disconnected)
	app.registry.Disconnect(offline)
	_, err = app.groupEndTopic(ctx, who, group.GroupID, "owner", "")
	mcpCheck.NoError(t, err)
	_, err = app.groupSubmitMinutes(ctx, who, group.GroupID, "wrong", "# Minutes")
	mcpCheck.ErrorIs(t, err, errGroupTopicNotOpen)
	_, _, waiting := app.closeSettleState(online)
	mcpCheck.False(t, waiting)
	g, err := app.groupSubmitMinutes(ctx, who, group.GroupID, group.Topic.TopicID, "# Minutes")
	mcpCheck.NoError(t, err)
	checkClose := func(conn *wsConn, sid string) {
		t.Helper()
		var kill wire.SessionKill
		mcpCheck.NoError(t, groupAwaitFrame(t, conn, wire.TypeSessionKill).Decode(&kill))
		mcpCheck.Equal(t, sid, kill.SessionID)
		groupDaemonFrame(t, app, conn, sid, wire.TypeSessionDone, wire.SessionDone{SessionID: sid})
	}
	checkClose(daemon, online)
	mcpCheck.True(t, groupMemberBySession(g, offline).Start.ClosePending)
	mcpCheck.False(t, groupMemberBySession(g, picked).Start.ClosePending)
	disconnected = seedOwnedMachine(app, groupTestOwner, offline, "")
	go app.groupReconcile(ctx)
	checkClose(disconnected, offline)
	app.groupReconcile(ctx)
	session, found := app.sessions.Get(picked)
	mcpCheck.True(t, found && session.Running)
	_, err = app.groupStartTopic(ctx, who, group.GroupID, "Follow-up", 0, nil)
	mcpCheck.NoError(t, err)
	_, _, err = app.groupSay(ctx, who, group.GroupID, groupSayInput{Text: "Old mention", Mentions: []string{online}}, false)
	mcpCheck.ErrorIs(t, err, errGroupSession)
}
