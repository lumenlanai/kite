package daemon

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/runtimekeycontract"
	"github.com/lumenlanai/kite/wire"
)

const (
	runtimeReadyWait     = 20 * time.Second
	runtimePickupWait    = 5 * time.Second
	runtimeConfirmWait   = 20 * time.Second
	runtimeAcquireBudget = runtimekeycontract.DaemonAcquireBudget
	runtimeACPBudget     = 100 * time.Second
)

type runtimeKeyPlan struct {
	Source     wire.AgentKeySource
	KeyVersion wire.AgentKeyVersion
}

func runtimePlan(source wire.AgentKeySource, version *wire.AgentKeyVersion) runtimeKeyPlan {
	p := runtimeKeyPlan{Source: source}
	if version != nil {
		p.KeyVersion = *version
	}
	return p
}
func (p runtimeKeyPlan) validSaved() bool {
	return p.Source == wire.AgentKeySourceSaved && strings.HasPrefix(p.KeyVersion.BindingID, "rb_") && p.KeyVersion.VaultVersion > 0
}

type runtimeKeyDeps struct {
	Context           context.Context
	OwnerSub          func(context.Context) (string, error)
	Emit              func(wire.Frame) bool
	Pickup            func(context.Context, string, string) (sealedDelivery, error)
	Changed           func()
	LiveSessions      func() []string
	Clock             secretClock
	MachineID, BootID string
}

type runtimeKeyService struct {
	mu           sync.Mutex
	deps         runtimeKeyDeps
	s            *runtimeKeys
	owner        string
	epoch        uint64
	stopped      bool
	local        wire.AgentRuntimeKeyLocalState
	localRuntime string
	localEpoch   uint64
	// Only acquisitions in progress are joinable. Completed values are never a cache.
	acquiring map[wire.AgentKeyVersion]*runtimeFlight
	flights   map[string]*runtimeFlight
	releases  map[string]*runtimeRelease
}
type runtimeFlight struct {
	machineID, bootID   string
	reqID               string
	target              wire.AgentKeyVersion
	epoch               uint64
	cancel              context.CancelFunc
	done                chan struct{}
	ready               chan wire.AgentKeyReady
	confirmed           chan wire.AgentKeyConfirmed
	failed              chan wire.AgentKeyFailed
	releaseID           string
	stage, code         string
	retryAfter          *int
	complete, closeSent bool
	waiters             int // waiting callers and issued results that have not injected/abandoned
	release             *runtimeRelease
}
type runtimeRelease struct {
	id       string
	identity runtimeKeyIdent
	value    *secretmem.Buf
	valid    bool
	refs     int // process pins; only Wait/failed Start releases them
	flight   *runtimeFlight
}
type runtimePin struct {
	flight             *runtimeFlight
	release            *runtimeRelease
	injected, released bool
}

