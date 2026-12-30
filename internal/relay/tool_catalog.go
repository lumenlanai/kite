package relay

// The shared tool catalog also resolves scope metadata for installed gated tools.
type relayToolCatalog struct {
	gatedScope  func(string) string
	disableBots bool
}

// botsEnabled 在调用时动态结合环境变量与这一版的禁用位：
// 不静态缓存环境变量，核心仓用 t.Setenv("KITE_BOTS_ENABLED", ...) 的用例照常生效。
func (c relayToolCatalog) botsEnabled() bool {
	return botsEnabled() && !c.disableBots
}

func (c relayToolCatalog) TeamToolScope(name string) string {
	if c.gatedScope != nil {
		return c.gatedScope(name)
	}
	return ""
}
