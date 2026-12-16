package daemon

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 防：断线期间报的「这一轮结束了」和「提问卡已收起」丢在死连接上，relay 一直以为卡还开着（侧栏「等你回复」）、
// 或把「在跑」一律清掉（网页上的话绕过待发送）。连上之后要把最近一次的一轮边界与卡的此刻状态重报一遍。
// 走原生记录喂一轮被打断的对话（生产同一条投影入口），清掉已发的帧，再模拟连上后的重报。
func TestReconnectReplaysLastTurnAndClosedCard(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", t.TempDir()+"/daemon.json")
	var (
		mu     sync.Mutex
		frames []wire.Frame
	)
	sup := NewProcSupervisor(context.Background(), &Config{}, func(f wire.Frame) {
		mu.Lock()
		frames = append(frames, f)
		mu.Unlock()
	}, nil, zap.NewNop())
	sup.SetTurnGenerationCapture(func(string) string { return "g-running" })

	const sid = "s-claude-replay"
	sess := &ptySession{sessionID: sid, sup: sup}
	sess.configureConv("claude-code")
	sup.mu.Lock()
	sup.sessions[sid] = sess
	sup.sessMeta[sid] = sessionMeta{vendor: "claude-code"}
	sup.mu.Unlock()

	at := time.Now().Add(2 * time.Second)
	ts := func(d time.Duration) string { return at.Add(d).UTC().Format(time.RFC3339Nano) }
	lines := []string{
		fmt.Sprintf(`{"type":"user","uuid":"u-1","parentUuid":null,"timestamp":%q,"version":"2.1.320","message":{"role":"user","content":[{"type":"text","text":"把这个函数重构一下"}]}}`, ts(0)),
		fmt.Sprintf(`{"type":"assistant","uuid":"a-1","parentUuid":"u-1","timestamp":%q,"version":"2.1.320","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"好的，我先读一下这个文件。"}]}}`, ts(time.Second)),
		fmt.Sprintf(`{"type":"user","uuid":"u-2","parentUuid":"a-1","timestamp":%q,"version":"2.1.320","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`, ts(2*time.Second)),
	}
	var off int64
	for _, l := range lines {
		end := off + int64(len(l)) + 1
		sess.queueConvLine(nativeLine{Data: []byte(l), Start: off, End: end})
		off = end
	}
	sess.flushConvLines(true)

	lastTurn := func() (wire.ConvTurn, bool) {
		mu.Lock()
		defer mu.Unlock()
		var got wire.ConvTurn
		found := false
		for _, f := range frames {
			var v wire.ConvTurn
			if f.Type == wire.TypeConvTurn && f.Decode(&v) == nil && v.SessionID == sid {
				got, found = v, true
			}
		}
		return got, found
	}
	deadline := time.Now().Add(10 * time.Second)
	var live wire.ConvTurn
	for {
		if v, ok := lastTurn(); ok && v.State == wire.ConvTurnInterrupted {
			live = v
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("现场那一轮被打断，却没有报出一轮边界")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 这些帧都丢在了死连接上；连上之后重报。
	mu.Lock()
	frames = nil
	mu.Unlock()
	sup.replayConvState()

	replayed, ok := lastTurn()
	if !ok || replayed != live {
		t.Fatalf("重报的一轮边界应与现场报的那一次一致（relay 按 TurnKey 去重）：want %+v got %+v ok=%v", live, replayed, ok)
	}
	mu.Lock()
	defer mu.Unlock()
	cleared := false
	for _, f := range frames {
		var q wire.TermQuestions
		if f.Type == wire.TypeTermQuestions && f.Decode(&q) == nil && q.SessionID == sid {
			if q.BatchID != "" || q.Count != 0 {
				t.Fatalf("没有开着的提问卡，却重报了一张：%+v", q)
			}
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("没有开着的提问卡时要重报一次「已收起」，否则 relay 留着断线前那张卡")
	}
}
