package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

type mysqlConvStore struct{ db *sql.DB }

func init() {
	for _, table := range []string{"conv_streams", "conv_items", "conv_hides", "conv_blobs", "conv_paths", "conv_archive_parts"} {
		retention := agenttext.T(agenttext.ZH, "history.store_retention", nil)
		var refs []dbpolicy.CrossRef
		if table == "conv_items" {
			retention = agenttext.T(agenttext.ZH, "history.store_items_retention", nil)
		}
		if table == "conv_archive_parts" || table == "conv_blobs" {
			retention = agenttext.T(agenttext.ZH, "history.store_objects_retention", nil)
		}
		if table == "conv_streams" || table == "conv_archive_parts" || table == "conv_blobs" {
			refs = append(refs, dbpolicy.CrossRef{File: "storage_files_archive_batch.go", Kind: dbpolicy.CrossRead,
				Note: agenttext.T(agenttext.ZH, "history.store_purge_preview", nil)})
		}
		if table == "conv_streams" {
			refs = append(refs,
				dbpolicy.CrossRef{File: "conv_store_mysql.go", Kind: dbpolicy.CrossRead, Note: agenttext.T(agenttext.ZH, "history.store_thaw_ticket", nil)},
				dbpolicy.CrossRef{File: "storage_files_worker.go", Kind: dbpolicy.CrossPurge, Note: agenttext.T(agenttext.ZH, "history.store_purge_lock", nil)},
				dbpolicy.CrossRef{File: "storage_archive_shared_keys.go", Kind: dbpolicy.CrossPurge, Note: agenttext.T(agenttext.ZH, "history.store_purge_refs", nil)},
				dbpolicy.CrossRef{File: "conv_v1_convert.go", Kind: dbpolicy.CrossMigration, Note: agenttext.T(agenttext.ZH, "history.store_v1_convert", nil)})
		}
		dbpolicy.Register(dbpolicy.Table{Name: table, Class: dbpolicy.Direct, Home: "cl", Reason: dbpolicy.Journal,
			Note: agenttext.T(agenttext.ZH, "history.store_policy", nil), Retention: retention, CrossCut: refs})
	}
}

const convStreamColumns = `session_id,owner,machine_id,vendor,state,gen,through_seq,max_seq,
	cursor_json,support_json,meta_json,nav_total,archived_through,pruned_through,ended_at`

func scanConvStream(row interface{ Scan(...any) error }) (convStoredStream, error) {
	var s convStoredStream
	var cursor, support, meta []byte
	err := row.Scan(&s.ID, &s.Owner, &s.Machine, &s.Vendor, &s.State, &s.Gen, &s.Through, &s.MaxSeq,
		&cursor, &support, &meta, &s.NavTotal, &s.ArchivedThrough, &s.PrunedThrough, &s.EndedAt)
	if err != nil {
		return s, err
	}
	for _, field := range []struct {
		raw  []byte
		dest any
	}{{cursor, &s.Cursor}, {support, &s.Support}, {meta, &s.Meta}} {
		if len(field.raw) > 0 {
			if err := json.Unmarshal(field.raw, field.dest); err != nil {
				return s, err
			}
		}
	}
	return s, nil
}

func (m mysqlConvStore) stream(ctx context.Context, id string) (convStoredStream, error) {
	return scanConvStream(m.db.QueryRowContext(ctx, `SELECT `+convStreamColumns+` FROM conv_streams WHERE session_id=?`, id))
}

func lockConvStream(ctx context.Context, tx *sql.Tx, id string) (convStoredStream, error) {
	return scanConvStream(tx.QueryRowContext(ctx, `SELECT `+convStreamColumns+` FROM conv_streams WHERE session_id=? FOR UPDATE`, id))
}

