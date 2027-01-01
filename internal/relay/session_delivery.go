package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 正文重放窗口比 daemon 墓碑压缩的年龄短：窗口内同一个送达编号带不同正文才算冲突。
const sessionDeliveryReplayWindow = sessiontools.DeliveryReplayWindow

// initialDSHReadyTimeout bounds the time an initial ACP message waits for
// the receiving process to become ready for the relay's generation handshake.
const initialDSHReadyTimeout = 30 * time.Second

// A pairing window must fit strictly inside the total delivery deadline.
const _ = uint64(sessionDeliveryReplayWindow - wire.DeliverPairTimeout - time.Nanosecond)

func sessionMessageValid(text string) bool {
	if strings.TrimSpace(text) == "" || len(text) > 64<<10 || !utf8.ValidString(text) {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}
func (a *App) deliverySession(actor, sid string, write bool) (Session, string) {
	s, ok := a.sessions.Get(sid)
	if !ok {
		return s, "not_found"
	}
	visible, ownerErr := a.machineVisibleToChecked(actor, s.MachineID)
	if ownerErr != nil || !visible || !a.sessionAccessibleTo(actor, sid) {
		return s, "not_found"
	}
	if write {
		held := a.startHeld(s)
		// ACP handles delivery in the daemon without a terminal.
		if (!acceptsDelivery(s) && !held) || wire.IsTerminalKind(s.Kind) {
			return s, "unsupported_session"
		}
		if !s.Running && !a.permissionHeld(sid) {
			return s, "session_unavailable"
		}
		if _, code := a.guardTermInput(actor, sid); code != "" {
			return s, code
		}
	}
	return s, ""
}

// deliveryOpts 是一次发送除正文之外的附带信息：发起方（提示只给发起页面）与随消息一起送的附件。
type deliveryOpts struct {
	WhenBusy   string
	OnQuestion string
	Initial    bool
	// AnswerShown 仅用于提问答复，不参与交给智能体的正文。
	AnswerShown string
	Origin      *wire.DeliveryOrigin
	Attachments []wire.DeliverAttachment
	// Replaces：这次发送重发的是哪条没送到的记录（送达编号）；创建时同一事务里把那条标成已被替换。
	Replaces string
	// ExpandMentions：正文里的 {{kite:machine:编号|名字}} 占位要在这里展开成名字（session_mention.go）。
	// 只有网页对话输入框、暂存送出、MCP send_session_message 置位；其余来源（send_session_input、恢复、决策回执）
	// 的正文一个字节都不碰。
	ExpandMentions bool
	// AcceptedAt：首次受理的时刻（暂存那一刻）。非零时送达记录的创建时间取它，一小时的截止从它起算。
	AcceptedAt time.Time
	// Exclusive：同一会话里同编号只要已有一行（不论谁发的）就返回 answer_taken——对提问的答复用，一个提问同一次尝试只有一个入口抢得到。
	Exclusive bool
}

// originFor 在调用方没有给出发起方时按来源推：MCP 是发起它的会话，其余（决策回执、成员动静摘要、续接）是系统。
func originFor(ctx context.Context, source string, given *wire.DeliveryOrigin) *wire.DeliveryOrigin {
	if given != nil {
		return given
	}
	if source == "mcp" {
		if bySession, _ := dispatcherFromContext(ctx); bySession != "" {
			return &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: bySession}
		}
		return &wire.DeliveryOrigin{Kind: wire.OriginSession}
	}
	return &wire.DeliveryOrigin{Kind: wire.OriginSystem}
}

// attachmentsOK 校验随消息来的附件：个数与单个大小用 wire 里同一处常量（I31），路径必须落在上传链路的落盘目录里，
// 不能拿一个任意路径让智能体去读。
func attachmentsOK(atts []wire.DeliverAttachment) bool {
	if len(atts) > wire.MaxDeliverAttachment {
		return false
	}
	for _, a := range atts {
		if a.Path == "" || len(a.Path) > 4096 || strings.ContainsAny(a.Path, "\x00\r\n\x1b") || a.Size < 0 || a.Size > wire.MaxAttachmentBytes {
			return false
		}
		if !strings.Contains(strings.ReplaceAll(a.Path, "\\", "/"), "/.kite-uploads/") {
			return false
		}
	}
	return true
}

func (a *App) queueSessionDelivery(ctx context.Context, actor, sid, id, text, source string, draftRev *uint64, opts deliveryOpts, auditDetails ...string) (sessionDelivery, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	textOK := sessionMessageValid(text) || text == "" && len(opts.Attachments) > 0
	if opts.WhenBusy == "" {
		opts.WhenBusy = "queue"
	}
	if (opts.WhenBusy != "queue" && opts.WhenBusy != "interject") || (opts.OnQuestion != "" && opts.OnQuestion != "wait" && opts.OnQuestion != "dismiss") || id == "" || utf8.RuneCountInString(id) > 160 || strings.ContainsAny(id, "\x00\r\n") || !textOK || !attachmentsOK(opts.Attachments) ||
		utf8.RuneCountInString(opts.Replaces) > 160 || strings.ContainsAny(opts.Replaces, "\x00\r\n") {
		return sessionDelivery{}, errors.New("invalid_input")
	}
	// 对提问的答复，编号必须是 reply:<waitId>:<n>：同一个 waitId 的第 n 次尝试靠它在主键上去重。
	if source == wire.DeliverSourceAskReply {
		if _, _, err := wire.ParseReplyDeliveryID(id); err != nil {
			return sessionDelivery{}, errors.New("invalid_input")
		}
	}
	// 展开占位：智能体收到的是名字，不是占位也不是编号；用户输入的原文（含占位）另存 MentionText，给气泡画高亮用。
	mentionText := ""
	if opts.ExpandMentions && wire.HasMentionToken(text) {
		if a.checkMentionTokens(actor, text) != nil {
			return sessionDelivery{}, errors.New("invalid_input")
		}
		mentionText, text = text, expandMentionTokens(text)
		if !sessionMessageValid(text) {
			return sessionDelivery{}, errors.New("invalid_input")
		}
	}
	s, code := a.deliverySession(actor, sid, true)
	if code != "" {
		return sessionDelivery{}, errors.New(code)
	}
	if err := a.validateReadinessAttachments(ctx, s, opts.Attachments); err != nil {
		return sessionDelivery{}, err
	}
	if a.hub.DaemonOnline(s.MachineID) && !a.hub.DaemonSupportsTermDeliver(s.MachineID) {
		return sessionDelivery{}, errors.New("delivery_unsupported")
	}
	recipient, found, err := lookupMachineOwner(a.authn, s.MachineID)
	if err != nil || !found || recipient == "" {
		return sessionDelivery{}, errDeliveryUnavailable
	}
	d, err := a.createPhaseDelivery(ctx, s.MachineID, sessionDelivery{Owner: actor, Recipient: recipient, SessionID: sid, DeliveryID: id, Text: text, Source: source, DraftRev: draftRev, Origin: originFor(ctx, source, opts.Origin), Attachments: opts.Attachments, OnQuestion: opts.OnQuestion, WhenBusy: opts.WhenBusy, Initial: opts.Initial, Replaces: opts.Replaces, MentionText: mentionText, AnswerShown: opts.AnswerShown, AcceptedAt: opts.AcceptedAt, exclusive: opts.Exclusive})
	if err != nil {
		return d, err
	}
	if deliveryPending(d) {
		result, err := a.dispatchSessionDelivery(ctx, d, s)
		if err == nil {
			a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: actor, MachineID: s.MachineID, SessionID: s.ID, Result: result.Outcome, Detail: "source=" + source + sessionToolCredentialSuffix(ctx) + " delivery=" + id + strings.Join(auditDetails, " ")})
		}
		return result, err
	}
	return d, nil
}

// 所有来源（网页、MCP、主持、决策回执、成员动静摘要）走同一条终端事务：写进智能体输入框的就是原文。
// 不再有「存成事件 + 往终端敲一句提醒」的第二条路。
func (a *App) dispatchSessionDelivery(ctx context.Context, d sessionDelivery, s Session) (sessionDelivery, error) {
	owner, found, err := lookupMachineOwner(a.authn, s.MachineID)
	if err != nil || !found || owner != d.Recipient {
		return d, errDeliveryUnavailable
	}
	a.sendSessionDelivery(ctx, d)
	return d, nil
}

// Public IDs and private draft ownership stay scoped to the authenticated sender.
// Daemon ledgers use one session-wide namespace, so every wire ID includes that sender.
func daemonDeliveryID(d sessionDelivery) string {
	return "delivery:" + sessionCommandID(d.Owner, d.SessionID+"\x00"+d.DeliveryID)
}

// logDelivery 记送达的一步：只记编号与结果，不含正文。此前 session.prompt 审计之后，下发、回执、重发、终态都不出声（C21 R3）。
func (a *App) logDelivery(step string, d sessionDelivery, fields ...zap.Field) {
	if a.log == nil {
		return
	}
	a.log.Info("session.delivery "+step, append([]zap.Field{
		zap.String("session", d.SessionID), zap.String("delivery", d.DeliveryID), zap.Uint("attempts", d.Attempts),
	}, fields...)...)
}
func (a *App) broadcastDeliveryResult(d sessionDelivery, res wire.TermDelivered) {
	res.ReturnedToStaged = d.Via == wire.DeliverViaACPJoinRejected
	res.Via = "" // delivery route belongs to audit, not the public receipt
	res.Reason = publicDeliveryReason(res.Reason)
	res.Sender, res.DeliveryID, res.Origin = d.Owner, d.DeliveryID, d.Origin
	res.FromName, res.FromRole = a.deliverySender(d)
	// receipt 与 MCP 回执同一个名字（receiptOf），网页只认它显示「排队中」等状态；按这次的结果算，不依赖调用方先改好 d。
	view := d
	view.Outcome, view.Reason = res.Outcome, res.Reason
	if res.Outcome == wire.DeliverFailed {
		view.State = "failed"
	}
	res.Receipt = receiptOf(view)
	a.logDelivery("回执广播", d, zap.String("outcome", res.Outcome), zap.String("reason", res.Reason), zap.String("receipt", res.Receipt))
	if f, err := wire.NewFrame(wire.TypeTermDelivered, res); err == nil {
		a.hub.BroadcastFiltered(f, func(actor string) bool {
			return actor == d.Owner || actor == d.Recipient && a.sessionAccessibleTo(actor, d.SessionID)
		})
	}
	updated := d
	updated.Outcome, updated.Reason = res.Outcome, res.Reason
	a.pushQuestionReply(updated) // all carriers share durable settlement
	if strings.HasPrefix(d.DeliveryID, "group:") {
		a.groupOnDeliveryResult(d.SessionID, d.DeliveryID)
	}
}

// Call with the session delivery lane held. A signed write may already have
// started; only daemon's ledger/serializer can acknowledge its cancellation.
func (a *App) cancelUnwrittenSessionDelivery(ctx context.Context, d sessionDelivery, s Session) {
	if !deliveryPending(d) {
		return
	}
	oldReceipt, oldReason, oldAttempt := receiptOf(d), d.Reason, d.Attempt
	d.Reason = "permission_revoked"
	if d.Generation == "" {
		d.State, d.Outcome = "failed", "failed"
	}
	changed := oldReceipt != receiptOf(d) || oldReason != d.Reason || oldAttempt != d.Attempt
	if changed {
		d.Revision++
	}
	if a.deliveries.update(ctx, d) != nil {
		return
	}
	if d.Attempts > 0 {
		if f, err := wire.NewFrame(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: s.ID, DeliveryID: daemonDeliveryID(d)}); err == nil {
			a.hub.SendToDaemon(s.MachineID, f)
		}
	}
	if d.State == "failed" {
		a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: s.ID, Outcome: "failed", Reason: d.Reason})
	}
	if changed {
		a.emitDeliveryEvent(d)
	}
}
func (a *App) revokeSessionDeliveries(ctx context.Context, s Session, actor string) {
	unlock, err := a.deliveryLanes.LockCtx(ctx, s.ID)
	if err != nil {
		return
	}
	defer unlock()
	rows, err := a.deliveries.list(ctx, actor, s.ID, true)
	if err != nil {
		return
	}
	for _, d := range rows {
		a.cancelUnwrittenSessionDelivery(ctx, d, s)
	}
}

