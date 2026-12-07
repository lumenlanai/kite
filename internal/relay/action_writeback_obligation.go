package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

// SSOTSyncPending 等待写回。这是"文档应用暂时不可用"时对用户呈现的状态。
const SSOTSyncPending = ext.SSOTSyncPending

type writebackFact = ext.WritebackFact

type writebackObligation = ext.WritebackObligation

type writebackRepository interface {
	EnqueueSSOTSync(
		ctx context.Context,
		item writebackObligation,
	) (writebackObligation, bool, error)

	LeaseSSOTSync(ctx context.Context, limit int, now time.Time) ([]writebackObligation, error)

	CompleteSSOTSync(
		ctx context.Context,
		owner, id string,
		receiptVersion uint64,
		now time.Time,
	) (writebackObligation, error)

	FailSSOTSync(
		ctx context.Context,
		owner, id, nextState, reason string,
		now time.Time,
	) (writebackObligation, error)

	RequeueSSOTSync(
		ctx context.Context,
		owner, id string,
		expectedVersion uint64,
		now time.Time,
	) (writebackObligation, error)
	ListSSOTSync(
		ctx context.Context,
		owner, projectID string,
		states []string,
		limit int,
	) ([]writebackObligation, error)

	CountUnsyncedSSOT(ctx context.Context, owner, projectID string) (int, error)
	DeleteAccountSSOTSync(ctx context.Context, owner string) error
}

var (
	errSSOTSyncInvalid  = errors.New("invalid deerlight sync obligation")
	errSSOTSyncConflict = errors.New("deerlight sync obligation revision conflict")
	errSSOTSyncNotFound = errors.New("deerlight sync obligation not found")
)

const (
	SSOTSyncSyncing = "syncing"
	SSOTSyncSynced  = "synced"
	// SSOTSyncConflict expectedVersion 与文档应用当前版本不一致。**不覆盖**，等人看。
	SSOTSyncConflict = ext.SSOTSyncConflict
	// SSOTSyncNeedsReview 冲突之外需要人处理的情形（如目标文档已不存在）。
	SSOTSyncNeedsReview = ext.SSOTSyncNeedsReview
	// SSOTSyncFailed 连续失败到上限，与 conflict 分开：一个是"写不进去"，一个是"不该硬写"。
	SSOTSyncFailed = "failed"
)

// 正式事实的事件类型。只有这几类会投影到文档应用——它们都是"结论"，不是过程。
const (
	SSOTEventWorkReported       = "work.reported"
	SSOTEventArtifactsCommitted = "artifacts.committed"
	SSOTEventQCCompleted        = "qc.completed"
	SSOTEventGateDecided        = "gate.decided"
	SSOTEventReleaseCompleted   = "release.completed"
)

const (
	maxSSOTFacts          = 32
	maxSSOTFactKeyRunes   = 64
	maxSSOTFactValueRunes = 512
	maxSSOTSummaryRunes   = 1024
	maxSSOTAttempts       = 12
)

func validSSOTSyncState(state string) bool {
	switch state {
	case SSOTSyncPending, SSOTSyncSyncing, SSOTSyncSynced,
		SSOTSyncConflict, SSOTSyncNeedsReview, SSOTSyncFailed:
		return true
	default:
		return false
	}
}

func validSSOTEventType(eventType string) bool {
	switch eventType {
	case SSOTEventWorkReported, SSOTEventArtifactsCommitted, SSOTEventQCCompleted,
		SSOTEventGateDecided, SSOTEventReleaseCompleted:
		return true
	default:
		return false
	}
}

func ssotSyncTerminalState(state string) bool {
	// synced 是唯一的"完成"。conflict / needs_review / failed 都还等着人或重试，
	// 把它们算成终态，等于让写不进去的事实悄悄消失。
	return state == SSOTSyncSynced
}

