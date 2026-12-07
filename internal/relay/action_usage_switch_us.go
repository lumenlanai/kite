package relay

// The default-off switch gates both capability advertisement and ingestion.
func (a *App) actionUsageSummaryEnabledUS() bool {
	return a.cfg != nil && a.cfg.Inf.ActionUsageSummary
}
