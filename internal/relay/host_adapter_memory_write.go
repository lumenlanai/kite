package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
)

func (h hostMemoryWriteTx) Get(ctx context.Context, owner, id string) (ext.MemoryEntry, bool, error) {
	entry, found, err := h.repo.Get(ctx, owner, id)
	return entry, found, memoryBoundaryError(err)
}
