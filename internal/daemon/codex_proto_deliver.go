package daemon

// codex_proto_deliver.go —— codex 对话的四种发送方式 ↔ 协议调用（规格 YN）。
//
//	普通发送（空闲）          turn/start{clientUserMessageId=送达编号}          → delivered
//	普通发送（daemon 判忙）   握手段回 waiting_turn，relay 轮末重新握手          → 留在对话排队条
//	带轮次标记却撞上 codex 忙 thread/queue/add（竞态窗口进智能体自己的排队）→ written/native_queued
//	立即发送（Join+NativeQueue） turn/steer{expectedTurnId}；轮已结束 turn/start → delivered
//	MCP 插话（Join）          turn/steer{expectedTurnId}；轮已结束回 waiting_turn，relay 重新握手
//	强制送达（force_queued）  turn/interrupt → 等 interrupted → queue/delete + turn/start（codexForceQueued）
//	撤回                      thread/queue/delete
//
// 送达的判据只有一个：item/completed{userMessage.clientId == 送达编号}。不比回显、不看屏幕。
// 正文以 JSON 字符串原样交给 codex：不分片、不走括号粘贴、不经过输入框。

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const (
	codexDeliveryVia = "appserver"
	// codexForceStopWait：强制送达打断当前一轮后，最多等这么久看到 interrupted（规格）。
	codexForceStopWait = 5 * time.Second
)

func (p *ProcSupervisor) codexProtoOf(ps *ptySession) *codexProtoSession {
	if ps == nil {
		return nil
	}
	return ps.codexProto.Load()
}

// codexUserInput 把正文与附件拼成协议输入：一条消息一个 text part；图片用 localImage，其余文件仍按
// 「附件：路径」写进正文，保证 codex 读到的内容与现在一致。
// codexPairExpect 登记一条待认领的送达。图片作为 localImage 交给 codex，其余附件是正文里的路径行。
func codexPairExpect(ps *ptySession, cmd wire.TermDeliver) {
	spec := attachmentSpecFor("codex")
	images, _ := spec.split(cmd.Attachments)
	ps.pairExpect(cmd, spec, len(images), nil)
}

func codexUserInput(text string, atts []wire.DeliverAttachment, workspace string) []map[string]any {
	spec := attachmentSpecFor("codex")
	images, files := spec.split(atts)
	input := []map[string]any{}
	if body := spec.body(text, files); body != "" {
		input = append(input, map[string]any{"type": "text", "text": body})
	}
	for _, img := range images {
		path := img.Path
		if !filepath.IsAbs(path) && workspace != "" {
			path = filepath.Join(workspace, path)
		}
		input = append(input, map[string]any{"type": "localImage", "path": path})
	}
	return input
}

