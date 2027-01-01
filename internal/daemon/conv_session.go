package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// ── 会话的对话投影 ────────────────────────────────────────────────────────────
//
// 对话内容只来自智能体自己的原生记录（Claude Code transcript / Codex rollout），由 tailer 读到完整的
// 一行就喂给 internal/convproj。屏幕用于识别等待菜单，以及确认 Claude 在收到停止键后已回到输入框。
//
// 投影不论有没有人在看都在跑：一轮结束要上报 conv.turn（暂存队列靠它出队），格式不符要上报 conv.shape。
// 变化帧（conv.event）只在有观看者时才发，没人看就不占带宽，观看者出现时推一份快照作底。

// convBootstrapTail 是挂上一份已有的大记录文件时，对话投影最多往回读多少字节（更早的历史不进对话页）。
var convBootstrapTail int64 = 32 << 20

// configureConv 在会话创建时为支持对话投影的智能体接线。
func (s *ptySession) configureConv(vendor string, versions ...string) {
	s.convVendor = wire.VendorOf(vendor)
	version := ""
	if len(versions) > 0 {
		version = versions[0]
	}
	if !hasConvProjection(s.convVendor) {
		return
	}
	s.convPairing = convproj.NewPairing()
	if s.sup != nil && s.sup.convLink != nil && isConvIngestVendor(s.convVendor, version) {
		s.convStream = s.sup.convLink.newConvStream(s.sessionID, s.convVendor, version, "", s.workspace)
		if link := s.sup.convLink; s.convStream != nil && isArchivableFileVendor(s.convVendor) {
			s.convStream.reread = func(end wire.ConvIngestEnd) {
				if path, _ := s.convSrcPath.Load().(string); path != "" {
					link.replayEndedConv(s.sessionID, s.convVendor, s.workspace, path, end.EndedAt, end.Complete)
				}
			}
		}
	}
	options := convproj.Options{
		SessionID:  s.sessionID,
		Version:    version,
		Cwd:        s.workspace,
		Vendor:     agentRows[s.convVendor].conv.projection,
		ReportFrom: time.Now().UnixMilli(),
		Mask:       convMaskBeforeClip,
		Sink:       s.onConvDelta,
		TurnSink:   s.onConvTurn,
		PromptSink: func(promptID string, atMs int64) {
			// codex 的原生开轮只认官方接口的 turn/started（codex_thread_state.go），不从记录推断。
			if s.sup != nil && s.codexProto.Load() == nil {
				go s.sup.openNativeTurn(s.sessionID, promptID, atMs, "transcript")
			}
		},
		UserFactSink: func(facts []convproj.UserFact) {
			if s.sup == nil {
				return
			}
			for _, fact := range facts {
				switch fact.Kind {
				case convproj.UserFactPrompt, convproj.UserFactCompact:
					s.sup.confirmEnterTurn(s.sessionID)
				case convproj.UserFactLocalCommand:
					s.sup.recordLocalCommand(s.sessionID, fact.AtMs)
				}
			}
		},
		PermissionSink: func(mode string) {
			if s.sup != nil && carrierExact(s.convVendor) == carrierClaudeTx {
				s.sup.observeClaudePermission(s.sessionID, mode, 0)
			}
		},
		ModelErrorSink: s.onConvModelError,
		ShapeSink:      s.onConvShape,
		SubtaskSink:    s.onConvSubtasks,
		PairSink:       func(e convproj.PairEvent) { s.pairNote(e.DeliveryID, e.Kind) },
		LateApprovalResultSink: func(menuID string) {
			if s.sup != nil && s.sup.log != nil {
				s.sup.log.Info("已结束的审批卡收到迟到结果，终态不变", zap.String("session", s.sessionID), zap.String("menu", menuID))
			}
		},
		Pairing: s.convPairing,
		Ledger:  newConvFileLedger(s.sessionID, convLedgerLogger(s.sup)),
	}
	s.convStream.options(&options)
	s.convProj = convproj.New(options)
	s.pairer = convPairer{s: s}
	if configure := convConfigureFor(s.convVendor); configure != nil {
		configure(s, version)
	}
}

