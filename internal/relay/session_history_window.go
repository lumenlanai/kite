package relay

import (
	"encoding/json"
	"slices"

	"github.com/lumenlanai/kite/wire"
)

const (
	historyWindowDefaultFrames = 128
	historyWindowMaxFrames     = 256
	historyWindowDefaultBytes  = 128 << 10
	// historyWindowMinBytes 给空窗口 + 游标/省略计数留出固定响应空间。客户端若报
	// 比它更小的正值会被钳到此值；否则 relay 无法回任何合法信封，web 的单飞会
	// 永久卡住。它仍远低于 256KiB 硬顶。
	historyWindowMinBytes = 1 << 10
	// historyWindowHardBytes 限的是最终 websocket TextMessage 的完整 JSON 字节数，
	// 不是内帧 payload 的估算值。任何 history.window 都不得超过此顶。
	historyWindowHardBytes = 256 << 10
)

// sendHistoryWindow 只向原请求连接回一个批量信封。会话存在性 + owner/scope
// 可见性在取数前守门，越权与不存在统一静默丢弃，不泄漏会话 ID 是否存在。
func (a *App) sendHistoryWindow(c *wsConn, f wire.Frame) {
	var req wire.SessionHistoryWindowRequest
	if f.Decode(&req) != nil || req.SessionID == "" {
		return
	}
	if _, ok := a.sessions.Get(req.SessionID); !ok || !a.webSessionVisible(c.actor, req.SessionID) {
		return
	}
	page, frame, ok := a.buildHistoryWindow(req)
	if !ok {
		return
	}
	c.enqueue(frame)

	// ended TUI 无在线 daemon 可回 term.snapshot.request。仅当请求最新窗口时，
	// 将已持久化最终屏作为独立 snapshot 回传：它不与历史页拼成巨型信封，
	// 且只有用户真正打开该会话才会发。
	if req.BeforeSeq == 0 && !page.SnapshotOmittedOversize {
		if sess, exists := a.sessions.Get(req.SessionID); exists && !sess.Running {
			if data, lastSeq, exists := a.sessions.TermSnapshotOf(req.SessionID); exists {
				if snapshot, err := wire.NewFrame(wire.TypeTermSnapshotResp, wire.TermSnapshotResponse{
					SessionID: req.SessionID,
					DataB64:   data,
					LastSeq:   lastSeq,
				}); err == nil {
					c.enqueue(snapshot)
				}
			}
		}
	}
}