// deliverCodexProtoLocked 是 deliverOnce 的 codex 分支。调用方持 ps.deliveryMu，账本已做完去重：
// at 指向本编号已有的等待条目（-1 = 还没有）。
func (p *ProcSupervisor) deliverCodexProtoLocked(ps *ptySession, cs *codexProtoSession, cmd wire.TermDeliver, ledger *deliveryLedger, at int, hash string, save func() error, admitted []func()) wire.TermDelivered {
	res := wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Generation: cmd.Generation, Via: codexDeliveryVia}
	wait := func(reason string) wire.TermDelivered {
		res.Outcome, res.Reason = wire.DeliverWaiting, reason
		if cmd.Guard != nil && cmd.Guard.NoWait {
			res.Outcome = wire.DeliverFailed
		}
		return res
	}
	if cmd.Kind == wire.DeliverKindCommand {
		return p.deliverCodexCommandLocked(ps, cmd, ledger, at, hash, save)
	}
	if cmd.Guard != nil && cmd.Guard.NoInputAfter != "" {
		cutoff, err := time.Parse(time.RFC3339Nano, cmd.Guard.NoInputAfter)
		if err != nil || ps.lastInputNano.Load() > cutoff.UnixNano() || cs.nativeTurnAfter(cutoff) {
			res.Outcome, res.Reason = wire.DeliverFailed, wire.DeliverReasonGuardInput
			return res
		}
	}

	cs.mu.Lock()
	phase, busy, blocked, turnID, queueAPI := cs.phase, cs.busyLocked(), cs.blockedTool, cs.turnID, cs.queueAPI
	cs.mu.Unlock()
	switch phase {
	case codexPhaseStarting, codexPhaseDisconnected:
		return wait(wire.WaitStart)
	case codexPhaseClosed:
		res.Outcome, res.Reason = wire.DeliverFailed, "ended"
		return res
	}
	if blocked != "" && !cmd.Join {
		return wait(wire.WaitAnswer) // 停在授权 / 提问上：先让用户在终端里答完
	}

	// 握手段（不带轮次标记）：只回「能不能开新一轮」。daemon 判忙而 relay 判闲时回 waiting_turn，
	// relay 轮末照常重新握手（规格）；忙时可能被 relay 转成「立即发送」的那几类照常回 ready。
	if cmd.Generation == "" && !cmd.Join {
		if busy && !cmd.NativeQueue && cmd.WhenBusy != "interject" {
			return wait(wire.WaitTurn)
		}
		res.Outcome = wire.DeliverReady
		return res
	}

	input := codexUserInput(cmd.Text, cmd.Attachments, ps.workspace)
	if len(input) == 0 {
		res.Outcome, res.Reason = wire.DeliverFailed, "invalid_text"
		return res
	}
	entry, ok := p.codexLedgerEntryLocked(cmd, ledger, at, hash, save)
	if !ok {
		res.Outcome, res.Reason = wire.DeliverFailed, "ledger_unavailable"
		return res
	}
	// 送出前登记：对话投影读到记录里 client_id 等于这个编号的那条，就按这里的原文、附件与发送者显示
	// （internal/convproj/codex.go）。一个字都没交给 codex 的结局撤掉登记。
	codexPairExpect(ps, cmd)
	finish := func(out wire.TermDelivered) wire.TermDelivered {
		if out.Outcome == wire.DeliverWaiting || out.Outcome == wire.DeliverReady || out.NotSubmitted {
			ps.pairForget(cmd.DeliveryID)
		}
		e := &ledger.Entries[entry]
		if out.Outcome == wire.DeliverWaiting || out.Outcome == wire.DeliverReady {
			e.Stage, e.Outcome, e.Reason = "waiting", out.Outcome, out.Reason
		} else if advanceDelivery(e, out.Outcome, out.Reason, p.deliveryTime(), out.Outcome == wire.DeliverDelivered) {
			e.Stage, e.Text, e.TerminalAt, e.Via = "entered", "", p.deliveryTime(), codexDeliveryVia
			if out.NotSubmitted {
				e.Text = cmd.Text // 根本没发出去：原文留在账本里，网页可「再发一次 / 放回输入框」
			}
		}
		if save() != nil {
			return wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Outcome: wire.DeliverFailed, Reason: "ledger_unavailable"}
		}
		logDeliveryStep(p.log, "write finished", cmd.SessionID, cmd.DeliveryID, zap.String("outcome", out.Outcome), zap.String("reason", out.Reason), zap.String("via", codexDeliveryVia))
		return out
	}

	sendNow := cmd.Join && cmd.NativeQueue
	switch {
	case sendNow:
		// 立即发送并进当前这一轮；轮刚结束则按普通发送开新一轮，不进入任何排队。
		if busy && turnID != "" {
			out := p.codexSteer(cs, cmd, input, turnID, res)
			if out.Outcome != wire.DeliverWaiting || out.Reason != wire.WaitTurn {
				return finish(out)
			}
		}

	case cmd.Join:
		// MCP 插话：并进当前这一轮。轮已结束就回 waiting_turn，relay 丢掉借来的轮次标记重新握手，只送一次。
		if !busy || turnID == "" {
			return finish(wait(wire.WaitTurn))
		}
		return finish(p.codexSteer(cs, cmd, input, turnID, res))
	}

	// 带轮次标记的普通发送：锁内原子复核（规格）。忙时 turn/start 会被并进当前这一轮，
	// 因此遇忙时将普通发送放入 Codex 队列，由下一轮单独接收。relay 使用同样的规则。
	cs.mu.Lock()
	if cs.busyLocked() && !sendNow {
		cs.mu.Unlock()
		if queueAPI != 1 {
			return finish(wait(wire.WaitTurn))
		}
		for _, fn := range admitted {
			fn()
		}
		return finish(p.codexQueueAdd(cs, cmd, input, res))
	}
	cs.submitting++
	threadID := cs.threadID
	cs.mu.Unlock()
	// 轮次标记先落进仲裁器，turn/started 到达时被吸收为 relay 的这一轮，不再另开原生轮。
	for _, fn := range admitted {
		fn()
	}
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		return cs.call(p.ctx, "turn/start", map[string]any{"threadId": threadID, "input": input, "clientUserMessageId": cmd.DeliveryID}, nil)
	})
	if err != nil {
		cs.mu.Lock()
		if cs.submitting > 0 {
			cs.submitting--
		}
		cs.broadcastLocked()
		cs.mu.Unlock()
		return finish(codexSendFailure(res, err, cs.seenClient(cmd.DeliveryID)))
	}
	return finish(p.awaitCodexReceipt(cs, cmd, res))
}

