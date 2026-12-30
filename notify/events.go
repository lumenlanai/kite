package notify

// OutboundEvent is one event kind that an installed notification plugin can
// deliver. The core emits only these four trusted internal events.
type OutboundEvent string

const (
	EventAuthzPending     OutboundEvent = "authz_pending"     // cross-machine authorization waiting for the owner
	EventDelegationDone   OutboundEvent = "delegation_done"   // delegated task finished
	EventDelegationFailed OutboundEvent = "delegation_failed" // delegated task failed
	EventMachineOffline   OutboundEvent = "machine_offline"   // daemon disconnected / heartbeat timed out
)

// AllOutboundEvents is the fixed order used by validation and UIs.
var AllOutboundEvents = []OutboundEvent{EventAuthzPending, EventDelegationDone, EventDelegationFailed, EventMachineOffline}
