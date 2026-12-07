package relay

func (cfg *Config) connectionRedirects(appID string) []string {
	if cfg.ConnectApps == nil {
		return nil
	}
	return cfg.ConnectApps.RedirectPrefixes(appID)
}
