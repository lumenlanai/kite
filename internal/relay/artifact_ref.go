package relay

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
)

// 委派 shell 命令输出的工件引用：内容在对象存储里，这里只留取用坐标与摘要，
// 于是回执与 MCP 出参永远有界——输出再大也只走这些字段。

var (
	errArtifactInvalid  = errors.New("invalid artifact ref")
	errArtifactConflict = errors.New("artifact ref identity conflict")
)

// ArtifactKindCommandLog 是目前唯一的工件种类：委派 shell 命令的完整输出。
const ArtifactKindCommandLog = "command_log"

const (
	maxArtifactStorageRefRunes = 1024
	maxArtifactMIMERunes       = 128
	// 单份工件 2 GiB 上限：再大的东西不该以"一次任务的输出"形态存在，
	// 且 uint64 之外的边界要在入口就挡住，而不是等对象存储报错。
	maxArtifactSizeBytes = 2 << 30
)

type ArtifactRef struct {
	ID          string    `json:"id"`
	Owner       string    `json:"-"`
	ProjectID   string    `json:"projectId,omitempty"`
	WorkOrderID string    `json:"workOrderId,omitempty"`
	Attempt     uint32    `json:"attempt"`
	Kind        string    `json:"kind"`
	SHA256      string    `json:"sha256"`
	SizeBytes   uint64    `json:"sizeBytes"`
	MIME        string    `json:"mime"`
	Producer    string    `json:"producer"`
	RunID       string    `json:"runId,omitempty"`
	StorageRef  string    `json:"storageRef"`
	CreatedAt   time.Time `json:"createdAt"`
}

type ArtifactBatchKey struct {
	WorkOrderID string
	Attempt     uint32
}

func normalizeArtifactRef(ref *ArtifactRef) {
	ref.ID = strings.TrimSpace(ref.ID)
	ref.Owner = strings.TrimSpace(ref.Owner)
	ref.ProjectID = strings.TrimSpace(ref.ProjectID)
	ref.WorkOrderID = strings.TrimSpace(ref.WorkOrderID)
	ref.Kind = strings.TrimSpace(ref.Kind)
	ref.SHA256 = strings.ToLower(strings.TrimSpace(ref.SHA256))
	ref.MIME = strings.TrimSpace(ref.MIME)
	ref.Producer = strings.TrimSpace(ref.Producer)
	ref.RunID = strings.TrimSpace(ref.RunID)
	ref.StorageRef = strings.TrimSpace(ref.StorageRef)
}

func validArtifactRef(ref ArtifactRef) bool {
	if !ids.ValidOpaqueID(ref.ID, 64) ||
		!ids.ValidOpaqueID(ref.Owner, 191) ||
		ref.Kind != ArtifactKindCommandLog ||
		!ids.ValidSHA256Hex(ref.SHA256) {
		return false
	}
	// 零字节工件一律拒收：它要么是采集失败留下的空壳，要么是把"没输出"伪装成"有输出"。
	if ref.SizeBytes == 0 || ref.SizeBytes > maxArtifactSizeBytes {
		return false
	}
	if !ids.ValidOpaqueID(ref.MIME, maxArtifactMIMERunes) ||
		!ids.ValidOpaqueID(ref.Producer, 191) ||
		!validActionText(ref.StorageRef, maxArtifactStorageRefRunes, true) {
		return false
	}
	if ref.ProjectID != "" && !ids.ValidOpaqueID(ref.ProjectID, 64) {
		return false
	}
	if ref.WorkOrderID != "" && !ids.ValidOpaqueID(ref.WorkOrderID, 64) {
		return false
	}
	if ref.RunID != "" && !ids.ValidOpaqueID(ref.RunID, 191) {
		return false
	}
	return !ref.CreatedAt.IsZero()
}

// ArtifactRepo 是工件引用的持久化边界。
type ArtifactRepo interface {
	// PutArtifactRef 登记一份工件。同一 (owner, workOrder, attempt, sha256) 只留一条：
	// 同一份东西交两次不该变成两份。
	PutArtifactRef(ctx context.Context, ref ArtifactRef) (ArtifactRef, bool, error)
	GetArtifactRef(ctx context.Context, owner, id string) (ArtifactRef, bool, error)
	ListArtifactRefs(ctx context.Context, owner, workOrderID string, attempt uint32) ([]ArtifactRef, error)
	ListArtifactRefsBatch(
		ctx context.Context, owner string, keys []ArtifactBatchKey,
	) (map[string][]ArtifactRef, error)
}
