package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/internal/daemon"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestGroupWalkthroughViaMCP(t *testing.T) {
	app, router, peer := setupMCP(t)
	web := relaytestHTTP(router, "alice")
	objects, _ := groupFileTestStore(t, "local")
	app.groupObjects = newObjectStorage(objects, "")

	// setupMCP uses an in-memory machine registry, but its WebSocket admission
	// checks for owner-bound machines in MySQL. Negotiate catalog capabilities
	// against the separate in-memory WebSocket fixture.
	stateDir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(stateDir, "daemon.env"))
	t.Setenv("KITE_DAEMON_CRED_STORE", "file")
	t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "0")
	t.Setenv("XDG_RUNTIME_DIR", stateDir)
	t.Setenv("XDG_CONFIG_HOME", stateDir)
	t.Setenv("XDG_CACHE_HOME", stateDir)
	const catalogMachine = "m-group-walkthrough-catalog"
	catalogURL, catalogToken := daemonWSEndpoint(t, newTestApp(), catalogMachine)
	linkCtx, cancelLink := context.WithCancel(t.Context())
	t.Cleanup(cancelLink)
	core, logs := observer.New(zap.InfoLevel)
	link := daemon.NewRelayLinkWithProbe(linkCtx, &daemon.Config{
		MachineID: catalogMachine,
		RelayURL:  catalogURL,
		Token:     catalogToken,
		Workspace: stateDir,
		Heartbeat: time.Second,
		MCPInject: true,
	}, zap.New(core), func(context.Context, []string, daemon.AgentDiscoveryFunc) []wire.AgentInfo { return nil })
	started := logs.FilterMessage("kite MCP server 已就绪（本机 unix socket）").All()
	mcpCheck.Len(t, started, 1)
	socket, _ := started[0].ContextMap()["socket"].(string)
	mcpCheck.NotEmpty(t, socket)
	linkDone := make(chan struct{})
	var linkErr error
	go func() {
		defer close(linkDone)
		linkErr = link.ConnectOnce(linkCtx)
	}()
	t.Cleanup(func() {
		cancelLink()
		select {
		case <-linkDone:
		case <-time.After(5 * time.Second):
			t.Error("catalog relay link did not stop")
		}
	})
	conn, err := net.DialTimeout("unix", socket, 5*time.Second)
	mcpCheck.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	mcpCheck.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	encoder, decoder := json.NewEncoder(conn), json.NewDecoder(conn)
	listed := map[string]bool{}
	waitFor(t, func() bool {
		select {
		case <-linkDone:
			t.Fatalf("catalog relay link disconnected: %v", linkErr)
		default:
		}
		mcpCheck.NoError(t, encoder.Encode(gin.H{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}))
		var response struct {
			Result *struct{ Tools []sessiontools.Tool }
			Error  json.RawMessage
		}
		mcpCheck.NoError(t, decoder.Decode(&response))
		if response.Result == nil {
			t.Fatalf("local tools/list failed: %s", response.Error)
		}
		clear(listed)
		for _, tool := range response.Result.Tools {
			listed[tool.Name] = true
		}
		return listed["kite_group_create"]
	}, "local tools/list did not expose kite_group_create after relay capability negotiation")
	skill := sessiontools.KiteSkill()
	groups := slices.IndexFunc(skill.Sections, func(section sessiontools.SkillSection) bool { return section.ID == "groups" })
	if groups < 0 {
		t.Fatal("Kite Skill is missing the groups section")
	}
	names := regexp.MustCompile(`\bkite_[a-z][a-z0-9_]*\b`).FindAllString(skill.Sections[groups].Body, -1)
	if len(names) == 0 {
		t.Fatal("Kite Skill groups section names no tools")
	}
	for _, name := range names {
		if !listed[name] {
			t.Fatalf("local tools/list is missing %s from the Kite Skill groups section", name)
		}
	}

	const machine = "m-mcp-fixture"
	const moderatorSession, initialSession, invitedSession = "group-walkthrough-moderator", "group-walkthrough-initial", "group-walkthrough-invited"
	for _, sid := range []string{moderatorSession, initialSession, invitedSession} {
		seedTUISession(t, app, machine, sid, "claude-code")
	}
	call := func(sid, method string, args gin.H, out any) {
		t.Helper()
		result := mcpTestCall(t, app, peer, sid, method, args)
		mcpCheck.Equal(t, wire.ActionToolStatusOK, result.Status, method, result.ErrorCode, result.Message, string(result.Data))
		mcpCheck.NoError(t, json.Unmarshal(result.Data, out))
	}

	const groupName, openingTitle = "Group walkthrough", "Opening topic"
	var group wire.GroupView
	call(moderatorSession, "kite_group_create", gin.H{
		"name": groupName, "topic": openingTitle, "moderatorSessionId": moderatorSession,
		"members": gin.H{"pick": []string{moderatorSession, initialSession}},
	}, &group)
	mcpCheck.NotEmpty(t, group.GroupID)
	mcpCheck.Equal(t, groupName, group.Name)
	mcpCheck.Len(t, group.Members, 2)
	mcpCheck.True(t, slices.ContainsFunc(group.Members, func(member wire.GroupMemberView) bool {
		return member.SessionID == initialSession && member.MemberID != ""
	}), "create did not seat the other initial member")
	if group.Topic == nil || group.Topic.TopicID == "" || group.Topic.Title != openingTitle || group.Topic.State != "discussing" {
		t.Fatalf("create did not open the first topic: %+v", group.Topic)
	}
	openingID := group.Topic.TopicID
	moderatorIndex := slices.IndexFunc(group.Members, func(member wire.GroupMemberView) bool { return member.SessionID == moderatorSession })
	if moderatorIndex < 0 || group.ModeratorMemberID == "" || group.ModeratorMemberID != group.Members[moderatorIndex].MemberID {
		t.Fatalf("create did not seat the requested moderator: %+v", group)
	}
	moderatorID := group.ModeratorMemberID
	groupID := group.GroupID
	var member wire.GroupMemberView
	call(moderatorSession, "kite_group_set_nickname", gin.H{"groupId": groupID, "nickname": "Moderator"}, &member)
	mcpCheck.Equal(t, "Moderator", member.Name)
	call(moderatorSession, "kite_group_control", gin.H{
		"groupId": groupID, "op": "set_can_invite", "memberId": moderatorID, "allow": true,
	}, &group)
	mcpCheck.True(t, slices.ContainsFunc(group.Members, func(member wire.GroupMemberView) bool {
		return member.MemberID == moderatorID && member.CanInvite
	}), "moderator did not receive permission to invite")

	// An invitation sent from a member session goes through the account owner's decision.
	var invitation struct{ Status, DecisionID string }
	call(moderatorSession, "kite_group_update_members", gin.H{
		"groupId": groupID, "add": gin.H{"pick": []string{invitedSession}},
	}, &invitation)
	mcpCheck.Equal(t, "user_decision_required", invitation.Status)
	mcpCheck.NotEmpty(t, invitation.DecisionID)
	call(moderatorSession, "kite_group_get", gin.H{"groupId": groupID}, &group)
	mcpCheck.Len(t, group.Members, 2)
	approved := web.Request(http.MethodPost, "/v1/decisions/"+invitation.DecisionID+"/answer", gin.H{"answer": "approval.approve"})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	call(moderatorSession, "kite_group_get", gin.H{"groupId": groupID}, &group)
	mcpCheck.Len(t, group.Members, 3)
	for _, sid := range []string{moderatorSession, initialSession, invitedSession} {
		mcpCheck.True(t, slices.ContainsFunc(group.Members, func(member wire.GroupMemberView) bool {
			return member.SessionID == sid && member.MemberID != "" && member.JoinFailCode == ""
		}), "missing group session after approval", sid)
	}
	// 远程凭据给已有群加人：同样发卡，用户同意后照常执行。
	const remoteSession = "group-walkthrough-remote"
	seedTUISession(t, app, machine, remoteSession, "claude-code")
	remote := relaytestHTTP(router, seedManagementCredential(t, app, agentCredential{ID: "ac_group_walkthrough_remote", Owner: "user-alice", Scopes: agentScopes}))
	var remoteCard struct{ Status, DecisionID string }
	remote.Tool(t, "kite_group_update_members", gin.H{"groupId": groupID, "add": gin.H{"pick": []string{remoteSession}}}, &remoteCard)
	mcpCheck.Equal(t, "user_decision_required", remoteCard.Status)
	mcpCheck.NotEmpty(t, remoteCard.DecisionID)
	approved = web.Request(http.MethodPost, "/v1/decisions/"+remoteCard.DecisionID+"/answer", gin.H{"answer": "approval.approve"})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	call(moderatorSession, "kite_group_get", gin.H{"groupId": groupID}, &group)
	mcpCheck.True(t, slices.ContainsFunc(group.Members, func(member wire.GroupMemberView) bool {
		return member.SessionID == remoteSession && member.MemberID != ""
	}), "remote invitation was not applied after approval")

	// 卡上冻结了档位解析出的模型和目录：发卡后用户改了档位，同意时仍按卡上的派。
	const frozenMachine = "m-group-walkthrough-frozen"
	frozenDaemon := seedOwnedMachine(app, "user-alice", frozenMachine, "")
	frozenDaemon.ttyModelCap, frozenDaemon.ttyEffortCap = true, true
	app.registry.Connect(frozenMachine, "fixture", "~/work", []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle,
		Models: []string{"claude-sonnet-5-5", "claude-opus-5-5"}, Efforts: []string{"medium", "high"}}}, MachineScope{})
	priorPolicy, err := app.dispatchPolicies.get(t.Context(), "user-alice")
	mcpCheck.NoError(t, err)
	t.Cleanup(func() {
		if current, err := app.dispatchPolicies.get(context.Background(), "user-alice"); err == nil {
			_, _ = app.dispatchPolicies.put(context.Background(), "user-alice", current.Revision, priorPolicy.Policy, "fixture-restore")
		}
	})
	policy, err := app.dispatchPolicies.put(t.Context(), "user-alice", priorPolicy.Revision,
		dispatchPolicy{Tiers: []dispatchTier{{Key: "group", Agent: "claude", Model: "claude-sonnet-5-5", Effort: "high"}}}, "fixture")
	mcpCheck.NoError(t, err)
	var tierCard struct {
		Status, DecisionID string
		Preview            struct {
			Members []struct {
				Workspace string
				Effective struct{ Model, Effort string }
			}
		}
	}
	call(moderatorSession, "kite_group_update_members", gin.H{
		"groupId": groupID, "add": gin.H{"new": []gin.H{{"machineId": frozenMachine, "agent": "claude", "tier": "group"}}},
	}, &tierCard)
	mcpCheck.Equal(t, "user_decision_required", tierCard.Status)
	mcpCheck.Len(t, tierCard.Preview.Members, 1)
	frozenMember := tierCard.Preview.Members[0]
	mcpCheck.Equal(t, "claude-sonnet-5-5", frozenMember.Effective.Model)
	mcpCheck.NotEmpty(t, frozenMember.Workspace)
	_, err = app.dispatchPolicies.put(t.Context(), "user-alice", policy.Revision,
		dispatchPolicy{Tiers: []dispatchTier{{Key: "group", Agent: "claude", Model: "claude-opus-5-5", Effort: "medium"}}}, "changed-after-card")
	mcpCheck.NoError(t, err)
	approved = web.Request(http.MethodPost, "/v1/decisions/"+tierCard.DecisionID+"/answer", gin.H{"answer": "approval.approve"})
	mcpCheck.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	var frozenStart wire.SessionStart
	mcpCheck.NoError(t, groupAwaitFrame(t, frozenDaemon, wire.TypeSessionStart).Decode(&frozenStart))
	mcpCheck.Equal(t, "claude-sonnet-5-5", frozenStart.Model)
	mcpCheck.Equal(t, "high", frozenStart.Effort)
	mcpCheck.Equal(t, frozenMember.Workspace, frozenStart.Workspace)
	groupDaemonFrame(t, app, frozenDaemon, frozenMachine, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: frozenStart.RequestedSessionID, RequestID: frozenStart.RequestID, RunID: frozenStart.RunID, MachineID: frozenMachine,
		Agent: frozenStart.Agent, Vendor: "claude-code", Workspace: frozenStart.Workspace, StartedBy: "user-alice", TUI: true,
	})

	const invitedNickname = "Reviewer"
	call(invitedSession, "kite_group_set_nickname", gin.H{"groupId": groupID, "nickname": invitedNickname}, &member)
	mcpCheck.Equal(t, invitedNickname, member.Name)
	invitedID := member.MemberID
	mcpCheck.NotEmpty(t, invitedID)

	closeTopic := func(id, markdown string) wire.GroupTopicView {
		t.Helper()
		var ending, ended wire.GroupTopicView
		call(moderatorSession, "kite_group_end_topic", gin.H{"groupId": groupID, "writer": "member", "writerMemberId": moderatorID}, &ending)
		mcpCheck.Equal(t, id, ending.TopicID)
		mcpCheck.Equal(t, "ending", ending.State)
		mcpCheck.Equal(t, moderatorID, ending.WriterMemberID)
		call(moderatorSession, "kite_group_submit_minutes", gin.H{"groupId": groupID, "topicId": id, "markdown": markdown}, &ended)
		mcpCheck.Equal(t, id, ended.TopicID)
		mcpCheck.Equal(t, "ended", ended.State)
		mcpCheck.NotEmpty(t, ended.MinutesLink)
		return ended
	}

	// Creation opens the first topic. Finalize it before opening the one under discussion.
	closeTopic(openingID, "## 摘要\n- 完成开场。")
	const topicTitle = "Review pilot"
	var topic wire.GroupTopicView
	call(moderatorSession, "kite_group_start_topic", gin.H{"groupId": groupID, "title": topicTitle}, &topic)
	mcpCheck.NotEmpty(t, topic.TopicID)
	mcpCheck.NotEqual(t, openingID, topic.TopicID)
	mcpCheck.Equal(t, topicTitle, topic.Title)
	mcpCheck.Equal(t, "discussing", topic.State)

	const remark = "同意先试用。\n\n- 周五复核预算。"
	var said struct{ Message wire.GroupMessageView }
	call(invitedSession, "kite_group_say", gin.H{"groupId": groupID, "text": remark}, &said)
	mcpCheck.Equal(t, topic.TopicID, said.Message.TopicID)
	mcpCheck.Equal(t, invitedID, said.Message.AuthorMemberID)
	mcpCheck.Equal(t, remark, said.Message.Text)
	mcpCheck.True(t, said.Message.Seq > 0, "speech did not receive a sequence number")

	const markdown = "## 摘要\n- 先做小规模试用。\n\n## 结论\n周五复核预算。\n\n## 分歧\n试用范围待确认。\n\n## 待定\n指定复核人。"
	ended := closeTopic(topic.TopicID, markdown)
	const minutesPath = "纪要/Review pilot.md"
	minutesURL, err := url.Parse(ended.MinutesLink)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "kite-group", minutesURL.Scheme)
	mcpCheck.Equal(t, groupID, minutesURL.Host)
	mcpCheck.Equal(t, "/files/"+minutesPath, minutesURL.Path)
	mcpCheck.Equal(t, "1", minutesURL.Query().Get("version"))
	var minutes struct {
		Text      string
		Truncated bool
	}
	call(moderatorSession, "kite_group_read_file", gin.H{"groupId": groupID, "path": minutesPath, "version": 1}, &minutes)
	mcpCheck.Equal(t, markdown, minutes.Text)
	mcpCheck.False(t, minutes.Truncated)

	// Keep the codename short and distinct across runs sharing the CI database.
	draftName := "GW-" + rand.Text()[:9]
	var draft struct{ ActionID, Codename string }
	call(moderatorSession, "kite_group_to_action_draft", gin.H{
		"groupId": groupID, "topicId": topic.TopicID, "codename": draftName,
	}, &draft)
	mcpCheck.NotEmpty(t, draft.ActionID)
	mcpCheck.Equal(t, draftName, draft.Codename)
	var found struct{ Actions []actionHeadView }
	call(moderatorSession, "kite_find_action", gin.H{"query": draftName}, &found)
	mcpCheck.Len(t, found.Actions, 1)
	mcpCheck.Equal(t, draft.ActionID, found.Actions[0].ID)
	mcpCheck.Equal(t, "draft", found.Actions[0].State)
	mcpCheck.Equal(t, "目标.md", found.Actions[0].GoalDoc)
	var goal docSlice
	call(moderatorSession, "kite_read_action_doc", gin.H{"actionId": draft.ActionID, "path": "目标.md", "version": 1}, &goal)
	mcpCheck.Equal(t, 1, goal.Version)
	mcpCheck.False(t, goal.Truncated)
	mcpCheck.Contains(t, goal.Text, markdown)
	mcpCheck.Contains(t, goal.Text, "]("+ended.MinutesLink+")")
}
