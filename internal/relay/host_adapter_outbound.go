package relay

import (
	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/relay/schedule"
)

func (h hostNotify) OutboundConfig() ext.OutboundServiceConfig {
	a := h.a
	cfg := a.cfg
	settings := ext.OutboundServiceConfig{
		WebAppBaseURL: cfg.WebAppBaseURL, Reports: cfg.ReporterConfig(),
		Push: cfg.PushGatewayConfig(), PlatformPush: a.caps.PlatformPush,
		ReadRetentionDays: cfg.NotifyReadRetentionDays, UnreadRetentionDays: cfg.NotifyUnreadRetentionDays,
	}
	if provider, ok := cfg.IdentityConfiguration().(ext.NotificationConfigSource); ok {
		settings.NotificationAPI = provider.NotificationAPIConfig()
		settings.PlatformRetention = provider.NotifyRetentionDays()
	}
	return settings
}

func (a *App) OutboundNoticeStore() notify.Store { return a.notifyStore }

func (a *App) OutboundChannels() notify.OutboundStore { return notifyOutboundCompatStore{a: a} }

func (a *App) OutboundTester() notify.OutboundTester {
	if a.notifyChannels == nil {
		return nil
	}
	return a.notifyChannels
}

func (a *App) InstallNotificationJobs(forward, maintenance func() []schedule.Job) {
	a.notifyForwardJobs, a.notifyMaintenanceJobs = forward, maintenance
}

func (h hostNotify) InstallNotificationCenter(center ext.HostedNotificationCenter) {
	h.a.notifyCenter = center
}

func (h hostNotify) InstallNotificationQueue(forward ext.NotificationQueue) {
	h.a.notifyForward = forward
}

func (h hostNotify) InstallPushDispatcher(gateway ext.PushDispatcher) {
	h.a.pushNotifier = gateway
}
