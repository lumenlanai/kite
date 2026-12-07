package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type agentKeyOwnerLocks struct{ authority, commit, stop sync.Mutex }
type agentKeyService struct {
	peerAllowed     func(string, string) bool
	decisionChanged func(string, string)
	stateChanged    func(string)
	notify          func(context.Context, string, wire.AgentRuntimeKeyIdentity, string) error
	machineView     func(string) (wire.AgentKeyMachine, bool)
	answers         map[string]ext.AgentKeyAnswer
	cardDue         map[string]time.Time
	repo            agentKeyRepo
	kt              ext.AgentKeyVault
	now             func() time.Time
	mu              sync.Mutex
	locks           map[string]*agentKeyOwnerLocks
	peers           map[string]*ext.AgentKeyPeer
}

func newAgentKeyService(repo agentKeyRepo, kt ext.AgentKeyVault) *agentKeyService {
	return &agentKeyService{repo: repo, kt: kt, now: time.Now, locks: map[string]*agentKeyOwnerLocks{}, peers: map[string]*ext.AgentKeyPeer{}, answers: map[string]ext.AgentKeyAnswer{}, cardDue: map[string]time.Time{}}
}
func (s *agentKeyService) ownerLocks(owner string) *agentKeyOwnerLocks {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks[owner] == nil {
		s.locks[owner] = &agentKeyOwnerLocks{}
	}
	return s.locks[owner]
}
func (s *agentKeyService) ownerPeers(owner string) []*ext.AgentKeyPeer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*ext.AgentKeyPeer
	for _, p := range s.peers {
		if p.Owner == owner {
			out = append(out, p)
		}
	}
	return out
}
func (s *agentKeyService) Hello(ctx context.Context, p *ext.AgentKeyPeer) error {
	if p.Owner == "" || p.ID == "" || !p.Current() {
		return errAgentKeyInvalid
	}
	_, machine, err := s.repo.ObserveMachine(ctx, p.ID, p.Owner, p.Boot, false)
	if err != nil {
		return err
	}
	p.Epoch = machine.Epoch
	s.mu.Lock()
	s.peers[p.ID] = p
	s.mu.Unlock()
	if cards, err := s.repo.View(ctx, p.Owner); err == nil {
		s.trackCardDeadline(p.Owner, cards)
	}
	return s.Recheck(ctx, p.Owner, false)
}

