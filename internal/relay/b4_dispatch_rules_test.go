package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

func b4AppSuccess(t *testing.T, reply wire.AppCallReply, out any) {
	t.Helper()
	mcpCheck.Equal(t, "done", reply.Status, reply.Code, string(reply.Result))
	var rpc struct {
		Content           []struct{ Type, Text string } `json:"content"`
		StructuredContent json.RawMessage               `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(reply.Result, &rpc))
	raw := rpc.StructuredContent
	if len(raw) == 0 {
		for _, part := range rpc.Content {
			trimmed := strings.TrimSpace(part.Text)
			if trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[') {
				raw = []byte(trimmed)
				break
			}
		}
	}
	mcpCheck.True(t, len(raw) > 0, "app result has no JSON", string(reply.Result))
	mcpCheck.NoError(t, json.Unmarshal(raw, out))
}

func b4AppStructured(t *testing.T, reply wire.AppCallReply, out any) {
	t.Helper()
	var rpc struct {
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	mcpCheck.NoError(t, json.Unmarshal(reply.Result, &rpc))
	mcpCheck.True(t, len(rpc.StructuredContent) > 0, string(reply.Result))
	mcpCheck.NoError(t, json.Unmarshal(rpc.StructuredContent, out))
}

type b4TeamPolicy struct {
	singleUserPolicy
	relaytest.MCPPlugin
	app    *App
	actor  string
	teamID string
}

func (p *b4TeamPolicy) TeamDispatchScope(_ context.Context, actor, _ string, _ bool) (string, error) {
	if p.actor != "" && actor != p.actor {
		return "", fmt.Errorf("team_member_disabled")
	}
	return p.teamID, nil
}

func (p *b4TeamPolicy) ValidateTeamDispatchPolicy(context.Context, string, ext.DispatchPolicy) error {
	return nil
}

func (p *b4TeamPolicy) TeamDispatchPolicyView(ctx context.Context, teamID string) (ext.DispatchPolicyView, error) {
	rec, err := p.app.dispatchPolicies.get(ctx, "team:"+teamID)
	if err != nil {
		return ext.DispatchPolicyView{}, err
	}
	view := ext.DispatchPolicyView{
		Team: true, Revision: rec.Revision, DefaultTier: rec.Policy.DefaultTier,
		Tiers: []ext.DispatchTierStateView{}, TierKeys: dispatchTierKeyViews(rec.Policy),
		Machines: p.app.dispatchMachineOptions(ctx, p.actor), MaxTiers: dispatchTierMaxCount,
		RecommendedTiers: []ext.DispatchTierRecommendation{},
	}
	for _, tier := range rec.Policy.Tiers {
		view.Tiers = append(view.Tiers, ext.DispatchTierStateView{DispatchTier: tier, Name: dispatchTierName(tier), Machines: []ext.DispatchTierMachineView{}})
	}
	return view, nil
}

func b4SeedModelMachine(t *testing.T, app *App, owner, machine string) {
	t.Helper()
	dc := seedOwnedMachine(app, owner, machine, "")
	dc.ttyModelCap = true
	const model = "claude-sonnet-4-5"
	info := AgentInfo{
		Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle,
		Caps:   &wire.AgentCaps{Dispatchable: true},
		Models: []string{model}, ModelLabels: map[string]string{model: "Sonnet 4.5"},
	}
	app.registry.ApplyReportedAgents(machine, []AgentInfo{info}, MachineScope{})
}

// TestAppSavesDispatchPolicyDirectly covers C1 and C2: a signed application
// saves tiers directly without a new card while an agent still gets its card,
// replays and conflicts behave by content, occupied tiers stay protected, and
// includeOptions/modelLabels work for both personal and team views.
func TestAppSavesDispatchPolicyDirectly(t *testing.T) {
	app, router, _ := setupMCP(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	token, actor := "b4disp"+suffix, "user-b4disp"+suffix
	teamID := "team-b4-" + suffix
	ctx := t.Context()
	web := relaytestHTTP(router, token)
	if app.dispatchPolicies.db != nil {
		_, err := app.dispatchPolicies.db.ExecContext(ctx, `DELETE FROM account_dispatch_policy WHERE owner IN (?,?)`, actor, "team:"+teamID)
		mcpCheck.NoError(t, err)
		t.Cleanup(func() {
			_, _ = app.dispatchPolicies.db.ExecContext(context.Background(), `DELETE FROM account_dispatch_policy WHERE owner IN (?,?)`, actor, "team:"+teamID)
		})
	}

	b4SeedModelMachine(t, app, actor, "m-b4disp-"+suffix)
	installed := installWriteTestApp(t, app, router, token, "b4d", "official", "dispatch_policy_manage")
	chooseWritePermission(t, router, token, installed, gin.H{"dispatch_policy_manage": "allow"})

	decisionCount := func() int {
		list, err := app.decisions.ListDecisions(ctx, actor, false, 500)
		mcpCheck.NoError(t, err)
		return len(list)
	}
	decisionsBefore := decisionCount()

	policyA := gin.H{
		"tiers":       []any{gin.H{"label": "设计", "description": "设计档", "agent": "claude", "model": "claude-sonnet-4-5", "effort": "high"}},
		"defaultTier": "设计",
	}
	first := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "save-1", gin.H{"policy": policyA, "expectedRevision": 0})
	var saved ext.DispatchPolicyView
	b4AppSuccess(t, first, &saved)
	mcpCheck.Equal(t, uint64(1), saved.Revision)
	mcpCheck.Len(t, saved.Tiers, 1)
	mcpCheck.Equal(t, "设计", saved.Tiers[0].Label)
	key := saved.Tiers[0].Key
	mcpCheck.True(t, key != "")
	mcpCheck.Equal(t, key, saved.DefaultTier)
	mcpCheck.Equal(t, decisionsBefore, decisionCount(), "signed app save must not create a card")
	sawDispatchAudit := false
	for _, entry := range app.audit.Query(AuditQuery{Kind: AuditDispatchPolicy, Actor: actor, Limit: 50}) {
		if entry.Result == "ok" && strings.Contains(entry.Detail, "via=app install="+installed) {
			sawDispatchAudit = true
		}
	}
	mcpCheck.True(t, sawDispatchAudit, "dispatch policy audit must name the app install")

	// Replaying the same content with the old revision succeeds at the current revision.
	replay := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "save-replay", gin.H{"policy": policyA, "expectedRevision": 0})
	var replayed ext.DispatchPolicyView
	b4AppSuccess(t, replay, &replayed)
	mcpCheck.Equal(t, uint64(1), replayed.Revision)
	mcpCheck.Len(t, replayed.Tiers, 1)
	mcpCheck.Equal(t, key, replayed.Tiers[0].Key)
	rec, err := app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), rec.Revision)
	mcpCheck.Equal(t, decisionsBefore, decisionCount())

	// An explicit non-empty key that is not the stored key is not a content replay.
	keyMismatch := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "save-key-mismatch", gin.H{
		"policy": gin.H{
			"tiers":       []any{gin.H{"key": "implement", "label": "设计", "description": "设计档", "agent": "claude", "model": "claude-sonnet-4-5", "effort": "high"}},
			"defaultTier": "设计",
		},
		"expectedRevision": 0,
	})
	mcpCheck.Equal(t, "failed", keyMismatch.Status)
	mcpCheck.Equal(t, "conflict", keyMismatch.Code)

	// Different content with the old revision conflicts and returns the current view.
	policyB := gin.H{
		"tiers":       []any{gin.H{"key": key, "label": "设计", "description": "设计档", "agent": "claude", "model": "claude-sonnet-4-5", "effort": "medium"}},
		"defaultTier": "设计",
	}
	conflictReply := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "save-conflict", gin.H{"policy": policyB, "expectedRevision": 0})
	mcpCheck.Equal(t, "failed", conflictReply.Status)
	mcpCheck.Equal(t, "conflict", conflictReply.Code)
	var conflict struct {
		Code    string                 `json:"code"`
		Error   string                 `json:"error"`
		Message string                 `json:"message"`
		Current ext.DispatchPolicyView `json:"current"`
	}
	b4AppStructured(t, conflictReply, &conflict)
	mcpCheck.Equal(t, "conflict", conflict.Code)
	mcpCheck.Equal(t, uint64(1), conflict.Current.Revision)
	mcpCheck.Len(t, conflict.Current.Tiers, 1)
	mcpCheck.Equal(t, "high", conflict.Current.Tiers[0].Effort)
	rec, err = app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), rec.Revision)

	// An application save never accepts a confirmation token.
	tokenReply := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "save-token", gin.H{
		"policy": policyB, "expectedRevision": 1, "confirmationToken": "self-confirmed",
	})
	mcpCheck.Equal(t, "failed", tokenReply.Status)
	mcpCheck.Equal(t, "invalid_arguments", tokenReply.Code)
	rec, err = app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), rec.Revision)

	// An occupied tier cannot be deleted and the error names the action holding it.
	now := time.Now().UTC()
	usedTask := AgentTask{
		ID: "tk_b4used" + suffix, Owner: actor, Title: "占用分档的行动", Codename: "占档" + suffix,
		CodenameKey: "占档" + suffix, State: actionStateActive,
		LaunchJSON: fmt.Sprintf(`{"tier":%q}`, key), CreatedAt: now, UpdatedAt: now,
	}
	mcpCheck.NoError(t, app.tasks.CreateTask(ctx, usedTask))
	deleteReply := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "delete-in-use", gin.H{
		"policy": gin.H{"tiers": []any{}, "defaultTier": ""}, "expectedRevision": 1,
	})
	mcpCheck.Equal(t, "failed", deleteReply.Status)
	mcpCheck.Equal(t, "tier_in_use", deleteReply.Code)
	var inUse struct {
		Code       string                  `json:"code"`
		References []dispatchTierReference `json:"references"`
	}
	b4AppStructured(t, deleteReply, &inUse)
	mcpCheck.Len(t, inUse.References, 1)
	mcpCheck.Equal(t, "action", inUse.References[0].Kind)
	mcpCheck.Equal(t, usedTask.ID, inUse.References[0].ID)
	mcpCheck.Equal(t, key, inUse.References[0].TierKey)
	rec, err = app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), rec.Revision)
	mcpCheck.Len(t, rec.Policy.Tiers, 1)

	// The same tool called by an agent still asks the user with a consent card.
	agentBefore := decisionCount()
	agentRaw, _ := json.Marshal(gin.H{"expectedRevision": 1, "policy": policyB, "idempotencyKey": "b4-agent-card"})
	agentOut, err := app.agentToolCall(ctx, agentCredential{ID: "b4disp-agent-" + suffix, Owner: actor, Scopes: agentScopes},
		sessiontools.UpdateDispatchPolicy, agentRaw)
	mcpCheck.NoError(t, err)
	agentBody, _ := json.Marshal(agentOut)
	var agentReceipt struct {
		Status     string `json:"status"`
		DecisionID string `json:"decisionId"`
		Kind       string `json:"kind"`
	}
	mcpCheck.NoError(t, json.Unmarshal(agentBody, &agentReceipt))
	mcpCheck.Equal(t, "user_decision_required", agentReceipt.Status)
	mcpCheck.True(t, strings.HasPrefix(agentReceipt.DecisionID, approvalIDPrefix))
	mcpCheck.Equal(t, approvalDispatchPolicy, agentReceipt.Kind)
	mcpCheck.Equal(t, agentBefore+1, decisionCount())
	if ap, ok := app.approvalOf(agentReceipt.DecisionID); !ok || ap.Payload.App != nil {
		t.Fatalf("agent dispatch card must be a tool card, not an app card: %+v", ap.Payload)
	}

	// C2: reading personal options off/on and model display names.
	noOptionsReply := postAppWrite(t, web, installed, sessiontools.GetDispatchPolicy, "get-no-options", gin.H{"includeOptions": false})
	var noOptions ext.DispatchPolicyView
	b4AppSuccess(t, noOptionsReply, &noOptions)
	mcpCheck.Len(t, noOptions.Machines, 0)
	withOptionsReply := postAppWrite(t, web, installed, sessiontools.GetDispatchPolicy, "get-options", gin.H{"includeOptions": true})
	var withOptions ext.DispatchPolicyView
	b4AppSuccess(t, withOptionsReply, &withOptions)
	mcpCheck.True(t, len(withOptions.Machines) > 0, "includeOptions=true must return machine options")
	foundPersonalLabel := false
	for _, machine := range withOptions.Machines {
		for _, agent := range machine.Agents {
			if agent.Agent != "claude" || len(agent.Models) == 0 {
				continue
			}
			for _, model := range agent.Models {
				if agent.ModelLabels[model] == "Sonnet 4.5" {
					foundPersonalLabel = true
				}
			}
		}
	}
	mcpCheck.True(t, foundPersonalLabel, "personal modelLabels missing: %+v", withOptions.Machines)

	// P0-1: a machine-scoped credential must not enumerate machines outside its range.
	allowedMachine := "m-b4disp-" + suffix
	seedOwnedMachine(app, actor, "m-b4disp-other-"+suffix, "")
	limitedCred := agentCredential{ID: "b4disp-limited-" + suffix, Owner: actor, Scopes: agentScopes, Machines: []string{allowedMachine}}
	limitedRaw, _ := json.Marshal(gin.H{"includeOptions": true})
	limitedOut, err := app.agentToolCall(ctx, limitedCred, sessiontools.GetDispatchPolicy, limitedRaw)
	mcpCheck.NoError(t, err)
	limitedBody, _ := json.Marshal(limitedOut)
	var limitedView ext.DispatchPolicyView
	mcpCheck.NoError(t, json.Unmarshal(limitedBody, &limitedView))
	mcpCheck.Len(t, limitedView.Machines, 1)
	mcpCheck.Equal(t, allowedMachine, limitedView.Machines[0].MachineID)
	foundLimitedLabel := false
	for _, machine := range limitedView.Machines {
		for _, agent := range machine.Agents {
			for _, model := range agent.Models {
				if agent.ModelLabels[model] == "Sonnet 4.5" {
					foundLimitedLabel = true
				}
			}
		}
	}
	mcpCheck.True(t, foundLimitedLabel, "limited modelLabels missing: %+v", limitedView.Machines)

	// Team part: writes go to the team policy, never the personal one; both
	// success and conflict return the team view (keeping ignored) and team
	// options also get modelLabels.
	team := &b4TeamPolicy{app: app, actor: actor, teamID: teamID}
	app.caps.TeamPolicy = true
	app.plugins = append([]ext.RelayPlugin{team}, app.plugins...)

	policyTeam := gin.H{
		"tiers":       []any{gin.H{"label": "团队档", "description": "团队用途", "agent": "claude", "model": "claude-sonnet-4-5", "effort": "medium"}},
		"defaultTier": "团队档",
	}
	teamSave := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "team-save-1", gin.H{
		"teamId": teamID, "policy": policyTeam, "expectedRevision": 0,
	})
	var teamView ext.DispatchPolicyView
	b4AppSuccess(t, teamSave, &teamView)
	mcpCheck.Equal(t, uint64(1), teamView.Revision)
	mcpCheck.Len(t, teamView.Tiers, 1)
	mcpCheck.Equal(t, "团队档", teamView.Tiers[0].Label)
	mcpCheck.ElementsMatch(t, []string{"defaultTier"}, teamView.Ignored)
	personalRec, err := app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), personalRec.Revision)
	mcpCheck.Equal(t, "设计", personalRec.Policy.Tiers[0].Label)
	teamRec, err := app.dispatchPolicies.get(ctx, "team:"+teamID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), teamRec.Revision)
	mcpCheck.Equal(t, "团队档", teamRec.Policy.Tiers[0].Label)

	teamReplay := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "team-save-replay", gin.H{
		"teamId": teamID, "policy": policyTeam, "expectedRevision": 0,
	})
	var teamReplayView ext.DispatchPolicyView
	b4AppSuccess(t, teamReplay, &teamReplayView)
	mcpCheck.Equal(t, uint64(1), teamReplayView.Revision)
	mcpCheck.Len(t, teamReplayView.Tiers, 1)
	mcpCheck.Equal(t, "团队档", teamReplayView.Tiers[0].Label)
	mcpCheck.ElementsMatch(t, []string{"defaultTier"}, teamReplayView.Ignored)

	policyTeamDiff := gin.H{
		"tiers":       []any{gin.H{"label": "团队新档", "description": "另一份", "agent": "claude", "model": "claude-sonnet-4-5", "effort": "low"}},
		"defaultTier": "团队新档",
	}
	teamConflictReply := postAppWrite(t, web, installed, sessiontools.UpdateDispatchPolicy, "team-conflict", gin.H{
		"teamId": teamID, "policy": policyTeamDiff, "expectedRevision": 0,
	})
	mcpCheck.Equal(t, "failed", teamConflictReply.Status)
	mcpCheck.Equal(t, "conflict", teamConflictReply.Code)
	var teamConflict struct {
		Code    string                 `json:"code"`
		Current ext.DispatchPolicyView `json:"current"`
	}
	b4AppStructured(t, teamConflictReply, &teamConflict)
	mcpCheck.Equal(t, uint64(1), teamConflict.Current.Revision)
	mcpCheck.Len(t, teamConflict.Current.Tiers, 1)
	mcpCheck.Equal(t, "团队档", teamConflict.Current.Tiers[0].Label)
	mcpCheck.ElementsMatch(t, []string{"defaultTier"}, teamConflict.Current.Ignored)
	personalRec, err = app.dispatchPolicies.get(ctx, actor)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, uint64(1), personalRec.Revision)
	mcpCheck.Equal(t, "设计", personalRec.Policy.Tiers[0].Label)

	teamNoOptionsReply := postAppWrite(t, web, installed, sessiontools.GetDispatchPolicy, "team-get-no-options", gin.H{"teamId": teamID, "includeOptions": false})
	var teamNoOptions ext.DispatchPolicyView
	b4AppSuccess(t, teamNoOptionsReply, &teamNoOptions)
	mcpCheck.Len(t, teamNoOptions.Machines, 0)
	teamOptionsReply := postAppWrite(t, web, installed, sessiontools.GetDispatchPolicy, "team-get-options", gin.H{"teamId": teamID, "includeOptions": true})
	var teamOptions ext.DispatchPolicyView
	b4AppSuccess(t, teamOptionsReply, &teamOptions)
	foundTeamLabel := false
	for _, machine := range teamOptions.Machines {
		for _, agent := range machine.Agents {
			for _, model := range agent.Models {
				if agent.ModelLabels[model] == "Sonnet 4.5" {
					foundTeamLabel = true
				}
			}
		}
	}
	mcpCheck.True(t, foundTeamLabel, "team modelLabels missing: %+v", teamOptions.Machines)
}

// TestAppManagesRules covers C3 through the application call interface: the
// full rule lifecycle with idempotent replay, rule-write audits, source checks,
// and kite_find_action's new empty-query recent list and limit.
func TestAppManagesRules(t *testing.T) {
	app, router, _ := setupMCP(t)
	app.rules = newMemRuleRepo()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000_000)
	token, actor := "b4rules"+suffix, "user-b4rules"+suffix
	foreignOwner := "user-b4rules-other" + suffix
	web := relaytestHTTP(router, token)
	installed := installWriteTestApp(t, app, router, token, "b4r", "official", "rules_manage")
	chooseWritePermission(t, router, token, installed, gin.H{"rules_manage": "allow"})

	ctx := t.Context()
	now := time.Now().UTC()
	endedAt := now.Add(-2 * time.Hour)
	seedTask := func(id, owner, codename, state string, created time.Time, ended *time.Time) {
		mcpCheck.NoError(t, app.tasks.CreateTask(ctx, AgentTask{
			ID: id, Owner: owner, Codename: codename, CodenameKey: codename, Title: codename, Brief: "测试行动",
			State: state, CreatedAt: created, UpdatedAt: created, EndedAt: ended,
		}))
	}
	endedID := "tk_b4r_ended_" + suffix
	activeID := "tk_b4r_active_" + suffix
	deletedID := "tk_b4r_deleted_" + suffix
	foreignID := "tk_b4r_other_" + suffix
	seedTask(endedID, actor, "已结束行动"+suffix, actionStateEnded, now.Add(-3*time.Hour), &endedAt)
	seedTask(activeID, actor, "进行中行动"+suffix, actionStateActive, now.Add(-time.Hour), nil)
	seedTask(deletedID, actor, "已删除行动"+suffix, actionStateActive, now.Add(-30*time.Minute), nil)
	mcpCheck.NoError(t, app.tasks.DeleteTask(ctx, actor, deletedID))
	seedTask(foreignID, foreignOwner, "别人的行动"+suffix, actionStateActive, now, nil)
	sourceMachine := "m-b4r-source-" + suffix
	seedOwnedMachine(app, actor, sourceMachine, "")
	sourceSession := "s-b4r-source-" + suffix
	mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: sourceSession, MachineID: sourceMachine, Agent: "claude", StartedBy: actor}))

	findRecent := func(key string, args gin.H) wire.AppCallReply {
		return postAppWrite(t, web, installed, sessiontools.FindAction, key, args)
	}
	type recentRow struct {
		ID       string     `json:"id"`
		Codename string     `json:"codename"`
		State    string     `json:"state"`
		EndedAt  *time.Time `json:"endedAt"`
	}
	var recent struct {
		Actions []map[string]json.RawMessage `json:"actions"`
	}
	b4AppSuccess(t, findRecent("find-recent", gin.H{}), &recent)
	mcpCheck.Len(t, recent.Actions, 2)
	for _, row := range recent.Actions {
		mcpCheck.Len(t, row, 4)
		for _, key := range []string{"id", "codename", "state", "endedAt"} {
			if _, ok := row[key]; !ok {
				t.Fatalf("recent action row missing %s: %v", key, row)
			}
		}
	}
	var recentRows struct {
		Actions []recentRow `json:"actions"`
	}
	b4AppSuccess(t, findRecent("find-recent-decode", gin.H{}), &recentRows)
	mcpCheck.Equal(t, activeID, recentRows.Actions[0].ID)
	mcpCheck.Equal(t, actionStateActive, recentRows.Actions[0].State)
	mcpCheck.True(t, recentRows.Actions[0].EndedAt == nil)
	mcpCheck.Equal(t, endedID, recentRows.Actions[1].ID)
	mcpCheck.Equal(t, actionStateEnded, recentRows.Actions[1].State)
	mcpCheck.True(t, recentRows.Actions[1].EndedAt != nil)

	var one struct {
		Actions []recentRow `json:"actions"`
	}
	b4AppSuccess(t, findRecent("find-limit-1", gin.H{"limit": 1}), &one)
	mcpCheck.Len(t, one.Actions, 1)
	mcpCheck.Equal(t, activeID, one.Actions[0].ID)
	var nullQuery struct {
		Actions []recentRow `json:"actions"`
	}
	b4AppSuccess(t, findRecent("find-null", gin.H{"query": nil}), &nullQuery)
	mcpCheck.Len(t, nullQuery.Actions, 2)
	badLimit := findRecent("find-limit-31", gin.H{"limit": 31})
	mcpCheck.Equal(t, "failed", badLimit.Status)
	mcpCheck.Equal(t, "invalid_arguments", badLimit.Code)
	badLimitZero := findRecent("find-limit-0", gin.H{"limit": 0})
	mcpCheck.Equal(t, "failed", badLimitZero.Status)
	mcpCheck.Equal(t, "invalid_arguments", badLimitZero.Code)
	whitespace := findRecent("find-whitespace", gin.H{"query": "   "})
	var wsRows struct {
		Actions []recentRow `json:"actions"`
	}
	b4AppSuccess(t, whitespace, &wsRows)
	mcpCheck.Len(t, wsRows.Actions, 2)
	for _, kind := range []string{"light", "all"} {
		badKind := findRecent("find-kind-"+kind, gin.H{"kind": kind})
		mcpCheck.Equal(t, "failed", badKind.Status, kind)
		mcpCheck.Equal(t, "invalid_arguments", badKind.Code, kind)
	}
	badQueryLimit := findRecent("find-query-limit-31", gin.H{"query": "进行中", "limit": 31})
	mcpCheck.Equal(t, "failed", badQueryLimit.Status)
	mcpCheck.Equal(t, "invalid_arguments", badQueryLimit.Code)

	var queried struct {
		Actions []actionHeadView `json:"actions"`
	}
	b4AppSuccess(t, findRecent("find-query", gin.H{"query": "进行中"}), &queried)
	mcpCheck.Len(t, queried.Actions, 1)
	mcpCheck.Equal(t, activeID, queried.Actions[0].ID)
	mcpCheck.Equal(t, "keyword", queried.Actions[0].MatchedBy)
	mcpCheck.Equal(t, "测试行动", queried.Actions[0].Brief)

	memoryAudits := func() int {
		n := 0
		for _, entry := range app.audit.Query(AuditQuery{Kind: AuditMemoryWrite, Actor: actor, Limit: 500}) {
			if strings.Contains(entry.Detail, "memory=rule") && strings.Contains(entry.Detail, "via=app install="+installed) {
				n++
			}
		}
		return n
	}
	postRule := func(key, tool string, args gin.H) wire.AppCallReply {
		return postAppWrite(t, web, installed, tool, key, args)
	}
	type ruleReceipt struct {
		Rule struct {
			ID      string `json:"id"`
			Seq     int    `json:"seq"`
			Version uint64 `json:"version"`
			Status  string `json:"status"`
			OneLine string `json:"oneLine"`
		} `json:"rule"`
		Retired []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"retired"`
		InUse    int    `json:"inUse"`
		Revision uint64 `json:"revision"`
		Replayed bool   `json:"replayed"`
	}
	sources := []any{gin.H{"kind": "action", "id": activeID, "label": "进行中行动", "at": now.Format(time.RFC3339)}}
	createArgs := gin.H{"oneLine": "提交前先读任务单", "detail": "初始说明", "scenes": []string{"member"}, "sources": sources}
	var created ruleReceipt
	b4AppSuccess(t, postRule("create-1", sessiontools.WriteRule, createArgs), &created)
	rule1 := created.Rule.ID
	rule1Seq := created.Rule.Seq
	mcpCheck.True(t, rule1 != "" && rule1Seq > 0)
	mcpCheck.Equal(t, uint64(1), created.Rule.Version)
	mcpCheck.Equal(t, "in_use", created.Rule.Status)
	mcpCheck.Equal(t, 1, memoryAudits())

	var replay ruleReceipt
	b4AppSuccess(t, postRule("create-1", sessiontools.WriteRule, createArgs), &replay)
	mcpCheck.Equal(t, rule1, replay.Rule.ID)
	mcpCheck.True(t, replay.Replayed)
	mcpCheck.Equal(t, 1, memoryAudits(), "idempotent replay must not add a rule audit")

	var updated ruleReceipt
	b4AppSuccess(t, postRule("update-1", sessiontools.UpdateRule, gin.H{"ruleId": rule1, "expectedVersion": 1, "detail": "改后的说明"}), &updated)
	mcpCheck.Equal(t, uint64(2), updated.Rule.Version)
	mcpCheck.Equal(t, "in_use", updated.Rule.Status)
	mcpCheck.Equal(t, 2, memoryAudits())

	var second ruleReceipt
	b4AppSuccess(t, postRule("create-2", sessiontools.WriteRule, gin.H{
		"oneLine": "发布当天回看错误率", "detail": "发布规则", "scenes": []string{"release"}, "sources": sources,
	}), &second)
	rule2 := second.Rule.ID
	rule2Seq := second.Rule.Seq
	mcpCheck.True(t, rule2 != "" && rule2 != rule1 && rule2Seq > rule1Seq)
	mcpCheck.Equal(t, 3, memoryAudits())

	var merged ruleReceipt
	b4AppSuccess(t, postRule("merge-1", sessiontools.MergeRules, gin.H{
		"ruleIds": []string{rule1, rule2}, "expectedVersions": map[string]uint64{rule1: 2, rule2: 1},
		"oneLine": "提交和发布都先看清单", "detail": "合并后的说明",
	}), &merged)
	rule3 := merged.Rule.ID
	rule3Seq := merged.Rule.Seq
	mcpCheck.True(t, rule3 != "" && rule3Seq > rule2Seq)
	mcpCheck.Len(t, merged.Retired, 2)
	mcpCheck.Equal(t, 4, memoryAudits())

	var retired ruleReceipt
	b4AppSuccess(t, postRule("retire-1", sessiontools.RetireRule, gin.H{"ruleId": rule3, "expectedVersion": 1, "reason": "不再需要"}), &retired)
	mcpCheck.Equal(t, uint64(2), retired.Rule.Version)
	mcpCheck.Equal(t, "retired", retired.Rule.Status)
	mcpCheck.Equal(t, 5, memoryAudits())

	var restored ruleReceipt
	b4AppSuccess(t, postRule("restore-1", sessiontools.RestoreRule, gin.H{"ruleId": rule3, "expectedVersion": 2}), &restored)
	mcpCheck.Equal(t, uint64(3), restored.Rule.Version)
	mcpCheck.Equal(t, "in_use", restored.Rule.Status)
	mcpCheck.Equal(t, 6, memoryAudits())

	var listed struct {
		Rules []ruleView `json:"rules"`
		InUse int        `json:"inUse"`
	}
	b4AppSuccess(t, postRule("list-1", sessiontools.ListRules, gin.H{"state": "in_use"}), &listed)
	mcpCheck.Len(t, listed.Rules, 1)
	mcpCheck.Equal(t, rule3, listed.Rules[0].ID)

	conflict := postRule("create-conflict", sessiontools.WriteRule, gin.H{
		"oneLine": "提交和发布都先看清单", "scenes": []string{"release"}, "sources": sources,
	})
	mcpCheck.Equal(t, "failed", conflict.Status)
	mcpCheck.Equal(t, "rule_conflict", conflict.Code)
	var conflictBody struct {
		Candidates []ruleCandidate `json:"candidates"`
	}
	b4AppStructured(t, conflict, &conflictBody)
	mcpCheck.True(t, len(conflictBody.Candidates) > 0 && conflictBody.Candidates[0].ID == rule3, "%+v", conflictBody)

	foreignSource := postRule("create-foreign", sessiontools.WriteRule, gin.H{
		"oneLine": "不该收的出处", "scenes": []string{"member"},
		"sources": []any{gin.H{"kind": "action", "id": foreignID, "label": "别人的行动"}},
	})
	mcpCheck.Equal(t, "failed", foreignSource.Status)
	mcpCheck.Equal(t, "rule_source_not_found", foreignSource.Code)
	sessionSource := postRule("create-session", sessiontools.WriteRule, gin.H{
		"oneLine": "会话出处", "scenes": []string{"member"},
		"sources": []any{gin.H{"kind": "session", "id": "s-not-an-action"}},
	})
	mcpCheck.Equal(t, "failed", sessionSource.Status)
	mcpCheck.Equal(t, "rule_source_invalid", sessionSource.Code)
	upperSource := postRule("create-upper-source", sessiontools.WriteRule, gin.H{
		"oneLine": "大小写出处", "scenes": []string{"member"},
		"Sources": []any{gin.H{"kind": "session", "id": sourceSession}},
	})
	mcpCheck.Equal(t, "failed", upperSource.Status)
	mcpCheck.Equal(t, "rule_source_invalid", upperSource.Code)
	mixedSource := postRule("create-mixed-source", sessiontools.WriteRule, gin.H{
		"oneLine": "双份出处", "scenes": []string{"member"},
		"sources": []any{gin.H{"kind": "action", "id": activeID, "label": "进行中行动"}},
		"Sources": []any{gin.H{"kind": "action", "id": activeID, "label": "进行中行动"}},
	})
	mcpCheck.Equal(t, "failed", mixedSource.Status)
	mcpCheck.Equal(t, "invalid_arguments", mixedSource.Code)
	nullSource := postRule("create-null-source", sessiontools.WriteRule, gin.H{
		"oneLine": "空出处", "scenes": []string{"member"}, "sources": nil,
	})
	mcpCheck.Equal(t, "failed", nullSource.Status)
	mcpCheck.Equal(t, "rule_source_invalid", nullSource.Code)
	badSourceShape := postRule("create-bad-source", sessiontools.WriteRule, gin.H{
		"oneLine": "怪出处", "scenes": []string{"member"}, "sources": "not-an-array",
	})
	mcpCheck.Equal(t, "failed", badSourceShape.Status)
	mcpCheck.Equal(t, "rule_source_invalid", badSourceShape.Code)
	mcpCheck.Equal(t, 6, memoryAudits(), "rejected writes must not add a rule audit")

	// P1-2: restricted credentials filter recent actions by machine without
	// backfilling past limit; unrestricted credentials keep shared-machine actions.
	allowedMachine := "m-b4r-allow-" + suffix
	blockedMachine := "m-b4r-block-" + suffix
	sharedMachine := "m-b4r-shared-" + suffix
	seedOwnedMachine(app, actor, allowedMachine, "")
	seedOwnedMachine(app, actor, blockedMachine, "")
	seedOwnedMachine(app, foreignOwner, sharedMachine, "")
	allowedSession := "s-b4r-allow-" + suffix
	blockedSession := "s-b4r-block-" + suffix
	sharedSession := "s-b4r-shared-" + suffix
	for _, session := range []struct{ id, machine string }{{allowedSession, allowedMachine}, {blockedSession, blockedMachine}, {sharedSession, sharedMachine}} {
		mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: session.id, MachineID: session.machine, Agent: "claude", StartedBy: actor}))
	}
	blockedAction := "tk_b4r_block_" + suffix
	allowedAction := "tk_b4r_allow_" + suffix
	sharedAction := "tk_b4r_shared_" + suffix
	for _, task := range []AgentTask{
		{ID: blockedAction, Owner: actor, Codename: "受限外机" + suffix, CodenameKey: "受限外机" + suffix, Title: "受限外机" + suffix, State: actionStateActive, MainSessionID: blockedSession, CreatedAt: now.Add(2 * time.Minute), UpdatedAt: now.Add(2 * time.Minute)},
		{ID: allowedAction, Owner: actor, Codename: "受限内机" + suffix, CodenameKey: "受限内机" + suffix, Title: "受限内机" + suffix, State: actionStateActive, MainSessionID: allowedSession, CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute)},
		{ID: sharedAction, Owner: actor, Codename: "共享机行动" + suffix, CodenameKey: "共享机行动" + suffix, Title: "共享机行动" + suffix, State: actionStateActive, MainSessionID: sharedSession, CreatedAt: now.Add(-4 * time.Hour), UpdatedAt: now.Add(-4 * time.Hour)},
	} {
		mcpCheck.NoError(t, app.tasks.CreateTask(ctx, task))
	}
	type recentPage struct {
		Actions []recentRow `json:"actions"`
	}
	findViaAgent := func(cred agentCredential, args gin.H) recentPage {
		raw, _ := json.Marshal(args)
		out, err := app.agentToolCall(ctx, cred, sessiontools.FindAction, raw)
		mcpCheck.NoError(t, err)
		body, _ := json.Marshal(out)
		var got recentPage
		mcpCheck.NoError(t, json.Unmarshal(body, &got))
		return got
	}
	limitedCred := agentCredential{ID: "b4r-limited-" + suffix, Owner: actor, Scopes: agentScopes, Machines: []string{allowedMachine}}
	limitOne := findViaAgent(limitedCred, gin.H{"limit": 1})
	mcpCheck.Equal(t, 0, len(limitOne.Actions), "filtering must not backfill past limit")
	limitTwo := findViaAgent(limitedCred, gin.H{"limit": 2})
	mcpCheck.Len(t, limitTwo.Actions, 1)
	mcpCheck.Equal(t, allowedAction, limitTwo.Actions[0].ID)
	unrestrictedCred := agentCredential{ID: "b4r-unrestricted-" + suffix, Owner: actor, Scopes: agentScopes}
	unrestrictedOut := findViaAgent(unrestrictedCred, gin.H{"limit": 10})
	foundShared := false
	for _, row := range unrestrictedOut.Actions {
		if row.ID == sharedAction {
			foundShared = true
		}
	}
	mcpCheck.True(t, foundShared, "unrestricted credential must keep its shared-machine action: %+v", unrestrictedOut.Actions)

	// P0-3: third-party rule cards use only readable #seq facts and rule text,
	// validate parameters/states/sources before issuing a card, and never leak rule UUIDs.
	decisionCount := func() int {
		list, err := app.decisions.ListDecisions(ctx, actor, false, 500)
		mcpCheck.NoError(t, err)
		return len(list)
	}
	third := installWriteTestApp(t, app, router, token, "b4rc", "third_party", "rules_manage")
	chooseWritePermission(t, router, token, third, gin.H{"rules_manage": "allow"})
	cardFor := func(reply wire.AppCallReply, variant string) actionApproval {
		t.Helper()
		mcpCheck.Equal(t, "needs_confirmation", reply.Status, reply.Code, string(reply.Result))
		ap := appCardFaceOfVariant(t, app, reply.CallID)
		mcpCheck.Equal(t, approvalAppAction, ap.Kind)
		mcpCheck.Equal(t, variant, ap.Payload.Variant)
		factsJSON, err := json.Marshal(ap.Payload.Facts)
		mcpCheck.NoError(t, err)
		mcpCheck.NotContains(t, string(factsJSON), "rule_")
		return ap
	}
	factParams := func(ap actionApproval, code string) []map[string]string {
		t.Helper()
		var out []map[string]string
		for _, fact := range ap.Payload.Facts {
			if fact.Code == code {
				out = append(out, fact.Params)
			}
		}
		return out
	}
	thirdWrite := postAppWrite(t, web, third, sessiontools.WriteRule, "tw-1", gin.H{
		"oneLine": "第三方写守则", "scenes": []string{"member"}, "sources": sources,
	})
	writeAP := cardFor(thirdWrite, appActionRuleWrite)
	writeLines := factParams(writeAP, "ruleLine")
	mcpCheck.Len(t, writeLines, 1)
	mcpCheck.Equal(t, "第三方写守则", writeLines[0]["line"])

	thirdUpdate := postAppWrite(t, web, third, sessiontools.UpdateRule, "tu-1", gin.H{
		"ruleId": rule3, "expectedVersion": 3, "oneLine": "第三方改后一句话",
	})
	updateAP := cardFor(thirdUpdate, appActionRuleUpdate)
	updateSeq := factParams(updateAP, "ruleSeq")
	mcpCheck.Len(t, updateSeq, 1)
	mcpCheck.Equal(t, fmt.Sprintf("%d", rule3Seq), updateSeq[0]["seq"])
	updateLine := factParams(updateAP, "ruleLine")
	mcpCheck.Len(t, updateLine, 1)
	mcpCheck.Equal(t, "第三方改后一句话", updateLine[0]["line"])

	var fourth ruleReceipt
	b4AppSuccess(t, postRule("create-4", sessiontools.WriteRule, gin.H{
		"oneLine": "发布前核对版本", "detail": "发布规则二", "scenes": []string{"release"}, "sources": sources,
	}), &fourth)
	rule4 := fourth.Rule.ID
	rule4Seq := fourth.Rule.Seq
	thirdMerge := postAppWrite(t, web, third, sessiontools.MergeRules, "tm-1", gin.H{
		"ruleIds": []string{rule3, rule4}, "expectedVersions": map[string]uint64{rule3: 3, rule4: 1},
		"oneLine": "第三方合并后一句话",
	})
	mergeAP := cardFor(thirdMerge, appActionRuleMerge)
	mergeSeqs := factParams(mergeAP, "ruleMerged")
	mcpCheck.Len(t, mergeSeqs, 1)
	mcpCheck.Equal(t, fmt.Sprintf("#%d, #%d", rule3Seq, rule4Seq), mergeSeqs[0]["seqs"])
	mergeLine := factParams(mergeAP, "ruleLine")
	mcpCheck.Len(t, mergeLine, 1)
	mcpCheck.Equal(t, "第三方合并后一句话", mergeLine[0]["line"])

	thirdRetire := postAppWrite(t, web, third, sessiontools.RetireRule, "tr-1", gin.H{
		"ruleId": rule4, "expectedVersion": 1, "reason": "第三方退役",
	})
	retireAP := cardFor(thirdRetire, appActionRuleRetire)
	retireSeq := factParams(retireAP, "ruleSeq")
	mcpCheck.Len(t, retireSeq, 1)
	mcpCheck.Equal(t, fmt.Sprintf("%d", rule4Seq), retireSeq[0]["seq"])
	retireLine := factParams(retireAP, "ruleLine")
	mcpCheck.Len(t, retireLine, 1)
	mcpCheck.Equal(t, "发布前核对版本", retireLine[0]["line"])

	thirdRestore := postAppWrite(t, web, third, sessiontools.RestoreRule, "to-1", gin.H{
		"ruleId": rule1, "expectedVersion": 2,
	})
	restoreAP := cardFor(thirdRestore, appActionRuleRestore)
	restoreSeq := factParams(restoreAP, "ruleSeq")
	mcpCheck.Len(t, restoreSeq, 1)
	mcpCheck.Equal(t, fmt.Sprintf("%d", rule1Seq), restoreSeq[0]["seq"])
	restoreLine := factParams(restoreAP, "ruleLine")
	mcpCheck.Len(t, restoreLine, 1)
	mcpCheck.Equal(t, "提交前先读任务单", restoreLine[0]["line"])

	beforeMissing := decisionCount()
	missingRule := postAppWrite(t, web, third, sessiontools.UpdateRule, "tu-missing", gin.H{
		"ruleId": "rule_missing_" + suffix, "expectedVersion": 1, "oneLine": "不会出卡",
	})
	mcpCheck.Equal(t, "failed", missingRule.Status)
	mcpCheck.Equal(t, "rule_not_found", missingRule.Code)
	mcpCheck.Equal(t, beforeMissing, decisionCount(), "missing rule must not create a card")
	badParams := postAppWrite(t, web, third, sessiontools.UpdateRule, "tu-bad", gin.H{
		"ruleId": rule3, "expectedVersion": 0, "oneLine": "参数不对",
	})
	mcpCheck.Equal(t, "failed", badParams.Status)
	mcpCheck.Equal(t, "invalid_arguments", badParams.Code)
	mcpCheck.Equal(t, beforeMissing, decisionCount())
	beforeSourceCard := decisionCount()
	cardSource := postAppWrite(t, web, third, sessiontools.WriteRule, "tw-src", gin.H{
		"oneLine": "大小写绕过", "scenes": []string{"member"},
		"Sources": []any{gin.H{"kind": "session", "id": sourceSession}},
	})
	mcpCheck.Equal(t, "failed", cardSource.Status)
	mcpCheck.Equal(t, "rule_source_invalid", cardSource.Code)
	mcpCheck.Equal(t, beforeSourceCard, decisionCount(), "bad sources must not create a card")
}