// codexSendFailure：请求根本没写出去（连接已断）→ failed + notSubmitted；写出去了但没等到回包 →
// not_confirmed（codex 可能已经收下，不重发），迟到的 clientId 仍会补成已送达。
func codexSendFailure(res wire.TermDelivered, err error, seen bool) wire.TermDelivered {
	if seen {
		res.Outcome, res.Reason = wire.DeliverDelivered, ""
		return res
	}
	var rpcErr *codexRPCError
	switch {
	case errors.As(err, &rpcErr):
		res.Outcome, res.Reason, res.NotSubmitted = wire.DeliverFailed, wire.DeliverReasonAgentError, true
	case errors.Is(err, errCodexRequestNotSent):
		res.Outcome, res.Reason, res.NotSubmitted = wire.DeliverFailed, wire.DeliverReasonNotSent, true
	default:
		res.Outcome, res.Reason = wire.DeliverNotConfirmed, "restart"
	}
	return res
}

// awaitCodexReceipt 等这条的 userMessage 出现在 codex 的记录里（turn/start 之后通常几毫秒）。
func (p *ProcSupervisor) awaitCodexReceipt(cs *codexProtoSession, cmd wire.TermDeliver, res wire.TermDelivered) wire.TermDelivered {
	ctx, cancel := context.WithTimeout(p.ctx, wire.DeliverPairTimeout)
	defer cancel()
	if cs.waitFor(ctx, func() bool { _, ok := cs.seen[cmd.DeliveryID]; return ok }) {
		res.Outcome, res.Reason = wire.DeliverDelivered, ""
		return res
	}
	// 回包已经说收下了、记录里却迟迟没有：如实记「没确认」，迟到的 clientId 由 noteUserMessage 补成已送达。
	cs.mu.Lock()
	cs.queued[cmd.DeliveryID] = codexQueued{generation: cmd.Generation}
	cs.mu.Unlock()
	res.Outcome, res.Reason = wire.DeliverNotConfirmed, ""
	return res
}

func (p *ProcSupervisor) codexQueueAdd(cs *codexProtoSession, cmd wire.TermDeliver, input []map[string]any, res wire.TermDelivered) wire.TermDelivered {
	var out struct {
		QueuedSubmission struct {
			ID string `json:"id"`
		} `json:"queuedSubmission"`
	}
	cs.mu.Lock()
	threadID := cs.threadID
	// 先登记再发：codex 刚好变闲时会立即开一轮，userMessage 可能先于回包到达。
	cs.queued[cmd.DeliveryID] = codexQueued{generation: cmd.Generation}
	cs.mu.Unlock()
	err := cs.call(p.ctx, "thread/queue/add", map[string]any{"threadId": threadID, "input": input, "clientUserMessageId": cmd.DeliveryID}, &out)
	cs.mu.Lock()
	_, stillQueued := cs.queued[cmd.DeliveryID]
	_, seen := cs.seen[cmd.DeliveryID]
	if err != nil && !seen {
		delete(cs.queued, cmd.DeliveryID)
	} else if stillQueued {
		cs.queued[cmd.DeliveryID] = codexQueued{submissionID: out.QueuedSubmission.ID, generation: cmd.Generation}
	}
	cs.mu.Unlock()
	if err != nil {
		return codexSendFailure(res, err, seen)
	}
	if seen {
		res.Outcome, res.Reason = wire.DeliverDelivered, ""
		return res
	}
	res.Outcome, res.Reason = wire.DeliverWritten, "native_queued"
	return res
}