func saveConvStream(ctx context.Context, tx *sql.Tx, s convStoredStream) error {
	cursor, err := json.Marshal(s.Cursor)
	if err != nil {
		return err
	}
	support, err := json.Marshal(s.Support)
	if err != nil {
		return err
	}
	meta, err := json.Marshal(s.Meta)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE conv_streams SET state=?,gen=?,through_seq=?,max_seq=?,cursor_json=?,
		support_json=?,meta_json=?,nav_total=?,archived_through=?,pruned_through=?,ended_at=?,updated_at=NOW(6)
		WHERE session_id=?`, s.State, s.Gen, s.Through, s.MaxSeq, cursor, support, meta, s.NavTotal,
		s.ArchivedThrough, s.PrunedThrough, s.EndedAt, s.ID)
	return err
}

func (m mysqlConvStore) open(ctx context.Context, initial convStoredStream, req wire.ConvStreamOpen) (wire.ConvStreamState, error) {
	out := wire.ConvStreamState{SessionID: req.SessionID}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	if !req.Existing && initial.ID != "" && req.CommittedAfterSeq == 0 {
		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM conv_streams WHERE session_id=?`, initial.ID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			err = initial.hold(ctx, tx)
			if errors.Is(err, errArchiveCredentialGone) {
				out.Code = "stream_deleted"
				return out, nil
			}
			if err == nil {
				err = createConvStreamTx(ctx, tx, initial)
			}
		}
		if err != nil {
			return out, err
		}
	}
	s, err := lockConvStream(ctx, tx, req.SessionID)
	if req.Existing && errors.Is(err, sql.ErrNoRows) {
		out.Code = "stream_absent"
		return out, nil
	}
	if errors.Is(err, sql.ErrNoRows) || err == nil && (s.Machine != initial.Machine || s.Owner != initial.Owner) {
		return out, errConvSessionUnknown
	}
	if err != nil {
		return out, err
	}
	// The row lock orders this check against detach: a detach that raised its
	// floor first rejects this open, one that comes later waits for this row.
	if !req.Existing && initial.superseded != nil && initial.superseded() {
		return convOpenSuperseded(req), nil
	}
	out = openConvState(&s, req)
	if out.Code != "" {
		return out, nil
	}
	if !req.Existing {
		if _, err := tx.ExecContext(ctx, `UPDATE conv_streams SET conn_gen=GREATEST(conn_gen,?) WHERE session_id=?`, initial.ConnGen, s.ID); err != nil {
			return out, err
		}
	}
	if s.State == convLive || s.State == convBackfilling {
		out.Committed, out.More, err = committedConvItems(ctx, tx, s, req.CommittedAfterSeq)
		if err != nil {
			return out, err
		}
	}
	if !req.Existing && req.CommittedAfterSeq == 0 {
		if err := saveConvStream(ctx, tx, s); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

// createConvStreamTx inserts a first stream, then reads its session: stream
// before session, the order of every other writer of both rows. No lock is
// taken before the insert, so concurrent first opens meet only on the new key.
// A session deleted meanwhile rolls the insert back.
func createConvStreamTx(ctx context.Context, tx *sql.Tx, initial convStoredStream) error {
	meta, err := json.Marshal(initial.Meta)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,meta_json,updated_at)
		VALUES(?,?,?,?,?,?,NOW(6)) ON DUPLICATE KEY UPDATE session_id=conv_streams.session_id`,
		initial.ID, initial.Owner, initial.Machine, initial.Vendor, initial.State, meta)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id=? AND machine_id=? FOR SHARE`, initial.ID, initial.Machine).Scan(new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return errConvSessionUnknown
	}
	return err
}

