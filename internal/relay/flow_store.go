package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

var (
	errFlowMissing   = errors.New("flow run not found")
	errFlowSlotTaken = errors.New("another run holds the slot")
	errFlowKeyTaken  = errors.New("request key already used")
)

const (
	flowLogMaxLines  = 2000
	flowLogKept      = 90 * 24 * time.Hour
	flowRunKept      = 180 * 24 * time.Hour
	flowLogLineBytes = 2000
)

// flowStore keeps runs, their steps and their log.
type flowStore interface {
	// create writes a new run. before and after, either may be nil, take part in
	// its transaction: a grant is claimed first, a card put up last. The
	// in-memory store has no transaction and calls neither.
	create(ctx context.Context, run flowRun, steps []flowRunStep, events []wire.FlowEvent, before, after func(*sql.Tx) error) error
	// get reads a run and its steps; an empty owner reads any account's.
	get(ctx context.Context, owner, runID string) (flowRun, []flowRunStep, error)
	byKey(ctx context.Context, owner, key string) (string, error)
	active(ctx context.Context, owner, productID, kind string) (string, error)
	// jobRun finds the unended run with a step under this job id.
	jobRun(ctx context.Context, jobID string) (string, error)
	// update locks one run, lets change edit it and saves what changed, all or nothing.
	update(ctx context.Context, runID string, now int64, change func(*flowTx) error) error
	// due lists unleased runs with something to move.
	due(ctx context.Context, now int64, limit int) ([]string, error)
	lastSeq(ctx context.Context, runID string) (int64, error)
	// list returns an account's runs, newest first.
	list(ctx context.Context, owner string, q flowRunQuery) ([]flowRun, error)
	// events returns part of a run's log, oldest first, and whether there is more.
	events(ctx context.Context, runID string, q flowEventQuery) ([]wire.FlowEvent, bool, error)
	// postpone puts off an unleased run without reading its plan.
	postpone(ctx context.Context, runID string, now, until int64) error
	purgeOwner(ctx context.Context, owner string) error
	prune(ctx context.Context, now int64) error
}

// flowChanged applies change and, when a reader could see the difference, moves
// the revision on. Taking or releasing a lease does not.
func flowChanged(t *flowTx, change func(*flowTx) error) (bool, error) {
	if err := json.Unmarshal([]byte(t.run.Plan), &t.frozen); err != nil {
		return false, err
	}
	before, steps := t.run, slices.Clone(t.steps)
	if err := change(t); err != nil {
		return false, err
	}
	visible := before
	visible.LeaseOwner, visible.LeaseUntil, visible.LeaseEpoch = t.run.LeaseOwner, t.run.LeaseUntil, t.run.LeaseEpoch
	if visible != t.run || len(t.events) != 0 || !reflect.DeepEqual(flowVisibleSteps(steps), flowVisibleSteps(t.steps)) {
		t.run.Rev++
		return true, nil
	}
	return before != t.run || !reflect.DeepEqual(steps, t.steps), nil
}

// flowVisibleSteps drops what only the executor reads: when to check next, what
// later steps take from this one and a hold's count of misses.
func flowVisibleSteps(steps []flowRunStep) []flowRunStep {
	visible := slices.Clone(steps)
	for i := range visible {
		visible[i].NextCheckAt, visible[i].Output, visible[i].Created = 0, nil, nil
	}
	return visible
}

// flowDue says whether an executor has something to do with an unleased run.
func flowDue(run flowRun, now int64) bool {
	if run.LeaseUntil > now {
		return false
	}
	switch run.State {
	case wire.FlowRunAwaitingApproval:
		return run.CreatedAt <= now-flowApprovalTTL.Milliseconds()
	case wire.FlowRunRunning, wire.FlowRunPaused, wire.FlowRunFinishing, wire.FlowRunCleanupFailed:
		return true
	}
	return false
}

func flowOmitted(seq int64) wire.FlowEvent {
	return wire.FlowEvent{Seq: seq, Level: flowLogOmitted, Text: strconv.FormatInt(seq, 10)}
}

type memFlowRun struct {
	run    flowRun
	steps  []flowRunStep
	events []wire.FlowEvent
}

type memFlowStore struct {
	mu   sync.Mutex
	runs map[string]*memFlowRun
}

