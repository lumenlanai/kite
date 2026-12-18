package relay

import (
	"context"
	"sync"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 记录视图：网页照旧发 conv.snapshot.request，带 record=true 时 relay 直接从记录里
// 切窗口回给它（不找 daemon）。翻页、缓存、MCP 读取都只认这一种窗口。

const (
	// 解码后的记录按 digest 进 LRU：总量 64 MB、单份 16 MB 以下才缓存。
	recordCacheMaxBytes   = 64 << 20
	recordCacheEntryLimit = 16 << 20
)

type recordCacheEntry struct {
	rec   *wire.ConvRecord
	bytes int
	used  time.Time
}

type recordCacheState struct {
	mu      sync.Mutex
	entries map[string]*recordCacheEntry
	bytes   int
}

var recordCache = recordCacheState{entries: map[string]*recordCacheEntry{}}

func (c *recordCacheState) get(digest string) (*wire.ConvRecord, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[digest]
	if e == nil {
		return nil, false
	}
	e.used = time.Now()
	return e.rec, true
}

func (c *recordCacheState) put(digest string, rec *wire.ConvRecord, size int) {
	if digest == "" || size > recordCacheEntryLimit {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[digest]; ok {
		return
	}
	c.entries[digest] = &recordCacheEntry{rec: rec, bytes: size, used: time.Now()}
	c.bytes += size
	// 淘汰最久未用的，直到回到 64 MB 以内。
	for c.bytes > recordCacheMaxBytes && len(c.entries) > 1 {
		var oldest string
		var at time.Time
		for k, e := range c.entries {
			if oldest == "" || e.used.Before(at) {
				oldest, at = k, e.used
			}
		}
		c.bytes -= c.entries[oldest].bytes
		delete(c.entries, oldest)
	}
}

// serveRecordSnapshot 应答一次记录视图请求。守门与直播快照同一套（别人的会话一律 session_gone，不泄漏存在性）。
func (a *App) serveRecordSnapshot(ctx context.Context, c convWaiter, cmd wire.ConvSnapshotRequest) {
	if c == nil {
		return
	}
	if snap, stored, code := a.readConversation(ctx, callerOf(c), cmd); stored {
		if code != "" {
			a.denyConversationSnapshot("", c, cmd, code)
		} else if f, err := wire.NewFrame(wire.TypeConvSnapshot, snap); err == nil {
			c.deliver(f)
		}
		return
	}
	started := time.Now()
	defer func() { a.convStats.read("record", "", time.Since(started)) }()
	rec, st, code := a.recordForActor(ctx, c.waiterActor(), cmd.SessionID)
	if code != "" {
		a.denyConversationSnapshot("", c, cmd, code)
		return
	}
	epoch := "rec:" + firstN(st.Digest, 16)
	snap := wire.ConvSnapshot{
		SessionID: cmd.SessionID,
		RequestID: cmd.RequestID,
		Epoch:     epoch,
		Rev:       0,
		LastSeq:   rec.LastSeq,
		Support:   wire.ConvSupport{Supported: true, Vendor: rec.Vendor, Features: []string{wire.ConvFeatureNavV1}},
		Items:     []wire.ConvItem{},
	}
	meta := convproj.RecordMetaOf(*rec)
	snap.Record = &meta
	if cmd.Index || cmd.IndexOnly {
		order := make([]*wire.ConvItem, len(rec.Items))
		for i := range rec.Items {
			order[i] = &rec.Items[i]
		}
		index := convproj.BuildNavIndex(order, cmd.IndexSinceSeq)
		snap.Index = &index
	}
	switch {
	case cmd.TurnOnly || cmd.IndexOnly:
		// 记录里没有「当前轮」，只回元信息。
	case cmd.Epoch == epoch && cmd.SinceRev == 0 && cmd.BeforeSeq == 0 && cmd.AfterSeq == 0 && !cmd.AfterSeqSet && cmd.AroundSeq == 0:
		// 记录不变：纪元相同、客户端手里是整份 → 空增量，省掉整份重发。
		snap.Delta = true
	case cmd.Epoch != "" && cmd.Epoch != epoch:
		snap.Items, snap.OlderSeq, snap.More = windowConvItems(rec.Items, cmd)
	default:
		snap.Items, snap.OlderSeq, snap.More = windowConvItems(rec.Items, cmd)
	}
	if f, err := wire.NewFrame(wire.TypeConvSnapshot, snap); err == nil {
		c.deliver(f)
	}
}

// recordForActor 取 actor 有权读的当前记录。code 非空时是快照的否定码。
func (a *App) recordForActor(ctx context.Context, actor, sessionID string) (*wire.ConvRecord, ArchiveRecordState, string) {
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return nil, ArchiveRecordState{}, wire.ConvSnapshotDeniedRecordMissing
	}
	row, found, err := rs.LatestArchiveBySession(ctx, sessionID)
	if err != nil {
		return nil, ArchiveRecordState{}, wire.ConvSnapshotDeniedBusy
	}
	if !found {
		return nil, ArchiveRecordState{}, a.recordArrivalCode(ctx, rs, actor, sessionID)
	}
	if _, err := a.archiveVisibleTo(ctx, actor, row.ID); err != nil {
		// 越权一律按「不存在」回。
		return nil, ArchiveRecordState{}, wire.ConvSnapshotDeniedSessionGone
	}
	row, st, found, err := rs.CurrentRecordArchive(ctx, row.AccountID, sessionID)
	if err != nil {
		return nil, ArchiveRecordState{}, wire.ConvSnapshotDeniedBusy
	}
	if code := recordDenialFor(st, found); code != "" {
		return nil, st, code
	}
	if st.Version == convArchiveVersion && a.convStore != nil {
		s, err := a.convStore.stream(ctx, sessionID)
		if err != nil {
			return nil, st, wire.ConvSnapshotDeniedRecordFailed
		}
		return &wire.ConvRecord{SessionID: sessionID, Version: st.Version, Source: st.Source,
			MachineID: s.Machine, Vendor: s.Vendor, Workspace: s.Meta.Workspace, Complete: s.Meta.Complete,
			StartedAt: s.Meta.StartedAt, EndedAt: s.Meta.EndedAt, Outcome: s.Meta.Outcome, Counts: s.Meta.Counts,
			LastSeq: s.MaxSeq}, st, ""
	}
	if rec, hit := recordCache.get(st.Digest); hit {
		return rec, st, ""
	}
	rec, err := a.loadSessionRecord(ctx, row)
	if err != nil {
		return nil, st, wire.ConvSnapshotDeniedRecordFailed
	}
	size := recordApproxBytes(&rec)
	recordCache.put(st.Digest, &rec, size)
	return &rec, st, ""
}

// recordApproxBytes 估算解码后的记录占多少内存（条目固定开销 + 文本字段）。
func recordApproxBytes(rec *wire.ConvRecord) int {
	n := 1024
	for i := range rec.Items {
		n += 512 + len(rec.Items[i].Text) + len(rec.Items[i].Prompt) + len(rec.Items[i].Detail) + len(rec.Items[i].Answer)
		if child := rec.Items[i].Subtask; child != nil {
			n += 256 + len(child.Title) + len(child.Role) + len(child.Result) + len(child.Failure)
			for _, step := range child.Recent {
				n += len(step.Kind) + len(step.Label) + 32
			}
		}
	}
	return n
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// recordSnapshotForTool 给 MCP read_conversation / list_conversation_utterances 取一窗已结束对话的记录（同步、不发帧）。
// 窗口参数（beforeSeq / afterSeq / aroundSeq / limit）与导航索引请求都照 req；记录视图总带导航能力位。
func (a *App) recordSnapshotForTool(ctx context.Context, actor string, req wire.ConvSnapshotRequest) (wire.ConvSnapshot, string) {
	if snap, stored, code := a.readConversation(ctx, convCaller{actor: actor, mcp: true}, req); stored {
		if code != "" {
			code = recordToolCode(code)
		}
		return snap, code
	}
	started := time.Now()
	defer func() { a.convStats.read("record", "", time.Since(started)) }()
	rec, st, code := a.recordForActor(ctx, actor, req.SessionID)
	if code != "" {
		return wire.ConvSnapshot{}, recordToolCode(code)
	}
	meta := convproj.RecordMetaOf(*rec)
	snap := wire.ConvSnapshot{
		SessionID: req.SessionID,
		Epoch:     "rec:" + firstN(st.Digest, 16),
		LastSeq:   rec.LastSeq,
		Support:   wire.ConvSupport{Supported: true, Vendor: rec.Vendor, Features: []string{wire.ConvFeatureNavV1}},
		Items:     []wire.ConvItem{},
		Record:    &meta,
	}
	if !req.IndexOnly {
		snap.Items, snap.OlderSeq, snap.More = windowConvItems(rec.Items, req)
	}
	if req.Index || req.IndexOnly {
		order := make([]*wire.ConvItem, len(rec.Items))
		for i := range rec.Items {
			order[i] = &rec.Items[i]
		}
		index := convproj.BuildNavIndex(order, req.IndexSinceSeq)
		snap.Index = &index
	}
	return snap, ""
}

// recordToolCode 把快照否定码翻成 MCP 工具的错误码。
func recordToolCode(code string) string {
	switch code {
	case wire.ConvSnapshotDeniedRecordPending:
		return wire.HistoryErrRecordPending
	case wire.ConvSnapshotDeniedRecordFailed:
		return wire.HistoryErrRecordFailed
	case wire.ConvSnapshotDeniedRecordMissing:
		return wire.HistoryErrRecordMissing
	case wire.ConvSnapshotDeniedSessionGone:
		return wire.HistoryErrNotFound
	}
	return wire.HistoryErrUnavailable
}