// Identify authenticated conversation-origin messages inside the same action.
func (a *App) actionInternalDelivery(d sessionDelivery) bool {
	if d.Source != "mcp" || d.Origin == nil || d.Origin.Kind != wire.OriginSession || d.Origin.SessionID == "" {
		return false
	}
	sender, ok := a.sessions.Get(d.Origin.SessionID)
	target, found := a.sessions.Get(d.SessionID)
	return ok && found && sender.TaskID != "" && sender.TaskID == target.TaskID
}

// Explicit modes override defaults. Only a host or coordinator sending down
// its own action hierarchy interjects by default; account-level callers retain
// their existing interject default.
func (a *App) defaultWhenBusy(ctx context.Context, senderSessionID string, target Session) string {
	if senderSessionID == "" {
		return "interject"
	}
	sender, ok := a.sessions.Get(senderSessionID)
	if !ok || sender.TaskID == "" || target.TaskID != sender.TaskID {
		return "queue"
	}
	if sender.TaskRole == taskRoleMain && target.TaskRole == taskRoleMember {
		return "interject"
	}
	if a.dossier != nil && sender.TaskLane != "" && target.TaskLane != "" {
		task, found := a.taskOf(sender.TaskID)
		if !found {
			return "queue"
		}
		lane, found, err := a.dossier.GetLane(ctx, task.Owner, sender.TaskID, sender.TaskLane)
		if err != nil {
			a.log.Warn("sender relation lookup failed", zap.Error(err))
			return "queue"
		}
		if found && lane.Role == "coordinator" && lane.SessionID == sender.ID {
			member, found, err := a.dossier.GetLane(ctx, task.Owner, target.TaskID, target.TaskLane)
			if err != nil {
				a.log.Warn("target relation lookup failed", zap.Error(err))
			} else if found && member.Coordinator == sender.TaskLane {
				return "interject"
			}
		}
	}
	return "queue"
}

// nativeQueueDelivery：忙时这一条是不是送进智能体自己的排队（排队条「立即发送」、网页插话、行动内部消息）。
// 普通发送（whenBusy=queue / 空）忙时一律留在对话排队条，轮末自动发出——锁定口径，各家相同。
//
// codex 例外（U3 裁定，2026-11-10）：MCP 的 whenBusy=queue 进 codex 自己的排队（thread/queue/add），
// 这一轮结束后由 codex 单独发出，不进对话排队条。codex 自己的排队要等这一轮结束才开下一轮，
// 所以要并进当前这一轮的（MCP 插话，含行动内部的插话）不进它的排队，按 Join 发出，由 daemon 用
// turn/steer 送进当前一轮（与从前在终端里忙时回车一致）。
// shellDelivery 判定这条是不是用户本人在对话里运行的一条命令（正文 `!命令`）。只认来源 web（网页、手机应用，即用户本人）；
// 来源是 MCP 等的 `!` 开头正文，没有任何参数能让它被当成命令，一律按普通消息送。
func (a *App) shellDelivery(d sessionDelivery, s Session) bool {
	_, ok := wire.ShellCommandText(d.Text)
	return ok && d.Source == "web" && wire.ShellVendor(s.Vendor) && a.hub.DaemonSupportsTermDeliverShell(s.MachineID)
}

func (a *App) nativeQueueDelivery(d sessionDelivery, vendor string) bool {
	if wire.VendorOf(vendor) == "codex" {
		if d.Initial || d.Source == deliverySourceAutoContinue {
			return false
		}
		return d.WhenBusy == "queue" || d.WhenBusy == "interject" && d.Source != "mcp"
	}
	return a.actionInternalDelivery(d) || d.WhenBusy == "interject"
}

func (a *App) nativeQueuedUntil(s Session) string {
	if a.sessionSendNowMode(s) == wire.SendNowTerminalQueue || a.sessionSendNowInTurn(s) {
		return "tool"
	}
	return "turn_end"
}

// hookWaiting：已交给智能体的钩子收件箱，等下一次工具调用结束或这一轮结束时读到（原因 waiting_tool）。
func hookWaiting(d sessionDelivery) bool {
	return d.State == "inflight" && d.Outcome == wire.DeliverWaiting && d.Reason == wire.WaitTool
}

// hookHeld：还在钩子手里、并入当前这一轮（记录里还带着借来的代际）。
func hookHeld(d sessionDelivery) bool {
	return hookWaiting(d) && d.Generation != ""
}

// staleBorrowedGeneration：行上的代际是借来并入别的那一轮的（不是这条自己开的轮），而那一轮已经不是当前在跑的轮。
// 钩子待取的行与 ACP 会话的行由各自的回执分支管代际，这里不动。
func (a *App) staleBorrowedGeneration(d sessionDelivery, s Session) bool {
	if d.Generation == "" || isACPSession(s) || hookWaiting(d) {
		return false
	}
	if s.Phase == wire.PhaseTurnRunning && s.PhaseGeneration == d.Generation {
		return false
	}
	// 查不到开轮记录时分不清来源，照旧不动。
	opened, ok := a.sessions.TurnStartedBy(s.ID, d.Generation)
	return ok && opened != daemonDeliveryID(d)
}

func acpWaitForTurn(d sessionDelivery, s Session) bool {
	return isACPSession(s) && d.Generation == "" && d.Outcome == wire.DeliverWaiting &&
		(d.Reason == wire.WaitTurn || d.Reason == wire.WaitTurnNoInterject) &&
		turnStartBlockedReason(s, false) == turnStartBlockedRunning
}

func carrierHeld(d sessionDelivery, s Session) bool {
	return isACPSession(s) && d.State == "inflight" && d.Generation != "" &&
		d.Outcome == wire.DeliverWaiting && d.Reason == wire.WaitAnswer
}

func deliveredFact(s Session, res wire.TermDelivered) bool {
	return res.Outcome == wire.DeliverDelivered && !isACPSession(s)
}

// receiptGenerationMatches 校验写入和 ACP 送达回执的代际。其他送达回执由 deliveredFact 处理，没确认回执不看代际。
// 旧 daemon 复用账本条目时回执代际为空：记录代际那一轮正是这条开的，也算对得上（I5）。
func (a *App) receiptGenerationMatches(s Session, d sessionDelivery, res wire.TermDelivered) bool {
	if d.Generation == "" {
		return false
	}
	if res.Generation == d.Generation {
		return true
	}
	if res.Generation != "" {
		return false
	}
	opened, ok := a.sessions.TurnStartedBy(s.ID, d.Generation)
	return ok && opened == daemonDeliveryID(d)
}

func (a *App) sendSessionDelivery(ctx context.Context, d sessionDelivery) {
	if d.Source == deliverySourceAutoContinue {
		return
	}
	release, admitted := a.reservePhaseDeliveryDispatch(d.SessionID)
	if !admitted {
		return
	}
	defer release()
	unlock, err := a.deliveryLanes.LockCtx(ctx, d.SessionID)
	if err != nil {
		return
	}
	defer unlock()
	rows, err := a.deliveries.list(ctx, "", d.SessionID, true)
	if err != nil {
		return
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			if rows[i].DeliveryID == rows[j].DeliveryID {
				return rows[i].Owner < rows[j].Owner
			}
			return rows[i].DeliveryID < rows[j].DeliveryID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	if len(rows) == 0 {
		return
	}
	session, hasSession := a.sessions.Get(d.SessionID)
	if hasSession && a.startHeld(session) {
		for i := range rows {
			a.holdDeliveryForTurn(ctx, &rows[i], session, wire.WaitStart)
		}
		return
	}
	internal := a.actionInternalDelivery(d) && d.WhenBusy == "interject"
	chosen := 0
	selfHeld := false
	held := func(d sessionDelivery) bool { return hookHeld(d) || hasSession && carrierHeld(d, session) }
	for i := range rows {
		if rows[i].DeliveryID == d.DeliveryID && rows[i].Owner == d.Owner && held(rows[i]) {
			// 重投的这条本身还在钩子手里：就是它自己，不重新选，也不改写成「等前一条」。
			chosen, selfHeld = i, true
			break
		}
	}
	for i := range rows {
		if selfHeld {
			break
		}
		if held(rows[i]) {
			continue // 已经在钩子手里的行不占位：后面的立即发送照常交给钩子（I7）
		}
		if i > 0 && rows[i-1].Generation != "" && !held(rows[i-1]) {
			break
		}
		if rows[0].Reason != wire.WaitStart && rows[i].WhenBusy == "interject" {
			chosen = i
			break
		}
	}

	if internal {
		// Preserve first-write FIFO, but neither an unconfirmed write nor a staged
		// user message may hold up another action-internal communication.
		for i, row := range rows {
			if row.DeliveryID == d.DeliveryID && row.Owner == d.Owner {
				chosen = i
				break
			}
			if a.actionInternalDelivery(row) && row.Attempts == 0 {
				return
			}
		}
	}

	if rows[chosen].DeliveryID != d.DeliveryID || rows[chosen].Owner != d.Owner {
		// 排在一条正在等的消息后面（比如它停在「等你先回答」）：如实说在等前一条，不在「正在送达」上空转（C6）。
		// 前一条还在握手（没有原因）时照旧静默，它很快就有结果。
		if head := rows[chosen]; !internal && head.Outcome == wire.DeliverWaiting && head.Reason != "" {
			for i := range rows {
				if rows[i].DeliveryID == d.DeliveryID && rows[i].Owner == d.Owner {
					a.markWaitingBehind(ctx, &rows[i], wire.WaitPrevious, head.DeliveryID)
					break
				}
			}
		}
		return
	}
	d = rows[chosen]
	if len(d.StagedAttachmentIDs) != 0 && !d.StagedAttachmentsResolved {
		return
	}
	if expired, err := a.expireSessionDelivery(ctx, &d); err != nil || expired {
		return
	}
	if d.Reason == "withdraw_requested" || d.Reason == "interrupt_requested" {
		if session, ok := a.sessions.Get(d.SessionID); ok {
			a.sendDeliveryCancel(session, d)
		}
		return
	}
	written, err := a.deliveries.writtenDeliveries(ctx, d.SessionID)
	if err != nil {
		return
	}
	// 会话此刻是不是还在这一轮里：前一条已 written 但还没配对成 delivered 时（DSH 要等整轮回复才 delivered），
	// 后面这条等的其实是「这一轮结束」，不是「前一条送达」。原因要如实往前推进。
	current, hasCurrent := a.sessions.Get(d.SessionID)
	if waitReason, blockedBy := deliveryWaitWritten(written, current, hasCurrent, internal, d); waitReason != "" {
		a.markWaitingBehind(ctx, &d, waitReason, blockedBy)
		return
	}
	if d.Reason == wire.WaitPrevious {
		d.BlockedBy = ""
	}
	s, code := a.deliverySession(d.Owner, d.SessionID, true)
	if code == "" && d.Initial && isACPSession(s) && d.Generation == "" {
		a.expireInitialDSHReady(ctx, &d)
		if !deliveryPending(d) {
			return
		}
	}
	owner, owned, ownerErr := lookupMachineOwner(a.authn, s.MachineID)
	if code != "" || ownerErr != nil || !owned || owner != d.Recipient || d.Reason == "permission_revoked" {
		a.cancelUnwrittenSessionDelivery(ctx, d, s)
		return
	}
	if !a.hub.DaemonSupportsTermDeliver(s.MachineID) || acpWaitForTurn(d, s) {
		return
	}
	if internal && !isACPSession(s) && !a.hub.DaemonSupportsTermDeliverNativeQueue(s.MachineID) {
		a.holdDeliveryForTurn(ctx, &d, s, "native_queue_daemon_update_required")
		return
	}
	if a.staleBorrowedGeneration(d, s) {
		// 借来的那一轮已经结束（并入被退回的回执丢了，没走到回执分支清代际）：先清掉旧代际落库，
		// 再按不带代际的握手发出，不能拿旧代际写进下一轮。
		d.Generation = ""
		if a.deliveries.update(ctx, d) != nil {
			return
		}
	}
	if internal && !isACPSession(s) && s.Phase == wire.PhaseTurnRunning && s.PhaseGeneration != "" && !hookWaiting(d) {
		d.Generation = s.PhaseGeneration
	}
	deadline := a.deliveryDeadline(d, s)
	if deadline != nil && *deadline <= 0 {
		return // 剩余不到 1ms：不发，重试循环下一轮按过期结案
	}
	// 斜杠命令：不签发轮次标记、不开轮，daemon 写入后按回显确认即算送到。
	kind := ""
	if wire.VerifiedSlashCommand(s.Vendor, d.Text) && a.hub.DaemonSupportsTermDeliverCommand(s.MachineID) {
		kind = wire.DeliverKindCommand
		d.Generation = "" // 命令不开轮：清掉可能残留的轮次标记
	}
	// 用户命令（`!命令`）：照常开轮、保留轮次标记，只是 daemon 要按家写进输入框；不并入忙着的这一轮（排在这一轮之后）。
	shell := a.shellDelivery(d, s)
	if shell {
		kind = wire.DeliverKindShell
	}
	d.State = "inflight"
	d.Attempts++
	if a.deliveries.update(ctx, d) != nil {
		return
	}
	f, err := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: d.SessionID, DeliveryID: daemonDeliveryID(d), Text: d.Text, Source: d.Source, QueuePolicy: "wait", Generation: d.Generation, Join: (internal || d.WhenBusy == "interject") && s.Phase == wire.PhaseTurnRunning && d.Generation != "", NativeQueue: !shell && a.nativeQueueDelivery(d, s.Vendor) && a.hub.DaemonSupportsTermDeliverNativeQueue(s.MachineID), Kind: kind, Attachments: d.Attachments, OnQuestion: d.OnQuestion, WhenBusy: d.WhenBusy, Initial: d.Initial, DeadlineInMs: deadline})
	if err != nil {
		return
	}
	f.MachineID = s.MachineID
	sent := a.hub.SendToDaemon(s.MachineID, f)
	a.logDelivery("下发", d, zap.String("machine", s.MachineID), zap.Bool("sent", sent), zap.String("daemonDelivery", daemonDeliveryID(d)))
	if sent {
		a.traffic.AddUp(s.ID, s.MachineID, len(d.Text))
	}
}

