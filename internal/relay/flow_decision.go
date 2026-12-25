package relay

import "strings"

// The card that confirms a run has its own kind and id prefix. Only
// POST /v1/flow-runs/:id/decide answers it: the general answer and dismiss
// endpoints, the WS review response and the agents' withdraw tool all leave it
// as it is.
const (
	decisionKindFlowRun = "flow_run"
	flowRunCardPrefix   = "fr_"
)

func isFlowRunRef(id string) bool { return strings.HasPrefix(id, flowRunCardPrefix) }
