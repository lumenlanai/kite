package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
)

type hostDispatchPolicy struct{ a *App }

func (a *App) DispatchPolicy() ext.DispatchPolicyHost { return hostDispatchPolicy{a} }

func (h hostDispatchPolicy) ReadPolicy(ctx context.Context, key string) (ext.DispatchPolicyRecord, error) {
	return h.a.dispatchPolicies.get(ctx, key)
}

func (h hostDispatchPolicy) DispatchOps() func(context.Context, ext.OpsEvent) error {
	return h.a.dispatchOps
}

func (h hostDispatchPolicy) DispatchRemoteWrite(w ext.RemoteWriteReq) {
	h.a.dispatchRemoteWrite(remoteWriteReq{
		sessionID: w.SessionID, externalDispatch: w.ExternalDispatch, external: (*agentCredential)(w.ExternalCaller),
		externalContext: w.ExternalContext, externalReply: w.ExternalReply, reqID: w.RequestID,
		originMachine: w.OriginMachine, target: w.Target, claimedActor: w.ClaimedActor, action: w.Action,
		command: w.Command, auditKind: w.AuditKind, deniedOp: w.DeniedOperation, respType: w.ResponseType,
		targetAgent: w.TargetAgent, agentScoped: w.AgentScoped, targetPath: w.TargetPath, pathRelative: w.RelativePath,
		root: w.Root, forward: w.Forward, reply: w.Reply, snap: w.Snapshot, parkDeadline: w.ParkDeadline,
	})
}

func (hostDispatchPolicy) DispatchTierKeyViews(policy ext.DispatchPolicy) []ext.DispatchTierKeyView {
	return dispatchTierKeyViews(policy)
}

func (hostDispatchPolicy) DispatchTierName(tier ext.DispatchTier) string {
	return dispatchTierName(tier)
}

func (hostDispatchPolicy) SameDispatchAgent(a, b string) bool { return sameDispatchAgent(a, b) }

func (hostDispatchPolicy) SelectDispatchTier(policy ext.DispatchPolicy, selector string) (ext.DispatchTier, bool) {
	return selectDispatchTier(policy, selector)
}

func (hostDispatchPolicy) WithDispatchResolved(ctx context.Context) context.Context {
	return withDispatchResolved(ctx)
}
