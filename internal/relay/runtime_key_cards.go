package relay

import (
	"context"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
)

const agentKeyDecisionPrefix = ext.AgentKeyDecisionPrefix

type agentKeyDecision struct {
	ID                   string         `json:"id"`
	Kind                 string         `json:"kind"`
	Status               string         `json:"status"`
	Agent                string         `json:"agent"`
	Intent               string         `json:"intent,omitempty"`
	Target               agentKeyTarget `json:"target"`
	CreatedAt            time.Time      `json:"createdAt"`
	ExpiresAt            time.Time      `json:"expiresAt"`
	AffectedMachineCount *int           `json:"affectedMachineCount,omitempty"`
}

func isAgentKeyDecision(id string) bool { return ext.IsAgentKeyDecision(id) }
func equalBindingTarget(a, b agentKeyTarget) bool {
	if a.BindingID == nil || b.BindingID == nil {
		return a.BindingID == nil && b.BindingID == nil
	}
	return *a.BindingID == *b.BindingID
}
func agentKeyRequestDigest(caller, tool string, in agentKeyRequest, target agentKeyTarget) string {
	return agentKeyHash(struct {
		Caller, Tool, Agent, Intent, Machine, Reason string
		Target                                       agentKeyTarget
	}{caller, tool, in.Agent, in.Intent, in.MachineID, in.Reason, target})
}

// Operation records contain only metadata. The invocation key is caller+explicit
// key; tool/intent/material-free request and captured target are in its digest.
func (s *agentKeyService) RequestDecision(ctx context.Context, owner, caller, tool string, in agentKeyRequest) (agentKeyRequestReply, error) {
	if owner == "" || caller == "" || in.Agent == "" || (tool == "request" && in.Intent != "setup" && in.Intent != "replace") || len(in.IdempotencyKey) > 160 || len(in.Reason) > 2000 {
		return agentKeyRequestReply{}, errAgentKeyInvalid
	}
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = agentKeyHash(struct {
			Caller, Tool string
			In           agentKeyRequest
			Window       int64
		}{caller, tool, in, s.now().Unix() / 600})
	}
	key := "aki_" + agentKeyHash([]string{caller, in.IdempotencyKey})
	// Replay before authority refresh or deriving a new target (I5).
	previous, err := s.repo.View(ctx, owner)
	if err != nil {
		return agentKeyRequestReply{}, err
	}
	if op, ok := previous.Operations[key]; ok && op.Invocation != nil {
		if op.Invocation.Digest != agentKeyRequestDigest(caller, tool, in, op.Invocation.Target) {
			return agentKeyRequestReply{}, errAgentKeyConflict
		}
		return agentKeyRequestReply{Status: op.Invocation.Reply.Status, DecisionID: op.Invocation.Reply.DecisionID, State: agentKeySupportOfAnswer(s.answer(owner))}, nil
	}
	if in.Agent == "deepseek" {
		_ = s.Recheck(ctx, owner, true)
	}
	support, err := s.Support(ctx, owner)
	if err != nil {
		return agentKeyRequestReply{}, err
	}
	var reply agentKeyRequestReply
	created := ""
	saved, err := s.updateCommitted(ctx, owner, func(o *agentKeyOwner) error {
		if op, ok := o.Operations[key]; ok && op.Invocation != nil {
			if op.Invocation.Digest != agentKeyRequestDigest(caller, tool, in, op.Invocation.Target) {
				return errAgentKeyConflict
			}
			reply = agentKeyRequestReply{Status: op.Invocation.Reply.Status, DecisionID: op.Invocation.Reply.DecisionID, State: agentKeySupportOfAnswer(s.answer(owner))}
			return nil
		}
		answer := s.answer(owner)
		target := agentKeyCurrentTarget(answer)
		latest := agentKeySupportOfAnswer(answer)
		latest.Machines = support.Machines
		reply = agentKeyRequestReply{State: latest}
		switch {
		case in.Agent != "deepseek":
			reply.Status = "unsupported"
		case tool == "request" && in.Intent == "setup" && target.BindingID != nil:
			reply.Status = "already_set"
		case tool == "stop" && !latest.Actions.CanStop:
			reply.Status = "not_set"
		case (tool == "stop" || in.Intent == "replace") && target.BindingID == nil:
			reply.Status = "not_set"
		case tool == "request" && ((in.Intent == "setup" && !latest.Actions.CanSetup) || (in.Intent == "replace" && !latest.Actions.CanReplace)):
			reply.Status = "unsupported"
		default:
			kind := "agent_key.fill"
			if tool == "stop" {
				kind = "agent_key.stop"
			}
			for _, op := range o.Operations {
				if card := op.Card; card != nil && card.Status == "pending" && s.now().Before(card.ExpiresAt) && card.Kind == kind && card.Intent == in.Intent && ((tool == "stop" && equalBindingTarget(card.Target, target)) || (tool != "stop" && equalKeyVersion(op.Baseline, answer.KeyVersion))) {
					reply.Status = "pending"
					reply.DecisionID = card.ID
					break
				}
			}
			if reply.DecisionID == "" {
				id := agentKeyDecisionPrefix + uuid.NewString()
				card := &agentKeyDecision{ID: id, Kind: kind, Agent: "deepseek", Status: "pending", Intent: in.Intent, Target: target, CreatedAt: s.now(), ExpiresAt: s.now().Add(runtimeCardLifetime)}
				op := agentKeyCardRecord{Version: 2, Baseline: cloneKeyVersion(answer.KeyVersion), ID: id, Kind: "fill", State: "pending", ExpiresAt: card.ExpiresAt, Card: card, Caller: caller}
				if target.BindingID != nil {
					op.BindingID = *target.BindingID
				}
				if tool == "stop" {
					op.Kind = "card"
					n := len(s.ownerPeers(owner))
					card.AffectedMachineCount = &n
					op.Digest = agentKeyStopDigest("card", agentKeyStopRequest{BindingID: op.BindingID, OperationID: id})
				}
				o.Operations[id] = op
				reply.Status = "pending"
				reply.DecisionID = id
				created = id
			}
		}
		o.Operations[key] = agentKeyCardRecord{Version: 2, ID: key, Kind: "invocation", State: "done", ExpiresAt: s.now().Add(30 * 24 * time.Hour), Invocation: &agentKeyInvocation{Caller: caller, Digest: agentKeyRequestDigest(caller, tool, in, target), Target: target, Reply: agentKeyReceipt{Status: reply.Status, DecisionID: reply.DecisionID}}}
		return nil
	})
	if err == nil {
		s.trackCardDeadline(owner, saved)
	}
	if err == nil && created != "" {
		s.publishDecision(owner, created)
	}
	return reply, err
}

