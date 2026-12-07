package relay

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

func (h hostActions) DelegatedTaskHistory() ext.DelegatedTaskHistory { return h.a.delegations }

func (h hostActions) AppStores() ext.AppActionStores {
	tasks, dossier, decisions := h.a.tasks, h.a.dossier, h.a.decisions
	stores := ext.AppActionStores{HasTasks: tasks != nil, HasDocuments: dossier != nil, HasDecisions: decisions != nil}
	if tasks != nil {
		stores.GetTask = func(ctx context.Context, id string) (ext.AgentTask, bool, error) {
			task, found, err := tasks.GetTask(ctx, id)
			return ext.AgentTask(task), found, err
		}
		stores.TransitionTask = func(ctx context.Context, owner, id string, transition ext.TaskTransition) (ext.AgentTask, bool, error) {
			task, changed, err := tasks.TransitionTask(ctx, owner, id, transition)
			return ext.AgentTask(task), changed, err
		}
	}
	if dossier != nil {
		stores.GetDoc, stores.PutDoc = dossier.GetDoc, dossier.PutDoc
	}
	if dossier != nil && decisions != nil {
		stores.Overview = func(ctx context.Context, owner, id string) (ext.AppActionOverview, error) {
			return appActionOverview(ctx, dossier, decisions, owner, id)
		}
	}
	return stores
}

func appActionOverview(ctx context.Context, dossier ActionDossierStore, decisionsStore AgentDecisionStore, owner, id string) (ext.AppActionOverview, error) {
	criteria, _, err := dossier.ListCriteria(ctx, owner, id)
	if err != nil {
		return ext.AppActionOverview{}, err
	}
	docs, err := dossier.ListDocs(ctx, owner, id)
	if err != nil {
		return ext.AppActionOverview{}, err
	}
	todos, err := dossier.ListTodos(ctx, owner, id, true)
	if err != nil {
		return ext.AppActionOverview{}, err
	}
	decisions, err := decisionsStore.ListTaskDecisions(ctx, owner, id, 200)
	if err != nil {
		return ext.AppActionOverview{}, err
	}
	proposals, err := dossier.ListCriteriaProposals(ctx, owner, true, 200)
	if err != nil {
		return ext.AppActionOverview{}, err
	}
	waiting := false
	for _, todo := range todos {
		waiting = waiting || todo.Who == "user"
	}
	for _, decision := range decisions {
		waiting = waiting || decision.Status == ext.DecisionPending
	}
	for _, proposal := range proposals {
		waiting = waiting || (proposal.TaskID == id && proposal.effectiveStatus(time.Now()) == ext.DecisionPending)
	}
	// The underlying stores cap these reads. Do not turn a truncated negative
	// into a false claim that the user has nothing to answer.
	if !waiting && (len(decisions) == 200 || len(proposals) == 200) {
		return ext.AppActionOverview{}, errors.New("request_unavailable")
	}
	views := make([]ext.AppActionCriterion, len(criteria))
	for i, criterion := range criteria {
		views[i] = ext.AppActionCriterion{ID: criterion.ID, Title: criterion.Title, State: criterion.State}
	}
	return ext.AppActionOverview{Criteria: views, Documents: docs, WaitingForUser: waiting}, nil
}

func (h hostActions) ListTasksPage(ctx context.Context, owner string, query ext.AgentTaskPageQuery) ([]ext.AgentTask, error) {
	tasks, err := h.a.tasks.ListTasksPage(ctx, owner, query)
	if tasks == nil {
		return nil, err
	}
	result := make([]ext.AgentTask, len(tasks))
	for i, task := range tasks {
		result[i] = ext.AgentTask(task)
	}
	return result, err
}

func (h hostActions) EndTask(ctx context.Context, owner, id string, end ext.AgentTaskEnd) (ext.AgentTask, bool, error) {
	task, changed, err := h.a.tasks.EndTask(ctx, owner, id, AgentTaskEnd{
		At: end.At, Reason: end.Reason, Note: end.Note, By: end.By, Record: end.Record,
	})
	return ext.AgentTask(task), changed, err
}

func (h hostActions) GetGrant(id string) (ext.ShareGrant, bool) {
	grant, ok := h.a.shares.GetGrant(id)
	return publicShareGrant(grant), ok
}

func (h hostActions) LiveGrantsSnapshot() []ext.ShareGrant {
	grants := h.a.shares.LiveGrantsSnapshot()
	snapshot := make([]ext.ShareGrant, len(grants))
	for i, grant := range grants {
		snapshot[i] = publicShareGrant(grant)
	}
	return snapshot
}

func (h hostActions) GetInviteByHash(ctx context.Context, hash string) (*ext.ShareInvite, bool, error) {
	return h.a.shares.GetInviteByHash(ctx, hash)
}