func committedConvItems(ctx context.Context, tx *sql.Tx, s convStoredStream, after int64) ([]wire.ConvSeqID, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,id_hash,ver FROM conv_items
		WHERE session_id=? AND gen<=? AND seq>?
			AND NOT EXISTS (SELECT 1 FROM conv_hides h WHERE h.session_id=conv_items.session_id
				AND conv_items.seq BETWEEN h.from_seq AND h.to_seq)
		ORDER BY seq LIMIT ?`,
		s.ID, s.Gen, after, convCommittedPage+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var ids []wire.ConvSeqID
	for rows.Next() {
		var id wire.ConvSeqID
		if err := rows.Scan(&id.Seq, &id.IDHash, &id.Ver); err != nil {
			return nil, false, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(ids) > convCommittedPage
	if more {
		ids = ids[:convCommittedPage]
	}
	return ids, more, nil
}

func (m mysqlConvStore) apply(ctx context.Context, machine string, req wire.ConvIngest) (convIngestResult, error) {
	prepared, err := prepareConvIngest(req)
	if err != nil {
		return convIngestResult{}, err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return convIngestResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	s, err := lockConvStream(ctx, tx, req.SessionID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && s.Machine != machine {
		return convIngestResult{}, errConvSessionUnknown
	}
	if err != nil {
		return convIngestResult{}, err
	}
	apply := mysqlConvTx{ctx: ctx, tx: tx, stream: &s}
	out, err := applyConvIngest(&s, apply, req, prepared)
	if err != nil {
		return convIngestResult{}, err
	}
	if err := saveConvStream(ctx, tx, s); err != nil {
		return convIngestResult{}, err
	}
	return out, tx.Commit()
}

type mysqlConvTx struct {
	ctx    context.Context
	tx     *sql.Tx
	stream *convStoredStream
}

func (m mysqlConvTx) itemKey(seq int64) (convItemKey, error) {
	var key convItemKey
	err := m.tx.QueryRowContext(m.ctx, `SELECT seq,ver,gen,id_hash,body_hash FROM conv_items WHERE session_id=? AND seq=?`, m.stream.ID, seq).
		Scan(&key.Seq, &key.Ver, &key.Gen, &key.IDHash, &key.BodyHash)
	return key, err
}

func (m mysqlConvTx) itemSequence(gen int, idHash string) (int64, error) {
	var seq int64
	err := m.tx.QueryRowContext(m.ctx, `SELECT seq FROM conv_items WHERE session_id=? AND gen=? AND id_hash=?`, m.stream.ID, gen, idHash).Scan(&seq)
	return seq, err
}

func (m mysqlConvTx) writeLiveForkHide(src wire.ConvSrc, gen int, through int64) (wire.ConvSeqRange, error) {
	span := wire.ConvSeqRange{To: through}
	err := m.tx.QueryRowContext(m.ctx, `SELECT COALESCE(MIN(seq),0) FROM conv_items
		WHERE session_id=? AND gen=? AND src_file=? AND src_pos>=?`, m.stream.ID, gen, src.File, src.Pos).Scan(&span.From)
	if err != nil || span.From == 0 {
		return span, err
	}
	return span, m.writeHide(span, gen)
}

func (m mysqlConvTx) reanchorItem(seq int64, gen int, src wire.ConvSrc) error {
	_, err := m.tx.ExecContext(m.ctx, `UPDATE conv_items SET gen=?,src_file=?,src_pos=? WHERE session_id=? AND seq=?`,
		gen, src.File, src.Pos, m.stream.ID, seq)
	return err
}

func (m mysqlConvTx) writeItem(it convStoredItem) error {
	var nav []byte
	if it.Nav != nil {
		var err error
		nav, err = json.Marshal(it.Nav)
		if err != nil {
			return err
		}
	}
	_, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_items
		(session_id,seq,gen,id_hash,ver,kind,src_file,src_pos,nav_off,nav_json,body_hash,body)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE src_file=IF(gen<VALUES(gen),VALUES(src_file),src_file),src_pos=IF(gen<VALUES(gen),VALUES(src_pos),src_pos),
			gen=VALUES(gen),ver=VALUES(ver),kind=VALUES(kind),nav_json=VALUES(nav_json),body_hash=VALUES(body_hash),body=VALUES(body)`,
		m.stream.ID, it.Item.Seq, it.Gen, it.IDHash, it.Item.Ver, it.Item.Kind, it.Src.File, it.Src.Pos,
		it.NavOff, nav, it.BodyHash, it.Body)
	if err != nil {
		return err
	}
	for _, path := range it.Paths {
		if path == "" {
			continue
		}
		if _, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_paths(session_id,path_hash) VALUES (?,?)
			ON DUPLICATE KEY UPDATE path_hash=VALUES(path_hash)`, m.stream.ID, sha256Hex([]byte(path))); err != nil {
			return err
		}
	}
	return nil
}

func (m mysqlConvTx) writeHide(span wire.ConvSeqRange, gen int) error {
	_, err := m.tx.ExecContext(m.ctx, `INSERT INTO conv_hides(session_id,from_seq,to_seq,gen,created_at)
		VALUES (?,?,?,?,NOW(6)) ON DUPLICATE KEY UPDATE from_seq=VALUES(from_seq)`,
		m.stream.ID, span.From, span.To, gen)
	return err
}

func (m mysqlConvTx) bumpStatePending() error {
	_, err := m.tx.ExecContext(m.ctx, `UPDATE session_archives SET record_state='pending'
		WHERE session_id=? AND status='archived' AND state='active'
		ORDER BY archived_at DESC,id DESC LIMIT 1`, m.stream.ID)
	return err
}

// countDetached is the number of streams waiting for their daemon to reattach.
func (m mysqlConvStore) countDetached(ctx context.Context) (int64, error) {
	var n int64
	err := m.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM conv_streams WHERE state=?", convDetached).Scan(&n)
	return n, err
}

func (m mysqlConvStore) detach(ctx context.Context, machine string, below int64) error {
	_, err := m.db.ExecContext(ctx, `UPDATE conv_streams SET state='detached',updated_at=NOW(6)
		WHERE machine_id=? AND state IN ('live','backfilling') AND conn_gen<?`, machine, below)
	return err
}

func lockMachineConvStreamsTx(ctx context.Context, tx *sql.Tx, machines []string) ([]string, error) {
	in, args := archiveIDPlaceholders(machines)
	return readIDList(ctx, tx, `SELECT session_id FROM conv_streams WHERE machine_id IN (`+in+`) ORDER BY session_id FOR UPDATE`, args...)
}

func freezeConvStreamTx(ctx context.Context, tx *sql.Tx, id string) error {
	for _, table := range []string{"conv_archive_parts", "conv_blobs"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET state='reaping' WHERE session_id=? AND state='writing'`, id); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE conv_streams SET state='frozen',updated_at=NOW(6) WHERE session_id=? AND state<>'deleted'`, id)
	return err
}

func convArchiveAccountTx(ctx context.Context, tx *sql.Tx, s convStoredStream) (string, error) {
	var startedBy string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(started_by,'') FROM sessions WHERE id=?`, s.ID).Scan(&startedBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return archiveAccountFor(s.Owner, Session{StartedBy: startedBy}), nil
}

