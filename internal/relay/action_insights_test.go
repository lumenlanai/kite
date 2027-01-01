package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/relay/addon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func seedInsightTask(t *testing.T, a *App, owner, code string, ended bool, created time.Time) string {
	t.Helper()
	id := newTaskID()
	task := AgentTask{
		ID: id, Owner: owner, Origin: "companion", Title: code, Codename: code, CodenameKey: strings.ToLower(code),
		State: actionStateActive, CreatedAt: created, UpdatedAt: created,
	}
	if ended {
		end := created.Add(10 * time.Minute)
		task.State, task.EndedAt, task.HistoryAt = actionStateEnded, &end, &end
	}
	got, err := a.tasks.CreateCodenameTask(t.Context(), task)
	if err != nil {
		t.Fatal(err)
	}
	a.cacheTask(got)
	return id
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func containsInsightTool(tools []sessiontools.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func callInsightList(t *testing.T, a *App, c agentCredential, args string) (actionInsightPage, error) {
	t.Helper()
	out, err := a.agentToolCall(t.Context(), c, sessiontools.ListActionInsights, json.RawMessage(args))
	if err != nil {
		return actionInsightPage{}, err
	}
	page, ok := out.(actionInsightPage)
	if !ok {
		t.Fatalf("list result type %T", out)
	}
	return page, nil
}

type insightTaskStoreCounter struct {
	AgentTaskStore
	listCalls   int
	memberCalls int
}

func (s *insightTaskStoreCounter) ListTasksPage(ctx context.Context, owner string, q AgentTaskPageQuery) ([]AgentTask, error) {
	s.listCalls++
	return s.AgentTaskStore.ListTasksPage(ctx, owner, q)
}

func (s *insightTaskStoreCounter) ListMembersForTasks(ctx context.Context, owner string, taskIDs []string) (map[string][]AgentTaskMember, error) {
	s.memberCalls++
	return s.AgentTaskStore.ListMembersForTasks(ctx, owner, taskIDs)
}

func TestActionInsightsListRemoteIsolationCursorsAndFacts(t *testing.T) {
	a := newTestApp()
	owner := "userA"
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	endedIDs := []string{}
	for i := 0; i < 25; i++ {
		endedIDs = append(endedIDs, seedInsightTask(t, a, owner, fmt.Sprintf("结束%02d", i), true, base.Add(time.Duration(i)*time.Minute)))
	}
	openIDs := []string{}
	for i := 0; i < 25; i++ {
		openIDs = append(openIDs, seedInsightTask(t, a, owner, fmt.Sprintf("进行%02d", i), false, base.Add(time.Duration(100+i)*time.Minute)))
	}
	seedInsightTask(t, a, "userB", "别人01", true, base.Add(2*time.Hour))
	factID := endedIDs[24]
	if _, err := a.dossier.PutDoc(t.Context(), ActionDocPut{Owner: owner, TaskID: factID, Path: actionRetroPath, Kind: docKindReport, Content: []byte("# 复盘\n正常\n"), WriterKind: dossierActorUser, Now: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for i, verdicts := range [][]string{{"must_fix", "ok", "must_fix"}, {"must_fix"}} {
		reviews := []LaneReview{}
		for _, v := range verdicts {
			reviews = append(reviews, LaneReview{Verdict: v})
		}
		if _, err := a.dossier.UpsertLane(t.Context(), ActionLane{Owner: owner, TaskID: factID, LaneKey: string(rune('A' + i)), Title: "路", Status: laneStatusDone, Contract: &LaneContract{Reviews: reviews}, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	// 7 条分路、6 个成员对话（另有主持）：列表与详情都按成员对话计，显示 6。
	for i := 2; i < 7; i++ {
		if _, err := a.dossier.UpsertLane(t.Context(), ActionLane{Owner: owner, TaskID: factID, LaneKey: string(rune('A' + i)), Title: "路", Status: laneStatusDone, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	for i, role := range []string{taskRoleMain, "member", "member", "member", "member", "member", "member"} {
		if err := a.tasks.SaveMember(t.Context(), AgentTaskMember{TaskID: factID, Owner: owner, SessionID: fmt.Sprintf("s-fact-%d", i), Role: role, StartedAt: base}); err != nil {
			t.Fatal(err)
		}
	}
	factTask, ok, err := a.tasks.GetTask(t.Context(), factID)
	if err != nil || !ok {
		t.Fatalf("fact task: %v %v", ok, err)
	}
	detail, err := a.taskMemberViews(t.Context(), factTask)
	if err != nil {
		t.Fatal(err)
	}
	detailMembers := 0
	for _, m := range detail {
		if m.Role == "member" {
			detailMembers++
		}
	}
	if detailMembers != 6 {
		t.Fatalf("detail member count %d", detailMembers)
	}
	if !containsInsightTool(a.userSessionTools(), sessiontools.ListActionInsights) {
		t.Fatal("user session tools miss kite_list_action_insights")
	}
	if containsInsightTool(sessiontools.DossierTools(), sessiontools.ListActionInsights) || containsInsightTool(sessiontools.LoopTools(true), sessiontools.ListActionInsights) {
		t.Fatal("kite_list_action_insights leaked into DossierTools or LoopTools(true)")
	}
	remote := agentCredential{ID: "remote-key", Owner: owner, Scopes: agentScopes}
	if containsInsightTool(a.agentMCPTools(remote), sessiontools.ListActionInsights) {
		t.Fatal("remote credential listing exposed kite_list_action_insights")
	}
	if _, err := a.agentToolCall(t.Context(), remote, sessiontools.ListActionInsights, json.RawMessage(`{}`)); err == nil {
		t.Fatal("remote credential called kite_list_action_insights")
	}
	local := localSessionAgent(owner, "s-lead")
	ended, err := callInsightList(t, a, local, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(ended.Actions) != 20 || ended.NextAfter == "" {
		t.Fatalf("ended first page: %d next=%q", len(ended.Actions), ended.NextAfter)
	}
	rest, err := callInsightList(t, a, local, `{"state":"ended","after":`+mustJSON(t, ended.NextAfter)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rest.Actions) != 5 || rest.NextAfter != "" {
		t.Fatalf("ended second page: %d next=%q", len(rest.Actions), rest.NextAfter)
	}
	seen := map[string]bool{}
	for _, item := range append(ended.Actions, rest.Actions...) {
		if seen[item.ActionID] || item.Kind != "codename" || item.State != "ended" {
			t.Fatalf("ended item: %+v", item)
		}
		seen[item.ActionID] = true
		if item.ActionID == factID && (!item.HasRetroDoc || item.MemberCount != detailMembers || item.ReworkCount != 3) {
			t.Fatalf("facts mismatch: %+v", item)
		}
	}
	if len(seen) != 25 {
		t.Fatalf("ended unique count %d", len(seen))
	}
	open, err := callInsightList(t, a, local, `{"state":"open","limit":20}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(open.Actions) != 20 || open.NextAfter == "" || open.Actions[0].ActionID != openIDs[24] {
		t.Fatalf("open first page: %d next=%q first=%q", len(open.Actions), open.NextAfter, open.Actions[0].ActionID)
	}
	openRest, err := callInsightList(t, a, local, `{"state":"open","after":`+mustJSON(t, open.NextAfter)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(openRest.Actions) != 5 || openRest.NextAfter != "" {
		t.Fatalf("open second page: %d next=%q", len(openRest.Actions), openRest.NextAfter)
	}
	for _, raw := range []string{`{"kind":"light"}`, `{"state":"ended","after":` + mustJSON(t, open.NextAfter) + `}`, `{"limit":51}`, `{"unknown":1}`} {
		if _, err := callInsightList(t, a, local, raw); err == nil || err.Error() != "mcp_input_invalid" {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}

func installInsightApp(t *testing.T, app *App, router *gin.Engine, name, permissions string, choices gin.H) string {
	t.Helper()
	manifest := shippedInsightManifest(t)
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>insight</p>")}
	decl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main",
		"uses":[],"permissions":` + permissions + `}`
	serveSignedAddonFixture(t, app, "official", manifest.Version, `,"description":{"en":"Insight","zh":"洞察"}`, addonFixtureOptions{
		name: name, prefix: name, protocol: manifest.Protocol, servers: "{}", tools: "{}", app: decl, views: views,
		assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# Insight\n")}})
	alice := relaytestHTTP(router, "alice")
	reply := alice.Request(http.MethodPost, "/v1/plugins/inspect", gin.H{"name": name})
	if reply.Code != http.StatusOK {
		t.Fatalf("inspect %s: %s", name, reply.Body.String())
	}
	var preview wire.PluginInstallPreview
	if err := json.Unmarshal(reply.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	body := gin.H{"inspectId": preview.InspectID, "previewHash": preview.PreviewHash, "runOn": gin.H{"kind": "remote"}, "idempotencyKey": "install-" + name}
	if choices != nil {
		body["choices"] = choices
	}
	reply = alice.Request(http.MethodPost, "/v1/plugins", body)
	if reply.Code != http.StatusOK {
		t.Fatalf("install %s: %s", name, reply.Body.String())
	}
	var result wire.PluginInstallResult
	if err := json.Unmarshal(reply.Body.Bytes(), &result); err != nil || result.Plugin == nil {
		t.Fatalf("install %s: %v %s", name, err, reply.Body.String())
	}
	awaitAddonActive(t, app, result.Plugin.InstallID)
	return result.Plugin.InstallID
}

func setInsightChoices(t *testing.T, client relaytest.Client, id string, choices gin.H) {
	t.Helper()
	reply := client.Request(http.MethodPost, "/v1/plugins/"+id+":set-permissions", gin.H{"choices": choices})
	if reply.Code != http.StatusOK {
		t.Fatalf("set-permissions: %s", reply.Body.String())
	}
}

func appInsightCall(t *testing.T, client relaytest.Client, id, name string, args gin.H) wire.AppCallReply {
	t.Helper()
	reply := client.Request(http.MethodPost, "/v1/apps/"+id+"/calls", gin.H{"view": "main", "name": name, "arguments": args, "idempotencyKey": ""})
	if reply.Code != http.StatusOK {
		t.Fatalf("%s HTTP %d: %s", name, reply.Code, reply.Body.String())
	}
	var out wire.AppCallReply
	if err := json.Unmarshal(reply.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: %v %s", name, err, reply.Body.String())
	}
	return out
}

func appInsightDone[T any](t *testing.T, reply wire.AppCallReply, label string) T {
	t.Helper()
	if reply.Status != "done" {
		t.Fatalf("%s: want done, got status=%s code=%s result=%s", label, reply.Status, reply.Code, string(reply.Result))
	}
	var envelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(reply.Result, &envelope); err != nil || len(envelope.Content) == 0 {
		t.Fatalf("%s: bad content %s", label, string(reply.Result))
	}
	var out T
	if err := json.Unmarshal([]byte(envelope.Content[0].Text), &out); err != nil {
		t.Fatalf("%s: decode: %v %s", label, err, envelope.Content[0].Text)
	}
	return out
}

func TestActionInsightsPermissionArbitrationAndBridge(t *testing.T) {
	app, router, _ := setupMCP(t)
	pg := &MySQLStore{db: app.sqlDB(), log: zap.NewNop(), ctx: context.Background()}
	app.tasks, app.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
	owner := "user-alice"
	now := time.Now().UTC()
	taskID := seedInsightTask(t, app, owner, "洞察01", false, now.Add(-time.Hour))
	bobTask := seedInsightTask(t, app, "user-bob", "别人01", true, now.Add(-time.Hour))
	t.Cleanup(func() {
		for _, id := range []string{taskID, bobTask} {
			for _, q := range []string{
				"DELETE FROM agent_task_docs WHERE task_id=?", "DELETE FROM agent_task_lanes WHERE task_id=?",
				"DELETE FROM agent_task_log WHERE task_id=?", "DELETE FROM agent_task_todos WHERE task_id=?",
				"DELETE FROM agent_task_members WHERE task_id=?", "DELETE FROM agent_task_handoffs WHERE task_id=?",
				"DELETE FROM agent_task_codenames WHERE task_id=?", "DELETE FROM agent_tasks WHERE id=?",
			} {
				_, _ = app.sqlDB().Exec(q, id)
			}
		}
	})
	body := "# 复盘\n正常"
	if _, err := app.dossier.PutDoc(t.Context(), ActionDocPut{Owner: owner, TaskID: taskID, Path: actionRetroPath, Kind: docKindReport, Content: []byte(body), WriterKind: dossierActorUser, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.dossier.PutDoc(t.Context(), ActionDocPut{Owner: owner, TaskID: taskID, Path: "报告/大.md", Kind: docKindReport, Content: []byte(strings.Repeat("字", 20050)), WriterKind: dossierActorUser, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.dossier.PutDoc(t.Context(), ActionDocPut{Owner: owner, TaskID: taskID, Path: "报告/二进制.bin", Kind: docKindOther, Content: []byte{0, 1, 2}, WriterKind: dossierActorUser, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.dossier.UpsertLane(t.Context(), ActionLane{Owner: owner, TaskID: taskID, LaneKey: "A", Title: "A", Status: laneStatusDone, Contract: &LaneContract{Reviews: []LaneReview{{Verdict: "must_fix"}}}, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.appendActionLog(t.Context(), owner, userActor, taskID, logKindNote, "记录一条", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := app.sqlDB().ExecContext(t.Context(), "UPDATE agent_tasks SET state='ended', ended_at=?, history_at=? WHERE id=?", now, now, taskID); err != nil {
		t.Fatal(err)
	}
	app.invalidateTaskCA2(taskID)
	alice := relaytestHTTP(router, "alice")
	ins := installInsightApp(t, app, router, "insight", `["action_insights"]`, gin.H{"action_insights": "allow"})
	insAction := appInsightDone[actionInsightPage](t, appInsightCall(t, alice, ins, "kite_list_action_insights", gin.H{"state": "ended", "limit": 20}), "list insights")
	if len(insAction.Actions) == 0 || insAction.Actions[0].ActionID != taskID || !insAction.Actions[0].HasRetroDoc || insAction.Actions[0].ReworkCount != 1 {
		t.Fatalf("list insights: %+v", insAction)
	}
	find := appInsightDone[struct {
		Actions []actionHeadView `json:"actions"`
	}](t, appInsightCall(t, alice, ins, "kite_find_action", gin.H{"query": "洞察01"}), "find")
	if len(find.Actions) != 1 || find.Actions[0].ID != taskID {
		t.Fatalf("find action: %+v", find)
	}
	facts := appInsightDone[actionRetroFacts](t, appInsightCall(t, alice, ins, "kite_get_action_retro_facts", gin.H{"actionId": taskID}), "retro facts")
	if facts.Codename != "洞察01" || len(facts.Lanes) != 1 || facts.Lanes[0].ReworkRounds != 1 {
		t.Fatalf("retro facts: %+v", facts)
	}
	usage := appInsightDone[usageReport](t, appInsightCall(t, alice, ins, "kite_get_usage_report", gin.H{"from": now.Add(-24 * time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339), "groupBy": []string{"model"}, "limit": 50}), "usage")
	if usage.PriceVersion == "" {
		t.Fatalf("usage report missing priceVersion: %+v", usage)
	}
	if bad := appInsightCall(t, alice, ins, "kite_get_usage_report", gin.H{"from": now.Add(-24 * time.Hour).Format(time.RFC3339), "to": now.Format(time.RFC3339), "groupBy": []string{"model"}, "limit": 50, "days": 30}); bad.Status != "failed" || bad.Code != "invalid_arguments" {
		t.Fatalf("usage accepted days: %+v", bad)
	}
	doc := appInsightDone[docSlice](t, appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": actionRetroPath}), "read doc")
	if doc.Text != body || doc.Version != 1 {
		t.Fatalf("doc: %+v", doc)
	}
	if missing := appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": "报告/没有.md"}); missing.Status != "failed" || missing.Code != "doc_not_found" {
		t.Fatalf("missing doc: %+v", missing)
	}
	if foreign := appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": bobTask, "path": actionRetroPath}); foreign.Status != "failed" || foreign.Code != "action_not_found" {
		t.Fatalf("foreign doc: %+v", foreign)
	}
	large := appInsightDone[docSlice](t, appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": "报告/大.md"}), "large doc")
	if len([]rune(large.Text)) != 20000 || !large.Truncated || large.NextOffset != 20000 || large.Version != 1 {
		t.Fatalf("large page: runes=%d truncated=%v next=%d version=%d", len([]rune(large.Text)), large.Truncated, large.NextOffset, large.Version)
	}
	large2 := appInsightDone[docSlice](t, appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": "报告/大.md", "version": large.Version, "offset": large.NextOffset}), "large page 2")
	if len([]rune(large2.Text)) != 50 || large2.Version != large.Version {
		t.Fatalf("large page 2: runes=%d version=%d", len([]rune(large2.Text)), large2.Version)
	}
	if binary := appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": "报告/二进制.bin"}); binary.Status != "failed" || binary.Code != "doc_binary_unsupported" {
		t.Fatalf("binary doc: %+v", binary)
	}
	if unpinned := appInsightCall(t, alice, ins, "kite_read_action_doc", gin.H{"actionId": taskID, "path": actionRetroPath, "offset": 1}); unpinned.Status != "failed" || unpinned.Code != "mcp_input_invalid" {
		t.Fatalf("offset without version: %+v", unpinned)
	}
	files := appInsightDone[map[string]any](t, appInsightCall(t, alice, ins, "kite_list_action_files", gin.H{"actionId": taskID, "dir": "", "limit": 50}), "files")
	for _, key := range []string{"files", "folders", "dossier"} {
		if _, ok := files[key]; !ok {
			t.Fatalf("files missing %s: %+v", key, files)
		}
	}
	if badDir := appInsightCall(t, alice, ins, "kite_list_action_files", gin.H{"actionId": taskID, "dir": strings.Repeat("x", 256), "limit": 50}); badDir.Status != "failed" || badDir.Code != "storage_invalid_request" {
		t.Fatalf("storage error mapping: %+v", badDir)
	}
	logs := appInsightDone[actionLogPage](t, appInsightCall(t, alice, ins, "kite_list_action_log", gin.H{"actionId": taskID}), "log")
	if len(logs.Items) == 0 {
		t.Fatalf("log page empty: %+v", logs)
	}
	if write := appInsightCall(t, alice, ins, "kite_put_action_doc", gin.H{"actionId": taskID, "path": "报告/x.md", "content": "x"}); write.Status != "failed" || write.Code != "app_tool_undeclared" {
		t.Fatalf("write tool: %+v", write)
	}
	dual := installInsightApp(t, app, router, "insightdual", `["action_files","action_insights"]`, gin.H{"action_files": "allow", "action_insights": "allow"})
	if got := appInsightCall(t, alice, dual, "kite_list_action_files", gin.H{"actionId": taskID, "dir": "", "limit": 50}); got.Status != "done" {
		t.Fatalf("dual both allowed: %+v", got)
	}
	setInsightChoices(t, alice, dual, gin.H{"action_insights": "deny"})
	if got := appInsightCall(t, alice, dual, "kite_list_action_files", gin.H{"actionId": taskID, "dir": "", "limit": 50}); got.Status != "failed" || got.Code != "not_found" {
		t.Fatalf("dual revoke action_insights fell back broadly: %+v", got)
	}
	setInsightChoices(t, alice, dual, gin.H{"action_files": "deny", "action_insights": "allow"})
	if got := appInsightCall(t, alice, dual, "kite_list_action_files", gin.H{"actionId": taskID, "dir": "", "limit": 50}); got.Status != "done" {
		t.Fatalf("dual only action_insights: %+v", got)
	}
	setInsightChoices(t, alice, dual, gin.H{"action_insights": "deny"})
	if got := appInsightCall(t, alice, dual, "kite_list_action_files", gin.H{"actionId": taskID, "dir": "", "limit": 50}); got.Status != "failed" || got.Code != "app_permission_required" {
		t.Fatalf("dual both denied: %+v", got)
	}
	setInsightChoices(t, alice, ins, gin.H{"action_insights": "deny"})
	if got := appInsightCall(t, alice, ins, "kite_list_action_insights", gin.H{}); got.Status != "failed" || got.Code != "app_permission_required" {
		t.Fatalf("revoked single permission: %+v", got)
	}
	if _, err := app.sqlDB().ExecContext(t.Context(), "UPDATE agent_task_docs SET state='trashed' WHERE task_id=? AND path=? AND version=1", taskID, actionRetroPath); err != nil {
		t.Fatal(err)
	}
	local := localSessionAgent(owner, "s-lead")
	pageAfterTrash, err := callInsightList(t, app, local, `{"state":"ended"}`)
	if err != nil || len(pageAfterTrash.Actions) == 0 || pageAfterTrash.Actions[0].HasRetroDoc {
		t.Fatalf("trashed latest retro doc still reported active: %+v err=%v", pageAfterTrash, err)
	}
}

func shippedInsightManifest(t *testing.T) *addon.Manifest {
	t.Helper()
	plugin, err := os.ReadFile("../../web/apps/action-insights/plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	mcp, err := os.ReadFile("../../web/apps/action-insights/plugin/mcp.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := addon.Parse(plugin, mcp)
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestBuiltinActionInsightsPackageInstallable(t *testing.T) {
	files := map[string][]byte{}
	for _, name := range []string{"plugin.json", "mcp.json", "skills/action-insights/SKILL.md"} {
		body, err := os.ReadFile("../../web/apps/action-insights/plugin/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = body
	}
	manifest, err := addon.Parse(files["plugin.json"], files["mcp.json"])
	if err != nil {
		t.Fatal(err)
	}
	permissions := manifest.AppPermissions()
	if manifest.Name != "action-insights" || !strings.HasPrefix(manifest.Version, "1.1.") || manifest.Protocol != "1.6" ||
		manifest.App == nil || manifest.App.Nav.Default != "shown" || manifest.App.Entry != "main" ||
		len(permissions) != 3 || permissions[0] != "action_insights" || permissions[1] != "dispatch_policy_manage" || permissions[2] != "rules_manage" {
		t.Fatalf("manifest: %+v", manifest)
	}
	viewBody, err := os.ReadFile("../../web/apps/action-insights/dist/index.html")
	if err == nil {
		if len(viewBody) >= 2<<20 || addon.CheckView(viewBody) != nil {
			t.Fatalf("built view invalid or too large: %d bytes", len(viewBody))
		}
	} else {
		viewBody = []byte("<!doctype html><html><body><div id=\"app\"></div></body></html>")
	}
	for _, name := range []string{sessiontools.ListActionInsights, sessiontools.FindAction, sessiontools.GetActionRetroFacts, sessiontools.GetUsageReport, sessiontools.ReadActionDoc, sessiontools.ListActionFiles, sessiontools.ListActionLog} {
		if !strings.Contains(string(files["skills/action-insights/SKILL.md"]), name) {
			t.Fatalf("SKILL.md misses %s", name)
		}
	}
	app, _, _ := setupMCP(t)
	views := map[string][]byte{"com.lumenlan.kite/ui/main.html": viewBody}
	options := addonFixtureOptions{name: "action-insights", prefix: "actioninsights", protocol: manifest.Protocol, views: views}
	assets := map[string][]byte{
		"plugin.json": files["plugin.json"], "mcp.json": files["mcp.json"],
		"skills/action-insights/SKILL.md": files["skills/action-insights/SKILL.md"],
	}
	serveSignedAddonFixture(t, app, "official", manifest.Version, "", addonFixtureOptions{
		name: options.name, prefix: options.prefix, protocol: options.protocol, views: views, assets: assets})
	candidate, err := app.resolveAddonCandidate(t.Context(), addonInstallInput{Name: "action-insights"})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Manifest.Name != "action-insights" || candidate.Manifest.Protocol != manifest.Protocol || len(candidate.ViewBodies["com.lumenlan.kite/ui/main.html"]) != len(viewBody) || !strings.Contains(candidate.Skill, "kite_list_action_insights") {
		t.Fatalf("candidate: %+v", candidate.Manifest)
	}
	serveSignedAddonFixture(t, app, "official", manifest.Version, `,"description":{"en":"Insight","zh":"洞察"}`, addonFixtureOptions{
		name: "actionskills", prefix: "actioninsights", protocol: manifest.Protocol, servers: "{}", tools: "{}", views: views,
		app: `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main","uses":[],"permissions":["action_insights"]}`})
	if _, err := app.resolveAddonCandidate(t.Context(), addonInstallInput{Name: "actionskills"}); err == nil {
		t.Fatal("install accepted a package without SKILL.md")
	} else {
		var problem addonProblem
		if !errors.As(err, &problem) || problem.Code != "plugin_package_mismatch" || problem.Field != "skills" {
			t.Fatalf("missing SKILL.md error = %v", err)
		}
	}
}

func TestActionInsightsListMySQLPagination(t *testing.T) {
	if !testMySQLConfigured() {
		t.Skip("未设 KITE_TEST_DB_DSN，跳过 mysql 集成测试")
	}
	pg, ctx := historyTestMySQL(t)
	a := newTestApp()
	a.tasks, a.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
	const owner = "ai-mysql-test"
	t.Cleanup(func() {
		for _, q := range []string{
			"DELETE FROM agent_task_docs WHERE owner=?", "DELETE FROM agent_task_lanes WHERE owner=?",
			"DELETE FROM agent_task_log WHERE owner=?", "DELETE FROM agent_task_todos WHERE owner=?",
			"DELETE FROM agent_task_members WHERE owner=?", "DELETE FROM agent_task_handoffs WHERE owner=?",
			"DELETE FROM agent_task_codenames WHERE owner=?", "DELETE FROM agent_tasks WHERE owner=?",
		} {
			_, _ = pg.db.ExecContext(ctx, q, owner)
		}
	})
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 25; i++ {
		taskID := seedInsightTask(t, a, owner, fmt.Sprintf("M结%02d", i), false, base.Add(time.Duration(i)*time.Minute))
		if _, err := pg.db.ExecContext(ctx, "UPDATE agent_tasks SET state='ended', ended_at=?, history_at=? WHERE id=?", base.Add(time.Duration(i)*time.Minute), base.Add(time.Duration(i)*time.Minute), taskID); err != nil {
			t.Fatal(err)
		}
		seedInsightTask(t, a, owner, fmt.Sprintf("M进%02d", i), false, base.Add(time.Duration(100+i)*time.Minute))
	}
	local := localSessionAgent(owner, "s-lead")
	for _, state := range []string{"ended", "open"} {
		first, err := callInsightList(t, a, local, `{"state":"`+state+`","limit":20}`)
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Actions) != 20 || first.NextAfter == "" {
			t.Fatalf("%s first: %d next=%q", state, len(first.Actions), first.NextAfter)
		}
		second, err := callInsightList(t, a, local, `{"state":"`+state+`","after":`+mustJSON(t, first.NextAfter)+`}`)
		if err != nil {
			t.Fatal(err)
		}
		if len(second.Actions) != 5 || second.NextAfter != "" {
			t.Fatalf("%s second: %d next=%q", state, len(second.Actions), second.NextAfter)
		}
	}
}

func TestActionInsightsMachineExhaustedEmptyPageAndScopeDenied(t *testing.T) {
	a := newTestApp()
	owner := "userA"
	seedCodenameTask(t, a, "耗尽01")
	counter := &insightTaskStoreCounter{AgentTaskStore: a.tasks}
	a.tasks = counter
	local := localSessionAgent(owner, "sLead")
	local.MachineMode = machineModeExhausted
	page, err := callInsightList(t, a, local, `{"state":"open"}`)
	if err != nil || len(page.Actions) != 0 || page.NextAfter != "" {
		t.Fatalf("exhausted list: page=%+v err=%v", page, err)
	}
	if counter.listCalls != 0 || counter.memberCalls != 0 {
		t.Fatalf("exhausted executed store queries: list=%d member=%d", counter.listCalls, counter.memberCalls)
	}
	emptyApp := newTestApp()
	emptyApp.tasks, emptyApp.dossier = nil, nil
	out, err := emptyApp.listActionInsights(t.Context(), local, json.RawMessage(`{}`))
	page0, ok := out.(actionInsightPage)
	if err != nil || !ok || len(page0.Actions) != 0 || page0.NextAfter != "" {
		t.Fatalf("exhausted short-circuit: page=%+v err=%v", out, err)
	}
	task := AgentTask{ID: "tk_x", Owner: owner}
	if got, err := a.filterActionInsightsScope(t.Context(), local, []AgentTask{task}); err != nil || len(got) != 0 {
		t.Fatalf("exhausted filter: %+v err=%v", got, err)
	}
	noScope := localSessionAgent(owner, "sLead")
	noScope.Scopes = []string{"sessions.write"}
	if a.agentToolPermitted(noScope, sessiontools.ListActionInsights) {
		t.Fatal("missing machines.read scope was permitted")
	}
	if _, err := a.agentToolCall(t.Context(), noScope, sessiontools.ListActionInsights, json.RawMessage(`{}`)); err == nil || err.Error() != "scope_denied" {
		t.Fatalf("missing machines.read call: %v", err)
	}
}

func TestActionInsightsRestrictedPaginationBounded(t *testing.T) {
	a := newTestApp()
	owner := "user-restricted"
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		seedInsightTask(t, a, owner, fmt.Sprintf("限%02d", i), true, base.Add(time.Duration(i)*time.Minute))
	}
	counter := &insightTaskStoreCounter{AgentTaskStore: a.tasks}
	a.tasks = counter
	local := localSessionAgent(owner, "s-lead")
	local.Machines = []string{"m-not-present"}
	page, err := callInsightList(t, a, local, `{"limit":5}`)
	if err != nil {
		t.Fatal(err)
	}
	if counter.listCalls != 5 || len(page.Actions) != 0 || page.NextAfter == "" {
		t.Fatalf("restricted scan: listCalls=%d actions=%d next=%q", counter.listCalls, len(page.Actions), page.NextAfter)
	}
	rest, err := callInsightList(t, a, local, `{"limit":5,"after":`+mustJSON(t, page.NextAfter)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	if counter.listCalls != 8 || len(rest.Actions) != 0 || rest.NextAfter != "" {
		t.Fatalf("restricted continuation: listCalls=%d actions=%d next=%q", counter.listCalls, len(rest.Actions), rest.NextAfter)
	}
}
