package relay

import (
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) ReleaseAssembly() ext.ReleaseAssembly {
	settings := a.cfg.release
	bindings := ext.ReleaseAssembly{
		Enabled: settings.enabled, ProfileCount: len(settings.profiles),
		GitHubToken: settings.githubToken, GitHubAPI: settings.githubAPI,
		Queue: a.lifecycle, Frames: a.hub,
	}
	if a.profileRegistry != nil {
		bindings.ProfileRepository = a.profileRegistry.repo
	}
	return bindings
}

func (a *App) RegisterReleaseJobStatus(handler func(string, wire.JobStatus)) {
	a.onMachineJobStatus = handler
}