func sealStreamForDelete(stream *convStoredStream) {
	if !stream.EndedAt.Valid {
		stream.EndedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	}
	stream.State, stream.Meta.Complete = convSealed, false
	if stream.Meta.EndedAt == 0 {
		stream.Meta.EndedAt = stream.EndedAt.Time.UnixMilli()
	}
}

func keepConvForDeleteTx(ctx context.Context, tx *sql.Tx, stream *convStoredStream, archived, keep bool) (bool, error) {
	unreadable := stream.State == convLive || stream.State == convBackfilling || stream.State == convDetached
	hasArchive := archived
	needsArchive := false
	if !archived && keep {
		// A locking read sees items committed after the transaction's snapshot.
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM conv_items WHERE session_id=? LIMIT 1 FOR SHARE`, stream.ID).Scan(new(int))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		needsArchive = err == nil
	}
	if needsArchive {
		account, err := convArchiveAccountTx(ctx, tx, *stream)
		if err != nil {
			return false, err
		}
		if _, err = ensureRecordOnlyArchiveTx(ctx, tx, *stream, account, wire.ConvRecordStatePending); err != nil {
			if errors.Is(err, errRecordOnlyGone) {
				return false, nil
			}
			return false, err
		}
		hasArchive = true
	}
	if hasArchive && unreadable {
		sealStreamForDelete(stream)
		if err := (mysqlConvTx{ctx: ctx, tx: tx, stream: stream}).bumpStatePending(); err != nil {
			return false, err
		}
		if err := saveConvStream(ctx, tx, *stream); err != nil {
			return false, err
		}
	}
	return hasArchive, nil
}

func convHasArchiveTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var archived bool
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) > 0 FROM session_archives
		WHERE session_id=? AND status='archived' AND state<>'purged' FOR SHARE`, id).Scan(&archived)
	return archived, err
}

