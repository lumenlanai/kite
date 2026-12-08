package relay

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

const (
	adminPrepareTTL   = 10 * time.Second
	adminRequestTTL   = 30 * time.Minute
	adminOfflineGrace = 5 * time.Minute
	adminRecordTTL    = 24 * time.Hour
	adminOutputTTL    = 10 * time.Minute
	adminHistoryLimit = 200
	adminOpenLimit    = 3
	accessAdminPrefix = "am_"
	accessSubAdmin    = "admin"
)

type adminRunStore struct {
	mu      sync.Mutex
	now     func() time.Time
	byOwner map[string]map[string]*adminRun
	byID    map[string]*adminRun
	active  map[string]string
	idem    map[adminIdempotencyKey]adminIdempotency
	orphans map[string]time.Time
}

type adminIdempotencyKey struct{ owner, key string }

type adminIdempotency struct {
	id, params string
	until      time.Time
	state      wire.AdminRunStateName
	card       bool
}

type adminInitiator struct {
	id, name, session string
	agent             bool
}

type adminRun struct {
	id, owner, machineID, bootID, locale           string
	request                                        wire.AdminRunRequest
	initiator                                      adminInitiator
	result                                         wire.AdminRunState
	display                                        wire.AdminRunDisplay
	fingerprint                                    string
	timeout                                        int
	created, expires, started, ended, offlineUntil time.Time
	viewer                                         *wsConn
	opens                                          int
	opening, card, trial, nopasswd, unreachable    bool
	cancelledBy                                    string
	outcomeKnown                                   *bool
	changed                                        chan struct{}
	prepareTimer                                   *time.Timer
	idemKey                                        adminIdempotencyKey
}

type AdminRunActiveView struct {
	RunID    string                 `json:"runId"`
	Template string                 `json:"template"`
	Args     map[string]string      `json:"args"`
	State    wire.AdminRunStateName `json:"state"`
}

type adminRunError struct{ code, reason, field, runID string }

func (e *adminRunError) Error() string { return e.code }

func (s *adminRunStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *adminRunStore) initLocked() {
	if s.byID != nil {
		return
	}
	s.byOwner = make(map[string]map[string]*adminRun)
	s.byID = make(map[string]*adminRun)
	s.active = make(map[string]string)
	s.idem = make(map[adminIdempotencyKey]adminIdempotency)
	s.orphans = make(map[string]time.Time)
}

func (s *adminRunStore) lookup(owner, id string) (adminRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.byOwner[owner][id]
	if run == nil {
		return adminRun{}, false
	}
	return *run, true
}

func (s *adminRunStore) lookupID(id string) (adminRun, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.byID[id]
	if run == nil {
		return adminRun{}, false
	}
	return *run, true
}

func (s *adminRunStore) ownersRuns(owner string) []adminRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	runs := make([]adminRun, 0, len(s.byOwner[owner]))
	for _, r := range s.byOwner[owner] {
		runs = append(runs, *r)
	}
	return runs
}

func (r *adminRun) notifyChange() {
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *adminRun) state() wire.AdminRunStateName {
	if r.cancelledBy != "" && !r.result.State.IsTerminal() {
		return wire.AdminRunCancelled
	}
	if r.result.State == wire.AdminRunTrial {
		return wire.AdminRunRunning
	}
	return r.result.State
}

func (r *adminRun) decisionID() string {
	if r.card {
		return accessAdminPrefix + r.id
	}
	return ""
}

func (r *adminRun) makeCard(now time.Time) {
	r.result.State, r.card, r.expires = wire.AdminRunRequested, true, now.Add(adminRequestTTL)
	r.opening = false
	r.notifyChange()
}

func (s *adminRunStore) finish(r *adminRun, state wire.AdminRunState, now time.Time) {
	if r.prepareTimer != nil {
		r.prepareTimer.Stop()
		r.prepareTimer = nil
	}
	if r.started.IsZero() {
		state.OutputTail = ""
	} else if len(state.OutputTail) > 8<<10 {
		state.OutputTail = state.OutputTail[len(state.OutputTail)-(8<<10):]
	}
	r.result, r.ended = state, now
	if item, ok := s.idem[r.idemKey]; ok && item.id == r.id {
		item.state, item.card = state.State, r.card
		s.idem[r.idemKey] = item
	}
	r.viewer, r.opening, r.unreachable = nil, false, false
	delete(s.active, r.machineID)
	r.notifyChange()
	s.trimOwner(r.owner, now)
}

