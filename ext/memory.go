package ext

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"
)

// Memory exposes relay memory operations to plugins.
type Memory interface {
	Memories() MemoryRepo
	// BindMemoryWriteTx binds the relay memory repository to tx. It does not manage the transaction.
	BindMemoryWriteTx(tx *sql.Tx) (MemoryWriteTx, error)
	MemoryConflictAt(current uint64) error
	MemoryFieldInvalid(field, reason string) *MemoryError
	MemoryNotAllowed(field string, allowed ...string) *MemoryError
	MemoryTooMany(field string, limit, length int) *MemoryError
	MemoryDirectoryIndex(entries []MemoryEntry, dirs []MemoryDirectory, projects ...MemoryFactProject) []map[string]any
	FilterMemoryDirectoryIndex(index []map[string]any, args MemorySearchArgs) []map[string]any
	MemoryLayerOfOwner(owner string) MemoryLayer
	NormalizeMemoryEntry(entry MemoryEntry) (MemoryEntry, error)
	NormalizeMemorySort(sort string) string
	RespondMemoryEntryError(c *gin.Context, err error)
	SearchPersonalMemory(ctx context.Context, owner string, args MemorySearchArgs) (any, error)
	SortMemoriesBy(list []MemoryEntry, order string)
	TeamMemoryOwner(layer MemoryLayer, teamID string) string
	TouchMemoriesRead(owner string, entries []MemoryEntry)
	ValidMemoryCategory(c MemoryCategory) bool
	GetMemoryExport(c *gin.Context)
	HandleMemoryToolRequest(ctx context.Context, owner, sessionID, method string, arguments json.RawMessage) (any, error)
}

// MemoryWriteTx provides the operations used by team memory changes in one transaction.
type MemoryWriteTx interface {
	Get(ctx context.Context, owner, id string) (MemoryEntry, bool, error)
	Put(ctx context.Context, entry MemoryEntry) (MemoryEntry, error)
	UpdateLibrary(ctx context.Context, owner, id string, library MemoryLibrary, expectedVersion uint64, edited MemoryEntry) (MemoryEntry, error)
	Delete(ctx context.Context, owner, id string) error
	PutDirectory(ctx context.Context, owner string, directory MemoryDirectory, expectedRevision uint64) (MemoryDirectory, error)
	DeleteDirectory(ctx context.Context, owner, folder string, expectedRevision uint64) error
}

// TeamMemoryRevisionWrite carries the provenance recorded with a new revision.
type TeamMemoryRevisionWrite struct {
	Via        string
	ProposalID string
	Operation  string
}

// MemoryLayerOfOwner decodes the namespace of an existing memory owner.
func MemoryLayerOfOwner(owner string) MemoryLayer {
	if owner == TeamMemoryOwnerPrefix+"*" {
		return MemoryLayerOrg
	}
	if strings.HasPrefix(owner, TeamMemoryOwnerPrefix) {
		return MemoryLayerTeam
	}
	return MemoryLayerPersonal
}

type MemoryRepo interface {
	ListDirectories(ctx context.Context, owner string) ([]MemoryDirectory, error)
	Get(ctx context.Context, owner, id string) (MemoryEntry, bool, error)
	List(ctx context.Context, owner string, category MemoryCategory, includeDisabled bool) ([]MemoryEntry, error)
	Query(ctx context.Context, owner string, options MemoryQueryOptions) ([]MemoryEntry, error)
}

type MemoryFactProject struct {
	ID          string                `json:"id"`
	DisplayName string                `json:"displayName"`
	Aliases     []string              `json:"aliases,omitempty"`
	Remote      string                `json:"remote,omitempty"`
	Workspaces  []MemoryFactWorkspace `json:"workspaces"`
}

type MemoryFactWorkspace struct {
	MachineID   string `json:"machineId"`
	MachineName string `json:"machineName,omitempty"`
	Path        string `json:"path"`
	LastUsedAt  string `json:"lastUsedAt,omitempty"`
	// Stale 说明这一条现在不成立（机器不在线）。
	// 🔴 灰掉并注明，**不自动删**——用户可能只是暂时拔了那台机器。
	// 判定在打开这一页时现查一次，不写回库。
	Stale bool `json:"stale"`
	// StaleReason 是稳定码（machine_offline），文案由前端查表。
	StaleReason string `json:"staleReason,omitempty"`
}