func keepMachineConvsTx(ctx context.Context, tx *sql.Tx, lineage []string) error {
	in, args := archiveIDPlaceholders(lineage)
	ids, err := readIDList(ctx, tx, `SELECT session_id FROM conv_streams WHERE machine_id IN (`+in+`)
		AND state IN ('live','backfilling','sealed','detached') ORDER BY session_id FOR UPDATE`, args...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)`, id).Scan(&present); err != nil {
			return err
		}
		if !present {
			continue
		}
		stream, err := lockConvStream(ctx, tx, id)
		if err != nil {
			return err
		}
		archived, err := convHasArchiveTx(ctx, tx, id)
		if err != nil {
			return err
		}
		kept, err := keepConvForDeleteTx(ctx, tx, &stream, archived, true)
		if err != nil {
			return err
		}
		// End an empty stream under its lock, so a batch waiting on it cannot
		// land between this commit and the session cleanup.
		if !kept {
			if err := deleteConvStreamTx(ctx, tx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

const convActivePurgeTicket = `t.mode='purge'
	AND (t.state IN ('confirmed','executing','partially_failed','failed')
		OR (t.state IN ('previewed','awaiting_user') AND t.expires_at > UTC_TIMESTAMP(6)))`

func archivesCoveredByPurgeTicketTx(ctx context.Context, tx *sql.Tx, owner, archiveID string) (bool, error) {
	tickets, err := purgeTicketsNamingArchiveTx(ctx, tx, owner, archiveID)
	return len(tickets) > 0, err
}

func purgeTicketsNamingArchiveTx(ctx context.Context, tx *sql.Tx, owner, archiveID string) ([]string, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "conv_store_mysql.go", dbpolicy.CrossRead)
	return readIDList(ctx, tx, `SELECT t.id FROM storage_cleanup_tickets t WHERE t.owner=? AND `+convActivePurgeTicket+`
		AND JSON_CONTAINS(t.items,JSON_OBJECT('kind','archive','id',?)) ORDER BY t.id`, owner, archiveID)
}

// compat: T-07
func purgeTicketArchivesNamingSessionTx(ctx context.Context, tx *sql.Tx, owner, session string) ([]string, error) {
	ctx = dbpolicy.WithCrossCut(ctx, "conv_store_mysql.go", dbpolicy.CrossRead)
	rows, err := tx.QueryContext(ctx, `SELECT t.items, t.job FROM storage_cleanup_tickets t WHERE t.owner=? AND `+convActivePurgeTicket+`
		AND JSON_CONTAINS(t.items, JSON_OBJECT('kind','archive','path',?))`, owner, session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var ids []string
	for rows.Next() {
		var rawItems, rawResults []byte
		if err := rows.Scan(&rawItems, &rawResults); err != nil {
			return nil, err
		}
		var items []storageFileItem
		if err := json.Unmarshal(rawItems, &items); err != nil {
			return nil, err
		}
		var results []storageCleanupResult
		if len(rawResults) != 0 {
			if err := json.Unmarshal(rawResults, &results); err != nil {
				return nil, err
			}
		}
		byKey := make(map[string]storageCleanupResult, len(results))
		for _, result := range results {
			byKey[storageResultKey(result)] = result
		}
		for _, item := range items {
			if item.Kind != "archive" || item.Path != session || seen[item.ID] {
				continue
			}
			result := byKey[storageItemKey(item)]
			if result.State != "purged" && !result.Exhausted {
				ids = append(ids, item.ID)
				seen[item.ID] = true
			}
		}
	}
	return ids, rows.Err()
}

// convArchiveUploadAllowed holds the session's stream for an archive upload,
// the lock a deletion ticket takes first. The upload is refused when the stream
// is frozen or deleted, or a live purge ticket of either owner names the
// session. It reports whether the stream exists.
func convArchiveUploadAllowed(ctx context.Context, tx *sql.Tx, session string, owners ...string) (bool, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM conv_streams WHERE session_id=? FOR SHARE`, session).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	streamed := err == nil
	if state == convFrozen || state == convDeleted {
		return streamed, errFrozenConvRecord
	}
	in, args := archiveIDPlaceholders(owners)
	var covered bool
	ticketRead := dbpolicy.WithCrossCut(ctx, "conv_store_mysql.go", dbpolicy.CrossRead)
	if err := tx.QueryRowContext(ticketRead, `SELECT EXISTS(SELECT 1 FROM storage_cleanup_tickets t WHERE t.owner IN (`+in+`) AND `+convActivePurgeTicket+`
		AND JSON_CONTAINS(t.items,JSON_OBJECT('kind','archive','path',?)))`, append(args, session)...).Scan(&covered); err != nil {
		return streamed, err
	}
	if covered {
		return streamed, errFrozenConvRecord
	}
	return streamed, nil
}

// archiveStreamMatch tells how a session's stream relates to an archive row.
type archiveStreamMatch int

const (
	streamNone     archiveStreamMatch = iota // no stream for the session
	streamMatch                              // the stream sits on the row's machine lineage
	streamMismatch                           // a stream exists but its lineage does not reach the row's machine
)

// archiveStreamTx finds the stream holding an archive row's conversation. An
// archive belongs to its row's account; the stream may belong to the machine's
// owner (a grantee's session), so it is found by session and checked by
// lineage. Object keys follow the stream's own owner and original machine.
func archiveStreamTx(ctx context.Context, q queryer, sessionID, machineID, lock string) (convStoredStream, archiveStreamMatch, error) {
	var s convStoredStream
	err := q.QueryRowContext(ctx, `SELECT session_id,owner,machine_id,state FROM conv_streams WHERE session_id=?`+lock, sessionID).Scan(&s.ID, &s.Owner, &s.Machine, &s.State)
	if errors.Is(err, sql.ErrNoRows) {
		return s, streamNone, nil
	}
	if err != nil {
		return s, streamNone, err
	}
	same, err := sameMachineLineageTx(ctx, q, s.Machine, machineID)
	if err != nil || !same {
		return s, streamMismatch, err
	}
	return s, streamMatch, nil
}