// buildHistoryWindow 构建一页并对「最终 Frame JSON」做精确字节守门。
// 返回 ok=false 只可能是序列化失败；空历史也会返一个合法空窗口。
func (a *App) buildHistoryWindow(req wire.SessionHistoryWindowRequest) (wire.SessionHistoryWindow, wire.Frame, bool) {
	maxFrames := req.MaxFrames
	if maxFrames <= 0 {
		maxFrames = historyWindowDefaultFrames
	}
	if maxFrames > historyWindowMaxFrames {
		maxFrames = historyWindowMaxFrames
	}
	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = historyWindowDefaultBytes
	}
	if maxBytes < historyWindowMinBytes {
		maxBytes = historyWindowMinBytes
	}
	if maxBytes > historyWindowHardBytes {
		maxBytes = historyWindowHardBytes
	}

	// +1 是 hasOlder 探针。候选集本身仍有硬帧数上限，不因恶意报值无界读库。
	events := a.sessions.HistoryBefore(req.SessionID, req.BeforeSeq, maxFrames+1)
	page := wire.SessionHistoryWindow{
		RequestID: req.RequestID,
		SessionID: req.SessionID,
		Frames:    make([]wire.SessionHistoryWindowFrame, 0, min(maxFrames, len(events))),
	}
	// ended TUI 最终屏是独立 snapshot 信封，同样不允许一个巨帧超过控制面硬顶。
	// 标志必须在历史页字节预算前就写入，避免事后改 payload 让页超顶。
	if req.BeforeSeq == 0 {
		if sess, ok := a.sessions.Get(req.SessionID); ok && !sess.Running {
			if data, lastSeq, ok := a.sessions.TermSnapshotOf(req.SessionID); ok {
				if snapshot, err := wire.NewFrame(wire.TypeTermSnapshotResp, wire.TermSnapshotResponse{
					SessionID: req.SessionID, DataB64: data, LastSeq: lastSeq,
				}); err == nil {
					if raw, err := json.Marshal(snapshot); err != nil || len(raw)+1 > historyWindowHardBytes {
						page.SnapshotOmittedOversize = true
					}
				}
			}
		}
		// 最新 state 独立于 transcript 页边界；逐分量装入并让每一步都经过
		// 完整信封预算。超限分量诚实列入 stateOmitted，不拖垮整页。
		stateEvents, stateComplete := a.sessions.HistoryState(req.SessionID)
		if !stateComplete {
			page.StateOmitted = []string{"todo", "files", "usage"}
		}
		state := buildSessionHistoryState(stateEvents, req.SessionID)
		for _, component := range []struct {
			name  string
			apply func(*wire.SessionHistoryState)
			has   bool
		}{
			{"todo", func(dst *wire.SessionHistoryState) { dst.Todo = state.Todo }, state.Todo != nil},
			{"files", func(dst *wire.SessionHistoryState) { dst.Files = state.Files }, state.Files != nil},
			{"usage", func(dst *wire.SessionHistoryState) { dst.Usage = state.Usage }, state.Usage != nil},
		} {
			if !component.has {
				continue
			}
			candidate := page
			candidateState := wire.SessionHistoryState{}
			if page.State != nil {
				candidateState = *page.State
			}
			component.apply(&candidateState)
			candidate.State = &candidateState
			// 为最坏 stateOmitted 元数据预留空间，避免组件刚好贴顶后追加
			// omission 名称把最终信封顶破。
			probe := candidate
			probe.StateOmitted = []string{"todo", "files", "usage"}
			if _, size, ok := marshalHistoryWindow(probe); ok && size <= maxBytes {
				page = candidate
				continue
			}
			page.StateOmitted = append(page.StateOmitted, component.name)
		}
	}
	consumed := 0
	for _, event := range events {
		if consumed >= maxFrames {
			break
		}
		item := wire.SessionHistoryWindowFrame{Seq: event.Seq, Frame: event.Frame}

		// 先测「单帧独占一页」。若仍超请求顶，该帧永远不可发：
		// 诚实记 omitted，但消费它的 seq 让反向游标继续前进，避免死循环。
		single := page
		single.Frames = []wire.SessionHistoryWindowFrame{item}
		single.OldestSeq, single.NewestSeq = event.Seq, event.Seq
		single.HasOlder = true
		single.OmittedOversize = page.OmittedOversize
		_, singleSize, singleOK := marshalHistoryWindow(single)
		if !singleOK {
			return wire.SessionHistoryWindow{}, wire.Frame{}, false
		}
		if singleSize > maxBytes {
			omitted := page
			omitted.OmittedOversize++
			omitted.OldestSeq = event.Seq
			if omitted.NewestSeq == 0 {
				omitted.NewestSeq = event.Seq
			}
			omitted.HasOlder = true
			// 省略计数本身也属于最终信封预算。若当前页已贴顶，先回当前页；
			// 下一请求从当前 oldestSeq 继续，巨帧会在空页里被消费，不会锁游标。
			if _, omittedSize, omittedOK := marshalHistoryWindow(omitted); !omittedOK {
				return wire.SessionHistoryWindow{}, wire.Frame{}, false
			} else if omittedSize > maxBytes {
				break
			}
			page = omitted
			consumed++
			continue
		}

		candidate := page
		candidate.Frames = append(slices.Clone(page.Frames), item)
		candidate.OldestSeq = event.Seq
		if candidate.NewestSeq == 0 {
			candidate.NewestSeq = event.Seq
		}
		candidate.HasOlder = true // 最坏布尔字面；最终 false 只会更短。
		_, candidateSize, candidateOK := marshalHistoryWindow(candidate)
		if !candidateOK {
			return wire.SessionHistoryWindow{}, wire.Frame{}, false
		}
		if candidateSize > maxBytes {
			break // 此帧未消费，hasOlder=true，下页从当前 oldestSeq 继续。
		}
		page = candidate
		consumed++
	}
	page.HasOlder = consumed < len(events)
	// 候选刚好取满 maxFrames+1 时，consumed 最多 maxFrames，上式自然为 true。
	// repo 少于探针数且全消费才为 false。
	slices.Reverse(page.Frames) // repo/预算按降序，wire 回放契约按升序。
	frame, size, ok := marshalHistoryWindow(page)
	if !ok || size > maxBytes || size > historyWindowHardBytes {
		return wire.SessionHistoryWindow{}, wire.Frame{}, false
	}
	return page, frame, true
}

