package relay

import (
	"encoding/base64"
	"fmt"

	"github.com/lumenlanai/kite/wire"
)

// mustStartSessionFixture is reserved for legacy package-wide fixture builders
// whose public test-helper signature has no testing.TB. Those builders are used
// by hundreds of tests; a durability failure is an impossible fixture invariant,
// so panic still fails the owning test immediately and preserves the error.
func mustStartSessionFixture(store *SessionStore, event wire.SessionStarted) {
	if err := store.Start(event); err != nil {
		panic(fmt.Sprintf("start fixture session %q: %v", event.SessionID, err))
	}
}

// Existing fixture builders model pre-backfill sessions. Keep that fact explicit:
// they deliberately exercise the legacy upgrade/dispatch paths while the durable
// migration flag is off. New creation tests use mustStartSession and the normal
// App policy, so the production writer and its invariants remain covered.
func mustStartLegacySessionFixture(store *SessionStore, event wire.SessionStarted) {
	policy := store.lightActions
	store.lightActions = nil
	defer func() { store.lightActions = policy }()
	mustStartSessionFixture(store, event)
}

// 读出 conn.send 里的下一帧类型（无则空串）。
//
// 输入槽（用户输入并成的槽）按没协商二进制的 daemon 的写出形态展开：每个会话一条 JSON term.input，
// 取第一条返回，其余丢弃。要看槽里完整写出序列的用例用 drainSlotFrames。
func nextRouted(conn *wsConn) (wire.Frame, bool) {
	select {
	case m := <-conn.send:
		if m.kind == outInputSlot {
			frames := drainSlotFrames(conn, m.slot)
			if len(frames) == 0 {
				return wire.Frame{}, false
			}
			return frames[0], true
		}
		return m.json, true
	default:
		return wire.Frame{}, false
	}
}

// drainSlotFrames 把槽写出的字节按会话合并成没协商二进制时的 JSON term.input 帧。
func drainSlotFrames(conn *wsConn, s *inputSlot) []wire.Frame {
	merged := map[string][]byte{}
	var order []string
	for _, w := range drainSlotWrites(conn, s) {
		if _, ok := merged[w.sessionID]; !ok {
			order = append(order, w.sessionID)
		}
		merged[w.sessionID] = append(merged[w.sessionID], w.data...)
	}
	var frames []wire.Frame
	for _, sid := range order {
		f, err := wire.NewFrame(wire.TypeTermInput, wire.TermInput{SessionID: sid, DataB64: base64.StdEncoding.EncodeToString(merged[sid])})
		if err != nil {
			continue
		}
		f.MachineID = s.machineID
		frames = append(frames, f)
	}
	return frames
}

// drainSlotWrites 按写泵的轮转规则把槽逐轮取空，返回写出序列。
func drainSlotWrites(conn *wsConn, s *inputSlot) []slotWrite {
	conn.sendMu.Lock()
	if conn.inp.open == s {
		conn.inp.open = nil
	}
	conn.sendMu.Unlock()
	var out []slotWrite
	for {
		round := conn.takeInputRound(s)
		if len(round) == 0 {
			return out
		}
		for _, ch := range round {
			out = append(out, slotWrite(ch))
		}
	}
}

// slotWrite 是输入槽写出的一帧（会话 + 字节），不经过真实 websocket。
type slotWrite struct {
	sessionID string
	data      []byte
}
