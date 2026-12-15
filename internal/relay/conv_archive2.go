package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

const (
	convArchiveSchema     = "kite.conv-archive"
	convArchiveVersion    = 2
	convArchiveChunkItems = 200
	convArchiveChunkBytes = 512 << 10
	convArchivePartBytes  = 8 << 20
	convArchiveCacheBytes = 16 << 20
)

type convArchivePart struct {
	Part                int
	From, To            int64
	ObjectKey, IndexKey string
}

type convArchiveChunk struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
	Off  int64 `json:"off"`
	Len  int64 `json:"len"`
	N    int   `json:"n"`
}

type convArchiveIndex struct {
	Schema    string                `json:"schema"`
	Version   int                   `json:"version"`
	SessionID string                `json:"sessionId"`
	Part      int                   `json:"part"`
	Chunks    []convArchiveChunk    `json:"chunks"`
	Nav       []wire.ConvIndexEntry `json:"nav"`
	Meta      convStoreMeta         `json:"meta"`
}

type convArchiveCachedIndex struct {
	index convArchiveIndex
	size  int
	used  uint64
}

type convArchiveIndexCache struct {
	mu      sync.Mutex
	entries map[string]convArchiveCachedIndex
	bytes   int
	clock   uint64
}

func (c *convArchiveIndexCache) get(key string) (convArchiveIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	if ok {
		c.clock++
		item.used = c.clock
		c.entries[key] = item
	}
	return item.index, ok
}

func (c *convArchiveIndexCache) put(key string, idx convArchiveIndex, size int) {
	if size > convArchiveCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]convArchiveCachedIndex)
	}
	for c.bytes+size > convArchiveCacheBytes {
		var oldest string
		at := uint64(math.MaxUint64)
		for k, item := range c.entries {
			if item.used < at {
				oldest, at = k, item.used
			}
		}
		c.bytes -= c.entries[oldest].size
		delete(c.entries, oldest)
	}
	c.clock++
	c.entries[key] = convArchiveCachedIndex{index: idx, size: size, used: c.clock}
	c.bytes += size
}

func (a *App) loadConvArchiveIndex(ctx context.Context, part convArchivePart, id string) (convArchiveIndex, error) {
	if cached, ok := a.convArchiveIndexes.get(part.IndexKey); ok {
		return cached, nil
	}
	raw, err := a.archiveStore.Get(ctx, part.IndexKey)
	if err != nil {
		return convArchiveIndex{}, err
	}
	var idx convArchiveIndex
	if err := json.Unmarshal(raw, &idx); err != nil {
		return idx, err
	}
	if idx.Schema != convArchiveSchema || idx.Version != convArchiveVersion || idx.SessionID != id || idx.Part != part.Part {
		return idx, errors.New("invalid conversation archive index")
	}
	a.convArchiveIndexes.put(part.IndexKey, idx, len(raw))
	return idx, nil
}

func (a *App) convArchiveParts(ctx context.Context, s convStoredStream, after, before int64, newest bool) ([]convArchivePart, error) {
	db := a.sqlDB()
	if db == nil {
		return nil, errors.New("conversation archive catalog unavailable")
	}
	through := s.PrunedThrough
	if before > 0 {
		through = min(through, before-1)
	}
	order := "ASC"
	if newest {
		order = "DESC"
	}
	rows, err := db.QueryContext(ctx, `SELECT part_no,from_seq,to_seq,object_key,index_key FROM conv_archive_parts
		WHERE session_id=? AND to_seq>? AND from_seq<=? ORDER BY part_no `+order, s.ID, after, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []convArchivePart
	for rows.Next() {
		var part convArchivePart
		if err := rows.Scan(&part.Part, &part.From, &part.To, &part.ObjectKey, &part.IndexKey); err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, rows.Err()
}

func (a *App) loadConvArchiveChunk(ctx context.Context, part convArchivePart, chunk convArchiveChunk) ([]wire.ConvItem, error) {
	store, ok := a.archiveStore.(archiveStreamStore)
	if !ok {
		return nil, errors.New("conversation archive does not support range reads")
	}
	if chunk.Off < 0 || chunk.Len <= 0 || chunk.Len > convArchivePartBytes || chunk.Off > convArchivePartBytes-chunk.Len {
		return nil, errors.New("invalid conversation archive range")
	}
	stream, err := store.Open(ctx, part.ObjectKey, archiveByteRange{First: chunk.Off, Last: chunk.Off + chunk.Len - 1})
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	gr, err := gzip.NewReader(stream)
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, 8<<20))
	if err != nil {
		return nil, err
	}
	var items []wire.ConvItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	if len(items) != chunk.N {
		return nil, errors.New("conversation archive item count differs from index")
	}
	return items, nil
}

