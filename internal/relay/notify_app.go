package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// notifySummaryRunes / pushSummaryRunes 分别是站内通知与移动 push 的摘要上限（锁屏更短保可读）。
const (
	notifySummaryRunes = 200
	pushSummaryRunes   = 100
	pushBodyRunes      = ext.PushBodyRunes
)

// 通知中心 relay 侧粘合层：App 实现 notify.Pusher（WS 加速推送），并承载「个人未读 + 命中公告
// 未读」的合并计数、公告受众 lazy 匹配（复用 registry 机器版本 / OS）、各事件源的 Emit 辅助。
//
// 一致性红线：未读计数 DB 权威、WS 仅加速。combinedUnread 每次都重新从 Store + 公告
// 重算，绝不依赖增量；web 每次重连主动 refetch /unread-count 纠 stale（与 fleet-authoritative 教训同构）。

// ===================== notify.Pusher 实现 =====================

// PushNew 给 accountID 在线 web 连接推一条 notification.new（乐观插入 + 角标 +1）。
func (a *App) PushNew(accountID string, n *notify.Notification) {
	if accountID == "" {
		return
	}
	platformOwned := a.notifyPlatformOwned()
	// 通知面板交给平台之后，云鸢不再往面板推条目；但「有个调试页想给你看」的提示卡和送达回执是
	// 云鸢自己的事（待看列表也在云鸢自己的库里）——不推，在线的网页就既不弹卡也不回执，
	// agent 那头只能得到「存下来了」。所以这一类照推，且不进只读调用方的推送流。
	if platformOwned && n.Type != notify.TypeDebugTunnelAsk {
		return
	}
	target, payload := a.noticeRules.PublicTarget(n.Type, n.ID, n.Payload)
	frame := wire.NotificationNew{
		ID:          n.ID,
		Type:        n.Type,
		Category:    string(n.Category),
		Title:       n.Title,
		Body:        n.Body,
		Payload:     payload,
		Target:      (*wire.NotificationTarget)(&target),
		ActionState: string(n.ActionState),
		Urgent:      n.Urgent,
		CreatedAt:   n.CreatedAt,
	}
	// 同一份载荷记进通知推送流（只读调用方凭游标续传）。等回执时 WS 会重推同一条，
	// 流里按通知 id 只记一次。
	if !platformOwned {
		recordCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		unlock := a.lockNotificationStream(accountID)
		_ = a.recordNotificationStream(recordCtx, accountID, wire.TypeNotificationNew, "new:"+n.ID, frame)
		unlock()
		cancel()
	}
	if a.hub == nil {
		return
	}
	f, err := wire.NewFrame(wire.TypeNotificationNew, frame)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(f, func(actor string) bool { return actor == accountID })
}

// RefreshUnread 计算 accountID 的权威未读（个人 + 命中公告）并推 notification.unread-count 纠偏。
func (a *App) RefreshUnread(ctx context.Context, accountID string) {
	if accountID == "" {
		return
	}
	if a.notifyPlatformOwned() {
		return
	}
	// 计数与记流在同一把账号锁里：先算的先记，流上最后一帧一定是最后算出来的那个值
	// （否则两次并发刷新可能把旧值记在新值后面，回放到最后停在一个过时的角标上）。
	unlock := a.lockNotificationStream(accountID)
	payload := a.combinedUnread(ctx, accountID)
	_ = a.recordNotificationStream(ctx, accountID, wire.TypeNotificationUnread, "", payload)
	unlock()
	if a.hub == nil {
		return
	}
	f, err := wire.NewFrame(wire.TypeNotificationUnread, payload)
	if err != nil {
		return
	}
	a.hub.BroadcastFiltered(f, func(actor string) bool { return actor == accountID })
}