func newRuntimeKeys(deps runtimeKeyDeps, pool *secretmem.Pool, guard *secretguard.Guard, reason string) *runtimeKeys {
	if deps.Context == nil {
		deps.Context = context.Background()
	}
	if deps.Clock == nil {
		deps.Clock = realSecretClock{}
	}
	if deps.BootID == "" {
		deps.BootID = newBootID()
	}
	if guard == nil || pool == nil {
		reason = "guard_unavailable"
	}
	if reason != "guard_unavailable" {
		if _, ok := deps.Clock.Boot(); !ok {
			reason = "clock_unavailable"
		}
	}
	s := &runtimeKeys{pool: pool, guard: guard, clock: deps.Clock, machineReason: reason}
	s.service = &runtimeKeyService{s: s, deps: deps, acquiring: map[wire.AgentKeyVersion]*runtimeFlight{}, flights: map[string]*runtimeFlight{}, releases: map[string]*runtimeRelease{}}
	return s
}
func (s *runtimeKeys) Start(ctx context.Context) {
	if s != nil {
		go func() { <-ctx.Done(); s.Close() }()
	}
}
func (s *runtimeKeys) unavailableReason() string {
	if s == nil {
		return "guard_unavailable"
	}
	if s.machineReason != "" {
		return s.machineReason
	}
	if _, ok := s.clock.Boot(); !ok {
		return "clock_unavailable"
	}
	return ""
}
func (s *runtimeKeys) Available() bool { return s != nil && s.unavailableReason() == "" }
func (st *runtimeKeyService) changed() {
	if st.deps.Changed != nil {
		go st.deps.Changed()
	}
}
func (st *runtimeKeyService) emit(typ wire.Type, p any) bool {
	f, e := wire.NewFrame(typ, p)
	return e == nil && st.deps.Emit != nil && st.deps.Emit(f)
}
func (st *runtimeKeyService) closeRelease(id, reason string) {
	if id != "" {
		st.emit(wire.TypeAgentKeyClose, wire.AgentKeyClose{ReleaseID: id, Reason: reason})
	}
}
func (st *runtimeKeyService) closeFlight(f *runtimeFlight, reason string) {
	st.mu.Lock()
	id := f.releaseID
	send := id != "" && !f.closeSent
	if send {
		f.closeSent = true
	}
	st.mu.Unlock()
	if send {
		st.closeRelease(id, reason)
	}
}
func runtimeWaitBudget(ctx context.Context, p runtimeKeyPurpose) time.Duration {
	wait := runtimeAcquireBudget
	if p == headlessRun {
		if deadline, ok := ctx.Deadline(); ok {
			wait = min(wait, time.Until(deadline)-30*time.Second)
		}
	}
	return max(wait, 0)
}
func runtimePlanReason(plan runtimeKeyPlan) string {
	if plan.Source == "" {
		return "key_source_missing"
	}
	if plan.Source != wire.AgentKeySourceLocal && !plan.validSaved() {
		return "contract_error"
	}
	return ""
}

func runtimeUnavailable(reason string) runtimeKeyResult {
	if reason == "" {
		reason = "key_unreachable"
	}
	code := "dsh_key_unavailable"
	if reason == "key_source_missing" || reason == "container_channel_unavailable" {
		code = reason
	}
	return runtimeKeyResult{Code: code, Reason: reason}
}

func (s *runtimeKeys) environment(ctx context.Context, base []string, p runtimeKeyPurpose, plan runtimeKeyPlan, names ...string) runtimeKeyResult {
	keyEnv := "DEEPSEEK_API_KEY"
	if len(names) > 0 {
		keyEnv = names[0]
	}
	if plan.Source == "" {
		return runtimeUnavailable("key_source_missing")
	}
	if plan.Source == wire.AgentKeySourceLocal {
		result := runtimeKeyResult{Env: base, Identity: runtimeKeyIdent{Source: "local"}}
		result.start = func(cmd *exec.Cmd) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s != nil && s.service != nil {
				s.service.mu.Lock()
				defer s.service.mu.Unlock()
				if s.service.stopped {
					return &runtimeKeyUnavailable{Reason: "cancelled"}
				}
			}
			return cmd.Start()
		}
		return result
	}
	if !plan.validSaved() {
		return runtimeUnavailable("contract_error")
	}
	if s == nil || s.service == nil || !s.Available() {
		return runtimeUnavailable("key_unreachable")
	}
	st := s.service
	waitCtx, cancel := context.WithTimeout(ctx, runtimeWaitBudget(ctx, p))
	defer cancel()
	st.mu.Lock()
	if st.stopped || waitCtx.Err() != nil {
		st.mu.Unlock()
		return runtimeUnavailable("key_unreachable")
	}
	f := st.acquiring[plan.KeyVersion]
	if f == nil {
		fctx, fcancel := context.WithTimeout(st.deps.Context, runtimeAcquireBudget)
		f = &runtimeFlight{machineID: st.deps.MachineID, bootID: st.deps.BootID, reqID: "rk_" + newBootID(), target: plan.KeyVersion, epoch: st.epoch, cancel: fcancel, done: make(chan struct{}), ready: make(chan wire.AgentKeyReady, 1), confirmed: make(chan wire.AgentKeyConfirmed, 1), failed: make(chan wire.AgentKeyFailed, 1), stage: "requesting"}
		st.acquiring[plan.KeyVersion] = f
		st.flights[f.reqID] = f
		go st.acquireFlight(fctx, f)
	}
	f.waiters++
	st.mu.Unlock()
	select {
	case <-waitCtx.Done():
		st.abandon(f)
		return runtimeUnavailable("key_unreachable")
	case <-f.done:
	}
	st.mu.Lock()
	if waitCtx.Err() != nil || st.stopped || st.epoch != f.epoch || f.code != "" || f.release == nil || !f.release.valid || f.release.value == nil {
		reason := f.code
		retry := f.retryAfter
		st.mu.Unlock()
		st.abandon(f)
		result := runtimeUnavailable(reason)
		result.RetryAfter = retry
		return result
	}
	r := f.release
	env := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if !strings.HasPrefix(entry, keyEnv+"=") {
			env = append(env, entry)
		}
	}
	env = append(env, keyEnv+"="+string(r.value.Bytes()))
	r.refs++
	pin := &runtimePin{flight: f, release: r}
	st.mu.Unlock()
	return runtimeKeyResult{Env: env, Identity: r.identity, ReleaseID: r.id, start: st.commandStart(ctx, pin), Release: func() { st.releasePin(pin) }}
}

