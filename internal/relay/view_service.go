package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// view_service.go —— 待看记录的服务层。
//
//	创建 / 合并   ask_to_show 的 relay 侧（createViewFromAsk）
//	打开服务      网页 /decisions/:id/open、旧网页 /debug-tunnels?askId=vw_…、通知动作 accept、委托 enter 共用（openView）
//	不用看了      网页 /decisions/:id/dismiss、旧网页通知动作 dismiss（skipView）
//	到期扫描      sweepDueViews（挂在 30 秒一轮的 runDecisionSweeper 上）
//
// 待看记录从不进入提问存储：它不是「智能体的提问」，不会被答复、不往会话里注入文字、不进行动转达、
// 不被语音助手设备播报。外部收件箱门面（REST / WS / MCP 三工具）按 ID 前缀分派，原 ask 存储及一切答复来源认证只读 ask。

// ── 呈现 ────────────────────────────────────────────────────────────────────

// viewDecisionOf 把一条待看记录呈现成网页 / WS 共用的 decisionView（kind=view）。
// 已过期但扫描器还没扫到的 pending 一律按 expired 呈现。
func (a *App) viewDecisionOf(v AgentView) decisionView {
	status := v.EffectiveStatus()
	exp := v.ExpiresAt
	dv := decisionView{
		ID: v.ID, Kind: decisionKindView, Status: status, Question: v.Title, SessionID: v.SessionID,
		MachineID: v.MachineID, CreatedAt: v.CreatedAt, ExpiresAt: &exp, SurfacedAt: v.SurfacedAt,
		Asker: decisionAsker{Kind: "session", Name: v.Agent},
		View: &decisionViewPage{
			Port: v.Port, Path: v.Path, Title: v.Title, Note: v.Note, ReviewFocus: v.ReviewFocus, MachineID: v.MachineID,
			MachineLabel: a.machineLabelFor(v.MachineID), Agent: v.Agent, Revision: v.Revision,
		},
	}
	if a.viewReviews != nil {
		if r, ok, e := a.viewReviews.store.get(context.Background(), v.Owner, v.ID); e == nil && ok {
			s := r.summary(v, a.viewReviews.now())
			dv.View.Review = &s
			if r.State == "submitted" {
				dv.Status = decisionAnswered
				dv.Answer = "reviewed"
				dv.AnsweredAt = r.SubmittedAt
				dv.AnsweredBy = decisionByUser
			}
		}
	}
	if v.ResolvedVia == "port_closed" {
		dv.View.Availability = "ended"
	}
	switch status {
	case decisionAnswered:
		// 「已打开」：只保证 relay 已为用户签发进入票并落定，不保证页面渲染、用户看完。
		if dv.Answer != "reviewed" {
			dv.Answer, dv.AnsweredAt, dv.AnsweredBy = "opened", v.ResolvedAt, v.ResolvedBy
		}
	case decisionWithdrawn:
		dv.WithdrawnBy, dv.ResolvedAt = v.ResolvedBy, v.ResolvedAt
	case decisionExpired:
		// 扫描器还没落库的过期（Lapsed）没有 ResolvedAt：它过期的时刻就是期限。
		if dv.ResolvedAt = v.ResolvedAt; dv.ResolvedAt == nil {
			dv.ResolvedAt = &exp
		}
	}
	return dv
}

// broadcastView 把待看记录的新状态推给这个账号所有声明了 caps=decision-kinds 的在线网页
// （旧标签页看不懂 kind=view 的帧；重连后自行 GET 纠偏）。
func (a *App) broadcastView(owner string, v AgentView) {
	if a.viewReviews != nil && (v.EffectiveStatus() == decisionExpired || v.EffectiveStatus() == decisionWithdrawn) {
		_ = a.viewReviews.close(context.Background(), v)
	}
	viewChangesSB.Notify(viewChangeKeySB{a, owner, v.ID})
	if a.hub == nil || owner == "" {
		return
	}
	f, err := wire.NewFrame(wire.TypeDecisionUpdated, a.viewDecisionOf(v))
	if err != nil {
		return
	}
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool {
		return c.decisionKinds && (c.actor == owner || isDevEscapeActor(owner))
	})
	a.announceAppEvent(owner, "debug", v.ID)
	a.announceAppEvent(owner, "decision", v.ID)
}

