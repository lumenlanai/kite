package daemon

// ── 设计 A：ActiveSessions 判活跃（字节窗口 / shell 硬阻断 / await-input） ────────────────

// fakeAwaitSession 自报停在 await-input 态（原生 permission / 菜单提示），字节静默但在等用户。
type fakeAwaitSession struct {
	fakeSession
	awaiting bool
}

func (s *fakeAwaitSession) awaitingInput() bool { return s.awaiting }

var _ awaitInputProbe = (*fakeAwaitSession)(nil)

type fakeEndedSession struct {
	fakeSession
	ended bool
}

func (s *fakeEndedSession) runtimeEnded() bool { return s.ended }

var _ runtimeEndedProbe = (*fakeEndedSession)(nil)
