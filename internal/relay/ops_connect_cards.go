package relay

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 「请用户连接服务」的卡：卡号确定、同一请求只留一张；服务启用成功后由服务端结清。

// 同一会话对同一服务重复请求连接时的卡号后缀上限：卡结清或过期后换下一个号，用完退回随机号。
const opsConnectCardTries = 5

// opsConnectCardID 是「请用户连接服务」卡的确定性卡号：同一账号、同一发起会话、同一范围、同一服务、同一建议凭据得到同一个号；
// n 是结清后重新发起的序号。并发的两个请求算出同一个号，靠 agent_decisions 主键只留下一张。
func opsConnectCardID(owner, session string, scope wire.MCPSource, catalogID, credentialID string, n int) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{owner, session, string(scope), catalogID, credentialID}, "|")))
	key := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:]))[:20]
	return fmt.Sprintf("%s%s_%d", opsDecisionPrefix, key, n)
}

// openOpsConnectCard 落一张「去连接」卡；已有同一张还在等的就直接返回它（added=false）。
func (a *App) openOpsConnectCard(ctx context.Context, who mcpCaller, view wire.OpsCallView, scope wire.MCPSource, credentialID, question string, expires time.Time) (AgentDecision, bool, error) {
	target := view.CatalogID
	if view.Tool == addonInstallOp {
		target = view.ServiceID
	}
	create := func(id string) (AgentDecision, bool, error) {
		view.CallID = id
		body, err := json.Marshal(view)
		if err != nil {
			return AgentDecision{}, false, err
		}
		return a.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: who.member, SessionID: who.session,
			AskerCredential: who.asker, AskerName: who.askerName, Question: question, Context: string(body),
			Persistent: true, CreatedAt: time.Now().UTC(), ExpiresAt: &expires})
	}
	for n := 1; n <= opsConnectCardTries; n++ {
		card, added, err := create(opsConnectCardID(who.member, who.session, scope, target, credentialID, n))
		if err != nil {
			return card, false, err
		}
		if added {
			return card, true, nil
		}
		if card.Status == decisionPending && (card.ExpiresAt == nil || card.ExpiresAt.After(time.Now())) {
			return card, false, nil
		}
	}
	a.log.Warn("运维连接卡的确定性卡号已用完，改用随机卡号", zap.String("catalog", view.CatalogID))
	return create(opsDecisionPrefix + uuid.NewString())
}

func (a *App) openAddonConnectCard(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, suggestion *wire.OpsCredentialRef) string {
	now := time.Now().UTC()
	expires := now.Add(opsApprovalTTL)
	view := wire.OpsCallView{Kind: "connect", Tool: addonInstallOp, CatalogID: install.Name, ServiceID: service.ID,
		ServiceName: service.DisplayName, ToolLabel: service.DisplayName, Risk: "write", Status: "awaiting_confirmation",
		Who:       wire.OpsActor{Kind: "agent", SessionID: who.session, Name: who.askerName},
		CreatedAt: now.Format(time.RFC3339Nano), ExpiresAt: expires.Format(time.RFC3339Nano), Credential: suggestion}
	var credentialID string
	if suggestion != nil {
		credentialID = suggestion.ID
	}
	card, added, err := a.openOpsConnectCard(ctx, who, view, install.Scope, credentialID, service.DisplayName, expires)
	if err != nil {
		a.log.Warn("unable to create the plugin connection card", zap.String("install", install.ID), zap.Error(err))
		return ""
	}
	if added {
		a.emitDecisionEvent(card.Owner, card, "created")
	}
	return card.ID
}

