package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// This view is shared by web snapshots, session pages and both MCP transports.
type sessionActionView struct {
	ID       string `json:"id"`
	Codename string `json:"codename,omitempty"`
	Kind     string `json:"kind"`
	Role     string `json:"role"`
}

func lightActionKind(t AgentTask) string {
	if t.hasCodename() {
		return "codename"
	}
	return "light"
}

// The caller account owns companion/dispatch actions, including on shared machines.
// Legacy rows use the same established fallback as session archives; an unresolved
// machine owner remains unresolved. Never assign a synthetic account.
func sessionActionOwner(s Session, machineOwner func(string) (string, bool, error), visible func(string, string) (bool, error)) (string, error) {
	if owner := archiveAccountFor("", s); owner != "" {
		if s.MachineID == "" && s.ServerID != "" && s.Operator == "" && wire.IsTerminalKind(s.Kind) {
			// Hosted terminal admission has already bound StartedBy to the
			// authorized opener. Hosted terminals have no machine to check.
			return owner, nil
		}
		allowed, err := visible(owner, s.MachineID)
		if err != nil || !allowed {
			return "", err // An unauthorized claimed starter never falls back to the machine owner.
		}
		return owner, nil
	}
	owner, found, err := machineOwner(s.MachineID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return owner, nil
}
func sessionLightActionID(id string, migrated bool) string {
	sum := sha256.Sum256([]byte(id))
	prefix := "tk_s"
	if migrated {
		prefix = "tk_m"
	}
	return prefix + hex.EncodeToString(sum[:])[:24]
}

var errSessionActionRequired = errors.New("session_action_required")

type sessionActionPolicy struct {
	tasks      AgentTaskStore
	grants     *actionGrantStore
	invalidate func(string)
	owner      func(Session) (string, error)
	// required is used by isolated stores; persistent stores read the durable flag
	// on every Start, so completing/rolling back an offline job takes effect live.
	required bool
}

func (s *SessionStore) prepareLightAction(snap *Session) (*AgentTask, error) {
	if snap.TaskID != "" || s.lightActions == nil || s.lightActions.owner == nil {
		return nil, nil
	}
	owner, err := s.lightActions.owner(*snap)
	if err != nil {
		return nil, err
	}
	if owner == "" {
		return nil, nil
	}
	t := AgentTask{ID: sessionLightActionID(snap.ID, false), Owner: owner, Title: taskTitleFrom(snap.Title), MainSessionID: snap.ID, Origin: "session", CreatedAt: snap.StartedAt, UpdatedAt: snap.UpdatedAt, EndedAt: snap.EndedAt}
	if t.EndedAt != nil {
		t.EndReason = taskEndSessionsEnded
	}
	snap.TaskID, snap.TaskRole = t.ID, taskRoleMain
	return &t, nil
}

// Start is the only registration boundary. The invariant lives here, including
// raw stores with no App hooks, and never depends on which caller starts a shell.
func (s *SessionStore) persistSessionStart(snap *Session, t *AgentTask) error {
	if repo, ok := s.repo.(*mysqlSessionRepo); ok {
		return repo.saveSessionStart(snap, t)
	}
	if s.lightActions == nil {
		return s.saveSession(*snap)
	}
	if s.lightActions != nil && s.lightActions.required && snap.TaskID == "" {
		return errSessionActionRequired
	}
	// In-memory fallback has no durable transaction. Hold the action reader while
	// persisting the session, then publish its action before the hot session.
	if tasks, ok := s.lightActions.tasks.(*memAgentTaskStore); ok {
		return s.persistMemorySessionStartCA2(tasks, snap, t)
	}

	if t == nil {
		return s.saveSession(*snap)
	}
	// Wrapped repositories must explicitly implement the atomic pair boundary;
	// sequential writes with compensating deletion lose data after a crash.
	return errors.New("session_action_atomic_store_required")
}
func (r *mysqlSessionRepo) saveSessionStart(snap *Session, t *AgentTask) error {
	return r.saveSessionStartCA2(snap, t)
}

func insertLightAction(ctx context.Context, tx *sql.Tx, t AgentTask) error {
	return insertLightActionCA2(ctx, tx, t)
}

// A short timeout makes this resolver usable by both startup and the offline job.
func lightActionMachineOwner(db *sql.DB) func(string) (string, bool, error) {
	return lightActionMachineOwnerCA1(db)
}

func validActionKind(include string) bool {
	return include == "" || include == "codename" || include == "light" || include == "all"
}

// Preserve legacy companion/dispatch records while L2 adds full light browsing.
func defaultActionVisible(t AgentTask) bool {
	return t.hasCodename() || (t.Origin != "session" && t.Origin != "migrated")
}
func actionKindPredicate(kind string) string {
	switch kind {
	case "":
		return " AND (codename<>'' OR origin NOT IN ('session','migrated'))"
	case "codename":
		return " AND codename<>''"
	case "light":
		return " AND codename=''"
	default:
		return ""
	}
}
func matchesActionKind(t AgentTask, include string) bool {
	if include == "all" {
		return true
	}
	if include == "light" {
		return !t.hasCodename()
	}
	if include == "codename" {
		return t.hasCodename()
	}
	return defaultActionVisible(t)
}
func (s *memAgentTaskStore) ListTasksByKind(_ context.Context, owner, include string, limit int) ([]AgentTask, error) {
	if !validActionKind(include) {
		return nil, errAgentTaskInvalid
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows := []AgentTask{}
	for _, t := range s.tasks {
		if t.Owner == owner && t.DeletedAt == nil && matchesActionKind(t, include) {
			rows = append(rows, t)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].CreatedAt.After(rows[j].CreatedAt)
	})
	if n := clampTaskListLimit(limit); len(rows) > n {
		rows = rows[:n]
	}
	return rows, nil
}
func (s *mysqlAgentTaskStore) ListTasksByKind(ctx context.Context, owner, include string, limit int) ([]AgentTask, error) {
	return s.listTasksByKindCA2(ctx, owner, include, limit)
}
func insertLightActionDispatcher(ctx context.Context, tx *sql.Tx, t AgentTask, s Session) error {
	if s.DispatchedBySession == "" && s.DispatchedByCredential == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO agent_task_dispatchers (task_id,owner,by_session,by_credential,created_at) VALUES (?,?,?,?,?)`, t.ID, t.Owner, s.DispatchedBySession, s.DispatchedByCredential, t.CreatedAt.UTC())
	return err
}

func (s *SessionStore) persistLightLifecycle(snap Session) (bool, error) {
	if s.lightActions == nil || snap.TaskID == "" || snap.EndedAt == nil || snap.taskEndDeferred {
		return false, nil
	}
	if repo, ok := s.repo.(*memSessionRepo); ok {
		if tasks, ok := s.lightActions.tasks.(*memAgentTaskStore); ok {
			return s.persistMemoryLightLifecycleCA2(tasks, repo, snap)
		}
	}
	return false, nil
}

// A lightweight action follows the conversation title until explicitly renamed.
// Keep this at the metadata writer, so AI titles and all user rename paths agree.
func (s *SessionStore) syncLightActionTitle(snap Session, previous string) {
	if s.lightActions == nil {
		return
	}
	if tasks, ok := s.lightActions.tasks.(*memAgentTaskStore); ok {
		if err := syncMemoryLightTitleCA2(tasks, snap, previous); err != nil {
			return
		}
	}
	if s.lightActions.invalidate != nil {
		s.lightActions.invalidate(snap.TaskID)
	}
}
func (r *mysqlSessionRepo) updateLightSessionTitle(snap Session) error {
	return r.updateLightSessionTitleCA2(snap)
}

// An action can keep running conversations when it ends. Move each into a fresh
// light action atomically; reusing tk_s(session) would collide after a handoff.
func (s *SessionStore) releaseTaskSession(id, from, owner string) error {
	lock := s.sessionWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	next, ok := s.Get(id)
	if !ok || next.TaskID != from {
		return nil
	}
	if s.lightActions == nil {
		return errSessionActionRequired
	}
	// EndTask's established owner remains authoritative after sharing is revoked.
	if owner == "" {
		return errSessionActionRequired
	}
	now := time.Now().UTC()
	t := AgentTask{ID: newTaskID(), Owner: owner, Title: taskTitleFrom(next.Title), MainSessionID: id, Origin: "session", CreatedAt: now, UpdatedAt: now}
	next.taskUpdateFrom = from
	next.taskFreshLight = true
	next.TaskID, next.TaskRole, next.TaskLane = t.ID, taskRoleMain, ""
	if r, ok := s.repo.(*mysqlSessionRepo); ok {
		if err := r.releaseTaskSessionCA2(id, from, t); err != nil {
			return err
		}
	} else if tasks, ok := s.lightActions.tasks.(*memAgentTaskStore); ok {
		if err := s.releaseMemoryTaskSessionCA2(tasks, next, t); err != nil {
			return err
		}
	} else {
		return errors.New("session_action_atomic_store_required")
	}
	s.mu.Lock()
	if current := s.sessions[id]; current != nil {
		current.TaskID, current.TaskRole, current.TaskLane = next.TaskID, next.TaskRole, next.TaskLane
	}
	s.mu.Unlock()
	if s.lightActions.invalidate != nil {
		s.lightActions.invalidate(t.ID)
	}
	return nil
}

// Historical rows are not new registration requests. Assigned action ownership
// wins; an unassigned claimed starter must have held a token or share at least once.
func lightActionHistoricalOwner(ctx context.Context, db *sql.DB, s Session) (string, error) {
	if s.TaskID != "" {
		owner, err := historicalTaskOwnerCA2(ctx, db, s.TaskID)
		if err == nil {
			return owner, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return sessionActionOwner(s, lightActionMachineOwner(db), func(owner, machine string) (bool, error) {
		return historicalShareVisibleSB(ctx, db, owner, machine)
	})
}

// A standalone conversation becomes an explicit dispatch action when its owner
// first dispatches work. Keep the same ID and ownership, but stop hiding it with
// session-only actions in the pre-L2 web list. Other origins remain unchanged.
func (s *memAgentTaskStore) MarkTaskDispatched(ctx context.Context, owner, id string) (AgentTask, error) {
	return s.markTaskDispatchedCA2(ctx, owner, id)
}

func (s *mysqlAgentTaskStore) MarkTaskDispatched(ctx context.Context, owner, id string) (AgentTask, error) {
	return s.markTaskDispatchedCA2(ctx, owner, id)
}
