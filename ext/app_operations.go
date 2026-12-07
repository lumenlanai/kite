package ext

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// AppActionStores is a snapshot of the repositories used by a connected app request.
type AppActionStores struct {
	HasTasks, HasDocuments, HasDecisions bool
	GetTask                              func(context.Context, string) (AgentTask, bool, error)
	GetDoc                               func(context.Context, string, string, string, int) (ActionDoc, bool, error)
	PutDoc                               func(context.Context, ActionDocPut) (ActionDoc, error)
	TransitionTask                       func(context.Context, string, string, TaskTransition) (AgentTask, bool, error)
	Overview                             func(context.Context, string, string) (AppActionOverview, error)
}

type AppActionOverview struct {
	Criteria       []AppActionCriterion
	Documents      []ActionDoc
	WaitingForUser bool
}

type AppActionCriterion struct{ ID, Title, State string }

type AppRunCall struct {
	Run                   AppRun
	Purpose, Title, Phase string
	Deadline, NotedAt     time.Time
}

type AppRunDetailsReader func(context.Context, *sql.DB, string, string) ([]AppRun, bool, error)

type AppRunStore interface {
	List(context.Context, string) ([]AppRun, error)
	Get(context.Context, string, string) (AppRun, error)
	Recent(context.Context, string, string) (int, error)
	Put(context.Context, AppRun, uint64) error
	Lock(context.Context, string) (func(), error)
}

type CreatorSettings struct {
	Enabled     bool
	Region      string
	UploadHosts []string
	MediaURL    string
}

type AppOperationHost interface {
	AppOperationBindings(settings func() CreatorSettings) AppOperationBindings
	CreatorSettings() CreatorSettings
}

type AppOperationBindings struct {
	HasPreviews     func() bool
	DurablePreviews func() bool
	PreviewNow      func() time.Time
	CreatorSettings func() CreatorSettings
	CreatorTickets  func() FirstPartyTickets
	WebActorOnline  func(owner string) bool
	DaemonOnline    func(machine string) bool
	SendDaemonFrame func(machine string, frame wire.Frame) bool
	VerifyDaemon    func(token string) (machine string, err error)
	PushCreateEvent func(PushEvent)
}

// AppRunRecoveryProvider resumes plugin-owned work and delivers persisted receipts.
type AppRunRecoveryProvider interface {
	TrackRecoveredRun(context.Context, AppRunKey, time.Time, *time.Timer)
	DeliverRecoveredRun(context.Context, AppRunKey, bool)
}