// pushNotificationReadState 在已读持久写成功后，把“哪些条目已读”和同一时刻重算的 DB 权威计数
// 同时推给同账号全部 Web/App WS。随后保留 unread-count 兼容帧，旧客户端仍能灭角标。
func (a *App) pushNotificationReadState(ctx context.Context, accountID string, state wire.NotificationReadState) {
	if accountID == "" {
		return
	}
	if a.notifyPlatformOwned() {
		return
	}
	if state.ChangeID == "" {
		state.ChangeID = uuid.NewString()
	}
	// 推送流与 WS 同样两帧、同样顺序；计数与记流同在账号锁里（见 RefreshUnread）。
	unlock := a.lockNotificationStream(accountID)
	state.Unread = a.combinedUnread(ctx, accountID)
	_ = a.recordNotificationStream(ctx, accountID, wire.TypeNotificationRead, "", state)
	_ = a.recordNotificationStream(ctx, accountID, wire.TypeNotificationUnread, "", state.Unread)
	unlock()
	if a.hub == nil {
		return
	}
	readFrame, err := wire.NewFrame(wire.TypeNotificationRead, state)
	if err != nil {
		return
	}
	unreadFrame, err := wire.NewFrame(wire.TypeNotificationUnread, state.Unread)
	if err != nil {
		return
	}
	allow := func(actor string) bool { return actor == accountID }
	a.hub.BroadcastFiltered(readFrame, allow)
	a.hub.BroadcastFiltered(unreadFrame, allow)
}

// attentionEmission 描述一次「有人在等你」的扇出意图。actionProjectID 非空时这条等待属于某个
// 行动项目：通知 payload 会带上项目 id，锁屏深链也直接落到行动中心而不是只落会话。
type attentionEmission struct {
	accountID string
	session   Session
	kind      AttentionKind
	notifType string
	eventID   string
	// actionProjectID 让通知点得回那场行动。
	actionProjectID string
	// actionTitle 是那场行动的名字，用作**定位**。
	//
	// 🔴 没有它，headless 领队发出的通知会在「说不清哪个会话」那道门上被静默丢弃——
	// 它本来就没有会话。行动有名字，这就够说清是谁在等人了。
	actionTitle string
	// decisionID 让通知点开就落在那张卡上，而不是只落到会话。
	decisionID string
}

// emitSessionAttention is the single fan-out seam for actionable waiting
// states. Notification center, optimistic WebSocket notification.new, and
// mobile push all consume the exact same title/body mapping.
func (a *App) emitSessionAttention(accountID string, sess Session, kind AttentionKind, notifType, eventID string) {
	a.emitAttention(attentionEmission{
		accountID: accountID, session: sess, kind: kind,
		notifType: notifType, eventID: eventID,
	})
}

func (a *App) emitAttention(in attentionEmission) {
	if in.accountID == "" || isDevEscapeActor(in.accountID) {
		return
	}
	sess := in.session
	if a.attentionQuietUnderHost(sess, in.notifType, in.kind) {
		a.log.Debug("通知：行动有主持，成员的等待只留给主持，不通知用户",
			zap.String("session", sess.ID), zap.String("type", in.notifType))
		return
	}
	target := a.attentionTargetOf(sess)
	target.Action = strings.TrimSpace(in.actionTitle)
	title, body := attentionNotificationCopy(in.kind, sess.Agent, target)
	// 说不清「哪个会话」就不打扰（用户反馈）：一条既无标题定位又无事由细节的通知，
	// 除了制造焦虑没有任何用处。宁可静默——会话本身的等待状态在机群树与会话页上照常可见。
	if title == "" {
		a.log.Warn("通知：缺少会话定位信息，放弃发送等待通知",
			zap.String("account", in.accountID), zap.String("session", sess.ID))
		return
	}
	dedupeKey := attentionDedupeKey(in.notifType, in.eventID, sess.ID)
	payload := map[string]string{
		"sessionId":     sess.ID,
		"machineId":     sess.MachineID,
		"attentionKind": string(in.kind),
	}
	if in.actionProjectID != "" {
		payload["actionProjectId"] = in.actionProjectID
	}
	if in.decisionID != "" {
		payload["decisionId"] = in.decisionID
	}
	if a.notifyEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, inserted, err := a.notify.Emit(ctx, notify.EmitInput{
			AccountID: in.accountID,
			Type:      in.notifType,
			Category:  notify.CategorySession,
			Title:     title,
			Body:      body,
			Payload:   jsonx.Must(payload),
			DedupeKey: dedupeKey,
		}); err != nil {
			a.log.Warn("通知：投递会话等待通知失败",
				zap.String("account", in.accountID), zap.String("session", sess.ID), zap.Error(err))
		} else if inserted && a.hasTeamPolicy() {
			go a.sessionObserver().TeamAttentionMail(in.accountID)
		}
	}
	a.pushAttentionTo(pushAttentionInput{
		owner: in.accountID, sessionID: sess.ID, agent: sess.Agent,
		kind: in.kind, notifType: in.notifType, dedupeKey: dedupeKey,
		actionProjectID: in.actionProjectID, target: target, decisionID: in.decisionID,
	})
}

