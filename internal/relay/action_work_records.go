package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
)

// ActionWorkRecord holds source facts for one intake or review submission.
// Data is typed by the service. The tool caller cannot write arbitrary records.
type ActionWorkRecord = ext.ActionWorkRecord

type ActionRecordWrite struct {
	Record            ActionWorkRecord
	ExpectedVersion   int
	PendingIntakeOnly bool
	RetriageFrom      string
	DropLane          string
	WithdrawTarget    *intakeWithdrawal
	Idem              *WriteKeyClaim
	Guard             TaskGuard
	// NewLane is inserted in the same transaction as triage, never after it.
	NewLane         *ActionLane
	ExistingLaneKey string
	// ReturnDelivery commits a member notification with its host verdict.
	ReturnDelivery *sessionDelivery
	DeliveryStore  *sessionDeliveryStore
	// ReviewFact commits a host verdict with its submission transition.
	ReviewFact *LaneFact
	// Log is committed with the work record, so a consumed override cannot lose its audit trail.
	Log *ActionLogEntry
	Now time.Time
}

type intakeWithdrawal struct {
	TaskID string `json:"taskId"`
	ID     string `json:"intakeId"`
	Reason string `json:"reason"`
}

func withdrawnIntakeRecord(source ActionWorkRecord, old ActionWorkRecord, request intakeWithdrawal, now time.Time) (ActionWorkRecord, error) {
	if source.Kind != "intake" || old.Owner != source.Owner || old.TaskID != request.TaskID || old.Kind != "intake" || old.ID != request.ID || request.TaskID == source.TaskID || request.Reason == "" {
		return old, errInvalidArguments
	}
	var intake actionIntake
	if json.Unmarshal(old.Data, &intake) != nil || intake.Source.Ref != "action:"+source.TaskID+"/intake:"+source.ID {
		return old, errDossierConflict
	}
	if intake.Triage.State != "pending" {
		return old, errors.New("intake_merge_target_triaged")
	}
	intake.Triage = intakeTriage{State: "withdrawn", Reason: request.Reason}
	data, err := json.Marshal(intake)
	if err != nil {
		return old, err
	}
	old.Data, old.Version, old.UpdatedAt = data, old.Version+1, now.UTC()
	return old, nil
}

func cloneWorkRecord(r ActionWorkRecord) ActionWorkRecord {
	r.Data = append(json.RawMessage(nil), r.Data...)
	return r
}

func (s *memActionDossierStore) GetActionRecord(_ context.Context, owner, taskID, kind, id string) (ActionWorkRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.records[taskID+"\x00"+kind+"\x00"+id]
	if !found || r.Owner != owner {
		return ActionWorkRecord{}, false, nil
	}
	return cloneWorkRecord(r), true, nil
}

func validateRecordWrite(in ActionRecordWrite, old ActionWorkRecord, found bool) (ActionWorkRecord, error) {
	r := in.Record
	if (r.Kind != "intake" && r.Kind != "submission") || r.ID == "" || len(r.ID) > 64 || r.Owner == "" || r.TaskID == "" || !json.Valid(r.Data) || len(r.Data) > 64<<10 || in.Idem == nil || !in.Idem.valid() {
		return r, errInvalidArguments
	}
	if in.Log != nil && (in.Log.Owner != r.Owner || in.Log.TaskID != r.TaskID || in.Log.Idem != nil) {
		return r, errInvalidArguments
	}
	if found && (old.Owner != r.Owner || old.Version != in.ExpectedVersion) || !found && in.ExpectedVersion != 0 {
		return r, errDossierConflict
	}
	if in.PendingIntakeOnly {
		var intake actionIntake
		if !found || old.Kind != "intake" || json.Unmarshal(old.Data, &intake) != nil || intake.Triage.State != "pending" {
			return r, errors.New("intake_already_triaged")
		}
	}
	if in.RetriageFrom != "" {
		var intake actionIntake
		if !found || old.Kind != "intake" || json.Unmarshal(old.Data, &intake) != nil || intake.Triage.State != in.RetriageFrom {
			return r, errDossierConflict
		}
		if in.DropLane != "" && intake.Triage.LaneKey != in.DropLane {
			return r, errDossierConflict
		}
		if in.WithdrawTarget != nil {
			targetTask, targetID, ok := splitMergedActionIntake(intake.Triage.MergedInto)
			if intake.Triage.State != "merged" || intake.Triage.MergedKind != "action" || !ok || targetTask != in.WithdrawTarget.TaskID || targetID != in.WithdrawTarget.ID {
				return r, errInvalidArguments
			}
		}
		var updated actionIntake
		if json.Unmarshal(r.Data, &updated) != nil || len(updated.History) != len(intake.History)+1 {
			return r, errInvalidArguments
		}
		for i := range intake.History {
			if digest.JSON(intake.History[i]) != digest.JSON(updated.History[i]) {
				return r, errInvalidArguments
			}
		}
		entry := updated.History[len(intake.History)]
		if digest.JSON(entry.Triage) != digest.JSON(intake.Triage) || entry.Reason == "" || entry.By == "" || entry.At.IsZero() {
			return r, errInvalidArguments
		}
	}
	if in.DropLane != "" && (old.Kind != "intake" || in.RetriageFrom != "to_lane" || !validLaneKey(in.DropLane) || in.ReviewFact != nil) {
		return r, errInvalidArguments
	}
	if in.WithdrawTarget != nil && in.RetriageFrom != "merged" {
		return r, errInvalidArguments
	}
	if found && sameDossierJSON(string(old.Data), string(r.Data)) {
		return cloneWorkRecord(old), nil
	}
	r.Version = in.ExpectedVersion + 1
	r.CreatedAt = old.CreatedAt
	if !found {
		r.CreatedAt = in.Now.UTC()
	}
	r.UpdatedAt = in.Now.UTC()
	return cloneWorkRecord(r), nil
}