// ── 创建 / 合并（ask_to_show）──────────────────────────────────────────

// viewCreateRetryWait bounds each old retry window; the notifier now waits at most two windows.
var viewCreateRetryWait = time.Second

// mergeIntoLiveTunnel 是 W11 ①：用户正开着这一页（隧道存活且两分钟内有人看）→ 就地更新名称 / 页面并按额度续期。
// 不写待看记录，也不提醒：他已经在看了。只对用户自己的会话生效；委托任务里的请求按任务回调给产品，不在这里合并。
func (a *App) mergeIntoLiveTunnel(owner, machineID, agent string, payload debugAskPayload, reqID string) (wire.DebugTunnelRequestResult, bool) {
	if a.tunnelStore == nil {
		return wire.DebugTunnelRequestResult{}, false
	}
	target := fmt.Sprintf("port=%d", payload.Port)
	// 只有这条隧道最近真的有人在看，才合并且不打扰；隧道开着但没人看（新窗口被拦、标签页关了），就照常提醒。
	existing, found := a.tunnelStore.FindLive(owner, machineID, uint16(payload.Port))
	if !found || !tunnelRecentlyViewed(existing, a.tunnelStore.now()) {
		return wire.DebugTunnelRequestResult{}, false
	}
	renew, renewed := a.cfg.TunnelTTL, true
	if allowed, _, _ := a.evaluateGate(ext.GateTunnelOpen, owner, ""); !allowed {
		renew, renewed = 0, false
	}
	fresh, ok := a.tunnelStore.Refresh(existing.ID, tunnelRefresh{
		Title: payload.Title, Agent: agent, Path: payload.Path, SetPath: true, Renew: renew,
		SetFocus: true, Focus: payload.ReviewFocus, FocusKey: existing.FocusKey,
	})
	if !ok {
		return wire.DebugTunnelRequestResult{}, false
	}
	a.announceAppEvent(owner, "debug", fresh.ID)
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelAsk, MachineID: machineID, Actor: owner,
		SessionID: payload.SessionID, Result: "ok", Target: target,
		Detail: fmt.Sprintf("merged tunnel=%s renewed=%t until=%s req=%s",
			fresh.ID, renewed, fresh.ExpiresAt.UTC().Format(time.RFC3339), reqID),
	})
	until := fresh.ExpiresAt
	return wire.DebugTunnelRequestResult{
		Status: wire.DebugAskMerged, MergedInto: wire.DebugAskMergedTunnel,
		Outcome:   wire.DebugAskOutcomeMergedPage,
		ExpiresAt: &until, Renewed: renewed, WebClients: a.hub.WebClientCount(owner),
	}, true
}