// announceDecision 是一张等用户本人决定的卡刚建好之后要做的全部事：推给在线网页、记事件、发通知。
func (a *App) announceDecision(d AgentDecision) {
	a.broadcastDecision(d.Owner, d)
	a.emitDecisionEvent(d.Owner, d, sessiontools.EventDecisionRequested)
	a.emitDecisionNotice(d)
}

// emitDecisionNotice 告诉用户有一张卡在等他确认：站内一条、手机推送一条，按卡号去重，点开落在这张卡上。
// 正文只写是哪台电脑、哪个对话，不带卡的内容。
func (a *App) emitDecisionNotice(d AgentDecision) {
	if d.Owner == "" || !d.pending() {
		return
	}
	sess, ok := a.sessions.Get(d.SessionID)
	if !ok || sess.Owner() != d.Owner {
		// 没有对话，或是别人的对话（团队审批卡发给审批人）：不带那个对话的编号、电脑和标题。
		other := ok && sess.Owner() != ""
		sess = Session{Title: a.decisionAskerLabel(d)}
		if !other {
			sess.MachineID = d.MachineID
		}
	} else if a.attentionTargetOf(sess).describe() == "" {
		sess.Title = a.decisionAskerLabel(d) // 对话没标题、电脑没名字：也不能让这张卡悄悄没人知道
	}
	a.emitAttention(attentionEmission{
		accountID: d.Owner, session: sess, kind: AttentionApproval,
		notifType: "review.request", eventID: d.ID, decisionID: d.ID,
	})
}

// decisionAskerLabel 给没有对话可指的卡找一个说得清来源的名字：发起方、自动化或服务，都没有就叫「智能体」。
func (a *App) decisionAskerLabel(d AgentDecision) string {
	v := a.decisionViewOf(d)
	if v.OpsCall != nil {
		// 团队成员这一类的 Name 是账号号，不能给人看：只说是哪项服务。
		if who := v.OpsCall.Who; who.Name != "" && who.Kind != "member" {
			return who.Name
		}
		if v.OpsCall.ServiceName != "" {
			return v.OpsCall.ServiceName
		}
	} else if v.Asker.Name != "" {
		return v.Asker.Name
	}
	// 没起名字的智能体也要通知到：卡本身点得开，不能因为缺名字就不提醒。
	return attentionAgentLabel(a.agentCredentialName(d.Owner, d.AskerCredential))
}

// ===================== 合并未读计数（DB 权威） =====================

// combinedUnread 计算「个人未读 + 命中受众的未读公告」。任一查询失败 → 退化为已得部分，
// 不假报 0（诚实，红线 G1）。Urgent = 个人紧急未读（安全 / 账单失败类）。
func (a *App) combinedUnread(ctx context.Context, accountID string) wire.NotificationUnread {
	out := wire.NotificationUnread{ByCategory: map[string]int{}}
	if center, ok := a.notifyStore.(notify.LocalCenterStore); ok {
		if u, err := center.UnreadByAccount(ctx, accountID); err == nil {
			for cat, n := range u.ByCategory {
				out.ByCategory[string(cat)] += n
			}
			out.Total += u.Total
			out.Urgent = u.Urgent
		} else {
			a.log.Warn("通知：统计个人未读失败", zap.String("account", accountID), zap.Error(err))
		}
	}
	// 命中受众的未读公告计入 system 分类。
	if anns, err := a.matchedAnnouncements(ctx, accountID); err == nil {
		unreadAnn := 0
		for _, an := range anns {
			if !an.Read {
				unreadAnn++
			}
		}
		if unreadAnn > 0 {
			out.ByCategory[string(notify.CategorySystem)] += unreadAnn
			out.Total += unreadAnn
		}
	}
	return out
}

