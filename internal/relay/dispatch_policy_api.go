package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// dispatch_policy_api.go —— 账号派活分档的读写入口：网页（GET / PUT /v1/dispatch-policy）与智能体
// （get_dispatch_policy / update_dispatch_policy）操作同一份服务端状态。
//
// 网页上改是用户本人的操作，直接写；智能体改会变更用户以后派活的默认，所以先预览、凭用户同意执行（确认幂等），
// 并带 expectedRevision：预览之后别处改过 → conflict，不覆盖。

const teamDispatchAgent = ext.TeamDispatchAgent

// dispatchPolicyUpdateSpec 是 update_dispatch_policy 预览下来、确认时原样写入的那次修改。
type dispatchPolicyUpdateSpec struct {
	ExpectedRevision uint64         `json:"expectedRevision"`
	Policy           dispatchPolicy `json:"policy"`
	TeamID           string         `json:"teamId,omitempty"`
	Ignored          []string       `json:"ignored,omitempty"`
}

func policyConflictError(current uint64) error {
	return hintedError{code: errPolicyConflict, hint: fmt.Sprintf("派活分档在你读取之后被改过（现在是第 %d 版）。重新用 get_dispatch_policy 读一遍，基于最新的再预览。", current)}
}

// applyDispatchPolicy 是网页与确认票共用的写入点：规整、比版本、落库、记审计。
func (a *App) applyDispatchPolicy(ctx context.Context, owner, by string, expected uint64, in dispatchPolicy) (dispatchPolicyRecord, error) {
	return a.writeDispatchPolicy(ctx, owner, by, expected, in, false)
}

func (a *App) writeDispatchPolicy(ctx context.Context, owner, by string, expected uint64, in dispatchPolicy, prepared bool) (dispatchPolicyRecord, error) {
	unlock := a.dispatchPolicies.lockOwner(owner)
	defer unlock()
	before, err := a.readDispatchPolicy(ctx, owner)
	if err != nil {
		return dispatchPolicyRecord{}, errors.New("request_unavailable")
	}
	if before.Revision != expected {
		return dispatchPolicyRecord{}, policyConflictError(before.Revision)
	}
	team := a.hasTeamPolicy() && strings.HasPrefix(owner, "team:")
	if team {
		in.DefaultTier = ""
	}
	// 删除默认档时清空，绝不自动选择另一档。
	if in.DefaultTier == before.Policy.DefaultTier && in.DefaultTier != "" {
		if _, ok := findDispatchTier(in, in.DefaultTier); !ok {
			in.DefaultTier = ""
		}
	}
	var next dispatchPolicy
	if prepared {
		next, err = normalizeDispatchPolicy(in, before.Policy)
	} else {
		next, err = prepareDispatchPolicy(before.Policy, in)
	}
	if err != nil {
		return dispatchPolicyRecord{}, err
	}
	if team {
		next.DefaultTier = before.Policy.DefaultTier
		if err := a.teamPolicy().ValidateTeamDispatchPolicy(ctx, strings.TrimPrefix(owner, "team:"), next); err != nil {
			return dispatchPolicyRecord{}, err
		}
	}
	a.stampDispatchPolicyModels(ctx, owner, &next, before.Policy)
	for _, tier := range next.Tiers {
		if code := a.checkAgentLaunch(owner, "", tier.Agent, true, true); code != "" {
			return dispatchPolicyRecord{}, errors.New(code)
		}
	}
	if err := a.checkDispatchTierDeletion(ctx, owner, before.Policy, next); err != nil {
		return dispatchPolicyRecord{}, err
	}
	rec, err := a.dispatchPolicies.put(ctx, owner, expected, next, by)
	if errors.Is(err, errDispatchPolicyConflict) {
		latest, _ := a.dispatchPolicies.get(ctx, owner)
		return dispatchPolicyRecord{}, policyConflictError(latest.Revision)
	}
	if err != nil {
		return dispatchPolicyRecord{}, errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditDispatchPolicy, Actor: owner, Result: "ok",
		Detail: appAuditDetail(ctx, fmt.Sprintf("by=%s revision=%d changes=%d", by, rec.Revision, len(describeDispatchPolicyChange(before.Policy, next, nil))))})
	return rec, nil
}

// tierModelNamer 把一档里的模型取成回执字段（键、显示名、厂商）；nil 时只用这一档随键存下的快照。
type tierModelNamer func(t dispatchTier) modelFields

