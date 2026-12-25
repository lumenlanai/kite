package relay

import "strings"

// The card that confirms a run has its own kind and id prefix. Only
// POST /v1/flow-runs/:id/decide answers it: the general answer and dismiss
// endpoints, the WS review response and the agents' withdraw tool all leave it
// as it is.
const (
	decisionKindFlowRun = "flow_run"
	flowRunCardPrefix   = "fr_"
	flowRunCardPattern  = `fr\_%` // SQL LIKE
)

// The general expiry sweep (DueDecisions) leaves these cards alone. When the 24
// hours are up the engine expires the run and its card in one transaction;
// expiring the card on its own would leave the run waiting for ever.
func isFlowRunRef(id string) bool { return strings.HasPrefix(id, flowRunCardPrefix) }
