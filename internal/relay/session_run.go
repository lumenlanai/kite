package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

const (
	sessionRunReconcilePageSize = 1000

	sessionRunTypeAgent = "agent"
	sessionRunTypeTUI   = "tui"
	sessionRunTypeACP   = "acp"
	sessionRunTypeShell = "shell"

	sessionRunStateActive    = "active"
	sessionRunStateSuspended = "suspended"
	sessionRunStateEnded     = "ended"
)

// SessionRun is the deliberately content-free operations projection of one
// continuous period in which a session was running. A resume creates a new run.
// Workspace, title, prompts, terminal output and archives must never be added here.
type SessionRun = ext.SessionRun

type SessionRunQuery = ext.SessionRunQuery

type SessionRunRepo interface {
	StartRun(context.Context, SessionRun) (bool, error)
	TransitionCurrent(context.Context, string, time.Time, string, string) (bool, error)
	Query(context.Context, SessionRunQuery) ([]SessionRun, error)
}

type memSessionRunRepo struct {
	mu       sync.RWMutex
	runs     map[string]SessionRun
	activeBy map[string]string
}

func newMemSessionRunRepo() *memSessionRunRepo {
	return &memSessionRunRepo{runs: make(map[string]SessionRun), activeBy: make(map[string]string)}
}

func (r *memSessionRunRepo) StartRun(_ context.Context, run SessionRun) (bool, error) {
	run, err := normalizeSessionRun(run)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.activeBy[run.SessionID]; exists {
		return false, nil
	}
	// A resume replaces the previous suspended current projection. Historical
	// run timing/reason remain intact; only its current-session state closes.
	for runID, previous := range r.runs {
		if previous.SessionID == run.SessionID && previous.State == sessionRunStateSuspended {
			previous.State = sessionRunStateEnded
			r.runs[runID] = previous
		}
	}
	r.runs[run.RunID] = run
	r.activeBy[run.SessionID] = run.RunID
	return true, nil
}

func (r *memSessionRunRepo) TransitionCurrent(_ context.Context, sessionID string, endedAt time.Time, reason, state string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !textx.Bounded(sessionID, maxIDLen) || endedAt.IsZero() ||
		(state != sessionRunStateSuspended && state != sessionRunStateEnded) {
		return false, errors.New("session run: invalid close")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	runID, ok := r.activeBy[sessionID]
	if !ok {
		if state == sessionRunStateEnded {
			for candidateID, candidate := range r.runs {
				if candidate.SessionID == sessionID && candidate.State == sessionRunStateSuspended {
					candidate.State = sessionRunStateEnded
					r.runs[candidateID] = candidate
					return true, nil
				}
			}
		}
		return false, nil
	}
	run := r.runs[runID]
	ended := endedAt.UTC()
	if ended.Before(run.StartedAt) {
		ended = run.StartedAt
	}
	run.EndedAt = &ended
	run.EndReason = normalizeSessionRunEndReason(reason)
	run.State = state
	r.runs[runID] = run
	delete(r.activeBy, sessionID)
	return true, nil
}

func (r *memSessionRunRepo) Query(_ context.Context, q SessionRunQuery) ([]SessionRun, error) {
	q = normalizeSessionRunQuery(q)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SessionRun, 0)
	for _, run := range r.runs {
		if !sessionRunMatches(run, q) {
			continue
		}
		out = append(out, run)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].RunID > out[j].RunID
		}
		return out[i].StartedAt.After(out[j].StartedAt)
	})
	if len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