func sameMachineLineageTx(ctx context.Context, q queryRower, a, b string) (bool, error) {
	left, err := machineTerminalTx(ctx, q, a)
	if err != nil {
		return false, err
	}
	right, err := machineTerminalTx(ctx, q, b)
	return left == right, err
}

// convThawFrozen thaws frozen streams no live purge ticket still holds. It
// walks the frozen streams from a cursor, so blocked ones do not starve the
// rest; a short round starts over from the beginning next time.
func (a *App) convThawFrozen(ctx context.Context, db *sql.DB) (int, error) {
	ids, err := readIDList(ctx, db, `SELECT session_id FROM conv_streams WHERE state='frozen' AND session_id>? ORDER BY session_id LIMIT ?`,
		a.convThawAfter, convReapRound)
	if err != nil {
		return 0, err
	}
	a.convThawAfter = ""
	if len(ids) == convReapRound {
		a.convThawAfter = ids[len(ids)-1]
	}
	thawed := 0
	for _, id := range ids {
		accounts, err := convThawAccounts(ctx, db, id)
		if err != nil {
			return thawed, err
		}
		changed, blocked, err := thawConvStream(ctx, db, id, accounts)
		if err != nil {
			return thawed, err
		}
		if blocked != "" {
			a.log.Debug("conversation stays frozen", zap.String("session", id), zap.String("reason", blocked))
		}
		if changed {
			thawed++
		}
	}
	return thawed, nil
}

// convThawAccounts lists, in order, the accounts whose locks guard a thaw: the
// stream owner and every account with an archive row of the session.
func convThawAccounts(ctx context.Context, q queryer, id string) ([]string, error) {
	accounts, err := readIDList(ctx, q, `SELECT owner FROM conv_streams WHERE session_id=?`, id)
	if err != nil {
		return nil, err
	}
	rows, err := readIDList(ctx, q, `SELECT DISTINCT account_id FROM session_archives WHERE session_id=?`, id)
	accounts = append(accounts, rows...)
	slices.Sort(accounts)
	return slices.Compact(accounts), err
}

// thawConvStream runs at read committed like the fence: it takes the accounts'
// locks in order, then the stream, and every later read sees the latest
// commit. A change in the accounts gives up rather than lock more after the
// stream; the next round retries. A non-empty reason says why it stayed frozen.
func thawConvStream(ctx context.Context, db *sql.DB, id string, accounts []string) (bool, string, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, "", err
	}
	defer func() { _ = tx.Rollback() }()
	// Preview, confirmation and execution all acquire this lock before examining a ticket.
	for _, account := range accounts {
		if err := storageFileLock(ctx, tx, account); err != nil {
			return false, "", err
		}
	}
	stream, err := lockConvStream(ctx, tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil || stream.State != convFrozen {
		return false, "", err
	}
	current, err := convThawAccounts(ctx, tx, id)
	if err != nil {
		return false, "", err
	}
	if !slices.Equal(current, accounts) {
		return false, "thaw_accounts_moved", nil
	}
	blocked, err := thawBlockedTx(ctx, tx, id, accounts)
	if err != nil || blocked != "" {
		return false, blocked, err
	}

	if stream.ArchivedThrough >= stream.MaxSeq && stream.EndedAt.Valid {
		stream.State = convArchived
	} else {
		running, err := convArchiveSessionRunning(ctx, tx, id)
		if err != nil {
			return false, "", err
		}
		if running {
			stream.State = convDetached
		} else {
			// Only a stream still receiving when it was frozen can have lost items.
			stream.State = convSealed
			if !stream.EndedAt.Valid {
				stream.EndedAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
				stream.Meta.Complete = false
			}
			if stream.Meta.EndedAt == 0 {
				stream.Meta.EndedAt = stream.EndedAt.Time.UnixMilli()
			}
			if err := (mysqlConvTx{ctx: ctx, tx: tx, stream: &stream}).bumpStatePending(); err != nil {
				return false, "", err
			}
		}
	}
	if err := saveConvStream(ctx, tx, stream); err != nil {
		return false, "", err
	}
	return true, "", tx.Commit()
}

