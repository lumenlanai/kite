package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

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

// recoverMCPClaims 在服务启动满占位上限后跑一次：上个进程断在半路的卡收尾或放回待答，不用等人按卡号去读。
func (a *App) recoverMCPClaims(ctx context.Context) {
	wait := time.NewTimer(mcpClaimStaleAfter)
	defer wait.Stop()
	select {
	case <-ctx.Done():
		return
	case <-wait.C:
	}
	if err := a.settleStaleMCPClaims(ctx); err != nil && ctx.Err() == nil {
		a.log.Warn("核对中断的变更卡失败", zap.Error(err))
	}
}

// settleStaleMCPClaims 分批查出过期占位，逐张走同一个核对。单张暂时核不了就留着，不挡后面的。
func (a *App) settleStaleMCPClaims(ctx context.Context) error {
	if !a.mcpEnabled() {
		return nil
	}
	before, after := time.Now().Add(-mcpClaimStaleAfter), ""
	for {
		cards, err := a.decisions.StaleClaims(ctx, mcpDecisionClaim, before, after, 100)
		if err != nil || len(cards) == 0 {
			return err
		}
		for _, card := range cards {
			after = card.ID
			if _, err := a.refreshMCPClaim(ctx, card.Owner, card); err != nil {
				a.log.Warn("核对中断的变更卡失败", zap.String("decision", card.ID), zap.Error(err))
			}
		}
	}
}

// refreshMCPClaim 在卡锁内核对一次过期的占位。
func (a *App) refreshMCPClaim(ctx context.Context, owner string, card AgentDecision) (AgentDecision, error) {
	if !a.mcpEnabled() || !staleMCPClaim(card) {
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

// settleMCPClaim 回核对后的卡；调用方持卡锁。读库之类暂时失败回错误、不落态；没权限、输入无效等确定的
// 业务错误收为结果不明。连接服务可能已经动到外部系统，一律结果不明。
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
		status, reopen, err = a.skillClaimOutcome(ctx, owner, frozen, req)
		var refused mcpError
		switch {
		case errors.As(err, &refused):
			status, reopen = mcpResultUnknown, false
		case err != nil:
			return card, err
		}
	}
	reply, err := json.Marshal(wire.MCPChangeResult{Status: status})
	if err != nil {
		return card, err
	}
	changed, err := a.decisions.SettleClaim(ctx, owner, id, mcpDecisionClaim, *card.ResolvedAt, string(reply), reopen)
	if err != nil {
		return card, err
	}
	card, _, err = a.decisions.GetDecision(ctx, owner, id)
	if err == nil && changed {
		a.broadcastDecision(owner, card)
	}
	return card, err
}

// skillClaimOutcome 核对一张中断的技能卡：内容已是提案 → 已生效；确认没执行过 → reopen；其余结果不明。
func (a *App) skillClaimOutcome(ctx context.Context, owner string, frozen mcpFrozenChange, req mcpSkillChange) (string, bool, error) {
	switch req.Op {
	case "create":
		var in SkillInput
		if decodeActionArguments(req.Skill, &in) != nil {
			return mcpResultUnknown, false, nil
		}
		scope, scopeID, err := a.mcpManageScope(ctx, owner, req.Scope, in.ScopeID)
		if err != nil {
			return mcpResultUnknown, false, err
		}
		named, err := a.mcp.store.getSkillNamed(ctx, scope, scopeID, in.Name)
		switch {
		case err == nil && sameSkillContent(named, newMCPSkill(owner, scope, scopeID, in)):
			return "applied", false, nil
		case err == nil:
			// 同名已在但内容不同：分不清是谁建的，不能放回去再建。
			return mcpResultUnknown, false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return mcpResultUnknown, false, err
		}
	case "delete":
		// 只认底层真的没有这一行；看不见不算删掉了。
		_, err := a.mcp.store.getSkill(ctx, req.SkillID)
		if errors.Is(err, sql.ErrNoRows) {
			return "applied", false, nil
		}
		if err != nil {
			return mcpResultUnknown, false, err
		}
	case "update", "enable", "disable":
		s, _, err := a.skillRecordFor(ctx, owner, req.SkillID, true)
		if err != nil {
			return mcpResultUnknown, false, err
		}
		var patch SkillPatch
		if len(req.Skill) > 0 && decodeActionArguments(req.Skill, &patch) != nil {
			return mcpResultUnknown, false, nil
		}
		switch req.Op {
		case "enable":
			patch.State = new("enabled")
		case "disable":
			patch.State = new("disabled")
		}
		if sameSkillContent(s, applySkillPatch(s, patch)) {
			return "applied", false, nil
		}
	default:
		return mcpResultUnknown, false, nil
	}
	current, _, err := a.prepareMCPChange(ctx, owner, "sk_", frozen.Request, true)
	if err != nil {
		return mcpResultUnknown, false, err
	}
	return mcpResultUnknown, current.Hash == frozen.Hash, nil
}

func sameSkillContent(a, b mcpSkill) bool {
	return a.Title == b.Title && a.Summary == b.Summary && a.Body == b.Body && a.State == b.State && slices.Equal(a.ToolRefs, b.ToolRefs)
}

// enrichMCPChangeStatus 补处理中 / 结果不明。网页本人的列表与推送不经过这里，和此前一样。
func enrichMCPChangeStatus(d AgentDecision, view *decisionView) {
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
	if result == nil {
		return
	}
	var preview wire.MCPChangePreview
	if view.MCPChange != nil {
		if json.Unmarshal(view.MCPChange, &preview) == nil {
			preview.Result = result
			view.MCPChange, _ = json.Marshal(preview)
		}
		return
	}
	var skill wire.SkillChangePreview
	if view.SkillChange != nil && json.Unmarshal(view.SkillChange, &skill) == nil {
		skill.Result = result
		view.SkillChange, _ = json.Marshal(skill)
	}
}

// enrichMCPChangeView 是给应用本人的那份：状态之外，再给待答的删除技能卡补现有正文（升级前的卡也没冻结正文）。
// 正文不进智能体的工具结果。读库暂时失败回错误，只有确定对不上才说内容变了。
func (a *App) enrichMCPChangeView(ctx context.Context, d AgentDecision, view *decisionView) error {
	enrichMCPChangeStatus(d, view)
	var preview wire.SkillChangePreview
	var frozen mcpFrozenChange
	var req mcpSkillChange
	if !d.pending() || view.SkillChange == nil || json.Unmarshal(view.SkillChange, &preview) != nil || preview.Op != "delete" ||
		json.Unmarshal([]byte(d.Context), &frozen) != nil || json.Unmarshal(frozen.Request, &req) != nil || req.Change != nil {
		return nil
	}
	current, _, err := a.prepareMCPChange(ctx, d.Owner, "sk_", frozen.Request, true)
	var s mcpSkill
	if err == nil && current.Hash == frozen.Hash {
		s, _, err = a.skillRecordFor(ctx, d.Owner, req.SkillID, true)
	}
	var refused mcpError
	switch {
	case err != nil && !errors.As(err, &refused):
		return err
	case err != nil || current.Hash != frozen.Hash:
		preview.Result = &wire.MCPChangeResult{Status: "failed", Code: "decision_stale"}
	default:
		preview.BodyBefore = s.Body
	}
	view.SkillChange, _ = json.Marshal(preview)
	return nil
}