// expectInitialPrompt 把「云鸢替用户送入的首条 prompt」登记成待配对：它不走送达事务（随 argv 或开局敲进终端），
// 记录里读到那一条输入时按登记的类别认成云鸢送的话，并落配对账本——重启 / 重放后不会变回用户气泡。
// 类别不认识、或没有类别（用户自己写的首条）就不登记。
func (s *ptySession) expectInitialPrompt(prompt, class string) {
	if !isKiteInitialClass(class) {
		return
	}
	if s.convPairing == nil || strings.TrimSpace(prompt) == "" {
		return
	}
	// 不带路径与偏移：首条 prompt 是这个会话记录里最早的输入，只按文字配。
	s.convPairing.Expect(convproj.Delivery{ID: "start:" + s.sessionID, Text: prompt, Sender: wire.ConvSender{Kind: wire.ConvSenderSystem, Class: class}})
}

// isKiteInitialClass：这类首条 prompt 是云鸢替用户送入的话。
func isKiteInitialClass(class string) bool {
	switch class {
	case wire.ConvClassResume, wire.ConvClassDispatch, wire.ConvClassHandoff:
		return true
	}
	return false
}

// convPairer 把送达事务的「待配对」登记交给对话投影：气泡里的文字与附件从这里取，配对进展由 PairSink 回到 pairNote。
type convPairer struct{ s *ptySession }

func (c convPairer) Expect(e pairExpectation) {
	pr := c.s.convPairing
	if pr == nil {
		return
	}
	// 记录文件此刻的字节数就是配对的起点：此后读到的人类来源输入才可能是这一条。
	path, _ := c.s.convSrcPath.Load().(string)
	var off int64
	if path != "" {
		if st, err := os.Stat(path); err == nil {
			off = st.Size()
		}
	}
	since := e.Since
	if since.IsZero() {
		since = time.Now()
	}
	pr.Expect(convproj.Delivery{ID: e.ID, Text: e.Text, Images: e.Images, Attachments: e.Attachments, Sender: e.Sender, Path: path, Offset: off, At: since.UnixMilli()})
}

func (c convPairer) ExpectInterject(e pairExpectation) {
	if pr := c.s.convPairing; pr != nil {
		pr.ExpectInterject(convproj.Delivery{ID: e.ID, Text: e.Text, Sender: e.Sender})
	}
}

func (c convPairer) Forget(id string) {
	if c.s.convPairing != nil {
		c.s.convPairing.Forget(id)
	}
}

// Keep the shared convEditSource emitter signature for PTY and ACP sessions.
func (s *ptySession) emitConvFrame(t wire.Type, v any) {
	s.emitConvFrameWithStatus(t, v)
}

func (s *ptySession) emitConvFrameWithStatus(t wire.Type, v any) emitTiming {
	start := time.Now()
	f, err := wire.NewFrame(t, v)
	marshal := time.Since(start)
	if err != nil || s.sup == nil || s.sup.emit == nil {
		return emitTiming{status: -1, marshal: marshal}
	}
	if t == wire.TypeConvSnapshot && s.sup.emitTimed != nil {
		timing := s.sup.emitSnapshot(f, secretExitScreen)
		timing.marshal = marshal
		s.sup.runtimeCheck.convFrames.Add(1)
		s.sup.runtimeCheck.convBytes.Add(int64(timing.bytes))
		return timing
	}
	start = time.Now()
	f = secretEgressFrame(f, secretExitScreen)
	guard := time.Since(start)
	bytes := len(f.Payload)
	s.sup.runtimeCheck.convFrames.Add(1)
	s.sup.runtimeCheck.convBytes.Add(int64(bytes))
	s.sup.emit(f)
	return emitTiming{bytes: bytes, status: -1, guard: guard, marshal: marshal}
}

