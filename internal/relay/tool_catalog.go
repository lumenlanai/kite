package relay

// The shared tool catalog also resolves scope metadata for installed gated tools.
type relayToolCatalog struct {
	gatedScope func(string) string
}

func (c relayToolCatalog) TeamToolScope(name string) string {
	if c.gatedScope != nil {
		return c.gatedScope(name)
	}
	return ""
}