// markWaitingBehind 把这条记成「在等」并广播原因（等这一轮结束 / 等前一条）。原因没变就什么都不做。
func (a *App) markWaitingBehind(ctx context.Context, d *sessionDelivery, reason, blockedBy string) {
	if d.Outcome == wire.DeliverWaiting && d.Reason == reason && d.BlockedBy == blockedBy {
		return
	}
	changed := d.Outcome != wire.DeliverWaiting || d.Reason != reason
	if changed {
		now := a.deliveries.timeNow().UTC()
		d.WaitingSince = &now
		d.Revision++
	}
	d.State, d.Outcome, d.Reason, d.BlockedBy = "inflight", wire.DeliverWaiting, reason, blockedBy
	if a.deliveries.update(ctx, *d) != nil {
		return
	}
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
	if changed {
		a.emitDeliveryEvent(*d)
	}
	a.deliveryWake(*d)
}

// deliveryWaitWritten 回答 d 此刻是否还要等某条「已写入、未送达」的前一条；原因为空就是不用等。只读。
func deliveryWaitWritten(written []sessionDelivery, current Session, hasCurrent, internal bool, d sessionDelivery) (reason, blockedBy string) {
	for _, previous := range written {
		if internal {
			continue
		}
		if previous.CreatedAt.After(d.CreatedAt) || (previous.CreatedAt.Equal(d.CreatedAt) && previous.DeliveryID >= d.DeliveryID) {
			continue
		}
		if d.WhenBusy == "interject" && (previous.WhenBusy != "interject" || wire.IsNativeQueuedReason(previous.Reason) || hasCurrent && isACPSession(current)) {
			continue
		}
		waitReason, blockedBy := deliveryWaitBehind(current, hasCurrent, d, previous)
		if waitReason == "" {
			continue
		}
		return waitReason, blockedBy
	}
	return "", ""
}

// deliveryWaitBehind 决定「前一条已 written」时后面这条应该报什么等待原因：
// 前一条正好是开启当前这一轮的那条消息时，等的其实是这一轮结束（DSH 要等整轮回复才 delivered，
// A5 现场就是这种被误报成 waiting_previous 的情形）；否则照旧等前一条。
func deliveryWaitBehind(current Session, hasCurrent bool, d, previous sessionDelivery) (reason, blockedBy string) {
	if hasCurrent && current.Phase == wire.PhaseTurnRunning && previous.Generation != "" && previous.Generation == current.PhaseGeneration {
		if d.WhenBusy == "interject" {
			if previous.WhenBusy == "interject" {
				return "", ""
			}
			return wire.WaitTurnNoInterject, ""
		}
		return wire.WaitTurn, ""
	}
	return wire.WaitPrevious, previous.DeliveryID
}

// failInterruptedJoins：这一轮被停下了，已经带着当前代际写出去的「并入」项不可能再被读到，
// 落 failed/session_interrupted（原文保留可重发）；还在等这一轮结束的项不动，轮结束后照常发。
func (a *App) failInterruptedJoins(sessionID string) {
	if a.deliveries == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sessionID)
	if err != nil {
		return
	}
	defer unlock()
	session, found := a.sessions.Get(sessionID)
	if !found || session.PhaseGeneration == "" || isACPSession(session) {
		return
	}
	rows, err := a.deliveries.list(ctx, "", sessionID, false)
	if err != nil {
		return
	}
	for _, d := range rows {
		if d.Generation != session.PhaseGeneration || d.WhenBusy != "interject" || d.Attempts == 0 {
			continue
		}
		if hookHeld(d) {
			// 还在钩子手里的立即发送：这一轮停下后重新握手再写，不是没送到（I6）。只清掉借来的代际。
			d.Generation = ""
			_ = a.deliveries.update(ctx, d)
			continue
		}
		if d.State == "done" && d.Outcome == wire.DeliverWritten && wire.IsNativeQueuedReason(d.Reason) {
			continue
		}
		if d.State == "done" && d.Outcome == wire.DeliverWritten {
			d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, wire.DeliverReasonSessionInterrupted
			d.Revision++
			changed, err := a.deliveries.finishWrittenFailure(ctx, d)
			if err != nil || !changed {
				continue
			}
			a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: sessionID, Outcome: d.Outcome, Reason: d.Reason})
			a.emitDeliveryEvent(d)
			a.deliveryWake(d)
		} else if deliveryPending(d) {
			d.Reason = "interrupt_requested"
			d.Revision++
			if a.deliveries.update(ctx, d) != nil {
				continue
			}
			a.sendDeliveryCancel(session, d)
		}
	}
}

// wakeSessionDeliveries：一轮的 turn.done 落定、会话回到可以开新一轮的阶段后，把这个会话上还没握手成功的送达
// 重发给 daemon，让它重新问一次就绪。
//
// 为什么要有：daemon 看到输入框空了就问「可以写了吗」（Ready），而上一轮的 turn.done 可能稍晚才到 relay；
// Ready 到达时会话还在 turn_running，relay 起不了带代际的新一轮，这次握手只能搁置（见 applyDeliveryResult）。
// 没有这一步，这条送达就停在 inflight，要等重发扫描（退避最长 10 秒）才会再问——旧行为里 Ready 先到也能很快送出。
// 重发是幂等的（daemon 按送达编号合并，未带代际时会重新问就绪），与重发扫描走同一个入口。
func (a *App) wakeSessionDeliveries(sessionID string) {
	if a.deliveries == nil {
		return
	}
	s, ok := a.sessions.Get(sessionID)
	if !ok || !phaseCanStartTurn(s) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := a.deliveries.list(ctx, "", sessionID, true)
	if err != nil {
		return
	}
	for _, d := range rows {
		if d.Generation == "" && d.State == "inflight" && deliveryPending(d) {
			a.sendSessionDelivery(ctx, d)
			return
		}
	}
}

// wakeAfterDeliveryConfirmed：前一条确认送到（已写入 / 已送达）并落库后，立即发排着的下一句，不等扫描。
// 下一句可能还没下发过（pending），所以不能用只认 inflight 的 wakeSessionDeliveries。发哪条仍由 sendSessionDelivery 定；
// 它只会记成「在等」的情形这里一律不调用，叫醒不让任何等待原因提前出现。调用方不得持送达锁。
func (a *App) wakeAfterDeliveryConfirmed(sessionID string) {
	s, ok := a.sessions.Get(sessionID)
	if !ok || !phaseCanStartTurn(s) || a.startHeld(s) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := a.deliveries.list(ctx, "", sessionID, true)
	if err != nil {
		return
	}
	written, err := a.deliveries.writtenDeliveries(ctx, sessionID)
	if err != nil {
		return
	}
	for i, d := range rows {
		// 只发还没下发过、没有别的等待原因的行；能排到队首的只有最早一条和立即发送。
		// 下发过的不再补：「已写入」「已送达」紧挨着到时不会连发两帧。
		if d.Attempts != 0 || d.Generation != "" || d.Reason != "" && d.Reason != wire.WaitPrevious || i > 0 && d.WhenBusy != "interject" {
			continue
		}
		// 另一条可能的队首自己在等：sendSessionDelivery 会把 d 记成「等前一条」，留给扫描。
		headWaiting := false
		for j, other := range rows {
			if j != i && (j == 0 || other.WhenBusy == "interject") && other.Outcome == wire.DeliverWaiting && other.Reason != "" {
				headWaiting = true
			}
		}
		internal := a.actionInternalDelivery(d) && d.WhenBusy == "interject"
		if reason, _ := deliveryWaitWritten(written, s, true, internal, d); headWaiting || reason != "" {
			continue
		}
		a.sendSessionDelivery(ctx, d)
	}
}

