package ext

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// DispatchPolicyHost lets a plugin submit a request to the relay's dispatch
// authorization and use the same tier selection as the core.
type DispatchPolicyHost interface {
	ReadPolicy(ctx context.Context, key string) (DispatchPolicyRecord, error)
	DispatchOps() func(context.Context, OpsEvent) error
	DispatchRemoteWrite(RemoteWriteReq)
	DispatchTierKeyViews(DispatchPolicy) []DispatchTierKeyView
	DispatchTierName(DispatchTier) string
	SameDispatchAgent(a, b string) bool
	SelectDispatchTier(policy DispatchPolicy, selector string) (DispatchTier, bool)
	WithDispatchResolved(context.Context) context.Context
}

type RemoteWriteReq struct {
	SessionID        string
	ExternalDispatch func()
	ExternalCaller   *AgentCaller
	ExternalContext  context.Context
	ExternalReply    func(wire.Frame)
	RequestID        string
	OriginMachine    string
	Target           string
	ClaimedActor     string
	Action           string
	Command          string
	AuditKind        AuditKind
	DeniedOperation  string
	ResponseType     wire.Type
	TargetAgent      string
	AgentScoped      bool
	TargetPath       string
	RelativePath     bool
	Root             string
	Forward          func(resolvedAgent string, policy *wire.WorkspacePolicy) (wire.Frame, bool)
	Reply            func(status, message string)
	Snapshot         PendingSnapshot
	ParkDeadline     time.Time
}
