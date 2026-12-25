package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const opsPolicyTool = "kite.set_policy"

func defaultOpsPolicy() wire.OpsPolicy {
	return wire.OpsPolicy{Read: "direct", Write: "direct", Cost: "ask", Delete: "ask", Unrated: "ask"}
}

func opsDeleteMode(mode string) string {
	if mode == "direct" {
		return "ask"
	}
	return mode
}

func opsPolicyInput(policy wire.OpsPolicy) (wire.OpsPolicy, *wire.OpsPolicyAdjustment, error) {
	var adjustment *wire.OpsPolicyAdjustment
	if mode := opsDeleteMode(policy.Delete); mode != policy.Delete {
		adjustment = &wire.OpsPolicyAdjustment{
			Tier: "delete", Requested: policy.Delete, Applied: mode,
			Message: opsPolicyText("ops.policy.delete_confirmation_required", nil),
		}
		policy.Delete = mode
	}
	return policy, adjustment, opsPolicyValidate(policy)
}

func opsPolicyValidate(p wire.OpsPolicy) error {
	askOrOff := func(mode string) bool { return mode == "ask" || mode == "off" }
	if (p.Read != "direct" && p.Read != "off") ||
		(p.Write != "direct" && !askOrOff(p.Write)) ||
		!askOrOff(p.Cost) || !askOrOff(p.Delete) || !askOrOff(p.Unrated) {
		return mcpFailure("ops_policy_invalid", "policy")
	}
	return nil
}

type opsPolicyTier struct{ name, before, after string }

type opsPolicyChange struct {
	Before wire.OpsPolicy
	After  wire.OpsPolicy
}

func (c opsPolicyChange) tiers() []opsPolicyTier {
	return []opsPolicyTier{
		{"read", c.Before.Read, c.After.Read},
		{"write", c.Before.Write, c.After.Write},
		{"cost", c.Before.Cost, c.After.Cost},
		{"delete", c.Before.Delete, c.After.Delete},
		{"unrated", c.Before.Unrated, c.After.Unrated},
	}
}

func (c opsPolicyChange) loosens() bool {
	rank := map[string]int{"off": 0, "ask": 1, "direct": 2}
	for _, tier := range c.tiers() {
		if rank[tier.after] > rank[tier.before] {
			return true
		}
	}
	return false
}

func (c opsPolicyChange) previewHash() string {
	before, _ := json.Marshal(c.Before)
	after, _ := json.Marshal(c.After)
	return ext.OpsPreviewHash(opsPolicyTool, before, after)
}

func opsPolicyPreview(svc mcpService, args json.RawMessage, reason string) (opsStoredPreview, error) {
	var change opsPolicyChange
	if err := json.Unmarshal(args, &change); err != nil {
		return opsStoredPreview{}, err
	}
	preview := opsStoredPreview{OpsPreview: wire.OpsPreview{
		Summary: wire.LocalText{
			ZH: agenttext.T(agenttext.ZH, "ops.policy.loosen", agenttext.P{"name": svc.nameFor(agenttext.ZH)}),
			EN: agenttext.T(agenttext.EN, "ops.policy.loosen", agenttext.P{"name": svc.nameFor(agenttext.EN)}),
		},
		Lines: []wire.LocalText{}, Reason: reason, PreviewHash: change.previewHash(),
	}}
	for _, tier := range change.tiers() {
		if tier.before == tier.after {
			continue
		}
		mode := func(locale agenttext.Locale, value string) string {
			if value == "ask" && (tier.name == "cost" || tier.name == "delete") {
				value += "." + tier.name
			}
			return agenttext.T(locale, "ops.policy.mode."+value, nil)
		}
		line := func(locale agenttext.Locale) string {
			return agenttext.T(locale, "ops.policy.change", agenttext.P{
				"tier":   agenttext.T(locale, "ops.policy.tier."+tier.name, nil),
				"before": mode(locale, tier.before), "after": mode(locale, tier.after),
			})
		}
		preview.Lines = append(preview.Lines, wire.LocalText{ZH: line(agenttext.ZH), EN: line(agenttext.EN)})
	}
	return preview, nil
}

func opsPolicyText(key string, params agenttext.P) wire.LocalText {
	return wire.LocalText{ZH: agenttext.T(agenttext.ZH, key, params), EN: agenttext.T(agenttext.EN, key, params)}
}

func (a *App) opsPolicyService(ctx context.Context, actor, id string) (mcpService, error) {
	svc, err := a.mcp.store.getService(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return svc, mcpFailure("mcp_service_not_found", "")
	}
	if err != nil {
		return svc, err
	}
	if _, found := a.opsCatalogEntryFor(ctx, svc); !found || svc.Scope == "user" && svc.ScopeID != actor {
		return svc, mcpFailure("mcp_service_not_found", "")
	}
	if _, _, err := a.mcpManageScope(ctx, actor, svc.Scope, svc.ScopeID); err != nil {
		return svc, mcpFailure("ops_policy_forbidden", "")
	}
	return svc, nil
}