func (a *App) noteSessionDelivered(machineID string, res wire.TermDelivered) {
	s, ok := a.sessions.Get(res.SessionID)
	if !ok || s.MachineID != machineID {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, s.ID)
	if err != nil {
		return
	}
	var wake, confirmed bool
	defer func() {
		unlock()
		if wake {
			a.wakeSessionDeliveries(s.ID)
		}
		if confirmed {
			a.wakeAfterDeliveryConfirmed(s.ID)
		}
	}()
	rows, err := a.deliveries.list(ctx, "", s.ID, true)
	if err != nil {
		return
	}
	for _, d := range rows {
		if daemonDeliveryID(d) != res.DeliveryID {
			continue
		}
		wake, confirmed = a.applyDeliveryResult(ctx, s, d, res)
		return
	}
	if a.reviveProvisionalDelivery(ctx, s, res) {
		return
	}
	// 已经提交的送达（state=done）还会收到异步结果：配对成功 → 已送达，超时 → 没确认，迟到的配对再补回已送达。
	acpFailure := isACPSession(s) && res.Outcome == wire.DeliverFailed &&
		(res.Reason == wire.DeliverReasonKeyMissing || res.Reason == wire.DeliverReasonAgentError)
	if res.Outcome != wire.DeliverDelivered && res.Outcome != wire.DeliverNotConfirmed && res.Outcome != wire.DeliverFailed && res.Outcome != wire.DeliverWritten {
		return
	}
	all, err := a.deliveries.list(ctx, "", s.ID, false)
	if err != nil {
		return
	}
	for _, d := range all {
		if daemonDeliveryID(d) != res.DeliveryID || d.State != "done" {
			continue
		}
		if d.Source == deliverySourceAutoContinue {
			a.applyModelContinueResult(ctx, s, d, res)
			return
		}
		if !a.requeueCarrierReceipt(ctx, s, d, &res) {
			return
		}
		beforeReceipt, beforeReason, beforeAttempt := receiptOf(d), d.Reason, d.Attempt
		if res.Outcome == wire.DeliverWritten && d.Reason != "withdraw_requested" &&
			!(d.Outcome == wire.DeliverWritten && d.Reason == "" && d.Generation == res.Generation && res.Reason == "native_queued") {
			return
		}
		if d.Reason == "withdraw_requested" && res.Outcome == wire.DeliverFailed && (res.Reason == "canceled" || res.Reason == "cancelled") {
			res.Reason = "withdrawn"
		}
		if acpFailure {
			if d.Generation == "" || res.Generation != d.Generation || (d.Outcome != wire.DeliverWritten && d.Outcome != wire.DeliverNotConfirmed) {
				return
			}
			d.State = "failed"
		} else if res.Outcome == wire.DeliverFailed {
			if d.Outcome != wire.DeliverWritten || (d.Generation != "" && res.Generation != d.Generation) {
				return
			}
			d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, res.Reason
			if res.Via == wire.DeliverViaACPJoinRejected {
				d.Via = res.Via
			}
			d.Revision++
			changed, err := a.deliveries.finishWrittenFailure(ctx, d)
			if err != nil || !changed {
				return
			}
			if d.Generation != "" && a.sessions.HasUnconsumedTurnGeneration(s.ID, d.Generation) {
				a.cancelDeliveryTurn(d, machineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
			}
			res.DeliveryID, res.Sender = d.DeliveryID, d.Owner
			a.broadcastDeliveryResult(d, res)
			a.emitDeliveryEvent(d)
			a.deliveryWake(d)
			return
		}
		if res.Outcome == wire.DeliverWritten && d.Generation != res.Generation {
			return
		}
		d.Outcome, d.Reason = res.Outcome, res.Reason
		if beforeReceipt != receiptOf(d) || beforeReason != d.Reason || beforeAttempt != d.Attempt {
			d.Revision++
		}
		if beforeReceipt == receiptOf(d) && beforeReason == d.Reason && beforeAttempt == d.Attempt {
			if res.Outcome == wire.DeliverNotConfirmed && res.Erased && d.Generation != "" && a.sessions.HasUnconsumedTurnGeneration(s.ID, d.Generation) {
				a.cancelDeliveryTurn(d, machineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
			}
			return
		}
		if changed, err := a.deliveries.refine(ctx, d, isACPSession(s)); err != nil || !changed {
			return
		}
		if res.Outcome == wire.DeliverNotConfirmed && res.Erased && d.Generation != "" {
			a.cancelDeliveryTurn(d, machineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
		}
		if acpFailure {
			if !res.TurnDoneFollows && a.sessions.HasUnconsumedTurnGeneration(s.ID, d.Generation) {
				a.cancelDeliveryTurn(d, s.MachineID, res.Reason, "")
			}
			if res.Reason == wire.DeliverReasonKeyMissing {
				a.noteDSHMemberKeyMissing(ctx, s)
			}
		}
		res.DeliveryID, res.Sender = d.DeliveryID, d.Owner
		a.broadcastDeliveryResult(d, res)
		if beforeReceipt != receiptOf(d) || beforeReason != d.Reason || beforeAttempt != d.Attempt {
			a.emitDeliveryEvent(d)
		}
		a.deliveryWake(d)
		confirmed = deliveryAccepted(d.Outcome)
		return
	}
}

// applyDeliveryResult 把 daemon 回的一次结果落到还没结案的送达记录上（调用方持会话的送达锁）。
// deliveryGateAction 是「ready 握手之后往哪走」的判定结果。
// 单独成一个纯函数，表驱动用例可以直接锁住每一格，不必搭一条假 daemon 连接。
type deliveryGateAction struct {
	// Kind：new_turn（签发新一轮）/ join（并入当前轮）/ hold（等待，本轮结束后再发）/ fail（终态失败）。
	Kind string
	// Reason 是等待或失败的原因码（hold / fail 时有值）。
	Reason string
	// Generation 是 join 时沿用的当前轮代际。
	Generation string
}

const (
	deliveryGateNewTurn = "new_turn"
	deliveryGateJoin    = "join_turn"
	deliveryGateHold    = "hold"
	deliveryGateFail    = "fail"
)

// deliveryGateDecision 按会话阶段、用户的忙时选择与 daemon 能力决定这次握手做什么。
// joinSupported 只表示「这台 daemon 声明了并入能力」；承载能不能并入由 daemon 按家判定并如实回等待原因。
func deliveryGateDecision(s Session, whenBusy string, joinSupported bool) deliveryGateAction {
	switch turnStartBlockedReason(s, false) {
	case turnStartBlockedRunning:
		// 忙时的普通发送已经在受理时进了排队条（admitQueuedSend）；还能走到这里的只剩「受理时空着、握手时对方刚开了新一轮」
		// 这一个竞态窗口。此时写进终端排队（看得见、可撤回），不在服务端扣着（不再有隐藏的 waiting_turn）。
		if (whenBusy == "interject" || whenBusy == "queue" && !isACPSession(s)) && joinSupported && s.PhaseGeneration != "" {
			return deliveryGateAction{Kind: deliveryGateJoin, Generation: s.PhaseGeneration}
		}
		reason := wire.WaitTurn
		if whenBusy == "interject" || whenBusy == "queue" {
			reason = wire.WaitTurnNoInterject
		}
		return deliveryGateAction{Kind: deliveryGateHold, Reason: reason}
	case turnStartBlockedEnded:
		return deliveryGateAction{Kind: deliveryGateFail, Reason: wire.DeliverReasonSessionEnded}
	case turnStartBlockedMark:
		return deliveryGateAction{Kind: deliveryGateHold, Reason: wire.DeliverReasonTurnMarkUnavailable}
	}
	return deliveryGateAction{Kind: deliveryGateNewTurn}
}

// shellKind 把「是不是用户命令」翻成送达帧的类别：是命令就是 shell，不是就是缺省的普通消息。
func shellKind(shell bool) string {
	if shell {
		return wire.DeliverKindShell
	}
	return wire.DeliverKindMessage
}

// holdDeliveryForTurn 把这条送达记为「等待」，并把原因广播给网页（本轮结束后自动发出）。
// 不写终端、不下发新帧：等 turn.done 的 wakeSessionDeliveries 再走一遍。
func (a *App) holdDeliveryForTurn(ctx context.Context, d *sessionDelivery, s Session, reason string) {
	if d.Outcome == wire.DeliverWaiting && d.Reason == reason && d.State == "inflight" {
		return // 同样的等待不重复广播
	}
	now := a.deliveries.timeNow().UTC()
	d.WaitingSince = &now
	d.State = "inflight"
	d.Outcome, d.Reason = wire.DeliverWaiting, reason
	d.Revision++
	if a.deliveries.update(ctx, *d, isACPSession(s)) != nil {
		return
	}
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, DeliveryID: d.DeliveryID, Outcome: d.Outcome, Reason: d.Reason})
	a.emitDeliveryEvent(*d)
}

// failDeliveryAs 把这条送达落到终态失败（原文保留，可按 replaces 重发）。
func (a *App) failDeliveryAs(ctx context.Context, d *sessionDelivery, s Session, reason, outcome string) {
	if d.Outcome == outcome && d.Reason == reason && d.State == "failed" {
		return
	}
	d.State = "failed"
	d.Outcome, d.Reason = outcome, reason
	d.Revision++
	if a.deliveries.update(ctx, *d, isACPSession(s)) != nil {
		return
	}
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, DeliveryID: d.DeliveryID, Outcome: d.Outcome, Reason: d.Reason})
	a.emitDeliveryEvent(*d)
}

// markUnavailableRetryWindow 是轮次标记落不了库时的有界重试窗口：3 次尝试或 30 秒，先到先算。
const markUnavailableRetryWindow = 30 * time.Second

// writtenWithdrawAfter：前一条已经写进输入框、却超过这么久没在原生记录里配对成 delivered 时，
// 它和后面等它的消息都可以撤回。
const writtenWithdrawAfter = 5 * time.Minute

// markUnavailableExhausted 报告这次「落不了轮次标记」是否已经用完重试。
// 第一次等满 10 秒再判，之后每次重发都会看到更长的等待；超过 30 秒就如实失败。
func (a *App) markUnavailableExhausted(d sessionDelivery, s Session) bool {
	now := a.deliveries.timeNow()
	if d.WaitingSince == nil {
		return false
	}
	return now.Sub(*d.WaitingSince) >= markUnavailableRetryWindow
}

