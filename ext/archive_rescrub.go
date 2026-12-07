package ext

import (
	"context"
	"time"
)

// ArchiveRescrubAccess exposes the rescrub capabilities supported by the archive repository.
// Each field is nil when that capability is unavailable.
type ArchiveRescrubAccess struct {
	Lister ArchiveRescrubLister
	Record ArchiveRecordClearer
	Title  ArchiveTitleSetter
	State  ArchiveRescrubStateStore
}

type ArchiveRescrubLister interface {
	// ListForRescrub takes an RFC3339Nano cursor. An empty cursor starts at the beginning.
	ListForRescrub(ctx context.Context, vendor, after string, limit int) ([]SessionArchive, error)
}

type ArchiveRecordClearer interface {
	ClearArchiveRecord(ctx context.Context, row SessionArchive) error
}

type ArchiveTitleSetter interface {
	SetTitle(ctx context.Context, id, title string) error
}

type ArchiveRescrubStateStore interface {
	BeginRescrub(ctx context.Context, vendor string, now, staleBefore time.Time, restart bool) (ArchiveRescrubState, bool, error)
	AdvanceRescrub(ctx context.Context, vendor string, cursor time.Time, batch ArchiveRescrubReport, now time.Time) error
	FinishRescrub(ctx context.Context, vendor string, now time.Time, done bool) error
	GetRescrubState(ctx context.Context, vendor string) (ArchiveRescrubState, error)
}

// ArchiveRescrubState is the persisted progress for one vendor.
type ArchiveRescrubState struct {
	Vendor       string     `json:"vendor"`
	CursorAt     *time.Time `json:"cursorAt,omitempty"`
	Scanned      int64      `json:"scanned"`
	Changed      int64      `json:"changed"`
	Written      int64      `json:"written"`
	LinesRemoved int64      `json:"linesRemoved"`
	TitlesFixed  int64      `json:"titlesFixed"`
	Failed       int64      `json:"failed"`
	StartedAt    *time.Time `json:"startedAt,omitempty"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
	// Running is calculated from the heartbeat.
	Running bool `json:"running"`
}