func (p *ProcSupervisor) codexSteer(cs *codexProtoSession, cmd wire.TermDeliver, input []map[string]any, turnID string, res wire.TermDelivered) wire.TermDelivered {
	cs.mu.Lock()
	threadID := cs.threadID
	cs.mu.Unlock()
	err := cs.call(p.ctx, "turn/steer", map[string]any{"threadId": threadID, "expectedTurnId": turnID, "input": input, "clientUserMessageId": cmd.DeliveryID}, nil)
	if codexRPCErrorCode(err) == codexRPCInvalidRequest {
		// 轮刚结束（或已换成新的一轮）：一个字都没送，relay 重新握手后按当时的状态发（规格 F5）。
		res.Outcome, res.Reason = wire.DeliverWaiting, wire.WaitTurn
		return res
	}
	if err != nil {
		return codexSendFailure(res, err, cs.seenClient(cmd.DeliveryID))
	}
	return p.awaitCodexReceipt(cs, cmd, res)
}

// codexLedgerEntryLocked 给这次送达占一条账本记录（已有等待条目就复用），返回下标。
func (p *ProcSupervisor) codexLedgerEntryLocked(cmd wire.TermDeliver, ledger *deliveryLedger, at int, hash string, save func() error) (int, bool) {
	if at < 0 {
		if len(ledger.Entries) >= deliveryLedgerMaxEntries || len(ledger.Tombstones) >= 5000 {
			return -1, false
		}
		ledger.Entries = append(ledger.Entries, newDeliveryEntry(cmd, hash, p.deliveryTime()))
		at = len(ledger.Entries) - 1
	} else {
		ledger.Entries[at].Stage, ledger.Entries[at].Outcome = "writing", ""
		ledger.Entries[at].Generation = cmd.Generation
	}
	if save() != nil {
		return -1, false
	}
	return at, true
}

// deliverCodexCommandLocked：斜杠命令不开轮（/plan 切到计划模式），照旧交给终端处理。
func (p *ProcSupervisor) deliverCodexCommandLocked(ps *ptySession, cmd wire.TermDeliver, ledger *deliveryLedger, at int, hash string, save func() error) wire.TermDelivered {
	res := wire.TermDelivered{SessionID: cmd.SessionID, DeliveryID: cmd.DeliveryID, Via: "command"}
	entry, ok := p.codexLedgerEntryLocked(cmd, ledger, at, hash, save)
	if !ok {
		res.Outcome, res.Reason = wire.DeliverFailed, "ledger_unavailable"
		return res
	}
	text := strings.TrimSpace(cmd.Text)
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error { return ps.WriteInput([]byte(text + "\r")) })
	e := &ledger.Entries[entry]
	if err != nil {
		res.Outcome, res.Reason, res.NotSubmitted = wire.DeliverFailed, "paste_failed", true
	} else {
		res.Outcome = wire.DeliverDelivered
	}
	advanceDelivery(e, res.Outcome, res.Reason, p.deliveryTime(), res.Outcome == wire.DeliverDelivered)
	e.Stage, e.Text, e.TerminalAt, e.Via = "entered", "", p.deliveryTime(), "command"
	if save() != nil {
		res.Outcome, res.Reason = wire.DeliverFailed, "ledger_unavailable"
	}
	return res
}

func (s *codexProtoSession) seenClient(clientID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[clientID]
	return ok
}

// nativeTurnAfter：cutoff 之后 codex 是否开过不是云鸢发起的一轮（终端里打字）。供无人值守续接的输入守卫用。
func (s *codexProtoSession) nativeTurnAfter(cutoff time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastNativeAt.After(cutoff)
}

// codexQueuedSubmission 是 thread/queue/list 的一项。
type codexQueuedSubmission struct {
	ID                  string           `json:"id"`
	ClientUserMessageID string           `json:"clientUserMessageId"`
	Input               []map[string]any `json:"input"`
}