func (a *App) patchOpsPolicy(c *gin.Context) {
	actor, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	var input struct {
		Policy         wire.OpsPolicy `json:"policy"`
		IdempotencyKey string         `json:"idempotencyKey"`
	}
	if decodeStrictJSONBody(c, 4096, &input) != nil || strings.TrimSpace(input.IdempotencyKey) == "" || len(input.IdempotencyKey) > 128 {
		writeOpsReply(c, nil, mcpFailure("mcp_input_invalid", ""))
		return
	}
	requested, adjustment, err := opsPolicyInput(input.Policy)
	if err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	ctx := c.Request.Context()
	svc, err := a.opsPolicyService(ctx, actor, c.Param("serviceId"))
	if err != nil {
		writeOpsReply(c, nil, err)
		return
	}
	policy, err := a.saveOpsPolicy(ctx, svc, mcpCaller{member: actor, via: "web"}, requested, input.IdempotencyKey, "")
	svc.Policy = policy
	view := a.opsConnectionView(ctx, actor, svc)
	view.PolicyAdjustment = adjustment
	writeOpsReply(c, view, err)
}

func (a *App) opsAgentCall(who mcpCaller, svc mcpService, tool mcpCatalogTool, raw json.RawMessage) opsCall {
	via := who.via
	if via == "" {
		via = "session"
	}
	if via == "session" && svc.Scope != "user" {
		via = "team_member"
	}
	action := ""
	if s, found := a.sessions.Get(who.session); found {
		action = s.TaskID
	}
	call := newOpsCall(who.member, who.session, action, via, raw)
	call.AskerCredential, call.AskerName = who.asker, who.askerName
	if who.app != nil {
		call.AppInstallID = who.app.installID
	}
	call.setTool(svc, tool, raw)
	return call
}

type opsPolicyResult struct {
	PolicyAdjustment *wire.OpsPolicyAdjustment `json:"policyAdjustment,omitempty"`
	Status           string                    `json:"status"`
	Policy           *wire.OpsPolicy           `json:"policy,omitempty"`
	DecisionID       string                    `json:"decisionId,omitempty"`
}

func (a *App) setOpsPolicy(ctx context.Context, who mcpCaller, raw json.RawMessage) (opsPolicyResult, error) {
	var input struct {
		ServiceID string         `json:"serviceId"`
		Policy    wire.OpsPolicy `json:"policy"`
		Reason    string         `json:"reason"`
	}
	if decodeActionArguments(raw, &input) != nil || input.ServiceID == "" || len(input.Reason) > 2000 {
		return opsPolicyResult{}, mcpFailure("mcp_input_invalid", "")
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		if !who.userDirect() {
			return opsPolicyResult{}, mcpFailure("mcp_input_invalid", "")
		}
		appName := a.mcpAppDisplayName(who.member, "")
		if who.app != nil {
			appName = a.mcpAppDisplayName(who.member, who.app.installID)
		}
		reason = agenttext.T(a.accountAgentLocale(who.member), "ops.policy.app_reason", agenttext.P{"app": appName})
	}
	requested, adjustment, err := opsPolicyInput(input.Policy)
	if err != nil {
		return opsPolicyResult{}, err
	}
	svc, err := a.opsPolicyService(ctx, who.member, input.ServiceID)
	if err != nil {
		return opsPolicyResult{}, err
	}
	change := opsPolicyChange{Before: svc.Policy, After: requested}
	if !change.loosens() || who.userDirect() {
		policy, err := a.saveOpsPolicy(ctx, svc, who, requested, "", reason)
		return opsPolicyResult{Status: "succeeded", Policy: &policy, PolicyAdjustment: adjustment}, err
	}
	args, _ := json.Marshal(change)
	tool := mcpCatalogTool{Name: opsPolicyTool, Risk: "write"}
	call := a.opsAgentCall(who, svc, tool, args)
	call, ids, err := a.openOpsCall(ctx, call, svc, tool, args, reason, "")
	if err != nil {
		return opsPolicyResult{}, err
	}
	if call.Status != "awaiting_confirmation" || len(ids) == 0 {
		return opsPolicyResult{}, mcpFailure("ops_call_settled", "")
	}
	decisionID := ids[0]
	if len(ids) > 1 {
		initiatorCard, err := a.opsCalls().decisionFor(ctx, call.ID, who.member)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return opsPolicyResult{}, err
		}
		if initiatorCard != "" {
			decisionID = initiatorCard
		}
	}
	return opsPolicyResult{Status: "needs_confirmation", DecisionID: decisionID, PolicyAdjustment: adjustment}, nil
}