// dispatchTierShown 是回执里的一档：model 是回填用的键，另附给人看的 modelLabel / provider / providerLabel。
type dispatchTierShown struct {
	dispatchTier
	ProviderLabel string `json:"providerLabel,omitempty"`
}

func shownDispatchTiers(tiers []dispatchTier, name tierModelNamer) []dispatchTierShown {
	out := make([]dispatchTierShown, 0, len(tiers))
	for _, t := range tiers {
		shown := dispatchTierShown{dispatchTier: t}
		if t.Agent != "" && t.Model != "" && name != nil {
			fields := name(t)
			shown.ModelLabel, shown.Provider, shown.ProviderLabel = fields.ModelLabel, fields.Provider, fields.ProviderLabel
		}
		out = append(out, shown)
	}
	return out
}

// describeDispatchPolicyChange 把改前改后的差别说成人话（预览给用户看、审计只记条数）。
// 模型一律说显示名，不露各家的原值写法；name 为空时只用通用命名规则。
func describeDispatchPolicyChange(before, after dispatchPolicy, name tierModelNamer) []string {
	out, keys, seen := []string{}, []string{}, map[string]bool{}
	for _, p := range []dispatchPolicy{before, after} {
		for _, t := range p.Tiers {
			if !seen[t.Key] {
				seen[t.Key] = true
				keys = append(keys, t.Key)
			}
		}
	}
	for _, k := range keys {
		old, hadOld := findDispatchTier(before, k)
		now, hasNow := findDispatchTier(after, k)
		switch {
		case !hadOld:
			out = append(out, fmt.Sprintf("新增「%s」：%s；用途：%s", dispatchTierName(now), describeDispatchTier(now, name), now.Description))
		case !hasNow:
			message := fmt.Sprintf("删除「%s」（原来是 %s）", dispatchTierName(old), describeDispatchTier(old, name))
			if before.DefaultTier == k {
				message += "；默认会被清空"
			}
			out = append(out, message)
		default:
			if dispatchTierName(old) != dispatchTierName(now) {
				out = append(out, fmt.Sprintf("改名：「%s」→「%s」", dispatchTierName(old), dispatchTierName(now)))
			}
			if old.Description != now.Description {
				out = append(out, fmt.Sprintf("「%s」用途：%s → %s", dispatchTierName(now), old.Description, now.Description))
			}
			if old.Agent != now.Agent || old.Model != now.Model || old.Effort != now.Effort {
				out = append(out, fmt.Sprintf("「%s」：%s → %s", dispatchTierName(now), describeDispatchTier(old, name), describeDispatchTier(now, name)))
			}
		}
	}
	oldOrder, newOrder := []string{}, []string{}
	for _, t := range before.Tiers {
		if _, ok := findDispatchTier(after, t.Key); ok {
			oldOrder = append(oldOrder, t.Key)
		}
	}
	for _, t := range after.Tiers {
		if _, ok := findDispatchTier(before, t.Key); ok {
			newOrder = append(newOrder, t.Key)
		}
	}
	if strings.Join(oldOrder, ",") != strings.Join(newOrder, ",") {
		out = append(out, "调整档位顺序")
	}
	if before.DefaultTier != after.DefaultTier {
		if after.DefaultTier == "" {
			out = append(out, "取消默认档位")
		} else if entry, ok := findDispatchTier(after, after.DefaultTier); ok {
			out = append(out, fmt.Sprintf("默认档位改为「%s」", dispatchTierName(entry)))
		}
	}
	return out
}

func describeDispatchTier(t dispatchTier, name tierModelNamer) string {
	if t.Agent == "" {
		return "尚未配置智能体"
	}
	parts := []string{t.Agent}
	if t.Model != "" {
		// 展示给人的一律是显示名；没有取名函数时用随键存下的快照，再没有就写「不在可选清单里的模型」。
		label := t.ModelLabel
		if name != nil {
			label = name(t).ModelLabel
		}
		if label == "" {
			label = agenttext.T(agenttext.ZH, "model.not_listed", nil)
		}
		parts = append(parts, label)
	}
	if t.Effort != "" {
		parts = append(parts, t.Effort)
	}
	return strings.Join(parts, " / ")
}

// ── 智能体 ───────────────────────────────────────────────────────────────────