func (s *ptySession) onConvDelta(d wire.ConvDelta) {
	s.noteConvImages(d.Item)
	if s.convWatched.Load() || d.Item != nil && d.Item.Kind == wire.ConvKindWaiting {
		s.emitConvFrame(wire.TypeConvEvent, d)
	}
}

// maybeSettleStop 只接受写入停止键之后的屏幕，且每次上弦只收束一次。
func (s *ptySession) maybeSettleStop(data []byte) {
	arm := s.stopArm.Load()
	if arm == nil || s.closed.Load() || uint64(s.seq.Load()) <= arm.seq || !claudeInputReady(splitVisibleLines(data)) {
		return
	}
	if _, menu := s.detectEmitMenu(data); menu {
		return
	}
	if s.stopArm.CompareAndSwap(arm, nil) {
		s.convProj.InterruptAtPrompt(arm.turnID, time.Now().UnixMilli())
	}
}

// onConvTurn 不论有没有观看者都上报。
func (s *ptySession) onConvTurn(t wire.ConvTurn) {
	if t.State == wire.ConvTurnRunning && s.sup != nil {
		s.sup.confirmEnterTurn(s.sessionID)
	}
	if arm := s.stopArm.Load(); arm != nil && (t.State != wire.ConvTurnRunning || t.TurnID != arm.turnID) {
		s.stopArm.CompareAndSwap(arm, nil)
	}
	last := t
	s.lastConvTurn.Store(&last)
	s.emitConvFrame(wire.TypeConvTurn, t)
	s.reportConvInterrupted(t)
}

// reportConvInterrupted 把用户按 Esc（或网页上的「停止」）打断的那一轮收束成「这一轮结束了（已中断）」。
// 被打断时 Claude Code 不触发 Stop 钩子，唯一的原生证据是记录里的打断标记
// （「[Request interrupted by user…]」）；不报的话 relay 会一直以为
// 这一轮还在跑，之后的输入全被挡在门外。投影只报现场发生的轮（历史与重放不报），code 用 cancelled：
// 与 ACP 的中断同一口径，没有摘要也就不发「完成」提醒。
func (s *ptySession) reportConvInterrupted(t wire.ConvTurn) {
	if t.State != wire.ConvTurnInterrupted || s.sup == nil {
		return
	}
	prefix := convInterruptPrefix(s.convVendor)
	if prefix == "" {
		// codex 的打断由官方接口的 turn/completed{interrupted} 报出（codex_thread_state.go），不从记录推断。
		return
	}
	key := t.TurnKey
	if key == "" {
		key = t.TurnID
	}
	if key == "" {
		return
	}
	// The marker's own time, not the time it was processed: the next prompt may sit in the same
	// batch of records and must count as later than this interruption.
	observedAt := t.At
	if observedAt <= 0 {
		observedAt = time.Now().UnixMilli()
	}
	s.sup.reportTUITurnDone(s.sessionID, s.convVendor, tuiCompletionRecord{
		Outcome: "completed", EventID: prefix + key, StableID: true, Code: "cancelled",
		ObservedAtMs: observedAt,
	})
}

func (s *ptySession) onConvModelError(e convproj.ModelError) {
	if s.sup == nil || carrierExact(s.convVendor) != carrierClaudeTx || e.TurnKey == "" {
		return
	}
	stop := classifyModelStop(s.convVendor, modelStopRaw{
		Native: e.Native, Message: e.Message, At: time.UnixMilli(e.At).UTC().Format(time.RFC3339Nano),
	})
	s.sup.reportTUITurnDone(s.sessionID, s.convVendor, tuiCompletionRecord{
		Outcome: "completed", EventID: "claude-apierror:" + e.TurnKey, StableID: true,
		PromptID: e.PromptID, Code: "completed", ModelStop: &stop, ObservedAtMs: e.At,
	})
}

