package ext

import (
	"context"
	"errors"
	"time"
)

var ErrPlanNotFound = errors.New("plan not found")

type ProjectPlans interface {
	SavePlan(ctx context.Context, owner string, in PlanWrite) (PlanReceipt, error)
	ListPlans(ctx context.Context, owner, project, after string, limit int) ([]PlanSummary, string, error)
	ReadPlan(ctx context.Context, owner, planID string, version int) (PlanDoc, error)
	Projects(ctx context.Context, owner string) ([]string, error)
}

type ProjectPlansProvider interface {
	ProjectPlans() ProjectPlans
}

type PlanWrite struct {
	PlanID          string
	Project         string
	Title           string
	Markdown        string
	SourceKind      string
	SourceRef       string
	ExpectedVersion *int
}

type PlanReceipt struct {
	PlanID  string
	Version int
	Created bool
}

type PlanConflict struct{ Latest int }

func (*PlanConflict) Error() string { return "conflict" }

type PlanSummary struct {
	PlanID     string
	Project    string
	Title      string
	Version    int
	SourceKind string
	SourceRef  string
	SavedAt    time.Time
}

type PlanDoc struct {
	PlanSummary
	Markdown string
}