// Only card expiry remains scheduled. There is no background authority poll,
// delivery ledger, lease renewal, local stop or deferred revoke.
func (s *agentKeyService) trackCardDeadline(owner string, row agentKeyOwner) {
	var next time.Time
	for _, op := range row.Operations {
		if op.Card != nil && op.Card.Status == "pending" && (next.IsZero() || op.Card.ExpiresAt.Before(next)) {
			next = op.Card.ExpiresAt
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if next.IsZero() {
		delete(s.cardDue, owner)
	} else {
		s.cardDue[owner] = next
	}
}
func (s *agentKeyService) dueCardOwners() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for owner, at := range s.cardDue {
		if !s.now().Before(at) {
			out = append(out, owner)
		}
	}
	return out
}
func (s *agentKeyService) tickOwnersCA1(ctx context.Context, owners []string) {
	for _, owner := range owners {
		row, err := s.repo.View(ctx, owner)
		if err != nil {
			continue
		}
		s.trackCardDeadline(owner, row)
		for _, op := range row.Operations {
			if op.Card != nil && op.Card.Status == "pending" && !s.now().Before(op.Card.ExpiresAt) {
				_ = s.reconcileDecisions(ctx, owner)
				break
			}
		}
	}
}
func (s *agentKeyService) Recheck(ctx context.Context, owner string, force bool) error {
	l := s.ownerLocks(owner)
	l.authority.Lock()
	old := s.answer(owner)
	if !force && !old.CheckedAt.IsZero() && s.now().Sub(old.CheckedAt) < runtimeAccountTTL {
		l.authority.Unlock()
		return nil
	}
	next := ext.AgentKeyAnswer{Check: "key_unreachable", KeyVersion: cloneKeyVersion(old.KeyVersion), CheckedAt: s.now()}
	var err error
	if s.kt == nil {
		err = &runtimeKeytailError{Code: "keytail_not_configured"}
	} else {
		var state ext.AgentKeyVaultState
		state, err = s.kt.State(ctx, owner)
		if err == nil {
			// Keep an authenticated P1 identity for stopping even when Check is
			// missing or unavailable. Identity alone never authorizes a start.
			if version := runtimeAnswerVersion(state); version != nil {
				next.KeyVersion = version
			}
			answer, decodeErr := decodeKeyAnswer(state)
			err = decodeErr
			if err == nil {
				next.Check = answer.Check
				if state.PersonalCode != "" {
					next.Check = state.PersonalCode
				}
				if answer.Check == "not_found" || answer.Check == "binding_revoked" {
					next.KeyVersion = nil
				}
			}
		}
	}
	if err != nil && runtimeSupportReason(err) == "keytail_contract_missing" {
		next.Check = "keytail_contract_missing"
	}
	var presence *runtimeKeytailError
	if errors.As(err, &presence) && presence.Code == "key_presence_required" {
		next.Check = "key_presence_required"
	}
	// Publish outside the authority gate; projection reads this same answer.
	changed := s.cacheAnswer(owner, next)
	l.authority.Unlock()
	if changed && s.stateChanged != nil {
		s.stateChanged(owner)
	}

	return err
}

var runtimeCloseReason = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func runtimeMaterial(raw string, n int) bool {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	return err == nil && len(b) == n
}
func (s *agentKeyService) Handle(ctx context.Context, p *ext.AgentKeyPeer, f wire.Frame) {
	ctx, cancel := context.WithTimeout(ctx, runtimeReleaseFrameTimeout)
	defer cancel()
	if !p.Current() {
		return
	}
	if s.peerAllowed != nil && !s.peerAllowed(p.Owner, p.ID) {
		return
	}
	machine, ok, err := s.repo.Machine(ctx, p.ID)
	if err != nil || !ok || machine.Owner != p.Owner || machine.Epoch != p.Epoch || machine.BootID != p.Boot {
		return
	}
	switch f.Type {
	case wire.TypeAgentKeyRelease:
		var r wire.AgentKeyRelease
		if json.Unmarshal(f.Payload, &r) != nil {
			return
		}
		s.release(ctx, p, r)
	case wire.TypeAgentKeyDelivered:
		var d wire.AgentKeyDelivered
		if json.Unmarshal(f.Payload, &d) != nil {
			return
		}
		s.delivered(ctx, p, d)
	case wire.TypeAgentKeyClose:
		var c wire.AgentKeyClose
		if json.Unmarshal(f.Payload, &c) != nil {
			return
		}
		_ = s.closeDelivery(ctx, p, c)
	}
}
func (s *agentKeyService) release(ctx context.Context, p *ext.AgentKeyPeer, r wire.AgentKeyRelease) {
	if !ext.ValidRuntimeRequestID(r.ReqID) || r.Agent != "deepseek" || r.BootID == "" || r.BootID != p.Boot || !runtimeMaterial(r.RecipientPK, 32) || !runtimeMaterial(r.Verifier, 32) || !runtimeMaterial(r.Locator, 16) {
		s.fail(p, r.ReqID, &runtimeKeytailError{Code: "invalid_request"})
		return
	}
	machine := wire.AgentKeyMachine{MachineID: p.ID, State: "M3"}
	if s.machineView != nil {
		var found bool
		machine, found = s.machineView(p.ID)
		if !found {
			machine = wire.AgentKeyMachine{MachineID: p.ID, State: "M0"}
		}
	}
	if !p.V2 && machine.State != "M0" {
		machine.State = "M1"
	}
	plan, code := s.dshKeyPlan(ctx, p.Owner, machine, "release")
	if code == "" && plan.Source != wire.AgentKeySourceSaved {
		code = "not_found"
	}
	if code == "" && (r.KeyVersion == nil || *r.KeyVersion != *plan.Version) {
		code = "superseded"
	}
	if code != "" {
		s.fail(p, r.ReqID, &runtimeKeytailError{Code: code})
		return
	}
	result, err := s.kt.Release(ctx, p.Owner, plan.Version.BindingID, ext.AgentKeyReleaseBody{ReqID: r.ReqID, RecipientPK: r.RecipientPK, Verifier: r.Verifier, Locator: r.Locator, BootID: p.Boot, Source: ext.AgentKeyReleaseSource{MachineID: p.ID, MachineName: p.Name, MachineEpoch: p.Epoch}})
	if err != nil {
		s.recordRuntimeFailure(ctx, p.Owner, plan.Version, err)
		s.fail(p, r.ReqID, runtimeStartError(err))
		return
	}
	if !p.Current() {
		_ = s.kt.Close(ctx, p.Owner, result.ReleaseID, "superseded")
		return
	}
	p.Reply(wire.TypeAgentKeyReady, wire.AgentKeyReady{KeyVersion: cloneKeyVersion(plan.Version), Sealed: result.Sealed, ReqID: r.ReqID, ReleaseID: result.ReleaseID, BindingID: plan.Version.BindingID, AuthSeq: result.AuthSeq, ItemGeneration: result.ItemGeneration, MachineEpoch: p.Epoch})
}
func (s *agentKeyService) delivered(ctx context.Context, p *ext.AgentKeyPeer, in wire.AgentKeyDelivered) {
	if !ext.ValidRuntimeRequestID(in.ReqID) || !ext.ValidRuntimeReleaseID(in.ReleaseID) || in.BootID != p.Boot {
		s.fail(p, in.ReqID, &runtimeKeytailError{Code: "invalid_request"})
		return
	}
	if s.kt == nil {
		s.fail(p, in.ReqID, &runtimeKeytailError{Code: "key_unreachable"})
		return
	}
	_, err := s.kt.Confirm(ctx, p.Owner, in.ReleaseID, in.BootID)
	if err != nil {
		s.recordRuntimeFailure(ctx, p.Owner, nil, err)
		s.fail(p, in.ReqID, runtimeStartError(err))
		return
	}
	p.Reply(wire.TypeAgentKeyConfirmed, wire.AgentKeyConfirmed{ReqID: in.ReqID, ReleaseID: in.ReleaseID})
	_ = s.notifyUsed(ctx, p.Owner, p.ID)
}
func (s *agentKeyService) closeDelivery(ctx context.Context, p *ext.AgentKeyPeer, in wire.AgentKeyClose) error {
	if !ext.ValidRuntimeReleaseID(in.ReleaseID) || !runtimeCloseReason.MatchString(in.Reason) {
		return errAgentKeyInvalid
	}
	if s.kt == nil {
		return &runtimeKeytailError{Code: "key_unreachable"}
	}
	return s.kt.Close(ctx, p.Owner, in.ReleaseID, in.Reason)
}

// P2/P3 Check failures update the same account answer. 429 is per-start only.
func (s *agentKeyService) recordRuntimeFailure(ctx context.Context, owner string, expected *wire.AgentKeyVersion, err error) {
	var k *runtimeKeytailError
	if !errors.As(err, &k) || k.Code == "rate_limited" {
		return
	}
	// These codes only describe this one start, never the account.
	switch k.Code {
	case "authority_changed", "release_ended", "idempotency_mismatch", "superseded":
		return
	}
	code := k.Check
	if code == "" {
		switch k.Code {
		case "not_found", "binding_revoked", "ai_access_none", "not_permitted", "version_conflict", "key_presence_required":
			code = k.Code
		default:
			code = "key_unreachable"
		}
	}
	// A failure naming an old delivery (or a commit race that surfaces as
	// version_conflict) is not evidence about the account. Only P1 writes the
	// account answer, so such rejections force a re-check instead.
	if code == "not_found" || code == "binding_revoked" || code == "version_conflict" {
		_ = s.Recheck(ctx, owner, true)
		return
	}
	gate := s.ownerLocks(owner)
	gate.authority.Lock()
	old := s.answer(owner)
	if expected != nil && (old.KeyVersion == nil || *old.KeyVersion != *expected) {
		gate.authority.Unlock()
		return
	}
	next := ext.AgentKeyAnswer{Check: code, KeyVersion: old.KeyVersion, CheckedAt: s.now()}
	changed := s.cacheAnswer(owner, next)
	gate.authority.Unlock()
	if changed && s.stateChanged != nil {
		s.stateChanged(owner)
	}
}

func (s *agentKeyService) fail(p *ext.AgentKeyPeer, req string, err error) {
	code := wire.AgentKeyFailureKeytailUnreachable
	var retry *int
	var k *runtimeKeytailError
	if errors.As(err, &k) {
		if k.Check != "" && k.Check != "version_conflict" {
			code = wire.AgentKeyFailureCode(k.Check)
		} else {
			switch k.Code {
			case "authority_changed", "release_ended", "idempotency_mismatch":
				return
			case "invalid_request", "locator_conflict", "contract_error", "keytail_contract_missing":
				code = wire.AgentKeyFailureContractError
			case "unauthenticated":
				code = wire.AgentKeyFailureMachineLoginRequired
			case "insufficient_scope", "not_permitted":
				code = wire.AgentKeyFailureNotPermitted
			case "ai_access_none":
				code = wire.AgentKeyFailureAiAccessNone
			default:
				if failure := keyReplyFor(k.Code).Failure; failure != "" {
					code = failure
				}
			case "not_found", "binding_revoked":
				code = wire.AgentKeyFailureNoBinding
			case "rate_limited":
				code = wire.AgentKeyFailureRateLimited
				n := k.RetryAfterSeconds
				retry = &n
			case "machine_not_owned":
				code = wire.AgentKeyFailureMachineNotOwned
			case "superseded":
				code = wire.AgentKeyFailureSuperseded
			case "version_conflict", "store_unavailable", "kms_unavailable":
				n := 10
				retry = &n
			}
		}
	}
	p.Reply(wire.TypeAgentKeyFailed, wire.AgentKeyFailed{ReqID: req, Code: code, RetryAfterSeconds: retry})
}

func runtimeStartError(err error) error {
	var k *runtimeKeytailError
	if errors.As(err, &k) {
		switch k.Code {
		case "authority_changed", "release_ended", "idempotency_mismatch":
			return &runtimeKeytailError{Code: "superseded"}
		}
	}
	return err
}

// Enrollment advances the machine epoch independently of authorization state.
func (s *agentKeyService) registerMachine(ctx context.Context, id, owner string) error {
	_, _, err := s.repo.ObserveMachine(ctx, id, owner, "", true)
	return err
}
