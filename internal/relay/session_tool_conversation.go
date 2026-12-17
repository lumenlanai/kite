package relay

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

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
	snap, unavailable := a.readConversationTail(ctx, owner, s, 0, 1, false)
	if unavailable != "" {
		return nil, unavailable
	}
	return conversationView(snap), ""
}

// convTailMaxFrames bounds how many daemon tail frames one read follows.
const convTailMaxFrames = 64

// readConversationTail reads the part of a live session that the store has not written
// yet: items after `after` (and after what is stored). One daemon frame carries at most
// its own item and byte budget, and More continues from its last item. The read stops
// once `want` items arrived; with all set it reads to the end and keeps the newest
// `want`, setting OlderSeq when it dropped older ones. Turn and live view come from the
// first frame.
func (a *App) readConversationTail(ctx context.Context, owner string, s Session, after int64, want int, all bool) (wire.ConvSnapshot, string) {
	if a.daemonLacksConversation(s.MachineID, s.Agent) {
		return wire.ConvSnapshot{}, convUnavailableUnsupported
	}
	want = max(want, 1)
	var out wire.ConvSnapshot
	for frame := 0; ; frame++ {
		limit := want - len(out.Items)
		if all {
			limit = 0 // the daemon's own per-frame cap
		}
		snap, unavailable := a.readConversationTailFrame(ctx, owner, s, after, limit)
		if unavailable != "" {
			return wire.ConvSnapshot{}, unavailable
		}
		if frame == 0 {
			out = snap
			out.Items = nil
		} else {
			out.LastSeq = max(out.LastSeq, snap.LastSeq)
		}
		out.Items = append(out.Items, snap.Items...)
		if all && len(out.Items) > want {
			out.Items = slices.Clone(out.Items[len(out.Items)-want:])
			out.OlderSeq = out.Items[0].Seq
		}
		if !snap.More || len(snap.Items) == 0 || !all && len(out.Items) >= want {
			out.More = snap.More
			return out, ""
		}
		if frame+1 >= convTailMaxFrames {
			a.log.Warn("对话尾部续取达到上限，只读到这里", zap.String("session", s.ID), zap.Int("frames", frame+1))
			out.More = true
			return out, ""
		}
		after = snap.Items[len(snap.Items)-1].Seq
	}
}

func (a *App) readConversationTailFrame(ctx context.Context, owner string, s Session, after int64, limit int) (wire.ConvSnapshot, string) {
	ctx, cancel := context.WithTimeout(ctx, convAnswerBy)
	defer cancel()
	started := time.Now()
	defer func() { a.convStats.read("daemon", "tail", time.Since(started)) }()
	waiter := newMCPConvWaiter(owner)
	go a.requestConversationSnapshot(ctx, s.MachineID, waiter, wire.ConvSnapshotRequest{SessionID: s.ID, RequestID: uuid.NewString(), TurnOnly: true, Tail: true, AfterSeq: after, Limit: limit})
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
