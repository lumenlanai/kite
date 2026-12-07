package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
)

func agentKeyStopDigest(kind string, in agentKeyStopRequest) string {
	return agentKeyHash([]string{kind, in.BindingID, in.OperationID})
}

// Stop commits only after synchronous P5 succeeds. A failed call leaves the
// intent and the cached answer unchanged; no timer retries it.
func (s *agentKeyService) Stop(ctx context.Context, owner, kind string, in agentKeyStopRequest) (agentKeyCardRecord, error) {
	if owner == "" || (kind != "direct" && kind != "card") || !ext.ValidRuntimeBindingID(in.BindingID) || in.OperationID == "" || len(in.OperationID) > 128 {
		return agentKeyCardRecord{}, errAgentKeyInvalid
	}
	gate := s.ownerLocks(owner)
	gate.stop.Lock()
	defer gate.stop.Unlock()
	row, err := s.repo.View(ctx, owner)
	if err != nil {
		return agentKeyCardRecord{}, err
	}
	digest := agentKeyStopDigest(kind, in)
	op, exists := row.Operations[in.OperationID]
	if exists {
		if op.Digest != digest || op.BindingID != in.BindingID {
			return op, errAgentKeyConflict
		}
		if op.State == "done" {
			return op, nil
		}
		if op.Card != nil && (op.Card.Status != "pending" || !s.now().Before(op.Card.ExpiresAt)) {
			return op, errAgentKeyConflict
		}
	} else {
		if kind == "card" {
			return op, errAgentKeyNotFound
		}
		op = agentKeyCardRecord{Version: 2, ID: in.OperationID, Kind: kind, BindingID: in.BindingID, Digest: digest, ExpiresAt: s.now().Add(runtimeCardLifetime)}
	}
	if s.kt == nil {
		return op, &runtimeKeytailError{Code: "key_unreachable"}
	}
	if _, err = s.kt.Revoke(ctx, owner, in.BindingID, 0); err != nil {
		return op, err
	}
	op.State = "done"
	op.Result = "retired"
	op.Receipt = "retired"
	if op.Card != nil {
		op.Card.Status = "completed"
	}
	_, err = s.repo.Update(ctx, owner, func(o *agentKeyOwner) error { o.Operations[op.ID] = op; return nil })
	if err != nil {
		return op, err
	}
	// Serialize with in-flight P1 reads so a pre-stop answer cannot resurrect A.
	// P1 may now name B: never derive a stop for that replacement binding.
	_ = s.Recheck(ctx, owner, true)
	s.publishDecision(owner, op.ID)
	return op, nil
}
