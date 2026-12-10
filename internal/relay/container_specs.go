package relay

import (
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

type agentContainerSpec = containerspec.Spec

type containerAgentCapability struct {
	Agent                 string   `json:"agent"`
	Channels              []string `json:"channels"`
	HostedRun             bool     `json:"hostedRun"`
	SessionAgent          string   `json:"sessionAgent"`
	PersistsAgentAccounts bool     `json:"persistsAgentAccounts,omitempty"`
}

func containerAgentsCapability() []containerAgentCapability {
	result := make([]containerAgentCapability, 0, len(containerspec.Specs))
	for _, spec := range containerspec.Specs {
		result = append(result, containerAgentCapability{
			Agent: spec.Agent, SessionAgent: spec.SessionAgent, Channels: append([]string(nil), spec.Channels...),
			HostedRun: spec.HostedRun, PersistsAgentAccounts: spec.PersistsAgentAccounts,
		})
	}
	return result
}

func specFor(agent string) (agentContainerSpec, bool) { return containerspec.For(agent) }

func containerAgentName(vendor string) string {
	if spec, ok := wire.VendorSpecByName(vendor); ok {
		return spec.Name
	}
	return vendor
}

func channelAllowed(spec agentContainerSpec, channel string) bool {
	return containerspec.ChannelAllowed(spec.Agent, channel)
}