func (s *adminRunStore) trimOwner(owner string, now time.Time) {
	bucket := s.byOwner[owner]
	var finished []*adminRun
	for id, r := range bucket {
		if r.ended.IsZero() {
			continue
		}
		if now.Sub(r.ended) >= adminRecordTTL {
			delete(bucket, id)
			delete(s.byID, id)
			continue
		}
		if now.Sub(r.ended) >= adminOutputTTL {
			r.result.OutputTail = ""
		}
		finished = append(finished, r)
	}
	if excess := len(finished) - adminHistoryLimit; excess > 0 {
		slices.SortFunc(finished, func(a, b *adminRun) int {
			return a.ended.Compare(b.ended)
		})
		for _, r := range finished[:excess] {
			delete(bucket, r.id)
			delete(s.byID, r.id)
		}
	}
	if len(bucket) == 0 {
		delete(s.byOwner, owner)
	}
}

func (a *App) adminOwns(owner, machine string) bool {
	if owner == "" || machine == "" || isDevEscapeActor(owner) {
		return false
	}
	owned, err := a.ownsMachineStrictChecked(owner, machine)
	return err == nil && owned
}

func adminMachineError(m Machine) *adminRunError {
	if m.ShellEnabled != nil && !*m.ShellEnabled {
		return &adminRunError{code: "shell_disabled"}
	}
	if m.AdminRun == nil || !m.AdminRun.Available || !m.adminRunCap || m.adminRunBootID == "" {
		reason := ""
		if m.AdminRun != nil {
			reason = m.AdminRun.Reason
		}
		return &adminRunError{code: "admin_run_unsupported", reason: reason}
	}
	return nil
}

func adminArgsError(available *wire.AdminRunAvailability, req wire.AdminRunRequest) *adminRunError {
	for _, t := range available.Templates {
		if t.Name != req.Template {
			continue
		}
		for _, p := range t.Params {
			if !slices.Contains(p.Values, req.Args[p.Name]) {
				return &adminRunError{code: "template_args_invalid", field: p.Name}
			}
		}
		for key := range req.Args {
			if !slices.ContainsFunc(t.Params, func(p wire.AdminTemplateParam) bool { return p.Name == key }) {
				return &adminRunError{code: "template_args_invalid", field: key}
			}
		}
		return nil
	}
	return &adminRunError{code: "template_unknown"}
}

func (a *App) createAdminRun(owner, machineID, key, locale string, req wire.AdminRunRequest, initiator adminInitiator) (adminRun, *adminRunError) {
	if !a.adminOwns(owner, machineID) {
		return adminRun{}, &adminRunError{code: "not_found"}
	}
	fail := func(e *adminRunError) (adminRun, *adminRunError) {
		a.auditAdminRun(AuditAdminRunRequested, adminRun{owner: owner, machineID: machineID, request: req, initiator: initiator}, "denied", e.code)
		return adminRun{}, e
	}
	if !a.hub.DaemonOnline(machineID) {
		return fail(&adminRunError{code: "machine_offline"})
	}
	m, _ := a.registry.Get(machineID)
	if e := adminMachineError(m); e != nil {
		return fail(e)
	}
	req.Args = maps.Clone(req.Args)
	params, _ := json.Marshal(struct {
		Machine string
		Request wire.AdminRunRequest
	}{machineID, req})
	idemKey := adminIdempotencyKey{owner, key}
	var runRandom [16]byte
	_, _ = rand.Read(runRandom[:])
	runID := "adm_" + base64.RawURLEncoding.EncodeToString(runRandom[:])
	unlock := a.accessLock(owner, accessAdminPrefix+runID)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	s.initLocked()
	now := s.clock()
	if old, exists := s.idem[idemKey]; exists && now.Before(old.until) {
		switch {
		case old.params != string(params):
			s.mu.Unlock()
			return fail(&adminRunError{code: "idempotency_conflict"})
		case s.byID[old.id] != nil:
			existing := *s.byID[old.id]
			s.mu.Unlock()
			return existing, nil
		default:
			s.mu.Unlock()
			return adminRun{id: old.id, result: wire.AdminRunState{State: old.state}, card: old.card}, nil
		}
	}
	if old := s.active[machineID]; old != "" {
		s.mu.Unlock()
		return fail(&adminRunError{code: "admin_run_busy", runID: old})
	}
	if e := adminArgsError(m.AdminRun, req); e != nil {
		s.mu.Unlock()
		return fail(e)
	}
	r := &adminRun{
		id: runID, owner: owner, machineID: machineID, bootID: m.adminRunBootID, locale: locale,
		request: req, initiator: initiator, result: wire.AdminRunState{State: wire.AdminRunPreparing},
		created: now, expires: now.Add(adminPrepareTTL), changed: make(chan struct{}), idemKey: idemKey,
	}
	bucket := s.byOwner[owner]
	if bucket == nil {
		bucket = make(map[string]*adminRun)
		s.byOwner[owner] = bucket
	}
	bucket[runID], s.byID[runID], s.active[machineID] = r, r, runID
	s.idem[idemKey] = adminIdempotency{id: runID, params: string(params), until: now.Add(adminRecordTTL)}
	out := *r
	s.mu.Unlock()
	kind := "web"
	if initiator.agent {
		kind = "agent"
	}
	if !a.sendAdmin(machineID, wire.TypeAdminRunPrepare, wire.AdminRunPrepare{RunID: runID, Request: req, Initiator: kind, Locale: locale}) {
		s.mu.Lock()
		delete(bucket, runID)
		delete(s.byID, runID)
		delete(s.active, machineID)
		delete(s.idem, idemKey)
		s.mu.Unlock()
		return fail(&adminRunError{code: "machine_offline"})
	}
	s.mu.Lock()
	if s.now == nil {
		// poll-ok: the prepared frame cancels this one-shot request deadline.
		r.prepareTimer = time.AfterFunc(adminPrepareTTL, func() { a.expireAdminRun(owner, runID, time.Now()) })
	}
	s.mu.Unlock()
	a.auditAdminRun(AuditAdminRunRequested, out, "ok", "")
	a.broadcastFleet()
	return out, nil
}

