package relay

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// snapshotReads 是一次快照构建内的只读记忆，见 I1、I2。不加锁：只在建它的协程里用。
type snapshotReads struct {
	app *App

	pendingLoaded  bool
	pending        []PendingApproval
	resolvedLoaded bool
	resolved       []ResolvedApproval

	visible        map[string]visibleMachinesRead
	lanes          map[string]*snapshotLaneRows
	readinessMemo  map[string]snapshotReadinessRead
	runOptionsMemo map[string]snapshotRunOptionsRead
}

type visibleMachinesRead struct {
	ids    map[string]struct{}
	filter bool
	err    error
}

type snapshotLaneRows struct {
	deadline time.Time
	rev      uint64
	loaded   bool
	rows     []ActionLane
	ok       bool
	byKey    map[string]ActionLane
	lookups  map[string]snapshotLaneLookup
}

type snapshotLaneLookup struct {
	lane  ActionLane
	found bool
}

type snapshotReadinessRead struct {
	result wire.AgentReadiness
	err    error
}

type snapshotRunOptionsRead struct {
	rows map[string]agentRunOptionsSnapshot
	err  error
}

type snapshotReadsKey struct{}

func (a *App) newSnapshotReads() *snapshotReads {
	return &snapshotReads{app: a}
}

func withSnapshotReads(ctx context.Context, r *snapshotReads) context.Context {
	return context.WithValue(ctx, snapshotReadsKey{}, r)
}

func snapshotReadsFrom(ctx context.Context) *snapshotReads {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(snapshotReadsKey{}).(*snapshotReads)
	return r
}

func (r *snapshotReads) approvalsPending() []PendingApproval {
	if !r.pendingLoaded {
		r.pending = r.app.approvals.Pending()
		r.pendingLoaded = true
	}
	return r.pending
}

func (r *snapshotReads) approvalsResolved() []ResolvedApproval {
	if !r.resolvedLoaded {
		r.resolved = r.app.approvals.Resolved()
		r.resolvedLoaded = true
	}
	return r.resolved
}

func (r *snapshotReads) refreshApprovals() {
	r.pendingLoaded = false
	r.pending = nil
	r.resolvedLoaded = false
	r.resolved = nil
}

func (r *snapshotReads) visibleMachines(actor string) (map[string]struct{}, bool, error) {
	actor = strings.TrimSpace(actor)
	if r.visible == nil {
		r.visible = map[string]visibleMachinesRead{}
	}
	if memo, ok := r.visible[actor]; ok {
		return memo.ids, memo.filter, memo.err
	}
	a := r.app
	candidates := map[string]struct{}{}
	for _, id := range a.registry.IDs() {
		candidates[id] = struct{}{}
	}
	for _, id := range a.sessions.MachineIDs() {
		candidates[id] = struct{}{}
	}
	for _, p := range r.approvalsPending() {
		candidates[p.MachineID] = struct{}{}
	}
	for _, p := range r.approvalsResolved() {
		candidates[p.MachineID] = struct{}{}
	}
	var memo visibleMachinesRead
	if isDevEscapeActor(actor) {
		memo = visibleMachinesRead{ids: candidates}
	} else {
		memo.filter = true
		ids, ownedErr := a.authn.MachineIDsForOwnerChecked(actor)
		if ownedErr != nil {
			memo.err = ownedErr
		} else {
			for _, id := range ids {
				candidates[id] = struct{}{}
			}
			if a.shares != nil {
				for _, grant := range a.shares.LiveGrantsSnapshot() {
					if grant.GranteeAccount == actor {
						candidates[grant.MachineID] = struct{}{}
					}
				}
			}
			filtered := map[string]struct{}{}
			for id := range candidates {
				visible, visibleErr := a.machineVisibleToChecked(actor, id)
				if visibleErr != nil {
					memo.err = visibleErr
					break
				}
				if visible {
					filtered[id] = struct{}{}
				}
			}
			if memo.err == nil {
				memo.ids = filtered
			}
		}
	}
	r.visible[actor] = memo
	return memo.ids, memo.filter, memo.err
}

func (r *snapshotReads) laneMemo(t AgentTask) *snapshotLaneRows {
	if r.lanes == nil {
		r.lanes = map[string]*snapshotLaneRows{}
	}
	memo := r.lanes[t.ID]
	if memo == nil {
		memo = &snapshotLaneRows{deadline: time.Now().Add(2 * time.Second), byKey: map[string]ActionLane{}}
		r.lanes[t.ID] = memo
	}
	return memo
}

func (r *snapshotReads) laneDeadline(t AgentTask) time.Time {
	return r.laneMemo(t).deadline
}

func (r *snapshotReads) laneRows(t AgentTask) ([]ActionLane, bool) {
	rows, _, ok := r.laneRowsWithRev(t)
	return rows, ok
}