// createViewFromAsk 把一次「请你看一眼」落成待看记录（或合并进同业务键已有的那一条），并按 W11 的四种结果回话。
// reject 由调用方给（带审计）。asker 是经认证的发问方（会话 ID）；认不出会话的调用没有身份，不是参与者。
func (a *App) createViewFromAsk(ctx context.Context, owner, machineID, agent string, p debugAskPayload, reqID string,
	asker ViewParticipant,
	reject func(owner, code string) wire.DebugTunnelRequestResult) wire.DebugTunnelRequestResult {
	in := ViewCreate{
		Owner: owner, MachineID: machineID, Port: p.Port, Path: p.Path, Title: p.Title, Note: p.Note, ReviewFocus: p.ReviewFocus,
		Agent: agent, Asker: asker,
	}
	var res ViewCreateResult
	for try := 0; ; try++ {
		var err error
		res, err = a.views.CreateOrMerge(ctx, in)
		if err != nil {
			a.log.Warn("relay: 记录待看页面失败", zap.String("machine", machineID), zap.Error(err))
			return reject(owner, wire.DebugAskCodeStoreFailed)
		}
		// 冲突协议里顺手落成 expired 的旧行：广播给网页，让它们离开牌堆。
		for _, old := range res.Expired {
			a.broadcastView(owner, old)
		}
		if res.Kind != viewRetryLater {
			break
		}
		if try >= 2 {
			return reject(owner, wire.DebugAskCodeRetryLater)
		}
		if err := a.waitViewChangeSB(ctx, owner, res.View); err != nil {
			return reject(owner, wire.DebugAskCodeRetryLater)
		}
	}
	v := res.View
	accepted, reviewErr := a.viewReviews.onAsk(ctx, v, p.Shots)
	if reviewErr != nil {
		return reject(owner, wire.DebugAskCodeStoreFailed)
	}
	target := fmt.Sprintf("port=%d", p.Port)
	out := wire.DebugTunnelRequestResult{
		Shots: accepted, DecisionID: v.ID, NotificationID: v.ID, Revision: v.Revision, WebClients: a.hub.WebClientCount(owner),
	}
	exp := v.ExpiresAt
	out.DecisionExpiresAt = &exp
	switch {
	case res.Kind == viewCreated:
		out.Outcome, out.Status = wire.DebugAskOutcomeCreated, wire.DebugAskStored
		out.Delivery = wire.DebugAskDeliveryStored
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelAsk, MachineID: machineID, Actor: owner,
			SessionID: p.SessionID, Result: "ok", Target: target, Detail: "created view=" + v.ID + " req=" + reqID,
		})
		a.deliverNewView(owner, v, &out)
	case res.ContentChanged:
		out.Outcome, out.Status, out.MergedInto = wire.DebugAskOutcomeMergedRequest, wire.DebugAskMerged, wire.DebugAskMergedAsk
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelAsk, MachineID: machineID, Actor: owner,
			SessionID: p.SessionID, Result: "ok", Target: target, Detail: "merged view=" + v.ID + " req=" + reqID,
		})
		a.broadcastView(owner, v)
	default:
		// 与已有的那一条完全相同：revision 照样 +1 以便客户端对齐内容，但不再提示。
		out.Outcome, out.Status, out.Duplicate = wire.DebugAskOutcomeDuplicate, wire.DebugAskStored, true
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelAsk, MachineID: machineID, Actor: owner,
			SessionID: p.SessionID, Result: "ok", Target: target, Detail: "duplicate view=" + v.ID + " req=" + reqID,
		})
		a.broadcastView(owner, v)
	}
	return out
}

// debugAskAckWaitDefault 是 Config 没配时等网页回执的窗口（2 秒）。
const debugAskAckWaitDefault = 2 * time.Second

// debugAskAckWait 是等网页回报真实展示的窗口：网页的顶栏入口播提示是毫秒级的事；等不到就说明没有人在那个页面上，再等也不会来。
func (a *App) debugAskAckWait() time.Duration {
	if a.cfg != nil && a.cfg.DebugAskAckWait > 0 {
		return a.cfg.DebugAskAckWait
	}
	return debugAskAckWaitDefault
}

// deliverNewView 把一条新建的待看记录推给在线网页，并等它们回报真实展示（inbox.surfaced）：
// 等到合格回执才算 delivered（提醒已出现在用户屏幕上，不代表看过这一页），等不到如实回 stored。
//
// 登记等待者必须在广播之前——网页回执与推送之间只差一次往返，先推后登记会漏掉它。
// 只有声明了 caps=decision-kinds 的连接收得到这类帧，也只有它们能回执；旧标签页的补弹不产生这条帧，所以仍是 stored。
func (a *App) deliverNewView(owner string, v AgentView, out *wire.DebugTunnelRequestResult) {
	out.Delivery = wire.DebugAskDeliveryStored
	var ack <-chan struct{}
	if a.hub.DecisionKindsClientCount(owner) > 0 {
		ack = a.notifyAcks.expect(v.ID, owner)
		defer a.notifyAcks.forget(v.ID)
	}
	a.broadcastView(owner, v)
	if ack == nil {
		return
	}
	select {
	case <-ack:
		out.Status, out.Delivery = wire.DebugAskDelivered, wire.DebugAskDeliveryDelivered
		if shown, ok, err := a.views.Get(context.Background(), owner, v.ID); err == nil && ok {
			out.ShownAt = shown.SurfacedAt
		}
	case <-time.After(a.debugAskAckWait()):
	}
}

