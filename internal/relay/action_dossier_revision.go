package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

const logKindDossierRevision = "dossier_revision"

// dossier_rev is a change cursor. Only the objects being changed participate
// in optimistic concurrency; revision zero represents pre-migration history.
type dossierObjectConflict struct {
	Object          string    `json:"object"`
	Key             string    `json:"key"`
	YourRevision    uint64    `json:"yourRevision"`
	CurrentRevision uint64    `json:"currentRevision"`
	ChangedAt       time.Time `json:"changedAt"`
	ChangedBy       string    `json:"changedBy"`
	YourVersion     *int      `json:"yourVersion,omitempty"`
	CurrentVersion  *int      `json:"currentVersion,omitempty"`
}
type dossierConflictError struct {
	Revision  uint64                  `json:"dossierRevision"`
	Conflicts []dossierObjectConflict `json:"conflicts"`
}

func (e *dossierConflictError) Error() string        { return "conflict" }
func (e *dossierConflictError) Is(target error) bool { return target == errDossierConflict }
func (e *dossierConflictError) hint() string {
	parts := []string{}
	for _, c := range e.Conflicts {
		s := fmt.Sprintf("%s %s 在你读过之后被改过（你看到修订号 %d，现在是 %d，由 %s 于 %s 修改）", c.Object, c.Key, c.YourRevision, c.CurrentRevision, c.ChangedBy, c.ChangedAt.UTC().Format(time.RFC3339))
		if c.YourVersion != nil && *c.CurrentVersion == 0 {
			s = fmt.Sprintf("doc %s 尚无文件（你提供的 expectedVersion=%d，当前版本为 0）", c.Key, *c.YourVersion)
		} else if c.YourVersion != nil {
			s += fmt.Sprintf("；你要改 v%d，现在是 v%d", *c.YourVersion, *c.CurrentVersion)
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "；") + fmt.Sprintf("。这一批全部未写入。读取这些对象的现值，确认改动后带 expectedRevision=%d 再提交；文件请使用当前 expectedVersion。", e.Revision)
}
func changedSince(rev uint64, expected *uint64) bool { return expected != nil && rev > *expected }

type dossierBatch struct {
	docLimit               int64
	materializedBrief      bool
	docPathMachine         *string
	previousDocPathMachine string
	// observeLock is an optional diagnostic hook for the isolated MySQL gate.
	observeLock         func(time.Duration)
	LaneFacts           []LaneFact
	RemoveCriterionRef  *ActionCriterionRef
	AllowFinalized      bool
	Expected            *uint64
	ExpectedVersion     *int
	Patch               DossierMetaPatch
	Rename, RenameKey   string
	Docs                []ActionDocPut
	RefAdds, RefRemoves []ActionRef
	Lanes               []ActionLane
	Todos               []ActionTodo
	Finalize            []string
	Writer              string
	Guard               TaskGuard
	Now                 time.Time
}
type dossierBatchResult struct {
	DocPathMachineRecord *ActionWorkRecord
	Task                 AgentTask
	Docs                 []ActionDoc
	Finalized            []string
	Objects              []dossierObjectRevision
}
type dossierObjectRevision struct {
	Object string `json:"object"`
	Key    string `json:"key"`
	Rev    uint64 `json:"rev"`
}

// prepareDossierBatch operates on a private snapshot. Neither conflicts nor a
// later storage error can expose any of the tentative writes.
func prepareDossierBatch(ctx context.Context, t AgentTask, s *memActionDossierStore, b dossierBatch) (dossierBatchResult, error) {
	return prepareDossierBatchWithLog(ctx, t, s, b, s.AppendLog)
}

func prepareDossierBatchWithLog(ctx context.Context, t AgentTask, s *memActionDossierStore, b dossierBatch, appendLog func(context.Context, ActionLogEntry) (ActionLogEntry, error)) (dossierBatchResult, error) {
	out := dossierBatchResult{Task: t}
	if err := b.Guard.check(t.Owner, gateViewOfTask(t, true)); err != nil {
		return out, err
	}
	if b.Expected != nil && *b.Expected > t.DossierRev {
		return out, dossierRevisionAhead{Revision: t.DossierRev}
	}
	if b.Expected != nil && *b.Expected < t.RefsPrunedRev && (len(b.RefAdds) > 0 || len(b.RefRemoves) > 0) {
		return out, invalidArgs("引用删除历史已清理，请重新读取档案后再提交。")
	}
	conflicts := &dossierConflictError{Revision: t.DossierRev}
	next := t.DossierRev + 1
	check := func(object, key string, rev uint64, at time.Time, by string, version *int) {
		bad := rev != next && changedSince(rev, b.Expected)
		if version != nil && b.ExpectedVersion != nil {
			bad = bad || *version != *b.ExpectedVersion
		}
		if bad {
			your := uint64(0)
			if b.Expected != nil {
				your = *b.Expected
			}
			for _, log := range s.logs[t.ID] {
				if log.Kind == logKindDossierRevision && slices.Contains(log.Refs, fmt.Sprintf("dossier-revision:%d", rev)) {
					at, by = log.At, log.Writer
				}
			}
			if by == "" {
				by = "unknown"
			}
			c := dossierObjectConflict{Object: object, Key: key, YourRevision: your, CurrentRevision: rev, ChangedAt: at, ChangedBy: by}
			if version != nil && b.ExpectedVersion != nil {
				c.YourVersion = b.ExpectedVersion
				c.CurrentVersion = version
			}
			conflicts.Conflicts = append(conflicts.Conflicts, c)
		}
		for _, obj := range out.Objects {
			if obj.Object == object && obj.Key == key {
				return
			}
		}
		out.Objects = append(out.Objects, dossierObjectRevision{Object: object, Key: key, Rev: next})
	}
	n := t
	if b.RemoveCriterionRef != nil {
		g, err := governanceOf(t)
		if err != nil {
			return out, err
		}
		if at := slices.Index(g.CriterionRefs, *b.RemoveCriterionRef); at >= 0 {
			g.CriterionRefs = slices.Delete(g.CriterionRefs, at, at+1)
		}
		raw, err := json.Marshal(g)
		if err != nil {
			return out, err
		}
		encoded := string(raw)
		b.Patch.GovernanceJSON = &encoded
	}
	if b.Patch.GovernanceJSON != nil && !sameDossierJSON(*b.Patch.GovernanceJSON, t.GovernanceJSON) && !b.AllowFinalized {
		for _, versions := range s.docs {
			if len(versions) > 0 {
				doc := versions[len(versions)-1]
				if doc.TaskID == t.ID && doc.Kind == docKindGoal && doc.FinalizedAt != nil {
					return out, needsConfirmError{Reasons: []string{"scope_change_requires_decision"}}
				}
			}
		}
	}
	if b.Patch.Brief != nil && *b.Patch.Brief != t.Brief {
		check("brief", "brief", t.BriefRev, t.UpdatedAt, "", nil)
		n.Brief = *b.Patch.Brief
		n.BriefRev = next
	}
	if b.Patch.LaunchJSON != nil && !sameDossierJSON(*b.Patch.LaunchJSON, t.LaunchJSON) {
		check("launch", "launch", t.LaunchRev, t.UpdatedAt, "", nil)
		n.LaunchJSON = *b.Patch.LaunchJSON
		n.LaunchRev = next
	}
	if b.Patch.GovernanceJSON != nil && !sameDossierJSON(*b.Patch.GovernanceJSON, t.GovernanceJSON) {
		check("governance", "governance", t.GovernanceRev, t.UpdatedAt, "", nil)
		n.GovernanceJSON = *b.Patch.GovernanceJSON
		n.GovernanceRev = next
	}
	if b.Rename != "" && (b.Rename != t.Codename || b.RenameKey != t.CodenameKey) {
		check("codename", "codename", t.CodenameRev, t.UpdatedAt, "", nil)
		n.Codename, n.CodenameKey, n.Title = b.Rename, b.RenameKey, b.Rename
		n.CodenameRev = next
	}
	s.write = dossierWritePolicy{Limit: b.docLimit, MaterializedBrief: b.materializedBrief}
	for _, p := range b.Docs {
		versions := s.docs[docKey(t.ID, p.Path)]
		if len(versions) > 0 {
			old := versions[len(versions)-1]
			if old.SHA256 == digest.Bytes(p.Content) && (p.Kind == "" || p.Kind == old.Kind) && (b.docPathMachine == nil || b.previousDocPathMachine == *b.docPathMachine) {
				if b.ExpectedVersion != nil && old.Version != *b.ExpectedVersion {
					v := old.Version
					check("doc", p.Path, old.Rev, old.CreatedAt, old.WriterKind+":"+old.WriterID, &v)
				}
				out.Docs = append(out.Docs, old)
				continue
			}
			v := old.Version
			check("doc", p.Path, old.Rev, old.CreatedAt, old.WriterKind+":"+old.WriterID, &v)
		} else {
			v := 0
			check("doc", p.Path, 0, time.Time{}, "", &v)
		}
		if b.docPathMachine != nil && b.previousDocPathMachine != *b.docPathMachine {
			p.NewVersion = true
		}
		d, err := s.PutDoc(ctx, p)
		if err != nil {
			return out, err
		}
		vs := s.docs[docKey(t.ID, p.Path)]
		vs[len(vs)-1].Rev = next
		d.Rev = next
		out.Docs = append(out.Docs, d)
		if b.docPathMachine != nil && *b.docPathMachine != "" {
			data, _ := json.Marshal(docPathMachine{ID: *b.docPathMachine})
			record := docPathMachineRecord(d)
			record.Data, record.Version, record.CreatedAt, record.UpdatedAt = data, 1, b.Now, b.Now
			out.DocPathMachineRecord = &record
		}
	}
	s.write = dossierWritePolicy{}
	if b.Patch.GoalDocPath != nil {
		n.GoalDocPath = *b.Patch.GoalDocPath
	}
	for _, r := range b.RefAdds {
		old, found := ActionRef{}, false
		for _, v := range s.refs[t.ID] {
			if v.Kind == r.Kind && v.Ref == r.Ref {
				old, found = v, true
				break
			}
		}
		if found && old.Label == r.Label && old.Pin == r.Pin {
			continue
		}
		rev, at := old.Rev, old.CreatedAt
		if !found {
			for _, v := range s.refTombstones[t.ID] {
				if v.Kind == r.Kind && v.Ref == r.Ref {
					rev, at = v.Rev, v.DeletedAt
					break
				}
			}
		}
		check("ref", r.Kind+":"+r.Ref, rev, at, "", nil)
		r.TaskID, r.Owner, r.Rev = t.ID, t.Owner, next
		if r.CreatedAt.IsZero() {
			r.CreatedAt = b.Now
		}
		if err := s.UpsertRef(ctx, r); err != nil {
			return out, err
		}
		for i, v := range s.refs[t.ID] {
			if v.Kind == r.Kind && v.Ref == r.Ref {
				s.refs[t.ID][i].Rev = next
			}
		}
		s.clearRefTombstone(t.ID, r.Kind, r.Ref)
	}
	for _, r := range b.RefRemoves {
		for i, old := range s.refs[t.ID] {
			if old.Kind == r.Kind && old.Ref == r.Ref {
				check("ref", r.Kind+":"+r.Ref, old.Rev, old.CreatedAt, "", nil)
				s.refs[t.ID] = slices.Delete(s.refs[t.ID], i, i+1)
				s.clearRefTombstone(t.ID, r.Kind, r.Ref)
				s.refTombstones[t.ID] = append(s.refTombstones[t.ID], actionRefTombstone{Owner: t.Owner, Kind: r.Kind, Ref: r.Ref, Rev: next, DeletedAt: b.Now.UTC()})
				break
			}
		}
	}
	n.RefsPrunedRev = s.pruneRefTombstones(t.ID, n.RefsPrunedRev)
	var coordinatorChanges []string
	for _, l := range b.Lanes {
		old, found, err := s.GetLane(ctx, t.Owner, t.ID, l.LaneKey)
		if err != nil {
			return out, err
		}
		normalized, err := normalizeLaneWriteCarrier(l)
		if err != nil {
			return out, err
		}
		if found {
			merged := mergeLane(old, normalized)
			if sameDossierLane(old, merged) {
				continue
			}
		}
		check("lane", l.LaneKey, old.Rev, old.UpdatedAt, "", nil)
		beforeLanes := append([]ActionLane(nil), s.lanes[t.ID]...)
		got, err := s.UpsertLane(ctx, l)
		if err != nil {
			return out, err
		}
		for i, after := range s.lanes[t.ID] {
			var before ActionLane
			for _, v := range beforeLanes {
				if v.LaneKey == after.LaneKey {
					before = v
					break
				}
			}
			if before.Role != after.Role || before.Coordinator != after.Coordinator {
				coordinatorChanges = append(coordinatorChanges, fmt.Sprintf("lane=%q role=%q->%q coordinator=%q->%q", after.LaneKey, before.Role, after.Role, before.Coordinator, after.Coordinator))
				if after.LaneKey != got.LaneKey {
					check("lane", after.LaneKey, before.Rev, before.UpdatedAt, "", nil)
				}
				s.lanes[t.ID][i].Rev = next
			} else if after.LaneKey == got.LaneKey {
				s.lanes[t.ID][i].Rev = next
			}
		}
	}
	for _, f := range b.LaneFacts {
		old, found, err := s.GetLane(ctx, t.Owner, t.ID, f.LaneKey)
		if err != nil {
			return out, err
		}
		if !found {
			return out, errors.New("lane_not_found")
		}
		merged, err := applyLaneFact(old, f)
		if err != nil {
			return out, err
		}
		if sameDossierLane(old, merged) {
			continue
		}
		check("lane", f.LaneKey, old.Rev, old.UpdatedAt, "", nil)
		for i, l := range s.lanes[t.ID] {
			if l.LaneKey == f.LaneKey {
				merged.Rev = next
				s.lanes[t.ID][i] = merged
			}
		}
	}
	for _, td := range b.Todos {
		old, exists, err := s.GetTodo(ctx, t.Owner, t.ID, td.ID)
		if err != nil {
			return out, err
		}
		got, found, err := s.upsertTodo(ctx, td)
		if err != nil {
			return out, err
		}
		if !found {
			return out, errTodoNotFound
		}
		if exists {
			a, b := old, got
			a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
			a.Version, b.Version = 0, 0
			a.Rev, b.Rev = 0, 0
			if digest.JSON(a) == digest.JSON(b) {
				for i, prior := range s.todos[t.ID] {
					if prior.ID == old.ID {
						s.todos[t.ID][i] = old
					}
				}
				continue
			}

		}
		check("todo", fmt.Sprint(got.ID), old.Rev, old.UpdatedAt, "", nil)
		for i, v := range s.todos[t.ID] {
			if v.ID == got.ID {
				s.todos[t.ID][i].Rev = next
			}
		}
	}
	for _, path := range b.Finalize {
		d, found, err := s.GetDoc(ctx, t.Owner, t.ID, path, 0)
		if err != nil {
			return out, err
		}
		if !found {
			return out, errDocNotFound
		}
		if d.FinalizedAt != nil {
			continue
		}
		// A new version in this same batch was already checked against its old value.
		if d.Rev != next {
			check("doc", path, d.Rev, d.CreatedAt, d.WriterKind+":"+d.WriterID, nil)
		}
		locked, err := s.finalizeDocs(ctx, t.Owner, t.ID, []string{path}, b.Now)
		if err != nil {
			return out, err
		}
		out.Finalized = append(out.Finalized, locked...)
		vs := s.docs[docKey(t.ID, path)]
		vs[len(vs)-1].Rev = next
	}
	if len(conflicts.Conflicts) > 0 {
		return out, conflicts
	}
	if len(out.Objects) > 0 || n.GoalDocPath != t.GoalDocPath {
		n.DossierRev, n.UpdatedAt = next, b.Now.UTC()
		log := ActionLogEntry{Owner: t.Owner, TaskID: t.ID, Kind: logKindDossierRevision, Body: "更新档案", Writer: b.Writer, Refs: []string{fmt.Sprintf("dossier-revision:%d", next)}, At: b.Now}
		if _, err := appendLog(ctx, log); err != nil {
			return out, err
		}
		for _, detail := range coordinatorChanges {
			if _, err := appendLog(ctx, ActionLogEntry{Owner: t.Owner, TaskID: t.ID, Kind: logKindState, Body: detail, Writer: b.Writer, At: b.Now}); err != nil {
				return out, err
			}
		}
		if b.Patch.Log != nil {
			if _, err := appendLog(ctx, *b.Patch.Log); err != nil {
				return out, err
			}
		}
		events := []string{}
		if n.Codename != t.Codename {
			events = append(events, fmt.Sprintf("代号由「%s」改为「%s」", t.Codename, n.Codename))
		}
		if len(out.Finalized) > 0 {
			events = append(events, "定稿："+strings.Join(out.Finalized, "、"))
		}
		for _, body := range events {
			if _, err := s.AppendLog(ctx, ActionLogEntry{Owner: t.Owner, TaskID: t.ID, Kind: logKindState, Body: body, Writer: b.Writer, At: b.Now}); err != nil {
				return out, err
			}
		}
	}
	out.Task = n
	return out, nil
}
func sameDossierJSON(a, b string) bool {
	if a == b {
		return true
	}
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && digest.JSON(x) == digest.JSON(y)
}
func sameDossierLane(a, b ActionLane) bool {
	a.UpdatedAt, b.UpdatedAt = time.Time{}, time.Time{}
	a.Rev, b.Rev = 0, 0
	a.SyncActor, b.SyncActor = nil, nil
	a.DeclarationOnly, b.DeclarationOnly = false, false
	a.DispatchDeclarationSHA, b.DispatchDeclarationSHA = "", ""
	return digest.JSON(a) == digest.JSON(b) && digest.JSON(a.Contract) == digest.JSON(b.Contract)
}

func cloneDossierSnapshot(s *memActionDossierStore) *memActionDossierStore {
	n := newMemActionDossierStore()
	n.nextID = s.nextID
	for k, v := range s.docs {
		n.docs[k] = slices.Clone(v)
	}
	for k, v := range s.refTombstones {
		n.refTombstones[k] = slices.Clone(v)
	}
	for k, v := range s.refs {
		n.refs[k] = slices.Clone(v)
	}
	for k, v := range s.lanes {
		for _, l := range v {
			n.lanes[k] = append(n.lanes[k], cloneLane(l))
		}
	}
	for k, v := range s.todos {
		n.todos[k] = slices.Clone(v)
	}
	for k, v := range s.logs {
		n.logs[k] = slices.Clone(v)
	}
	return n
}

// commitDossierBatch is the single Web/MCP write boundary. The task row lock
// covers comparison, all object writes, their revision stamps and the cursor.
func (a *App) commitDossierBatch(ctx context.Context, owner, id string, b dossierBatch) (dossierBatchResult, error) {
	if b.Now.IsZero() {
		b.Now = time.Now().UTC()
	}
	if len(b.Docs) > 0 {
		limit, err := a.dossierLimit(ctx, owner, id)
		if err != nil {
			return dossierBatchResult{}, err
		}
		b.docLimit = limit
	}
	out, err := a.dossier.ApplyDossierBatch(ctx, a.tasks, owner, id, b)
	if err == nil {
		a.cacheTask(out.Task)
		// 路登记了 git 就同步观测行；撤掉 git 就删行。读回实际落库的路，
		// 不拿入参猜（空字段不覆盖已有值的合并语义由仓储负责）。
		if a.laneGit != nil {
			for _, l := range b.Lanes {
				got, found, gerr := a.dossier.GetLane(ctx, owner, id, l.LaneKey)
				if gerr != nil {
					return out, gerr
				}
				if found {
					if gerr = a.syncLaneGitRow(ctx, got); gerr != nil {
						return out, gerr
					}
				}
			}
		}
	}
	return out, err
}
func (d *memActionDossierStore) ApplyDossierBatch(ctx context.Context, store AgentTaskStore, owner, id string, b dossierBatch) (dossierBatchResult, error) {
	return d.applyDossierBatch(ctx, store, owner, id, b, prepareDossierBatch)
}

func (d *memActionDossierStore) applyDossierBatch(ctx context.Context, store AgentTaskStore, owner, id string, b dossierBatch, prepare func(context.Context, AgentTask, *memActionDossierStore, dossierBatch) (dossierBatchResult, error)) (dossierBatchResult, error) {
	var out dossierBatchResult
	tasks, ok := store.(*memAgentTaskStore)
	if !ok {
		return out, errors.New("dossier_store_mismatch")
	}
	var err error
	err = tasks.writeCA2(ctx, id, func(ctx context.Context) error {
		out, err = d.rawApplyDossierBatchCA2(ctx, store, owner, id, b, prepare)
		return err
	})
	return out, err
}
func (d *mysqlActionDossierStore) ApplyDossierBatch(ctx context.Context, store AgentTaskStore, owner, id string, b dossierBatch) (dossierBatchResult, error) {
	tasks, ok := store.(*mysqlAgentTaskStore)
	if !ok || tasks.pg != d.pg {
		return dossierBatchResult{}, errors.New("dossier_store_mismatch")
	}
	return commitDossierWithCacheCA2(ctx, tasks, d, owner, id, b)
}

func loadDossierSnapshot(ctx context.Context, tx *sql.Tx, owner, id string) (*memActionDossierStore, error) {
	s := newMemActionDossierStore()
	type query struct {
		sql  string
		scan func(*sql.Rows) error
	}
	queries := []query{
		{`SELECT ` + actionDocMetaColumns + ` FROM agent_task_docs WHERE task_id=? AND owner=? ORDER BY path,version`, func(rows *sql.Rows) error {
			d, e := scanActionDocMeta(rows)
			if e == nil {
				s.docs[docKey(id, d.Path)] = append(s.docs[docKey(id, d.Path)], d)
			}
			return e
		}},
		{`SELECT task_id,kind,ref,owner,label,pin,created_at,rev FROM agent_task_refs WHERE task_id=? AND owner=?`, func(rows *sql.Rows) error {
			var r ActionRef
			e := rows.Scan(&r.TaskID, &r.Kind, &r.Ref, &r.Owner, &r.Label, &r.Pin, &r.CreatedAt, &r.Rev)
			s.refs[id] = append(s.refs[id], r)
			return e
		}},
		{`SELECT owner,kind,ref,rev,deleted_at FROM agent_task_ref_tombstones WHERE task_id=? AND owner=?`, func(rows *sql.Rows) error {
			var r actionRefTombstone
			err := rows.Scan(&r.Owner, &r.Kind, &r.Ref, &r.Rev, &r.DeletedAt)
			s.refTombstones[id] = append(s.refTombstones[id], r)
			return err
		}},
		{`SELECT ` + actionLaneColumns + ` FROM agent_task_lanes WHERE task_id=? AND owner=?`, func(rows *sql.Rows) error {
			l, e := scanActionLane(rows)
			s.lanes[id] = append(s.lanes[id], l)
			return e
		}},
		{`SELECT ` + actionTodoColumns + ` FROM agent_task_todos WHERE task_id=? AND owner=?`, func(rows *sql.Rows) error {
			td, e := scanActionTodo(rows)
			s.todos[id] = append(s.todos[id], td)
			if td.ID > s.nextID {
				s.nextID = td.ID
			}
			return e
		}},
	}
	for _, q := range queries {
		rows, e := tx.QueryContext(ctx, q.sql, id, owner)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			if e = q.scan(rows); e != nil {
				_ = rows.Close()
				return nil, e
			}
		}
		e = rows.Err()
		_ = rows.Close()
		if e != nil {
			return nil, e
		}
	}
	return s, nil
}

