package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
)

func (h hostBlobs) ArchiveRescrub() ext.ArchiveRescrubAccess {
	repo := h.a.archiveRepo
	var access ext.ArchiveRescrubAccess
	if lister, ok := repo.(archiveRescrubLister); ok {
		access.Lister = hostArchiveRescrubLister{lister}
	}
	access.Record, _ = repo.(archiveRecordStore)
	access.Title, _ = repo.(archiveTitleSetter)
	access.State, _ = repo.(ext.ArchiveRescrubStateStore)
	return access
}

type hostArchiveRescrubLister struct{ store archiveRescrubLister }

func (h hostArchiveRescrubLister) ListForRescrub(ctx context.Context, vendor, after string, limit int) ([]ext.SessionArchive, error) {
	var cursor time.Time
	if after != "" {
		var err error
		cursor, err = time.Parse(time.RFC3339Nano, after)
		if err != nil {
			return nil, err
		}
	}
	return h.store.ListForRescrub(ctx, vendor, cursor, limit)
}