// ===================== 系统公告受众 lazy 匹配 =====================

// matchedAnnouncements 返回对 accountID 当前可见的公告（活跃窗内 + 受众命中 + created_at > 账号锚点），
// 并按 announcement_reads 回填 Read 态。created_at > 锚点：新用户不补历史。
func (a *App) matchedAnnouncements(ctx context.Context, accountID string) ([]notify.Announcement, error) {
	if a.notifyStore == nil {
		return nil, nil
	}
	anns, err := a.notifyStore.ActiveAnnouncements(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	readSet, err := a.notifyStore.AnnouncementReadSet(ctx, accountID)
	if err != nil {
		return nil, err
	}
	anchor := a.accountAnchor(ctx, accountID)
	out := []notify.Announcement{}
	for i := range anns {
		an := anns[i]
		if !a.audienceMatches(accountID, an.Audience) {
			continue
		}
		// 新用户不补历史：公告早于账号锚点则不展示。锚点零值（无订阅行 / 解析不出）→ 不截断（全展示）。
		if !anchor.IsZero() && an.CreatedAt.Before(anchor) {
			continue
		}
		an.Read = readSet[an.ID]
		out = append(out, an)
	}
	return out, nil
}

// audienceMatches 判 accountID 是否命中某公告受众（复用 registry 机器版本 / OS）。
func (a *App) audienceMatches(accountID string, aud notify.Audience) bool {
	switch strings.TrimSpace(aud.Kind) {
	case "", "all":
		return true
	case "accounts":
		for _, id := range aud.Accounts {
			if strings.TrimSpace(id) == accountID {
				return true
			}
		}
		return false
	case "daemon_version":
		want := strings.TrimSpace(aud.Value)
		for _, m := range a.machinesOf(accountID) {
			if m.DaemonVersion == want || m.DaemonBuildRef == want {
				return true
			}
		}
		return false
	case "os":
		want := strings.ToLower(strings.TrimSpace(aud.Value))
		for _, m := range a.machinesOf(accountID) {
			if strings.ToLower(m.OS) == want {
				return true
			}
		}
		return false
	default:
		return false // 未知受众类型保守不命中（不误投）
	}
}

// machinesOf 返回某 account 拥有 / 可见的机器（用于受众按 OS / 版本定向）。
func (a *App) machinesOf(accountID string) []Machine {
	owned, _ := a.snapshotMachineIDsFor(nil, accountID)
	out := make([]Machine, 0, len(owned))
	for id := range owned {
		if machine, ok := a.registry.Get(id); ok {
			out = append(out, machine)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (a *App) accountAnchor(ctx context.Context, owner string) time.Time {
	if a.firstActivityAt == nil {
		return time.Time{}
	}
	return a.firstActivityAt(ctx, owner)
}

// ===================== 事件源 Emit 辅助（WS5 接线） =====================

// notifyEnabled 报告通知子系统是否装配（dev / 测试无 store 时 Emit 全 no-op，不阻塞主流程）。
func (a *App) notifyEnabled() bool { return a.notify != nil }

// turnDoneDedupeKey 只在 relay 已签发 generation 时生成逐轮唯一键。同一长命会话的后续轮
// generation 不同，绝不会被吞；同轮因落库失败/relay 重启重放时则能在站内与 push 两层幂等。
// 旧 daemon / initialPrompt 没有 generation 时留空，保持兼容且不拿 session 固定键误吞后续轮。
func turnDoneDedupeKey(sessionID, generation string) string {
	generation = strings.TrimSpace(generation)
	if generation == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(sessionID) + "\x00" + generation))
	return "kite:turn:" + hex.EncodeToString(sum[:])
}

func turnDoneDedupeKeyWithDelivery(sessionID, generation, deliveryID string) string {
	if key := turnDoneDedupeKey(sessionID, generation); key != "" {
		return key
	}
	deliveryID = strings.TrimSpace(deliveryID)
	if deliveryID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(sessionID) + "\x00delivery\x00" + deliveryID))
	return "kite:turn:" + hex.EncodeToString(sum[:])
}

