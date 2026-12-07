package daemon

import "context"

func probeQoderAgentQuota(ctx context.Context, spec AgentSpec, open quotaPTYFactory) quotaProbeResult {
	return probeTTYAgentQuota(ctx, spec, quotaTTYContract{
		agent:  "qoder",
		vendor: "Qoder", readyMarkers: []string{"qoder"},
		prepare: prepareQoderQuotaPTY,
		parse:   parseQoderQuotaScreen,
	}, open)
}