func (s *ptySession) onConvShape(c wire.ConvShape) {
	if s.sup != nil {
		s.sup.noteConvShape(c)
		return
	}
	s.emitConvFrame(wire.TypeConvShape, c)
}

// queueConvLine 把读到的一行记录排进待投影队列（tail 读到的一整块先全部排进来，再 flushConvLines 一次投完）。行的底层缓冲读完这一块就会被复用，所以这里拷贝。
// 瘦身过的行（Slim 非 nil）照常排进来，并记一条日志。
func (s *ptySession) queueConvLine(l nativeLine) {
	if s.convProj == nil {
		return
	}
	if l.Slim != nil {
		path, _ := s.convSrcPath.Load().(string)
		logNativeSlim(s.nativeLog(), s.sessionID, path, l)
	}
	line := l.Data
	s.convFeedMu.Lock()
	native := convproj.Line{Data: append([]byte(nil), line...), Off: l.Start, End: l.End, Slim: l.Slim}
	if s.convStream != nil {
		if agentRows[s.convVendor].conv.subtaskTail.ordinal {
			if ord, ok := rolloutOrdinal(line); ok {
				native.Ordinal, native.Anchor = ord, strconv.FormatInt(ord, 10)
			}
		} else {
			var head struct {
				UUID string `json:"uuid"`
			}
			if json.Unmarshal(line, &head) == nil {
				native.Anchor = head.UUID
			}
		}
	}
	s.convPending = append(s.convPending, native)
	s.convFeedMu.Unlock()
}

// flushConvLines 一次加锁投影队列里的整块记录（同一帧里正式行与进行中层一起发，块内同一条目只发最终态）。
// 正式态落后于进行中态的那一行起会暂缓到下一块（Claude ≤ 2 s、Codex ≤ 300 ms）；force 用于进程退出，不再等。
func (s *ptySession) flushConvLines(force bool) {
	if s.convProj == nil {
		return
	}
	s.convFeedMu.Lock()
	if len(s.convPending) == 0 {
		s.convFeedMu.Unlock()
		return
	}
	now := time.Now().UnixMilli()
	var n int
	if force {
		n = s.convProj.FeedBatchNoDefer(s.convPending, now) // 不再等，但时钟照走真实时间
	} else {
		n = s.convProj.FeedBatch(s.convPending, now)
	}
	rest := s.convPending[n:]
	if len(rest) == 0 {
		s.convPending = nil
	} else {
		s.convPending = append([]convproj.Line(nil), rest...)
	}
	s.convFeedMu.Unlock()
	// 确认框可能比记录先出现：记录读到了，补开那张还没放出来的卡。
	s.syncConvWaiting()
}

// observeTool 收一条 Claude 执行钩子（经本机 socket）。新开的工具延迟一小会儿才露面，到点补一次时钟。
func (s *ptySession) observeTool(sig convproj.ToolSignal) {
	s.wakeup.observe(sig)
	if sig.Event == convproj.ToolPre && carrierExact(s.convVendor) == carrierClaudeTx && s.sup != nil {
		go s.sup.openNativeTurn(s.sessionID, sig.PromptID, sig.ObservedAt, "tool")
	}
	if s.convProj == nil {
		return
	}
	s.convProj.ObserveTool(sig)
	if carrierExact(s.convVendor) == carrierClaudeTx {
		path, _ := s.convSrcPath.Load().(string)
		if path == "" {
			// Wake the existing tail owner; never perform filesystem work or
			// acquire a panel/feed lock on the hook's receive path.
			select {
			case s.claudeTranscriptWake <- struct{}{}:
			default:
			}
		}
	}
	if sig.Event == convproj.ToolPre {
		// poll-ok: 钩子事件（ObserveTool）是主信号；这里只是新条目 150 ms 发布延迟到点的一次补时钟，不是轮询
		time.AfterFunc((time.Duration(convproj.LivePublishDelay)+20)*time.Millisecond, func() { s.convProj.LiveTick(time.Now().UnixMilli()) })
	}
	s.syncConvWaiting()
}