func (a *App) sendAdmin(machine string, kind wire.Type, payload any) bool {
	f, err := wire.NewFrame(kind, payload)
	return err == nil && a.hub.SendToDaemon(machine, f)
}

func sendAdminToWeb(conn *wsConn, kind wire.Type, payload any) {
	f, err := wire.NewFrame(kind, payload)
	if err == nil {
		conn.enqueue(f)
	}
}

func (a *App) openAdminRun(ctx context.Context, id Identity, conn *wsConn, req wire.AdminOpen) string {
	if id.IsDelegated() || !conn.userWeb || !wire.ValidAdminRunID(req.RunID) {
		return "not_found"
	}
	r, ok := a.adminRuns.lookup(id.Actor, req.RunID)
	if !ok || !a.adminOwns(id.Actor, r.machineID) {
		return "not_found"
	}
	if err := a.webOpGate().Allowed(ctx, id.Actor); err != nil {
		return err.Error()
	}
	if !a.opPassword.Require(id.Actor) {
		a.audit.Log(AuditEntry{Kind: AuditAuthStepUp, Actor: id.Actor, MachineID: r.machineID, SourceIP: conn.sourceIP,
			UA: conn.ua, Result: "denied", Target: r.request.Template, Detail: "op_password_required: admin.open"})
		return "op_password_required"
	}
	if !a.hub.DaemonOnline(r.machineID) {
		return "machine_offline"
	}
	unlock := a.accessLock(r.owner, accessAdminPrefix+r.id)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	current := s.byID[r.id]
	if current == nil {
		s.mu.Unlock()
		return "not_found"
	}
	now := s.clock()
	old := current.viewer
	attach := current.result.State == wire.AdminRunAwaitingPassword || current.result.State == wire.AdminRunRequested && current.opening
	if current.cancelledBy != "" || !attach && (current.result.State != wire.AdminRunRequested || current.opens >= adminOpenLimit || !now.Before(current.expires)) {
		s.mu.Unlock()
		return "run_not_openable"
	}
	m, _ := a.registry.Get(r.machineID)
	if e := adminMachineError(m); e != nil {
		s.finish(current, wire.AdminRunState{State: wire.AdminRunStale}, now)
		out := *current
		s.mu.Unlock()
		a.publishAdminRunLocked(out)
		return e.code
	}
	current.viewer = conn
	if !attach {
		current.opens++
		current.opening = true
		current.bootID = m.adminRunBootID
	}
	out := *current
	s.mu.Unlock()
	var sent bool
	if attach {
		sent = a.sendAdmin(r.machineID, wire.TypeAdminAttach, wire.AdminAttach{RunID: r.id})
	} else {
		sent = a.sendAdmin(r.machineID, wire.TypeAdminRunStart, wire.AdminRunStart{
			RunID: r.id, Mode: "interactive", Request: out.request, Fingerprint: out.fingerprint,
			Locale: out.locale, Cols: req.Cols, Rows: req.Rows,
		})
	}
	if !sent {
		s.mu.Lock()
		current.viewer = old
		if !attach {
			current.opens--
			current.opening = false
		}
		s.mu.Unlock()
		return "machine_offline"
	}
	if old != nil && old != conn {
		sendAdminToWeb(old, wire.TypeAdminDetached, wire.AdminDetached{RunID: r.id})
	}
	a.publishAdminRunLocked(out)
	return ""
}