func commitMySQLDossierBatch(ctx context.Context, tasks *mysqlAgentTaskStore, d *mysqlActionDossierStore, owner, id string, b dossierBatch) (dossierBatchResult, error) {
	var out dossierBatchResult
	tx, err := tasks.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	t, err := tasks.readTaskTransactionCA2(ctx, tx, owner, id, true, true)
	if err != nil {
		return out, err
	}
	if b.observeLock != nil {
		started := time.Now()
		defer func() { b.observeLock(time.Since(started)) }()
	}
	if err := checkTodoQuotaTx(ctx, tx, owner, id, newTodoCount(b.Todos), ""); err != nil {
		return out, err
	}
	before, err := loadDossierSnapshot(ctx, tx, owner, id)
	if err != nil {
		return out, err
	}
	// Native todo writers also lock the action row before their todo row.
	// Refresh and lock only existing todos changed by this batch, retaining
	// their version checks without range locks on unrelated or new rows.
	for _, input := range b.Todos {
		if input.ID == 0 {
			continue
		}
		current, readErr := scanActionTodo(tx.QueryRowContext(ctx, `SELECT `+actionTodoColumns+` FROM agent_task_todos WHERE id=? AND task_id=? AND owner=? FOR UPDATE`, input.ID, id, owner))
		if errors.Is(readErr, sql.ErrNoRows) {
			return out, errTodoNotFound
		}
		if readErr != nil {
			return out, readErr
		}
		found := false
		for i, old := range before.todos[id] {
			if old.ID == current.ID {
				before.todos[id][i] = current
				found = true
				break
			}
		}
		if !found {
			before.todos[id] = append(before.todos[id], current)
		}
		if current.ID > before.nextID {
			before.nextID = current.ID
		}
	}
	if b.docPathMachine != nil {
		versions := before.docs[docKey(id, b.Docs[0].Path)]
		if len(versions) > 0 {
			record := docPathMachineRecord(versions[len(versions)-1])
			row, readErr := scanWorkRecord(tx.QueryRowContext(ctx, `SELECT `+actionWorkRecordColumns+` FROM agent_task_work_records WHERE owner=? AND task_id=? AND kind=? AND id=?`, owner, id, record.Kind, record.ID))
			if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
				return out, readErr
			}
			b.previousDocPathMachine = readDocPathMachineRecord(row)
		}
	}
	after := cloneDossierSnapshot(before)
	out, err = prepareDossierBatch(ctx, t, after, b)
	if err != nil {
		var conflict *dossierConflictError
		if errors.As(err, &conflict) {
			for i := range conflict.Conflicts {
				c := &conflict.Conflicts[i]
				sourceErr := tx.QueryRowContext(ctx, `SELECT writer,at FROM agent_task_log WHERE task_id=? AND owner=? AND kind='dossier_revision' AND JSON_CONTAINS(refs_json,JSON_QUOTE(?)) ORDER BY id DESC LIMIT 1`, id, owner, fmt.Sprintf("dossier-revision:%d", c.CurrentRevision)).Scan(&c.ChangedBy, &c.ChangedAt)
				if sourceErr != nil && !errors.Is(sourceErr, sql.ErrNoRows) {
					return out, sourceErr
				}
			}
		}
		return out, err
	}
	n := out.Task
	if n.DossierRev == t.DossierRev {
		return out, tx.Commit()
	}
	if n.Codename != t.Codename {
		if err = reserveCodenameTx(ctx, tx, owner, n.CodenameKey, n.Codename, id, b.Now); err != nil {
			return out, err
		}
		if n.CodenameKey != t.CodenameKey {
			if _, err = tx.ExecContext(ctx, `UPDATE agent_task_codenames SET kind='alias',expires_at=? WHERE owner=? AND codename_key=? AND task_id=?`, b.Now.Add(codenameAliasTTL), owner, t.CodenameKey, id); err != nil {
				return out, err
			}
		}
	}
	err = updateDossierTaskRowCA2(ctx, tx, owner, id, n)
	if err != nil {
		return out, err
	}
	if err = flushDossierSnapshot(ctx, tx, b, before, after, n, &out, d.robinSyncLabel); err != nil {
		return out, err
	}
	if rec := out.DocPathMachineRecord; rec != nil {
		if _, err = tx.ExecContext(ctx, `INSERT INTO agent_task_work_records (`+actionWorkRecordColumns+`) VALUES(?,?,?,?,?,?,?,?)`, rec.Owner, rec.TaskID, rec.Kind, rec.ID, rec.Version, string(rec.Data), rec.CreatedAt, rec.UpdatedAt); err != nil {
			return out, err
		}
	}
	if err = tx.Commit(); err != nil {
		return out, err
	}
	if d.syncWake != nil {
		d.syncWake()
	}
	return out, nil
}
func flushDossierSnapshot(ctx context.Context, tx *sql.Tx, b dossierBatch, before, after *memActionDossierStore, t AgentTask, out *dossierBatchResult, robinSyncLabel string) error {
	for k, vs := range after.docs {
		old := before.docs[k]
		for i, d := range vs {
			if i >= len(old) {
				_, err := tx.ExecContext(ctx, `INSERT INTO agent_task_docs(task_id,path,version,owner,kind,sha256,size,content,writer_kind,writer_id,created_at,finalized_at,rev) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, d.TaskID, d.Path, d.Version, d.Owner, d.Kind, d.SHA256, d.Size, d.Content, d.WriterKind, d.WriterID, d.CreatedAt.UTC(), d.FinalizedAt, d.Rev)
				if err != nil {
					return err
				}
				if err := storageSyncRefsTx(ctx, tx, d.Owner, d.TaskID, "doc_link", storageRefSource(d.Path, d.Version), string(d.Content)); err != nil {
					return err
				}
				if err := recordStorageTx(ctx, tx, storageDocEvent(ActionDocPut{Owner: d.Owner, TaskID: d.TaskID, Path: d.Path, Content: d.Content, Now: d.CreatedAt}, d.Version)); err != nil {
					return err
				}
				for _, p := range b.Docs {
					if p.Path == d.Path {
						if err := enqueueRobinReceiptTx(ctx, tx, p, robinSyncLabel); err != nil {
							return err
						}
						break
					}
				}
			} else if d.Rev != old[i].Rev {
				if _, err := tx.ExecContext(ctx, `UPDATE agent_task_docs SET finalized_at=?,rev=? WHERE task_id=? AND path=? AND version=? AND owner=?`, d.FinalizedAt, d.Rev, d.TaskID, d.Path, d.Version, d.Owner); err != nil {
					return err
				}
			}
		}
	}
	for _, r := range before.refs[t.ID] {
		found := false
		for _, v := range after.refs[t.ID] {
			if v.Kind == r.Kind && v.Ref == r.Ref {
				found = true
				break
			}
		}
		if !found {
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_refs WHERE task_id=? AND owner=? AND kind=? AND ref=?`, t.ID, t.Owner, r.Kind, r.Ref); err != nil {
				return err
			}
		}
	}
	for _, r := range after.refs[t.ID] {
		if r.Rev != t.DossierRev {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_refs(task_id,kind,ref,owner,label,pin,created_at,rev) VALUES(?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE label=VALUES(label),pin=VALUES(pin),rev=VALUES(rev)`, t.ID, r.Kind, r.Ref, t.Owner, r.Label, r.Pin, r.CreatedAt.UTC(), r.Rev); err != nil {
			return err
		}
	}
	if err := flushRefTombstones(ctx, tx, before.refTombstones[t.ID], after.refTombstones[t.ID], t); err != nil {
		return err
	}
	for _, l := range after.lanes[t.ID] {
		if l.Rev != t.DossierRev {
			continue
		}
		p := plannedLaneCarrier(l)
		_, err := tx.ExecContext(ctx, `INSERT INTO agent_task_lanes(`+actionLaneColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE lane_role=VALUES(lane_role),coordinator_lane=VALUES(coordinator_lane),title=VALUES(title),agent=VALUES(agent),model=VALUES(model),effort=VALUES(effort),brief_doc=VALUES(brief_doc),report_doc=VALUES(report_doc),status=VALUES(status),session_id=VALUES(session_id),history_json=VALUES(history_json),sort_order=VALUES(sort_order),updated_at=VALUES(updated_at),contract_json=VALUES(contract_json),rev=VALUES(rev)`, l.TaskID, l.LaneKey, l.Owner, l.Title, p.Agent, p.Model, p.Effort, l.BriefDoc, l.ReportDoc, l.Status, l.SessionID, jsonOrNil(l.History), l.SortOrder, l.UpdatedAt.UTC(), jsonOrNil(l.Contract), l.Rev, l.Role, l.Coordinator)
		if err != nil {
			return err
		}
		if err := storageLaneRefsTx(ctx, tx, l); err != nil {
			return err
		}
		for _, in := range b.Lanes {
			if in.LaneKey == l.LaneKey {
				if err = enqueueRobinLaneTx(ctx, tx, l, in, robinSyncLabel); err != nil {
					return err
				}
				break
			}
		}
	}
	insertedIDs := map[string]string{}
	oldTodos := map[int64]ActionTodo{}
	for _, td := range before.todos[t.ID] {
		oldTodos[td.ID] = td
	}
	for i, td := range after.todos[t.ID] {
		old, found := oldTodos[td.ID]
		if found && digest.JSON(old) == digest.JSON(td) {
			continue
		}
		if found {
			_, err := tx.ExecContext(ctx, `UPDATE agent_task_todos SET body=?,who=?,state=?,lane_key=?,decision_id=?,refs_json=?,updated_at=?,kind=?,links_json=?,version=?,done_at=?,done_by=?,rev=? WHERE id=? AND task_id=? AND owner=?`, td.Body, td.Who, td.State, td.LaneKey, td.DecisionID, jsonOrNil(td.Refs), td.UpdatedAt.UTC(), td.Kind, jsonOrNil(td.Links), td.Version, td.DoneAt, td.DoneBy, td.Rev, td.ID, t.ID, t.Owner)
			if err != nil {
				return err
			}
		} else {
			result, err := tx.ExecContext(ctx, `INSERT INTO agent_task_todos(task_id,owner,body,who,state,lane_key,decision_id,refs_json,created_at,updated_at,kind,links_json,version,done_at,done_by,rev) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, t.ID, t.Owner, td.Body, td.Who, td.State, td.LaneKey, td.DecisionID, jsonOrNil(td.Refs), td.CreatedAt.UTC(), td.UpdatedAt.UTC(), td.Kind, jsonOrNil(td.Links), td.Version, td.DoneAt, td.DoneBy, td.Rev)
			if err != nil {
				return err
			}
			actualID, err := result.LastInsertId()
			if err != nil {
				return err
			}
			insertedIDs[fmt.Sprint(td.ID)] = fmt.Sprint(actualID)
			after.todos[t.ID][i].ID = actualID
		}
	}
	// Map each original snapshot key once: one generated ID can equal another
	// pending snapshot key, so replacing keys during insertion would chain them.
	for i, object := range out.Objects {
		if actual, ok := insertedIDs[object.Key]; object.Object == "todo" && ok {
			out.Objects[i].Key = actual
		}
	}
	for _, l := range after.logs[t.ID][len(before.logs[t.ID]):] {
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_log(task_id,owner,kind,body,writer,refs_json,at) VALUES(?,?,?,?,?,?,?)`, t.ID, t.Owner, l.Kind, l.Body, l.Writer, jsonOrNil(l.Refs), l.At.UTC()); err != nil {
			return err
		}
	}
	return nil
}

// The enclosing action-row lock keeps tombstone diffs atomic with live refs
// and the pruning watermark; unrelated uploads leave the tombstone rows alone.
func flushRefTombstones(ctx context.Context, tx *sql.Tx, before, after []actionRefTombstone, t AgentTask) error {
	type key struct{ kind, ref string }
	old := map[key]actionRefTombstone{}
	current := map[key]actionRefTombstone{}
	for _, r := range before {
		old[key{r.Kind, r.Ref}] = r
	}
	for _, r := range after {
		current[key{r.Kind, r.Ref}] = r
	}
	for k := range old {
		if _, exists := current[k]; !exists {
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_task_ref_tombstones WHERE task_id=? AND owner=? AND kind=? AND ref=?`, t.ID, t.Owner, k.kind, k.ref); err != nil {
				return err
			}
		}
	}
	for k, r := range current {
		if previous, exists := old[k]; exists && previous.Rev == r.Rev && previous.DeletedAt.Equal(r.DeletedAt) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_task_ref_tombstones(task_id,owner,kind,ref,rev,deleted_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE rev=VALUES(rev),deleted_at=VALUES(deleted_at)`, t.ID, t.Owner, r.Kind, r.Ref, r.Rev, r.DeletedAt.UTC()); err != nil {
			return err
		}
	}
	return nil
}

// Called only under the task/dossier critical section. Detached snapshots do
// not have a task pointer; their final revision is assigned by the batch plan.
func (s *memActionDossierStore) bumpObjectRevisionLocked(id, writer string, now time.Time) uint64 {
	if s.tasks == nil {
		return 0
	}
	t, ok := s.tasks.tasks[id]
	if !ok {
		return 0
	}
	t.DossierRev++
	t.UpdatedAt = now.UTC()
	s.tasks.tasks[id] = t
	s.nextID++
	s.logs[id] = append(s.logs[id], ActionLogEntry{ID: s.nextID, TaskID: id, Owner: t.Owner, Kind: logKindDossierRevision, Body: "更新档案", Writer: writer, Refs: []string{fmt.Sprintf("dossier-revision:%d", t.DossierRev)}, At: now.UTC()})
	return t.DossierRev
}
func advanceDossierCursorTx(ctx context.Context, tx *sql.Tx, owner, id, writer string, now time.Time) (uint64, error) {
	next, err := advanceTaskCursorCA2(ctx, tx, owner, id, now)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agent_task_log(task_id,owner,kind,body,writer,refs_json,at) VALUES(?,?,?,?,?,?,?)`, id, owner, logKindDossierRevision, "更新档案", writer, jsonOrNil([]string{fmt.Sprintf("dossier-revision:%d", next)}), now.UTC())
	return next, err
}
