// Package schedule coordinates relay background work.
package schedule

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type Scope int

const (
	Local Scope = iota
	Global
)

type Outcome int

const (
	Worked Outcome = iota
	Idle
	Failed
)

type Budget struct {
	Reads, Writes, Tx, RowsWritten int
	Hard                           bool
}
type ProbeFunc func(context.Context) (bool, error)
type RunFunc func(context.Context) (Outcome, error)
type Spec struct {
	Name             string
	Every            time.Duration
	Jitter           float64
	FixedInterval    bool
	Timeout, IdleMax time.Duration
	Scope            Scope
	Budget           Budget
	NoDB             bool
	Probe            ProbeFunc
	FastReason       string
	// LogErrorDetail is for jobs whose errors contain no account or request data.
	LogErrorDetail bool
}
type SpecView struct {
	Name          string        `json:"name"`
	Every         time.Duration `json:"every"`
	Jitter        float64       `json:"jitter"`
	FixedInterval bool          `json:"fixedInterval"`
	Timeout       time.Duration `json:"timeout"`
	IdleMax       time.Duration `json:"idleMax"`
	Scope         Scope         `json:"scope"`
	Budget        Budget        `json:"budget"`
	NoDB          bool          `json:"noDB"`
	HasProbe      bool          `json:"hasProbe"`
	FastReason    string        `json:"fastReason"`
}
type Handle struct {
	spec                          Spec
	run                           RunFunc
	mu                            sync.Mutex
	kick                          chan struct{}
	changed                       chan struct{}
	wake                          time.Time
	history                       []sample
	lastBudgetLog, lastFailureLog time.Time
}
type Scheduler struct {
	mu      sync.Mutex
	handles map[string]*Handle
	started bool
	leader  func() bool
	wg      sync.WaitGroup
}

type sample struct {
	at                      time.Time
	reads, writes, tx, rows int64
}