// noteInboxSurfaced 受理网页的 inbox.surfaced：只收 vw_（dc_ / av_ 的回执被忽略，不报错、不写任何表）；
// 调用方（WS 读循环）已保证来自非委托的网页登录连接，actor 是连接已验签的身份，owner 必须匹配。
// 写入是一条语句（状态校验与首写在同一条件里），影响 1 行才广播 decision.updated 并结掉 ask_to_show 的 2 秒回执。
func (a *App) noteInboxSurfaced(actor, id string) {
	if !isViewRef(id) || actor == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, changed, err := a.views.MarkSurfaced(ctx, actor, id)
	if err != nil {
		a.log.Warn("relay: 记录待看记录的首次展示失败", zap.String("view", id), zap.Error(err))
		return
	}
	if !changed {
		return
	}
	a.broadcastView(actor, v)
	a.notifyAcks.mark(id, actor)
}

// ── 打开服务 ────────────────────────────────────────────────────────────────

// viewOpenIn 是一次打开请求。Via 是 viewViaWeb 或 viewViaDelegate。
type viewOpenIn struct {
	Actor   string
	ViewID  string
	IdemKey string
	Via     string
	// DelegateAppID 非空时，待看记录必须是替这个产品提的（委托 enter 的产品归属门）。
	DelegateAppID string
	// RequiredTunnelID 非空时只允许复用 / 刷新这一条已匹配的存活隧道；它已失效就回
	// view.tunnel_gone，不新建隧道（供打开了 openedFor 免检的调用方补走跨电脑授权）。
	RequiredTunnelID string
}

// viewOpenOut 是打开成功的结果。
type viewOpenOut struct {
	View   AgentView
	Rec    *tunnelRecord
	Ticket string
	Reused bool
	// Already：同一个幂等键的重试（或重新进入已经打开过的），状态没有再改。
	Already bool
}

// viewOpenErr 是打开失败：Status 是 HTTP 状态，Code 是规范码（各入口按自己的惯例再映射），Reason 是 view.gone 的原因。
type viewOpenErr struct {
	Status int
	Code   string
	Reason string
}

func (e *viewOpenErr) Error() string { return e.Code }

// viewOpenBy 把打开来源译成审计 Detail 里的 by：网页本人、委托应用、会话里的智能体。
func viewOpenBy(via string) string {
	switch via {
	case viewViaDelegate:
		return "app"
	case viewViaMCP:
		return "agent"
	default:
		return "user"
	}
}

const (
	viewCodeNotFound    = "not_found"
	viewCodeGone        = "view.gone"
	viewCodeBusy        = "view.busy"
	viewCodeStoreDown   = "view.store_unavailable"
	viewCodeForbidden   = "forbidden"
	viewCodeTunnelFail  = "tunnel.create_failed"
	viewCodeUnconfigure = "tunnel.unconfigured"
	viewCodeTunnelGone  = "view.tunnel_gone"
)

// errViewTunnelGone 是 tunnelForView 在要求复用指定隧道而它已失效时回的哨兵错误。
var errViewTunnelGone = errors.New("view.tunnel_gone")

func newAttemptToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// openView 是 的打开服务：解析 → 已结束的处理 → 前置检查 → 占位 CAS（冻结快照）→ 副作用（找或开隧道、签票）→ 落定 CAS。
// 落定成功才把票交给调用方；任何一步失败都不交票，状态仍是 pending，不会谎报 opened。
func (a *App) openView(ctx context.Context, in viewOpenIn) (*viewOpenOut, *viewOpenErr) {
	for round := 0; round < 3; round++ {
		view, ok, err := a.views.Get(ctx, in.Actor, in.ViewID)
		if err != nil {
			a.log.Warn("relay: 读待看记录失败", zap.Error(err))
			return nil, &viewOpenErr{Status: http.StatusServiceUnavailable, Code: viewCodeStoreDown}
		}
		if !ok || (in.DelegateAppID != "" && view.DelegateAppID != in.DelegateAppID) {
			return nil, &viewOpenErr{Status: http.StatusNotFound, Code: viewCodeNotFound}
		}
		if code, _ := a.checkMachineOwner(view.MachineID, in.Actor); code != 0 {
			return nil, &viewOpenErr{Status: http.StatusNotFound, Code: viewCodeNotFound}
		}
		switch view.EffectiveStatus() {
		case decisionWithdrawn, decisionExpired:
			// 410：带原因，不发票。用户仍可在「调试」页手动打开这个端口，那是与待看记录无关的另一条路。
			return nil, &viewOpenErr{Status: http.StatusGone, Code: viewCodeGone, Reason: view.EffectiveStatus()}
		case decisionAnswered:
			return a.reenterView(ctx, in, view)
		}
		if e := a.viewOpenPrecheck(in, view); e != nil {
			return nil, e
		}
		if a.checkDebugPort(ctx, in.Actor, view.MachineID, view.Port) == "ended" {
			return nil, &viewOpenErr{Status: http.StatusGone, Code: viewCodeGone, Reason: "port_closed"}
		}
		attempt := newAttemptToken()
		oc, err := a.views.Occupy(ctx, in.Actor, view.ID, attempt)
		if err != nil {
			return nil, &viewOpenErr{Status: http.StatusServiceUnavailable, Code: viewCodeStoreDown}
		}
		switch oc.State {
		case occupyGone:
			return nil, &viewOpenErr{Status: http.StatusNotFound, Code: viewCodeNotFound}
		case occupyFinal:
			continue // 刚被别处了结：重读，按已结束处理
		case occupyBusy:
			return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeBusy}
		}
		release := func() {
			if err := a.views.ReleaseAttempt(context.WithoutCancel(ctx), view.ID, attempt); err == nil {
				viewChangesSB.Notify(viewChangeKeySB{a, in.Actor, view.ID})
			}
		}
		if !oc.Consistent {
			release() // 合并刚好插在占位与快照之间：按新内容重做
			continue
		}
		snap := oc.View // 本次签票的唯一依据，之后不再读表
		rec, ticket, reused, err := a.tunnelForViewRequired(in.Actor, snap, in.RequiredTunnelID)
		if err != nil {
			a.log.Warn("relay: 按待看记录开隧道失败", zap.String("machine", snap.MachineID), zap.Error(err))
			release()
			if errors.Is(err, errViewTunnelGone) {
				return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeTunnelGone}
			}
			return nil, viewTunnelOpenFailure(err)
		}
		settled, err := a.views.Settle(ctx, snap.ID, attempt, decisionByUser, in.Via, in.IdemKey, rec.ID)
		if err != nil {
			// 结果未知：不交票（票作废、隧道到期自收）。占位留给 30 秒租约自然失效；带同一幂等键重试会命中「已打开」。
			a.log.Warn("relay: 待看记录落定结果未知", zap.String("view", snap.ID), zap.Error(err))
			return nil, &viewOpenErr{Status: http.StatusServiceUnavailable, Code: viewCodeStoreDown}
		}
		if !settled {
			release()
			cur, found, gerr := a.views.Get(ctx, in.Actor, in.ViewID)
			if gerr != nil || !found {
				return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeBusy}
			}
			if cur.Live() && cur.Revision != snap.Revision {
				continue // 占位期间内容被合并改了：按新内容重做，用户拿到的票一定对应落定时的路径
			}
			if cur.Status == decisionAnswered || !cur.Live() {
				continue // 已被了结：重读，按已结束处理
			}
			// 租约超时 / 期限刚到：票作废，让客户端重试（重试会重新占位、重新签票）。
			return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeBusy}
		}
		done, _, _ := a.views.Get(ctx, in.Actor, in.ViewID)
		tunnelDetail := fmt.Sprintf("tunnel=%s ttl=%s", rec.ID, a.cfg.TunnelTTL)
		if reused {
			tunnelDetail = fmt.Sprintf("tunnel=%s reuse until=%s", rec.ID, rec.ExpiresAt.UTC().Format(time.RFC3339))
		}
		detail := fmt.Sprintf("%s ask=%s by=%s", tunnelDetail, snap.ID, viewOpenBy(in.Via))
		if in.Via == viewViaDelegate {
			detail = "source=delegate app=" + in.DelegateAppID + " ask=" + snap.ID + " " + tunnelDetail + " by=" + viewOpenBy(in.Via)
		}
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelOpen, MachineID: snap.MachineID, Actor: in.Actor,
			Target: fmt.Sprintf("port=%d", snap.Port), Result: "ok", Detail: appAuditDetail(ctx, detail),
		})
		a.broadcastView(in.Actor, done)
		return &viewOpenOut{View: done, Rec: rec, Ticket: ticket, Reused: reused}, nil
	}
	return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeBusy}
}