func (a *App) adminViewer(id Identity, conn *wsConn, runID string) (adminRun, bool) {
	if id.IsDelegated() || !conn.userWeb || !wire.ValidAdminRunID(runID) {
		return adminRun{}, false
	}
	r, ok := a.adminRuns.lookup(id.Actor, runID)
	return r, ok && r.viewer == conn && a.adminOwns(id.Actor, r.machineID)
}

func (a *App) relayAdminInput(id Identity, conn *wsConn, f wire.Frame) {
	var in struct {
		RunID string `json:"runId"`
		Data  []byte `json:"data"`
	}
	defer func() { clear(in.Data) }()
	if len(f.Payload) > 512 || f.Decode(&in) != nil || len(in.Data) == 0 || len(in.Data) > 256 {
		clear(f.Payload)
		return
	}
	r, ok := a.adminViewer(id, conn, in.RunID)
	if !ok {
		clear(f.Payload)
		return
	}
	unlock := a.accessLock(r.owner, r.decisionID())
	defer unlock()
	r, ok = a.adminRuns.lookup(id.Actor, in.RunID)
	if !ok || r.viewer != conn || r.result.State != wire.AdminRunAwaitingPassword {
		clear(f.Payload)
		return
	}
	// Only the current daemon socket's ephemeral input queue may hold this frame.
	if a.hub.SendInputJSONToDaemon(r.machineID, wire.Frame{Type: wire.TypeAdminInput, Payload: f.Payload}) != inputQueued {
		clear(f.Payload)
	}
}

func (a *App) relayAdminResize(id Identity, conn *wsConn, f wire.Frame) {
	var in wire.AdminResize
	if f.Decode(&in) != nil {
		return
	}
	r, ok := a.adminViewer(id, conn, in.RunID)
	if !ok {
		return
	}
	unlock := a.accessLock(r.owner, r.decisionID())
	defer unlock()
	r, ok = a.adminRuns.lookup(id.Actor, in.RunID)
	if ok && r.viewer == conn && (r.result.State == wire.AdminRunAwaitingPassword || r.result.State == wire.AdminRunRunning) {
		a.sendAdmin(r.machineID, wire.TypeAdminResize, in)
	}
}

func (a *App) closeAdminViewer(id Identity, conn *wsConn, runID string) {
	r, ok := a.adminViewer(id, conn, runID)
	if !ok {
		return
	}
	unlock := a.accessLock(r.owner, r.decisionID())
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	current := s.byID[runID]
	if current == nil || current.viewer != conn || current.result.State.IsTerminal() {
		s.mu.Unlock()
		return
	}
	current.viewer = nil
	cancel := current.result.State == wire.AdminRunAwaitingPassword
	if cancel {
		current.result.State = wire.AdminRunRequested
		current.opening = false
		current.notifyChange()
	}
	out := *current
	s.mu.Unlock()
	if cancel {
		a.sendAdmin(r.machineID, wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: r.id, Reason: "closed"})
	}
	a.publishAdminRunLocked(out)
}

func (a *App) adminRunsOnWebDisconnect(id Identity, conn *wsConn) {
	if id.IsDelegated() || !conn.userWeb {
		return
	}
	for _, r := range a.adminRuns.ownersRuns(id.Actor) {
		if r.viewer == conn {
			a.closeAdminViewer(id, conn, r.id)
		}
	}
}

