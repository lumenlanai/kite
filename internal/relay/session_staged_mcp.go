package relay

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 忙时暂存的 MCP 面：界面上能做的，智能体用这七个工具加 send_session_message 的 waitTurnEnd 都能做，
// 改的是同一份列表（同一个 rev、同一套权限），都经 stagedDo。
// 被拒不是调用失败：回 {ok:false, reason, list}，list 是最新的，智能体读了再改。

// readStagedList 是 list_staged_messages。
func (a *App) readStagedList(ctx context.Context, s Session) (any, error) {
	out, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpExpire}, nil)
	if err != nil {
		return nil, errDeliveryUnavailable
	}
	return map[string]any{"ok": true, "sessionId": s.ID, "list": a.stagedView(s.ID, out.List), "source": "relay_staged"}, nil
}

func stagedToolRejected(a *App, sid string, out stagedq.Outcome) map[string]any {
	return map[string]any{"ok": false, "reason": out.Reason, "message": stagedReasonMessage(out.Reason), "sessionId": sid, "list": a.stagedView(sid, out.List)}
}

// executeStagedTool 是改列表的六个工具。调用方已核过会话归属。
func (a *App) executeStagedTool(ctx context.Context, owner string, s Session, method string, p sessionToolArgs) (any, error) {
	if !a.memberControlAllowed(ctx, s) {
		return nil, beforeToolEffect(errors.New("not_dispatcher"))
	}
	if !a.activeSessionExecutionAllowed(owner, s.ID, "session.mcp") {
		return nil, beforeToolEffect(errors.New("execution_denied"))
	}
	if p.Rev == nil {
		return nil, beforeToolEffect(errors.New("invalid_arguments"))
	}
	op := stagedq.Op{Rev: p.Rev, ID: p.MessageID}
	switch method {
	case sessiontools.EditStaged:
		if p.MessageID == "" || !stagedTextOK(p.Text, nil) || strings.TrimSpace(p.Text) == "" {
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
		if a.checkMentionTokens(owner, p.Text) != nil { // 占位指向的电脑不是本账号的：写入前拒绝
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
		op.Kind, op.Text = stagedq.OpEditDirect, strings.ReplaceAll(p.Text, "\r\n", "\n")
	case sessiontools.DeleteStaged:
		switch {
		case p.All && p.MessageID == "":
			op.Kind = stagedq.OpRemoveAll
		case !p.All && p.MessageID != "":
			op.Kind = stagedq.OpRemove
		default:
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
	case sessiontools.SendStagedNow:
		if p.MessageID == "" {
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
		if !s.Running || !a.hub.DaemonOnline(s.MachineID) {
			return nil, beforeToolEffect(errors.New("session_unavailable"))
		}
		op.Kind = stagedq.OpInsertNow
	case sessiontools.MergeStaged:
		if len(p.MessageIDs) < 2 {
			return nil, beforeToolEffect(errors.New("invalid_arguments"))
		}
		return a.mergeStagedTool(ctx, owner, s, p)
	case sessiontools.UndoStagedMerge:
		op.Kind = stagedq.OpUndoMerge
	case sessiontools.ResumeStaged:
		if !s.Running || !a.hub.DaemonOnline(s.MachineID) {
			return nil, beforeToolEffect(errors.New("session_unavailable"))
		}
		op.Kind = stagedq.OpResumeAuto
	default:
		return nil, errors.New("unknown_tool")
	}
	out, err := a.stagedDo(ctx, s.ID, op, a.stagedCallerOrigin(ctx))
	if err != nil {
		return nil, errDeliveryUnavailable
	}
	if !out.OK {
		return stagedToolRejected(a, s.ID, out), nil
	}
	res := map[string]any{"ok": true, "sessionId": s.ID, "list": a.stagedView(s.ID, out.List)}
	if len(out.Sends) > 0 {
		id := out.Sends[len(out.Sends)-1].ID
		res["sent"], res["deliveryId"] = id, id
		d, err := a.deliveries.lookup(ctx, owner, s.ID, id)
		if err != nil {
			return nil, errDeliveryUnavailable
		}
		d = a.awaitDeliveryReceipt(ctx, d)
		receipt := receiptOf(d)
		status := "sending"
		switch receipt {
		case "committed", "delivered":
			status = "written"
		case "queued", "not_confirmed", "failed":
			status = receipt
		}
		res["status"], res["receipt"] = status, receipt
		if d.Reason != "" {
			res["reason"] = d.Reason
		}
		if until := a.queuedUntilOf(d, s); until != "" {
			res["queuedUntil"] = until
		}
		if status == "written" || status == "queued" {
			loc := a.accountAgentLocale(owner)
			if sender, _ := dispatcherFromContext(ctx); sender != "" {
				loc = a.agentLocaleOf(sender)
			}
			res["note"] = agenttext.T(loc, "staged.send_now.note", nil)
		}
	}
	return res, nil
}

// mergeStagedTool：preview=true 只回合并后的样子；否则真合，idempotencyKey 决定合出来那条的编号。
func (a *App) mergeStagedTool(ctx context.Context, owner string, s Session, p sessionToolArgs) (any, error) {
	cur, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpExpire}, nil)
	if err != nil {
		return nil, errDeliveryUnavailable
	}
	if *p.Rev != cur.List.Rev {
		return map[string]any{"ok": false, "reason": wire.StagedStale, "sessionId": s.ID, "list": a.stagedView(s.ID, cur.List)}, nil
	}
	m, ok := stagedq.MergePreview(cur.List, p.MessageIDs)
	if !ok {
		r := stagedq.Merge(cur.List, cur.List.Rev, p.MessageIDs, "\x00preview")
		return map[string]any{"ok": false, "reason": r.Reason, "message": stagedReasonMessage(r.Reason), "sessionId": s.ID, "list": a.stagedView(s.ID, cur.List)}, nil
	}
	if !(sessionMessageValid(m.Text) || m.Text == "" && len(m.Attachments) > 0) {
		return nil, errors.New("invalid_arguments")
	}
	view := a.stagedView(s.ID, stagedq.List{Items: []stagedq.Message{m}}).Items[0]
	if p.Preview {
		return map[string]any{"ok": true, "preview": view, "sessionId": s.ID, "list": a.stagedView(s.ID, cur.List)}, nil
	}
	newID := sessionCommandID(owner, "merge\x00"+p.Key)
	out, err := a.stagedDo(ctx, s.ID, stagedq.Op{Kind: stagedq.OpMerge, Rev: p.Rev, IDs: p.MessageIDs, NewID: newID}, nil)
	if err != nil {
		return nil, errDeliveryUnavailable
	}
	if !out.OK {
		return stagedToolRejected(a, s.ID, out), nil
	}
	return map[string]any{"ok": true, "merged": newID, "sessionId": s.ID, "list": a.stagedView(s.ID, out.List)}, nil
}

// stagedCallerOrigin：智能体发起的改动，送达结果只回给它自己的会话，不弹给用户（I36）。
func (a *App) stagedCallerOrigin(ctx context.Context) *wire.DeliveryOrigin {
	if bySession, _ := dispatcherFromContext(ctx); bySession != "" {
		return &wire.DeliveryOrigin{Kind: wire.OriginSession, SessionID: bySession}
	}
	return &wire.DeliveryOrigin{Kind: wire.OriginSession}
}

// mcpStageForTurnEnd 是 send_session_message / send_session_input 的 waitTurnEnd：对方正在跑一轮就存进它的暂存列表、
// 排到队尾，回执是「已暂存（第 n 条）」；对方空着（或这条早已送出）就回 handled=false，由调用方照常立即送。
//
// source 记在暂存条目上，送出时原样带进送达记录：send_session_message 是 "mcp"（占位在送出时展开），
// send_session_input 是 stagedSourceMCPInput（它不认占位，正文原样写进终端）。
func (a *App) mcpStageForTurnEnd(ctx context.Context, owner string, s Session, id, text, source string, explicitInterject bool) (any, bool, error) {
	if !sessionMessageValid(text) || id == "" {
		return nil, true, errors.New("invalid_input")
	}
	m := stagedq.Message{ID: id, Text: text, At: a.staged.nowMs(), Owner: owner, Source: source, ExpandMentions: source != stagedSourceMCPInput}
	m.From, _ = dispatcherFromContext(ctx)
	out, staged, err := a.admitQueuedSend(ctx, s.ID, nil, m, !explicitInterject, a.stagedCallerOrigin(ctx))
	if err != nil {
		return nil, true, errDeliveryUnavailable
	}
	if !staged {
		return nil, false, nil
	}
	if !out.OK {
		return map[string]any{"receipt": "failed", "reason": out.Reason, "message": stagedReasonMessage(out.Reason), "sessionId": s.ID, "deliveryId": id, "list": a.stagedView(s.ID, out.List)}, true, nil
	}
	pos := slices.IndexFunc(out.List.Items, func(x stagedq.Message) bool { return x.ID == id })
	if pos < 0 {
		return nil, false, nil // 同一条早已送出：走直发，按同一个编号拿回它的送达记录
	}
	loc := a.accountAgentLocale(owner)
	if m.From != "" {
		loc = a.agentLocaleOf(m.From)
	}
	noteKey := "staged.receipt.note_auto"
	if out.List.Mode == wire.StagedModeHeld {
		// 列表停着（续上、被停下、撤回放回之后）：这条不会自动送出，回执照实说。
		noteKey = "staged.receipt.note_held"
	}
	view := a.stagedView(s.ID, out.List)
	params := agenttext.P{"position": pos + 1}
	if view.WaitFor == "update" && out.List.Mode == wire.StagedModeAuto {
		noteKey = "staged.receipt.note_update"
		params["t"] = time.UnixMilli(view.UpdateUntil).UTC().Format(time.RFC3339)
	}
	note := agenttext.T(loc, noteKey, params)
	return map[string]any{"receipt": "staged", "sessionId": s.ID, "deliveryId": id, "whenBusy": "queue", "position": pos + 1, "count": len(out.List.Items), "rev": out.List.Rev,
		"mode": out.List.Mode, "note": note, "list": view}, true, nil
}