// emitTurnDone 把 agent 一轮完成写进 Kite 自己的通知中心。此前完成事件只旁挂移动 push-gateway，
// 网页在线时除了终端停止滚动没有任何可见提醒，离线后也没有站内留痕；这与 push 客户端注释中
// “站内信 + WS 直播仍是权威”的承诺不一致。message 为 agent 本轮收尾摘要（可空，回落通用文案）。
func (a *App) emitTurnDone(ctx context.Context, accountID string, sess Session, generation, message string) {
	if err := a.emitTurnDoneDurable(ctx, accountID, sess, generation, "", message); err != nil {
		a.log.Warn("通知：投递一轮完成站内通知失败",
			zap.String("account", accountID), zap.String("session", sess.ID), zap.Error(err))
	}
}

// emitTurnDoneDurable 把通知落库错误交还 terminal inbox worker 重试。generation 为空的
// TUI/旧兼容完成以稳定 deliveryId 作为 dedupe fallback，重启重放也只生成一条站内通知。
func (a *App) emitTurnDoneDurable(ctx context.Context, accountID string, sess Session, generation, deliveryID, message string) error {
	if sess.Purpose == wire.SessionPurposeAutomation {
		return nil
	}
	if !a.notifyEnabled() || isDevEscapeActor(accountID) {
		return nil
	}
	label := strings.TrimSpace(a.sessionDisplayTitle(sess))
	if label == "" {
		label = strings.TrimSpace(sess.Agent)
	}
	summary := textx.SanitizeForNotify(message, notifySummaryRunes)
	// 没有本轮摘要就不发（用户 2026-07-24 反馈）：一条只说「一轮已完成 · 有新的进展」的通知不解释
	// 任何事——主任务往往还没到阶段性成果，中途每轮都响只是打扰。有话可说才值得占用一次提醒。
	if summary == "" {
		return nil
	}
	body := summary
	if label != "" {
		body = "「" + textx.TruncForAudit(label) + "」：" + summary
	}
	if _, _, err := a.notify.Emit(ctx, notify.EmitInput{
		AccountID: accountID,
		Type:      notify.TypeTurnDone,
		Category:  notify.CategorySession,
		Title:     "一轮已完成",
		Body:      body,
		Payload: jsonx.Must(map[string]string{
			"sessionId": sess.ID,
			"machineId": sess.MachineID,
		}),
		DedupeKey: turnDoneDedupeKeyWithDelivery(sess.ID, generation, deliveryID),
		// 人就在网页前看着，这条知会不必再留未读。
		Read: a.hub != nil && a.hub.HasWebActor(accountID),
	}); err != nil {
		return err
	}
	return nil
}

func sessionDoneDedupeKey(sessionID, deliveryID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sessionID) + "\x00session.done\x00" + strings.TrimSpace(deliveryID)))
	return "kite:session:" + hex.EncodeToString(sum[:])
}

// sessionNotificationRecipient follows session ownership rather than machine ownership:
// a grantee-started session belongs to that starter.  StartedBy is relay-authored on
// session.start and persisted; validate current visibility before using it.  A non-empty
// but no-longer-authorized starter does not fall back to the machine owner, avoiding a
// cross-user notification leak.  Legacy rows without StartedBy retain owner fallback.
func (a *App) sessionNotificationRecipient(sess Session) (string, bool, error) {
	if sess.Purpose == wire.SessionPurposeAutomation {
		return "", false, nil
	}
	if sess.StartedBy != "" && !isDevEscapeActor(sess.StartedBy) {
		visible, err := a.machineVisibleToChecked(sess.StartedBy, sess.MachineID)
		if err != nil {
			return "", false, err
		}
		if visible {
			return sess.StartedBy, true, nil
		}
		return "", false, nil
	}
	owner, owned, err := lookupMachineOwner(a.authn, sess.MachineID)
	return owner, owned, err
}

func laneStartedDedupeKey(sessionID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(sessionID) + "\x00session.lane_started"))
	return "kite:lane:" + hex.EncodeToString(sum[:])
}