// observeToolSignal 把钩子信号交给对应会话。会话不在、不是 Claude 的真 TUI 会话就丢。
func (p *ProcSupervisor) observeToolSignal(sessionID string, sig convproj.ToolSignal) {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	if s, ok := sess.(*ptySession); ok && carrierExact(s.convVendor) == carrierClaudeTx {
		// poll-ok: 钩子事件是主信号；observeTool 内只有 150 ms 发布延迟到点的一次补时钟
		s.observeTool(sig)
	}
}

// convCatchUp 标记 tailer 正在补读挂上之前就已在文件里的历史：期间不发变化帧，补完推一份快照。
func (s *ptySession) convCatchUp(on bool) {
	if s.convProj == nil {
		return
	}
	if !on {
		s.flushConvLines(true) // 补读历史不暂缓
		s.convRebuildSettled()
		s.convStream.markCaughtUp()
	}
	s.convProj.Muted(on)
	if !on {
		s.convProj.FlushUnknown()
		s.noteSnapshotImages()
		if s.convWatched.Load() {
			s.emitConvSnapshot(wire.ConvSnapshotRequest{SessionID: s.sessionID})
		}
	}
}

// convRebuild 整体重建：记录文件被换掉或 Codex 回滚出了新文件时，清空旧内容、换新纪元，
// 把「沿用的历史 + 新文件」重新喂一遍。重放期间不上报一轮（历史上的轮早已报过），读完调 convReplayDone。
func (s *ptySession) convRebuild() {
	if s.convProj == nil {
		return
	}
	s.convFeedMu.Lock()
	s.convPending = nil
	s.convStream.sealGeneration()
	s.convProj.Reset("")
	if s.convPairing != nil {
		s.convPairing.Rebuilt()
	}
	s.convFeedMu.Unlock()
	s.convProj.Muted(true)
	s.convProj.Replaying(true)
}

func (s *ptySession) convRebuildSettled() {
	if s.convProj != nil {
		s.convProj.SettleRebuild()
	}
}

// convReplayDone 结束重放：此后读到的新记录照常上报一轮。进程停下、收尾不再等读取器之后不恢复（见 finishRecords）。
func (s *ptySession) convReplayDone() {
	if s.convProj != nil && !s.panelSealed.Load() {
		s.convProj.Replaying(false)
		s.noteSnapshotImages()
	}
}

// convDropped 记一行整条没进对话：进对话诊断（kite_get_session 的 conversationDiagnostics），并写日志。
func (s *ptySession) convDropped(d nativeDrop) {
	if s == nil {
		return
	}
	path, _ := s.convSrcPath.Load().(string)
	logNativeDrop(s.nativeLog(), s.sessionID, path, d)
	if s.convProj != nil {
		s.convProj.NoteDropped(d.Drop)
	}
}

// nativeLog 是读取器记日志用的 logger（测试与孤儿收尾里的会话没有 supervisor 时为 nil，日志函数自己判空）。
func (s *ptySession) nativeLog() *zap.Logger {
	if s == nil || s.sup == nil {
		return nil
	}
	return s.sup.log
}

// convSource 告诉投影现在读的是哪份记录文件（送达配对的偏移只在同一份文件里可比）。
func (s *ptySession) convSource(path string) {
	s.convSrcPath.Store(path)
	if s.convProj != nil {
		s.convProj.SetSource(path)
	}
}

