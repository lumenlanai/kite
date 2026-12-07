package daemon

// fakeSizeBackend 是 Resize 测试用的 no-op ptyBackend（Snapshot 尺寸路径不碰真 PTY）。
type fakeSizeBackend struct{}

func (fakeSizeBackend) Wait() error { return nil }

func (fakeSizeBackend) ForceKill() error { return nil }

func (fakeSizeBackend) Close() error { return nil }

func (fakeSizeBackend) Resize(cols, rows uint16) error { return nil }

func (fakeSizeBackend) Write(p []byte) (int, error) { return len(p), nil }

func (fakeSizeBackend) Read(p []byte) (int, error) { select {} } // 永阻塞（本测试不跑 Run 泵）