func (a *App) opsConnectCardView(ctx context.Context, owner, id string) (gin.H, error) {
	card, found, err := a.decisions.GetDecision(ctx, owner, id)
	unknown := mcpFailure("mcp_tool_unknown", "")
	if err != nil || !found {
		return nil, unknown
	}
	var view wire.OpsCallView
	if json.Unmarshal([]byte(card.Context), &view) != nil {
		return nil, unknown
	}
	if view.Kind != "connect" && view.Kind != "checkin_failed" {
		if len(view.CallID) != 29 || !strings.HasPrefix(view.CallID, "oc_") {
			return nil, unknown
		}
		call, err := a.opsCalls().get(ctx, view.CallID)
		if err != nil {
			return nil, unknown
		}
		svc, _ := a.mcp.store.getService(ctx, call.ServiceID)
		return gin.H{"call": a.opsCallView(call, svc, owner), "result": call.Result, "card": a.decisionViewOf(card)}, nil
	}

	cardView := gin.H{"id": card.ID, "kind": view.Kind, "catalogId": view.CatalogID, "status": card.Status}
	if card.Answer != "" {
		cardView["answer"] = card.Answer
	}
	out := gin.H{"card": cardView}
	if view.Tool == addonInstallOp && view.ServiceID != "" {
		service, err := a.mcpVisibleService(ctx, owner, view.ServiceID)
		if err != nil || service.AddonInstallID == "" {
			return out, nil
		}
		install, err := a.addons.getInstall(ctx, service.AddonInstallID)
		if err != nil {
			return out, nil
		}
		manifest, err := install.manifest()
		if err != nil {
			return nil, err
		}
		out["plugin"] = a.addonView(ctx, owner, install, service, manifest)
		return out, nil
	}
	entry, found := a.mcp.catalog.Find(view.CatalogID)
	if !found {
		return out, nil
	}
	effective, err := a.resolveMCP(ctx, owner)
	if err != nil {
		return nil, err
	}
	for _, svc := range effective.services {
		if svc.Scope != "user" || svc.ScopeID != owner || svc.CatalogID != view.CatalogID {
			continue
		}
		access, binding, err := effective.serviceAccess(ctx, svc)
		if err != nil {
			return nil, err
		}
		if access == "shadowed" || access == "revoked" {
			continue
		}
		connection := a.probeOpsConnection(ctx, owner, svc, binding, entry, false)
		out["service"] = gin.H{"serviceId": svc.ID, "health": connection.Health, "healthCode": connection.HealthCode}
		break
	}
	return out, nil
}

// settleOpsConnectCards 在服务启用成功后，把同一账号、同一服务还在等的「去连接」卡结清（服务端为准，网页不再自己忘掉）。
func (a *App) settleOpsConnectCards(ctx context.Context, owner, catalogID string) {
	a.settleConnectCards(ctx, owner, catalogID, "")
}

func (a *App) settleConnectCards(ctx context.Context, owner, catalogID, addonServiceID string) {
	cards, err := a.decisions.ListDecisions(ctx, owner, true, 200)
	if err != nil {
		a.log.Warn("运维连接卡结清失败", zap.Error(err))
		return
	}
	for _, card := range cards {
		if !isOpsDecision(card.ID) || card.Status != decisionPending {
			continue
		}
		var view struct {
			Kind      string `json:"kind"`
			CatalogID string `json:"catalogId"`
			ServiceID string `json:"serviceId"`
			Tool      string `json:"tool"`
		}
		if json.Unmarshal([]byte(card.Context), &view) != nil || view.Kind != "connect" {
			continue
		}
		if view.Tool == addonInstallOp {
			if addonServiceID == "" || view.ServiceID != addonServiceID {
				continue
			}
		} else if addonServiceID != "" || view.CatalogID != catalogID {
			continue
		}
		d, changed, err := a.decisions.ResolveDecision(ctx, owner, card.ID, decisionAnswered, "connected", decisionByRelay, "ops", time.Now())
		if err != nil {
			a.log.Warn("运维连接卡结清失败", zap.String("decision", card.ID), zap.Error(err))
			continue
		}
		if !changed {
			continue
		}
		a.reviews.Resolve(card.ID)
		if d.SessionID != "" {
			a.streamToWeb(d.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
				ReqID: d.ID, SessionID: d.SessionID, Status: wire.ReviewStatusAnswered, Answer: d.Answer,
			})
		}
		a.broadcastDecision(owner, d)
	}
}

// rejectOpsConnectCard 是「去连接」卡上的「不用了」：卡只在待决表里，按本人作答记为拒绝。
// 别人的卡与查不到的卡同样回 mcp_tool_unknown，不泄露卡是否存在。
func (a *App) rejectOpsConnectCard(ctx context.Context, id, actor string) (opsCall, error) {
	unknown := mcpFailure("mcp_tool_unknown", "")
	card, found, err := a.decisions.GetDecision(ctx, actor, id)
	if err != nil || !found {
		return opsCall{}, unknown
	}
	var view wire.OpsCallView
	if json.Unmarshal([]byte(card.Context), &view) != nil || view.Kind != "connect" {
		return opsCall{}, unknown
	}
	if card.Status != decisionPending {
		return opsCall{}, mcpFailure("ops_call_settled", "")
	}
	d, changed, err := a.decisions.ResolveDecision(ctx, actor, id, decisionAnswered, "reject", decisionByUser, "web", time.Now())
	if err != nil {
		return opsCall{}, err
	}
	if !changed {
		return opsCall{}, mcpFailure("ops_call_settled", "")
	}
	a.reviews.Resolve(id)
	if d.SessionID != "" {
		a.streamToWeb(d.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
			ReqID: d.ID, SessionID: d.SessionID, Status: wire.ReviewStatusAnswered, Answer: d.Answer,
		})
	}
	a.broadcastDecision(actor, d)
	return opsCall{ID: id, Member: actor, Owner: actor, Status: "rejected"}, nil
}