func (s *codexProtoSession) listQueue(ctx context.Context) ([]codexQueuedSubmission, error) {
	s.mu.Lock()
	threadID := s.threadID
	s.mu.Unlock()
	var out struct {
		Data []codexQueuedSubmission `json:"data"`
	}
	if err := s.call(ctx, "thread/queue/list", map[string]any{"threadId": threadID}, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// codexForceQueued 是协议会话上的「强制送达」：打断当前一轮，等它停下，把 codex 排队里的第一条
// 单独送成下一轮；其余条目原样留在排队里，这一轮正常结束后按顺序发出（规格、F6）。
// 排队条里的消息不经这里：打断后的轮末事件照常把它们发出。
func (p *ProcSupervisor) codexForceQueued(ps *ptySession, cs *codexProtoSession) {
	ctx, cancel := context.WithTimeout(p.ctx, codexForceStopWait+2*codexAppServerCallTimeout)
	defer cancel()
	cs.mu.Lock()
	threadID, turnID := cs.threadID, cs.turnID
	cs.mu.Unlock()
	if turnID != "" {
		if err := cs.call(ctx, "turn/interrupt", map[string]any{"threadId": threadID, "turnId": turnID}, nil); err != nil && codexRPCErrorCode(err) != codexRPCInvalidRequest {
			p.log.Warn("codex 强制送达：打断失败", zap.String("session", ps.sessionID), zap.Error(err))
			p.codexMarkForceNotStopped(ps, cs)
			return
		}
		stopCtx, stopCancel := cs.forceStopContext(ctx)
		stopped := cs.waitFor(stopCtx, func() bool { return cs.lastTurnEnd == turnID })
		stopCancel()
		if !stopped {
			p.codexMarkForceNotStopped(ps, cs)
			return
		}
	}
	items, err := cs.listQueue(ctx)
	if err != nil || len(items) == 0 {
		return
	}
	first := items[0]
	var deleted struct {
		Deleted bool `json:"deleted"`
	}
	if err := cs.call(ctx, "thread/queue/delete", map[string]any{"threadId": threadID, "queuedSubmissionId": first.ID}, &deleted); err != nil || !deleted.Deleted {
		return // 已经被 codex 取走：它自己会发出，不重复
	}
	err = p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		return cs.call(ctx, "turn/start", map[string]any{"threadId": threadID, "input": first.Input, "clientUserMessageId": first.ClientUserMessageID}, nil)
	})
	if err != nil {
		p.log.Warn("codex 强制送达：送出失败，放回排队", zap.String("session", ps.sessionID), zap.Error(err))
		_ = cs.call(ctx, "thread/queue/add", map[string]any{"threadId": threadID, "input": first.Input, "clientUserMessageId": first.ClientUserMessageID}, nil)
	}
}

// codexMarkForceNotStopped：打断没停下来，排队里的云鸢送达保持排队，原因改成 force_not_stopped。
func (p *ProcSupervisor) codexMarkForceNotStopped(ps *ptySession, cs *codexProtoSession) {
	cs.mu.Lock()
	queued := make(map[string]codexQueued, len(cs.queued))
	for id, q := range cs.queued {
		queued[id] = q
	}
	cs.mu.Unlock()
	for id, q := range queued {
		if p.settleDelivery(ps, id, wire.DeliverWritten, wire.DeliverReasonForceNotStopped) {
			p.emitDeliveryResult(wire.TermDelivered{SessionID: ps.sessionID, DeliveryID: id, Generation: q.generation, Outcome: wire.DeliverWritten, Reason: wire.DeliverReasonForceNotStopped, Via: codexDeliveryVia})
		}
	}
}

