package relay

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

// 读会话内容的 MCP 工具给智能体看的「对话」部分：当前这一轮，以及记录里还没写下的进行中工具。
// 数据取自 daemon 的同一份对话投影（与网页同一个 rev）；等待方是这一次调用自己，走与网页相同的在途表与限流。

const sessionToolConvWait = 3 * time.Second

// conversationUnavailable 的取值（码，不是文案）。
const (
	convUnavailableTimeout     = "timeout"
	convUnavailableOffline     = "offline"
	convUnavailableUnsupported = "unsupported"
	convUnavailableDenied      = "denied"
)

func convUnavailableCode(reason string) string {
	switch reason {
	case wire.ConvSnapshotDeniedMachineOffline, wire.ConvSnapshotDeniedSessionGone:
		return convUnavailableOffline
	case wire.ConvSnapshotDeniedUnsupported:
		return convUnavailableUnsupported
	}
	return convUnavailableDenied
}

// readSessionToolConversation 返回 (conversation, 取不到的码)；二者必有其一。
func (a *App) readSessionToolConversation(ctx context.Context, owner string, s Session) (map[string]any, string) {
	snap, unavailable := a.readConversationTail(ctx, owner, s)
	if unavailable != "" {
		return nil, unavailable
	}
	return conversationView(snap), ""
}

func (a *App) readConversationTail(ctx context.Context, owner string, s Session) (wire.ConvSnapshot, string) {
	if a.daemonLacksConversation(s.MachineID, s.Agent) {
		return wire.ConvSnapshot{}, convUnavailableUnsupported
	}
	waiter := newMCPConvWaiter(owner)
	a.requestConversationSnapshot(s.MachineID, waiter, wire.ConvSnapshotRequest{SessionID: s.ID, RequestID: uuid.NewString(), TurnOnly: true, Tail: true})
	timer := time.NewTimer(sessionToolConvWait)
	defer timer.Stop()
	select {
	case f := <-waiter.ch:
		switch f.Type {
		case wire.TypeConvSnapshot:
			var snap wire.ConvSnapshot
			if f.Decode(&snap) != nil {
				return wire.ConvSnapshot{}, convUnavailableDenied
			}
			if !snap.Support.Supported {
				return wire.ConvSnapshot{}, convUnavailableUnsupported
			}
			return snap, ""
		case wire.TypeConvSnapshotDenied:
			var d wire.ConvSnapshotDenied
			if f.Decode(&d) != nil {
				return wire.ConvSnapshot{}, convUnavailableDenied
			}
			return wire.ConvSnapshot{}, convUnavailableCode(d.Reason)
		}
		return wire.ConvSnapshot{}, convUnavailableDenied
	case <-timer.C:
		a.dropConvWaiter(waiter)
		return wire.ConvSnapshot{}, convUnavailableTimeout
	case <-ctx.Done():
		a.dropConvWaiter(waiter)
		return wire.ConvSnapshot{}, convUnavailableTimeout
	}
}

// conversationView 的字段一一取自同一份快照，不另算。
func conversationView(snap wire.ConvSnapshot) map[string]any {
	out := map[string]any{"source": "native_record", "rev": snap.Rev, "complete": false}
	if snap.Turn != nil {
		out["turn"] = map[string]any{"id": snap.Turn.ID, "state": snap.Turn.State, "startedAt": snap.Turn.StartedAt}
	}
	live := map[string]any{"actions": []any{}}
	if snap.Live != nil {
		actions := make([]any, 0, len(snap.Live.Actions))
		for _, a := range snap.Live.Actions {
			actions = append(actions, map[string]any{
				"id": a.ID, "tool": a.Tool, "kind": a.ActionKind, "state": a.State,
				"startedAt": a.StartedAt, "endedAt": a.EndedAt, "summary": a.Summary,
			})
		}
		live["actions"] = actions
		live["turnId"] = snap.Live.TurnID
		if snap.Live.OutputSince > 0 {
			live["outputSince"], live["outputSource"] = snap.Live.OutputSince, snap.Live.OutputSource
		}
	}
	out["live"] = live
	return out
}