func (a *App) cancelAdminRun(owner, runID, credential string) (adminRun, *adminRunError) {
	r, ok := a.adminRuns.lookup(owner, runID)
	if !ok || !a.adminOwns(owner, r.machineID) || credential != "" && r.initiator.id != credential {
		return adminRun{}, &adminRunError{code: "not_found"}
	}
	unlock := a.accessLock(owner, accessAdminPrefix+runID)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	current := s.byID[runID]
	if current == nil {
		s.mu.Unlock()
		return adminRun{}, &adminRunError{code: "not_found"}
	}
	if current.result.State.IsTerminal() || current.cancelledBy != "" {
		out := *current
		s.mu.Unlock()
		return out, nil
	}
	current.cancelledBy = "user"
	if credential != "" {
		current.cancelledBy = "initiator"
	}
	started := current.opening || current.result.State == wire.AdminRunAwaitingPassword ||
		current.result.State == wire.AdminRunRunning || current.result.State == wire.AdminRunTrial
	current.viewer = nil
	if !started {
		s.finish(current, wire.AdminRunState{State: wire.AdminRunCancelled}, s.clock())
	}
	out := *current
	s.mu.Unlock()
	if started {
		a.sendAdmin(r.machineID, wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: r.id, Reason: out.cancelledBy})
	} else {
		a.auditAdminRun(AuditAdminRunFinished, out, "cancelled", "")
	}
	a.publishAdminRunLocked(out)
	return out, nil
}

func (a *App) onAdminRunPrepared(machine string, ev wire.AdminRunPrepared) {
	r, ok := a.adminRuns.lookupID(ev.RunID)
	if !ok || r.machineID != machine {
		return
	}
	unlock := a.accessLock(r.owner, accessAdminPrefix+r.id)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	current := s.byID[r.id]
	if current == nil || current.result.State != wire.AdminRunPreparing || !s.clock().Before(current.expires) ||
		!ids.ValidSHA256Hex(ev.Fingerprint) || ev.TimeoutSeconds < 1 || ev.TimeoutSeconds > 600 {
		s.mu.Unlock()
		return
	}
	current.display, current.fingerprint, current.timeout = ev.Display, ev.Fingerprint, ev.TimeoutSeconds
	if current.prepareTimer != nil {
		current.prepareTimer.Stop()
		current.prepareTimer = nil
	}
	trial := ev.NoPasswordTrial && current.initiator.agent
	if trial {
		current.trial, current.result.State = true, wire.AdminRunTrial
		current.notifyChange()
	} else {
		current.makeCard(s.clock())
	}
	out := *current
	s.mu.Unlock()
	if trial && !a.sendAdmin(machine, wire.TypeAdminRunStart, wire.AdminRunStart{
		RunID: r.id, Mode: "trial", Request: r.request, Fingerprint: ev.Fingerprint, Locale: r.locale,
	}) {
		s.mu.Lock()
		s.finish(current, wire.AdminRunState{State: wire.AdminRunMachineOffline}, s.clock())
		out = *current
		s.mu.Unlock()
		a.auditAdminRun(AuditAdminRunFinished, out, "offline", "")
	}
	a.publishAdminRunLocked(out)
}