func (a *App) applyDeliveryResult(ctx context.Context, s Session, d sessionDelivery, res wire.TermDelivered) (turnWake, confirmed bool) {
	if d.Source == deliverySourceAutoContinue {
		a.applyModelContinueResult(ctx, s, d, res)
		return false, false
	}
	if d.Initial && isACPSession(s) && d.Generation == "" {
		a.expireInitialDSHReady(ctx, &d)
		if !deliveryPending(d) {
			return false, false
		}
	}
	if res.Outcome == wire.DeliverFailed &&
		(res.Reason == wire.DeliverReasonKeyMissing || res.Reason == wire.DeliverReasonAgentError) &&
		(dshACPSession(s) && (d.Generation == "" || res.Generation != d.Generation) ||
			isACPSession(s) && d.Generation != "" && res.Generation != "" && res.Generation != d.Generation) {
		return false, false
	}
	// Older daemons may report an absent process as ended in the interval
	// between relay registration and process registration. No generation was
	// issued, so this initial message cannot yet have been submitted.
	if d.Initial && isACPSession(s) && s.Running && s.EndedAt == nil && d.Generation == "" &&
		res.Outcome == wire.DeliverFailed && (res.Reason == "session_ended" || res.Reason == "ended") {
		res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitStart
	}
	machineID := s.MachineID
	beforeReceipt, beforeReason, beforeAttempt := receiptOf(d), d.Reason, d.Attempt
	if d.Reason == "interrupt_requested" && (res.Outcome == wire.DeliverReady || res.Outcome == wire.DeliverWaiting) {
		a.sendDeliveryCancel(s, d)
		return false, false
	}
	if d.Reason == "interrupt_requested" && (res.Outcome == wire.DeliverFailed && (res.Reason == "canceled" || res.Reason == "cancelled") || res.Outcome == wire.DeliverWritten) {
		res.Outcome, res.Reason = wire.DeliverFailed, wire.DeliverReasonSessionInterrupted
	}
	a.logDelivery("收到回执", d, zap.String("outcome", res.Outcome), zap.String("reason", res.Reason), zap.String("via", res.Via))
	expiring := d.Reason == deliveryReasonExpiring && d.State == "inflight"
	if expiring {
		// 已经让 daemon 撤回、在等权威结果：等待与握手回执都不再有意义，只认最终结果。
		if res.Outcome == wire.DeliverWaiting || res.Outcome == wire.DeliverReady {
			return false, false
		}
	} else if !(deadlineInherit(s) && d.Generation != "" && d.State == "inflight") {
		// 开了截止继承、已经带着轮次标记发出去的行：daemon 自己按截止判，relay 不抢在回执前结案（由过期扫描走撤回流程）。
		if expired, err := a.expireSessionDelivery(ctx, &d); err != nil || expired {
			return false, false
		}
	}
	if res.Outcome == wire.DeliverReady {
		if acpWaitForTurn(d, s) {
			return false, false
		}
		owner, owned, ownerErr := lookupMachineOwner(a.authn, s.MachineID)
		if _, code := a.deliverySession(d.Owner, s.ID, true); code != "" || ownerErr != nil || !owned || owner != d.Recipient || d.Reason == "permission_revoked" {
			a.cancelUnwrittenSessionDelivery(ctx, d, s)
			return false, false
		}
		if wire.VerifiedSlashCommand(s.Vendor, d.Text) && a.hub.DaemonSupportsTermDeliverCommand(machineID) {
			// 斜杠命令：不签发轮次标记、不开轮，直接按 command 写进去。
			d.Generation = ""
			if a.deliveries.update(ctx, d, isACPSession(s)) != nil {
				return false, false
			}
			deadline := a.deliveryDeadline(d, s)
			if deadline != nil && *deadline <= 0 {
				return false, false
			}
			f, e := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Text: d.Text, Source: d.Source, QueuePolicy: "wait", Kind: wire.DeliverKindCommand, Attachments: d.Attachments, OnQuestion: d.OnQuestion, WhenBusy: d.WhenBusy, Initial: d.Initial, DeadlineInMs: deadline})
			if e == nil {
				a.hub.SendToDaemon(machineID, f)
			}
			return false, false
		}
		shell := a.shellDelivery(d, s)
		// 钩子待取的行收到 ready：daemon 已放手，借来的代际作废，不并入正在跑的这一轮（I6）。
		heldByHook := hookWaiting(d)
		if heldByHook {
			d.Generation = ""
			if turnStartBlockedReason(s, false) == turnStartBlockedRunning {
				_ = a.deliveries.update(ctx, d, isACPSession(s)) // 这一轮还没结束：静默等 turn.done 后重新握手
				return false, false
			}
		}
		// 握手只在内部：不对外成功、不写 PTY。daemon 看到输入框可写之后，relay 才落下本次的轮次标记再重发。
		//
		// 闸口不再静默：这一轮起不起来有四种去向，每种都给出明确原因或结局。
		if d.Generation == "" {
			whenBusy, canJoin := d.WhenBusy, a.hub.DaemonSupportsTermDeliverJoin(machineID)
			if a.nativeQueueDelivery(d, s.Vendor) && a.hub.DaemonSupportsTermDeliverNativeQueue(machineID) {
				whenBusy, canJoin = "interject", true
			}
			if isACPSession(s) {
				whenBusy = d.WhenBusy
				mode := a.sessionSendNowMode(s)
				canJoin = mode == wire.SendNowJoin || mode == wire.SendNowTurnEnd
			}
			if shell || heldByHook {
				// 用户命令不并入忙着的这一轮：排队条里点「立即发送」落「只能排在这一轮之后」（waiting_turn_no_interject）。
				canJoin = false
			}
			gate := deliveryGateDecision(s, whenBusy, canJoin)
			switch gate.Kind {
			case deliveryGateJoin:
				// 用户在网页上点了「立即发送」：不签发新代际，沿用这一轮的代际直接写进去。
				d.Generation = gate.Generation
				if a.deliveries.update(ctx, d, isACPSession(s)) != nil {
					return false, false
				}
				deadline := a.deliveryDeadline(d, s)
				if deadline != nil && *deadline <= 0 {
					return false, false
				}
				f, e := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Text: d.Text, Source: d.Source, QueuePolicy: "wait", Generation: d.Generation, Join: true, NativeQueue: a.nativeQueueDelivery(d, s.Vendor) && a.hub.DaemonSupportsTermDeliverNativeQueue(machineID), Attachments: d.Attachments, OnQuestion: d.OnQuestion, WhenBusy: d.WhenBusy, Initial: d.Initial, DeadlineInMs: deadline})
				if e == nil {
					a.hub.SendToDaemon(machineID, f)
				}
				return false, false
			case deliveryGateHold:
				// 有界重试：轮次标记落不了库时，30 秒内仍不行就如实失败（原文保留，可重发）。
				if gate.Reason == wire.DeliverReasonTurnMarkUnavailable && a.markUnavailableExhausted(d, s) {
					a.failDeliveryAs(ctx, &d, s, wire.DeliverReasonTurnMarkUnavailable, wire.DeliverFailed)
					return false, false
				}
				a.holdDeliveryForTurn(ctx, &d, s, gate.Reason)
				return false, false
			case deliveryGateFail:
				a.failDeliveryAs(ctx, &d, s, gate.Reason, wire.DeliverFailed)
				return false, false
			}
			boundary, startReason, started := a.prepareTurnStartedReason(s.ID, false, false, daemonDeliveryID(d))
			if !started {
				if startReason == turnStartBlockedMark {
					if a.markUnavailableExhausted(d, s) {
						a.failDeliveryAs(ctx, &d, s, wire.DeliverReasonTurnMarkUnavailable, wire.DeliverFailed)
					} else {
						a.holdDeliveryForTurn(ctx, &d, s, wire.DeliverReasonTurnMarkUnavailable)
					}
				}
				return false, false
			}
			d.Generation = boundary.Generation
			if a.deliveries.update(ctx, d, isACPSession(s)) != nil {
				a.cancelTurnStarted(boundary)
				return false, false
			}
		}
		deadline := a.deliveryDeadline(d, s)
		if deadline != nil && *deadline <= 0 {
			return false, false
		}
		f, e := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Text: d.Text, Source: d.Source, QueuePolicy: "wait", Generation: d.Generation, Join: d.Generation != "" && s.Phase == wire.PhaseTurnRunning && (a.actionInternalDelivery(d) || d.WhenBusy == "interject"), NativeQueue: !shell && a.nativeQueueDelivery(d, s.Vendor) && a.hub.DaemonSupportsTermDeliverNativeQueue(machineID), Kind: shellKind(shell), Attachments: d.Attachments, OnQuestion: d.OnQuestion, WhenBusy: d.WhenBusy, Initial: d.Initial, DeadlineInMs: deadline})
		if e == nil {
			a.hub.SendToDaemon(machineID, f)
		}
		return false, false
	}
	if d.Reason == "withdraw_requested" && res.Outcome == wire.DeliverWaiting {
		a.sendDeliveryCancel(s, d)
		return false, false
	}
	if d.Reason == "permission_revoked" && res.Outcome == wire.DeliverWaiting {
		a.cancelUnwrittenSessionDelivery(ctx, d, s)
		return false, false
	}
	prev := d
	acceptDelivered := deliveredFact(s, res)
	switch res.Outcome {
	case wire.DeliverWaiting:
		// 旧 daemon 的钩子待取回执原因为空、via=hook：补成 waiting_tool（H2）。
		if res.Via == "hook" && res.Reason == "" {
			res.Reason = wire.WaitTool
		}
		if hookWaiting(d) && res.Reason != wire.WaitTool {
			// 钩子已放手（退回普通送达或重启重置）：只清借来的代际。
			d.Generation = ""
			if res.Reason == wire.WaitTurn || res.Reason == wire.WaitTurnNoInterject {
				// 原因保持 waiting_tool，不广播、不改 WaitingSince（I4）。
				_ = a.deliveries.update(ctx, d, isACPSession(s))
				return false, false
			}
		}
		// 等待不是失败：状态与原因如实记在这条消息上，同样的等待不重复广播。
		// Keep the generation when ACP confirms that its ledger holds this delivery.
		heldByDaemon := isACPSession(s) && d.Generation != "" && res.Generation == d.Generation
		if (res.Reason == wire.WaitTurn || res.Reason == wire.WaitTurnNoInterject) && !heldByDaemon {
			// 「并入本轮」被承载拒了（不能插话 / 排在本轮后）：丢掉借用来的代际，
			// 本轮结束时重新握手、签发新轮次标记再发，不能拿旧代际写进下一轮。
			d.Generation = ""
		}
		if d.State == "inflight" && d.Outcome == res.Outcome && d.Reason == res.Reason && d.Attempt == res.Attempt && d.Generation == prev.Generation {
			return false, false
		}
		if d.Outcome != res.Outcome || d.Reason != res.Reason {
			now := a.deliveries.timeNow().UTC()
			d.WaitingSince = &now
		}
		d.Attempt = res.Attempt
		d.Via = res.Via
		d.State = "inflight"
	case wire.DeliverWritten, wire.DeliverDelivered, wire.DeliverNotConfirmed:
		if res.Outcome != wire.DeliverNotConfirmed && !(d.Initial && res.Via == "argv" && res.Generation == "") && !(res.Via == "command" && d.Generation == "" && wire.VerifiedSlashCommand(s.Vendor, d.Text) && a.hub.DaemonSupportsTermDeliverCommand(machineID)) && !acceptDelivered && (d.Generation == "" || res.Generation != d.Generation && !a.receiptGenerationMatches(s, d, res)) {
			return false, false
		}
		if acceptDelivered && res.Generation != "" {
			d.Generation = res.Generation
		}
		d.State = "done"
		d.Via = res.Via
		if res.Outcome == wire.DeliverWritten && d.WrittenAt == nil {
			now := a.deliveries.timeNow().UTC()
			d.WrittenAt = &now
		}
	case wire.DeliverFailed:
		if !a.requeueCarrierReceipt(ctx, s, d, &res) {
			return false, false
		}
		if res.Via == wire.DeliverViaACPJoinRejected {
			d.Via = res.Via
		}
		d.State = "failed"
		if d.Reason == "withdraw_requested" && (res.Reason == "canceled" || res.Reason == "cancelled") {
			res.Reason = "withdrawn"
		}
		if expiring && (res.Reason == "canceled" || res.Reason == "cancelled") {
			// 是我们自己因到期发的撤回：对外就是超时。
			res.Reason = "timeout"
		}
	default:
		return false, false
	}
	d.Outcome, d.Reason = res.Outcome, res.Reason
	changed := beforeReceipt != receiptOf(d) || beforeReason != d.Reason || beforeAttempt != d.Attempt
	if changed {
		d.Revision++
	}
	if a.deliveries.update(ctx, d, isACPSession(s)) != nil {
		return false, false
	}
	if acceptDelivered && d.Generation != prev.Generation {
		a.cancelDeliveryTurn(prev, machineID, turnInputAlreadyDeliveredCode, agenttext.T(agenttext.ZH, "relay.delivery.already_delivered", nil))
	}
	if deliveryAccepted(d.Outcome) && d.DraftRev != nil {
		if draft, err := a.deliveries.draft(ctx, d.Owner, d.SessionID); err == nil {
			a.noteDraftActivity(d.SessionID, draft)
		}
	}
	if (res.Outcome == wire.DeliverFailed || res.Outcome == wire.DeliverNotConfirmed && (res.Erased || res.NotSubmitted)) && d.Generation != "" && !res.TurnDoneFollows {
		code, message := turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录"
		if res.Outcome == wire.DeliverFailed || res.Erased {
			code = turnInputNotDeliveredCode
		}
		if isACPSession(s) && (res.Reason == wire.DeliverReasonKeyMissing || res.Reason == wire.DeliverReasonAgentError) {
			code, message = res.Reason, ""
		}
		a.cancelDeliveryTurn(d, machineID, code, message)
	}
	if res.Outcome == wire.DeliverFailed && res.Reason == wire.DeliverReasonKeyMissing {
		a.noteDSHMemberKeyMissing(ctx, s)
	}
	res.DeliveryID, res.Sender = d.DeliveryID, d.Owner
	a.broadcastDeliveryResult(d, res)
	if changed {
		a.emitDeliveryEvent(d)
	}
	a.deliveryWake(d)
	return res.Outcome == wire.DeliverWaiting && res.Reason == wire.WaitTurn && res.Via != "hook" &&
		prev.Generation != "" && d.Generation == "", changed && deliveryAccepted(d.Outcome)
}

func (a *App) runSessionDeliveries(ctx context.Context) {
	a.startSAJobs(ctx, "session.delivery", "session.delivery.bounds", "session.delivery.pairs", "session.delivery.unconfirmed", "session.delivery.retention")
}

// 没送到的正文到期清理：每隔这么久扫一轮，每轮分批清，直到没有可清的。
const (
	failedTextSweepEvery = 10 * time.Minute
	failedTextSweepBatch = 500
)

func (a *App) purgeExpiredFailedText(ctx context.Context) {
	a.purgeExpiredNoticeRefs(ctx)
	for {
		n, err := a.deliveries.purgeExpiredFailedText(ctx, failedTextSweepBatch)
		if err != nil {
			a.log.Warn("kite-relay: 清理到期的失败正文失败", zap.Error(err))
			return
		}
		if n < failedTextSweepBatch || ctx.Err() != nil {
			return
		}
	}
}

// purgeExpiredNoticeRefs 清掉到期的通知编号记录（保留期与没送到的正文一致），挂在送达清扫任务上，不另开定时器。
func (a *App) purgeExpiredNoticeRefs(ctx context.Context) {
	if a.noticeRefs == nil {
		return
	}
	cutoff := a.noticeRefs.timeNow().UTC().Add(-sessionDeliveryFailedTextKeep)
	for {
		n, err := a.noticeRefs.purgeBefore(ctx, cutoff, failedTextSweepBatch)
		if err != nil {
			a.log.Warn("kite-relay: 清理到期的通知编号失败", zap.Error(err))
			return
		}
		if n < failedTextSweepBatch || ctx.Err() != nil {
			return
		}
	}
}

// errDeliveryUnavailable：送达入口一时不可用（读库抖动、找不到机器归属）。调用方用 errors.Is 判断，不比字符串；
// 它的文本同时是对外的错误码，deliveryAPIError 仍按文本映射。
var errDeliveryUnavailable = errors.New("delivery_unavailable")