func (a *App) agentGetDispatchPolicy(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		TeamID string `json:"teamId"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || !a.hasTeamPolicy() && p.TeamID != "" {
		return nil, errors.New("invalid_arguments")
	}
	if a.hasTeamPolicy() {
		team, err := a.teamPolicy().TeamDispatchScope(ctx, c.Owner, p.TeamID, false)
		if err != nil {
			return nil, err
		}
		return a.teamPolicy().TeamDispatchPolicyView(ctx, team)
	}
	view, err := a.dispatchPolicyViewFor(ctx, c.Owner, false)
	if err != nil {
		return nil, err
	}
	// 机器范围收窄到这个凭据能用的机器。
	for i := range view.Tiers {
		kept := view.Tiers[i].Machines[:0]
		for _, m := range view.Tiers[i].Machines {
			if a.agentMachineAllowed(c, m.MachineID) {
				kept = append(kept, m)
			}
		}
		view.Tiers[i].Machines = kept
	}
	return view, nil
}

const approvalDispatchPolicy = "dispatch_policy"

func (a *App) agentUpdateDispatchPolicy(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.UpdateDispatchPolicy, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalDispatchPolicy, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p struct {
		Policy           *dispatchPolicy `json:"policy"`
		ExpectedRevision *uint64         `json:"expectedRevision"`
		TeamID           string          `json:"teamId"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || !a.hasTeamPolicy() && p.TeamID != "" {
		return nil, errInvalidArguments
	}
	target := c.Owner
	if p.Policy == nil || p.ExpectedRevision == nil {
		return nil, errors.New("invalid_arguments")
	}
	if a.hasTeamPolicy() {
		team, err := a.teamPolicy().TeamDispatchScope(ctx, c.Owner, p.TeamID, true)
		if err != nil {
			return nil, err
		}
		p.TeamID, target = team, "team:"+team
	}
	current, err := a.readDispatchPolicy(ctx, target)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if current.Revision != *p.ExpectedRevision {
		return nil, policyConflictError(current.Revision)
	}
	var ignored []string
	if p.TeamID != "" {
		ignored = ignoredTeamDefaultTier(raw)
		p.Policy.DefaultTier = ""
	}
	if p.Policy.DefaultTier == current.Policy.DefaultTier && p.Policy.DefaultTier != "" {
		if _, ok := findDispatchTier(*p.Policy, p.Policy.DefaultTier); !ok {
			p.Policy.DefaultTier = ""
		}
	}
	next, err := prepareDispatchPolicy(current.Policy, *p.Policy)
	if err != nil {
		return nil, err
	}
	// 比较与确认用键：智能体回传的旧写法先换成键，再与现状逐档比较。
	a.stampDispatchPolicyModels(ctx, target, &next, current.Policy)
	if p.TeamID != "" {
		next.DefaultTier = current.Policy.DefaultTier
		if err := a.teamPolicy().ValidateTeamDispatchPolicy(ctx, p.TeamID, next); err != nil {
			return nil, err
		}
	}
	if err := a.checkDispatchTierDeletion(ctx, target, current.Policy, next); err != nil {
		return nil, err
	}
	nameModelOf := func(t dispatchTier) modelFields {
		return a.modelFieldsOf(ctx, c.Owner, "", t.Agent, t.Model, t.ModelLabel, t.Provider)
	}
	changes := describeDispatchPolicyChange(current.Policy, next, nameModelOf)
	if len(changes) == 0 {
		result := map[string]any{"status": "unchanged", "revision": current.Revision}
		if len(ignored) != 0 {
			result["ignored"] = ignored
		}
		return result, nil
	}
	currentView := map[string]any{"tiers": shownDispatchTiers(current.Policy.Tiers, nameModelOf)}
	proposed := map[string]any{"tiers": shownDispatchTiers(next.Tiers, nameModelOf)}
	result := map[string]any{
		"expectedRevision": *p.ExpectedRevision, "changes": changes, "current": currentView, "proposed": proposed,
	}
	if p.TeamID == "" {
		currentView["defaultTier"], proposed["defaultTier"] = current.Policy.DefaultTier, next.DefaultTier
	}
	if len(ignored) != 0 {
		result["ignored"] = ignored
	}
	frozen := dispatchPolicyUpdateSpec{ExpectedRevision: *p.ExpectedRevision, Policy: next, TeamID: p.TeamID, Ignored: ignored}
	ap := actionApproval{Kind: approvalDispatchPolicy, Payload: actionApprovalPayload{Kind: approvalDispatchPolicy}}
	return a.createConsent(ctx, c, id, input, ap, frozen, result, approvalAsk(approvalDispatchPolicy, "", nil), "")
}

