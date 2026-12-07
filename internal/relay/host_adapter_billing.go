package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
)

func (a *App) capacityMetricGroup(ctx context.Context, actor string) string {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.CapacityMetricProvider); ok {
			return provider.CapacityMetricGroup(ctx, actor)
		}
	}
	return "pro"
}

func (a *App) BillingResourceSettings() ext.BillingResourceSettings {
	cfg := a.cfg
	if cfg == nil {
		return ext.BillingResourceSettings{}
	}
	return ext.BillingResourceSettings{
		ServersEnabled: cfg.CloudServersEnabled, ContainersEnabled: cfg.DSHContainersEnabled, Team: a.hasTeamPolicy(),
		HostedClients: cfg.HostedRunClients, InputHosts: cfg.HostedRunInputHosts, DeniedNetworks: cfg.CloudServerDenyCIDRs,
		Images: cfg.ContainerImages, Registry: cfg.ContainerRegistry,
	}
}

func (a *App) BillingStoreInputs(installed bool) ext.BillingStoreInputs {
	return ext.BillingStoreInputs{
		Host: a, Configuration: a.cfg, Installed: installed,
		ContainersEnabled: a.cfg.DSHContainersEnabled, ContainerPricePoints: a.cfg.ContainerPricePoints,
		Sessions: func() []ext.CapacitySession {
			sessions := a.sessions.List()
			out := make([]ext.CapacitySession, 0, len(sessions))
			for _, session := range sessions {
				out = append(out, ext.CapacitySession{MachineID: session.MachineID, Running: session.Running})
			}
			return out
		},
		Traffic: func() []ext.TrafficUsageRow {
			samples := a.traffic.Snapshot()
			out := make([]ext.TrafficUsageRow, 0, len(samples))
			for _, sample := range samples {
				out = append(out, ext.TrafficUsageRow{MachineID: sample.MachineID, Down: sample.Down, Up: sample.Up})
			}
			return out
		},
		VisitSendQueues: func(visit func(kind, id string, queued, capacity int)) {
			a.hub.mu.RLock()
			defer a.hub.mu.RUnlock()
			for machine, conn := range a.hub.daemons {
				if conn != nil {
					visit("daemon", machine, len(conn.send)+len(conn.ptyOut), cap(conn.send)+cap(conn.ptyOut))
				}
			}
			for conn := range a.hub.webs {
				if conn != nil {
					visit("web", conn.actor, len(conn.send)+len(conn.ptyOut), cap(conn.send)+cap(conn.ptyOut))
				}
			}
		},
		Tier: a.capacityMetricGroup, Usage: a.trafficLedger, Account: a.accountInternal,
		Alert: pickAlerter(a.cfg, a.log).Alert,
		Register: func(hooks ext.BillingStoreHooks) {
			if hooks.ContainerRuntime != nil {
				a.containerRuntimeProvider = hooks.ContainerRuntime
			}
			if hooks.PlatformEnabled != nil {
				a.containerPlatformEnabled = hooks.PlatformEnabled
			}
			a.firstActivityAt = hooks.AccountAnchor
			a.onTrafficSample = hooks.TrafficSample
		},
	}
}

func (a *App) BillingHostBindings(resources func() ext.BillingResourceSettings) ext.BillingHostBindings {
	bindings := ext.BillingHostBindings{
		Host: a, Codes: a, Resources: resources, Account: a.accountInternal, AccountHTTP: a.accountHTTP,
		InstallEnv: func() map[string]string { return a.installEnvironment },
	}
	if a.hub != nil {
		bindings.QuotaBroadcast = a.Web().Broadcast
	}
	return bindings
}
