package relay

import (
	"context"
	"errors"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/wire"
)

func (h hostAgents) DeviceClock() time.Time { return h.a.agentAuth.now() }

func (h hostAgents) CreateDevice(ctx context.Context, device ext.AgentDevice) error {
	return h.a.agentAuth.createDevice(ctx, device)
}

func (h hostAgents) ChangeDevice(ctx context.Context, key string, byUser bool, update func(*ext.AgentDevice, func(ext.AgentCredential) error) (any, error)) (any, error) {
	return h.a.agentAuth.deviceChange(ctx, key, byUser, func(device *ext.AgentDevice, mint func(agentCredential) error) (any, error) {
		return update(device, func(credential ext.AgentCredential) error { return mint(agentCredential(credential)) })
	})
}

func (h hostAgents) AgentEvents() ext.AgentEventLog { return h.a.agentEvents }

func (hostAgents) ToolAllowed(caller ext.AgentCaller, name string) bool {
	return agentToolAllowed(agentCredential(caller), name)
}

func (h hostAgents) AgentSayHi() ext.AgentSayHiRepo { return h.a.agentSayHi }

func (hostAgents) MachineHasInstalledAgent(machine ext.Machine, agent string) bool {
	return machineHasInstalledAgent(Machine{
		ReportedAgents: coreInstalledAgentInfo(machine.ReportedAgents),
		Agents:         coreInstalledAgentInfo(machine.Agents),
	}, agent)
}

func coreInstalledAgentInfo(source []ext.AgentInfo) []AgentInfo {
	agents := make([]AgentInfo, len(source))
	for i, info := range source {
		agents[i] = AgentInfo{
			Name: info.Name, Vendor: info.Vendor, Installed: info.Installed,
			InstallState: info.InstallState, InstallSource: info.InstallSource,
		}
	}
	return agents
}

func (h hostAgents) EmitLoopEvent(owner, kind string, source *ext.SessionEventSource, decisionID, askerCredential string, detail map[string]any, dedupe string) {
	var session *Session
	if source != nil {
		session = &Session{
			ID: source.ID, MachineID: source.MachineID, Goal: source.Goal, Vendor: source.Vendor, TUI: source.TUI,
			Title: source.Title, TitleSource: source.TitleSource, TaskID: source.TaskID, TaskRole: source.TaskRole, TaskLane: source.TaskLane,
			DispatchedBySession: source.DispatchedBySession, DispatchedByCredential: source.DispatchedByCredential,
		}
	}
	h.a.emitLoopEvent(owner, kind, session, decisionID, askerCredential, detail, dedupe)
}

func (h hostAgents) NoteTaskSessionRemoved(source ext.RemovedTaskSession) error {
	return h.a.noteTaskSessionRemoved(Session{
		ID: source.ID, MachineID: source.MachineID, Title: source.Title, TitleSource: source.TitleSource,
		TaskID: source.TaskID, TaskRole: source.TaskRole, TaskLane: source.TaskLane, Agent: source.Agent,
		Workspace: source.Workspace, Goal: source.Goal, Code: source.Code, StartedAt: source.StartedAt,
		EndedAt: source.EndedAt, LastNotice: source.LastNotice,
	})
}

func (h hostAgents) LoadAgentPreview(ctx context.Context, key string) (ext.AgentStartPreview, error) {
	preview, err := h.a.loadAgentPreview(ctx, key)
	return publicAgentPreview(preview), err
}

func (h hostAgents) StoreAgentPreview(ctx context.Context, key string, preview ext.AgentStartPreview) error {
	return h.a.storeAgentPreview(ctx, key, coreAgentPreview(preview))
}

func (h hostAgents) CommitLaunchPreview(ctx context.Context, caller ext.AgentCaller, alias, token string, preview, replay ext.AgentStartPreview, retention time.Time) error {
	return h.a.commitLaunchPreview(ctx, agentCredential(caller), alias, token, coreAgentPreview(preview), coreAgentPreview(replay), retention)
}

func coreAgentPreview(preview ext.AgentStartPreview) agentStartPreview {
	return agentStartPreview{
		Credential: preview.Credential, Tool: preview.Tool, Expires: preview.Expires, RetainUntil: preview.RetainUntil,
		ActionDossier: preview.ActionDossier, AppReplay: preview.AppReplay, Desktop: preview.Desktop, Result: preview.Result,
	}
}

func (h hostAgents) ConfirmAgentPreviewOnce(ctx context.Context, caller ext.AgentCaller, token, tool string, run func(string, ext.AgentStartPreview) (any, error)) (any, error) {
	return h.a.confirmAgentPreviewOnce(ctx, agentCredential(caller).ID, token, tool, func(key string, preview agentStartPreview) (any, error) {
		return run(key, publicAgentPreview(preview))
	})
}

func publicAgentPreview(preview agentStartPreview) ext.AgentStartPreview {
	return ext.AgentStartPreview{
		Credential: preview.Credential, Tool: preview.Tool, Expires: preview.Expires, RetainUntil: preview.RetainUntil,
		ActionDossier: preview.ActionDossier, AppReplay: preview.AppReplay, Desktop: preview.Desktop, Result: preview.Result,
	}
}

func (h hostAgents) CacheTask(task ext.AgentTask) {
	h.a.cacheTask(AgentTask(task))
}