func (a *App) archivedConversationItems(ctx context.Context, s convStoredStream, after, before int64, limit int, newest bool, kind string) ([]wire.ConvItem, error) {
	parts, err := a.convArchiveParts(ctx, s, after, before, newest)
	if err != nil {
		return nil, err
	}
	var out []wire.ConvItem
	for _, part := range parts {
		idx, err := a.loadConvArchiveIndex(ctx, part, s.ID)
		if err != nil {
			return nil, err
		}
		chunks := idx.Chunks
		if newest {
			chunks = slices.Clone(chunks)
			slices.Reverse(chunks)
		}
		for _, chunk := range chunks {
			if chunk.To <= after || (before > 0 && chunk.From >= before) || chunk.From > s.PrunedThrough {
				continue
			}
			hides, err := a.convStore.hides(ctx, s.ID, chunk.From, chunk.To)
			if err != nil {
				return nil, err
			}
			items, err := a.loadConvArchiveChunk(ctx, part, chunk)
			if err != nil {
				return nil, err
			}
			if newest {
				slices.Reverse(items)
			}
			for _, it := range items {
				if it.Seq <= after || it.Seq > s.PrunedThrough || (before > 0 && it.Seq >= before) ||
					(kind != "" && it.Kind != kind) || convSeqHidden(hides, it.Seq) {
					continue
				}
				out = append(out, it)
				if len(out) == limit {
					return out, nil
				}
			}
		}
	}
	return out, nil
}

func (a *App) archivedConversationNav(ctx context.Context, s convStoredStream, since int64) ([]wire.ConvIndexEntry, error) {
	parts, err := a.convArchiveParts(ctx, s, since, 0, false)
	if err != nil {
		return nil, err
	}
	var out []wire.ConvIndexEntry
	for _, part := range parts {
		idx, err := a.loadConvArchiveIndex(ctx, part, s.ID)
		if err != nil {
			return nil, err
		}
		hides, err := a.convStore.hides(ctx, s.ID, part.From, part.To)
		if err != nil {
			return nil, err
		}
		for _, entry := range idx.Nav {
			if entry.Seq > since && entry.Seq <= s.PrunedThrough && !convSeqHidden(hides, entry.Seq) {
				out = append(out, entry)
				if len(out) > convproj.NavIndexMaxEntries {
					return out, nil
				}
			}
		}
	}
	return out, nil
}

func convArchiveKeys(s convStoredStream, part int) (string, string) {
	extension := fmt.Sprintf("conv2.%d", part)
	user := archiveUserID(s.Owner)
	return archiveKey(user, s.Machine, s.ID, extension+".gz"), archiveKey(user, s.Machine, s.ID, extension+".idx.json")
}

// RecordObjectKeys enumerates the retained objects behind a conversation archive.
func (a *App) RecordObjectKeys(ctx context.Context, row SessionArchive) ([]string, error) {
	if db := a.sqlDB(); db != nil {
		return recordObjectKeys(ctx, db, row)
	}
	return legacyRecordObjectKeys(row), nil
}

func legacyRecordObjectKeys(row SessionArchive) []string {
	var keys []string
	for _, key := range []string{row.KeyJSONL, row.KeyMD, row.KeyMeta, recordKeyOf(row)} {
		if key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func recordObjectKeys(ctx context.Context, q queryer, row SessionArchive) ([]string, error) {
	keys := legacyRecordObjectKeys(row)
	var stream convStoredStream
	err := q.QueryRowContext(ctx, `SELECT session_id,owner,machine_id FROM conv_streams
		WHERE session_id=? AND owner=?`, row.SessionID, row.AccountID).Scan(&stream.ID, &stream.Owner, &stream.Machine)
	if errors.Is(err, sql.ErrNoRows) {
		return keys, nil
	}
	if err != nil {
		return nil, err
	}
	parts, err := q.QueryContext(ctx, `SELECT object_key,index_key FROM conv_archive_parts WHERE session_id=? ORDER BY part_no`, stream.ID)
	if err != nil {
		return nil, err
	}
	for parts.Next() {
		var object, index string
		if err := parts.Scan(&object, &index); err != nil {
			parts.Close()
			return nil, err
		}
		keys = append(keys, object, index)
	}
	err = parts.Err()
	parts.Close()
	if err != nil {
		return nil, err
	}
	blobs, err := q.QueryContext(ctx, `SELECT blob_id FROM conv_blobs WHERE session_id=? ORDER BY blob_id`, stream.ID)
	if err != nil {
		return nil, err
	}
	defer blobs.Close()
	for blobs.Next() {
		var id string
		if err := blobs.Scan(&id); err != nil {
			return nil, err
		}
		keys = append(keys, convBlobKey(stream, id))
	}
	return keys, blobs.Err()
}

// appendConvArchiveChunk writes one gzip member and returns its exact range.
func appendConvArchiveChunk(part *bytes.Buffer, items []wire.ConvItem) (convArchiveChunk, bool, error) {
	raw, err := json.Marshal(items)
	if err != nil {
		return convArchiveChunk{}, false, err
	}
	var member bytes.Buffer
	zw := gzip.NewWriter(&member)
	if _, err := zw.Write(raw); err != nil {
		return convArchiveChunk{}, false, err
	}
	if err := zw.Close(); err != nil {
		return convArchiveChunk{}, false, err
	}
	if part.Len()+member.Len() > convArchivePartBytes {
		return convArchiveChunk{}, false, nil
	}
	chunk := convArchiveChunk{From: items[0].Seq, To: items[len(items)-1].Seq,
		Off: int64(part.Len()), Len: int64(member.Len()), N: len(items)}
	_, _ = part.Write(member.Bytes())
	return chunk, true, nil
}