// reenterView 重新进入一条已经打开过的待看记录：走已有隧道换票或重开，不改状态。
// 同一个幂等键的重试标 Already（上一次落定后响应丢了，这次把访问找回来）。
func (a *App) reenterView(ctx context.Context, in viewOpenIn, view AgentView) (*viewOpenOut, *viewOpenErr) {
	if e := a.viewOpenPrecheck(in, view); e != nil {
		return nil, e
	}
	if a.checkDebugPort(ctx, in.Actor, view.MachineID, view.Port) == "ended" {
		return nil, &viewOpenErr{Status: http.StatusGone, Code: viewCodeGone, Reason: "port_closed"}
	}
	if view.OpenedTunnel != "" && (in.RequiredTunnelID == "" || view.OpenedTunnel == in.RequiredTunnelID) {
		if rec, ok := a.tunnelStore.Get(view.OpenedTunnel); ok && rec.Owner == in.Actor && rec.MachineID == view.MachineID && int(rec.Port) == view.Port {
			if ticket, ok := a.tunnelStore.IssueTicket(rec.ID); ok {
				a.auditReenter(ctx, in, view, rec)
				return &viewOpenOut{View: view, Rec: rec, Ticket: ticket, Reused: true, Already: true}, nil
			}
		}
	}
	rec, ticket, _, err := a.tunnelForViewRequired(in.Actor, view, in.RequiredTunnelID)
	if err != nil {
		a.log.Warn("relay: 重新进入待看页面开隧道失败", zap.String("machine", view.MachineID), zap.Error(err))
		if errors.Is(err, errViewTunnelGone) {
			return nil, &viewOpenErr{Status: http.StatusConflict, Code: viewCodeTunnelGone}
		}
		return nil, viewTunnelOpenFailure(err)
	}
	a.auditReenter(ctx, in, view, rec)
	return &viewOpenOut{View: view, Rec: rec, Ticket: ticket, Reused: true, Already: true}, nil
}

func (a *App) auditReenter(ctx context.Context, in viewOpenIn, view AgentView, rec *tunnelRecord) {
	detail := fmt.Sprintf("tunnel=%s reenter ask=%s by=%s", rec.ID, view.ID, viewOpenBy(in.Via))
	if in.Via == viewViaDelegate {
		detail = "source=delegate app=" + in.DelegateAppID + " ask=" + view.ID + " tunnel=" + rec.ID + " reenter by=" + viewOpenBy(in.Via)
	}
	a.audit.Log(AuditEntry{
		Kind: AuditDebugTunnelOpen, MachineID: view.MachineID, Actor: in.Actor,
		Target: fmt.Sprintf("port=%d", view.Port), Result: "ok", Detail: appAuditDetail(ctx, detail),
	})
}

