package daemon

// countingResizeBackend 是个最小 ptyBackend 桩：记录 Resize（= PTY SIGWINCH）调用次数与最后尺寸，
// 用于验 ptySession.Resize 的「同尺寸短路」——冗余 SIGWINCH 是残影累积根因，绝不能落到 be.Resize。
type countingResizeBackend struct {
	resizeCalls int
	lastCols    uint16
	lastRows    uint16
}

func (b *countingResizeBackend) Read([]byte) (int, error)  { return 0, nil }
func (b *countingResizeBackend) Write([]byte) (int, error) { return 0, nil }
func (b *countingResizeBackend) Resize(c, r uint16) error {
	b.resizeCalls++
	b.lastCols, b.lastRows = c, r
	return nil
}
func (b *countingResizeBackend) Close() error     { return nil }
func (b *countingResizeBackend) ForceKill() error { return nil }
func (b *countingResizeBackend) Wait() error      { return nil }

var _ ptyBackend = (*countingResizeBackend)(nil)