func (a *App) executeDispatchPolicyApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[dispatchPolicyUpdateSpec](ap)
	if err != nil {
		return approvalFailure(err)
	}
	target := d.Owner
	if frozen.TeamID != "" {
		target = "team:" + frozen.TeamID
	}
	_, err = a.writeDispatchPolicy(ctx, target, ap.Payload.Initiator.ID, frozen.ExpectedRevision, frozen.Policy, true)
	if err != nil {
		return approvalFailure(err)
	}
	return actionApprovalOutcome{Status: "applied"}
}

func (a *App) reconcileDispatchPolicyApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[dispatchPolicyUpdateSpec](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	target := d.Owner
	if frozen.TeamID != "" {
		target = "team:" + frozen.TeamID
	}
	current, err := a.readDispatchPolicy(ctx, target)
	if err != nil {
		return actionApprovalOutcome{}, false
	}
	if len(describeDispatchPolicyChange(current.Policy, frozen.Policy, nil)) == 0 {
		return actionApprovalOutcome{Status: "applied"}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

// ── 网页 ─────────────────────────────────────────────────────────────────────

func (a *App) getDispatchPolicy(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var view dispatchPolicyView
	if a.hasTeamPolicy() {
		team, scopeErr := a.teamPolicy().TeamDispatchScope(c.Request.Context(), actor, c.Query("teamId"), false)
		if scopeErr != nil {
			a.teamDispatchHTTPError(c, scopeErr)
			return
		}
		view, err = a.teamPolicy().TeamDispatchPolicyView(c.Request.Context(), team)
	} else {
		view, err = a.dispatchPolicyViewFor(c.Request.Context(), actor, true)
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, view)
}

func ignoredTeamDefaultTier(raw []byte) []string {
	var input struct {
		Policy map[string]json.RawMessage `json:"policy"`
	}
	if json.Unmarshal(raw, &input) == nil {
		if _, ok := input.Policy["defaultTier"]; ok {
			return []string{"defaultTier"}
		}
	}
	return nil
}

func (a *App) putDispatchPolicy(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_required") {
		return
	}
	var body struct {
		ExpectedRevision *uint64        `json:"expectedRevision"`
		Policy           dispatchPolicy `json:"policy"`
	}
	raw, readErr := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10))
	if readErr != nil || jsonx.DecodeStrict(raw, &body) != nil || body.ExpectedRevision == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	policyOwner := actor
	viewForOwner := func() (dispatchPolicyView, error) { return a.dispatchPolicyViewFor(c.Request.Context(), actor, true) }
	if a.hasTeamPolicy() {
		teamID, err := a.teamPolicy().TeamDispatchScope(c.Request.Context(), actor, c.Query("teamId"), true)
		if err != nil {
			a.teamDispatchHTTPError(c, err)
			return
		}
		policyOwner = "team:" + teamID
		viewForOwner = func() (dispatchPolicyView, error) {
			return a.teamPolicy().TeamDispatchPolicyView(c.Request.Context(), teamID)
		}
	}
	rec, err := a.applyDispatchPolicy(c.Request.Context(), policyOwner, "user", *body.ExpectedRevision, body.Policy)
	if err != nil {
		code := err.Error()
		status := http.StatusBadRequest
		out := gin.H{"error": code}
		var detail hintedError
		if errors.As(err, &detail) {
			out["message"] = detail.hint
		}
		// 被占用时把占用方一并给网页，界面按当前语言说清「被哪个行动或模板用着」。
		var inUse dispatchTierInUseError
		if errors.As(err, &inUse) {
			out["references"] = inUse.References
		}
		switch code {
		case errPolicyConflict:
			status = http.StatusConflict
			if latest, getErr := viewForOwner(); getErr == nil {
				out["current"] = latest
			}
		case "request_unavailable", "team_gateway_unavailable":
			status = http.StatusServiceUnavailable
		}
		c.JSON(status, out)
		return
	}
	view, viewErr := viewForOwner()
	if viewErr != nil {
		c.JSON(http.StatusOK, gin.H{"revision": rec.Revision})
		return
	}
	if a.hasTeamPolicy() {
		view.Ignored = ignoredTeamDefaultTier(raw)
	}
	c.JSON(http.StatusOK, view)
}

func (a *App) teamDispatchHTTPError(c *gin.Context, err error) {
	switch err.Error() {
	case "team_member_disabled", "team_admin_required", "team_scope_denied":
		teamAuthError(c, http.StatusForbidden, err.Error())
	case "team_unit_archived":
		teamAuthError(c, http.StatusConflict, err.Error())
	default:
		a.teamPolicy().TeamManagementError(c, err)
	}
}
