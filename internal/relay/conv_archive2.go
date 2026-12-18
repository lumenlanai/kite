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
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/relay/schedule"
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
		WHERE session_id=? AND state='ready' AND to_seq>? AND from_seq<=? ORDER BY part_no `+order, s.ID, after, through)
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

func convArchiveKeys(s convStoredStream, part int, writer string) (string, string) {
	extension := fmt.Sprintf("conv2.%d.%s", part, writer)
	user := archiveUserID(s.Owner)
	return archiveKey(user, s.Machine, s.ID, extension+".gz"), archiveKey(user, s.Machine, s.ID, extension+".idx.json")
}

func (a *App) convArchive(ctx context.Context) (schedule.Outcome, error) {
	db := a.sqlDB()
	thawed, err := a.convThawFrozen(ctx, db)
	if err != nil {
		return schedule.Failed, err
	}
	sealed, err := a.convSealOverdue(ctx)
	if err != nil {
		return schedule.Failed, err
	}
	if thawed > 0 {
		sealed = schedule.Worked
	}
	s, err := scanConvStream(db.QueryRowContext(ctx, `SELECT `+convStreamColumns+` FROM conv_streams
		WHERE state='sealed' AND NOT EXISTS (
			SELECT 1 FROM conv_archive_parts p WHERE p.session_id=conv_streams.session_id AND p.state='writing')
		AND (EXISTS (SELECT 1 FROM session_archives a WHERE a.session_id=conv_streams.session_id
			AND a.account_id=conv_streams.owner AND a.status='archived' AND a.state='active')
			OR NOT EXISTS (SELECT 1 FROM session_archives a WHERE a.session_id=conv_streams.session_id
				AND a.account_id=conv_streams.owner))
		ORDER BY ended_at,session_id LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return sealed, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	outcome, err := a.archiveSealedConv(ctx, s)
	if err == nil && outcome == schedule.Idle {
		return sealed, nil
	}
	return outcome, err
}

func (a *App) archiveSealedConv(ctx context.Context, s convStoredStream) (schedule.Outcome, error) {
	db := a.sqlDB()
	body, idx, through, count, err := a.buildConvArchivePart(ctx, s)
	if err != nil {
		return schedule.Failed, err
	}
	writer := uuid.NewString()
	part, ok, err := a.reserveConvArchivePart(ctx, db, s, writer, through, count, len(body))
	if err != nil {
		return schedule.Failed, err
	}
	if !ok {
		return schedule.Idle, nil
	}
	idx.Part = part.Part
	index, err := json.Marshal(idx)
	if err == nil {
		err = a.archiveStore.Put(ctx, part.ObjectKey, body, "application/gzip")
	}
	if err == nil {
		err = a.archiveStore.Put(ctx, part.IndexKey, index, "application/json")
	}
	if err != nil {
		a.abandonConvArchivePart(ctx, db, s.ID, writer, part)
		return schedule.Failed, err
	}
	var searchItems []wire.ConvItem
	if part.To == s.MaxSeq {
		searchItems, err = a.convArchiveSearchItems(ctx, s)
		if err != nil {
			a.abandonConvArchivePart(ctx, db, s.ID, writer, part)
			return schedule.Failed, err
		}
	}
	published, err := a.publishConvArchivePart(ctx, db, s, writer, part, sha256Hex(index), searchItems)
	if errors.Is(err, errRecordOnlyGone) {
		a.abandonConvArchivePart(ctx, db, s.ID, writer, part)
		return schedule.Idle, nil
	}
	if err != nil {
		return schedule.Failed, err
	}
	if !published {
		a.abandonConvArchivePart(ctx, db, s.ID, writer, part)
		return schedule.Idle, nil
	}
	return schedule.Worked, nil
}

func (a *App) convArchiveSearchItems(ctx context.Context, s convStoredStream) ([]wire.ConvItem, error) {
	var items []wire.ConvItem
	var oldest, newest int64
	for _, reverse := range []bool{false, true} {
		written := 0
		for written < recordTextChunkBytes*recordTextMaxChunks {
			var after, before int64
			if reverse {
				after, before = oldest, newest
			} else {
				after = oldest
			}
			page, err := a.storedConversationItems(ctx, s, after, before, 32, reverse, "")
			if err != nil {
				return nil, err
			}
			if len(page) == 0 {
				break
			}
			if reverse {
				newest = page[len(page)-1].Seq
			} else {
				oldest = page[len(page)-1].Seq
			}
			for _, item := range page {
				switch item.Kind {
				case wire.ConvKindText, wire.ConvKindUser, wire.ConvKindWaiting:
					text := convproj.RecordText(wire.ConvRecord{Items: []wire.ConvItem{item}})
					if text != "" {
						items = append(items, item)
						written += len(text)
					}
				}
			}
			if len(page) < 32 {
				break
			}
		}
	}
	slices.SortFunc(items, func(a, b wire.ConvItem) int { return compareConvSeq(a.Seq, b.Seq) })
	return items, nil
}