func ssotSyncTransitionAllowed(from, to string) bool {
	if from == to {
		return true
	}
	if from == SSOTSyncSynced {
		return false
	}
	switch from {
	case SSOTSyncPending:
		return to == SSOTSyncSyncing
	case SSOTSyncSyncing:
		return to == SSOTSyncSynced || to == SSOTSyncPending ||
			to == SSOTSyncConflict || to == SSOTSyncNeedsReview || to == SSOTSyncFailed
	case SSOTSyncConflict, SSOTSyncNeedsReview, SSOTSyncFailed:
		// 人处理完可以重新排队重试（比如取到新的 expectedVersion 之后）。
		return to == SSOTSyncPending
	default:
		return false
	}
}

func normalizeSSOTSyncObligation(item *writebackObligation) {
	item.ID = strings.TrimSpace(item.ID)
	item.Owner = strings.TrimSpace(item.Owner)
	item.ProjectID = strings.TrimSpace(item.ProjectID)
	item.WorkOrderID = strings.TrimSpace(item.WorkOrderID)
	item.EventID = strings.TrimSpace(item.EventID)
	item.EventType = strings.TrimSpace(item.EventType)
	item.DocumentID = strings.TrimSpace(item.DocumentID)
	item.State = strings.TrimSpace(item.State)
	item.LastError = strings.TrimSpace(item.LastError)
	item.Payload.Summary = strings.TrimSpace(item.Payload.Summary)
	for i := range item.Payload.Facts {
		item.Payload.Facts[i].Key = strings.TrimSpace(item.Payload.Facts[i].Key)
		item.Payload.Facts[i].Value = strings.TrimSpace(item.Payload.Facts[i].Value)
	}
	sort.SliceStable(item.Payload.Facts, func(a, b int) bool {
		return item.Payload.Facts[a].Key < item.Payload.Facts[b].Key
	})
	for i := range item.Payload.Refs {
		normalizeLifecycleRef(&item.Payload.Refs[i])
	}
	if item.Payload.Facts == nil {
		item.Payload.Facts = []writebackFact{}
	}
	if item.Payload.Refs == nil {
		item.Payload.Refs = []LifecycleActionRef{}
	}
}

func validSSOTSyncObligation(item writebackObligation) bool {
	if !ids.ValidOpaqueID(item.ID, 64) ||
		!ids.ValidOpaqueID(item.Owner, 191) ||
		!ids.ValidOpaqueID(item.EventID, 64) ||
		!validSSOTEventType(item.EventType) ||
		!ids.ValidOpaqueID(item.DocumentID, 191) ||
		!validSSOTSyncState(item.State) {
		return false
	}
	if item.ProjectID != "" && !ids.ValidOpaqueID(item.ProjectID, 64) {
		return false
	}
	if item.WorkOrderID != "" && !ids.ValidOpaqueID(item.WorkOrderID, 64) {
		return false
	}
	// expectedVersion 为 0 表示"这份文档还不存在，本次是首次创建"。首次创建之外一律要有基准版本，
	// 否则 CAS 无从谈起，写回就退化成无条件覆盖。
	if len(item.Payload.Facts) > maxSSOTFacts || len(item.Payload.Refs) > lifecycleMaxRefs {
		return false
	}
	if !validActionText(item.Payload.Summary, maxSSOTSummaryRunes, false) {
		return false
	}
	seen := make(map[string]struct{}, len(item.Payload.Facts))
	for _, fact := range item.Payload.Facts {
		if !ids.ValidOpaqueID(fact.Key, maxSSOTFactKeyRunes) ||
			!validActionText(fact.Value, maxSSOTFactValueRunes, true) {
			return false
		}
		if _, dup := seen[fact.Key]; dup {
			return false
		}
		seen[fact.Key] = struct{}{}
	}
	for _, ref := range item.Payload.Refs {
		if !validLifecycleRef(ref) {
			return false
		}
	}
	if item.Attempt > maxSSOTAttempts {
		return false
	}
	if !validActionText(item.LastError, lifecycleMaxErrorRunes, false) {
		return false
	}
	return !item.CreatedAt.IsZero() && !item.UpdatedAt.IsZero() && !item.AvailableAt.IsZero()
}