// emitLaneStarted 在行动的一路成员会话起来时告诉用户一声（分路开启）。
//
// 它和分路结束（session.done）是行动里用户唯一会逐路收到的两条进度通知，所以**不经成员静默闸**：
// 不论行动此刻有没有主持都发。按会话幂等——同一会话的续接、重连、daemon 重放都落在同一条上：
// 站内记录与手机推送共用同一个去重键。主持自己、不在行动里的会话、已结束的行动都不发。
//
// 失败只记日志，不影响会话登记（调用在 session.started 的栅栏里，不能因为一条提醒拖住启动）。
func (a *App) emitLaneStarted(ctx context.Context, sess Session, resumed bool) {
	if resumed || sess.TaskID == "" || sess.TaskRole != taskRoleMember {
		return
	}
	t, ok := a.codenameTaskOfSession(sess)
	if !ok || sess.ID == t.MainSessionID {
		return
	}
	recipient, visible, err := a.sessionNotificationRecipient(sess)
	if err != nil {
		a.log.Warn("通知：分路开启通知收件人查询失败，本次不发", zap.String("session", sess.ID), zap.Error(err))
		return
	}
	if !visible || recipient == "" || isDevEscapeActor(recipient) {
		return
	}
	lane := strings.TrimSpace(sess.TaskLane)
	if a.dossier != nil && lane != "" {
		if row, found, laneErr := a.dossier.GetLane(ctx, t.Owner, t.ID, lane); laneErr == nil && found && strings.TrimSpace(row.Title) != "" {
			lane = row.Title
		}
	}
	laneName := textx.SanitizeForNotify(lane, 40)
	if laneName == "" {
		laneName = "新成员"
	}
	machine := textx.SanitizeForNotify(a.attentionTargetOf(sess).Machine, 24)
	agent := attentionAgentLabel(sess.Agent)
	codename := textx.SanitizeForNotify(t.Codename, 24)
	title := "会话「" + codename + "」来了一个新成员"
	parts := []string{laneName}
	if machine != "" {
		parts = append(parts, machine)
	}
	parts = append(parts, agent)
	body := textx.SanitizeForNotify(strings.Join(parts, " · "), pushBodyRunes)
	dedupe := laneStartedDedupeKey(sess.ID)
	payload := map[string]string{
		"noticeKind": "lane_started", "sessionId": sess.ID, "machineId": sess.MachineID,
		"actionId": t.ID, "actionCodename": codename, "laneName": laneName, "machineLabel": machine, "agentLabel": agent,
	}
	if a.notifyEnabled() {
		emitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		_, _, emitErr := a.notify.Emit(emitCtx, notify.EmitInput{
			AccountID: recipient, Type: notify.TypeLaneStarted, Category: notify.CategorySession,
			Title: title, Body: body, Payload: jsonx.Must(payload), DedupeKey: dedupe,
			// 人就在网页前看着，这条知会不必再留未读（与一轮完成同口径）。
			Read: a.hub != nil && a.hub.HasWebActor(recipient),
		})
		cancel()
		if emitErr != nil {
			a.log.Warn("通知：投递分路开启通知失败", zap.String("session", sess.ID), zap.Error(emitErr))
		}
	}
	if a.pushNotifier != nil {
		a.pushNotifier.Dispatch(pushEvent{
			UserID: recipient, Product: "kite", NotifType: notify.TypeLaneStarted, Title: title, Body: body,
			Deeplink: kiteSessionDeeplink(sess.ID), DedupeKey: dedupe, ThreadID: sess.ID, BadgeDelta: 0, TS: time.Now().Unix(),
		})
	}
}