func (a *App) saveOpsPolicy(ctx context.Context, svc mcpService, who mcpCaller, policy wire.OpsPolicy, key, reason string) (wire.OpsPolicy, error) {
	args, _ := json.Marshal(policy)
	call := a.opsAgentCall(who, svc, mcpCatalogTool{Name: opsPolicyTool, Risk: "write"}, args)
	call.Status, call.FinishedAt = "succeeded", mcpNow()
	call.Result, _ = json.Marshal(opsPolicyResult{Status: "succeeded", Policy: &policy})
	if reason != "" {
		call.Preview, _ = json.Marshal(opsStoredPreview{OpsPreview: wire.OpsPreview{
			Summary: wire.LocalText{
				ZH: agenttext.T(agenttext.ZH, "ops.policy.summary", nil),
				EN: agenttext.T(agenttext.EN, "ops.policy.summary", nil),
			},
			Lines: []wire.LocalText{}, Reason: reason,
		}})
	}
	var reused bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		current, err := lockOpsPolicyService(ctx, tx, svc)
		if err != nil {
			return err
		}
		if key != "" {
			call.IdemKey = opsDigest([]byte(key))
			previous, err := scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
				WHERE service_id=? AND member=? AND tool=? AND idem_key=? AND app_install_id=? LIMIT 1`,
				svc.ID, who.member, opsPolicyTool, call.IdemKey, call.AppInstallID))
			switch {
			case err == nil:
				if previous.ArgsSHA != call.ArgsSHA {
					return mcpFailure("ops_preview_stale", "")
				}
				var saved opsPolicyResult
				if err := json.Unmarshal(previous.Result, &saved); err != nil {
					return err
				}
				if saved.Policy == nil {
					return mcpFailure("ops_call_settled", "")
				}
				policy, reused = *saved.Policy, true
				return nil
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		if !who.userDirect() && (opsPolicyChange{Before: current.Policy, After: policy}).loosens() {
			return mcpFailure("ops_preview_stale", "")
		}
		if err := updateMCPServicePolicy(ctx, tx, svc.ID, policy); err != nil {
			return err
		}
		return insertOpsCall(ctx, tx, call)
	})
	if err == nil && !reused {
		a.logOpsCallToAction(context.WithoutCancel(ctx), call)
	}
	return policy, err
}

func (a *App) applyPolicyCall(ctx context.Context, call opsCall, svc mcpService, actor, hash string) (opsCall, error) {
	var change opsPolicyChange
	plain, ok, legacy := a.openMCP(call.ArgsCT, "ops-call-args|"+call.ID)
	if !ok || legacy {
		return call, mcpFailure("mcp_vault_unreachable", "")
	}
	args := []byte(plain)
	defer clear(args)
	if err := json.Unmarshal(args, &change); err != nil {
		return call, err
	}
	if err := opsPolicyValidate(change.After); err != nil {
		return call, err
	}
	store := a.opsCalls()
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		current, err := lockOpsPolicyService(ctx, tx, svc)
		if err != nil {
			return err
		}
		now := mcpNow()
		claimed, err := store.claim(ctx, tx, call, actor, now, "confirmed")
		if err != nil {
			return err
		}
		if !claimed {
			return mcpFailure("ops_call_settled", "")
		}
		call.DecidedBy, call.DecidedAt, call.FinishedAt = actor, now, now
		if hash != call.PreviewHash || change.previewHash() != hash || current.Policy != change.Before {
			call.Status, call.Code = "stale", "ops_policy_stale"
		} else {
			if err := updateMCPServicePolicy(ctx, tx, svc.ID, change.After); err != nil {
				return err
			}
			call.Status = "succeeded"
			call.Result, _ = json.Marshal(opsPolicyResult{Status: "succeeded", Policy: &change.After})
		}
		if err := settleOpsCall(ctx, tx, call, "confirmed"); err != nil {
			return err
		}
		ids, err := opsDecisionIDs(ctx, tx, call.ID)
		if err != nil {
			return err
		}
		return answerOpsDecisionCardsTx(ctx, tx, ids, actor, "confirm", time.UnixMilli(now).UTC())
	})
	if err != nil {
		return call, err
	}
	// 答复过的卡在其它打开着的页面上也收起。
	a.eachOpsCard(ctx, call.ID, a.broadcastDecision)
	a.emitOpsSettlement(context.WithoutCancel(ctx), call.ID)
	a.logOpsCallToAction(context.WithoutCancel(ctx), call)
	if call.Status == "stale" {
		return call, mcpFailure(call.Code, "")
	}
	return call, nil
}