func (h hostAgents) FinishDecision(ctx context.Context, owner, id, status, answer, by, via string) (ext.AgentDecision, bool, error) {
	row, changed, err := h.a.finishDecision(ctx, owner, id, status, answer, by, via)
	return ext.AgentDecision(row), changed, err
}

func (h hostAgents) RecordReviewDecision(ctx context.Context, owner string, request wire.ReviewRequest, askerCredential, askerName string) (ext.AgentDecision, bool, error) {
	row, created, err := h.a.recordReviewDecision(ctx, owner, request, askerCredential, askerName)
	// 有智能体在等、又有选项要选的才通知；只用来记结果的卡和用户自己操作留下的提醒卡不打扰。
	if err == nil && created && len(request.Options) > 0 && (request.SessionID != "" || askerCredential != "") {
		h.a.emitDecisionNotice(row)
	}
	return ext.AgentDecision(row), created, err
}

func (h hostAgents) RuntimeKeyVault() ext.RuntimeKeyVault {
	if h.a.agentKeys == nil {
		return nil
	}
	return h.a.agentKeys.kt
}

func (h hostAgents) AgentAudit(c *gin.Context, kind, owner, name, source, id string) {
	h.a.agentAudit(c, kind, owner, name, source, id)
}

func (h hostAgents) AgentAuthOwner(c *gin.Context) (string, bool) {
	return h.a.agentAuthOwner(c)
}

func (h hostAgents) GetAgentKeySupport(c *gin.Context) {
	h.a.getAgentKeySupport(c)
}

func (h hostAgents) InvalidateReadiness(machine string) {
	h.a.invalidateReadiness(machine)
}

func (h hostAgents) PostAgentKeyStop(c *gin.Context) {
	h.a.postAgentKeyStop(c)
}

func (h hostAgents) ValidGrantScopes(scopes []string) bool {
	return h.a.validGrantScopes(scopes)
}

func (h hostAgents) AgentDecode(c *gin.Context, v any) bool {
	return agentDecode(c, v)
}

func (h hostAgents) AgentErr(c *gin.Context, e error) {
	agentErr(c, e)
}

func (h hostAgents) ValidAgentName(s string) bool {
	return validAgentName(s)
}

func (h hostAgents) ValidDecisionStatus(status string) bool {
	return validDecisionStatus(status)
}

func (h hostAgents) SayHiWindowForVendor(windows []ext.AgentSayHiWindow, vendor string) (ext.AgentSayHiWindow, bool) {
	return sayHiWindowForVendor(windows, vendor)
}

func (h hostAgents) SortAgentSayHiPolicies(policies []ext.AgentSayHiPolicy) {
	sortAgentSayHiPolicies(policies)
}

func (h hostAgents) ValidateAgentGrant(owner string, r *ext.AgentGrant) error {
	return h.a.validateAgentGrant(owner, r)
}

func (h hostAgents) RequestAgentInstall(ctx context.Context, actor, machineID, agent string, origin ext.AuditOrigin, target *ext.AgentInstallTarget) ext.AgentInstallResult {
	return h.a.requestAgentInstall(ctx, actor, machineID, agent, auditOrigin(origin), target)
}

func (h hostAgents) TaskMemberState(member ext.TaskMemberView) string {
	return h.a.taskMemberState(member)
}

func (h hostAgents) TaskMemberViews(ctx context.Context, task ext.AgentTask) ([]ext.TaskMemberView, error) {
	return h.a.taskMemberViews(ctx, AgentTask(task))
}

// commitLaunchPreview persists the preview and makes the draft count toward the same quota.
func (a *App) commitLaunchPreview(ctx context.Context, credential agentCredential, alias, token string, preview, replay agentStartPreview, retention time.Time) error {
	if a.agentAuth.db != nil {
		return a.agentAuth.storeAppLaunchPreview(ctx, credential, alias, token, preview, replay, retention)
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	store, ok := a.tasks.(*memAgentTaskStore)
	if !ok {
		return errors.New("preview_unavailable")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	task, ok := store.tasks[preview.ActionDossier.TaskID]
	if !ok || task.Owner != credential.Owner || task.LaunchClient != credential.ClientID || !task.LaunchPending || ext.AgentTask(task).CodenameState() != ext.ActionStateDraft {
		return errors.New("preview_unavailable")
	}
	drafts := 0
	for _, item := range store.tasks {
		if item.Owner == credential.Owner && item.State == ext.ActionStateDraft && item.DeletedAt == nil && item.EndedAt == nil && !item.LaunchPending {
			drafts++
		}
	}
	if drafts >= ext.ActionDraftLimit {
		return ext.ErrDraftLimit
	}
	for key, old := range a.agentAuth.previews {
		until := old.Expires
		if old.RetainUntil != nil && old.RetainUntil.After(until) {
			until = *old.RetainUntil
		}
		if !a.agentAuth.now().Before(until) {
			delete(a.agentAuth.previews, key)
		}
	}
	if len(a.agentAuth.previews) > 9998 {
		return errors.New("preview_unavailable")
	}
	a.agentAuth.previews[digest.SHA256Hex(token)] = preview
	if alias != "" {
		a.agentAuth.previews[alias] = replay
	}
	task.LaunchPending = false
	store.tasks[task.ID] = task
	return nil
}
