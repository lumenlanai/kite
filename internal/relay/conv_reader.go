package relay

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) visibleConvStream(ctx context.Context, actor, id string) (convStoredStream, error) {
	s, err := a.convStore.stream(ctx, id)
	if err != nil || !s.readable() {
		return s, err
	}
	if session, ok := a.sessions.Get(id); ok && session.EndedAt == nil && (session.Running || session.SuspendedAt != nil) {
		if session.MachineID != s.Machine || !a.ownsMachine(actor, s.Machine) || !a.sessionAccessibleTo(actor, id) {
			return convStoredStream{}, errors.New(wire.ConvSnapshotDeniedSessionGone)
		}
		return s, nil
	}
	if repo, ok := a.archiveRepo.(archiveRecordStore); ok {
		archive, found, err := repo.LatestArchiveBySession(ctx, id)
		if err != nil {
			return convStoredStream{}, err
		}
		if found {
			if _, err := a.archiveVisibleTo(ctx, actor, archive.ID); err != nil {
				return convStoredStream{}, errors.New(wire.ConvSnapshotDeniedSessionGone)
			}
			return s, nil
		}
	}
	if actor != s.Owner {
		return convStoredStream{}, errors.New(wire.ConvSnapshotDeniedSessionGone)
	}
	return s, nil
}

func (a *App) readConversation(ctx context.Context, caller convCaller, req wire.ConvSnapshotRequest) (snapshot wire.ConvSnapshot, stored bool, denialCode string) {
	start := time.Now()
	path, reason := "stored", ""
	defer func() {
		a.convStats.read(path, reason, time.Since(start))
		if denialCode != "" {
			a.convStats.denied("stored", denialCode)
		}
	}()
	if req.Tail {
		path, reason = "daemon", "tail"
		return wire.ConvSnapshot{}, false, ""
	}
	if a.convStore == nil {
		path, reason = "daemon", "no_stream"
		return wire.ConvSnapshot{}, false, ""
	}
	s, err := a.visibleConvStream(ctx, caller.actor, req.SessionID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !s.readable()) {
		path, reason = "daemon", s.State
		if reason == "" {
			reason = "no_stream"
		}
		return wire.ConvSnapshot{}, false, ""
	}
	if err != nil {
		code := wire.ConvSnapshotDeniedBusy
		if err.Error() == wire.ConvSnapshotDeniedSessionGone {
			code = err.Error()
		}
		return wire.ConvSnapshot{}, true, code
	}
	release, denial, expired := a.convRequests.admitStoredRead(caller, req.SessionID)
	a.denyExpiredConvFlights(expired)
	if denial != "" {
		return wire.ConvSnapshot{}, true, denial
	}
	defer release()
	snap := wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID, Epoch: "st", Items: []wire.ConvItem{},
		LastSeq: s.MaxSeq, Stored: true, StoredThrough: s.Through, Support: wire.ConvSupport{Supported: true, Vendor: s.Vendor, Version: s.Meta.AgentVersion}}
	if s.Support != nil {
		snap.Support = *s.Support
	}
	snap.Support.Features = slices.Clone(snap.Support.Features)
	for _, feature := range []string{wire.ConvFeatureNavV1, wire.ConvFeatureStoredV1} {
		if !slices.Contains(snap.Support.Features, feature) {
			snap.Support.Features = append(snap.Support.Features, feature)
		}
	}
	if s.EndedAt.Valid {
		version := wire.ConvRecordVersion
		if s.State == convArchived {
			version = 2
		}
		snap.Record = &wire.ConvRecordMeta{Version: version, Source: wire.ConvRecordSourceNative, Complete: s.Meta.Complete,
			StartedAt: s.Meta.StartedAt, EndedAt: s.Meta.EndedAt, Outcome: s.Meta.Outcome, Counts: s.Meta.Counts}
	}
	if req.Index || req.IndexOnly {
		idx, err := a.storedConversationIndex(ctx, s, req.IndexSinceSeq)
		if err != nil {
			return wire.ConvSnapshot{}, true, wire.ConvSnapshotDeniedBusy
		}
		snap.Index = &idx
	}
	if req.IndexOnly {
		return snap, true, ""
	}
	if req.BeforeSeq == 0 {
		turns, err := a.storedConversationItems(ctx, s, 0, 0, 1, true, wire.ConvKindTurn)
		if err != nil {
			return wire.ConvSnapshot{}, true, wire.ConvSnapshotDeniedBusy
		}
		if len(turns) > 0 {
			snap.Turn = &turns[0]
		}
	}
	if req.TurnOnly {
		return snap, true, ""
	}
	limit := req.Limit
	if limit <= 0 {
		limit = convproj.DefaultSnapshotItems
	}
	limit = min(limit, convproj.MaxSnapshotItems)
	var candidates []wire.ConvItem
	switch {
	case req.AroundSeq > 0:
		before := req.AroundSeq
		if before < math.MaxInt64 {
			before++
		}
		left, readErr := a.storedConversationItems(ctx, s, 0, before, limit+1, true, "")
		if readErr != nil {
			err = readErr
			break
		}
		right, readErr := a.storedConversationItems(ctx, s, req.AroundSeq, 0, limit+1, false, "")
		err = readErr
		slices.Reverse(left)
		candidates = append(left, right...)
	case req.AfterSeq > 0 || req.AfterSeqSet && req.BeforeSeq == 0:
		// afterSeq=0 是从头往后取，不是「最新一页」：网页补页的游标可以从 0 起。
		candidates, err = a.storedConversationItems(ctx, s, req.AfterSeq, 0, limit+1, false, "")
	default:
		candidates, err = a.storedConversationItems(ctx, s, 0, req.BeforeSeq, limit+1, true, "")
		slices.Reverse(candidates)
	}
	if err != nil {
		return wire.ConvSnapshot{}, true, wire.ConvSnapshotDeniedBusy
	}
	snap.Items, snap.OlderSeq, snap.More = windowConvItems(candidates, req)
	if snap.Items == nil {
		snap.Items = []wire.ConvItem{}
	}
	return snap, true, ""
}

