package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

func (s *memActionDossierStore) recordLaneFactCA2(ctx context.Context, f LaneFact) (out0 ActionLane, err error) {
	err = s.writeTaskCA2(ctx, f.TaskID, func(ctx context.Context) error {
		out0, err = s.rawRecordLaneFactCA2(ctx, f)
		return err
	})
	return
}

func (s *memActionDossierStore) rawRecordLaneFactCA2(ctx context.Context, f LaneFact) (ActionLane, error) {
	_, release, err := s.lockFor(f.Owner, f.TaskID, TaskGuard{Writable: true, Host: f.Host})
	if err != nil {
		return ActionLane{}, err
	}
	defer release()
	for i, l := range s.lanes[f.TaskID] {
		if l.Owner == f.Owner && l.LaneKey == f.LaneKey {
			next, err := applyLaneFact(l, f)
			if err != nil {
				return ActionLane{}, err
			}
			if sameDossierLane(l, next) {
				return l, nil
			}
			next.Rev = s.bumpObjectRevisionLocked(f.TaskID, "relay", f.At)
			s.lanes[f.TaskID][i] = cloneLane(next)
			return next, nil
		}
	}
	return ActionLane{}, errors.New("lane_not_found")
}

func (s *memActionDossierStore) writeActionRecordCA2(ctx context.Context, in ActionRecordWrite) (out0 ActionWorkRecord, err error) {
	err = s.writeTaskCA2(ctx, in.Record.TaskID, func(ctx context.Context) error {
		out0, err = s.rawWriteActionRecordCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawWriteActionRecordCA2(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	_, release, err := s.lockFor(in.Record.Owner, in.Record.TaskID, in.Guard)
	if err != nil {
		return ActionWorkRecord{}, err
	}
	defer release()
	if raw, found, err := s.memClaim(in.Record.TaskID, in.Idem, in.Now); err != nil {
		return ActionWorkRecord{}, err
	} else if found {
		var r ActionWorkRecord
		err = json.Unmarshal(raw, &r)
		r.Owner, r.TaskID = in.Record.Owner, in.Record.TaskID
		return r, err
	}
	if s.records == nil {
		s.records = map[string]ActionWorkRecord{}
	}
	key := in.Record.TaskID + "\x00" + in.Record.Kind + "\x00" + in.Record.ID
	old, found := s.records[key]
	next, err := validateRecordWrite(in, old, found)
	if err != nil {
		return next, err
	}
	if in.ExistingLaneKey != "" {
		var target ActionLane
		for _, lane := range s.lanes[next.TaskID] {
			if lane.Owner == next.Owner && lane.LaneKey == in.ExistingLaneKey {
				target = lane
				break
			}
		}
		if err := validateIntakeLaneTarget(target, in.ExistingLaneKey); err != nil {
			return next, err
		}
	}
	var withdrawn ActionWorkRecord
	var withdrawnKey string
	if target := in.WithdrawTarget; target != nil {
		withdrawnKey = target.TaskID + "\x00intake\x00" + target.ID
		prior, exists := s.records[withdrawnKey]
		if !exists {
			return next, errors.New("intake_merge_target_missing")
		}
		withdrawn, err = withdrawnIntakeRecord(in.Record, prior, *target, in.Now)
		if err != nil {
			return next, err
		}
	}
	if !found {
		n := 0
		for _, r := range s.records {
			if r.Owner == next.Owner && r.TaskID == next.TaskID && r.Kind == next.Kind {
				decided, err := s.submissionDecided(ctx, r)
				if err != nil {
					return next, err
				}
				if !decided {
					n++
				}
			}
		}
		if n >= actionTodosMax {
			return next, dossierFullError{Reason: "todos"}
		}
	}
	dropIndex := -1
	if in.DropLane != "" {
		for i, lane := range s.lanes[next.TaskID] {
			if lane.Owner == next.Owner && lane.LaneKey == in.DropLane {
				if !canDropUnsentLane(lane) {
					return next, errors.New("intake_lane_dispatched")
				}
				dropIndex = i
				break
			}
		}
		if dropIndex < 0 {
			return next, errors.New("lane_not_found")
		}
		for _, record := range s.records {
			if record.Owner != next.Owner || record.TaskID != next.TaskID || record.Kind != "intake" || record.ID == next.ID {
				continue
			}
			var intake actionIntake
			if json.Unmarshal(record.Data, &intake) == nil && intake.Triage.State == "to_lane" && intake.Triage.ExistingLane && intake.Triage.LaneKey == in.DropLane {
				return next, errIntakeLaneInUse
			}
		}
	}
	factIndex, factLane := -1, ActionLane{}
	factChanged := false
	if f := in.ReviewFact; f != nil {
		if f.Owner != next.Owner || f.TaskID != next.TaskID || f.Review == nil {
			return next, errInvalidArguments
		}
		for i, l := range s.lanes[f.TaskID] {
			if l.Owner == f.Owner && l.LaneKey == f.LaneKey {
				factIndex = i
				factLane, err = applyLaneFact(l, *f)
				if err != nil {
					return next, err
				}
				factChanged = !sameDossierLane(l, factLane)
				break
			}
		}
		if factIndex < 0 {
			return next, errors.New("lane_not_found")
		}
	}
	if l := in.NewLane; l != nil {
		if l.Owner != next.Owner || l.TaskID != next.TaskID || !validLaneKey(l.LaneKey) || l.Status != laneStatusQueued || l.Role != "" || l.Coordinator != "" || l.RoleUpdate != nil || l.CoordinatorUpdate != nil {
			return next, errInvalidArguments
		}
		for _, old := range s.lanes[l.TaskID] {
			if old.LaneKey == l.LaneKey && old.LaneKey != in.DropLane {
				return next, errors.New("lane_already_exists")
			}
		}
		if len(s.lanes[l.TaskID]) >= actionLanesMax && dropIndex < 0 {
			return next, dossierFullError{Reason: "lanes"}
		}

	}
	if in.ReturnDelivery != nil {
		if in.DeliveryStore == nil {
			return next, errDeliveryUnavailable
		}
		if _, err = in.DeliveryStore.create(ctx, *in.ReturnDelivery); err != nil {
			return next, err
		}
	}
	var revision uint64
	if !found || next.Version != old.Version || in.NewLane != nil || factChanged || dropIndex >= 0 {
		revision = s.bumpObjectRevisionLocked(next.TaskID, "relay", in.Now)
	}
	if dropIndex >= 0 {
		s.lanes[next.TaskID] = append(s.lanes[next.TaskID][:dropIndex], s.lanes[next.TaskID][dropIndex+1:]...)
	}
	if l := in.NewLane; l != nil {
		lane := cloneLane(*l)
		lane.Rev = revision
		s.lanes[l.TaskID] = append(s.lanes[l.TaskID], lane)
	}
	if factChanged {
		factLane.Rev = revision
		s.lanes[next.TaskID][factIndex] = cloneLane(factLane)
	}
	s.records[key] = cloneWorkRecord(next)
	if withdrawnKey != "" {
		s.bumpObjectRevisionLocked(withdrawn.TaskID, "relay", in.Now)
		s.records[withdrawnKey] = cloneWorkRecord(withdrawn)
	}
	if in.Log != nil {
		e := *in.Log
		s.nextID++
		e.ID = s.nextID
		s.logs[next.TaskID] = append(s.logs[next.TaskID], e)
	}
	s.memRemember(next.TaskID, in.Idem, next, in.Now)
	return next, nil
}

func (s *memActionDossierStore) applyCriteriaCA2(ctx context.Context, in CriteriaApply) (out0 CriteriaApplyResult, err error) {
	err = s.writeTaskCA2(ctx, in.TaskID, func(ctx context.Context) error {
		out0, err = s.rawApplyCriteriaCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawApplyCriteriaCA2(ctx context.Context, in CriteriaApply) (CriteriaApplyResult, error) {
	_, release, err := s.lockFor(in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	defer release()
	o := s.ov()
	if prev, found, err := s.memClaim(in.TaskID, in.Idem, in.Now); err != nil {
		return CriteriaApplyResult{}, err
	} else if found {
		var res CriteriaApplyResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	if in.ExpectedCriteriaRev != nil && *in.ExpectedCriteriaRev != o.rev[in.TaskID] {
		return CriteriaApplyResult{}, errCriteriaStale
	}
	cur := []ActionCriterion{}
	for _, c := range o.criteria[in.TaskID] {
		if c.Owner == in.Owner {
			cur = append(cur, c)
		}
	}
	list, changes, defChanged, err := applyCriteriaOps(cur, in.Ops, in.Owner, in.TaskID, in.ByKind, in.ByID, in.Now)
	if err != nil {
		return CriteriaApplyResult{}, err
	}
	o.criteria[in.TaskID] = list
	if defChanged {
		o.rev[in.TaskID]++
	}
	res := CriteriaApplyResult{Changes: changes, CriteriaRev: o.rev[in.TaskID], DefChanged: defChanged}
	if len(changes) > 0 {
		s.bumpObjectRevisionLocked(in.TaskID, in.ByKind+":"+in.ByID, in.Now)
	}
	s.memRemember(in.TaskID, in.Idem, res, in.Now)
	return res, nil
}

func (s *memActionDossierStore) setTodoStateCA2(ctx context.Context, in TodoStateChange) (out0 TodoStateResult, err error) {
	err = s.writeTaskCA2(ctx, in.TaskID, func(ctx context.Context) error {
		out0, err = s.rawSetTodoStateCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawSetTodoStateCA2(ctx context.Context, in TodoStateChange) (TodoStateResult, error) {
	if !validTodoStateTarget(in.State) {
		return TodoStateResult{}, errInvalidArguments
	}
	_, release, err := s.lockFor(in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return TodoStateResult{}, err
	}
	defer release()
	if prev, found, err := s.memClaim(in.TaskID, in.Idem, in.Now); err != nil {
		return TodoStateResult{}, err
	} else if found {
		var res TodoStateResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	list := s.todos[in.TaskID]
	for i, t := range list {
		if t.ID != in.TodoID || t.Owner != in.Owner {
			continue
		}
		res, err := changeTodoState(t, in)
		if err != nil {
			return TodoStateResult{}, err
		}
		if res.Changed {
			res.Todo.Rev = s.bumpObjectRevisionLocked(in.TaskID, in.By, in.Now)
		}
		list[i] = res.Todo
		s.memRemember(in.TaskID, in.Idem, res, in.Now)
		return res, nil
	}
	return TodoStateResult{}, errTodoNotFound
}

func (s *memActionDossierStore) addTodoReplyCA2(ctx context.Context, in TodoReplyAdd) (out0 TodoReplyResult, err error) {
	err = s.writeTaskCA2(ctx, in.TaskID, func(ctx context.Context) error {
		out0, err = s.rawAddTodoReplyCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawAddTodoReplyCA2(ctx context.Context, in TodoReplyAdd) (TodoReplyResult, error) {
	_, release, err := s.lockFor(in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return TodoReplyResult{}, err
	}
	defer release()
	if prev, found, err := s.memClaim(in.TaskID, in.Idem, in.Now); err != nil {
		return TodoReplyResult{}, err
	} else if found {
		var res TodoReplyResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	var todo *ActionTodo
	for i := range s.todos[in.TaskID] {
		if t := s.todos[in.TaskID][i]; t.ID == in.TodoID && t.Owner == in.Owner {
			todo = &t
			break
		}
	}
	if todo == nil {
		return TodoReplyResult{}, errTodoNotFound
	}
	if in.RequireWho != "" && todo.Who != in.RequireWho {
		return TodoReplyResult{}, errTodoStateInvalid
	}
	o := s.ov()
	n := 0
	for _, r := range o.replies[in.TaskID] {
		if r.TodoID == in.TodoID {
			n++
		}
	}
	if n >= todoRepliesMax {
		return TodoReplyResult{}, errReplyLimit
	}
	o.nextID++
	r := ActionTodoReply{ID: o.nextID, TodoID: in.TodoID, TaskID: in.TaskID, Owner: in.Owner, Text: in.Text, ByKind: in.ByKind, ByID: in.ByID, Delivery: "queued", CreatedAt: in.Now.UTC().Truncate(time.Millisecond)}
	o.replies[in.TaskID] = append(o.replies[in.TaskID], r)
	s.bumpObjectRevisionLocked(in.TaskID, in.ByKind+":"+in.ByID, in.Now)
	res := TodoReplyResult{Reply: r, Todo: cloneTodo(*todo)}
	s.memRemember(in.TaskID, in.Idem, res, in.Now)
	return res, nil
}

func (s *memActionDossierStore) setTodoReplyDeliveryCA2(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) (err error) {
	err = s.writeTaskCA2(ctx, taskID, func(ctx context.Context) error {
		err = s.rawSetTodoReplyDeliveryCA2(ctx, owner, taskID, replyID, delivery, noticeID)
		return err
	})
	return
}

func (s *memActionDossierStore) rawSetTodoReplyDeliveryCA2(ctx context.Context, owner, taskID string, replyID int64, delivery, noticeID string) error {
	_, release, err := s.lockFor(owner, taskID, TaskGuard{})
	if err != nil {
		return err
	}
	defer release()
	o := s.ov()
	for i, r := range o.replies[taskID] {
		if r.ID == replyID && r.Owner == owner {
			if r.Delivery == delivery && r.NoticeID == noticeID {
				return nil
			}
			o.replies[taskID][i].Delivery, o.replies[taskID][i].NoticeID = delivery, noticeID
			s.bumpObjectRevisionLocked(taskID, "relay", time.Now())
			return nil
		}
	}
	return errTodoNotFound
}

func (s *memActionDossierStore) putDocCA2(ctx context.Context, p ActionDocPut) (out0 ActionDoc, err error) {
	err = s.writeTaskCA2(ctx, p.TaskID, func(ctx context.Context) error {
		out0, err = s.rawPutDocCA2(ctx, p)
		return err
	})
	return
}

func (s *memActionDossierStore) rawPutDocCA2(ctx context.Context, p ActionDocPut) (ActionDoc, error) {
	if p.Owner == "" || p.TaskID == "" || !validDocPath(p.Path) {
		return ActionDoc{}, errDocPathInvalid
	}
	if len(p.Content) > actionDocMaxBytes {
		return ActionDoc{}, errDocTooLarge
	}
	kind := p.Kind
	if kind == "" {
		kind = docKindOf(p.Path)
	}
	if !validDocKind(kind) {
		kind = docKindOther
	}
	_, release, err := s.lockFor(p.Owner, p.TaskID, TaskGuard{})
	if err != nil {
		return ActionDoc{}, err
	}
	defer release()
	versions := s.docs[docKey(p.TaskID, p.Path)]
	var previousFinalized *time.Time
	if n := len(versions); n > 0 {
		last := versions[n-1]
		previousFinalized = last.FinalizedAt
		if last.State == "trashed" || last.State == "purging" {
			return ActionDoc{}, storageErr("doc_in_trash")
		}
		if last.Owner != p.Owner {
			return ActionDoc{}, errDocNotFound
		}
		if !p.NewVersion && last.State != "purged" && last.SHA256 == digest.Bytes(p.Content) && last.Kind == kind {
			last.Content = nil
			return last, nil
		}
		if last.State != "purged" && last.FinalizedAt != nil && !p.AllowFinalized {
			return ActionDoc{}, errDocFinalized
		}
	}
	var total int64
	for k, versions := range s.docs {
		if strings.HasPrefix(k, p.TaskID+"\x00") {
			for _, doc := range versions {
				if doc.State == "" || doc.State == "active" {
					total += int64(doc.Size)
				}
			}
		}
	}
	class := dossierDocClass(p.Path, len(p.Content), p.Content, lanePathsOf(s.lanes[p.TaskID]), s.write.MaterializedBrief)
	if err := s.write.check(class, total, int64(len(p.Content))); err != nil {
		return ActionDoc{}, err
	}
	rev := s.bumpObjectRevisionLocked(p.TaskID, p.WriterKind+":"+p.WriterID, p.Now)
	d := ActionDoc{
		Rev:    rev,
		TaskID: p.TaskID, Owner: p.Owner, Path: p.Path, Version: len(versions) + 1, Kind: kind, SHA256: digest.Bytes(p.Content),
		Size: len(p.Content), Content: append([]byte(nil), p.Content...), WriterKind: p.WriterKind, WriterID: p.WriterID, CreatedAt: p.Now.UTC(),
	}
	if p.KeepFinalized && previousFinalized != nil {
		at := *previousFinalized
		d.FinalizedAt = &at
	}
	s.docs[docKey(p.TaskID, p.Path)] = append(versions, d)
	d.Content = nil
	return d, nil
}

func (s *memActionDossierStore) finalizeDocsCA2(ctx context.Context, owner, taskID string, paths []string, at time.Time) (out0 []string, err error) {
	err = s.writeTaskCA2(ctx, taskID, func(ctx context.Context) error {
		out0, err = s.rawFinalizeDocsCA2(ctx, owner, taskID, paths, at)
		return err
	})
	return
}

func (s *memActionDossierStore) rawFinalizeDocsCA2(ctx context.Context, owner, taskID string, paths []string, at time.Time) ([]string, error) {
	_, release, err := s.lockFor(owner, taskID, TaskGuard{})
	if err != nil {
		return nil, err
	}
	defer release()
	for _, p := range paths {
		vs := s.docs[docKey(taskID, p)]
		if len(vs) == 0 || vs[0].Owner != owner {
			return nil, errDocNotFound
		}
	}
	locked := []string{}
	var revision uint64
	for _, p := range paths {
		vs := s.docs[docKey(taskID, p)]
		last := &vs[len(vs)-1]
		if last.FinalizedAt == nil {
			if revision == 0 {
				revision = s.bumpObjectRevisionLocked(taskID, "relay", at)
			}
			last.Rev = revision
			t := at.UTC()
			last.FinalizedAt = &t
			locked = append(locked, p)
		}
	}
	return locked, nil
}

func (s *memActionDossierStore) upsertRefCA2(ctx context.Context, r ActionRef) (err error) {
	err = s.writeTaskCA2(ctx, r.TaskID, func(ctx context.Context) error {
		err = s.rawUpsertRefCA2(ctx, r)
		return err
	})
	return
}

func (s *memActionDossierStore) rawUpsertRefCA2(ctx context.Context, r ActionRef) error {
	_, release, err := s.lockFor(r.Owner, r.TaskID, TaskGuard{})
	if err != nil {
		return err
	}
	defer release()
	list := s.refs[r.TaskID]
	for i, old := range list {
		if old.Owner == r.Owner && old.Kind == r.Kind && old.Ref == r.Ref {
			if old.Label == r.Label && old.Pin == r.Pin {
				return nil
			}
			r.Rev = s.bumpObjectRevisionLocked(r.TaskID, "relay", time.Now())
			r.CreatedAt = old.CreatedAt
			list[i] = r
			return nil
		}
	}
	if len(list) >= actionRefsMax {
		return dossierFullError{Reason: "refs"}
	}
	r.Rev = s.bumpObjectRevisionLocked(r.TaskID, "relay", time.Now())
	s.refs[r.TaskID] = append(list, r)
	s.clearRefTombstone(r.TaskID, r.Kind, r.Ref)
	return nil
}

func (s *memActionDossierStore) upsertLaneCA2(ctx context.Context, l ActionLane) (out0 ActionLane, err error) {
	err = s.writeTaskCA2(ctx, l.TaskID, func(ctx context.Context) error {
		out0, err = s.rawUpsertLaneCA2(ctx, l)
		return err
	})
	return
}

func (s *memActionDossierStore) rawUpsertLaneCA2(ctx context.Context, l ActionLane) (ActionLane, error) {
	l.SyncActor = nil
	var err error
	l, err = normalizeLaneWriteCarrier(l)
	if err != nil {
		return ActionLane{}, err
	}
	l = cloneLane(l)
	_, release, err := s.lockFor(l.Owner, l.TaskID, TaskGuard{})
	if err != nil {
		return ActionLane{}, err
	}
	defer release()
	list := s.lanes[l.TaskID]
	for i, old := range list {
		if old.Owner == l.Owner && old.LaneKey == l.LaneKey {
			if l.DispatchDeclarationSHA != "" && l.DispatchDeclarationSHA != laneDeclarationSHA(old) {
				return ActionLane{}, errors.New("preview_stale")
			}
			merged := mergeLane(old, l)
			if err := validateLaneCoordinator(merged, list); err != nil {
				return ActionLane{}, err
			}
			if sameDossierLane(old, merged) {
				return cloneLane(old), nil
			}
			merged.Rev = s.bumpObjectRevisionLocked(l.TaskID, "relay", l.UpdatedAt)
			list[i] = merged
			if old.Role == "coordinator" && merged.Role != "coordinator" {
				for j := range list {
					if list[j].Owner == l.Owner && list[j].Coordinator == l.LaneKey {
						list[j].Coordinator = ""
						list[j].Rev = merged.Rev
						list[j].UpdatedAt = l.UpdatedAt
					}
				}
			}
			return cloneLane(list[i]), nil
		}
	}
	l = mergeLane(l, l)
	if err := validateLaneCoordinator(l, list); err != nil {
		return ActionLane{}, err
	}
	if len(list) >= actionLanesMax {
		return ActionLane{}, dossierFullError{Reason: "lanes"}
	}
	if l.Status == "" {
		l.Status = laneStatusPlanned
	}
	if l.SessionID != "" {
		l.History = appendUnique(l.History, l.SessionID)
	}
	l.DeclarationOnly = false
	l.DispatchDeclarationSHA = ""
	l.Rev = s.bumpObjectRevisionLocked(l.TaskID, "relay", l.UpdatedAt)
	s.lanes[l.TaskID] = append(list, l)
	return cloneLane(l), nil
}

func (s *memActionDossierStore) ensureActionTodoCA2(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (out0 ActionTodo, err error) {
	err = s.writeTaskCA2(ctx, todo.TaskID, func(ctx context.Context) error {
		out0, err = s.rawEnsureActionTodoCA2(ctx, todo, key)
		return err
	})
	return
}

func (s *memActionDossierStore) rawEnsureActionTodoCA2(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error) {
	_, release, err := s.lockFor(todo.Owner, todo.TaskID, TaskGuard{Writable: true})
	if err != nil {
		return todo, err
	}
	defer release()
	if raw, found, err := s.memClaim(todo.TaskID, key, todo.UpdatedAt); err != nil {
		return todo, err
	} else if found {
		err = json.Unmarshal(raw, &todo)
		return todo, err
	}
	if err := s.checkTodoQuotaLocked(ctx, todo.Owner, todo.TaskID, 1, todo.submissionID); err != nil {
		return todo, err
	}
	s.nextID++
	todo.ID = s.nextID
	todo.Version = 1
	todo.Rev = s.bumpObjectRevisionLocked(todo.TaskID, "relay", todo.UpdatedAt)
	s.todos[todo.TaskID] = append(s.todos[todo.TaskID], cloneTodo(todo))
	s.memRemember(todo.TaskID, key, todo, todo.UpdatedAt)
	return todo, nil
}

func (s *memActionDossierStore) addDependencyCA2(ctx context.Context, d ActionDependency) (out0 ActionDependency, out1 bool, err error) {
	err = s.writeTaskCA2(ctx, d.TaskID, func(ctx context.Context) error {
		out0, out1, err = s.rawAddDependencyCA2(ctx, d)
		return err
	})
	return
}

func (s *memActionDossierStore) rawAddDependencyCA2(ctx context.Context, d ActionDependency) (ActionDependency, bool, error) {
	// 先锁任务行再写：与启动 / 结束互斥，行动结束了就不再收新依赖（同一把锁里再核对，不留检查与写入之间的空档）。
	_, release, err := s.lockFor(d.Owner, d.TaskID, TaskGuard{Writable: true, Draft: true})
	if err != nil {
		return ActionDependency{}, false, err
	}
	defer release()
	if s.deps == nil {
		s.deps = map[string][]ActionDependency{}
	}
	d.ID = dependencyIDOf(d)
	list := s.deps[d.TaskID]
	for i, old := range list {
		if old.Owner == d.Owner && old.ID == d.ID {
			if old.Label != d.Label {
				list[i].Label = d.Label
				s.bumpObjectRevisionLocked(d.TaskID, "relay", time.Now())
			}
			return list[i], false, nil
		}
	}
	n := 0
	for _, old := range list {
		if old.Owner == d.Owner {
			n++
		}
	}
	if n >= actionDependenciesMax {
		return ActionDependency{}, false, errDependencyLimit
	}
	d.NotifiedAt = nil
	s.deps[d.TaskID] = append(list, d)
	s.bumpObjectRevisionLocked(d.TaskID, "relay", time.Now())
	return d, true, nil
}

func (s *memActionDossierStore) removeDependencyCA2(ctx context.Context, owner, taskID, depID string) (out0 bool, err error) {
	err = s.writeTaskCA2(ctx, taskID, func(ctx context.Context) error {
		out0, err = s.rawRemoveDependencyCA2(ctx, owner, taskID, depID)
		return err
	})
	return
}

func (s *memActionDossierStore) rawRemoveDependencyCA2(ctx context.Context, owner, taskID, depID string) (bool, error) {
	_, release, err := s.lockFor(owner, taskID, TaskGuard{Writable: true, Draft: true})
	if err != nil {
		return false, err
	}
	defer release()
	list := s.deps[taskID]
	for i, old := range list {
		if old.Owner == owner && old.ID == depID {
			s.deps[taskID] = append(list[:i:i], list[i+1:]...)
			s.bumpObjectRevisionLocked(taskID, "relay", time.Now())
			return true, nil
		}
	}
	return false, nil
}

func (s *memActionDossierStore) createCriteriaProposalCA2(ctx context.Context, in CriteriaProposalCreate) (out0 CriteriaProposalCreateResult, err error) {
	err = s.writeTaskCA2(ctx, in.TaskID, func(ctx context.Context) error {
		out0, err = s.rawCreateCriteriaProposalCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawCreateCriteriaProposalCA2(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error) {
	_, release, err := s.lockFor(in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	defer release()
	if prev, found, err := s.memClaim(in.TaskID, in.Idem, in.Now); err != nil {
		return CriteriaProposalCreateResult{}, err
	} else if found {
		var res CriteriaProposalCreateResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	o := s.ov()
	cur := []ActionCriterion{}
	for _, c := range o.criteria[in.TaskID] {
		if c.Owner == in.Owner {
			cur = append(cur, c)
		}
	}
	sortCriteria(cur)
	pending := 0
	for _, p := range s.proposals() {
		if p.TaskID == in.TaskID && p.Owner == in.Owner && p.effectiveStatus(in.Now) == decisionPending {
			pending++
		}
	}
	if pending >= proposalPendingMax {
		return CriteriaProposalCreateResult{}, errProposalLimit
	}
	p, err := buildProposal(in, cur, o.rev[in.TaskID], newProposalID())
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	s.bumpObjectRevisionLocked(in.TaskID, "relay", in.Now)
	s.proposals()[p.ID] = p
	res := CriteriaProposalCreateResult{Proposal: cloneProposal(p)}
	s.memRemember(in.TaskID, in.Idem, res, in.Now)
	return res, nil
}

func (s *memActionDossierStore) resolveCriteriaProposalCA2(ctx context.Context, in CriteriaProposalResolve) (out0 CriteriaProposalResolveResult, err error) {
	err = s.writeTaskCA2(ctx, s.proposalTaskIDCA2(in.Owner, in.ID), func(ctx context.Context) error {
		out0, err = s.rawResolveCriteriaProposalCA2(ctx, in)
		return err
	})
	return
}

func (s *memActionDossierStore) rawResolveCriteriaProposalCA2(ctx context.Context, in CriteriaProposalResolve) (CriteriaProposalResolveResult, error) {
	// 先不持锁读出所属行动（任务库锁必须排在 dossier 锁之前，与其它受保护写入同一个加锁顺序）。
	s.mu.Lock()
	peek, ok := s.proposals()[in.ID]
	s.mu.Unlock()
	if !ok || peek.Owner != in.Owner {
		return CriteriaProposalResolveResult{}, errProposalNotFound
	}
	view, release, err := s.lockFor(peek.Owner, peek.TaskID, TaskGuard{})
	if err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	defer release()
	cur, ok := s.proposals()[in.ID]
	if !ok || cur.Owner != in.Owner {
		return CriteriaProposalResolveResult{}, errProposalNotFound
	}
	o := s.ov()
	// 行动是否已结束：在持有任务库读锁时读（与 MySQL 版锁内读 ended_at 同一个语义）。
	ended := TaskGuard{Writable: true}.check(cur.Owner, view()) != nil && s.section != nil
	next, changed, apply := decideProposal(cur, in, o.rev[cur.TaskID], ended)
	if !changed {
		return CriteriaProposalResolveResult{Proposal: cloneProposal(cur)}, nil
	}
	res := CriteriaProposalResolveResult{Proposal: next, Changed: true}
	if apply {
		list := []ActionCriterion{}
		for _, c := range o.criteria[cur.TaskID] {
			if c.Owner == cur.Owner {
				list = append(list, c)
			}
		}
		sortCriteria(list)
		newList, changes, defChanged, err := applyCriteriaOps(list, proposalOps(cur), cur.Owner, cur.TaskID, writerDecision, cur.ID, in.Now)
		if err != nil {
			return CriteriaProposalResolveResult{}, err
		}
		o.criteria[cur.TaskID] = newList
		if defChanged {
			o.rev[cur.TaskID]++
		}
		res.Applied = &CriteriaApplyResult{Changes: changes, CriteriaRev: o.rev[cur.TaskID], DefChanged: defChanged}
	}
	s.bumpObjectRevisionLocked(cur.TaskID, "relay", in.Now)
	s.proposals()[cur.ID] = next
	res.Proposal = cloneProposal(next)
	return res, nil
}

func (d *memActionDossierStore) rawApplyDossierBatchCA2(ctx context.Context, store AgentTaskStore, owner, id string, b dossierBatch, prepare func(context.Context, AgentTask, *memActionDossierStore, dossierBatch) (dossierBatchResult, error)) (dossierBatchResult, error) {
	var out dossierBatchResult
	tasks, ok := store.(*memAgentTaskStore)
	if !ok {
		return out, errors.New("dossier_store_mismatch")
	}
	var err error
	tasks.mu.Lock()
	d.mu.Lock()
	defer tasks.mu.Unlock()
	defer d.mu.Unlock()
	t, ok := tasks.tasks[id]
	if !ok || t.Owner != owner || !t.hasCodename() {
		return out, errActionNotFound
	}
	if err := d.checkTodoQuotaLocked(ctx, owner, id, newTodoCount(b.Todos), ""); err != nil {
		return out, err
	}
	if b.docPathMachine != nil {
		versions := d.docs[docKey(id, b.Docs[0].Path)]
		if len(versions) > 0 {
			record := docPathMachineRecord(versions[len(versions)-1])
			b.previousDocPathMachine = readDocPathMachineRecord(d.records[id+"\x00"+record.Kind+"\x00"+record.ID])
		}
	}
	stage := cloneDossierSnapshot(d)
	out, err = prepare(ctx, t, stage, b)
	if err != nil {
		return out, err
	}
	if out.Task.Codename != t.Codename {
		if err = tasks.reserveLocked(owner, out.Task.CodenameKey, out.Task.Codename, id, b.Now); err != nil {
			return out, err
		}
		if t.CodenameKey != out.Task.CodenameKey {
			old := tasks.codenames[codenameMapKey(owner, t.CodenameKey)]
			old.alias, old.expiresAt = true, b.Now.Add(codenameAliasTTL)
			tasks.codenames[codenameMapKey(owner, t.CodenameKey)] = old
		}
	}
	if rec := out.DocPathMachineRecord; rec != nil {
		d.records[id+"\x00"+rec.Kind+"\x00"+rec.ID] = *rec
	}
	tasks.tasks[id] = out.Task
	d.docs, d.refs, d.refTombstones, d.lanes, d.todos, d.logs, d.nextID = stage.docs, stage.refs, stage.refTombstones, stage.lanes, stage.todos, stage.logs, stage.nextID
	return out, nil
}