// codexWithdrawQueue 撤回 codex 排队里的云鸢送达（thread/queue/delete），本地结案为「已撤回」。
func (p *ProcSupervisor) codexWithdrawQueue(ps *ptySession, cs *codexProtoSession, cmd wire.TermQueueWithdraw) wire.TermQueueWithdrawResult {
	res := wire.TermQueueWithdrawResult{SessionID: cmd.SessionID, RequestID: cmd.RequestID, Outcome: wire.QueueWithdrawUnavailable}
	ctx, cancel := context.WithTimeout(p.ctx, 2*codexAppServerCallTimeout)
	defer cancel()
	cs.mu.Lock()
	threadID, queueAPI := cs.threadID, cs.queueAPI
	cs.mu.Unlock()
	if queueAPI != 1 {
		res.Reason = wire.QueueWithdrawUnsupported
		return res
	}
	items, err := cs.listQueue(ctx)
	if err != nil {
		return res
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	dir := p.deliveryDir(ps.sessionID)
	ledger, lerr := loadDeliveryLedger(dir)
	for _, it := range items {
		cs.mu.Lock()
		_, ours := cs.queued[it.ClientUserMessageID]
		cs.mu.Unlock()
		if !ours {
			continue // 不是云鸢送的（终端里排的）：不替用户撤
		}
		var deleted struct {
			Deleted bool `json:"deleted"`
		}
		if cs.call(ctx, "thread/queue/delete", map[string]any{"threadId": threadID, "queuedSubmissionId": it.ID}, &deleted) != nil || !deleted.Deleted {
			continue
		}
		cs.mu.Lock()
		delete(cs.queued, it.ClientUserMessageID)
		cs.mu.Unlock()
		text := ""
		for _, part := range it.Input {
			if t, _ := part["text"].(string); t != "" {
				text = t
				break
			}
		}
		res.Items = append(res.Items, wire.TermQueueWithdrawItem{DeliveryID: it.ClientUserMessageID, Text: text})
		res.Withdrawn = append(res.Withdrawn, it.ClientUserMessageID)
		if lerr == nil {
			ledger.advance(it.ClientUserMessageID, wire.DeliverFailed, "withdrawn", p.deliveryTime(), false)
		}
	}
	if lerr == nil && len(res.Withdrawn) > 0 {
		_ = saveDeliveryLedger(dir, ledger)
	}
	if len(res.Withdrawn) == 0 {
		res.Reason = wire.QueueWithdrawNothing
		return res
	}
	res.Outcome, res.InputCleared = wire.QueueWithdrawn, true
	return res
}

// deliverCodexInitialPrompt 是老式首条任务（起会话时只带正文、没有送达编号）的 codex 送法：线程起好、
// 空闲后发出。
func (p *ProcSupervisor) deliverCodexInitialPrompt(ps *ptySession, cs *codexProtoSession, text string) {
	ctx, cancel := context.WithTimeout(p.ctx, initialPromptMaxWait)
	defer cancel()
	if !cs.waitFor(ctx, func() bool { return cs.phase == codexPhaseIdle && cs.submitting == 0 }) {
		p.emitSessionError(ps.sessionID, "initial_prompt_failed", agenttext.T(agenttext.ZH, "codex.initial.not_ready", nil), "")
		return
	}
	// 编号与 expectInitialPrompt 登记的一致：续接、派活、交接的首条在对话里按云鸢送来的话显示。
	if err := p.codexPromptTurn(ps, cs, text, "start:"+ps.sessionID); err != nil {
		p.log.Warn("codex 首条任务发送失败", zap.String("session", ps.sessionID), zap.Error(err))
		p.emitSessionError(ps.sessionID, "initial_prompt_failed", agenttext.T(agenttext.ZH, "codex.initial.failed", agenttext.P{"error": err.Error()}), "")
	}
}

// codexPromptTurn 是没有送达编号的整条输入（老式首条任务、session.prompt 帧）的 codex 送法：空闲时
// turn/start 开新一轮，忙时进 codex 自己的排队，轮末单独发出——与从前敲进终端时 codex 的行为一致，
// 只是不再经过输入框。持送达锁直到这一轮开起来，期间到的普通发送按忙处理，不会被并进同一轮。
func (p *ProcSupervisor) codexPromptTurn(ps *ptySession, cs *codexProtoSession, text, clientID string) error {
	input := codexUserInput(text, nil, ps.workspace)
	if len(input) == 0 {
		return errors.New("invalid_text")
	}
	ps.deliveryMu.Lock()
	defer ps.deliveryMu.Unlock()
	cs.mu.Lock()
	threadID, busy, queueAPI := cs.threadID, cs.busyLocked(), cs.queueAPI
	if !busy {
		cs.submitting++
	}
	cs.mu.Unlock()
	params := map[string]any{"threadId": threadID, "input": input}
	if clientID != "" {
		params["clientUserMessageId"] = clientID
	}
	if busy {
		if queueAPI != 1 {
			return errors.New("codex is busy")
		}
		return cs.call(p.ctx, "thread/queue/add", params, nil)
	}
	err := p.withTUIInputEpoch(ps.sessionID, ps, func() error {
		return cs.call(p.ctx, "turn/start", params, nil)
	})
	if err != nil {
		cs.mu.Lock()
		if cs.submitting > 0 {
			cs.submitting--
		}
		cs.broadcastLocked()
		cs.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithTimeout(p.ctx, wire.DeliverPairTimeout)
	defer cancel()
	_ = cs.waitFor(ctx, func() bool { return cs.submitting == 0 })
	return nil
}
