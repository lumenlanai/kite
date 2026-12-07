package relay

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/robinsync"
	"github.com/lumenlanai/kite/kit/jsonx"
)

// cover.Code identifies one AC; merge and production evidence never imply that
// every AC of a plan item has passed. Empty Code remains a dispatch-only cover.
func robinLaneJobs(governance string, l ActionLane, operation, stage, event, ref string, now time.Time) ([]robinsync.Job, error) {
	g, err := governanceOf(AgentTask{GovernanceJSON: governance})
	if err != nil {
		return nil, err
	}
	out := []robinsync.Job{}
	if !g.Binding.hasProjects() || l.Contract == nil {
		return out, nil
	}
	for _, c := range l.Contract.Covers {
		if c.Kind != "robin_plan_item" {
			continue
		}
		p, ok := g.Binding.project(c.ProjectID)
		if !ok {
			continue
		}
		m := c.MilestoneID
		if m == "" && len(p.MilestoneIDs) == 1 {
			m = p.MilestoneIDs[0]
		}
		if m != "" && !slices.Contains(p.MilestoneIDs, m) {
			continue
		}
		if operation == "evidence" {
			when := c.EvidenceStage
			if when == "" {
				when = "merge"
			}
			if when != stage {
				continue
			}
		}
		target := robinsync.Target{ProjectID: p.RobinProjectID, MilestoneID: m, PlanItemID: c.PlanItemID, Code: strings.ToUpper(c.Code)}
		if m == "" {
			target.MilestoneScope = slices.Clone(p.MilestoneIDs)
		}
		j := robinsync.NewJob(l.Owner, l.TaskID, l.LaneKey, event, operation, target, ref, now)
		if operation == "evidence" && c.Code == "" {
			j.ErrorCode = "acceptance_mapping_required"
		}
		out = append(out, j)
	}
	return out, nil
}

// enqueueRobinLaneTx uses the authenticated input transition. A reservation
// snapshot or declaration-only write must not replay the lane's old state.
func enqueueRobinLaneTx(ctx context.Context, tx *sql.Tx, l ActionLane, in ActionLane, label string) error {
	operation, event, ref := "", "", ""
	if in.Status == laneStatusRunning && in.SessionID != "" && l.Status == laneStatusRunning {
		operation = "start"
		event = l.SessionID
	}
	if in.Status == laneStatusDone && l.Status == laneStatusDone && l.Contract != nil {
		for _, d := range l.Contract.Deliverables {
			if d.Type == "pr" {
				ref = d.Value
			}
		}
		if ref != "" {
			operation = "evidence"
		}
	}
	if l.Contract == nil || operation == "" {
		return nil
	}
	task, err := readTaskFreshCA2(ctx, tx, l.Owner, l.TaskID, false, false)
	if err != nil {
		return err
	}
	governance, host := task.GovernanceJSON, task.MainSessionID
	actor := in.SyncActor
	if operation == "evidence" && (actor == nil || (actor.Kind == dossierActorSession && (actor.ID == "" || actor.ID != host))) {
		return nil
	}
	jobs, err := robinLaneJobs(governance, l, operation, "merge", event, ref, l.UpdatedAt)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err = robinsync.EnqueueTx(ctx, tx, j, label); err != nil {
			return err
		}
	}
	return nil
}

// Production receipts are explicit structured facts, not inferred from prose.
// Ordinary launch instructions and Markdown reports never submit AC evidence.
type robinProductionReceipt struct {
	Schema      string `json:"schema"`
	LaneKey     string `json:"laneKey"`
	EvidenceRef string `json:"evidenceRef"`
}

func enqueueRobinReceiptTx(ctx context.Context, tx *sql.Tx, p ActionDocPut, label string) error {
	if !strings.HasPrefix(p.Path, "投产回执/") || !strings.HasSuffix(p.Path, ".json") {
		return nil
	}
	var r robinProductionReceipt
	if jsonx.DecodeStrict(p.Content, &r) != nil || r.Schema != "kite.production-receipt.v1" || !validLaneKey(r.LaneKey) || !validRobinEvidenceRef(r.EvidenceRef) {
		return errors.New("invalid_production_receipt")
	}
	l, err := scanActionLane(tx.QueryRowContext(ctx, `SELECT `+actionLaneColumns+` FROM agent_task_lanes WHERE owner=? AND task_id=? AND lane_key=? FOR UPDATE`, p.Owner, p.TaskID, r.LaneKey))
	if err != nil {
		return err
	}
	task, readErr := readTaskFreshCA2(ctx, tx, p.Owner, p.TaskID, false, false)
	if readErr != nil {
		return readErr
	}
	governance := task.GovernanceJSON
	jobs, err := robinLaneJobs(governance, l, "evidence", "production", p.Path, r.EvidenceRef, p.Now)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err = robinsync.EnqueueTx(ctx, tx, j, label); err != nil {
			return err
		}
	}
	return nil
}
func validRobinEvidenceRef(ref string) bool {
	if len(ref) == 0 || len(ref) > 512 {
		return false
	}
	for _, c := range ref {
		if c < 32 || c == 127 {
			return false
		}
	}
	return strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "kite-action://")
}
func (a *App) robinSyncSQL() (robinsync.SQL, bool) {
	s, ok := a.dossier.(*mysqlActionDossierStore)
	if !ok || s.pg == nil {
		return robinsync.SQL{}, false
	}
	return robinsync.SQL{DB: s.pg.db, LogLabel: a.textOverlay.Unit("eco.rt.robin_sync.log", nil)}, true
}
func (a *App) wakeRobinSync() {
	a.kickSA("robin.sync")
	select {
	case a.robinSyncWake <- struct{}{}:
	default:
	}
}
func (a *App) runRobinSync(ctx context.Context) {
	a.startSAJobs(ctx, "robin.sync")
}