// windowConvItems 切一窗条目；请求显式写了 afterSeq=0 时按「从头往后取」切，其余同 convproj。
func windowConvItems(items []wire.ConvItem, req wire.ConvSnapshotRequest) ([]wire.ConvItem, int64, bool) {
	if req.AfterSeq == 0 && req.AfterSeqSet && req.BeforeSeq == 0 && req.AroundSeq == 0 {
		return windowFromStart(items, req)
	}
	return convproj.WindowItems(items, req)
}

// windowFromStart 切 afterSeq=0 的正序窗：convproj 的窗口只把 afterSeq>0 当游标，这里把候选整体后移一位、
// 以 afterSeq=1 切，切完移回，与 afterSeq>0 的正序窗同一套条数与字节规则。
func windowFromStart(candidates []wire.ConvItem, req wire.ConvSnapshotRequest) ([]wire.ConvItem, int64, bool) {
	shifted := make([]wire.ConvItem, len(candidates))
	for i, item := range candidates {
		item.Seq++
		shifted[i] = item
	}
	req.AfterSeq = 1
	items, olderSeq, more := convproj.WindowItems(shifted, req)
	for i := range items {
		items[i].Seq--
	}
	if olderSeq > 0 {
		olderSeq--
	}
	return items, olderSeq, more
}

func (a *App) storedConversationItems(ctx context.Context, s convStoredStream, after, before int64, limit int, newest bool, kind string) ([]wire.ConvItem, error) {
	var out []wire.ConvItem
	// Ascending pages start in the pruned range. Descending pages exhaust
	// the database range before opening an archive part.
	if !newest && after < s.PrunedThrough {
		items, err := a.archivedConversationItems(ctx, s, after, before, limit, newest, kind)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	floor := max(after, s.PrunedThrough)
	for len(out) < limit && (before == 0 || before > floor+1) {
		pageSize := limit - len(out) + 16
		page, err := a.convStore.items(ctx, s.ID, floor, before, pageSize, newest, kind)
		if err != nil {
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		lo, hi := page[0].Item.Seq, page[len(page)-1].Item.Seq
		if newest {
			lo, hi = hi, lo
		}
		hides, err := a.convStore.hides(ctx, s.ID, lo, hi)
		if err != nil {
			return nil, err
		}
		for _, row := range page {
			if convSeqHidden(hides, row.Item.Seq) {
				continue
			}
			item, err := decodeConvStoredItem(row.Body)
			if err != nil {
				return nil, err
			}
			out = append(out, item)
			if len(out) == limit {
				break
			}
		}
		if len(page) < pageSize {
			break
		}
		if newest {
			before = lo
		} else {
			floor = hi
		}
	}
	if newest && len(out) < limit && after < s.PrunedThrough {
		items, err := a.archivedConversationItems(ctx, s, after, before, limit-len(out), newest, kind)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

func convSeqHidden(hides []wire.ConvSeqRange, seq int64) bool {
	return slices.ContainsFunc(hides, func(span wire.ConvSeqRange) bool { return span.From <= seq && seq <= span.To })
}

func (a *App) storedConversationIndex(ctx context.Context, s convStoredStream, since int64) (wire.ConvIndex, error) {
	idx := wire.ConvIndex{Entries: []wire.ConvIndexEntry{}, Total: s.NavTotal, Since: since}
	if since < s.PrunedThrough {
		entries, err := a.archivedConversationNav(ctx, s, since)
		if err != nil {
			return idx, err
		}
		idx.Entries = append(idx.Entries, entries...)
	}
	cursor := max(s.PrunedThrough, since)
	for len(idx.Entries) <= convproj.NavIndexMaxEntries {
		page, err := a.convNavRows(ctx, s.ID, cursor, 256)
		if err != nil {
			return idx, err
		}
		if len(page) == 0 {
			break
		}
		hides, err := a.convStore.hides(ctx, s.ID, page[0].Seq, page[len(page)-1].Seq)
		if err != nil {
			return idx, err
		}
		for _, entry := range page {
			if !convSeqHidden(hides, entry.Seq) {
				idx.Entries = append(idx.Entries, entry)
			}
		}
		cursor = page[len(page)-1].Seq
		if len(page) < 256 {
			break
		}
	}
	// The directory shares the snapshot byte budget with the item window.
	// Bound the index using the same budget and estimation as the projection.
	bytes := 0
	for i, entry := range idx.Entries {
		bytes += len(entry.ID) + len(entry.Head) + len(entry.Att) + 128
		if i >= convproj.NavIndexMaxEntries || (i > 0 && bytes > convproj.NavIndexBudgetBytes) {
			idx.Entries = idx.Entries[:i]
			idx.More = true
			break
		}
	}
	return idx, nil
}

func (a *App) convNavRows(ctx context.Context, id string, since int64, limit int) ([]wire.ConvIndexEntry, error) {
	if my, ok := a.convStore.(mysqlConvStore); ok {
		return my.nav(ctx, id, since, limit)
	}
	items, err := a.convStore.items(ctx, id, since, 0, limit, false, wire.ConvKindUser)
	var entries []wire.ConvIndexEntry
	for _, item := range items {
		if item.Nav != nil {
			entries = append(entries, *item.Nav)
		}
	}
	return entries, err
}
