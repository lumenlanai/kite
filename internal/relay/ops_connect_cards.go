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

// connectCardContext 是连接卡存下的内容：卡面之外的两项只给服务端用。
type connectCardContext struct {
	wire.OpsCallView
	// Since 是开卡时已连着、但要换掉的那份凭据的代次：换过之后这张卡才算办完。
	Since int64 `json:"since,omitempty"`
	// Choices 是权限卡办完时本人选了什么，同样只用在送回对话的那句话里。
	Choices map[string]string `json:"choices,omitempty"`
	// Account 是连好时对方给的账号名，只用在送回对话的那句话里。
	Account string `json:"account,omitempty"`
}

// openOpsConnectCard 落一张「去连接」卡；已有同一张还在等的就直接返回它（added=false）。
// 同一对话里用户对这个服务点过「不用了」就不再出卡。
func (a *App) openOpsConnectCard(ctx context.Context, who mcpCaller, view connectCardContext, scope wire.MCPSource, expires time.Time) (AgentDecision, bool, error) {
	return a.openOpsCard(ctx, who, view, expires, func(n int) string {
		return opsConnectCardID(who.member, who.session, scope, view.ServiceID, "", n)
	})
}

// openOpsCard 是请本人办一件事的卡：cardID 给出第 n 个确定性卡号，不同种类的卡号互不相撞。
func (a *App) openOpsCard(ctx context.Context, who mcpCaller, view connectCardContext, expires time.Time, cardID func(n int) string) (AgentDecision, bool, error) {
	var machine, task string
	if s, ok := a.sessions.Get(who.session); ok {
		machine, task = s.MachineID, s.TaskID
	}
	encode := func(id string) string {
		view.CallID = id
		body, _ := json.Marshal(view)
		return string(body)
	}
	create := func(id string) (AgentDecision, bool, error) {
		return a.decisions.CreateDecision(ctx, AgentDecision{ID: id, Owner: who.member, SessionID: who.session, MachineID: machine, TaskID: task,
			AskerCredential: who.asker, AskerName: who.askerName, Question: view.ToolLabel, Context: encode(id),
			Persistent: true, CreatedAt: time.Now().UTC(), ExpiresAt: &expires})
	}
	for n := 1; n <= opsConnectCardTries; n++ {
		id := cardID(n)
		card, added, err := create(id)
		if err != nil || added {
			return card, added, err
		}
		if card.Answer == connectAnswerRejected {
			return AgentDecision{}, false, mcpFailure("ops_call_rejected", "")
		}
		if card.Status == decisionPending && (card.ExpiresAt == nil || card.ExpiresAt.After(time.Now())) {
			// 同一张卡：建议换了哪一把，卡上跟着换。
			if view.Credential != nil || view.ConnectMethod != "" {
				body := encode(id)
				if _, err := a.decisions.UpdatePending(ctx, who.member, id, body, card.Options); err != nil {
					return card, false, err
				}
				card.Context = body
			}
			return card, false, nil
		}
	}
	a.log.Warn("运维连接卡的确定性卡号已用完，改用随机卡号", zap.String("service", view.ServiceID))
	return create(opsDecisionPrefix + uuid.NewString())
}

// openPluginConnectCard 请本人连接这个插件的账号。
func (a *App) openPluginConnectCard(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, suggestion *wire.OpsCredentialRef, method string) (string, error) {
	now := time.Now().UTC()
	expires := now.Add(opsApprovalTTL)
	view := connectCardContext{OpsCallView: wire.OpsCallView{Kind: "connect", Tool: addonInstallOp, CatalogID: install.Name, ServiceID: service.ID,
		ServiceName: service.DisplayName, ToolLabel: service.DisplayName, Risk: "write", Status: "awaiting_confirmation",
		InstallID: install.ID, Who: wire.OpsActor{Kind: "agent", SessionID: who.session},
		CreatedAt: now.Format(time.RFC3339Nano), ExpiresAt: expires.Format(time.RFC3339Nano), Credential: suggestion, ConnectMethod: method}}
	manifest, err := install.manifest()
	if err != nil {
		return "", err
	}
	locale := a.accountAgentLocaleCtx(ctx, who.member)
	view.ServiceName = addOnLabelFor(manifest.DisplayName, locale)
	view.Who.Name = a.opsAgentName(locale, who.session, who.askerName)
	view.ToolLabel = view.ServiceName
	if site, ok := manifest.ConnectSite(); ok {
		name := wire.LocalText(site.Name)
		view.ConnectSite = &name
	}
	binding, err := a.mcpReadBinding(ctx, service.ID, who.member)
	if err != nil {
		return "", err
	}
	if status := connectionStatus(install, manifest, service, binding, mcpNow()); status == "connected" || status == "expiring" {
		view.Since = binding.version()
	}
	card, added, err := a.openOpsConnectCard(ctx, who, view, install.Scope, expires)
	if err != nil {
		return "", err
	}
	if added {
		// Nobody asked for a plugin installed by default.
		if who.session != "" || who.asker != "" {
			a.broadcastDecision(card.Owner, card)
		}
		a.emitDecisionEvent(card.Owner, card, "created")
	}
	return card.ID, nil
}

