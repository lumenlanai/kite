package daemon

import (
	"io"
	"sync"
	"time"
)

// promptWriteRecorder 逐次记录写进 PTY 的字节块**及其时刻**——本组测试要断言的正是「分几次写、
// 中间隔多久」，合并成一个 buffer 就把要验的东西验没了。
type promptWriteRecorder struct {
	mu     sync.Mutex
	writes []promptWrite
}

type promptWrite struct {
	data string
	at   time.Time
}

func (b *promptWriteRecorder) Read(p []byte) (int, error) { return 0, nil }
func (b *promptWriteRecorder) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writes = append(b.writes, promptWrite{data: string(p), at: time.Now()})
	return len(p), nil
}
func (b *promptWriteRecorder) Resize(_, _ uint16) error { return nil }
func (b *promptWriteRecorder) Close() error             { return nil }
func (b *promptWriteRecorder) ForceKill() error         { return nil }
func (b *promptWriteRecorder) Wait() error              { return nil }

var _ ptyBackend = (*promptWriteRecorder)(nil)

// closeFixtureEmulator joins the response-pipe reader before vt.Close changes
// its unsynchronized closed flag. Keep fixture teardown out of live reads.
func closeFixtureEmulator(ps *ptySession) {
	if closer, ok := ps.emu.InputPipe().(io.Closer); ok {
		_ = closer.Close()
	}
	<-ps.emuDrainDone
	ps.emuMu.Lock()
	_ = ps.emu.Close()
	ps.emuMu.Unlock()
}