func (s *ptySession) applyConvResync(tail *nativeTail) bool {
	state := s.convStream.takeResync()
	if state == nil {
		return false
	}
	cursor := wire.ConvCursor{Gen: state.Gen}
	if state.Cursor != nil {
		cursor = *state.Cursor
	}
	matches := cursor.File >= 0 && cursor.File < len(cursor.Files) && cursor.Files[cursor.File] == filepath.Base(tail.path)
	if matches && cursor.Anchor != "" {
		var err error
		matches, err = convAnchorMatches(tail.path, s.convVendor, cursor)
		if err != nil {
			s.convStream.restoreResync(state)
			return false
		}
	}
	if !matches {
		if state.Cursor != nil {
			s.convStream.beginResync()
			s.convProj.Seed(state.MaxSeq, wire.ConvCursor{Gen: state.Gen}, state.Committed)
			s.convStream.finishResync(*state)
			s.convRebuild()
			s.convSource(tail.path)
			*tail = nativeTail{path: tail.path}
			return true
		}
		cursor.Files = []string{filepath.Base(tail.path)}
	}
	s.convFeedMu.Lock()
	s.convPending = nil
	s.convStream.beginResync()
	s.convProj.Seed(state.MaxSeq, cursor, state.Committed)
	s.convFeedMu.Unlock()
	*tail = nativeTail{path: tail.path, offset: cursor.ReadOff}
	if state.Cursor == nil && state.State == "backfilling" {
		if size, ok := tail.size(claudeTodoReadTimeout); ok && size > convBackfillTail {
			tail.offset, tail.align = size-convBackfillTail, true
			s.convStream.markIncomplete(tail.path, "head_skipped") // C1
		}
	}
	s.convStream.finishResync(*state)
	return true
}

func convAnchorMatches(path, vendor string, cursor wire.ConvCursor) (bool, error) {
	// 与读取器同一套拆行（超长行瘦身后照样能读出 uuid / ordinal）；偏移就是游标的原偏移。
	tail := nativeTail{path: path, offset: cursor.ReadOff}
	var first *nativeLine
	dropped := false
	sink := nativeSink{
		line: func(l nativeLine) {
			if first == nil && !dropped {
				l.Data = bytes.Clone(l.Data)
				first = &l
			}
		},
		drop: func(nativeDrop) {
			if first == nil {
				dropped = true
			}
		},
	}
	for first == nil && !dropped {
		size, ok := tail.size(claudeTodoReadTimeout)
		if !ok {
			return false, errConvAnchorUnreadable
		}
		if tail.offset >= size {
			if len(tail.partial) > 0 || tail.slimming {
				return false, errConvAnchorUnreadable // 第一行还没写完：下次再核
			}
			return false, nil
		}
		chunk, ok, rewound := tail.readChunk(claudeTailLimits)
		if !ok {
			return false, errConvAnchorUnreadable
		}
		if rewound || len(chunk) == 0 {
			return false, nil
		}
		tail.splitLines(chunk, sink)
	}
	if first == nil {
		return false, nil // 第一行整条读不出：锚点对不上，按已有逻辑重新回填
	}
	if agentRows[vendor].conv.subtaskTail.ordinal {
		ordinal, ok := rolloutOrdinal(first.Data)
		return ok && strconv.FormatInt(ordinal, 10) == cursor.Anchor, nil
	}
	var head struct {
		UUID string `json:"uuid"`
	}
	return json.Unmarshal(first.Data, &head) == nil && head.UUID == cursor.Anchor, nil
}

var errConvAnchorUnreadable = errors.New("native record temporarily unreadable")

func (s *ptySession) conversationSnapshot(req wire.ConvSnapshotRequest) wire.ConvSnapshot {
	route, through := s.convStream.tailRoute(req)
	return s.conversationSnapshotAt(req, route, through)
}