// viewOpenPrecheck 是 第 3 步：无副作用的前置检查（隧道承载、流量额度、端口策略、机器在线、daemon 支持）。
func (a *App) viewOpenPrecheck(in viewOpenIn, view AgentView) *viewOpenErr {
	denied := func(status int, code, detail string) *viewOpenErr {
		if in.Via == viewViaDelegate {
			detail = "delegate:" + strings.TrimPrefix(detail, "open:") + " app=" + in.DelegateAppID + " ask=" + view.ID + " by=" + viewOpenBy(in.Via)
		} else {
			detail = detail + " by=" + viewOpenBy(in.Via)
		}
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: view.MachineID, Actor: in.Actor,
			Target: fmt.Sprintf("port=%d", view.Port), Result: "denied", Detail: detail,
		})
		return &viewOpenErr{Status: status, Code: code}
	}
	if a.tunnelEdge == nil || !a.tunnelEdge.enabled() {
		return &viewOpenErr{Status: http.StatusServiceUnavailable, Code: viewCodeUnconfigure}
	}
	// 流量额度闸与网页开隧道、再领票共用同一道（evaluateDebugTunnelOpen）：隧道搬的字节计费，换一个入口不能成为绕过它的路。
	if allowed, code, _ := a.evaluateGate(ext.GateTunnelOpen, in.Actor, ""); !allowed {
		return denied(http.StatusPaymentRequired, tunnelGateCode(code), "open:"+code)
	}
	if code, allowed := portAllowedForTunnel(view.Port, a.cfg.TunnelBlockedPorts); !allowed {
		return denied(http.StatusForbidden, "tunnel."+code, code)
	}
	if !a.hub.DaemonOnline(view.MachineID) {
		return &viewOpenErr{Status: http.StatusConflict, Code: "machine.offline"}
	}
	if !a.hub.DaemonSupportsDebugTunnel(view.MachineID) {
		// 旧版本诚实告知，不发一个会被静默忽略的帧假装开了。
		return &viewOpenErr{Status: http.StatusConflict, Code: "machine.upgrade_required"}
	}
	return nil
}

func viewTunnelOpenFailure(err error) *viewOpenErr {
	status, code := tunnelOpenFailure(err)
	if status == http.StatusInternalServerError {
		code = viewCodeTunnelFail
	}
	return &viewOpenErr{Status: status, Code: code}
}

// tunnelForView 按冻结快照找到或创建隧道并签一张一次性进入票：这个端口已经开着一条就复用它
// （名称 / 页面换成快照里的、有效期顺延），不为同一个端口再开第二条、各自计时。
func (a *App) tunnelForView(owner string, v AgentView) (*tunnelRecord, string, bool, error) {
	return a.tunnelForViewRequired(owner, v, "")
}

