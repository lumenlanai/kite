package relay

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestEndTopicMinutesToDraftAndPlan(t *testing.T) {
	for _, backend := range []string{"local", "s3"} {
		t.Run(backend, func(t *testing.T) {
			store, _ := groupFileTestStore(t, backend)
			app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{ObjectStore: store})
			const machine = "group-minutes"
			seedOwnedMachine(app, groupTestOwner, machine, "")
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
			const markdown = "## 摘要\n- 继续试用\n* 费用需观察\n1. 执笔待定\n- 约定复核\n\n## 结论\n保留预案。\n\n## 分歧\n无。\n\n## 待定\n检查预算。"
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
			for _, example := range []struct{ body, want string }{
				{"## 说明\n忽略\n## 结论\n- 保留结论\n## 待定\n忽略", "保留结论"},
				{"# 说明\n只有正文", "只有正文"},
			} {
				if got := strings.Join(groupMinutesSummary(example.body), "|"); got != example.want {
					t.Fatalf("summary fallback = %q, want %q", got, example.want)
				}
			}
		})
	}
}
