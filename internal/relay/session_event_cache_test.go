package relay

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/lumenlanai/kite/wire"
)

// 最近事件只在内存里留有界的一段：移出的不再被引用，对话一结束就全部放掉；
// 历史以库为准，结束后和续接后读到的内容一条不少。
func TestRecentEventsReleasedAfterEviction(t *testing.T) {
	pg, _ := historyTestMySQL(t)
	const id, kept = "s-recent-events", 20
	store := NewSessionStore(kept, NewMysqlSessionRepo(pg))
	mustStartLegacySessionFixture(store, wire.SessionStarted{
		SessionID: id, MachineID: "m-recent", Agent: "claude", Vendor: "claude-code", Workspace: "/home/a", TUI: true, StartedBy: "u-recent",
	})

	var sent []string
	var payloads []weak.Pointer[byte]
	push := func(count int) {
		t.Helper()
		for range count {
			text := fmt.Sprintf("第 %d 条：%s", len(sent)+1, strings.Repeat("把登录页的按钮改成蓝色，", 60))
			frame := mustFrame(t, wire.TypeTurnStarted, map[string]string{"text": text})
			payloads = append(payloads, weak.Make(&frame.Payload[0]))
			var err error
			switch len(sent) % 3 {
			case 0:
				if store.Append(id, frame) == 0 {
					err = fmt.Errorf("no seq")
				}
			case 1:
				_, err = store.AppendRequired(id, frame)
			case 2:
				_, _, err = store.AppendDurable(id, frame, fmt.Sprintf("recent-%d", len(sent)))
			}
			if err != nil {
				t.Fatal(err)
			}
			sent = append(sent, text)
		}
	}
	wantHeld := func(step string, want int) {
		t.Helper()
		runtime.GC()
		runtime.GC()
		held := 0
		for _, p := range payloads {
			if p.Value() != nil {
				held++
			}
		}
		if held != want {
			t.Errorf("%s: %d events still held in memory, want %d", step, held, want)
		}
	}
	wantHistory := func(step string) {
		t.Helper()
		all, _, more := store.HistoryPage(id, 0, 1000)
		var frames []wire.Frame // 开对话自己写的那条不算
		for _, frame := range all {
			if frame.Type == wire.TypeTurnStarted {
				frames = append(frames, frame)
			}
		}
		if more || len(frames) != len(sent) {
			t.Fatalf("%s: history has %d events (more=%t), want %d", step, len(frames), more, len(sent))
		}
		for i, frame := range frames {
			var body struct{ Text string }
			if err := json.Unmarshal(frame.Payload, &body); err != nil || body.Text != sent[i] {
				t.Fatalf("%s: event %d = %q (%v), want %q", step, i, body.Text, err, sent[i])
			}
		}
	}

	push(70)
	wantHeld("running", kept)
	wantHistory("running")

	if ended, _, err := store.DoneDurable(id, "completed", true); err != nil || !ended {
		t.Fatalf("end session = %t, %v", ended, err)
	}
	wantHeld("ended", 0)
	push(2) // 结束之后才到的事件照常入库，不再进内存
	wantHeld("late event", 0)
	wantHistory("ended")

	if _, ok := store.Reopen(id, true); !ok {
		t.Fatal("session did not reopen")
	}
	push(5)
	wantHeld("reopened", 5)
	wantHistory("reopened")

	if !store.Suspend(id, "machine_offline") {
		t.Fatal("session did not suspend")
	}
	if ended, err := store.DoneIfSuspendedDurable(id, "machine_offline"); err != nil || !ended {
		t.Fatalf("end suspended session = %t, %v", ended, err)
	}
	wantHeld("ended after suspension", 0)
	wantHistory("ended after suspension")
}