// conversationSnapshotAt 按已经定好的去向取快照：走尾页时不再白算一次整窗。
func (s *ptySession) conversationSnapshotAt(req wire.ConvSnapshotRequest, route tailAnswer, through int64) wire.ConvSnapshot {
	if s.convProj == nil {
		return wire.ConvSnapshot{
			SessionID: s.sessionID, RequestID: req.RequestID, Items: []wire.ConvItem{},
			Support: convproj.VendorSupport(s.convVendor, ""),
		}
	}
	if st := s.openCodeConv; st != nil {
		st.mu.Lock()
		retry := !st.ready && !st.loading && st.native != ""
		native := st.native
		st.mu.Unlock()
		if retry {
			s.acceptOpenCodeConv(native, nil, true)
		}
	}
	var snap wire.ConvSnapshot
	if route == tailPage {
		snap = s.convProj.TailSnapshot(req, through)
	} else {
		snap = s.convProj.Snapshot(req)
	}
	// A terminal-side resume need not create a rollout bearing this process's
	// origin. Until an exact native identity supplies readable history, expose
	// that fact to both Web and MCP instead of returning a silent empty page.
	source, _ := s.convSrcPath.Load().(string)
	if s.resumed && resumeHistoryGap(s.convVendor) && snap.Support.Supported && len(snap.Items) == 0 && (snap.LastSeq == 0 || source == "") {
		snap.Support.Reason = wire.ConvReasonNativeHistoryUnavailable
	}
	return snap
}

func (s *ptySession) emitConvSnapshot(req wire.ConvSnapshotRequest) {
	route, through := s.convStream.tailRoute(req)
	if route == tailBusy {
		if f, ok := snapshotBusyFrame(req); ok && s.sup != nil && s.sup.emit != nil {
			s.sup.emit(f)
			return
		}
	}
	t0 := time.Now()
	snap := s.conversationSnapshotAt(req, route, through)
	t1 := time.Now()
	timing := s.emitConvFrameWithStatus(wire.TypeConvSnapshot, snap)
	if s.sup != nil {
		logConvSnapshot(s.sup.log, s.sessionID, req, snap, t1.Sub(t0), time.Since(t1), timing)
	}
}

func logConvSnapshot(log *zap.Logger, session string, req wire.ConvSnapshotRequest, snap wire.ConvSnapshot, build, send time.Duration, timing emitTiming) {
	if log == nil || build+send <= 300*time.Millisecond && timing.status != 2 {
		return
	}
	kind := "latest"
	switch {
	case req.AroundSeq != 0:
		kind = "around"
	case req.BeforeSeq != 0:
		kind = "before"
	case req.AfterSeq != 0 || req.AfterSeqSet:
		kind = "after"
	case req.Tail:
		kind = "tail"
	}
	log.Warn("对话快照偏慢", zap.String("session", session), zap.Int("items", len(snap.Items)),
		zap.String("kind", kind), zap.Bool("withIndex", snap.Index != nil || req.Index || req.IndexOnly),
		zap.Int("bytes", timing.bytes), zap.Int64("buildMs", build.Milliseconds()), zap.Int64("sendMs", send.Milliseconds()),
		zap.Bool("sendBelowMillisecond", send.Milliseconds() == 0), zap.Int("status", timing.status),
		zap.Int64("marshalMs", timing.marshal.Milliseconds()), zap.Int64("guardMs", timing.guard.Milliseconds()),
		zap.Int64("queueMs", timing.queue.Milliseconds()))
}

// setConvViewers 记「有人在看对话页」。false→true 推一份快照作底，之后的变化帧才接得上。
func (s *ptySession) setConvViewers(on bool) {
	s.convMu.Lock()
	s.convViewers = on
	s.syncConvWatchedLocked()
	s.convMu.Unlock()
}

func (s *ptySession) syncConvWatchedLocked() {
	on := s.convViewers || s.convSubscriptions > 0
	if s.convWatched.Swap(on) != on && on {
		_, stored := s.convStream.active()
		s.emitConvSnapshot(wire.ConvSnapshotRequest{SessionID: s.sessionID, Tail: stored})
	}
}