// thawBlockedTx judges each item: a live purge ticket of one of the accounts
// holds the stream while it names an archive row of the session that still
// exists and is neither purged nor deleted. A ticket can only name its owner's
// rows, so tickets outside the accounts never hold it.
func thawBlockedTx(ctx context.Context, tx *sql.Tx, id string, accounts []string) (string, error) {
	in, args := archiveIDPlaceholders(accounts)
	ticketRead := dbpolicy.WithCrossCut(ctx, "conv_store_mysql.go", dbpolicy.CrossRead)
	rows, err := tx.QueryContext(ticketRead, `SELECT t.id,t.items FROM storage_cleanup_tickets t WHERE t.owner IN (`+in+`) AND `+convActivePurgeTicket+`
		AND JSON_CONTAINS(t.items,JSON_OBJECT('kind','archive','path',?)) ORDER BY t.id`, append(args, id)...)
	if err != nil {
		return "", err
	}
	type named struct{ ticket, archive string }
	var archives []named
	for rows.Next() {
		var ticket string
		var raw []byte
		var items []storageFileItem
		if err = rows.Scan(&ticket, &raw); err == nil {
			err = json.Unmarshal(raw, &items)
		}
		if err != nil {
			break
		}
		for _, item := range items {
			if item.Kind == "archive" && item.Path == id {
				archives = append(archives, named{ticket, item.ID})
			}
		}
	}
	err = errors.Join(err, rows.Err())
	rows.Close()
	if err != nil {
		return "", err
	}
	for _, n := range archives {
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM session_archives WHERE id=? AND state<>'purged' AND status<>'deleted')`, n.archive).Scan(&live); err != nil {
			return "", err
		}
		if live {
			return "thaw_ticket_active:" + n.ticket + ":" + n.archive, nil
		}
	}
	return "", nil
}

// purgeConvStreamTx retires the rows for objects already removed by the ticket.
func purgeConvStreamTx(ctx context.Context, tx *sql.Tx, id string) error {
	for _, table := range []string{"conv_archive_parts", "conv_blobs"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE session_id=? AND state='ready'`, id); err != nil {
			return err
		}
	}
	return deleteConvStreamTx(ctx, tx, id)
}

// The caller owns the stream row. A direct session deletion leaves the object
// keys for the reaper: published objects become due at once, while a write in
// flight keeps its reservation time and only loses the right to publish.
func deleteConvStreamTx(ctx context.Context, tx *sql.Tx, id string) error {
	for _, table := range []string{"conv_items", "conv_hides", "conv_paths"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE session_id=?`, id); err != nil {
			return err
		}
	}
	for _, table := range []string{"conv_archive_parts", "conv_blobs"} {
		for _, query := range []string{
			`UPDATE ` + table + ` SET state='reaping', reserved_at=DATE_SUB(NOW(6),INTERVAL 2 HOUR) WHERE session_id=? AND state='ready'`,
			`UPDATE ` + table + ` SET state='reaping' WHERE session_id=? AND state='writing'`,
		} {
			if _, err := tx.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE conv_streams SET state='deleted', cursor_json=NULL, support_json=NULL,
		meta_json=NULL, updated_at=NOW(6) WHERE session_id=?`, id)
	return err
}