func (a *App) onAdminRunState(machine string, ev wire.AdminRunState) {
	if !wire.ValidAdminRunID(ev.RunID) {
		return
	}
	r, ok := a.adminRuns.lookupID(ev.RunID)
	if !ok {
		a.adminOrphan(machine, ev)
		return
	}
	if r.machineID != machine {
		return
	}
	unlock := a.accessLock(r.owner, accessAdminPrefix+r.id)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	current := s.byID[r.id]
	if current == nil || current.result.State.IsTerminal() || current.bootID != ev.BootID {
		s.mu.Unlock()
		return
	}
	now, before := s.clock(), current.result.State
	started, closeTerminal := false, false
	switch ev.State {
	case wire.AdminRunNeedsPassword:
		if before != wire.AdminRunTrial {
			s.mu.Unlock()
			return
		}
		if current.cancelledBy != "" {
			s.finish(current, wire.AdminRunState{State: wire.AdminRunCancelled}, now)
		} else {
			current.makeCard(now)
		}
	case wire.AdminRunAwaitingPassword:
		if before != wire.AdminRunRequested || !current.opening {
			s.mu.Unlock()
			return
		}
		current.opening = false
		closeTerminal = current.viewer == nil && current.cancelledBy == ""
		if !closeTerminal {
			current.result.State = ev.State
			current.notifyChange()
		}
	case wire.AdminRunRunning:
		if before != wire.AdminRunRequested && before != wire.AdminRunAwaitingPassword &&
			before != wire.AdminRunTrial && before != wire.AdminRunRunning {
			s.mu.Unlock()
			return
		}
		if current.started.IsZero() {
			started = true
			current.started, current.nopasswd = now, current.trial && !current.card || before == wire.AdminRunRequested
		}
		current.result.State, current.opening, current.unreachable = ev.State, false, false
		current.notifyChange()
	case wire.AdminRunSucceeded, wire.AdminRunFailed, wire.AdminRunAuthFailed,
		wire.AdminRunTimeout, wire.AdminRunCancelled, wire.AdminRunStale:
		if ev.State == wire.AdminRunCancelled && ev.Reason == "closed" {
			s.mu.Unlock()
			return
		}
		s.finish(current, ev, now)
	default:
		s.mu.Unlock()
		return
	}
	out := *current
	s.mu.Unlock()
	if closeTerminal {
		a.sendAdmin(machine, wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: r.id, Reason: "closed"})
	}
	if started {
		a.auditAdminRun(AuditAdminRunStarted, out, "ok", "")
	}
	if out.result.State.IsTerminal() {
		a.auditAdminRun(AuditAdminRunFinished, out, adminAuditResult(out.result.State), out.result.Reason)
		if out.trial && !out.card && !out.started.IsZero() {
			a.emitAdminTrialNotice(out)
		}
	}
	a.publishAdminRunLocked(out)
}

func (a *App) adminOrphan(machine string, ev wire.AdminRunState) {
	if !ev.Resync || ev.Target == "" {
		return
	}
	m, _ := a.registry.Get(machine)
	if ev.BootID != m.adminRunBootID {
		return
	}
	if !ev.State.IsTerminal() {
		a.sendAdmin(machine, wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: ev.RunID, Reason: "orphan"})
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !owned || owner == "" || isDevEscapeActor(owner) {
		return
	}
	s := &a.adminRuns
	s.mu.Lock()
	s.initLocked()
	key := machine + "/" + ev.BootID + "/" + ev.RunID
	if _, seen := s.orphans[key]; seen {
		s.mu.Unlock()
		return
	}
	s.orphans[key] = s.clock().Add(adminRecordTTL)
	s.mu.Unlock()
	a.auditAdminRun(AuditAdminRunFinished, adminRun{owner: owner, machineID: machine, request: wire.AdminRunRequest{Template: ev.Target}, result: ev},
		adminAuditResult(ev.State), "orphan=true")
}

func (a *App) onAdminOutput(machine string, f wire.Frame) {
	var out wire.AdminOutput
	if len(f.Payload) > 90<<10 || f.Decode(&out) != nil {
		return
	}
	r, ok := a.adminRuns.lookupID(out.RunID)
	if !ok || r.machineID != machine || r.viewer == nil {
		return
	}
	unlock := a.accessLock(r.owner, r.decisionID())
	defer unlock()
	r, ok = a.adminRuns.lookupID(out.RunID)
	if ok && r.viewer != nil && a.adminOwns(r.owner, machine) {
		r.viewer.enqueue(wire.Frame{Type: wire.TypeAdminOutput, Payload: f.Payload})
	}
}

func (a *App) adminRunsOnDaemonDisconnect(machine string) {
	a.updateAdminMachine(machine, "", false)
}

func (a *App) adminRunsOnDaemonHello(machine, boot string) {
	a.updateAdminMachine(machine, boot, true)
}