func normalizeSessionRun(run SessionRun) (SessionRun, error) {
	run.RunID = strings.TrimSpace(run.RunID)
	run.AccountID = strings.TrimSpace(run.AccountID)
	run.MachineID = strings.TrimSpace(run.MachineID)
	run.SessionID = strings.TrimSpace(run.SessionID)
	rawAgent := strings.TrimSpace(run.Agent)
	rawVendor := strings.TrimSpace(run.Vendor)
	run.SessionType = normalizeSessionRunType(run.SessionType)
	run.StartReason = normalizeSessionRunStartReason(run.StartReason)
	run.State = sessionRunStateActive
	if run.RunID == "" || run.AccountID == "" || run.MachineID == "" || run.SessionID == "" || run.StartedAt.IsZero() ||
		!textx.Bounded(run.RunID, maxIDLen) || !textx.Bounded(run.AccountID, maxIDLen) ||
		!textx.Bounded(run.MachineID, maxIDLen) || !textx.Bounded(run.SessionID, maxIDLen) ||
		!textx.Bounded(rawAgent, 64) || !textx.Bounded(rawVendor, 64) {
		return SessionRun{}, errors.New("session run: invalid run")
	}
	// Operations dimensions use a closed codebook. Custom executable names and
	// unknown protocol values are never surfaced as raw UI keys.
	if run.SessionType == sessionRunTypeShell {
		run.Agent, run.Vendor = "shell", "system"
	} else if spec, ok := wire.VendorSpecByName(rawAgent); ok {
		run.Agent, run.Vendor = spec.Name, spec.Vendor
	} else if spec, ok := wire.VendorSpecByName(rawVendor); ok {
		run.Agent, run.Vendor = spec.Name, spec.Vendor
	} else {
		run.Agent, run.Vendor = "other", "other"
	}
	run.StartedAt = run.StartedAt.UTC()
	run.EndedAt = nil
	run.EndReason = ""
	return run, nil
}

func normalizeSessionRunStartReason(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "resume", "resumed":
		return "resumed"
	default:
		return "started"
	}
}

func normalizeSessionRunType(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case sessionRunTypeShell:
		return sessionRunTypeShell
	case sessionRunTypeACP:
		return sessionRunTypeACP
	case sessionRunTypeTUI:
		return sessionRunTypeTUI
	default:
		return sessionRunTypeAgent
	}
}

// normalizeSessionRunEndReason is the single operations codebook. Protocol and
// vendor strings are never projected verbatim into the operations API.
func normalizeSessionRunEndReason(reason string) string {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	switch normalized {
	case "completed", "complete", "ok", "done", "exit", "exited", "closed":
		return "completed"
	case "killed", "kill", "user_killed", "close_forced":
		return "killed"
	case "machine_offline", "offline":
		return "machine_offline"
	case "relay_restart":
		return "relay_restart"
	case "daemon_restart":
		return "daemon_restart"
	case "daemon_replaced":
		return "daemon_replaced"
	case "ended_no_resume", "resume_no_context":
		return "resume_unavailable"
	case "suspended", "suspend":
		return "suspended"
	case "spawn_failed", "failed", "error", "crashed":
		return "failed"
	default:
		if strings.HasPrefix(normalized, "exit_") {
			return "failed"
		}
		return "other"
	}
}

func normalizeSessionRunQuery(q SessionRunQuery) SessionRunQuery {
	q.AccountID = strings.TrimSpace(q.AccountID)
	q.MachineID = strings.TrimSpace(q.MachineID)
	q.SessionID = strings.TrimSpace(q.SessionID)
	q.CursorID = strings.TrimSpace(q.CursorID)
	q.CursorAt = q.CursorAt.UTC()
	if q.CursorAt.IsZero() || q.CursorID == "" || !textx.Bounded(q.CursorID, maxIDLen) {
		q.CursorAt = time.Time{}
		q.CursorID = ""
	}
	if q.Limit <= 0 || q.Limit > 1000 {
		q.Limit = 1000
	}
	return q
}

func sessionRunMatches(run SessionRun, q SessionRunQuery) bool {
	// Active queries intentionally ignore the lower historical bound: otherwise a
	// long-running session would disappear from "currently active" statistics.
	// Historical queries use interval overlap rather than start-within-window:
	// a run that began before the window but ended inside it still contributes to
	// the authoritative duration after the caller clips it to the requested range.
	if !q.ActiveOnly && !q.CurrentOnly && !q.From.IsZero() && run.EndedAt != nil && !run.EndedAt.After(q.From) {
		return false
	}
	if !q.To.IsZero() && !run.StartedAt.Before(q.To) {
		return false
	}
	if !q.CursorAt.IsZero() {
		if run.StartedAt.After(q.CursorAt) || (run.StartedAt.Equal(q.CursorAt) && run.RunID >= q.CursorID) {
			return false
		}
	}
	if q.AccountID != "" && run.AccountID != q.AccountID {
		return false
	}
	if q.MachineID != "" && run.MachineID != q.MachineID {
		return false
	}
	if q.SessionID != "" && run.SessionID != q.SessionID {
		return false
	}
	if q.ActiveOnly {
		return run.State == sessionRunStateActive
	}
	if q.CurrentOnly {
		return run.State == sessionRunStateActive || run.State == sessionRunStateSuspended
	}
	return true
}

