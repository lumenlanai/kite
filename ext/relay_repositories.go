package ext

import (
	"context"
	"encoding/json"
	"time"
)

type CacheWriteScope[K comparable] interface {
	Write(ctx context.Context, key K, run func(context.Context) error) error
}

// ReadLockedCA2 executes a locking read inside the writer scope. The enclosing
// transaction keeps ownership of the row mutation and commit.
func ReadLockedCA2[K comparable, V any](ctx context.Context, scope CacheWriteScope[K], key K, query func(context.Context, K) (V, bool, error)) (value V, found bool, err error) {
	err = scope.Write(ctx, key, func(ctx context.Context) error {
		value, found, err = query(ctx, key)
		return err
	})
	return
}

type SessionRunRepo interface {
	StartRun(context.Context, SessionRun) (bool, error)
	TransitionCurrent(context.Context, string, time.Time, string, string) (bool, error)
	Query(context.Context, SessionRunQuery) ([]SessionRun, error)
}

type DelegatedTaskHistory interface {
	ListByOwnerFiltered(owner string, query DelegationQuery) ([]DelegatedTask, int, error)
	Get(owner, id string) (DelegatedTask, bool, error)
	DeleteTerminal(owner, id string) (deleted, found bool, err error)
	DeleteAllTerminal(owner string) (int, error)
}

type AgentEventLog interface {
	ListAgentEventsInWindow(context.Context, AgentEventWindowQuery) ([]AgentEvent, error)
	AppendAgentEvent(ctx context.Context, event AgentEvent, dedupeKey string) (AgentEvent, bool, error)
	ListAgentEvents(ctx context.Context, owner string, since uint64, limit int) ([]AgentEvent, error)
	AgentEventBounds(ctx context.Context, owner string) (oldest, head uint64, err error)
	ListSessionEvents(ctx context.Context, query AgentEventQuery) ([]AgentEvent, error)
	PurgeAgentEventsBefore(ctx context.Context, before time.Time) (int64, error)
	SealTaskEvents(ctx context.Context, seal TaskEventSeal, events []AgentEvent) (applied bool, err error)
	ListUnsettledSeals(ctx context.Context, limit int) ([]TaskEventSeal, error)
	TaskEventSealOf(ctx context.Context, owner, taskID string) (TaskEventSeal, bool, error)
	ListSealedTaskEvents(ctx context.Context, query SealedEventQuery) ([]AgentEvent, error)
	DeleteTaskEventSeals(ctx context.Context, owner string) error
}

type AgentSayHiRepo interface {
	GetConfig(ctx context.Context, accountID string) (AgentSayHiConfig, error)
	ReplaceConfig(ctx context.Context, cfg *AgentSayHiConfig) error
	DeleteMachine(ctx context.Context, accountID, machineID string) error
	DeleteAccount(ctx context.Context, accountID string) error
	ListEnabledConfigs(ctx context.Context) ([]AgentSayHiConfig, error)
	ObserveWindow(ctx context.Context, accountID string, window AgentSayHiWindow) error
	ClaimRun(ctx context.Context, run *AgentSayHiRun) (inserted bool, err error)
	GetRunByRequest(ctx context.Context, requestID string) (*AgentSayHiRun, bool, error)
	GetLatestRun(ctx context.Context, accountID string) (*AgentSayHiRun, bool, error)
	FinalizeRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) (updated bool, err error)
	UpdateRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) error
	ExpireClaimedRuns(ctx context.Context, now time.Time) (expired int64, err error)
}

type NotificationStreamLog interface {
	RegisterNotificationStream(ctx context.Context, owner string, now time.Time) error
	AppendNotificationStreamEvent(ctx context.Context, owner, eventType, dedupeKey string, payload json.RawMessage, activeSince time.Time) (event NotificationStreamEvent, recorded bool, err error)
	ListNotificationStreamEvents(ctx context.Context, owner string, since uint64, limit int) ([]NotificationStreamEvent, error)
	NotificationStreamBounds(ctx context.Context, owner string) (oldest, head uint64, err error)
	PurgeNotificationStreamBefore(ctx context.Context, before time.Time) (int64, error)
	DeleteNotificationStreamAccount(ctx context.Context, owner string) error
}