func (h hostActions) TryClaimInvite(ctx context.Context, hash, claimer string, now time.Time) (bool, error) {
	return h.a.shares.TryClaimInvite(ctx, hash, claimer, now)
}

func (h hostActions) ClaimGrant(ctx context.Context, id, claimer string, now time.Time) (ext.ShareGrant, bool, error) {
	grant, ok, err := h.a.shares.ClaimGrant(ctx, id, claimer, now)
	return publicShareGrant(grant), ok, err
}

func (h hostActions) MintInvite(ctx context.Context, grant ext.ShareGrant) (ext.ShareInviteLinkResp, error) {
	link, err := h.a.mintInvite(ctx, ShareGrant{ID: grant.ID, MachineID: grant.MachineID, SharerAccount: grant.SharerAccount, GranteePhone: grant.GranteePhone})
	return ext.ShareInviteLinkResp(link), err
}

func publicShareGrant(grant ShareGrant) ext.ShareGrant {
	scope := ext.MachineScope(grant.Scope)
	scope.Agents = slices.Clone(scope.Agents)
	scope.Workspaces = slices.Clone(scope.Workspaces)
	scope.AgentOrder = slices.Clone(scope.AgentOrder)
	scope.AgentPermissions = maps.Clone(scope.AgentPermissions)
	view := ext.ShareGrant{
		ID: grant.ID, MachineID: grant.MachineID, SharerAccount: grant.SharerAccount, SharerPhone: grant.SharerPhone,
		GranteePhone: grant.GranteePhone, GranteeAccount: grant.GranteeAccount, Status: grant.Status,
		Scope: scope, CreatedAt: grant.CreatedAt, Revoked: grant.Revoked,
	}
	if grant.ExpiresAt != nil {
		expires := *grant.ExpiresAt
		view.ExpiresAt = &expires
	}
	if grant.AcceptedAt != nil {
		accepted := *grant.AcceptedAt
		view.AcceptedAt = &accepted
	}
	return view
}

func (h hostActions) CreateActionDraft(ctx context.Context, owner string, actor ext.DossierActor, input ext.CreateDraftInput) (ext.ActionHeadView, error) {
	draft, err := h.a.createActionDraft(ctx, owner, dossierActor(actor), createDraftInput{
		TaskID: input.TaskID, LaunchRequestHash: input.LaunchRequestHash, LaunchPending: input.LaunchPending,
		Codename: input.Codename, Brief: input.Brief, Goal: input.Goal,
		Launch: (*actionLaunchSpec)(input.Launch), Refs: input.Refs, LaunchClient: input.LaunchClient,
	})
	return ext.ActionHeadView{ID: draft.ID, Codename: draft.Codename}, err
}

func (h hostActions) PlanActionStart(ctx context.Context, owner string, actor ext.DossierActor, start ext.ActionStartParams) (ext.ActionStartPlan, error) {
	plan, err := h.a.planActionStart(ctx, owner, dossierActor(actor), start)
	if err != nil {
		return ext.ActionStartPlan{}, err
	}
	return ext.ActionStartPlan{
		Mode: plan.Mode, MachineName: plan.MachineName, SlotsRequired: plan.SlotsRequired, ExecutionParams: plan.executionParams,
		Params: ext.ActionLaunchSpec{Tier: plan.Params.Tier, MachineID: plan.Params.MachineID, Workspace: plan.Params.Workspace,
			Agent: plan.Params.Agent, Model: plan.Params.Model, Effort: plan.Params.Effort},
	}, nil
}

func (h hostActions) ShareRateLimit() gin.HandlerFunc { return rateLimitByActor(h.a.shareActorLimiter) }

func (h hostActions) GetTaskForClient(ctx context.Context, owner, client, taskID string) (ext.AgentTask, bool, error) {
	task, found, err := h.a.tasks.GetTaskForClient(ctx, owner, client, taskID)
	return ext.AgentTask(task), found, err
}

func (h hostActions) ListTasksForClient(ctx context.Context, owner, client, state string, limit int) ([]ext.AgentTask, error) {
	tasks, err := h.a.tasks.ListTasksForClient(ctx, owner, client, state, limit)
	if tasks == nil {
		return nil, err
	}
	out := make([]ext.AgentTask, len(tasks))
	for i, task := range tasks {
		out[i] = ext.AgentTask(task)
	}
	return out, err
}

func (hostActions) DecodeLaunch(raw string) ext.ActionLaunchSpec {
	return ext.ActionLaunchSpec(decodeLaunch(raw))
}

func (hostActions) GovernanceOf(task ext.AgentTask) (ext.ActionGovernance, error) {
	g, err := governanceOf(AgentTask(task))
	return ext.ActionGovernance{
		RepoLinkHints:    g.RepoLinkHints,
		CriterionRefs:    g.CriterionRefs,
		Policy:           g.Policy,
		Mode:             g.Mode,
		Binding:          ext.ActionBinding(g.Binding),
		UnlinkedProjects: g.UnlinkedProjects,
	}, err
}

