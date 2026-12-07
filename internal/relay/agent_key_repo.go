package relay

import (
	"context"
)

type agentKeyRepo interface {
	// update must be atomic and serialize mutations for this owner. No external I/O in fn.
	Update(context.Context, string, func(*agentKeyOwner) error) (agentKeyOwner, error)
	View(context.Context, string) (agentKeyOwner, error)
	// register advances the epoch even on same-owner re-registration; ordinary hello does not.
	ObserveMachine(context.Context, string, string, string, bool) (agentKeyMachine, agentKeyMachine, error)
	Machine(context.Context, string) (agentKeyMachine, bool, error)
	MarkNotified(context.Context, string, string, uint64) (bool, error)
}