func deliveryAPIError(c *gin.Context, err error) {
	status := http.StatusServiceUnavailable
	code := err.Error()
	switch code {
	case "not_found":
		status = 404
	case "invalid_input":
		status = 400
	case "delivery_conflict", "draft_conflict", "delivery_queue_full", "unsupported_session", "session_unavailable", "delivery_unsupported", "delivery_not_failed", "delivery_already_resent", "daemon_upgrading":
		status = 409
	}
	// Unknown storage errors are never returned with SQL or internal details.
	if status == 503 {
		code = errDeliveryUnavailable.Error()
	}
	c.JSON(status, gin.H{"error": code})
}
func (a *App) getSessionDraft(c *gin.Context) {
	if !a.isUserWebSession(c) {
		c.JSON(403, gin.H{"error": "user_identity_required"})
		return
	}
	actor, sid := webActor(c), c.Param("id")
	if _, code := a.deliverySession(actor, sid, false); code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	d, err := a.deliveries.draft(c.Request.Context(), actor, sid)
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	c.JSON(200, d)
}

func (a *App) listSessionDrafts(c *gin.Context) {
	if !a.isUserWebSession(c) {
		c.JSON(403, gin.H{"error": "user_identity_required"})
		return
	}
	drafts, err := a.deliveries.nonBlankDrafts(c.Request.Context(), webActor(c))
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	c.JSON(200, gin.H{"drafts": drafts})
}
func (a *App) putSessionDraft(c *gin.Context) {
	if !a.isUserWebSession(c) {
		c.JSON(403, gin.H{"error": "user_identity_required"})
		return
	}
	actor, sid := webActor(c), c.Param("id")
	if _, code := a.deliverySession(actor, sid, false); code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	var in struct {
		Text         string  `json:"text"`
		ExpectedRev  *uint64 `json:"expectedRev"`
		DeliveryID   string  `json:"deliveryId"`
		ClientID     string  `json:"clientId"`
		RestoredFrom string  `json:"restoredFrom"`
		// Mentions：正文里的 @ 提到电脑，按位置记；只存，不展开（占位在送出时才生成）。
		Mentions []draftMention `json:"mentions"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 400<<10)
	if c.ShouldBindJSON(&in) != nil {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	in.Text = strings.ReplaceAll(in.Text, "\r\n", "\n")
	if in.ExpectedRev == nil || *in.ExpectedRev == ^uint64(0) || len(in.Text) > 64<<10 || utf8.RuneCountInString(in.DeliveryID) > 160 || utf8.RuneCountInString(in.ClientID) > 160 || utf8.RuneCountInString(in.RestoredFrom) > 160 || strings.ContainsAny(in.RestoredFrom, "\x00\r\n") || !utf8.ValidString(in.Text) || !draftMentionsOK(in.Mentions, len(utf16.Encode([]rune(in.Text)))) {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	d, err := a.deliveries.putDraft(c.Request.Context(), actor, sid, sessionDraft{Text: in.Text, DeliveryID: in.DeliveryID, ClientID: in.ClientID, RestoredFrom: in.RestoredFrom, Mentions: in.Mentions}, *in.ExpectedRev)
	if errors.Is(err, errDraftConflict) {
		c.JSON(409, gin.H{"error": "draft_conflict", "draft": d})
		return
	}
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	if a.hub != nil {
		if frame, err := wire.NewFrame(wire.Type("session.draft"), gin.H{"sessionId": sid, "hasDraft": strings.Trim(d.Text, " ") != "", "rev": d.Rev}); err == nil {
			a.hub.BroadcastFiltered(frame, func(owner string) bool { return owner == actor })
		}
	}
	a.noteDraftActivity(sid, d)
	c.JSON(200, d)
}
func (a *App) postSessionMessage(c *gin.Context) {
	var in struct {
		DeliveryID string `json:"deliveryId"`
		// Replaces：重发的是哪条没送到的记录。认的是送达编号，不是正文——正文相同不算数。
		Replaces    string                   `json:"replaces"`
		Text        string                   `json:"text"`
		DraftRev    *uint64                  `json:"draftRev"`
		PageID      string                   `json:"pageId"`
		RequestID   string                   `json:"requestId"`
		Attachments []wire.DeliverAttachment `json:"attachments"`
		OnQuestion  string                   `json:"onQuestion"`
		WhenBusy    string                   `json:"whenBusy"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 400<<10)
	if c.ShouldBindJSON(&in) != nil || utf8.RuneCountInString(in.PageID) > 160 || utf8.RuneCountInString(in.RequestID) > 160 {
		deliveryAPIError(c, errors.New("invalid_input"))
		return
	}
	// 页面标识由网页自带：提示只给带着同一个 pageId 的那个页面。没带的当作没有归属，不弹提示。
	if in.WhenBusy == "" {
		in.WhenBusy = "interject"
	}
	origin := &wire.DeliveryOrigin{Kind: wire.OriginPage, PageID: in.PageID, RequestID: in.RequestID}
	d, err := a.queueSessionDelivery(c.Request.Context(), webActor(c), c.Param("id"), in.DeliveryID, in.Text, "web", in.DraftRev, deliveryOpts{Origin: origin, Attachments: in.Attachments, OnQuestion: in.OnQuestion, WhenBusy: in.WhenBusy, Replaces: in.Replaces, ExpandMentions: true})
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	s, _ := a.sessions.Get(d.SessionID)
	c.JSON(202, sessionDeliveryReceipt{sessionDelivery: a.withSender(d), Receipt: receiptOf(d), QueuedUntil: a.queuedUntilOf(d, s)})
}
func (a *App) getSessionMessages(c *gin.Context) {
	actor, sid := webActor(c), c.Param("id")
	s, code := a.deliverySession(actor, sid, false)
	if code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	owner, found, ownerErr := lookupMachineOwner(a.authn, s.MachineID)
	if ownerErr != nil || !found {
		deliveryAPIError(c, errDeliveryUnavailable)
		return
	}
	recordActor := actor
	if actor == owner {
		recordActor = ""
	}
	rows, err := a.deliveries.list(c.Request.Context(), recordActor, sid, false)
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	count, err := a.deliveries.pendingCount(c.Request.Context(), recordActor, sid)
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	items := make([]sessionDeliveryReceipt, 0, len(rows))
	for _, d := range a.withSenders(rows) {
		d.Reason = publicDeliveryReason(d.Reason)
		items = append(items, sessionDeliveryReceipt{sessionDelivery: d, Receipt: receiptOf(d), QueuedUntil: a.queuedUntilOf(d, s),
			ReturnedToStaged: d.Via == wire.DeliverViaACPJoinRejected})
	}
	c.JSON(200, gin.H{"items": items, "pendingDeliveryCount": count})
}
func (a *App) cancelSessionMessage(c *gin.Context) {
	actor, sid := webActor(c), c.Param("id")
	s, code := a.deliverySession(actor, sid, true)
	if code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	ctx := c.Request.Context()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		deliveryAPIError(c, err)
		return
	}
	defer func() { unlock() }() // 撤回 Claude 排队时提前放锁，见下
	d, err := a.deliveries.lookup(ctx, actor, sid, c.Param("deliveryId"))
	if err != nil {
		deliveryAPIError(c, errors.New("not_found"))
		return
	}
	if a.inNativeQueue(d, s) && a.sessionSendNowMode(s) == wire.SendNowTerminalQueue {
		// 停在 Claude 排队里：排队里的全部退回待发送（daemon 要按键，不持送达锁等它）。
		unlock()
		unlock = func() {}
		n, err := a.withdrawNativeQueue(ctx, actor, s)
		if err != nil {
			c.JSON(withdrawErrorStatus(err.Error()), gin.H{"error": err.Error()})
			return
		}
		c.JSON(200, gin.H{"status": "withdrawn", "returnedToStaged": n})
		return
	}
	session, _ := a.sessions.Get(d.SessionID)
	managedWithdraw := a.inNativeQueue(d, session) && a.sessionSendNowMode(session) == wire.SendNowTurnEnd
	writtenWithdraw := managedWithdraw || d.State == "done" && d.Outcome == wire.DeliverWritten && d.WrittenAt != nil && a.deliveries.timeNow().Sub(*d.WrittenAt) >= writtenWithdrawAfter
	if !deliveryPending(d) && !writtenWithdraw {
		if d.Outcome == wire.DeliverWritten || d.Outcome == wire.DeliverDelivered || d.Outcome == wire.DeliverNotConfirmed {
			c.JSON(409, gin.H{"error": "withdraw_too_late"})
			return
		}
		deliveryAPIError(c, errors.New("not_found"))
		return
	}
	if d.Attempts == 0 && !writtenWithdraw {
		d.State, d.Outcome, d.Reason = "failed", "failed", "withdrawn"
		d.Revision++
		if err := a.deliveries.update(ctx, d); err != nil {
			deliveryAPIError(c, err)
			return
		}
		a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: sid, Outcome: d.Outcome, Reason: d.Reason})
		a.emitDeliveryEvent(d)
		a.deliveryWake(d)
		c.JSON(200, gin.H{"status": "withdrawn"})
		return
	}
	if d.Reason != "withdraw_requested" {
		d.Reason = "withdraw_requested"
		d.Revision++
		if writtenWithdraw {
			changed, err := a.deliveries.refine(ctx, d, isACPSession(s))
			if err != nil || !changed {
				c.JSON(withdrawErrorStatus("withdraw_unconfirmed"), gin.H{"error": "withdraw_unconfirmed"})
				return
			}
		} else if err := a.deliveries.update(ctx, d); err != nil {
			deliveryAPIError(c, err)
			return
		}
	}
	f, err := wire.NewFrame(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: sid, DeliveryID: daemonDeliveryID(d)})
	if err != nil || !a.hub.SendToDaemon(s.MachineID, f) {
		deliveryAPIError(c, errors.New("machine_offline"))
		return
	}
	c.JSON(202, gin.H{"status": "cancel_requested"})
}

// discardSessionMessage：用户不要这条没送到的话了。只对「没送到」的记录有效；清掉正文，之后列表里不再有它。
func (a *App) discardSessionMessage(c *gin.Context) {
	actor, sid := webActor(c), c.Param("id")
	if _, code := a.deliverySession(actor, sid, true); code != "" {
		deliveryAPIError(c, errors.New(code))
		return
	}
	if err := a.deliveries.discard(c.Request.Context(), actor, sid, c.Param("deliveryId")); err != nil {
		deliveryAPIError(c, err)
		return
	}
	c.JSON(200, gin.H{"status": "discarded"})
}

// Used for the MCP read projection, never exposes the private draft.
func (a *App) pendingSessionDeliveries(sid string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	count, err := a.deliveries.pendingCount(ctx, "", sid)
	if err != nil {
		return -1
	}
	return count
}

// Caller holds the per-session lane. Creation time, never a retry timestamp,
// bounds replay even while the daemon is offline or its receipt is lost.
func (a *App) expireSessionDelivery(ctx context.Context, d *sessionDelivery) (bool, error) {
	if !deliveryPending(*d) {
		return false, nil
	}
	if s, ok := a.sessions.Get(d.SessionID); ok && deadlineInherit(s) && d.Generation != "" {
		return a.expireInheritedDelivery(ctx, d, s)
	}
	if a.deliveries.timeNow().Sub(d.CreatedAt) < sessionDeliveryReplayWindow {
		return false, nil
	}
	reason := "timeout"
	if a.actionInternalDelivery(*d) {
		reason = "native_queue_confirmation_missing"
		if d.Reason != "" {
			reason = d.Reason + "_exhausted"
		}
	}
	d.State, d.Outcome, d.Reason = "failed", "failed", reason
	d.Revision++
	if err := a.deliveries.update(ctx, *d); err != nil {
		return false, err
	}
	if d.Generation != "" {
		if s, ok := a.sessions.Get(d.SessionID); ok {
			a.cancelTurnStarted(turnStartBoundary{SessionID: s.ID, MachineID: s.MachineID, Generation: d.Generation})
		}
	}
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
	a.emitDeliveryEvent(*d)
	return true, nil
}
func deliveryResendDelay(d sessionDelivery) time.Duration {
	delay := 500 * time.Millisecond
	for i := uint(0); i < d.Attempts && delay < 10*time.Second; i++ {
		delay *= 2
	}
	return min(delay, 10*time.Second)
}