func newMemFlowStore() *memFlowStore { return &memFlowStore{runs: map[string]*memFlowRun{}} }

func (s *memFlowStore) create(_ context.Context, run flowRun, steps []flowRunStep, events []wire.FlowEvent, _, _ func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.runs {
		if other.run.Owner != run.Owner {
			continue
		}
		if other.run.RequestKey == run.RequestKey {
			return errFlowKeyTaken
		}
		if !flowRunEnded(other.run.State) && other.run.ProductID == run.ProductID && other.run.Kind == run.Kind {
			return errFlowSlotTaken
		}
	}
	entry := &memFlowRun{run: run, steps: slices.Clone(steps)}
	entry.append(events, run.CreatedAt)
	s.runs[run.ID] = entry
	return nil
}

func (e *memFlowRun) append(events []wire.FlowEvent, now int64) {
	for _, event := range events {
		last := int64(0)
		if n := len(e.events); n != 0 {
			last = e.events[n-1].Seq
		}
		event.Seq, event.At = last+1, flowTime(now)
		e.events = append(e.events, event)
	}
	if n := len(e.events); n != 0 && e.events[n-1].Seq > flowLogMaxLines {
		cut := e.events[n-1].Seq - flowLogMaxLines + 1
		e.events = slices.DeleteFunc(e.events, func(event wire.FlowEvent) bool { return event.Seq <= cut })
		e.events = slices.Insert(e.events, 0, flowOmitted(cut))
	}
}

func (s *memFlowStore) get(_ context.Context, owner, runID string) (flowRun, []flowRunStep, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.runs[runID]
	if !ok || owner != "" && entry.run.Owner != owner {
		return flowRun{}, nil, errFlowMissing
	}
	return entry.run, slices.Clone(entry.steps), nil
}

func (s *memFlowStore) find(match func(flowRun) bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entry := range s.runs {
		if match(entry.run) {
			return id, nil
		}
	}
	return "", errFlowMissing
}

func (s *memFlowStore) byKey(_ context.Context, owner, key string) (string, error) {
	return s.find(func(run flowRun) bool { return run.Owner == owner && run.RequestKey == key })
}

func (s *memFlowStore) active(_ context.Context, owner, productID, kind string) (string, error) {
	return s.find(func(run flowRun) bool {
		return run.Owner == owner && run.ProductID == productID && run.Kind == kind && !flowRunEnded(run.State)
	})
}

func (s *memFlowStore) jobRun(_ context.Context, jobID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entry := range s.runs {
		if !flowRunEnded(entry.run.State) && slices.ContainsFunc(entry.steps, func(row flowRunStep) bool { return row.JobID == jobID }) {
			return id, nil
		}
	}
	return "", errFlowMissing
}

func (s *memFlowStore) update(ctx context.Context, runID string, now int64, change func(*flowTx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.runs[runID]
	if !ok {
		return errFlowMissing
	}
	t := &flowTx{ctx: ctx, now: now, run: entry.run, steps: slices.Clone(entry.steps)}
	changed, err := flowChanged(t, change)
	if err != nil || !changed {
		return err
	}
	entry.run, entry.steps = t.run, t.steps
	entry.append(t.events, now)
	return nil
}

func (s *memFlowStore) due(_ context.Context, now int64, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, entry := range s.runs {
		if len(ids) < limit && flowDue(entry.run, now) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *memFlowStore) postpone(_ context.Context, runID string, now, until int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.runs[runID]; ok && entry.run.LeaseUntil <= now {
		entry.run.LeaseUntil = until
	}
	return nil
}

func (s *memFlowStore) lastSeq(_ context.Context, runID string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.runs[runID]; ok && len(entry.events) != 0 {
		return entry.events[len(entry.events)-1].Seq, nil
	}
	return 0, nil
}

func (s *memFlowStore) purgeOwner(_ context.Context, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entry := range s.runs {
		if entry.run.Owner == owner {
			delete(s.runs, id)
		}
	}
	return nil
}

func (s *memFlowStore) prune(_ context.Context, now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, entry := range s.runs {
		switch finished := entry.run.FinishedAt; {
		case finished == 0:
		case finished < now-flowRunKept.Milliseconds():
			delete(s.runs, id)
		case finished < now-flowLogKept.Milliseconds():
			entry.events = nil
		}
	}
	return nil
}