func (a *App) buildConvArchivePart(ctx context.Context, s convStoredStream) ([]byte, convArchiveIndex, int64, int, error) {
	const pageSize = 500
	idx := convArchiveIndex{Schema: convArchiveSchema, Version: convArchiveVersion, SessionID: s.ID, Meta: s.Meta}
	hides, err := a.convStore.hides(ctx, s.ID, s.ArchivedThrough+1, s.MaxSeq)
	if err != nil {
		return nil, idx, 0, 0, err
	}
	rows, err := a.sqlDB().QueryContext(ctx, `SELECT seq,body,nav_off,nav_json FROM conv_items
		WHERE session_id=? AND seq>? AND seq<=? ORDER BY seq LIMIT ?`, s.ID, s.ArchivedThrough, s.MaxSeq, pageSize)
	if err != nil {
		return nil, idx, 0, 0, err
	}
	defer rows.Close()
	var part bytes.Buffer
	var items []wire.ConvItem
	var nav []wire.ConvIndexEntry
	chunkBytes, count, scanned := 0, 0, 0
	through, last := s.ArchivedThrough, s.ArchivedThrough
	appendChunk := func() (bool, error) {
		if len(items) > 0 {
			chunk, ok, err := appendConvArchiveChunk(&part, items)
			if err != nil || !ok {
				return ok, err
			}
			idx.Chunks = append(idx.Chunks, chunk)
			idx.Nav = append(idx.Nav, nav...)
			count += len(items)
		}
		through = last
		items, nav, chunkBytes = nil, nil, 0
		return true, nil
	}
	for rows.Next() {
		var seq, navOff int64
		var raw, navJSON []byte
		if err := rows.Scan(&seq, &raw, &navOff, &navJSON); err != nil {
			return nil, idx, 0, 0, err
		}
		scanned++
		if convSeqHidden(hides, seq) {
			last = seq
			continue
		}
		item, err := decodeConvStoredItem(raw)
		if err != nil {
			return nil, idx, 0, 0, err
		}
		encoded, err := json.Marshal(item)
		if err != nil {
			return nil, idx, 0, 0, err
		}
		if len(items) > 0 && (len(items) == convArchiveChunkItems || chunkBytes+len(encoded) > convArchiveChunkBytes) {
			ok, err := appendChunk()
			if err != nil || !ok {
				return part.Bytes(), idx, through, count, err
			}
		}
		items = append(items, item)
		chunkBytes += len(encoded)
		last = seq
		if len(navJSON) > 0 {
			var entry wire.ConvIndexEntry
			if err := json.Unmarshal(navJSON, &entry); err != nil {
				return nil, idx, 0, 0, err
			}
			entry.Off = navOff
			nav = append(nav, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, idx, 0, 0, err
	}
	if scanned < pageSize {
		last = s.MaxSeq
	}
	_, err = appendChunk()
	return part.Bytes(), idx, through, count, err
}

func (a *App) reserveConvArchivePart(ctx context.Context, db *sql.DB, s convStoredStream, writer string, through int64, count, size int) (convArchivePart, bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return convArchivePart{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := lockConvStream(ctx, tx, s.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !sameSealedConv(current, s) {
		return convArchivePart{}, false, nil
	}
	if err != nil {
		return convArchivePart{}, false, err
	}
	part := convArchivePart{From: min(through, s.ArchivedThrough+1), To: through}
	if err := tx.QueryRowContext(ctx, `SELECT next_part_no FROM conv_streams WHERE session_id=?`, s.ID).Scan(&part.Part); err != nil {
		return part, false, err
	}
	part.ObjectKey, part.IndexKey = convArchiveKeys(s, part.Part, writer)
	if _, err := tx.ExecContext(ctx, `UPDATE conv_streams SET next_part_no=next_part_no+1 WHERE session_id=?`, s.ID); err != nil {
		return part, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conv_archive_parts
		(session_id,part_no,from_seq,to_seq,object_key,index_key,items,bytes,created_at,state,reserved_at,writer_id)
		VALUES (?,?,?,?,?,?,?,?,NOW(6),'writing',NOW(6),?)`, s.ID, part.Part, part.From, part.To,
		part.ObjectKey, part.IndexKey, count, size, writer); err != nil {
		return part, false, err
	}
	return part, true, tx.Commit()
}

func sameSealedConv(current, captured convStoredStream) bool {
	return current.State == convSealed && current.MaxSeq == captured.MaxSeq && current.Gen == captured.Gen &&
		current.ArchivedThrough == captured.ArchivedThrough && current.EndedAt.Valid == captured.EndedAt.Valid &&
		current.EndedAt.Time.Equal(captured.EndedAt.Time)
}

func (a *App) abandonConvArchivePart(ctx context.Context, db *sql.DB, id, writer string, part convArchivePart) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if a.archiveStore.Delete(ctx, part.ObjectKey) != nil || a.archiveStore.Delete(ctx, part.IndexKey) != nil {
		return
	}
	_, _ = db.ExecContext(ctx, `DELETE FROM conv_archive_parts WHERE session_id=? AND part_no=? AND writer_id=? AND state='writing'`, id, part.Part, writer)
}

func (a *App) publishConvArchivePart(ctx context.Context, db *sql.DB, s convStoredStream, writer string, part convArchivePart, digest string, searchItems []wire.ConvItem) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := lockConvStream(ctx, tx, s.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !sameSealedConv(current, s) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE conv_archive_parts SET state='ready'
		WHERE session_id=? AND part_no=? AND writer_id=? AND state='writing'
			AND reserved_at >= DATE_SUB(NOW(6),INTERVAL 1 HOUR)`, s.ID, part.Part, writer)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	current.ArchivedThrough = part.To
	if part.To == current.MaxSeq {
		current.State = convArchived
		if err := a.publishConvArchiveRecord(ctx, tx, current, digest, searchItems); err != nil {
			return false, err
		}
	}
	if err := saveConvStream(ctx, tx, current); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func ensureRecordOnlyArchiveTx(ctx context.Context, tx *sql.Tx, s convStoredStream, account, recordState string) (SessionArchive, error) {
	row, _, err := scanArchiveRecord(tx.QueryRowContext(ctx, `SELECT `+archiveRecordColumns+` FROM session_archives
		WHERE session_id=? AND status='archived' AND state='active'
		ORDER BY archived_at DESC,id DESC LIMIT 1 FOR UPDATE`, s.ID))
	if !errors.Is(err, sql.ErrNoRows) {
		return row, err
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_archives
		WHERE session_id=? AND (status='deleted' OR state<>'active'))`, s.ID).Scan(&blocked); err != nil {
		return SessionArchive{}, err
	}
	if blocked {
		return SessionArchive{}, errRecordOnlyGone
	}
	archivedAt := s.EndedAt.Time
	if !s.EndedAt.Valid {
		archivedAt = time.Now().UTC()
	}
	endedAt := s.Meta.EndedAt
	if endedAt == 0 {
		endedAt = archivedAt.UnixMilli()
	}
	row = SessionArchive{ID: recordOnlyArchiveID(account, s.Machine, s.ID, endedAt),
		SessionID: s.ID, AccountID: account, MachineID: s.Machine, Title: s.Meta.Title, Vendor: s.Vendor,
		Workspace: s.Meta.Workspace, Status: archiveStatusArchived, StorageStatus: archiveStored, Redacted: true,
		ArchivedAt: archivedAt}
	columns := `id,session_id,account_id,machine_id,machine_name,title,vendor,workspace,key_jsonl,key_md,key_meta,status,archive_status,redacted,raw_size,archived_at`
	values := `?,?,?,?,'',?,?,?,'','','',?,?,TRUE,0,?`
	args := []any{row.ID, row.SessionID, row.AccountID, row.MachineID, row.Title, row.Vendor, row.Workspace, row.Status, row.StorageStatus, row.ArchivedAt}
	if recordState != "" {
		columns += `,record_state,record_source,record_at`
		values += `,?,'native',UTC_TIMESTAMP(6)`
		args = append(args, recordState)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO session_archives (`+columns+`) VALUES (`+values+`)`, args...)
	return row, err
}

func (a *App) publishConvArchiveRecord(ctx context.Context, tx *sql.Tx, s convStoredStream, digest string, searchItems []wire.ConvItem) error {
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return errors.New("conversation archive record index unavailable")
	}
	account, err := convArchiveAccountTx(ctx, tx, s)
	if err != nil {
		return err
	}
	row, err := ensureRecordOnlyArchiveTx(ctx, tx, s, account, "")
	if err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(items),0) FROM conv_archive_parts WHERE session_id=? AND state='ready'`, s.ID).Scan(&count); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, recordTxKey{}, tx)
	if err := rs.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative,
		Version: convArchiveVersion, Items: count, At: time.Now().UTC(), Digest: digest}); err != nil {
		return err
	}
	a.indexRecordText(ctx, row, wire.ConvRecord{Items: searchItems})
	return nil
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
	objects, err := convSessionObjectKeys(ctx, q, stream, false)
	return append(keys, objects...), err
}

func convSessionObjectKeys(ctx context.Context, q queryer, stream convStoredStream, ready bool) ([]string, error) {
	var keys []string
	filter := ""
	if ready {
		filter = " AND state<>'reaping'"
	}
	parts, err := q.QueryContext(ctx, `SELECT object_key,index_key FROM conv_archive_parts WHERE session_id=?`+filter+` ORDER BY part_no`, stream.ID)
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
	blobs, err := q.QueryContext(ctx, `SELECT blob_id,writer_id FROM conv_blobs WHERE session_id=?`+filter+` ORDER BY blob_id`, stream.ID)
	if err != nil {
		return nil, err
	}
	defer blobs.Close()
	for blobs.Next() {
		var id, writer string
		if err := blobs.Scan(&id, &writer); err != nil {
			return nil, err
		}
		keys = append(keys, convBlobKey(stream, id, writer))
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