// memberQuietUnderHost 报告这个会话是不是「有主持的行动」里的成员（分路）。
//
// 行动有主持时，成员的逐轮动静（做完一轮、停下来、等输入、卡住）是给主持看的：它们走成员事件、
// 事件日志照常完整，只是不再逐条推给用户。用户只在两种时刻被打扰：分路结束（session.done），
// 以及只有他本人能答的事（决策卡、评审卡、授权 / 审批）。
//
// 「有主持」以 relay 的权威状态为准——行动的主对话会话此刻是否在跑（mainHosted），不看客户端、
// 也不看行动状态机上次落的值：主持中途结束的那一刻起，这里立刻回 false，后续成员通知恢复原样。
// 没有行动的普通会话、已结束 / 已删除的行动、交接前的老主持（former）都不在此列。
func (a *App) memberQuietUnderHost(sess Session) bool {
	if sess.TaskID == "" || sess.TaskRole != taskRoleMember {
		return false
	}
	t, ok := a.codenameTaskOfSession(sess)
	if !ok || sess.ID == t.MainSessionID {
		return false
	}
	return a.mainHosted(t)
}

// attentionQuietUnderHost 判定一条「会话在等人」的提醒要不要因为行动有主持而静默。
//
// 只静默「等输入 / 卡住」这两类进度性提醒（session.blocked、question.request）。授权 / 审批、
// 评审、拍板都是只有用户本人能答的事，属于「等你决定」，不算分路的进度，永远照常通知。
func (a *App) attentionQuietUnderHost(sess Session, notifType string, kind AttentionKind) bool {
	switch notifType {
	case notify.TypeSessionBlocked, "question.request":
	default:
		return false
	}
	switch kind {
	case AttentionApproval, AttentionReview, AttentionDecision:
		return false
	}
	return a.memberQuietUnderHost(sess)
}

// emitSecurityCrossTenant 在越权操控他人机器被拦时，给被越权机器的 owner 投递安全通知。
// dedupeKey 含「日期」→ 每机每日至多一条（防攻击者反复尝试灌爆受害者通知；安全可见但不被滥用做 DoS）。
func (a *App) emitSecurityCrossTenant(machineID, op string) {
	if !a.notifyEnabled() {
		return
	}
	owner, ok, ownerErr := lookupMachineOwner(a.authn, machineID)
	if ownerErr != nil {
		a.log.Warn("通知：机器归属暂不可用，安全通知本轮不投递",
			zap.String("machine", machineID), zap.Error(ownerErr))
		return
	}
	if !ok || owner == "" || isDevEscapeActor(owner) {
		return
	}
	day := time.Now().Format("2006-01-02")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := a.notify.Emit(ctx, notify.EmitInput{
		AccountID: owner,
		Type:      notify.TypeSecurityCrossTenant,
		Category:  notify.CategorySecurity,
		Title:     "拦截了一次越权操作",
		Body:      "有人尝试操控你的机器（" + textx.TruncForAudit(op) + "）但被拒绝。若非你本人请检查机器接入凭证。",
		DedupeKey: owner + ":security.cross_tenant:" + machineID + ":" + day,
	}); err != nil {
		a.log.Warn("通知：投递安全越权通知失败", zap.String("owner", owner), zap.Error(err))
	}
}

// ===================== 留存裁剪（WS7 / N-13） =====================

// runNotifyRetentionSweeper 周期物删过期通知：已读 > NotifyReadRetentionDays、
// 未读 > NotifyUnreadRetentionDays 物删；未到期不删（红线）。Interval<=0 关闭。启动即跑一次。
func (a *App) runNotifyRetentionSweeper(ctx context.Context) {
	if a.cfg.NotifyRetentionSweepInterval <= 0 {
		return
	}
	for _, name := range []string{"sb.retention.notifications", "sb.retention.stream", "sb.retention.announcements"} {
		go a.startSBJob(ctx, name, nil)
	}
	<-ctx.Done()
}

// notificationStreamWindow 是通知推送流副本的留存窗口：已读 / 未读两种保留期里较短的那个。
// 原通知至少活这么久，所以按它裁剪的副本不会比原件活得久；它同时是「最近连过推送流」的判据——
// 更久没连的账号不再记新的帧。
func notificationStreamWindow(readDays, unreadDays int) time.Duration {
	if readDays <= 0 {
		readDays = 90
	}
	if unreadDays <= 0 {
		unreadDays = 180
	}
	days := readDays
	if unreadDays < days {
		days = unreadDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (a *App) notifyPlatformOwned() bool { return a.notifyCenter != nil }