func (a *App) retrySessionDeliveryPage(ctx context.Context, after string) string {
	rows, err := a.deliveries.pendingPage(ctx, after)
	if err == nil {
		if len(rows) == 500 {
			last := rows[len(rows)-1]
			after = deliveryKey(last.Owner, last.SessionID, last.DeliveryID)
		} else {
			after = ""
		}
		for _, d := range rows {
			if a.retryATInitial(d) {
				continue
			}
			if s, ok := a.sessions.Get(d.SessionID); ok && d.Initial && isACPSession(s) && d.Generation == "" &&
				(d.Reason == "" || d.Reason == wire.WaitStart) && atInitialReadyElapsed(d, a.deliveries.timeNow()) >= initialDSHReadyTimeout {
				unlock, lockErr := a.deliveryLanes.LockCtx(ctx, d.SessionID)
				if lockErr == nil {
					if fresh, err := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID); err == nil {
						a.expireInitialDSHReady(ctx, &fresh)
					}
					unlock()
				}
				continue
			}
			if a.sessionEndedFor(d) {
				unlock, lockErr := a.deliveryLanes.LockCtx(ctx, d.SessionID)
				if lockErr == nil {
					if fresh, err := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID); err == nil {
						_, _ = a.closeEndedDelivery(ctx, &fresh)
					}
					unlock()
				}
				continue
			}
			if a.deliveries.timeNow().Sub(d.CreatedAt) >= sessionDeliveryReplayWindow {
				unlock, lockErr := a.deliveryLanes.LockCtx(ctx, d.SessionID)
				if lockErr == nil {
					fresh, err := a.deliveries.lookup(ctx, d.Owner, d.SessionID, d.DeliveryID)
					if err == nil {
						_, _ = a.expireSessionDelivery(ctx, &fresh)
					}
					unlock()
				}
				continue
			}
			if a.deliveries.timeNow().Sub(d.UpdatedAt) >= deliveryResendDelay(d) {
				if s, ok := a.sessions.Get(d.SessionID); ok {
					_, _ = a.dispatchSessionDelivery(ctx, d, s)
				}
			}
		}
	}
	return after
}

// sessionEndedFor：这条送达要去的会话已经结束或被移除。会话列表还没加载完整时说不准，一律当作没结束。
func (a *App) sessionEndedFor(d sessionDelivery) bool {
	s, ok := a.sessions.Get(d.SessionID)
	if !ok {
		// Initial rows are created before session.started. Until an attempt is
		// sent, absence means startup is pending; its own deadline settles it.
		if d.Initial && d.InitialRequestID != "" && d.Attempts == 0 {
			return false
		}
		return a.sessions.HydrationReady()
	}
	return s.EndedAt != nil
}

// expireInitialDSHReady runs under the delivery lane lock. A message without
// a generation cannot be submitted by ACP; cancel its daemon-side queue and
// ignore any late ready reply after recording the failure.
func (a *App) expireInitialDSHReady(ctx context.Context, d *sessionDelivery) {
	s, ok := a.sessions.Get(d.SessionID)
	if !ok || !d.Initial || !isACPSession(s) || !deliveryPending(*d) || d.Generation != "" ||
		(d.Reason != "" && d.Reason != wire.WaitStart) || atInitialReadyElapsed(*d, a.deliveries.timeNow()) < initialDSHReadyTimeout {
		return
	}
	if s.EndedAt != nil {
		_, _ = a.closeEndedDelivery(ctx, d)
		return
	}
	d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, "start_timeout"
	d.Revision++
	if a.deliveries.update(ctx, *d) != nil {
		return
	}
	a.sendDeliveryCancel(s, *d)
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
	a.emitDeliveryEvent(*d)
	a.deliveryWake(*d)
}

// closeEndedDelivery 让还没写进终端的送达随会话一起收尾：不再重发；正文留着，让用户在会话恢复后能重发。调用方持会话的送达锁。
func (a *App) closeEndedDelivery(ctx context.Context, d *sessionDelivery) (bool, error) {
	if !deliveryPending(*d) || !a.sessionEndedFor(*d) || a.permissionHeld(d.SessionID) {
		return false, nil
	}
	d.State, d.Outcome, d.Reason = "failed", "failed", "session_ended"
	d.Revision++
	if err := a.deliveries.update(ctx, *d); err != nil {
		return false, err
	}
	if s, ok := a.sessions.Get(d.SessionID); ok && d.Generation != "" {
		a.cancelTurnStarted(turnStartBoundary{SessionID: s.ID, MachineID: s.MachineID, Generation: d.Generation})
	}
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, Outcome: "failed", Reason: d.Reason, Sender: d.Owner, DeliveryID: d.DeliveryID})
	a.emitDeliveryEvent(*d)
	a.deliveryWake(*d)
	return true, nil
}

// deliveryDeadline 向所有会话下发离受理满一小时还剩的毫秒数。
func (a *App) deliveryDeadline(d sessionDelivery, s Session) *int64 {
	if !deadlineInherit(s) {
		return nil
	}
	ms := (sessionDeliveryReplayWindow - a.deliveries.timeNow().Sub(d.CreatedAt)).Milliseconds()
	return &ms
}

// expireInheritedDelivery 是开了截止继承的会话里、已经带轮次标记发出过的行的过期流程（调用方持会话的送达锁）：
//
//  1. 到期：先让 daemon 撤回（TermDeliveryCancel），行留在 inflight、原因记 expiring，等权威结果。
//  2. 撤回发出后 2 分钟仍没有回执：落「暂定超时」，对外是失败(timeout)；之后迟到的回执可以覆盖它。
//
// 返回 true 表示这一行已经由过期流程接管（调用方不要再按普通路径处理）。
func (a *App) expireInheritedDelivery(ctx context.Context, d *sessionDelivery, s Session) (bool, error) {
	now := a.deliveries.timeNow()
	if d.Reason != deliveryReasonExpiring {
		if now.Sub(d.CreatedAt) < sessionDeliveryReplayWindow {
			return false, nil
		}
		d.State, d.Reason = "inflight", deliveryReasonExpiring
		if err := a.deliveries.update(ctx, *d); err != nil {
			return false, err
		}
		a.sendDeliveryCancel(s, *d)
		return true, nil
	}
	if now.Sub(d.UpdatedAt) < expiringGrace {
		return true, nil
	}
	d.State, d.Outcome, d.Reason = "failed", "failed", deliveryReasonProvisional
	d.Revision++
	if err := a.deliveries.update(ctx, *d); err != nil {
		return false, err
	}
	a.cancelTurnStarted(turnStartBoundary{SessionID: s.ID, MachineID: s.MachineID, Generation: d.Generation})
	a.broadcastDeliveryResult(*d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: publicDeliveryReason(d.Reason)})
	a.emitDeliveryEvent(*d)
	a.deliveryWake(*d)
	return true, nil
}

// sendDeliveryCancel 让 daemon 撤回一条送达（还没写的撤掉；已经写了的它会回写入结果）。
func (a *App) sendDeliveryCancel(s Session, d sessionDelivery) bool {
	f, err := wire.NewFrame(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: s.ID, DeliveryID: daemonDeliveryID(d)})
	return err == nil && a.hub.SendToDaemon(s.MachineID, f)
}

// publicDeliveryReason：暂定超时与被顶替的暂定超时，对外都只说「超时」，不泄露内部原因码。
func publicDeliveryReason(reason string) string {
	if reason == "legacy_unverified" || reason == "withdraw_requested" || reason == "interrupt_requested" {
		return ""
	}
	if reason == deliveryReasonExpiring {
		return wire.WaitTurn
	}
	if reason == deliveryReasonProvisional || reason == deliveryReasonReplacedPro {
		return "timeout"
	}
	return reason
}

// reviveProvisionalDelivery：暂定超时的行之后收到 Generation 一致的回执，用真实结果覆盖。返回是否认领了这个回执。
func (a *App) reviveProvisionalDelivery(ctx context.Context, s Session, res wire.TermDelivered) bool {
	switch res.Outcome {
	case wire.DeliverWritten, wire.DeliverDelivered, wire.DeliverNotConfirmed:
	default:
		return false
	}
	rows, err := a.deliveries.provisionalRows(ctx, s.ID)
	if err != nil {
		return false
	}
	for _, d := range rows {
		if daemonDeliveryID(d) != res.DeliveryID || d.Generation == "" || res.Generation != d.Generation && res.Outcome != wire.DeliverNotConfirmed && !deliveredFact(s, res) {
			continue
		}
		d.Outcome, d.Reason = res.Outcome, res.Reason
		if res.Outcome == wire.DeliverWritten && d.WrittenAt == nil {
			now := a.deliveries.timeNow().UTC()
			d.WrittenAt = &now
		}
		revived, replaced, err := a.deliveries.reviveProvisional(ctx, d, isACPSession(s))
		if err != nil || !revived {
			return false
		}
		if !replaced {
			res.DeliveryID, res.Sender = d.DeliveryID, d.Owner
			a.broadcastDeliveryResult(d, res)
			a.deliveryWake(d)
		}
		return true
	}
	return false
}

// resolveUnconfirmedOnIdle applies the additional pairing window after the
// not_confirmed receipt. A late delivered receipt changes the durable outcome,
// so it no longer qualifies for cancellation.
func (a *App) resolveUnconfirmedOnIdle(machineID, sid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return
	}
	defer unlock()
	rows, err := a.deliveries.unconfirmedDeliveries(ctx, sid)
	if err != nil {
		return
	}
	for _, d := range rows {
		if a.deliveries.timeNow().Sub(d.UpdatedAt) < wire.DeliverPairTimeout {
			continue
		}
		if !a.sessions.HasUnconsumedTurnGeneration(sid, d.Generation) {
			continue
		}
		a.cancelDeliveryTurn(d, machineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
	}
}

