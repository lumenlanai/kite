package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

type hostMemory struct{ a *App }

func (h hostMemory) Memories() ext.MemoryRepo { return h.a.memories }

func (h hostMemory) BindMemoryWriteTx(tx *sql.Tx) (ext.MemoryWriteTx, error) {
	repo, ok := h.a.memories.(*mysqlMemoryRepo)
	if !ok {
		return nil, errors.New("team memory database unavailable")
	}
	return hostMemoryWriteTx{repo: &mysqlMemoryRepo{pg: repo.pg, tx: tx}}, nil
}

type hostMemoryWriteTx struct {
	repo *mysqlMemoryRepo
}

func (h hostMemoryWriteTx) Put(ctx context.Context, entry ext.MemoryEntry) (ext.MemoryEntry, error) {
	return publicMemoryResult(h.repo.Put(ctx, entry))
}

func (h hostMemoryWriteTx) UpdateLibrary(ctx context.Context, owner, id string, library ext.MemoryLibrary, expectedVersion uint64, edited ext.MemoryEntry) (ext.MemoryEntry, error) {
	return publicMemoryResult(h.repo.UpdateLibrary(ctx, owner, id, library, expectedVersion, edited))
}

func (h hostMemoryWriteTx) Delete(ctx context.Context, owner, id string) error {
	return memoryBoundaryError(h.repo.Delete(ctx, owner, id))
}

func (h hostMemoryWriteTx) PutDirectory(ctx context.Context, owner string, directory ext.MemoryDirectory, expectedRevision uint64) (ext.MemoryDirectory, error) {
	return publicMemoryResult(h.repo.PutDirectory(ctx, owner, directory, expectedRevision))
}

func (h hostMemoryWriteTx) DeleteDirectory(ctx context.Context, owner, folder string, expectedRevision uint64) error {
	return memoryBoundaryError(deleteMemoryDirectoryTx(ctx, h.repo.tx, owner, folder, expectedRevision))
}

func (hostMemory) MemoryConflictAt(current uint64) error {
	return publicMemoryError(memoryConflictAt(current))
}

func (hostMemory) MemoryFieldInvalid(field, reason string) *ext.MemoryError {
	return publicMemoryError(memoryFieldInvalid(field, reason))
}

func (hostMemory) MemoryNotAllowed(field string, allowed ...string) *ext.MemoryError {
	return publicMemoryError(memoryNotAllowed(field, allowed...))
}

func (hostMemory) MemoryTooMany(field string, limit, length int) *ext.MemoryError {
	return publicMemoryError(memoryTooMany(field, limit, length))
}

func publicMemoryError(err *memoryError) *ext.MemoryError {
	return &ext.MemoryError{
		Code: err.code, Field: err.field, Reason: err.reason, Limit: err.limit,
		Length: err.length, Allowed: err.allowed, CurrentVersion: err.current, Cause: err,
	}
}

func memoryBoundaryError(err error) error {
	var detail *memoryError
	if !errors.As(err, &detail) {
		return err
	}
	result := publicMemoryError(detail)
	result.Cause = err
	return result
}

func publicMemoryResult[T any](result T, err error) (T, error) {
	return result, memoryBoundaryError(err)
}

func (h hostMemory) GetMemoryExport(c *gin.Context) {
	h.a.getMemoryExport(c)
}

func (h hostMemory) HandleMemoryToolRequest(ctx context.Context, owner, sessionID, method string, arguments json.RawMessage) (any, error) {
	return publicMemoryResult(h.a.handleMemoryToolRequest(ctx, owner, sessionID, method, arguments))
}

func (h hostMemory) FilterMemoryDirectoryIndex(index []map[string]any, args ext.MemorySearchArgs) []map[string]any {
	return filterMemoryDirectoryIndex(index, args)
}

func (h hostMemory) MemoryLayerOfOwner(owner string) ext.MemoryLayer {
	return memoryLayerOfOwner(owner)
}

func (h hostMemory) NormalizeMemoryEntry(entry ext.MemoryEntry) (ext.MemoryEntry, error) {
	return publicMemoryResult(normalizeMemoryEntry(entry))
}

func (h hostMemory) NormalizeMemorySort(sort string) string {
	return normalizeMemorySort(sort)
}

func (h hostMemory) RespondMemoryEntryError(c *gin.Context, err error) {
	respondMemoryEntryError(c, err)
}

func (h hostMemory) SearchPersonalMemory(ctx context.Context, owner string, args ext.MemorySearchArgs) (any, error) {
	return publicMemoryResult(h.a.searchPersonalMemory(ctx, owner, args))
}

func (h hostMemory) SortMemoriesBy(list []ext.MemoryEntry, order string) {
	sortMemoriesBy(list, order)
}

func (h hostMemory) TeamMemoryOwner(layer ext.MemoryLayer, teamID string) string {
	return teamMemoryOwner(layer, teamID)
}

func (h hostMemory) TouchMemoriesRead(owner string, entries []ext.MemoryEntry) {
	h.a.touchMemoriesRead(owner, entries)
}

func (h hostMemory) ValidMemoryCategory(c ext.MemoryCategory) bool {
	return validMemoryCategory(c)
}

func (h hostMemory) MemoryDirectoryIndex(entries []ext.MemoryEntry, dirs []ext.MemoryDirectory, projects ...ext.MemoryFactProject) []map[string]any {
	return memoryDirectoryIndex(entries, dirs, projects...)
}