// openAddonConnectCard 是安装结果里顺带的那张卡：开不出来只记日志，安装本身照常返回。
func (a *App) openAddonConnectCard(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, suggestion *wire.OpsCredentialRef, method string) string {
	id, err := a.openPluginConnectCard(ctx, who, install, service, suggestion, method)
	if err != nil {
		a.log.Warn("unable to create the plugin connection card", zap.String("install", install.ID), zap.Error(err))
	}
	return id
}

// connectAfterInstall 是装好后接账号的那一步：官方插件点名了本人存的一把就直接用上，智能体请求的其余出卡；
// 本人在网页上装的接着就到「连接账号」，不出卡，没连的插件页会一直说明。
func (a *App) connectAfterInstall(ctx context.Context, who mcpCaller, install addonInstall, service mcpService, suggestion *wire.OpsCredentialRef, method string) (card string, connected bool) {
	if suggestion != nil && install.Source == connectSourceOfficial && a.opsCredentialChooser() == nil && a.mcpCredentialVault() == nil {
		err := a.connectSecret(ctx, who.member, service, connectInput{MethodID: method, ItemID: suggestion.ID, installing: true})
		if err == nil {
			return "", true
		}
		// 没连上（对方不认、去处变了）就照常请本人来连。
		a.log.Warn("unable to connect the plugin with a saved key", zap.String("install", install.ID), zap.String("code", mcpFailureCode(err)))
	}
	if who.via == "web" {
		return "", false
	}
	return a.openAddonConnectCard(ctx, who, install, service, suggestion, method), false
}

// settleAddonConnectCards 在准备有了结果时，给每个连着这个插件的成员结清各自的卡。
func (a *App) settleAddonConnectCards(ctx context.Context, install addonInstall, service mcpService) {
	members := []string{install.InstalledBy}
	bindings, err := a.mcp.store.serviceBindings(ctx, service.ID)
	if err != nil {
		a.log.Warn("运维连接卡结清失败", zap.String("install", install.ID), zap.Error(err))
	}
	for _, b := range bindings {
		if b.Member != install.InstalledBy {
			members = append(members, b.Member)
		}
	}
	for _, member := range members {
		a.settleConnectCards(ctx, member, "", service.ID)
	}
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
	if view.Kind != "connect" && view.Kind != "checkin_failed" && view.Kind != appPermissionCard {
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
	answer := card.Answer
	if view.Kind == "connect" {
		answer = connectCardAnswer(card)
	}
	if answer != "" {
		cardView["answer"] = answer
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
		out["plugin"] = agentPluginView(a.addonView(ctx, owner, install, service, manifest))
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
		entry, found := a.opsCatalogEntryFor(ctx, svc)
		if !found {
			continue
		}
		access, binding, err := effective.serviceAccess(ctx, svc)
		if err != nil {
			return nil, err
		}
		if access == "shadowed" || access == "revoked" {
			continue
		}
		connection := a.probeOpsConnection(ctx, owner, svc, binding, entry, false, false)
		out["service"] = gin.H{"serviceId": svc.ID, "health": connection.Health, "healthCode": connection.HealthCode}
		break
	}
	return out, nil
}

// settleOpsConnectCards 在服务启用成功后，把同一账号、同一服务还在等的「去连接」卡结清（服务端为准，网页不再自己忘掉）。
func (a *App) settleOpsConnectCards(ctx context.Context, owner, catalogID string) {
	a.settleConnectCards(ctx, owner, catalogID, "")
}

// settleConnectCards 是连接卡唯一的结清处：连接写入与准备完成都调它，重复调用只结一次。
// 插件的卡要「本人已连接且插件可用」才结；服务目录的卡由调用方确认已启用。调用时不得持有绑定锁。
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
		var view connectCardContext
		if json.Unmarshal([]byte(card.Context), &view) != nil || view.Kind != "connect" {
			continue
		}
		answer := connectAnswerConnected
		if view.Tool == addonInstallOp {
			if addonServiceID == "" || view.ServiceID != addonServiceID {
				continue
			}
			if answer, view.Account = a.connectCardOutcome(ctx, owner, view); answer == "" {
				continue
			}
		} else if addonServiceID != "" || view.CatalogID != catalogID {
			continue
		}
		if view.Account != "" {
			body, _ := json.Marshal(view)
			if _, err := a.decisions.UpdatePending(ctx, owner, card.ID, string(body), card.Options); err != nil {
				a.log.Warn("运维连接卡结清失败", zap.String("decision", card.ID), zap.Error(err))
				continue
			}
		}
		if _, _, err := a.closeConnectCard(ctx, owner, card.ID, answer, decisionByRelay, "ops"); err != nil {
			a.log.Warn("运维连接卡结清失败", zap.String("decision", card.ID), zap.Error(err))
		}
	}
}