func (a *App) updateAdminMachine(machine, boot string, online bool) {
	s := &a.adminRuns
	s.mu.Lock()
	r := s.byID[s.active[machine]]
	if r == nil {
		s.mu.Unlock()
		return
	}
	id, owner := r.id, r.owner
	s.mu.Unlock()
	unlock := a.accessLock(owner, accessAdminPrefix+id)
	defer unlock()
	s.mu.Lock()
	r = s.byID[id]
	if r == nil || r.result.State.IsTerminal() {
		s.mu.Unlock()
		return
	}
	now := s.clock()
	if online {
		switch r.result.State {
		case wire.AdminRunRunning, wire.AdminRunTrial:
			if r.bootID != boot {
				r.outcomeKnown = new(false)
				s.finish(r, wire.AdminRunState{State: wire.AdminRunDaemonRestarted}, now)
			}
		case wire.AdminRunRequested:
			r.bootID, r.opening, r.viewer = boot, false, nil
		}
	} else {
		switch r.result.State {
		case wire.AdminRunAwaitingPassword:
			r.outcomeKnown = new(true)
			s.finish(r, wire.AdminRunState{State: wire.AdminRunMachineOffline}, now)
		case wire.AdminRunRunning, wire.AdminRunTrial:
			r.unreachable, r.viewer = true, nil
			r.offlineUntil = now.Add(time.Duration(r.timeout)*time.Second + adminOfflineGrace)
			r.notifyChange()
		case wire.AdminRunRequested:
			r.opening, r.viewer = false, nil
		}
	}
	out := *r
	s.mu.Unlock()
	if out.result.State.IsTerminal() {
		a.auditAdminRun(AuditAdminRunFinished, out, adminAuditResult(out.result.State), "")
	}
	a.publishAdminRunLocked(out)
}

func (a *App) sweepAdminRuns(ctx context.Context) {
	a.startSBJob(ctx, "sb.admin_runs.sweep", nil)
}

func (a *App) sweepAdminRunsOnce() {
	s := &a.adminRuns
	s.mu.Lock()
	now := s.clock()
	runs := make([]adminRun, 0, len(s.active))
	for _, id := range s.active {
		runs = append(runs, *s.byID[id])
	}
	for owner := range s.byOwner {
		s.trimOwner(owner, now)
	}
	for k, item := range s.idem {
		if !now.Before(item.until) {
			delete(s.idem, k)
		}
	}
	for k, until := range s.orphans {
		if !now.Before(until) {
			delete(s.orphans, k)
		}
	}
	s.mu.Unlock()
	for _, r := range runs {
		a.expireAdminRun(r.owner, r.id, now)
	}
}

func (a *App) expireAdminRun(owner, id string, now time.Time) {
	unlock := a.accessLock(owner, accessAdminPrefix+id)
	defer unlock()
	s := &a.adminRuns
	s.mu.Lock()
	r := s.byID[id]
	if r == nil || r.result.State.IsTerminal() {
		s.mu.Unlock()
		return
	}
	outcome := wire.AdminRunState{}
	switch {
	case r.result.State == wire.AdminRunPreparing && !now.Before(r.expires):
		outcome.State, outcome.Reason = wire.AdminRunFailed, "prepare_timeout"
	case r.result.State == wire.AdminRunRequested && !now.Before(r.expires):
		outcome.State = wire.AdminRunExpired
	case r.unreachable && !now.Before(r.offlineUntil):
		r.outcomeKnown = new(false)
		outcome.State = wire.AdminRunMachineOffline
	default:
		s.mu.Unlock()
		return
	}
	opening := r.opening
	s.finish(r, outcome, now)
	out := *r
	s.mu.Unlock()
	if opening {
		a.sendAdmin(r.machineID, wire.TypeAdminRunCancel, wire.AdminRunCancel{RunID: r.id, Reason: "timeout"})
	}
	a.auditAdminRun(AuditAdminRunFinished, out, adminAuditResult(out.result.State), out.result.Reason)
	a.publishAdminRunLocked(out)
}

func (a *App) adminRunActiveView(owner, machine string) *AdminRunActiveView {
	s := &a.adminRuns
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.byOwner[owner][s.active[machine]]
	if r == nil {
		return nil
	}
	return &AdminRunActiveView{RunID: r.id, Template: r.request.Template, Args: maps.Clone(r.request.Args), State: r.result.State}
}

