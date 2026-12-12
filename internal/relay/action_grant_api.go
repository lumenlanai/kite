package relay

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_grant_api.go —— 行动内一次授权的 MCP 工具与网页接口（牵线 H-3）。规则见 action_grant.go。

// actionGrantStartSpec 是 grant_action_dispatch 预览下来、确认时原样执行的那次签票。
type actionGrantStartSpec struct {
	TaskID string          `json:"taskId"`
	Spec   actionGrantSpec `json:"spec"`
}

// grantSpecView 把一份范围说成人能核对的样子（机器带名字、不限的范围明说「不限」）。
func (a *App) grantSpecView(spec actionGrantSpec) map[string]any {
	machines := make([]actionGrantMachineView, 0, len(spec.Machines))
	for _, id := range spec.Machines {
		v := actionGrantMachineView{ID: id, Name: id, Online: a.hub != nil && a.hub.DaemonOnline(id)}
		if m, ok := a.registry.Get(id); ok {
			v.Name = machineLabel(m)
		}
		machines = append(machines, v)
	}
	agents, tiers := spec.Agents, spec.Tiers
	if agents == nil {
		agents = []string{}
	}
	if tiers == nil {
		tiers = []string{}
	}
	return map[string]any{
		"machines": machines, "agents": agents, "tiers": tiers,
		"agentsUnrestricted": len(agents) == 0, "tiersUnrestricted": len(tiers) == 0,
		"coversTidyingReportedMembers": true, "expiresWith": "action_end",
		// 不按工作区限定：直接起的成员可以落在已在线机器上的任意目录。
		"workspaceUnrestricted": true,
		"stillAsksYouFor":       []string{"ending_the_action", "quota_and_billing_changes", "sessions_outside_this_range"},
		// 同时最多几路是另一个设置，不在这份授权里。
		"concurrencyIsSeparate": true,
	}
}

// liveOwnedTask 读一条行动：必须是 owner 的、还没结束。
func (a *App) liveOwnedTask(ctx context.Context, owner, taskID string) (AgentTask, error) {
	if a.tasks == nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	if taskID == "" || !strings.HasPrefix(taskID, "tk_") || len(taskID) > 64 {
		return AgentTask{}, errors.New("task_not_found")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return AgentTask{}, errors.New("request_unavailable")
	}
	if !found || t.Owner != owner {
		return AgentTask{}, errors.New("task_not_found")
	}
	if t.EndedAt != nil {
		return AgentTask{}, hintedError{code: "action_ended", hint: "这个会话已经结束了，授权票随会话失效，不能再签。"}
	}
	return t, nil
}

// callerActionID：不给 actionId 时就是调用方（会话里的智能体）自己所在的行动。
func (a *App) callerActionID(c agentCredential, given string) string {
	if given != "" {
		return given
	}
	if caller := callerSessionOf(c); caller != "" {
		if s, ok := a.sessions.Get(caller); ok {
			return s.TaskID
		}
	}
	return ""
}

func notActionDispatcher() error {
	return hintedError{code: "not_action_dispatcher", hint: "只有这个会话当前的主持的对话、或派出这个会话的对话 / 凭据能管它的授权；其它对话请让用户在云鸢里操作。"}
}