func (s *ptySession) setConvAudience(p *ProcSupervisor, cmd wire.SessionViewers) {
	s.convRelayMu.Lock()
	defer s.convRelayMu.Unlock()
	if cmd.HasConversationSubscriber && s.convRelayStop == nil {
		s.convRelayStop, _ = p.SubscribeConversation(s.sessionID)
	}
	s.setConvViewers(cmd.HasConversationViewer)
	if !cmd.HasConversationSubscriber && s.convRelayStop != nil {
		stop := s.convRelayStop
		s.convRelayStop = nil
		stop()
	}
}

// SubscribeConversation is a scoped in-process MCP reader lease. Closing a Web
// viewer cannot disable it, and closing the lease twice is harmless.
func (p *ProcSupervisor) SubscribeConversation(sessionID string) (func(), bool) {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	if _, isDSH := sess.(*acpSession); isDSH {
		return func() {}, true // DSH 的对话投影本来就一直在发，不分有没有人在看
	}
	s, ok := sess.(*ptySession)
	if !ok {
		return nil, false
	}
	s.convMu.Lock()
	s.convSubscriptions++
	s.syncConvWatchedLocked()
	s.convMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.convMu.Lock()
			defer s.convMu.Unlock()
			s.convSubscriptions--
			s.syncConvWatchedLocked()
		})
	}, true
}

// SnapshotConv 回应 relay 转来的取快照请求。
func (p *ProcSupervisor) SnapshotConv(cmd wire.ConvSnapshotRequest) {
	p.mu.Lock()
	sess := p.sessions[cmd.SessionID]
	p.mu.Unlock()
	if ds, ok := sess.(*acpSession); ok {
		var complete bool
		cmd, complete = ds.restoreParts.add(cmd)
		if !complete {
			return
		}
		ds.emitConvSnapshot(cmd)
		ds.emitWaitSnapshot()
		return
	}
	if s, ok := sess.(*ptySession); ok {
		s.emitConvSnapshot(cmd)
		return
	}
	// 没有编号或编号超长的请求对不回发起方，不回。
	if p.emit != nil && cmd.RequestID != "" && len(cmd.RequestID) <= 128 {
		if f, err := wire.NewFrame(wire.TypeConvSnapshotDenied, wire.ConvSnapshotDenied{
			SessionID: cmd.SessionID, RequestID: cmd.RequestID, Reason: wire.ConvSnapshotDeniedSessionGone,
		}); err == nil {
			p.emit(f)
		}
	}
}

// ConversationSnapshot is the one reusable read entry for Web and MCP. Reading
// never changes subscriber state.
func (p *ProcSupervisor) ConversationSnapshot(sessionID string) (wire.ConvSnapshot, bool) {
	p.mu.Lock()
	sess := p.sessions[sessionID]
	p.mu.Unlock()
	if ds, isDSH := sess.(*acpSession); isDSH {
		return ds.snapshotDSH(wire.ConvSnapshotRequest{SessionID: sessionID}), true
	}
	s, ok := sess.(*ptySession)
	if !ok {
		return wire.ConvSnapshot{}, false
	}
	return s.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: sessionID}), true
}

func (s *ptySession) EditPatch(actionID string, index int) (path, patch, reason string) {
	if s.convProj == nil {
		return "", "", wire.ConvEditUnavailable
	}
	return s.convProj.EditPatch(actionID, index)
}

// convProcessExited 进程没了：开着的轮记为已结束，还在跑的动作记为未知，等待卡撤回。
func (s *ptySession) convProcessExited() {
	s.dropSubtaskProcs()   // 对话不在进行：子任务过程不再可读，缓存的投影一并清掉
	s.flushConvLines(true) // 暂缓着的最后几行不再等
	if s.convProj != nil {
		if !s.openCodeRebuildPending() {
			s.convRebuildSettled()
		}
		s.convProj.ProcessExited(time.Now().UnixMilli())
	}
}

// convLedgerLogger 取 supervisor 的日志器；没有（测试里单独建的会话）就不打日志。
func convLedgerLogger(sup *ProcSupervisor) *zap.Logger {
	if sup == nil || sup.log == nil {
		return nil
	}
	return sup.log
}