func (a *App) adminDecisionView(r adminRun, viewing bool) decisionView {
	state := r.state()
	status := decisionPending
	if state == wire.AdminRunExpired {
		status = decisionExpired
	} else if state.IsTerminal() {
		status = decisionAnswered
	}
	initiatorKind := "user"
	if r.initiator.agent {
		initiatorKind = "agent"
	}
	machine := orDefault(a.machineNameOnly(r.machineID), r.machineID)
	dv := decisionView{
		ID: r.decisionID(), Kind: decisionKindAccess, Status: status, MachineID: r.machineID, CreatedAt: r.created,
		Question: r.display.Summary["zh"], Asker: decisionAsker{Name: r.initiator.name, Kind: initiatorKind},
		Access: &decisionAccess{
			Sub: accessSubAdmin, SourceID: r.id, CardStatus: string(state),
			Origin: accessParty{Name: r.initiator.name, Kind: initiatorKind},
			Target: accessParty{ID: r.machineID, Name: machine, Kind: "machine"},
			Admin: &ext.AccessAdmin{
				RunID: r.id, State: state, Kind: r.request.Kind, Template: r.request.Template, Summary: r.display.Summary,
				Command: r.display.Command, Full: r.display.Full, Lines: r.display.Lines, Initiator: ext.AccessAsker{Name: r.initiator.name},
				InitiatorKind: initiatorKind, TimeoutSeconds: r.timeout, ExitCode: r.result.ExitCode, Phase: r.result.Phase,
				Reason: r.result.Reason, ExitConfirmed: r.result.ExitConfirmed, CancelledBy: r.cancelledBy, OutcomeKnown: r.outcomeKnown,
				Unreachable: r.unreachable, Opens: r.opens, Viewing: viewing,
			},
		},
	}
	if !r.expires.IsZero() {
		dv.ExpiresAt = &r.expires
	}
	if !r.ended.IsZero() {
		dv.ResolvedAt = &r.ended
	}
	return dv
}

// Caller serializes changes to this run with its access lock. The store mutex
// must be released before publishing any decision, fleet frame, or notification.
func (a *App) publishAdminRunLocked(r adminRun) {
	if r.card {
		dv := a.adminDecisionView(r, false)
		a.broadcastAccessDecision(r.owner, dv)
		if r.viewer != nil {
			sendAdminToWeb(r.viewer, wire.TypeDecisionUpdated, a.adminDecisionView(r, true))
		}
		switch {
		case r.result.State.IsTerminal():
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			a.retractAccessNotice(ctx, r.owner, dv.ID)
			cancel()
		case r.result.State == wire.AdminRunRequested:
			a.emitAccessNotice(r.owner, dv)
		}
	}
	a.broadcastFleet()
}

func adminAuditResult(state wire.AdminRunStateName) string {
	switch state {
	case wire.AdminRunSucceeded:
		return "ok"
	case wire.AdminRunAuthFailed, wire.AdminRunTimeout, wire.AdminRunCancelled:
		return string(state)
	case wire.AdminRunMachineOffline:
		return "offline"
	case wire.AdminRunDaemonRestarted:
		return "unknown"
	default:
		return "error"
	}
}

func (a *App) auditAdminRun(kind AuditKind, r adminRun, result, reason string) {
	detail := make([]string, 0, 6)
	if r.initiator.agent {
		detail = append(detail, "initiator=agent:"+orDefault(r.initiator.session, r.initiator.name))
	}
	if r.nopasswd {
		detail = append(detail, "nopasswd=true")
	}
	if r.result.ExitCode != nil {
		detail = append(detail, fmt.Sprintf("exit=%d", *r.result.ExitCode))
	}
	if !r.started.IsZero() && !r.ended.IsZero() {
		detail = append(detail, fmt.Sprintf("duration=%ds", int(r.ended.Sub(r.started)/time.Second)))
	}
	if r.result.Phase != "" {
		detail = append(detail, "phase="+r.result.Phase)
	}
	if reason != "" {
		if reason != "orphan=true" {
			reason = "reason=" + reason
		}
		detail = append(detail, reason)
	}
	a.audit.Log(AuditEntry{Kind: kind, Actor: r.owner, MachineID: r.machineID, SessionID: r.initiator.session,
		Target: r.request.Template, Result: result, Detail: strings.Join(detail, "; ")})
}

func (a *App) emitAdminTrialNotice(r adminRun) {
	if !a.notifyEnabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	n, inserted, err := a.notify.Emit(ctx, notify.EmitInput{AccountID: r.owner, Type: notify.TypeAdminRunExecuted,
		Category: notify.CategorySecurity, Title: agenttext.T(agenttext.ZH, "admin_run.trial_notification", nil), Body: r.display.Summary["zh"],
		DedupeKey: "admin.run.executed:" + r.id})
	if err == nil && inserted && n != nil {
		a.PushNew(r.owner, n)
		a.RefreshUnread(context.Background(), r.owner)
	}
}

func init() {
	registerLoop("sb", "sweepAdminRuns", loopPhase("main.runStaleSweeper"), func(ctx context.Context, a *App) {
		a.sweepAdminRuns(ctx)
	})
}
