package relay

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 对话里的用户条目带着 daemon 写进终端时用的送达编号（daemonDeliveryID，哈希过、含发送者），
// 网页记着的是发送时的原始编号。relay 把对话转给网页的这一处换回去：网页只认原始编号，
// 一条消息的「本机待发」与「对话回显」靠它对成一个气泡。
// 原始编号只给发送者本人：别的账号的页面拿到它会与自己的编号撞名，所以其余观看者保持原样。
const wireDeliveryPrefix = "delivery:"

// 成员提醒的送达编号以 noticeBatchPrefix 开头，不在送达表里；它们的编号记在 session_notice_refs（NT 设计）。

// wireDeliveryRef 是一条送达的发送者、原始编号，以及算发件方身份要用的那几项（来源与目标会话）。
type wireDeliveryRef struct {
	owner, id string
	d         sessionDelivery
	// fromName / fromRole：会话发来的这一条的发件方可读身份（见 session_delivery_sender.go）。
	fromName, fromRole string
	// mentionText：用户输入的原文（含占位），只在正文含 @ 提到时有值；配对成功且展开结果与记录正文相符才交给气泡。
	mentionText string
	// notice：这条通知背后的编号记录（session_notice_refs）；没有记录（升级前送达的历史条目）就是 nil。
	notice *noticeRefRecord
}