func buildSessionHistoryState(events []StoredEvent, sessionID string) wire.SessionHistoryState {
	var state wire.SessionHistoryState
	files := make(map[string]StoredEvent)
	var filesSeq int64
	var usage *wire.SessionUsageSnapshot
	for _, event := range events {
		switch event.Type {
		case wire.TypeTodoUpdate:
			var value wire.TodoUpdate
			if event.Frame.Decode(&value) == nil {
				copy := value
				state.Todo = &wire.SessionHistoryTodoState{Seq: event.Seq, Value: copy}
			}
		case wire.TypeSessionFileEvent:
			var value wire.SessionFileEvent
			if event.Frame.Decode(&value) != nil {
				continue
			}
			filesSeq = event.Seq
			if value.Status == wire.SessionFileDeleted && value.Name == "" {
				clear(files)
				continue
			}
			if value.Name == "" {
				continue
			}
			direction := value.Direction
			if direction != wire.SessionFileDown {
				direction = wire.SessionFileUp
			}
			key := direction + ":" + value.Name
			if value.Status == wire.SessionFileDeleted {
				delete(files, key)
			} else {
				files[key] = event
			}
		case wire.TypeTurnDone:
			var done wire.TurnDone
			if event.Frame.Decode(&done) != nil || done.Code == wire.TurnDoneCodeNoAgentTurn {
				continue
			}
			if usage == nil {
				usage = &wire.SessionUsageSnapshot{}
			}
			usage.Seq = event.Seq
			usage.Turns++
			if done.Usage != nil || done.TotalCostUsd != 0 || done.ContextWindow != 0 || done.ContextUsed != 0 {
				usage.Reported = true
			}
			if done.Usage != nil {
				usage.InputTokens = done.Usage.InputTokens
				usage.OutputTokens = done.Usage.OutputTokens
				usage.CacheReadTokens = done.Usage.CacheReadTokens
				usage.CacheCreationTokens = done.Usage.CacheCreationTokens
				usage.CumulativeInputTokens += done.Usage.InputTokens
				usage.CumulativeOutputTokens += done.Usage.OutputTokens
			}
			if done.TotalCostUsd != 0 {
				usage.TotalCostUsd = done.TotalCostUsd
			}
			if done.ContextWindow > 0 {
				usage.ContextWindow = done.ContextWindow
			}
			if done.ContextUsed != 0 {
				usage.ContextUsed = done.ContextUsed
			}
		}
	}
	if filesSeq > 0 {
		keys := make([]string, 0, len(files))
		for key := range files {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		values := make([]wire.SessionFileEvent, 0, len(keys))
		for _, key := range keys {
			var value wire.SessionFileEvent
			if files[key].Frame.Decode(&value) == nil {
				value.SessionID = sessionID
				values = append(values, value)
			}
		}
		state.Files = &wire.SessionHistoryFilesState{Seq: filesSeq, Files: values}
	}
	state.Usage = usage
	return state
}

func marshalHistoryWindow(page wire.SessionHistoryWindow) (wire.Frame, int, bool) {
	frame, err := wire.NewFrame(wire.TypeSessionHistoryWindow, page)
	if err != nil {
		return wire.Frame{}, 0, false
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return wire.Frame{}, 0, false
	}
	// gorilla WriteJSON 内部经 json.Encoder.Encode 写出，会比 json.Marshal 多一个 '\n'。
	// 预算必须算上它，否则边界页会在真 websocket TextMessage 上超顶 1 byte。
	return frame, len(raw) + 1, true
}