// pending values live only until every already-waiting caller injected or abandoned.
func (st *runtimeKeyService) injectedLocked(pin *runtimePin) {
	if pin.injected {
		return
	}
	pin.injected = true
	st.finishWaiterLocked(pin.flight)
}
func (st *runtimeKeyService) finishWaiterLocked(f *runtimeFlight) {
	f.waiters--
	if f.waiters == 0 {
		if !f.complete {
			if st.acquiring[f.target] == f {
				delete(st.acquiring, f.target)
			}
			f.cancel()
		}
		if r := f.release; r != nil && r.value != nil {
			r.value.Free()
			r.value = nil
			st.s.guard.DropValue(r.id)
		}
	}
}
func (st *runtimeKeyService) cleanupLocked(f *runtimeFlight) bool {
	if f.waiters != 0 || !f.complete {
		return false
	}
	if r := f.release; r != nil {
		if r.refs != 0 {
			return false
		}
		if r.value != nil {
			r.value.Free()
			r.value = nil
			st.s.guard.DropValue(r.id)
		}
		st.s.guard.Remove(r.id)
		delete(st.releases, r.id)
		secretGuardsChanged()
	}
	delete(st.flights, f.reqID)
	return true
}
func (st *runtimeKeyService) abandon(f *runtimeFlight) {
	st.mu.Lock()
	st.finishWaiterLocked(f)
	closeIt := st.cleanupLocked(f)
	st.mu.Unlock()
	if closeIt {
		st.closeFlight(f, "complete")
	}
}
func (st *runtimeKeyService) releasePin(pin *runtimePin) {
	st.mu.Lock()
	if pin.released {
		st.mu.Unlock()
		return
	}
	pin.released = true
	st.injectedLocked(pin)
	pin.release.refs--
	closeIt := st.cleanupLocked(pin.flight)
	st.mu.Unlock()
	if closeIt {
		st.closeFlight(pin.flight, "complete")
	}
}
func (st *runtimeKeyService) commandStart(ctx context.Context, pin *runtimePin) func(*exec.Cmd) error {
	return func(cmd *exec.Cmd) error {
		st.mu.Lock()
		defer st.mu.Unlock()
		defer st.injectedLocked(pin)
		if pin.released || pin.injected || st.stopped || st.epoch != pin.flight.epoch || !pin.release.valid || !st.s.Available() {
			return &runtimeKeyUnavailable{Reason: "superseded"}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return cmd.Start()
	}
}
func startRuntimeCommand(cmd *exec.Cmd, key runtimeKeyResult) error {
	defer clearEnvSecret(cmd)
	if key.start != nil {
		return key.start(cmd)
	}
	return cmd.Start()
}
func (s *runtimeKeys) Cover(sessionID string) {
	if s != nil && s.guard != nil && s.guard.Cover(sessionID) {
		secretGuardsChanged()
	}
}
func (s *runtimeKeys) OnReady(ready wire.AgentKeyReady) {
	if s == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	f := st.flights[ready.ReqID]
	valid := f != nil && !f.complete && ready.KeyVersion != nil && *ready.KeyVersion == f.target && ready.BindingID == f.target.BindingID && ready.ReleaseID != "" && f.epoch == st.epoch
	if valid && f.releaseID != "" {
		same := f.releaseID == ready.ReleaseID
		st.mu.Unlock()
		if !same {
			st.closeRelease(ready.ReleaseID, "superseded")
		}
		return
	}
	if valid && f.stage == "requesting" {
		f.releaseID = ready.ReleaseID
		f.stage = "picking"
		f.ready <- ready
	}
	st.mu.Unlock()
	if !valid {
		st.closeRelease(ready.ReleaseID, "superseded")
		if f != nil {
			s.OnFailed(wire.AgentKeyFailed{ReqID: f.reqID, Code: wire.AgentKeyFailureCode("version_conflict")})
		}
	}
}
func (s *runtimeKeys) OnConfirmed(confirmed wire.AgentKeyConfirmed) {
	if s == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	defer st.mu.Unlock()
	if f := st.flights[confirmed.ReqID]; f != nil && !f.complete && f.releaseID == confirmed.ReleaseID && f.stage == "guarded" {
		select {
		case f.confirmed <- confirmed:
		default:
		}
	}
}
func (s *runtimeKeys) OnFailed(failed wire.AgentKeyFailed) {
	if s == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	defer st.mu.Unlock()
	if f := st.flights[failed.ReqID]; f != nil && !f.complete {
		select {
		case f.failed <- failed:
		default:
		}
	}
}
func (st *runtimeKeyService) acquireFlight(ctx context.Context, f *runtimeFlight) {
	code := "key_unreachable"
	var retryAfter *int
	success := false
	var keys *secretKeyMaterial
	defer func() {
		if keys != nil {
			keys.zero()
		}
		f.cancel()
		st.mu.Lock()
		f.complete = true
		if success {
			f.code = ""
		} else {
			f.code = code
			f.retryAfter = retryAfter
			if f.release != nil {
				f.release.valid = false
				if f.release.value != nil {
					f.release.value.Free()
					f.release.value = nil
					st.s.guard.DropValue(f.release.id)
				}
			}
		}
		if st.acquiring[f.target] == f {
			delete(st.acquiring, f.target)
		}
		close(f.done)
		closeIt := st.cleanupLocked(f)
		st.mu.Unlock()
		if !success || closeIt {
			st.closeFlight(f, code)
		}
	}()
	if st.deps.OwnerSub == nil {
		code = "machine_login_required"
		return
	}
	owner, err := st.deps.OwnerSub(ctx)
	if err != nil || owner == "" {
		if errors.Is(err, errOwnerNeedsLogin) || owner == "" && err == nil {
			code = "machine_login_required"
		}
		return
	}
	st.mu.Lock()
	if st.owner == "" {
		st.owner = owner
	}
	st.mu.Unlock()
	keys, err = newSecretKeyMaterial(st.s.pool)
	if err != nil {
		code = "contract_error"
		return
	}
	pk, err := keys.publicKey()
	if err != nil {
		code = "contract_error"
		return
	}
	target := f.target
	if !st.emit(wire.TypeAgentKeyRelease, wire.AgentKeyRelease{ReqID: f.reqID, Agent: planKeyAgent(), KeyVersion: &target, RecipientPK: pk, Verifier: keys.verifier(), Locator: keys.locator(), BootID: f.bootID}) {
		return
	}
	readyTimer := time.NewTimer(runtimeReadyWait)
	defer readyTimer.Stop()
	var ready wire.AgentKeyReady
	select {
	case <-ctx.Done():
		return
	case <-readyTimer.C:
		return
	case failed := <-f.failed:
		code = string(failed.Code)
		retryAfter = failed.RetryAfterSeconds
		return
	case ready = <-f.ready:
	}
	var sealed sealedDelivery
	if ready.Sealed != nil {
		sealed = sealedDelivery(*ready.Sealed)
	} else {
		for i := 0; i < 2; i++ {
			pctx, cancel := context.WithTimeout(ctx, runtimePickupWait)
			if st.deps.Pickup == nil {
				err = errPickupTransient
			} else {
				sealed, err = st.deps.Pickup(pctx, keys.locator(), keys.pickupHeader())
			}
			cancel()
			if err == nil {
				break
			}
			if !errors.Is(err, errPickupTransient) {
				return
			}
		}
		if err != nil {
			return
		}
	}
	k := runtimeKeyIdent{Source: "key", KeyVersion: f.target, OwnerSub: owner, BindingID: ready.BindingID, AuthSeq: ready.AuthSeq, ItemGeneration: ready.ItemGeneration, MachineID: f.machineID, MachineEpoch: ready.MachineEpoch, BootID: f.bootID}
	aad, err := runtimeAAD(ready.ReleaseID, k, f.reqID)
	if err != nil {
		code = "contract_error"
		return
	}
	pt, err := keys.openRuntimeRelease(sealed.Suite, sealed.Enc, sealed.Ct, aad)
	if err != nil {
		code = "contract_error"
		return
	}
	value, err := st.s.pool.Copy(pt)
	clear(pt)
	if err != nil {
		code = "contract_error"
		return
	}
	if len(value.Bytes()) < 8 || bytes.IndexByte(value.Bytes(), 0) >= 0 {
		value.Free()
		code = "contract_error"
		return
	}
	live := st.liveSessions()
	st.mu.Lock()
	if ctx.Err() != nil || st.stopped || st.epoch != f.epoch || f.waiters == 0 {
		st.mu.Unlock()
		value.Free()
		return
	}
	if _, err = st.s.guard.Add("runtime:deepseek:"+k.BindingID, ready.ReleaseID, value.Bytes()); err != nil {
		st.mu.Unlock()
		value.Free()
		code = "contract_error"
		return
	}
	st.s.guard.Cover(live...)
	r := &runtimeRelease{id: ready.ReleaseID, identity: k, value: value, valid: true, flight: f}
	f.release = r
	st.releases[r.id] = r
	f.stage = "guarded"
	st.mu.Unlock()
	secretGuardsChanged()
	if !st.emit(wire.TypeAgentKeyDelivered, wire.AgentKeyDelivered{ReqID: f.reqID, ReleaseID: r.id, BootID: f.bootID}) {
		return
	}
	confirmTimer := time.NewTimer(runtimeConfirmWait)
	defer confirmTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-confirmTimer.C:
		return
	case failed := <-f.failed:
		code = string(failed.Code)
		retryAfter = failed.RetryAfterSeconds
		return
	case <-f.confirmed:
	}
	st.mu.Lock()
	success = ctx.Err() == nil && !st.stopped && st.epoch == f.epoch && f.waiters > 0
	st.mu.Unlock()
}
func (st *runtimeKeyService) liveSessions() []string {
	if st.deps.LiveSessions != nil {
		return st.deps.LiveSessions()
	}
	return nil
}
func (s *runtimeKeys) ReconcileIdentity(owner, machine string) {
	if s == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	reset := st.deps.MachineID != machine || (owner != "" && st.owner != "" && st.owner != owner)
	st.deps.MachineID = machine
	if owner != "" {
		st.owner = owner
	}
	if reset {
		st.epoch++
		st.acquiring = map[wire.AgentKeyVersion]*runtimeFlight{}
		for _, f := range st.flights {
			f.cancel()
		}
		for _, r := range st.releases {
			r.valid = false
			if r.value != nil {
				r.value.Free()
				r.value = nil
				st.s.guard.DropValue(r.id)
			}
		}
		st.local = wire.AgentRuntimeKeyLocalUnverified
		st.localEpoch++
	}
	st.mu.Unlock()
	if reset {
		st.changed()
	}
}
func (s *runtimeKeys) Close() {
	if s == nil {
		return
	}
	st := s.service
	st.mu.Lock()
	st.stopped = true
	for _, f := range st.flights {
		f.cancel()
	}
	for _, r := range st.releases {
		r.valid = false
		if r.value != nil {
			r.value.Free()
			r.value = nil
			st.s.guard.DropValue(r.id)
		}
	}
	st.mu.Unlock()
}
