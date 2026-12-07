package relay

import (
	"context"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type hostArchiveIndex struct{ ArchiveRepo }

func (h hostBlobs) ArchiveRepo() ext.ArchiveRepo {
	repo := h.a.archiveRepo
	index := hostArchiveIndex{repo}
	info, hasInfo := repo.(ext.ArchiveSessionInfoReader)
	titles, hasTitles := repo.(ext.ArchiveSessionTitleReader)
	switch {
	case hasInfo && hasTitles:
		return struct {
			hostArchiveIndex
			ext.ArchiveSessionInfoReader
			ext.ArchiveSessionTitleReader
		}{index, info, titles}
	case hasInfo:
		return struct {
			hostArchiveIndex
			ext.ArchiveSessionInfoReader
		}{index, info}
	case hasTitles:
		return struct {
			hostArchiveIndex
			ext.ArchiveSessionTitleReader
		}{index, titles}
	default:
		return index
	}
}

func (h hostArchiveIndex) ListPage(ctx context.Context, spec ext.ArchiveListSpec) ([]ext.SessionArchive, error) {
	return h.ArchiveRepo.ListPage(ctx, ArchiveListSpec(spec))
}

func (h hostArchiveIndex) Count(ctx context.Context, spec ext.ArchiveListSpec) (int, error) {
	return h.ArchiveRepo.Count(ctx, ArchiveListSpec(spec))
}

func (h hostArchiveIndex) GroupCounts(ctx context.Context, spec ext.ArchiveListSpec, edges []time.Time) (ext.ArchiveGroups, error) {
	return h.ArchiveRepo.GroupCounts(ctx, ArchiveListSpec(spec), edges)
}

func (h hostArchiveIndex) RecordStateCounts(ctx context.Context) (map[string]int, error) {
	store, ok := h.ArchiveRepo.(archiveRecordStore)
	if !ok {
		return nil, errors.New(wire.HistoryErrUnavailable)
	}
	return store.RecordStateCounts(ctx)
}

func (h hostArchiveIndex) RecordFailures(ctx context.Context, limit int) (map[string]string, error) {
	store, ok := h.ArchiveRepo.(archiveRecordStore)
	if !ok {
		return nil, errors.New(wire.HistoryErrUnavailable)
	}
	return store.RecordFailures(ctx, limit)
}
