package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 升级排空只收真正空下来的对话。Claude Code 一轮收尾时还有后台命令 / 子代理在跑，
// 屏幕安静、账上也没有在跑的轮，但它会在后台工作结束后自己接着做——这时把它收掉，
// 否则升级会杀掉仍在等待回复的后台调用。
func TestUpgradeDrainWaitsForClaudeBackgroundWork(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", t.TempDir()+"/daemon.json")
	var (
		mu     sync.Mutex
		frames []wire.Frame
	)
	frameWake := make(chan struct{}, 1)
	sup := NewProcSupervisor(context.Background(), &Config{}, func(f wire.Frame) {
		mu.Lock()
		frames = append(frames, f)
		mu.Unlock()
		select {
		case frameWake <- struct{}{}:
		default:
		}
	}, nil, zap.NewNop())
	var relayTurn atomic.Value
	relayTurn.Store("g-1")
	sup.SetTurnGenerationCapture(func(string) string { return relayTurn.Load().(string) })
	sup.shellsEnabled.Store(true)

	const sid = "s-claude-background"
	sess := &ptySession{sessionID: sid, sup: sup}
	sess.configureConv("claude-code")
	sup.mu.Lock()
	sup.sessions[sid] = sess
	sup.sessMeta[sid] = sessionMeta{vendor: "claude-code"}
	sup.mu.Unlock()
	drainer := newProcPhaseDrainer(&RelayLink{sup: sup})

	waitTurnDone := func(generation string) wire.TurnDone {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			mu.Lock()
			for _, f := range frames {
				var d wire.TurnDone
				if f.Type == wire.TypeTurnDone && f.Decode(&d) == nil && d.Generation == generation {
					mu.Unlock()
					return d
				}
			}
			mu.Unlock()
			if time.Now().After(deadline) {
				t.Fatalf("10 秒内没有收束 %s 这一轮", generation)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	stop := func(payload string) {
		t.Helper()
		record, ok := normalizeVendorOutcome("claude-code", "completed", []byte(payload))
		if !ok {
			t.Fatalf("Stop 载荷没认出来：%s", payload)
		}
		if !sup.reportTUITurnDone(sid, "claude-code", record) {
			t.Fatalf("Stop 没有被受理：%s", payload)
		}
	}

	// 生产形态：这一轮说完「等编译完再继续」就收尾，后台还挂着两个等待。
	stop(`{"hook_event_name":"Stop","session_id":"cc-1","last_assistant_message":"Nothing to do until the build finishes; I'll continue when the background wait notifies me.",` +
		`"background_tasks":[{"id":"b1","type":"local_bash","status":"running","description":"等编译","command":"sleep 300"},` +
		`{"id":"b2","type":"local_bash","status":"running","description":"等 CI","command":"waitci.sh 2074"}]}`)
	if d := waitTurnDone("g-1"); len(d.Background) != 2 {
		t.Fatalf("turn.done 要带上仍在跑的后台工作：%+v", d)
	}
	shellCount := func() int {
		t.Helper()
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		for {
			mu.Lock()
			for i := len(frames) - 1; i >= 0; i-- {
				if frames[i].Type == wire.TypeSessionShells {
					var v wire.SessionShells
					err := frames[i].Decode(&v)
					mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
					return v.Shells
				}
			}
			mu.Unlock()
			select {
			case <-frameWake:
			case <-deadline.C:
				t.Fatal("missing session.shells")
				return -1
			}
		}
	}
	if shellCount() != 2 {
		t.Fatal("Stop must report two local_bash tasks")
	}
	if n := liveShellCount([]wire.BackgroundTask{{Type: "LOCAL_BASH", Status: "running"}, {Type: "shell", Status: "done"}, {Type: "subagent", Status: "running"}}); n != 1 {
		t.Fatalf("live shells=%d", n)
	}
	if release, idle, err := drainer.HoldIdle(context.Background(), sid, ""); err != nil || idle {
		if release != nil {
			release()
		}
		t.Fatalf("后台工作还在跑，排空不能把对话当空闲收掉：idle=%v err=%v", idle, err)
	}

	// 后台工作结束，Claude 自己续上一轮并做完，这次没有后台工作：可以收了。
	relayTurn.Store("g-2")
	stop(`{"hook_event_name":"Stop","session_id":"cc-1","last_assistant_message":"编译通过，已推送。","background_tasks":[]}`)
	waitTurnDone("g-2")
	release, idle, err := drainer.HoldIdle(context.Background(), sid, "")
	if err != nil || !idle {
		t.Fatalf("后台工作都结束了，对话空闲，排空应能拿到：idle=%v err=%v", idle, err)
	}
	release()
	relayTurn.Store("g-3")
	stop(`{"hook_event_name":"Stop","session_id":"cc-1","last_assistant_message":"One background task remains.","background_tasks":[{"type":"local_bash","status":"running"}]}`)
	waitTurnDone("g-3")
	// Wait on the emitted-frame notification; the hook publishes turn.done first.
	for shellCount() != 1 {
		select {
		case <-frameWake:
		case <-time.After(time.Second):
			t.Fatal("Stop must report one shell")
		}
	}
	sess.ring = []byte("❯ \n────────────────\n  ⏵⏵ bypass permissions on · 2 shells")
	sess.maybeReportShells()
	if shellCount() != 1 {
		t.Fatal("ready footer must ignore an increase from one to two")
	}
	sess.ring = []byte("❯ \n────────────────\n  ⏵⏵ bypass permissions on")
	sup.resendShells()
	if shellCount() != 0 {
		t.Fatal("reconnect must refresh the ready footer and clear one shell")
	}
	sup.resendShells()
	if shellCount() != 0 {
		t.Fatal("reconnect must replay current zero")
	}
}
