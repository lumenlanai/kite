package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// mcp_change_claim.go —— 改技能、连接服务卡同意后先占位再执行。占位还在就是「处理中」；
// 超过执行上限仍在（中途断掉），下一次读卡或答卡时核对一次，不让卡停在既没生效也答不了的状态。

const (
	// 执行上限 75 秒，多留一截再认定它断了。
	mcpClaimStaleAfter  = 90 * time.Second
	mcpResultProcessing = "processing"
	mcpResultUnknown    = "unknown"
)

// refreshMCPClaim 在卡锁内核对一次过期的占位。
func (a *App) refreshMCPClaim(ctx context.Context, owner string, card AgentDecision) (AgentDecision, error) {
	if !staleMCPClaim(card) {
		return card, nil
	}
	release, err := a.mcp.decisions.LockCtx(ctx, card.ID)
	if err != nil {
		return card, err
	}
	defer release()
	return a.settleMCPClaim(ctx, owner, card.ID)
}

func staleMCPClaim(card AgentDecision) bool {
	return card.Answer == mcpDecisionClaim && card.ResolvedAt != nil && time.Since(*card.ResolvedAt) > mcpClaimStaleAfter
}

// settleMCPClaim 回核对后的卡；调用方持卡锁。技能卡：内容已等于提案 → 记已生效；版本内容都没变 → 没执行过，
// 恢复待答；其余结果不明。连接服务可能已经动到外部系统，一律结果不明。
func (a *App) settleMCPClaim(ctx context.Context, owner, id string) (AgentDecision, error) {
	card, found, err := a.decisions.GetDecision(ctx, owner, id)
	if err != nil || !found || !staleMCPClaim(card) {
		return card, err
	}
	status, reopen := mcpResultUnknown, false
	var frozen mcpFrozenChange
	var req mcpSkillChange
	// 插件那几种发布与启用看不出执行没执行，按结果不明。
	if strings.HasPrefix(id, "sk_") && json.Unmarshal([]byte(card.Context), &frozen) == nil &&
		json.Unmarshal(frozen.Request, &req) == nil && req.Change == nil {
		applied, err := a.skillChangeApplied(ctx, owner, req)
		if err != nil {
			return card, err
		}
		if applied {
			status = "applied"
		} else if current, _, err := a.prepareMCPChange(ctx, owner, "sk_", frozen.Request, true); err == nil && current.Hash == frozen.Hash {
			reopen = true
		}
	}
	reply, err := json.Marshal(wire.MCPChangeResult{Status: status})
	if err != nil {
		return card, err
	}
	changed, err := a.decisions.SettleClaim(ctx, owner, id, mcpDecisionClaim, string(reply), reopen)
	if err != nil {
		return card, err
	}
	card, _, err = a.decisions.GetDecision(ctx, owner, id)
	if err == nil && changed {
		a.broadcastDecision(owner, card)
	}
	return card, err
}

// skillChangeApplied 报告技能此刻是不是已经等于提案要改成的样子。
func (a *App) skillChangeApplied(ctx context.Context, owner string, req mcpSkillChange) (bool, error) {
	if req.Op == "create" {
		var in SkillInput
		if decodeActionArguments(req.Skill, &in) != nil {
			return false, nil
		}
		scope, scopeID, err := a.mcpManageScope(ctx, owner, req.Scope, in.ScopeID)
		if err != nil {
			return false, err
		}
		skills, err := a.mcp.store.listSkills(ctx, scope, scopeID, nil, "")
		if err != nil {
			return false, err
		}
		in.Scope = req.Scope
		want := newMCPSkill(owner, scope, scopeID, in)
		return slices.ContainsFunc(skills, func(s mcpSkill) bool { return s.Name == want.Name && sameSkillContent(s, want) }), nil
	}
	s, _, err := a.skillRecordFor(ctx, owner, req.SkillID, true)
	var missing mcpError
	switch {
	case errors.As(err, &missing) && missing.code == "mcp_service_not_found":
		return req.Op == "delete", nil
	case err != nil:
		return false, err
	}
	var patch SkillPatch
	if len(req.Skill) > 0 && decodeActionArguments(req.Skill, &patch) != nil {
		return false, nil
	}
	switch req.Op {
	case "enable":
		patch.State = new("enabled")
	case "disable":
		patch.State = new("disabled")
	case "update":
	default:
		return false, nil
	}
	return sameSkillContent(s, applySkillPatch(s, patch)), nil
}

func sameSkillContent(a, b mcpSkill) bool {
	return a.Title == b.Title && a.Summary == b.Summary && a.Body == b.Body && a.State == b.State && slices.Equal(a.ToolRefs, b.ToolRefs)
}

// enrichMCPChangeView 补应用与智能体要看的两样：处理中 / 结果不明的结果，以及删除技能卡的现有正文。
// 网页本人那份投影不经过这里，和此前一样。
func (a *App) enrichMCPChangeView(ctx context.Context, d AgentDecision, view *decisionView) {
	if !isMCPChangeRef(d.ID) {
		return
	}
	var result *wire.MCPChangeResult
	if d.Answer == mcpDecisionClaim {
		result = &wire.MCPChangeResult{Status: mcpResultProcessing}
	} else {
		var stored wire.MCPChangeResult
		if json.Unmarshal([]byte(d.Answer), &stored) == nil && stored.Status == mcpResultUnknown {
			result = &stored
		}
	}
	if view.MCPChange != nil {
		var preview wire.MCPChangePreview
		if result != nil && json.Unmarshal(view.MCPChange, &preview) == nil {
			preview.Result = result
			view.MCPChange, _ = json.Marshal(preview)
		}
		return
	}
	var preview wire.SkillChangePreview
	if view.SkillChange == nil || json.Unmarshal(view.SkillChange, &preview) != nil {
		return
	}
	if result != nil {
		preview.Result = result
	}
	var frozen mcpFrozenChange
	var req mcpSkillChange
	// 删除卡升级前就没带正文：读卡时按冻结哈希核对过再补，核不上就是内容变了。
	if d.pending() && preview.Op == "delete" && json.Unmarshal([]byte(d.Context), &frozen) == nil &&
		json.Unmarshal(frozen.Request, &req) == nil && req.Change == nil {
		current, _, err := a.prepareMCPChange(ctx, d.Owner, "sk_", frozen.Request, true)
		if err == nil && current.Hash == frozen.Hash {
			var s mcpSkill
			if s, _, err = a.skillRecordFor(ctx, d.Owner, req.SkillID, true); err == nil {
				preview.BodyBefore = s.Body
			}
		} else {
			preview.Result = &wire.MCPChangeResult{Status: "failed", Code: "decision_stale"}
		}
	}
	view.SkillChange, _ = json.Marshal(preview)
}