func (r *snapshotReads) laneRowsWithRev(t AgentTask) ([]ActionLane, uint64, bool) {
	memo := r.laneMemo(t)
	if memo.loaded {
		return memo.rows, memo.rev, memo.ok
	}
	if r.app.dossier == nil || !time.Now().Before(memo.deadline) {
		memo.loaded = true
		return nil, 0, false
	}
	ctx, cancel := context.WithDeadline(context.Background(), memo.deadline)
	rows, err := r.app.dossier.ListLanes(ctx, t.Owner, t.ID)
	cancel()
	if err != nil {
		if r.app.laneNames.shouldWarn(t.ID, time.Now()) {
			r.app.log.Warn("relay: 读分路名称失败，会话名称暂用会话自己的标题", zap.String("task", t.ID), zap.Error(err))
		}
		memo.loaded = true
		return nil, 0, false
	}
	memo.rows, memo.rev, memo.ok, memo.loaded = rows, t.DossierRev, true, true
	for _, l := range rows {
		memo.byKey[l.LaneKey] = l
	}
	return rows, memo.rev, true
}

func (r *snapshotReads) lane(t AgentTask, laneKey string) (ActionLane, bool) {
	rows, ok := r.laneRows(t)
	if !ok {
		return ActionLane{}, false
	}
	memo := r.lanes[t.ID]
	if l, found := memo.byKey[laneKey]; found {
		return l, true
	}
	if len(rows) < laneListLimit {
		return ActionLane{}, false
	}
	if memo.lookups == nil {
		memo.lookups = map[string]snapshotLaneLookup{}
	}
	if got, checked := memo.lookups[laneKey]; checked {
		return got.lane, got.found
	}
	if !time.Now().Before(memo.deadline) {
		memo.lookups[laneKey] = snapshotLaneLookup{}
		return ActionLane{}, false
	}
	ctx, cancel := context.WithDeadline(context.Background(), memo.deadline)
	l, found, err := r.app.dossier.GetLane(ctx, t.Owner, t.ID, laneKey)
	cancel()
	if err != nil {
		l, found = ActionLane{}, false
	}
	memo.lookups[laneKey] = snapshotLaneLookup{lane: l, found: found}
	return l, found
}

func (r *snapshotReads) readiness(ctx context.Context, machine, agent string) (wire.AgentReadiness, error) {
	if isDSHVendor(agent) {
		agent = "deepseek"
	}
	key := agentRunOptionsKey(machine, agent)
	if r.readinessMemo != nil {
		if memo, ok := r.readinessMemo[key]; ok {
			return memo.result, memo.err
		}
	}
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	readCtx = withSnapshotReads(readCtx, nil)
	result, err := r.app.latestAgentReadiness(readCtx, machine, agent)
	if r.readinessMemo == nil {
		r.readinessMemo = map[string]snapshotReadinessRead{}
	}
	r.readinessMemo[key] = snapshotReadinessRead{result: result, err: err}
	return result, err
}

func (r *snapshotReads) runOptions(ctx context.Context, machine string) (map[string]agentRunOptionsSnapshot, error) {
	if r.runOptionsMemo != nil {
		if memo, ok := r.runOptionsMemo[machine]; ok {
			return memo.rows, memo.err
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	rows, err := r.app.agentOptions.ListAgentRunOptions(callCtx, []string{machine})
	if r.runOptionsMemo == nil {
		r.runOptionsMemo = map[string]snapshotRunOptionsRead{}
	}
	r.runOptionsMemo[machine] = snapshotRunOptionsRead{rows: rows, err: err}
	return rows, err
}

func (a *App) buildApprovalSnapshot(r *snapshotReads) approvalSnapshot {
	if r == nil {
		r = a.newSnapshotReads()
	}
	pending := r.approvalsPending()
	return approvalSnapshot{
		Pending:  pending,
		Resolved: r.approvalsResolved(),
		Count:    len(pending),
	}
}

// buildApprovalSnapshotFor 构建按 owner 过滤后的审批快照（pending + resolved 都只含可见机器）。
func (a *App) buildApprovalSnapshotFor(r *snapshotReads, actor string) approvalSnapshot {
	if r == nil {
		r = a.newSnapshotReads()
	}
	owned, filter := a.snapshotMachineIDsFor(r, actor)
	if !filter {
		return a.buildApprovalSnapshot(r)
	}
	pending := make([]PendingApproval, 0)
	for _, p := range r.approvalsPending() {
		if _, ok := owned[p.MachineID]; ok {
			pending = append(pending, p)
		}
	}
	resolved := make([]ResolvedApproval, 0)
	for _, p := range r.approvalsResolved() {
		if _, ok := owned[p.MachineID]; ok {
			resolved = append(resolved, p)
		}
	}
	return approvalSnapshot{Pending: pending, Resolved: resolved, Count: len(pending)}
}