// deleteOwnerConvStreams removes every stored conversation of an account. One
// transaction deletes the item rows and leaves each stream as a deleted
// tombstone, exactly as a session deletion does: published parts and bodies
// become due for the reaper, writes in flight lose the right to publish. No
// object is touched before the commit, so a failed transaction leaves nothing
// pointing at a deleted object. After the commit the due objects are deleted,
// then their rows, then the tombstone; a failure keeps the rows, and a rerun or
// the reaper finishes from them.
func (a *App) deleteOwnerConvStreams(ctx context.Context, db *sql.DB, owner string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err := ownerConvStreamIDs(ctx, tx, owner, " FOR UPDATE")
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := deleteConvStreamTx(ctx, tx, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return a.finishOwnerConvStreams(ctx, db, owner)
}

// finishOwnerConvStreams deletes the due objects of an account's tombstones and
// the rows that named them, and drops a tombstone once nothing refers to it.
func (a *App) finishOwnerConvStreams(ctx context.Context, db *sql.DB, owner string) error {
	ids, err := ownerConvStreamIDs(ctx, db, owner, "")
	if err != nil {
		return err
	}
	for _, id := range ids {
		var stream convStoredStream
		err := db.QueryRowContext(ctx, `SELECT session_id,owner,machine_id FROM conv_streams WHERE session_id=? AND state='deleted'`, id).
			Scan(&stream.ID, &stream.Owner, &stream.Machine)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		due := `state='reaping' AND reserved_at < DATE_SUB(NOW(6),INTERVAL 1 HOUR)`
		parts, err := db.QueryContext(ctx, `SELECT part_no,writer_id,object_key,index_key FROM conv_archive_parts WHERE session_id=? AND `+due, id)
		if err != nil {
			return err
		}
		type dueRow struct {
			part        int
			writer, key string
			index, blob string
		}
		var rows []dueRow
		for parts.Next() {
			var r dueRow
			if err = parts.Scan(&r.part, &r.writer, &r.key, &r.index); err != nil {
				break
			}
			rows = append(rows, r)
		}
		if err == nil {
			err = parts.Err()
		}
		parts.Close()
		if err != nil {
			return err
		}
		blobs, err := db.QueryContext(ctx, `SELECT blob_id,writer_id FROM conv_blobs WHERE session_id=? AND `+due, id)
		if err != nil {
			return err
		}
		for blobs.Next() {
			var r dueRow
			if err = blobs.Scan(&r.blob, &r.writer); err != nil {
				break
			}
			r.key = convBlobKey(stream, r.blob, r.writer)
			rows = append(rows, r)
		}
		if err == nil {
			err = blobs.Err()
		}
		blobs.Close()
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.blob != "" {
				if err := a.deleteConvObjects(ctx, r.key); err != nil {
					return err
				}
				if _, err := db.ExecContext(ctx, `DELETE FROM conv_blobs WHERE session_id=? AND blob_id=? AND writer_id=? AND state='reaping'`, id, r.blob, r.writer); err != nil {
					return err
				}
				continue
			}
			if err := a.deleteConvObjects(ctx, r.key, r.index); err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, `DELETE FROM conv_archive_parts WHERE session_id=? AND part_no=? AND writer_id=? AND state='reaping'`, id, r.part, r.writer); err != nil {
				return err
			}
		}
		// A write still in flight keeps its row, and with it this tombstone, until the reaper takes it.
		if _, err := db.ExecContext(ctx, `DELETE FROM conv_streams WHERE session_id=? AND state='deleted'
			AND NOT EXISTS (SELECT 1 FROM conv_archive_parts p WHERE p.session_id=?)
			AND NOT EXISTS (SELECT 1 FROM conv_blobs b WHERE b.session_id=?)`, id, id, id); err != nil {
			return err
		}
	}
	return nil
}

func ownerConvStreamIDs(ctx context.Context, q queryer, owner, lock string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT session_id FROM conv_streams WHERE owner=? ORDER BY session_id`+lock, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (m mysqlConvStore) items(ctx context.Context, id string, after, before int64, limit int, newestFirst bool, kind string) ([]convStoredItem, error) {
	query := `SELECT seq,gen,id_hash,body_hash,src_file,src_pos,nav_off,nav_json,body FROM conv_items
		WHERE session_id=? AND seq>?`
	args := []any{id, after}
	if before > 0 {
		query += ` AND seq<?`
		args = append(args, before)
	}
	if kind != "" {
		query += ` AND kind=?`
		args = append(args, kind)
	}
	query += ` ORDER BY seq`
	if newestFirst {
		query += ` DESC`
	}
	query += ` LIMIT ?`
	args = append(args, limit)
	rows, err := m.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []convStoredItem
	for rows.Next() {
		var it convStoredItem
		var nav []byte
		if err := rows.Scan(&it.Item.Seq, &it.Gen, &it.IDHash, &it.BodyHash, &it.Src.File, &it.Src.Pos, &it.NavOff, &nav, &it.Body); err != nil {
			return nil, err
		}
		if len(nav) > 0 {
			if err := json.Unmarshal(nav, &it.Nav); err != nil {
				return nil, err
			}
			it.Nav.Off = it.NavOff
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (m mysqlConvStore) hides(ctx context.Context, id string, from, to int64) ([]wire.ConvSeqRange, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT from_seq,to_seq FROM conv_hides
		WHERE session_id=? AND to_seq>=? AND from_seq<=? ORDER BY from_seq,to_seq`, id, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hides []wire.ConvSeqRange
	for rows.Next() {
		var span wire.ConvSeqRange
		if err := rows.Scan(&span.From, &span.To); err != nil {
			return nil, err
		}
		hides = append(hides, span)
	}
	return hides, rows.Err()
}

func (m mysqlConvStore) nav(ctx context.Context, id string, since int64, limit int) ([]wire.ConvIndexEntry, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT nav_off,nav_json FROM conv_items
		WHERE session_id=? AND kind='user' AND seq>? AND nav_json IS NOT NULL ORDER BY seq LIMIT ?`, id, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []wire.ConvIndexEntry
	for rows.Next() {
		var off int64
		var raw []byte
		if err := rows.Scan(&off, &raw); err != nil {
			return nil, err
		}
		var entry wire.ConvIndexEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, err
		}
		entry.Off = off
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