func (a *App) agentGrantActionDispatch(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p struct {
		ActionID string `json:"actionId"`
		actionGrantSpec
		ConfirmationToken string `json:"confirmationToken"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.ActionID) > 64 {
		return nil, errors.New("invalid_arguments")
	}
	if p.ConfirmationToken != "" {
		if p.ActionID != "" || p.MaxMembers != 0 || p.Machines != nil || p.Agents != nil || p.Tiers != nil {
			return nil, errors.New("invalid_arguments")
		}
		return a.confirmAgentPreviewOnce(ctx, c.ID, p.ConfirmationToken, sessiontools.GrantActionDispatch, func(_ string, preview agentStartPreview) (any, error) {
			if preview.ActionGrant == nil {
				return nil, errors.New("invalid_confirmation")
			}
			t, err := a.liveOwnedTask(ctx, c.Owner, preview.ActionGrant.TaskID)
			if err != nil {
				return nil, err
			}
			// 确认时再核一遍：预览之后主对话可能已交接，原调用方不再有资格。
			if !a.mayManageGrant(ctx, c, t) {
				return nil, notActionDispatcher()
			}
			// 重签：以此刻的旧票为准再核一遍「只能收紧、沿用已用个数」（预览之后用户可能已收回或重签）。
			spec, prior, err := a.agentGrantSpecFor(ctx, c, t.ID, preview.ActionGrant.Spec)
			if err != nil {
				return nil, err
			}
			how := writeGrantFirst
			if prior != nil {
				how = writeGrantResign(prior.ID)
			}
			g, err := a.createActionGrant(ctx, t, spec, c.ID, grantViaAgent, how)
			if err != nil {
				return nil, err
			}
			return map[string]any{"status": "granted", "actionId": t.ID, "grant": a.actionGrantViewOf(ctx, g)}, nil
		})
	}
	t, err := a.liveOwnedTask(ctx, c.Owner, a.callerActionID(c, p.ActionID))
	if err != nil {
		return nil, err
	}
	if !a.mayManageGrant(ctx, c, t) {
		return nil, notActionDispatcher()
	}
	spec, prior, err := a.agentGrantSpecFor(ctx, c, t.ID, p.actionGrantSpec)
	if err != nil {
		return nil, err
	}
	token, err := ids.Random("")
	if err != nil {
		return nil, errors.New("preview_unavailable")
	}
	preview := agentStartPreview{
		Credential: c.ID, Expires: a.agentAuth.now().Add(5 * time.Minute), Tool: sessiontools.GrantActionDispatch,
		ActionGrant: &actionGrantStartSpec{TaskID: t.ID, Spec: spec},
	}
	if err := a.storeAgentPreview(ctx, digest.SHA256Hex(token), preview); err != nil {
		return nil, errors.New("preview_unavailable")
	}
	out := map[string]any{
		"status": "confirmation_required", "confirmationToken": token, "expiresAt": preview.Expires,
		"actionId": t.ID, "title": t.Title, "grant": a.grantSpecView(spec),
	}
	if prior != nil {
		// 重签：范围只能收紧；要放宽得用户在网页上重新设置。
		out["replaces"] = a.actionGrantViewOf(ctx, *prior)
		out["mayOnlyNarrow"] = true
	}
	return out, nil
}

// agentGrantSpecFor 把智能体发来的范围定下来：有旧票时没写的项沿用旧票、核对只收紧，
// 没有旧票就是第一次签；机器范围再受调用凭据限制。返回 prior 非空表示这是重签。
func (a *App) agentGrantSpecFor(ctx context.Context, c agentCredential, taskID string, in actionGrantSpec) (actionGrantSpec, *actionDispatchGrant, error) {
	in, prior, err := a.grantNarrowing(ctx, taskID, in)
	if err != nil {
		return in, prior, err
	}
	spec, err := a.normalizeGrantSpec(c.Owner, &c, in)
	if err != nil {
		return spec, prior, err
	}
	if prior != nil {
		if err := checkGrantNarrower(*prior, spec); err != nil {
			return spec, prior, err
		}
	}
	return spec, prior, nil
}

func (a *App) agentRevokeActionGrant(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p struct {
		ActionID string `json:"actionId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.ActionID) > 64 {
		return nil, errors.New("invalid_arguments")
	}
	taskID := a.callerActionID(c, p.ActionID)
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	if taskID == "" || !strings.HasPrefix(taskID, "tk_") {
		return nil, errors.New("task_not_found")
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner {
		return nil, errors.New("task_not_found")
	}
	changed, err := a.revokeActionGrant(ctx, t, "agent:"+c.ID)
	if err != nil {
		return nil, err
	}
	if !changed {
		return map[string]any{"status": "none", "actionId": t.ID}, nil
	}
	return map[string]any{"status": "revoked", "actionId": t.ID}, nil
}

// ── 网页 ─────────────────────────────────────────────────────────────────────

func (a *App) webGrantTask(c *gin.Context) (string, AgentTask, bool) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return "", AgentTask{}, false
	}
	if c.Request.Method != http.MethodGet && !a.requireHumanAction(c, "human_identity_required") {
		return "", AgentTask{}, false
	}
	if a.tasks == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return "", AgentTask{}, false
	}
	t, found, err := a.tasks.GetTask(c.Request.Context(), c.Param("id"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return "", AgentTask{}, false
	}
	if !found || t.Owner != actor {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return "", AgentTask{}, false
	}
	return actor, t, true
}

func writeGrantError(c *gin.Context, err error) {
	var h hintedError
	code := err.Error()
	if errors.As(err, &h) {
		code = h.code
	}
	status := http.StatusConflict
	switch code {
	case "invalid_grant", "invalid_arguments":
		status = http.StatusBadRequest
	case "machine_denied":
		status = http.StatusNotFound
	case "request_unavailable":
		status = http.StatusServiceUnavailable
	}
	c.JSON(status, gin.H{"error": code})
}

// getActionGrant：这条行动当前有效的授权票（没有就是 null）。
func (a *App) getActionGrant(c *gin.Context) {
	_, t, ok := a.webGrantTask(c)
	if !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"grant": a.activeGrantViewFor(c.Request.Context(), t)})
}

// putActionGrant：用户本人给一条还在进行的行动签票（覆盖旧票）。
func (a *App) putActionGrant(c *gin.Context) {
	actor, t, ok := a.webGrantTask(c)
	if !ok {
		return
	}
	var spec actionGrantSpec
	if decodeStrictJSONBody(c, 16<<10, &spec) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if t.EndedAt != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "action_ended"})
		return
	}
	spec, err := a.normalizeGrantSpec(actor, nil, spec)
	if err != nil {
		writeGrantError(c, err)
		return
	}
	g, err := a.createActionGrant(c.Request.Context(), t, spec, actor, grantViaWeb, writeGrantReplace)
	if err != nil {
		writeGrantError(c, err)
		return
	}
	v := a.actionGrantViewOf(c.Request.Context(), g)
	c.JSON(http.StatusOK, gin.H{"grant": v})
}

// deleteActionGrant：收回（立即生效，幂等）。
func (a *App) deleteActionGrant(c *gin.Context) {
	actor, t, ok := a.webGrantTask(c)
	if !ok {
		return
	}
	if _, err := a.revokeActionGrant(c.Request.Context(), t, "user:"+actor); err != nil {
		writeGrantError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"grant": nil})
}
