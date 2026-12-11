package relay

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"strings"
	"time"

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
		card, added, err := create(opsConnectCardID(who.member, who.session, scope, view.CatalogID, credentialID, n))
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

// settleOpsConnectCards 在服务启用成功后，把同一账号、同一服务还在等的「去连接」卡结清（服务端为准，网页不再自己忘掉）。
func (a *App) settleOpsConnectCards(ctx context.Context, owner, catalogID string) {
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
		}
		if json.Unmarshal([]byte(card.Context), &view) != nil || view.Kind != "connect" || view.CatalogID != catalogID {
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
