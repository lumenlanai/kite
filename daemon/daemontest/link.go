package daemontest

import daemon "github.com/lumenlanai/kite/internal/daemon"

type (
	Config         = daemon.Config
	AgentSpec      = daemon.AgentSpec
	Composition    = daemon.Composition
	Options        = daemon.Options
	RelayLink      = daemon.RelayLink
	AgentDiscovery = daemon.AgentDiscoveryFunc
)

var (
	NewRelayLinkWithProbe = daemon.NewRelayLinkWithProbe
	ProbeAgents           = daemon.ProbeAgents
)
