package ext

import (
	"context"
	"database/sql"
	"time"
)

type ContainerRecords interface {
	RuntimeRows(context.Context) ([]ContainerRecord, error)
	MutateTx(ctx context.Context, tx *sql.Tx, owner, id string, change func(*ContainerRecord) error) (ContainerRecord, ContainerRecord, error)
	Get(ctx context.Context, owner, id string) (ContainerRecord, error)
	List(ctx context.Context, owner string) ([]ContainerRecord, error)
	ByCreateKey(ctx context.Context, owner, key string) (ContainerRecord, error)
	Create(ctx context.Context, record ContainerRecord) error
	UnreleasedRuns(ctx context.Context, owner string) (int, error)
	ForMachine(ctx context.Context, machine string) (ContainerRecord, error)
	Mutate(ctx context.Context, owner, id string, change func(*ContainerRecord) error) (ContainerRecord, error)
	Rename(ctx context.Context, owner, id, name string) (ContainerRecord, error)
	GetByID(ctx context.Context, id string) (ContainerRecord, error)
}

type ContainerOperations interface {
	SaveAndRelease(ctx context.Context, owner, id, event string) (ContainerRecord, error)
	AdmissionPreview(ctx context.Context, record ContainerRecord) error
	ChannelReady(ctx context.Context, record ContainerRecord) error
	CreateContainer(ctx context.Context, owner, agent, channel, name, purpose string, keys ...string) (ContainerRecord, error)
	ExportSnapshot(ctx context.Context, owner, id string) (string, error)
	Millis() int64
	ReleaseInstance(ctx context.Context, record ContainerRecord) (ContainerRecord, error)
	StartContainer(ctx context.Context, owner, id string, powerOnly bool) (ContainerRecord, error)
	StartForSession(ctx context.Context, owner, id string) (ContainerRecord, error)
	Transition(ctx context.Context, owner, id, event string) (ContainerRecord, error)
	Lock(ctx context.Context, id string) (func(), error)
	Retire(ctx context.Context, record ContainerRecord) error
	LifecyclePolicy() ContainerPolicy
}

type ContainerTimers interface {
	RequestStop(id string)
	MarkRunFinishing(id string) bool
	RunFinishing(id string) bool
	LockOnline(ctx context.Context, id string) (func(), error)
	QueueMemberRelease(member *ContainerMemberStart)
	IsReady(id string) bool
	Push(ContainerDeadline)
	PendingStart(id string) *ContainerPendingStart
	SetPendingStart(id string, start *ContainerPendingStart)
	TryPendingStart(id string, start *ContainerPendingStart) *ContainerPendingStart
	RestorePendingStart(id, request string, previous *ContainerPendingStart)
}

type ContainerTickets interface {
	Deliver(ctx context.Context, record ContainerRecord, onlyMissing bool) error
	StopRefresh(id string)
	IssueTicket(ctx context.Context, owner, id string) error
	StartRefresh(ctx context.Context, owner, id string, kinds ...string) error
	OnPlatformSwitchOff()
}

type ContainerOutputStorage interface {
	SignOutputUpload(ctx context.Context, key string, bytes int64, digest string, until time.Time) (string, map[string]string, error)
	ContainerOutputRepo
}

type ContainerOutputRepo interface {
	ContainerOverQuotaSince(ctx context.Context, owner string) (time.Time, error)
	ReadOutput(ctx context.Context, id string) ([]byte, error)
	DeleteOutput(ctx context.Context, id string) error
	RecordOutput(ctx context.Context, key string, bytes int64, etag, resourceRef string) error
	SnapshotUsage(ctx context.Context, owner string) (SnapshotStorageUsage, error)
}

type ContainerRunMonitor interface {
	Wake(owner string)
	Due() bool
	SweepOutputs(ctx context.Context, at time.Time) error
	Status(ctx context.Context, containerID string) (ContainerRunStatus, error)
}

type ContainerPolicy struct {
	IdleTimeout time.Duration
	Archive     bool
}

type ContainerDeadline struct {
	At      int64
	ID      string
	Kind    string
	Epoch   int64
	Attempt int
}

type ContainerPendingStart struct {
	PowerResume bool
	Member      *ContainerMemberStart
	Request     string
	Run         func(context.Context) error
}

type SnapshotStorageUsage struct {
	OverQuota bool
	Complete  bool
}

type ContainerRunStatus struct {
	Owner string
	ID    string
	State string
}
