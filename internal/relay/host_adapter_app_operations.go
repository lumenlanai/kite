package relay

import (
	"time"

	"github.com/lumenlanai/kite/ext"
)

func (a *App) CreatorSettings() ext.CreatorSettings {
	cfg := a.cfg
	if cfg == nil {
		return ext.CreatorSettings{}
	}
	return ext.CreatorSettings{Enabled: cfg.CreatorOwnEnabled, Region: cfg.CreatorRegion, UploadHosts: cfg.CreatorUploadHosts}
}

func (a *App) AppOperationBindings(settings func() ext.CreatorSettings) ext.AppOperationBindings {
	bindings := ext.AppOperationBindings{
		HasPreviews:     func() bool { return a.agentAuth != nil },
		DurablePreviews: func() bool { return a.agentAuth != nil && a.agentAuth.db != nil },
		PreviewNow:      func() time.Time { return a.agentAuth.now() },
		CreatorSettings: settings,
		CreatorTickets:  func() ext.FirstPartyTickets { return a.firstParty },
		WebActorOnline:  func(owner string) bool { return a.hub != nil && a.hub.HasWebActor(owner) },
		VerifyDaemon: func(token string) (string, error) {
			verified, err := a.authn.Verify(token)
			return verified.MachineID, err
		},
		PushCreateEvent: func(event ext.PushEvent) { a.pushNotifier.Dispatch(event) },
	}
	if a.hub != nil {
		bindings.DaemonOnline = a.hub.DaemonOnline
		bindings.SendDaemonFrame = a.hub.SendToDaemon
	}
	return bindings
}
