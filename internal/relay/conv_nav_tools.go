package relay

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

func (a *App) navToolSnapshot(ctx context.Context, owner string, req wire.ConvSnapshotRequest) (wire.ConvSnapshot, string, string) {
	ctx, cancel := context.WithTimeout(ctx, convAnswerBy)
	defer cancel()
	if snap, stored, code := a.readConversation(ctx, convCaller{actor: owner, mcp: true}, req); stored {
		if code != "" {
			return wire.ConvSnapshot{}, "", recordToolCode(code)
		}
		return snap, "store", ""
	}
	s, live := a.sessions.Get(req.SessionID)
	if live && s.EndedAt == nil {
		if !a.sessionAccessibleTo(owner, req.SessionID) {
			return wire.ConvSnapshot{}, "", wire.HistoryErrNotFound
		}
		if s.Phase == wire.PhasePreparing {
			return wire.ConvSnapshot{}, "", wire.ConvSnapshotDeniedSessionStarting
		}
		if a.daemonLacksConversation(s.MachineID, s.Agent) {
			return wire.ConvSnapshot{}, "", wire.HistoryErrUnsupported
		}
		waiter := newMCPConvWaiter(owner)
		req.RequestID = uuid.NewString()
		go a.requestConversationSnapshot(ctx, s.MachineID, waiter, req)
		select {
		case f := <-waiter.ch:
			if f.Type == wire.TypeConvSnapshot {
				var snap wire.ConvSnapshot
				if f.Decode(&snap) == nil {
					if !snap.Support.Supported {
						return snap, "", wire.HistoryErrUnsupported
					}
					return snap, "live", ""
				}
			}
			if f.Type == wire.TypeConvSnapshotDenied {
				var d wire.ConvSnapshotDenied
				if f.Decode(&d) == nil {
					return wire.ConvSnapshot{}, "", recordToolCode(d.Reason)
				}
			}
		case <-ctx.Done():
			a.dropConvWaiter(waiter)
		}
		return wire.ConvSnapshot{}, "", wire.HistoryErrUnavailable
	}
	snap, code := a.recordSnapshotForTool(ctx, owner, req)
	if code != "" {
		return wire.ConvSnapshot{}, "", code
	}
	return snap, "record", ""
}

func (a *App) navToolRead(ctx context.Context, owner string, p sessionToolArgs) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, convAnswerBy)
	defer cancel()
	if p.SubtaskID != "" {
		return a.navToolSubtask(ctx, owner, p)
	}
	if p.BeforeSeq < 0 || p.AfterSeq < 0 || p.AroundSeq < 0 || (boolInt(p.BeforeSeq > 0)+boolInt(p.AfterSeq > 0)+boolInt(p.AroundSeq > 0)) > 1 {
		return nil, fmt.Errorf("invalid_arguments")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	// An explicit afterSeq=0 reads forward from the start; it means nothing next to another cursor.
	afterSet := p.AfterSeqSet && p.BeforeSeq == 0 && p.AroundSeq == 0
	snap, source, code := a.navToolSnapshot(ctx, owner, wire.ConvSnapshotRequest{SessionID: p.SessionID, BeforeSeq: p.BeforeSeq, AfterSeq: p.AfterSeq, AfterSeqSet: afterSet, AroundSeq: p.AroundSeq, Limit: limit})
	if code != "" {
		return nil, fmt.Errorf("%s", code)
	}
	// 正文里的文件引用交给智能体时改写成可读的引用，并附上这一窗里各文件此刻在不在（对话里的文件卡）。
	out := wire.ConversationRead{SessionID: p.SessionID, Source: source, Items: embedRefsForAgent(snap.Items), OlderSeq: snap.OlderSeq, LastSeq: snap.LastSeq}
	s, live := a.sessions.Get(p.SessionID)
	if source == "store" && live && s.EndedAt == nil {
		out.Support = &snap.Support
		// The daemon's tail holds what the store has not written yet, after every stored item.
		// The newest page reads the whole tail and keeps the newest limit items; a forward page
		// takes from the tail only what the store could not fill; other windows only refresh
		// items they already hold. The merged page never exceeds limit.
		forward := p.AfterSeq > 0 || afterSet
		newest := !forward && p.BeforeSeq == 0 && p.AroundSeq == 0
		extend := newest || forward && !snap.More && len(snap.Items) < limit
		tailAfter, tailWant := int64(0), 1
		switch {
		case newest:
			tailWant = limit
		case extend:
			tailAfter, tailWant = p.AfterSeq, limit-len(snap.Items)
			if n := len(snap.Items); n > 0 {
				tailAfter = max(tailAfter, snap.Items[n-1].Seq)
			}
		}
		tail, unavailable := a.readConversationTail(ctx, owner, s, tailAfter, tailWant, newest)
		if unavailable == "" {
			items := slices.Clone(snap.Items)
			byID := make(map[string]int, len(items))
			for i, item := range items {
				byID[item.ID] = i
			}
			for _, item := range tail.Items {
				if i, found := byID[item.ID]; found {
					if item.Ver >= items[i].Ver {
						items[i] = item
					}
				} else if extend && item.Seq > p.AfterSeq {
					byID[item.ID] = len(items)
					items = append(items, item)
				}
			}
			slices.SortFunc(items, func(a, b wire.ConvItem) int { return cmp.Compare(a.Seq, b.Seq) })
			switch {
			case newest && (len(items) > limit || tail.OlderSeq > 0):
				items = items[max(0, len(items)-limit):]
				out.OlderSeq = items[0].Seq
			case len(items) > limit:
				items = items[:limit]
			}
			snap.Items = items
			out.Items = embedRefsForAgent(items)
			out.LastSeq = max(out.LastSeq, tail.LastSeq)
		}
		out.FileChecks = a.conversationFileChecks(ctx, owner, s.MachineID, s.Workspace, snap.Items)
		return struct {
			wire.ConversationRead
			Turn        *wire.ConvItem `json:"turn,omitempty"`
			Live        *wire.ConvLive `json:"live,omitempty"`
			TailMissing bool           `json:"tailMissing,omitempty"`
		}{out, tail.Turn, tail.Live, unavailable != ""}, nil
	}
	if source == "live" {
		out.Support = &snap.Support
		out.FileChecks = a.conversationFileChecks(ctx, owner, s.MachineID, s.Workspace, snap.Items)
		return out, nil
	}
	out.Record = snap.Record
	if len(conversationFilePaths(snap.Items)) > 0 {
		machineID, root := s.MachineID, s.Workspace
		if !live {
			if rec, _, code := a.recordForActor(ctx, owner, p.SessionID); code == "" && rec != nil {
				machineID, root = rec.MachineID, rec.Workspace
			}
		}
		out.FileChecks = a.conversationFileChecks(ctx, owner, machineID, root, snap.Items)
	}
	c := a.continueCheck(ctx, owner, p.SessionID)
	out.Continue = &c
	return out, nil
}
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
func (a *App) navToolOutline(ctx context.Context, owner string, p sessionToolArgs) (any, error) {
	if p.SinceSeq < 0 {
		return nil, fmt.Errorf("invalid_arguments")
	}
	snap, _, code := a.navToolSnapshot(ctx, owner, wire.ConvSnapshotRequest{SessionID: p.SessionID, IndexOnly: true, IndexSinceSeq: p.SinceSeq})
	if code == wire.HistoryErrUnsupported {
		return nil, fmt.Errorf("outline_unsupported")
	}
	if code != "" {
		return nil, fmt.Errorf("%s", code)
	}
	if !slices.Contains(snap.Support.Features, wire.ConvFeatureNavV1) || snap.Index == nil {
		return nil, fmt.Errorf("outline_unsupported")
	}
	return snap.Index, nil
}