func (h *Handle) budget(now time.Time, c *Counts) bool {
	cut := now.Add(-time.Minute)
	kept := h.history[:0]
	for _, x := range h.history {
		if x.at.After(cut) {
			kept = append(kept, x)
		}
	}
	h.history = kept
	if c != nil {
		reads, writes, tx, rows := c.Snapshot()
		h.history = append(h.history, sample{now, reads, writes, tx, rows})
	}
	var reads, writes, tx, rows int64
	for _, x := range h.history {
		reads += x.reads
		writes += x.writes
		tx += x.tx
		rows += x.rows
	}
	hit := false
	budget := h.spec.Budget
	if h.spec.NoDB {
		budget = Budget{}
	}
	for _, v := range []struct {
		name   string
		actual int64
		limit  int
	}{{"read", reads, budget.Reads}, {"write", writes, budget.Writes}, {"begin", tx, budget.Tx}, {"rows", rows, budget.RowsWritten}} {
		if v.actual > int64(v.limit) {
			hit = true
			if c != nil {
				if o := observer(); o != nil {
					o.BudgetExceeded(h.spec.Name, v.name)
				}
			}
		}
	}
	if hit && c != nil && (h.lastBudgetLog.IsZero() || now.Sub(h.lastBudgetLog) >= time.Minute) {
		log.Printf("schedule: task=%s budget exceeded: reads=%d/%d writes=%d/%d tx=%d/%d rows=%d/%d", h.spec.Name, reads, budget.Reads, writes, budget.Writes, tx, budget.Tx, rows, budget.RowsWritten)
		h.lastBudgetLog = now
	}
	return hit
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_.]{2,47}$`)
var ErrProbeWrite = errors.New("schedule: probe cannot write or begin transaction")

func New(leader func() bool) *Scheduler {
	return &Scheduler{handles: make(map[string]*Handle), leader: leader}
}
func (s *Scheduler) Register(spec Spec, run RunFunc) (*Handle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil, errors.New("schedule: registration after start")
	}
	if !namePattern.MatchString(spec.Name) || run == nil || spec.Every <= 0 || (spec.Every < time.Second && strings.TrimSpace(spec.FastReason) == "") || spec.Jitter < 0 || spec.Jitter > .5 || (spec.Scope != Local && spec.Scope != Global) {
		return nil, errors.New("schedule: invalid spec")
	}
	if _, ok := s.handles[spec.Name]; ok {
		return nil, fmt.Errorf("schedule: duplicate %s", spec.Name)
	}
	if spec.Jitter == 0 && !spec.FixedInterval {
		spec.Jitter = .1
	}
	if spec.Timeout <= 0 {
		spec.Timeout = min(spec.Every, 30*time.Second)
	}
	if spec.IdleMax == 0 {
		spec.IdleMax = spec.Every * 8
	}
	if spec.IdleMax < spec.Every {
		return nil, errors.New("schedule: idleMax below every")
	}
	if spec.Budget == (Budget{}) && !spec.NoDB {
		spec.Budget.Reads = 60
	}
	if spec.Budget.Reads < 0 || spec.Budget.Writes < 0 || spec.Budget.Tx < 0 || spec.Budget.RowsWritten < 0 {
		return nil, errors.New("schedule: negative budget")
	}
	h := &Handle{spec: spec, run: run, kick: make(chan struct{}, 1), changed: make(chan struct{}, 1)}
	s.handles[spec.Name] = h
	return h, nil
}
func (h *Handle) Kick() {
	select {
	case h.kick <- struct{}{}:
	default:
	}
}
func (h *Handle) WakeAt(t time.Time) {
	h.mu.Lock()
	if h.wake.IsZero() || t.Before(h.wake) {
		h.wake = t
	}
	h.mu.Unlock()
	select {
	case h.changed <- struct{}{}:
	default:
	}
}
func (s *Scheduler) Snapshot() []SpecView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]SpecView, 0, len(s.handles))
	for _, h := range s.handles {
		v := h.spec
		out = append(out, SpecView{v.Name, v.Every, v.Jitter, v.FixedInterval, v.Timeout, v.IdleMax, v.Scope, v.Budget, v.NoDB, v.Probe != nil, v.FastReason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	for _, h := range s.handles {
		s.wg.Add(1)
		go func(h *Handle) { defer s.wg.Done(); s.loop(ctx, h) }(h)
	}
	s.mu.Unlock()
}
func (s *Scheduler) Wait()            { s.wg.Wait() }
func (h *Handle) nextWake() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.wake }
func (h *Handle) consumeWake(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.wake.IsZero() && !h.wake.After(now) {
		h.wake = time.Time{}
	}
}
func (s *Scheduler) loop(ctx context.Context, h *Handle) {
	interval := h.spec.Every
	deadline := time.Now().Add(interval)
	if h.spec.Scope == Global {
		deadline = time.Now().Add(time.Duration(rand.Float64() * float64(interval)))
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		next := deadline
		if wake := h.nextWake(); !wake.IsZero() && wake.Before(next) {
			next = wake
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(max(0, time.Until(next)))
		kicked := false
		select {
		case <-ctx.Done():
			return
		case <-h.changed:
			continue
		case <-h.kick:
			kicked = true
			interval = h.spec.Every
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		h.consumeWake(time.Now())
		outcome := Failed
		if h.spec.Budget.Hard && h.budget(time.Now(), nil) {
			if o := observer(); o != nil {
				o.Run(h.spec.Name, "skipped_budget")
			}
			deadline = time.Now().Add(time.Minute)
			if len(h.history) > 0 {
				deadline = h.history[0].at.Add(time.Minute).Add(time.Nanosecond)
			}
			continue
		}
		if h.spec.Scope == Local || (s.leader != nil && s.leader()) {
			runCtx, cancel := context.WithTimeout(ctx, h.spec.Timeout)
			runCtx = WithSource(runCtx, TaskSource(h.spec.Name))
			runCtx, count := WithCounts(runCtx)
			started := time.Now()
			var runErr error
			if h.spec.Probe != nil {
				ok, err := h.spec.Probe(withProbe(runCtx))
				runErr = err
				if err == nil && !ok {
					outcome = Idle
				} else if err == nil {
					outcome, runErr = h.run(runCtx)
					if runErr != nil {
						outcome = Failed
					}
				}
			} else {
				outcome, runErr = h.run(runCtx)
				if runErr != nil {
					outcome = Failed
				}
			}
			elapsed := time.Since(started)
			if o := observer(); o != nil {
				o.Duration(h.spec.Name, elapsed.Seconds())
			}
			label := map[Outcome]string{Worked: "worked", Idle: "idle", Failed: "failed"}[outcome]
			if runCtx.Err() == context.DeadlineExceeded {
				label = "timeout"
				outcome = Failed
			}
			if label == "" {
				label = "failed"
				outcome = Failed
			}
			if outcome == Failed && (h.lastFailureLog.IsZero() || time.Since(h.lastFailureLog) >= time.Minute) {
				reason := Reason(runErr)
				if label == "timeout" {
					reason = "timeout"
				}
				if runErr != nil && h.spec.LogErrorDetail {
					log.Printf("schedule: task=%s outcome=%s reason=%s error=%q", h.spec.Name, label, reason, Detail(runErr))
				} else {
					log.Printf("schedule: task=%s outcome=%s reason=%s", h.spec.Name, label, reason)
				}
				h.lastFailureLog = time.Now()
			}
			if o := observer(); o != nil {
				o.Run(h.spec.Name, label)
			}
			if outcome == Idle && h.spec.Probe == nil && count.begins.Load() > 0 {
				if o := observer(); o != nil {
					o.IdleTransaction(h.spec.Name)
				}
			}
			h.budget(time.Now(), count)
			cancel()
		} else {
			if o := observer(); o != nil {
				o.Run(h.spec.Name, "skipped_not_leader")
			}
		}
		if outcome == Worked || kicked {
			interval = h.spec.Every
		} else {
			interval = min(h.spec.IdleMax, interval*2)
		}
		jitter := 1 + (rand.Float64()*2-1)*h.spec.Jitter
		deadline = time.Now().Add(time.Duration(float64(interval) * jitter))
	}
}