func canDropUnsentLane(lane ActionLane) bool {
	return lane.Status == laneStatusQueued && lane.SessionID == "" && len(lane.History) == 0 && (lane.Contract == nil || lane.Contract.DispatchedAt == nil)
}

var (
	errIntakeLaneNotFound = hintedError{code: "intake_lane_not_found", hint: agenttext.T(agenttext.ZH, "intake_lane.not_found", nil)}
	errIntakeLaneInUse    = hintedError{code: "intake_lane_in_use", hint: agenttext.T(agenttext.ZH, "intake_lane.in_use", nil)}
)

func validateIntakeLaneTarget(lane ActionLane, key string) error {
	if lane.LaneKey != key {
		return errIntakeLaneNotFound
	}
	if lane.Status == laneStatusDone || lane.Status == laneStatusDropped {
		return hintedError{code: "intake_lane_ended", hint: agenttext.T(agenttext.ZH, "intake_lane.ended", nil)}
	}
	return nil
}

func (s *memActionDossierStore) WriteActionRecord(ctx context.Context, in ActionRecordWrite) (ActionWorkRecord, error) {
	return s.writeActionRecordCA2(ctx, in)
}

func (s *memActionDossierStore) ListActionRecords(_ context.Context, owner, taskID, kind string) ([]ActionWorkRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ActionWorkRecord{}
	for _, r := range s.records {
		if r.Owner == owner && r.TaskID == taskID && r.Kind == kind {
			out = append(out, cloneWorkRecord(r))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out, nil
}

func newTodoCount(todos []ActionTodo) int {
	n := 0
	for _, todo := range todos {
		if todo.ID == 0 {
			n++
		}
	}
	return n
}

func (s *memActionDossierStore) checkTodoQuotaLocked(ctx context.Context, owner, taskID string, fresh int, noticeID string) error {
	if fresh == 0 || len(s.todos[taskID])+fresh <= actionTodosMax {
		return nil
	}
	if noticeID != "" {
		record := s.records[taskID+"\x00submission\x00"+noticeID]
		if record.Owner == owner {
			decided, err := s.submissionDecided(ctx, record)
			if err != nil || decided {
				return err
			}
		}
	}
	if fresh > actionTodosMax {
		return dossierFullError{Reason: "todos"}
	}
	used := fresh
	for _, todo := range s.todos[taskID] {
		if todo.Owner != owner {
			continue
		}
		if todo.submissionID != "" {
			r := s.records[taskID+"\x00submission\x00"+todo.submissionID]
			if r.Owner == owner {
				decided, err := s.submissionDecided(ctx, r)
				if err != nil {
					return err
				}
				if decided {
					continue
				}
			}
		}
		used++
		if used > actionTodosMax {
			return dossierFullError{Reason: "todos"}
		}
	}
	return nil
}

func (s *memActionDossierStore) submissionDecided(ctx context.Context, row ActionWorkRecord) (bool, error) {
	if row.Kind != "submission" {
		return false, nil
	}
	var sub struct {
		State      string
		Kind       string
		DecisionID string
	}
	if err := json.Unmarshal(row.Data, &sub); err != nil {
		return false, err
	}
	switch sub.State {
	case "host_passed", "host_returned":
		return true, nil
	case "shown_to_user":
		if sub.DecisionID == "" {
			return false, nil
		}
		if sub.Kind == "debug_page" {
			if s.views == nil {
				return false, nil
			}
			view, ok, err := s.views.Get(ctx, row.Owner, sub.DecisionID)
			return ok && view.ResolvedBy == decisionByUser && (view.Status == decisionAnswered || view.Status == decisionWithdrawn), err
		}
		if s.decisions != nil {
			d, ok, err := s.decisions.GetDecision(ctx, row.Owner, sub.DecisionID)
			return ok && d.TaskID == row.TaskID && d.Status == decisionAnswered && d.ResolvedBy == decisionByUser, err
		}
	}
	return false, nil
}