// navToolSubtask 是 read_conversation 带 subtaskId 的分支：走与网页同一条 conv.subtask.request 通道，
// 把子任务的完整过程读给智能体。beforeSeq / limit 作用于子任务过程；与 aroundSeq / afterSeq 互斥。
func (a *App) navToolSubtask(ctx context.Context, owner string, p sessionToolArgs) (any, error) {
	if p.AroundSeq > 0 || p.AfterSeq > 0 || p.BeforeSeq < 0 {
		return nil, fmt.Errorf("invalid_arguments")
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	if _, live := a.sessions.Get(p.SessionID); !live || !a.sessionAccessibleTo(owner, p.SessionID) {
		return nil, fmt.Errorf("%s", wire.HistoryErrNotFound)
	}
	ch := make(chan wire.ConvSubtaskProcess, 1)
	cmd := wire.ConvSubtaskRequest{SessionID: p.SessionID, RequestID: uuid.NewString(), ActionID: p.SubtaskID, BeforeSeq: p.BeforeSeq, Limit: limit}
	if reason := a.startConvSubtask(&convSubtaskFlight{holder: "mcp:" + owner, actor: owner, ch: ch}, cmd); reason != "" {
		return nil, fmt.Errorf("%s", subtaskToolCode(reason))
	}
	timer := time.NewTimer(convEditTimeout)
	defer timer.Stop()
	select {
	case reply := <-ch:
		if !reply.OK {
			return nil, fmt.Errorf("%s", subtaskToolCode(reply.Reason))
		}
		return wire.ConversationSubtaskRead{SessionID: p.SessionID, SubtaskID: p.SubtaskID, Source: "live", Items: embedRefsForAgent(reply.Items), OlderSeq: reply.OlderSeq, LastSeq: reply.LastSeq, HeadOmitted: reply.HeadOmitted}, nil
	case <-timer.C:
	case <-ctx.Done():
	}
	return nil, fmt.Errorf("subtask_unavailable")
}

// subtaskToolCode 把子任务过程的结束码映射成工具错误码；认不出的按「暂时读不到」。
func subtaskToolCode(reason string) string {
	switch reason {
	case wire.ConvSubtaskProcessNotFound:
		return "subtask_not_found"
	case wire.ConvSubtaskProcessOutdated:
		return "machine_outdated"
	case wire.ConvSubtaskProcessEnded:
		return "session_not_running"
	}
	return "subtask_unavailable"
}
