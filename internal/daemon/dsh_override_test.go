package daemon

// Preserve legacy real-CLI gates' boolean helper without changing their fixtures.
// Production launchers consume resolveOverride's explicit error.
func (m *dshManager) override(path string) (dshResolution, bool) {
	resolution, err := m.resolveOverride(path)
	return resolution, err == nil
}
