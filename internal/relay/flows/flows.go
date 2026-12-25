// Package flows holds the contract of the run engine behind release flows and
// test environments: what the relay asks of it, who asks, and the keys that
// keep a request, a step and a notice from happening twice.
package flows

import (
	"context"

	"github.com/lumenlanai/kite/wire"
)

// CallerKind says whose authority a request carries.
type CallerKind string

const (
	CallerWeb   CallerKind = "web"   // the user themselves, on the web
	CallerAgent CallerKind = "agent" // an agent, through a tool
	CallerApp   CallerKind = "app"   // an installed app
)

// Caller is who is asking. The engine judges permission as an unattended agent
// whatever the kind: the kind only decides what may be asked at all.
type Caller struct {
	Kind      CallerKind
	Owner     string
	Actor     wire.OpsActor
	SessionID string
	InstallID string
}

// Engine stores flows and runs them. Decide is reachable from the web handler only.
type Engine interface {
	Save(ctx context.Context, owner string, in wire.SaveFlow) (wire.FlowVersion, error)
	Preview(ctx context.Context, owner string, in wire.RunInput) (wire.FlowPlan, error)
	Request(ctx context.Context, who Caller, in wire.RequestRun) (wire.FlowRun, error)
	Decide(ctx context.Context, owner, runID, planDigest string, approve bool) (wire.FlowRun, error)
	Control(ctx context.Context, who Caller, runID, action string, expectedRev int64) (wire.FlowRun, error)
}

// Error is a refusal with what the caller needs to act on it.
type Error struct{ wire.FlowErrorResponse }

func (e *Error) Error() string { return e.Code }