// wireIDs 回这个会话里每条送达的「daemon 编号 → 发送者与原始编号」。
// 直接读送达表算出来，所以 relay 重启后仍成立，不另存一份映射。
func (s *sessionDeliveryStore) wireIDs(ctx context.Context, sid string) (map[string]wireDeliveryRef, error) {
	out := map[string]wireDeliveryRef{}
	add := func(d sessionDelivery) {
		out[daemonDeliveryID(d)] = wireDeliveryRef{owner: d.Owner, id: d.DeliveryID, d: d, mentionText: d.MentionText}
	}
	if s.db == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, d := range s.deliveries {
			if d.SessionID == sid {
				add(d)
			}
		}
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT owner,delivery_id,origin_kind,origin_session,mention_text,source FROM session_deliveries WHERE session_id=?`, sid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		d := sessionDelivery{SessionID: sid}
		var kind, origin string
		var mention sql.NullString
		if err := rows.Scan(&d.Owner, &d.DeliveryID, &kind, &origin, &mention, &d.Source); err != nil {
			return nil, err
		}
		d.MentionText = mention.String
		if kind != "" {
			d.Origin = &wire.DeliveryOrigin{Kind: kind, SessionID: origin}
		}
		add(d)
	}
	return out, rows.Err()
}

// convDeliveryIDs 给一帧对话（conv.event / conv.snapshot）取换编号要用的映射。
// 帧里没有送达编号时不查库，回 nil（restoreDeliveryIDs 见 nil 原样返回）。
// 广播可用部分映射继续转发，定向快照按剩余预算处理查询错误。
func (a *App) convDeliveryIDs(ctx context.Context, session string, f wire.Frame) (map[string]wireDeliveryRef, error) {
	if !bytes.Contains(f.Payload, []byte(`"deliveryId":"`+wireDeliveryPrefix)) && !bytes.Contains(f.Payload, []byte(`"deliveryId":"`+noticeBatchPrefix)) {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ids, err := a.deliveries.wireIDs(ctx, session)
	if err != nil {
		a.log.Warn("relay: 读对话送达编号失败", zap.String("session", session), zap.Error(err))
		return nil, err
	}
	for k, ref := range ids {
		ref.fromName, ref.fromRole = a.deliverySender(ref.d)
		ids[k] = ref
	}
	// 通知背后的编号：按条目上的送达编号补上。查不到（升级前的历史条目、读库失败）就原样转发，帧不丢，只是没有小标签。
	notices, err := a.noticeRefs.forSession(ctx, session)
	if err != nil {
		a.log.Warn("relay: 读对话通知编号失败", zap.String("session", session), zap.Error(err))
		return ids, err
	}
	for noticeID, rec := range notices {
		ref := ids[noticeID]
		ref.notice = &rec
		ids[noticeID] = ref
	}
	return ids, nil
}

// noticeFromRelay 说明这条对话条目是云鸢自己送来的话（提醒、决策结论），而不是别的对话里的智能体发来的。
// 决策结论走送达事务时来源是 decision（或转给新主持的 decision_forward、验证通过的转达 relay_answer），
// 在 daemon 看来都不是网页发的，会被画成「别的对话发来的」；这里换回「云鸢提醒」（NT D3）。
func noticeFromRelay(ref wireDeliveryRef) bool {
	switch ref.d.Source {
	case "decision", "system":
		return true
	}
	return ref.notice != nil && (ref.notice.Source == noticeSourceMember || ref.notice.Source == noticeSourceDecisionForward || ref.notice.Source == noticeSourceRelayAnswer)
}

func restoreDeliveryIDs(f wire.Frame, actor string, ids map[string]wireDeliveryRef) wire.Frame {
	if len(ids) == 0 {
		return f
	}
	fix := func(it *wire.ConvItem) {
		if it == nil || !strings.HasPrefix(it.DeliveryID, wireDeliveryPrefix) && !strings.HasPrefix(it.DeliveryID, noticeBatchPrefix) {
			return
		}
		ref, ok := ids[it.DeliveryID]
		if !ok {
			return
		}
		// Remove the nil-sender fallback once every daemon sets sender at delivery admission.
		kiteNotice := it.Sender == nil && it.Source == wire.ConvSourceKite || it.Sender != nil && it.Sender.Kind != wire.ConvSenderUser
		if kiteNotice && noticeFromRelay(ref) {
			it.Sender = &wire.ConvSender{Kind: wire.ConvSenderSystem, Class: wire.ConvClassNotice}
		}
		// 会话发来的：气泡上说「谁发来的」，名称与角色对所有观看者一样。
		if it.Sender != nil && it.Sender.Kind == "session" {
			it.Sender.Name, it.Sender.Role = ref.fromName, ref.fromRole
		}
		// 通知背后的编号：对话页在提醒下面画小标签；用户本人的气泡不带。
		if ref.notice != nil && kiteNotice {
			it.Refs = ref.notice.Refs
		}
		// 气泡原文：用户当时输入的、含占位的形态。只有展开结果与这条记录的正文去掉首尾空白后逐字相等才附，
		// 对不上（智能体那边改写了正文、附件拼进了正文、用户在终端里自己打的）就不附，网页照记录正文显示、不高亮。
		// 内容与正文相同、只多了占位，所以不止发送者本人，所有观看者都给。
		if ref.mentionText != "" && strings.TrimSpace(expandMentionTokens(ref.mentionText)) == strings.TrimSpace(it.Text) {
			it.MentionText = ref.mentionText
		}
		if ref.owner == actor {
			it.DeliveryID = ref.id
		}
	}
	switch f.Type {
	case wire.TypeConvEvent:
		var d wire.ConvDelta
		if f.Decode(&d) != nil {
			return f
		}
		fix(d.Item)
		if out, err := wire.NewFrame(f.Type, d); err == nil {
			return withEnvelope(f, out)
		}
	case wire.TypeConvSnapshot:
		var s wire.ConvSnapshot
		if f.Decode(&s) != nil {
			return f
		}
		for i := range s.Items {
			fix(&s.Items[i])
		}
		if out, err := wire.NewFrame(f.Type, s); err == nil {
			return withEnvelope(f, out)
		}
	}
	return f
}

// withEnvelope 只换载荷，帧头（机器、序号等）照旧。
func withEnvelope(orig, rewritten wire.Frame) wire.Frame {
	orig.Payload = rewritten.Payload
	return orig
}