type sessionRunTracker struct {
	repo  SessionRunRepo
	authn Authn
	log   *zap.Logger
	now   func() time.Time
}

func newSessionRunTracker(repo SessionRunRepo, authn Authn, log *zap.Logger) *sessionRunTracker {
	if repo == nil {
		return nil
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &sessionRunTracker{repo: repo, authn: authn, log: log, now: time.Now}
}

func (t *sessionRunTracker) Start(sess Session, reason string) {
	if t == nil || t.repo == nil {
		return
	}
	accountID := strings.TrimSpace(sess.StartedBy)
	if accountID == "" {
		if t.authn == nil {
			t.log.Warn("relay: session run skipped because account resolver is unavailable", zap.String("machine", sess.MachineID))
			return
		}
		owner, owned, err := lookupMachineOwner(t.authn, sess.MachineID)
		if err != nil {
			t.log.Warn("relay: session run account lookup unavailable", zap.String("machine", sess.MachineID), zap.Error(err))
			return
		}
		if !owned || strings.TrimSpace(owner) == "" {
			t.log.Warn("relay: session run skipped because account is unresolved", zap.String("machine", sess.MachineID))
			return
		}
		accountID = strings.TrimSpace(owner)
	}
	if !textx.Bounded(accountID, maxIDLen) {
		t.log.Warn("relay: session run skipped because account id is invalid", zap.String("machine", sess.MachineID))
		return
	}
	kind := sessionRunTypeAgent
	switch {
	case sess.Kind == wire.SessionKindShell:
		kind = sessionRunTypeShell
	case sess.Transport == wire.SessionTransportACP:
		kind = sessionRunTypeACP
	case sess.TUI:
		kind = sessionRunTypeTUI
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := t.repo.StartRun(ctx, SessionRun{
		RunID: uuid.NewString(), AccountID: accountID, MachineID: sess.MachineID,
		SessionID: sess.ID, Agent: sess.Agent, Vendor: sess.Vendor,
		SessionType: kind, StartReason: normalizeSessionRunStartReason(reason), StartedAt: t.now().UTC(),
	})
	if err != nil {
		t.log.Warn("relay: persist session run start failed", zap.String("session", sess.ID), zap.Error(err))
	}
}

func (t *sessionRunTracker) Transition(sessionID, reason, state string) {
	if t == nil || t.repo == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := t.repo.TransitionCurrent(ctx, sessionID, t.now().UTC(), reason, state)
	if err != nil {
		t.log.Warn("relay: persist session run transition failed", zap.String("session", sessionID), zap.Error(err))
	}
}

// Reconcile closes stale active projections left by a crash between the durable
// session transition and its best-effort operations write. It only inspects the
// content-free run repo and Session snapshots.
func (t *sessionRunTracker) Reconcile(sessions map[string]Session) {
	if t == nil || t.repo == nil {
		return
	}
	query := SessionRunQuery{CurrentOnly: true, Limit: sessionRunReconcilePageSize}
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		runs, err := t.repo.Query(ctx, query)
		cancel()
		if err != nil {
			t.log.Warn("relay: reconcile active session runs failed", zap.Error(err))
			return
		}
		for _, run := range runs {
			sess, exists := sessions[run.SessionID]
			if exists && sess.Running && sess.SuspendedAt == nil {
				if run.State == sessionRunStateActive {
					continue
				}
				// Recover a crash between the durable session resume and the
				// best-effort operations projection update.
				t.Start(sess, "resumed")
				continue
			}
			reason := "other"
			if exists && sess.Code != "" {
				reason = sess.Code
			}
			state := sessionRunStateEnded
			if exists && sess.EndedAt == nil && sess.SuspendedAt != nil {
				state = sessionRunStateSuspended
			}
			if run.State == state {
				continue
			}
			t.Transition(run.SessionID, reason, state)
		}
		if len(runs) < sessionRunReconcilePageSize {
			return
		}
		last := runs[len(runs)-1]
		query.CursorAt, query.CursorID = last.StartedAt, last.RunID
	}
}