func (a *App) expireUnconfirmedTurns(ctx context.Context) {
	rows, err := a.deliveries.expiredUnconfirmed(ctx, a.deliveries.timeNow().Add(-sessionDeliveryReplayWindow))
	if err != nil {
		return
	}
	for _, candidate := range rows {
		unlock, err := a.deliveryLanes.LockCtx(ctx, candidate.SessionID)
		if err != nil {
			continue
		}
		d, err := a.deliveries.lookup(ctx, candidate.Owner, candidate.SessionID, candidate.DeliveryID)
		if err == nil && notConfirmedRow(d) && d.Generation != "" && a.sessions.HasUnconsumedTurnGeneration(d.SessionID, d.Generation) {
			if s, ok := a.sessions.Get(d.SessionID); ok {
				a.cancelDeliveryTurn(d, s.MachineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
			}
		}
		unlock()
	}
}

// emitDeliveryEvent only wakes the originating conversation; remote credentials
// without a conversation obtain the same status from recentDeliveries.
// deliveryEventDetail 是 session.delivery 事件详情的唯一来源（内存路径与落库事务共用）。
func deliveryEventDetail(d sessionDelivery, source string) map[string]any {
	detail := map[string]any{"deliveryId": d.DeliveryID, "sessionId": d.SessionID, "receipt": receiptOf(d), "reason": publicDeliveryReason(d.Reason), "attempt": d.Attempt, "waitingSince": d.WaitingSince, "blockedBy": d.BlockedBy, "sourceEventId": source, "class": sessiontools.ClassDelivery, "severity": sessiontools.SeverityInfo}
	if d.Initial && (d.State == "failed" || notConfirmedRow(d)) {
		// 首条任务没送到：成员停在空输入处、不会自己动，要叫醒派发者补发或改派。
		detail["class"], detail["severity"] = sessiontools.ClassDispatcher, sessiontools.SeverityWarn
		detail["initial"] = true
	}
	return detail
}

func (a *App) emitDeliveryEvent(d sessionDelivery) {
	if d.Origin == nil || d.Origin.Kind != wire.OriginSession || d.Origin.SessionID == "" || a.agentEvents == nil || d.Revision == 0 {
		return
	}
	source := fmt.Sprintf("delivery:%s:%d", d.DeliveryID, d.Revision)
	detail := deliveryEventDetail(d, source)
	if d.State == "failed" && keepsFailedText(d) {
		detail["text"] = d.Text
	}
	payload, err := json.Marshal(detail)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = a.agentEvents.AppendAgentEvent(ctx, AgentEvent{Owner: d.Owner, Kind: sessiontools.EventSessionDelivery, SessionID: d.SessionID, DispatcherSession: d.Origin.SessionID, Payload: payload}, deliveryEventDedupe(d.SessionID, source))
	if err == nil {
		a.agentEventWaiters.notify(d.Owner)
	}
}

// acceptInitialDelivery is called only after start authorization and before
// dispatch: the caller has just allocated sid and no session row exists yet.
func (a *App) acceptInitialDelivery(ctx context.Context, owner, machineID, sid, id, text, mentionText, source, requestID string, attachments []wire.DeliverAttachment, origin *wire.DeliveryOrigin, legacy bool, stagedIDs ...string) (sessionDelivery, error) {
	if !sessionMessageValid(text) && !(text == "" && (len(attachments) > 0 || len(stagedIDs) > 0)) || !attachmentsOK(attachments) || id == "" || utf8.RuneCountInString(id) > 160 || strings.ContainsAny(id, "\x00\r\n") {
		return sessionDelivery{}, errors.New("invalid_input")
	}
	recipient, found, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !found || recipient == "" {
		return sessionDelivery{}, errDeliveryUnavailable
	}
	return a.deliveries.create(ctx, sessionDelivery{Owner: owner, Recipient: recipient, SessionID: sid, DeliveryID: id, Text: text, MentionText: mentionText, Source: source, Attachments: attachments, Origin: origin, Initial: true, InitialLegacy: legacy, InitialRequestID: requestID, InitialMachineID: machineID, StagedAttachmentIDs: stagedIDs})
}

func (a *App) initialSessionStarted(machineID, sid string) {
	session, _ := a.sessions.Get(sid)
	if session.Phase == wire.PhasePreparing {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return
	}
	rows, err := a.deliveries.list(ctx, "", sid, true)
	if err != nil {
		unlock()
		return
	}
	for _, d := range rows {
		if !d.Initial {
			continue
		}
		if d.InitialLegacy {
			now := a.deliveries.timeNow().UTC()
			d.State, d.Outcome, d.WrittenAt, d.Via = "done", wire.DeliverWritten, &now, "argv"
			d.Revision++
			if a.deliveries.update(ctx, d, isACPSession(session)) == nil {
				a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: sid, Outcome: d.Outcome})
				a.emitDeliveryEvent(d)
				a.deliveryWake(d)
			}
			unlock()
			return
		}
		unlock()
		if len(d.StagedAttachmentIDs) > 0 && !d.StagedAttachmentsResolved {
			a.launchATInitial(d)
			return
		}
		a.sendSessionDelivery(ctx, d)
		return
	}
	unlock()
}

func (a *App) failInitialStarts(ctx context.Context, machine, request string, cutoff *time.Time) {
	if machine == "" && request == "" && cutoff == nil {
		return
	}
	rows, err := a.deliveries.pendingInitialStarts(ctx, machine, request, cutoff)
	if err != nil {
		return
	}
	for _, candidate := range rows {
		unlock, err := a.deliveryLanes.LockCtx(ctx, candidate.SessionID)
		if err != nil {
			continue
		}
		d, err := a.deliveries.lookup(ctx, candidate.Owner, candidate.SessionID, candidate.DeliveryID)
		if err == nil && d.Initial && deliveryPending(d) {
			if _, started := a.sessions.Get(d.SessionID); !started {
				reason := "session_ended"
				if cutoff != nil {
					reason = "start_timeout"
				}
				d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, reason
				d.Revision++
				if a.deliveries.update(ctx, d) == nil {
					a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
					a.emitDeliveryEvent(d)
					a.deliveryWake(d)
				}
			}
		}
		unlock()
	}
}

// settleLegacyInitial advances argv delivery on a turn start or session end.
func (a *App) settleLegacyInitial(sid string, ended bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return
	}
	defer unlock()
	d, err := a.deliveries.initialForSession(ctx, sid)
	if err != nil {
		return
	}
	for _, d := range []sessionDelivery{d} {
		if !d.Initial || !d.InitialLegacy || d.State != "done" || d.Outcome != wire.DeliverWritten {
			continue
		}
		d.Outcome = wire.DeliverDelivered
		if ended {
			d.Reason = "legacy_unverified"
		}
		d.Revision++
		if changed, err := a.deliveries.refine(ctx, d); err == nil && changed {
			if ended {
				a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, MachineID: d.InitialMachineID, SessionID: sid, Actor: d.Owner, Result: "delivered", Detail: "delivery=" + d.DeliveryID + " reason=legacy_unverified"})
			}
			a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: sid, Outcome: d.Outcome, Reason: publicDeliveryReason(d.Reason)})
			a.emitDeliveryEvent(d)
			a.deliveryWake(d)
		}
	}
}

func legacyInitialPrompt(text string, attachments []wire.DeliverAttachment) string {
	for _, attachment := range attachments {
		if text != "" {
			text += "\n"
		}
		text += attachment.Path
	}
	return text
}

const deliveryReasonPairLost = "pair_lost"

// settleLostDeliveryPairs closes written deliveries whose turn finished more
// than a pairing window ago. The lane lock protects against late receipts.
func (a *App) settleLostDeliveryPairs(ctx context.Context) {
	candidates, err := a.deliveries.lostPairCandidates(ctx, a.deliveries.timeNow().Add(-wire.DeliverPairTimeout))
	if err != nil {
		return
	}
	for _, candidate := range candidates {
		unlock, err := a.deliveryLanes.LockCtx(ctx, candidate.SessionID)
		if err != nil {
			continue
		}
		d, err := a.deliveries.lookup(ctx, candidate.Owner, candidate.SessionID, candidate.DeliveryID)
		if err == nil && d.State == "done" && d.Outcome == wire.DeliverWritten && d.Reason == "" && d.Generation != "" {
			done, found, err := a.sessions.TurnDoneByGeneration(d.SessionID, d.Generation)
			if err == nil && found && !done.At.Add(wire.DeliverPairTimeout).After(a.deliveries.timeNow()) {
				d.Outcome, d.Reason = wire.DeliverNotConfirmed, deliveryReasonPairLost
				d.Revision++
				s, _ := a.sessions.Get(d.SessionID)
				if changed, err := a.deliveries.refine(ctx, d, isACPSession(s)); err == nil && changed {
					a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
					a.emitDeliveryEvent(d)
					a.deliveryWake(d)
				}
			}
		}
		unlock()
	}
}

func (a *App) settleNativeQueueBounds(ctx context.Context) {
	rows, err := a.deliveries.nativeQueued(ctx, a.deliveries.timeNow().Add(-sessionDeliveryReplayWindow))
	if err != nil {
		return
	}
	for _, candidate := range rows {
		unlock, err := a.deliveryLanes.LockCtx(ctx, candidate.SessionID)
		if err != nil {
			continue
		}
		d, err := a.deliveries.lookup(ctx, candidate.Owner, candidate.SessionID, candidate.DeliveryID)
		if err != nil || d.State != "done" || d.Outcome != wire.DeliverWritten || !wire.IsNativeQueuedReason(d.Reason) {
			unlock()
			continue
		}
		reason := ""
		if a.sessionEndedFor(d) {
			reason = "session_ended"
		} else if !a.actionInternalDelivery(d) && a.deliveries.timeNow().Sub(d.CreatedAt) >= sessionDeliveryReplayWindow {
			reason = "timeout"
		}
		if reason != "" {
			d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, reason
			d.Revision++
			if changed, err := a.deliveries.finishWrittenFailure(ctx, d); err == nil && changed {
				if session, ok := a.sessions.Get(d.SessionID); ok && d.Generation != "" && a.sessions.HasUnconsumedTurnGeneration(d.SessionID, d.Generation) {
					a.cancelDeliveryTurn(d, session.MachineID, turnInputUnconfirmedCode, "送达尚未确认，请先核对原屏与送达记录")
				}
				a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason})
				a.emitDeliveryEvent(d)
				a.deliveryWake(d)
			}
		}
		unlock()
	}
}
func (a *App) withdrawSessionDelivery(ctx context.Context, owner, sid, id string) (any, error) {
	if id == "" || strings.ContainsAny(id, "\x00\r\n") {
		return nil, beforeToolEffect(fmt.Errorf("invalid_arguments"))
	}
	unlock, err := a.deliveryLanes.LockCtx(ctx, sid)
	if err != nil {
		return nil, err
	}
	d, err := a.deliveries.lookup(ctx, owner, sid, id)
	if err != nil {
		unlock()
		return nil, beforeToolEffect(fmt.Errorf("not_found"))
	}
	if saved, err := a.savedWithdrawResult(ctx, d, "", ""); err != nil || saved != nil {
		unlock()
		return saved, err
	}
	if d.Reason == "withdrawn" {
		out, err := a.savedWithdrawResult(ctx, d, "withdrawn", "")
		unlock()
		return out, err
	}
	if s, ok := a.sessions.Get(sid); ok && a.inNativeQueue(d, s) && a.sessionSendNowMode(s) == wire.SendNowTerminalQueue {
		// 停在 Claude 排队里：排队里的全部退回待发送，与网页撤回同一条路。
		unlock()
		n, err := a.withdrawNativeQueue(ctx, owner, s)
		if err != nil {
			if err.Error() == "withdraw_too_late" {
				return map[string]any{"status": "withdraw_too_late", "receipt": receiptOf(d)}, nil
			}
			return nil, err
		}
		return map[string]any{"status": "withdrawn", "returnedToStaged": n}, nil
	}
	session, _ := a.sessions.Get(d.SessionID)
	managedWithdraw := a.inNativeQueue(d, session) && a.sessionSendNowMode(session) == wire.SendNowTurnEnd
	writtenWithdraw := managedWithdraw || d.State == "done" && d.Outcome == wire.DeliverWritten && d.WrittenAt != nil && a.deliveries.timeNow().Sub(*d.WrittenAt) >= writtenWithdrawAfter
	if !deliveryPending(d) && !writtenWithdraw {
		unlock()
		status := "already_final"
		if d.Outcome == wire.DeliverWritten {
			// A young written row can become withdrawable later; it is not a final refusal.
			return map[string]any{"status": "withdraw_too_late", "receipt": receiptOf(d)}, nil
		}
		return a.savedWithdrawResult(ctx, d, status, receiptOf(d))
	}
	if d.Attempts == 0 && !writtenWithdraw {
		d.State, d.Outcome, d.Reason = "failed", "failed", "withdrawn"
		d.Revision++
		if err := a.deliveries.update(ctx, d); err != nil {
			unlock()
			return nil, err
		}
		a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: sid, Outcome: d.Outcome, Reason: d.Reason})
		a.emitDeliveryEvent(d)
		a.deliveryWake(d)
		unlock()
		return a.savedWithdrawResult(ctx, d, "withdrawn", "")
	}
	s, found := a.sessions.Get(sid)
	if !found {
		unlock()
		return nil, fmt.Errorf("session_unavailable")
	}
	if d.Reason != "withdraw_requested" {
		d.Reason = "withdraw_requested"
		d.Revision++
		if writtenWithdraw {
			changed, err := a.deliveries.refine(ctx, d, isACPSession(s))
			if err != nil || !changed {
				unlock()
				if err == nil {
					err = fmt.Errorf("withdraw_unconfirmed")
				}
				return nil, err
			}
		} else if err := a.deliveries.update(ctx, d); err != nil {
			unlock()
			return nil, err
		}
	}
	sent := a.sendDeliveryCancel(s, d)
	unlock()
	if !sent {
		return nil, fmt.Errorf("machine_offline")
	}
	d = a.awaitDelivery(ctx, d, deliveryReceiptWait, func(current sessionDelivery) bool {
		return current.Reason != "withdraw_requested" && !deliveryPending(current)
	})
	if d.Reason == "withdrawn" {
		return a.savedWithdrawResult(ctx, d, "withdrawn", "")
	}
	if !deliveryPending(d) && d.Reason != "withdraw_requested" {
		status := "already_final"
		if d.Outcome == wire.DeliverWritten {
			status = "withdraw_too_late"
		}
		return a.savedWithdrawResult(ctx, d, status, receiptOf(d))
	}
	return nil, fmt.Errorf("withdraw_unconfirmed")
}