// withdrawAddonConnectCards closes pending account connection cards of an
// installation being removed. Every owner's unmounted card is closed: the
// plugin is gone, so nothing could complete it afterwards. Closing goes through
// the usual decision update so open pages drop the card at once.
func (a *App) withdrawAddonConnectCards(ctx context.Context, install addonInstall, service mcpService) {
	cards, err := a.decisions.ListPendingDecisions(ctx, 10000)
	if err != nil {
		a.log.Warn("unable to list plugin connection cards", zap.String("install", install.ID), zap.Error(err))
		return
	}
	for _, card := range cards {
		if !isOpsDecision(card.ID) || !card.pending() {
			continue
		}
		var view connectCardContext
		if json.Unmarshal([]byte(card.Context), &view) != nil || view.Kind != "connect" {
			continue
		}
		if view.InstallID != "" {
			if install.ID == "" || view.InstallID != install.ID {
				continue
			}
		} else if service.ID == "" || view.ServiceID != service.ID {
			continue
		}
		if _, _, err := a.closeConnectCard(ctx, card.Owner, card.ID, connectAnswerCanceled, decisionByRelay, "ops"); err != nil {
			a.log.Warn("unable to close a plugin connection card", zap.String("decision", card.ID), zap.Error(err))
		}
	}
}

// connectCardOutcome 是插件连接卡此刻的结果与账号名；空串 = 还没办完，继续等。
func (a *App) connectCardOutcome(ctx context.Context, owner string, view connectCardContext) (string, string) {
	service, err := a.mcpVisibleService(ctx, owner, view.ServiceID)
	if err != nil || service.AddonInstallID == "" {
		return "", ""
	}
	install, err := a.addons.getInstall(ctx, service.AddonInstallID)
	if err != nil {
		return "", ""
	}
	manifest, err := install.manifest()
	if err != nil {
		return "", ""
	}
	binding, err := a.mcpReadBinding(ctx, service.ID, owner)
	if err != nil || view.Since != 0 && binding.version() == view.Since {
		return "", ""
	}
	if status := connectionStatus(install, manifest, service, binding, mcpNow()); status != "connected" && status != "expiring" {
		return "", ""
	}
	switch install.State {
	case "active":
		return connectAnswerConnected, binding.Account
	case "failed":
		return connectAnswerPrepareFailed, binding.Account
	}
	return "", ""
}

// closeConnectCard 给一张还在等的连接卡记下结果，并把它送回发起的对话。changed=false 表示别处已经办过。
func (a *App) closeConnectCard(ctx context.Context, owner, id, answer, by, via string) (AgentDecision, bool, error) {
	d, changed, err := a.decisions.ResolveDecision(ctx, owner, id, decisionAnswered, answer, by, via, time.Now())
	if err != nil || !changed {
		return d, changed, err
	}
	a.reviews.Resolve(id)
	if d.SessionID != "" {
		a.streamToWeb(d.SessionID, wire.TypeReviewResolved, wire.ReviewResolved{
			ReqID: d.ID, SessionID: d.SessionID, Status: wire.ReviewStatusAnswered, Answer: d.Answer,
		})
	}
	a.broadcastDecision(owner, d)
	a.deliverDecisionToAsker(d)
	return d, true, nil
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
	_, changed, err := a.closeConnectCard(ctx, actor, id, connectAnswerRejected, decisionByUser, "web")
	if err != nil {
		return opsCall{}, err
	}
	if !changed {
		return opsCall{}, mcpFailure("ops_call_settled", "")
	}
	return opsCall{ID: id, Member: actor, Owner: actor, Status: "rejected"}, nil
}