func (a *App) tunnelForViewRequired(owner string, v AgentView, requiredID string) (*tunnelRecord, string, bool, error) {
	if requiredID != "" {
		rec, ok := a.tunnelStore.Get(requiredID)
		if !ok || rec.Owner != owner || rec.MachineID != v.MachineID || int(rec.Port) != v.Port {
			return nil, "", false, errViewTunnelGone
		}
		fresh, ok := a.tunnelStore.Refresh(requiredID, tunnelRefresh{
			Title: v.Title, Agent: v.Agent, Path: v.Path, SetPath: true, Renew: a.cfg.TunnelTTL,
			SetFocus: true, Focus: v.ReviewFocus, FocusKey: v.ID,
		})
		if !ok {
			return nil, "", false, errViewTunnelGone
		}
		ticket, ticketOK := a.tunnelStore.IssueTicket(requiredID)
		if !ticketOK {
			return nil, "", false, errViewTunnelGone
		}
		a.announceAppEvent(owner, "debug", fresh.ID)
		return fresh, ticket, true, nil
	}
	if existing, found := a.tunnelStore.FindLive(owner, v.MachineID, uint16(v.Port)); found {
		fresh, ok := a.tunnelStore.Refresh(existing.ID, tunnelRefresh{
			Title: v.Title, Agent: v.Agent, Path: v.Path, SetPath: true, Renew: a.cfg.TunnelTTL,
			SetFocus: true, Focus: v.ReviewFocus, FocusKey: v.ID,
		})
		ticket, ticketOK := a.tunnelStore.IssueTicket(existing.ID)
		if ok && ticketOK {
			a.announceAppEvent(owner, "debug", fresh.ID)
			return fresh, ticket, true, nil
		}
		// 恰好在这一刻到期了：照常开一条新的。
	}
	rec, ticket, err := a.tunnelStore.Create(owner, v.MachineID, uint16(v.Port), tunnelMeta{
		Title: v.Title, Path: v.Path, Agent: v.Agent, Focus: v.ReviewFocus, FocusKey: v.ID,
	}, a.cfg.TunnelTTL)
	if err != nil {
		return nil, "", false, err
	}
	a.announceAppEvent(owner, "debug", rec.ID)
	a.tunnelStreams.Register(rec.ID, v.MachineID, rec.Port)
	return rec, ticket, false, nil
}

// ── 不用看了 ────────────────────────────────────────────────────────────────

// skipView 用户本人「不用看了」。调用方须已确认是用户本人的非委托身份。
func (a *App) skipView(ctx context.Context, actor, id string) (ViewOpResult, error) {
	return a.skipViewAs(ctx, actor, id, viewViaWeb, "user")
}

func (a *App) skipViewAs(ctx context.Context, actor, id, via, by string) (ViewOpResult, error) {
	res, err := a.views.Skip(ctx, actor, id, via)
	if err != nil {
		return res, err
	}
	if res.Kind == viewOpSkipped {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelAsk, MachineID: res.View.MachineID, Actor: actor,
			Target: fmt.Sprintf("port=%d", res.View.Port), Result: "ok",
			Detail: appAuditDetail(ctx, fmt.Sprintf("skipped view=%s by=%s", id, by)),
		})
		a.broadcastView(actor, res.View)
	}
	return res, nil
}

// ── 到期扫描 ────────────────────────────────────────────────────────────────

// viewSweepBudget 是单轮扫描的时间上限；积压量记指标 kite_view_due_backlog。
const viewSweepBudget = 5 * time.Second

// sweepDueViews 把到期仍 pending 的待看记录落成 expired（跳过正被占位的行，留给下一轮）：循环取 200 条，
// 直到不足 200 条或单轮超过预算；每条先 CAS 再广播 decision.updated。
func (a *App) sweepDueViews(ctx context.Context) {
	if a.viewReviews != nil {
		defer a.viewReviews.purgeDue(ctx)
	}
	deadline := time.Now().Add(viewSweepBudget)
	for {
		expired, backlog, err := a.views.ExpireDue(ctx, 200)
		if err != nil {
			a.log.Warn("relay: 扫描到期待看记录失败", zap.Error(err))
			return
		}
		for _, v := range expired {
			if a.viewReviews != nil {
				_ = a.viewReviews.close(ctx, v)
			}
			a.broadcastView(v.Owner, v)
		}
		if a.metrics != nil && a.metrics.viewDueBacklog != nil {
			a.metrics.viewDueBacklog.Set(float64(backlog))
		}
		if len(expired) < 200 || time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
	}
}

// ── 权限 ────────────────────────────────────────────────────────────────────

// delegatedHasScope 报告本请求若是委托短票，是否带有 want；非委托（用户本人的网页登录）恒为 true。
func delegatedHasScope(isDelegated bool, scopes []string, want string) bool {
	return !isDelegated || hasScope(scopes, want)
}

func isViewRef(id string) bool { return strings.HasPrefix(id, viewIDPrefix) }
