//go:build !windows

package daemon

// 交互快 flush 门控回归。
//
// 背景（复现台坐实）：codex ≥0.14x 内联渲染（非 alt-screen）的流式小 delta（≤512B）恒命中本为
// 「人打字回显」设计的 3ms 快 flush，帧率被放大到 200-380fps（16ms 合批的 ~6 倍帧数），白耗全链。
// 修法：快 flush 仅在最近 ptyInteractiveWindow（1s）内有过用户输入类动作时生效。
//
// 先红后绿：去掉 Run 循环里的 s.recentInput() 门控，TestStreamingWithoutInputBatchesAt16ms 即红
// （帧数按 3ms 节拍膨胀）。
import (
	"io"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// streamBackend 是可控输出泵的 ptyBackend 桩：测试端经 feed 塞输出字节（模拟 TUI 流式小 delta），
// Read 阻塞取；Close 后 Read 返回 EOF 结束 Run。
type streamBackend struct {
	ch     chan []byte
	closed chan struct{}
	once   sync.Once
}

func (b *streamBackend) Read(p []byte) (int, error) {
	select {
	case data := <-b.ch:
		return copy(p, data), nil
	case <-b.closed:
		return 0, io.EOF
	}
}
func (b *streamBackend) Write(p []byte) (int, error)    { return len(p), nil }
func (b *streamBackend) Resize(cols, rows uint16) error { return nil }
func (b *streamBackend) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}
func (b *streamBackend) ForceKill() error { return b.Close() }
func (b *streamBackend) Wait() error      { <-b.closed; return nil }

var _ ptyBackend = (*streamBackend)(nil)

func TestShellPTYReportsLastCommandWithoutViewers(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("SHELL", "/bin/sh")
	workspace := t.TempDir()
	original := newTermSession
	t.Cleanup(func() { newTermSession = original })

	synctest.Test(t, func(t *testing.T) {
		backend := &streamBackend{ch: make(chan []byte), closed: make(chan struct{})}
		newTermSession = func(p *ProcSupervisor, id string, tty ttySpec, _ string, _ []string, workspace string, _ []string, cols, rows uint16) (termSession, error) {
			return newPTYSession(p, id, tty, workspace, backend, cols, rows), nil
		}
		frames := make(chan wire.Frame, 64)
		cfg := &Config{AllowShell: true, MachineID: "m1", Workspace: workspace}
		sup := NewProcSupervisor(t.Context(), cfg, func(f wire.Frame) { frames <- f }, nil, zap.NewNop())
		defer releaseAndWaitTestSessions(t, sup, sup.CloseAll)

		id, err := sup.StartAgent(wire.SessionStart{RequestID: "start-shell", Kind: wire.SessionKindShell, Workspace: workspace})
		if err != nil {
			t.Fatal(err)
		}
		sup.SetSessionViewers(wire.SessionViewers{SessionID: id, HasViewer: false})
		drain := func() []wire.SessionLastCommand {
			t.Helper()
			var commands []wire.SessionLastCommand
			for len(frames) != 0 {
				f := <-frames
				if f.Type == wire.TypeSessionLastCommand {
					var command wire.SessionLastCommand
					if err := f.Decode(&command); err != nil {
						t.Fatal(err)
					}
					commands = append(commands, command)
				} else if f.Type == wire.TypeTermOutput {
					t.Fatal("unexpected output bytes with no viewers")
				}
			}
			return commands
		}

		backend.ch <- []byte("\x1b]633;E;printf")
		time.Sleep(40 * time.Millisecond) // synctest advances the real PTY flush ticker.
		synctest.Wait()
		if got := drain(); len(got) != 0 {
			t.Fatalf("incomplete marker yielded %v", got)
		}
		backend.ch <- []byte("\\x20hello;nonce\a\x1b]133;C\a")
		time.Sleep(40 * time.Millisecond)
		synctest.Wait()
		first := drain()
		if len(first) != 1 || first[0].SessionID != id || first[0].LastCommand.Text != "printf hello" ||
			!first[0].LastCommand.Running || first[0].LastCommand.ExitCode != nil {
			t.Fatalf("running command frames: %+v", first)
		}

		backend.ch <- []byte("\x1b]133;D;9\a\x1b]633;E;true;nonce\a\x1b]133;C\a\x1b]133;D;0\a")
		time.Sleep(40 * time.Millisecond)
		synctest.Wait()
		if got := drain(); len(got) != 0 {
			t.Fatalf("unexpected extra command frames inside the first second: %+v", got)
		}

		time.Sleep(time.Second)
		synctest.Wait()
		final := drain()
		if len(final) != 1 || final[0].SessionID != id || final[0].LastCommand.Text != "true" ||
			final[0].LastCommand.Running || final[0].LastCommand.ExitCode == nil || *final[0].LastCommand.ExitCode != 0 {
			t.Fatalf("completed command frames after quiet PTY: %+v", final)
		}
		states := sup.liveSessionStates()
		if len(states) != 1 || states[0].LastCommand == nil || states[0].LastCommand.Text != "true" {
			t.Fatalf("reconnect lost the last command: %+v", states)
		}
	})
}