// updateCommitted 只在写库这一段拿 commit 锁；返回（出错、panic 也一样）时锁已放开，发卡与通知都在锁外。
func (s *agentKeyService) updateCommitted(ctx context.Context, owner string, change func(*agentKeyOwner) error) (agentKeyOwner, error) {
	l := s.ownerLocks(owner)
	l.commit.Lock()
	defer l.commit.Unlock()
	return s.repo.Update(ctx, owner, change)
}
func (s *agentKeyService) publishDecision(owner, id string) {
	if s.decisionChanged != nil {
		s.decisionChanged(owner, id)
	}
}
func (s *agentKeyService) Decisions(ctx context.Context, owner string, pending bool) ([]agentKeyCardRecord, error) {
	if err := s.reconcileDecisions(ctx, owner); err != nil {
		return nil, err
	}
	o, err := s.repo.View(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := []agentKeyCardRecord{}
	for _, op := range o.Operations {
		if op.Card != nil && (!pending || op.Card.Status == "pending") {
			out = append(out, op)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Card.CreatedAt.After(out[j].Card.CreatedAt) })
	return out, nil
}
func (s *agentKeyService) Decision(ctx context.Context, owner, id string) (agentKeyCardRecord, error) {
	if err := s.reconcileDecisions(ctx, owner); err != nil {
		return agentKeyCardRecord{}, err
	}
	o, err := s.repo.View(ctx, owner)
	if err != nil {
		return agentKeyCardRecord{}, err
	}
	op, ok := o.Operations[id]
	if !ok || op.Card == nil {
		return agentKeyCardRecord{}, errAgentKeyNotFound
	}
	return op, nil
}
func (s *agentKeyService) reconcileDecisions(ctx context.Context, owner string) error {
	row, err := s.repo.View(ctx, owner)
	if err != nil {
		return err
	}
	s.trackCardDeadline(owner, row)
	answer := s.answer(owner)
	due := false
	for _, op := range row.Operations {
		if op.Card != nil && op.Card.Status == "pending" && (!s.now().Before(op.Card.ExpiresAt) || (op.Kind == "fill" && keyAccount(answer).State == "A1" && !equalKeyVersion(op.Baseline, answer.KeyVersion))) {
			due = true
			break
		}
	}
	if !due {
		return nil
	}
	l := s.ownerLocks(owner)
	l.commit.Lock()
	changed := []string{}
	saved, err := s.repo.Update(ctx, owner, func(o *agentKeyOwner) error {
		answer := s.answer(owner)
		for id, op := range o.Operations {
			if op.Card == nil || op.Card.Status != "pending" || op.State == "committing" {
				continue
			}
			status := ""
			if !s.now().Before(op.Card.ExpiresAt) {
				status = "expired"
			} else if op.Kind == "fill" && keyAccount(answer).State == "A1" && !equalKeyVersion(op.Baseline, answer.KeyVersion) {
				status = "completed"
				// The personal fill endpoint completes its own card atomically. A
				// different pending card observed here lost its captured target.
				if _, personal := s.kt.(*personalKeyVault); personal {
					status = "superseded"
				}
			}
			if status != "" {
				op.Card.Status = status
				op.State = status
				op.Result = status
				o.Operations[id] = op
				changed = append(changed, id)
			}
		}
		return nil
	})
	l.commit.Unlock()
	if err == nil {
		s.trackCardDeadline(owner, saved)
		for _, id := range changed {
			s.publishDecision(owner, id)
		}
	}
	return err
}
func (s *agentKeyService) DismissDecision(ctx context.Context, owner, id string) error {
	l := s.ownerLocks(owner)
	l.stop.Lock()
	defer l.stop.Unlock()
	_, err := s.repo.Update(ctx, owner, func(o *agentKeyOwner) error {
		op, ok := o.Operations[id]
		if !ok || op.Card == nil {
			return errAgentKeyNotFound
		}
		if op.Card.Status != "pending" {
			return nil
		}
		if op.State == "committing" {
			return errAgentKeyConflict
		}
		op.Card.Status = "declined"
		op.State = "declined"
		op.Result = "declined"
		o.Operations[id] = op
		return nil
	})
	if err == nil {
		s.publishDecision(owner, id)
	}
	return err
}
