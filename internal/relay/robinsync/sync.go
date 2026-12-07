// Package robinsync delivers durable action facts to project tracker. A failed delivery
// never changes the source fact. Only a confirmed receipt is marked synced.
package robinsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

const MaxAttempts = 5
const Lease = time.Minute
const DeliverTimeout = 20 * time.Second

type Target struct {
	MilestoneScope []string `json:"milestoneScope,omitempty"`
	ProjectID      string   `json:"projectId"`
	MilestoneID    string   `json:"milestoneId"`
	PlanItemID     string   `json:"planItemId"`
	Code           string   `json:"code,omitempty"`
}
type Job struct {
	ID        string `json:"id"`
	Owner     string `json:"-"`
	TaskID    string `json:"-"`
	LaneKey   string `json:"laneKey"`
	Operation string `json:"operation"`
	Target
	EvidenceRef string    `json:"evidenceRef,omitempty"`
	State       string    `json:"state"`
	Attempts    int       `json:"attempts"`
	Generation  int       `json:"generation"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	NextAt      time.Time `json:"nextAt"`
	CreatedAt   time.Time `json:"createdAt"`
}

func NewJob(owner, task, lane, event, operation string, t Target, ref string, now time.Time) Job {
	identityLane := lane
	if operation == "evidence" {
		identityLane = ""
		event = ""
	} // AC + reference, independent of the carrier/event.
	if operation == "start" {
		t.Code = ""
	}
	raw, _ := json.Marshal([]string{owner, task, identityLane, event, operation, t.ProjectID, t.MilestoneID, t.PlanItemID, t.Code, ref})
	h := sha256.Sum256(raw)
	return Job{ID: hex.EncodeToString(h[:]), Owner: owner, TaskID: task, LaneKey: lane, Operation: operation, Target: t, EvidenceRef: ref, State: "pending", Generation: 1, NextAt: now, CreatedAt: now}
}

type Outcome struct {
	State, ErrorCode string
	NextAt           time.Time
}
type Queue interface {
	Claim(context.Context, time.Time) (Job, bool, error)
	Finish(context.Context, Job, Outcome) error
}
type Engine struct {
	Queue   Queue
	Deliver func(context.Context, Job) error
	OnDead  func(Job)
}

func (e Engine) Step(ctx context.Context, now time.Time) (bool, error) {
	j, ok, err := e.Queue.Claim(ctx, now)
	if err != nil || !ok {
		return false, err
	}
	o := Outcome{State: "synced", NextAt: now}
	if j.Attempts > MaxAttempts {
		o.State = "dead"
		o.ErrorCode = "retry_exhausted"
	} else {
		callCtx, cancel := context.WithTimeout(ctx, DeliverTimeout)
		err = e.Deliver(callCtx, j)
		cancel()
		if err != nil {
			o.State = "pending"
			o.ErrorCode = "robin_unavailable"
			var coded interface{ SyncCode() string }
			if errors.As(err, &coded) {
				o.ErrorCode = coded.SyncCode()
			}
			var permanent interface{ Permanent() bool }
			if j.Attempts >= MaxAttempts || (errors.As(err, &permanent) && permanent.Permanent()) {
				o.State = "dead"
			}
			if o.State == "pending" {
				// Five deliveries span a routine project tracker deployment: 42m30s
				// before the final attempt, without extending the attempt cap.
				delays := [...]time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}
				o.NextAt = now.Add(delays[j.Attempts-1])
			}
		}
	}
	if err := e.Queue.Finish(ctx, j, o); err != nil {
		return true, err
	}
	// A completed plan is an expected refusal to reopen, not an outage.
	if o.State == "dead" && o.ErrorCode != "plan_item_not_startable" && e.OnDead != nil {
		j.State = o.State
		j.ErrorCode = o.ErrorCode
		e.OnDead(j)
	}
	return true, nil
}