func (h hostActions) LoadCodenameTask(ctx context.Context, owner, taskID string) (ext.AgentTask, error) {
	task, err := h.a.loadCodenameTask(ctx, owner, taskID)
	return ext.AgentTask(task), err
}

func (h hostActions) InstallProjectDocuments(source ext.ProjectDocuments) {
	h.a.projectDocuments = source
}

func (h hostActions) BackgroundParent() context.Context {
	return h.a.backgroundParent()
}

func (h hostActions) DeleteShare(c *gin.Context) {
	h.a.deleteShare(c)
}

func (h hostActions) DenyDemoCode(op string) gin.HandlerFunc {
	return h.a.denyDemoCode(op)
}

func (h hostActions) DossierErrorCode(err error) string {
	return h.a.dossierErrorCode(err)
}

func (h hostActions) EnsureFlickerLinks(ctx context.Context, owner, taskID string) error {
	return h.a.ensureFlickerLinks(ctx, owner, taskID)
}

func (h hostActions) PostCreateShare(c *gin.Context) {
	h.a.postCreateShare(c)
}

func (h hostActions) ReleaseHooks() ext.ReleaseGate {
	return h.a.releaseHooks()
}

func (h hostActions) RevokeInvitesForShare(ctx context.Context, shareID string) error {
	return h.a.revokeInvitesForShare(ctx, shareID)
}

func (h hostActions) StartKeyLock(taskID, key string) func() {
	return h.a.startKeyLock(taskID, key)
}

func (h hostActions) WriteDossierError(c *gin.Context, err error) {
	h.a.writeDossierError(c, err)
}

func (h hostActions) ActionRuntimeDuplicate(err error) bool {
	return actionRuntimeDuplicate(err)
}

func (h hostActions) BinaryDocSlice(doc ext.ActionDoc, offset, limit int) (ext.DocSlice, error) {
	return binaryDocSlice(doc, offset, limit)
}

func (h hostActions) DiscardConn(conn *sql.Conn) {
	discardConn(conn)
}

func (h hostActions) HashShareToken(plain string) string {
	return hashShareToken(plain)
}

func (h hostActions) MaskPhone(p string) string {
	return maskPhone(p)
}

func (h hostActions) NormalizeCodename(raw string) (display, key string, err error) {
	return normalizeCodename(raw)
}

func (h hostActions) NormalizePhone(p string) string {
	return normalizePhone(p)
}

func (h hostActions) Nosniff() gin.HandlerFunc {
	return nosniff()
}

func (h hostActions) ParseActionFileLink(raw string) (taskID, file string, version int, err error) {
	return parseActionFileLink(raw)
}

func (h hostActions) ReleaseProfileKey(owner, product string) string {
	return ext.ReleaseProfileKey(owner, product)
}

func (h hostActions) ValidDocPath(p string) bool {
	return validDocPath(p)
}

func (h hostActions) ValidReleaseScriptPath(path string) bool {
	return ext.ValidReleaseScriptPath(path)
}

func (h hostActions) AppLaunchCarrier(p ext.ActionStartParams) (ext.ActionStartParams, []string, error) {
	return appLaunchCarrier(p)
}

func (h hostActions) EffectiveScope(actor, machineID string) (ext.MachineScope, bool, error) {
	scope, allowed, err := h.a.effectiveScope(actor, machineID)
	return ext.MachineScope(scope), allowed, err
}

func (h hostActions) ExecuteActionStart(ctx context.Context, owner string, actor ext.DossierActor, start ext.ActionStartParams) (map[string]any, error) {
	return h.a.executeActionStart(ctx, owner, dossierActor(actor), start)
}

func (h hostActions) ReadBindingMilestones(ctx context.Context, task ext.AgentTask, binding ext.ActionBinding, allowMissing bool) ([]ext.ProjectMilestone, error) {
	return h.a.readBindingMilestones(ctx, AgentTask(task), ActionBinding(binding), allowMissing)
}

func (h hostActions) RetryFlickerLinks(owner string) { h.a.relinkFlickerForOwner(owner) }

func (a *App) relinkFlickerForOwner(owner string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if a.tasks == nil {
		return
	}
	tasks, err := a.tasks.ListCodenameTasks(ctx, owner)
	if err != nil {
		return
	}
	count := 0
	for _, task := range tasks {
		if task.State != "active" && task.State != "draft" {
			continue
		}
		g, err := governanceOf(task)
		if err != nil {
			continue
		}
		pending := false
		for _, p := range g.Binding.Projects {
			for _, l := range p.FlickerLinks {
				if l.State == "not_connected" || l.State == "unavailable" {
					pending = true
					break
				}
			}
		}
		if !pending {
			continue
		}
		_ = a.Actions().EnsureFlickerLinks(ctx, owner, task.ID)
		count++
		if count >= 20 {
			break
		}
	}
}
