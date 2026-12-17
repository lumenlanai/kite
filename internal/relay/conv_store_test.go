package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

func TestConvIngestIdempotentBySessionSeq(t *testing.T) {
	for _, backend := range []string{"memory", "mysql"} {
		t.Run(backend, func(t *testing.T) {
			ctx := t.Context()
			a, dc := waitProjectionRig(t)
			sid := "stored-" + uuid.NewString()
			seedTUISession(t, a, "m-waits", sid, "claude-code")
			a.convStore = newMemConvStore()
			if backend == "mysql" {
				pg, done := openTestMySQL(t, requireMySQLDSN(t))
				t.Cleanup(done)
				a.convStore = mysqlConvStore{db: pg.db}
				fixture := dbpolicytest.FixtureContext(ctx)
				if _, err := pg.db.ExecContext(fixture, `INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,meta_json,updated_at)
					VALUES (?,?,?,'claude-code','live','{"complete":true}',NOW(6))`, sid, "userA", "m-waits"); err != nil {
					t.Fatal(err)
				}
			}
			open := wire.ConvStreamOpen{SessionID: sid, Vendor: "claude-code"}
			if _, err := a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open); err != nil {
				t.Fatal(err)
			}
			// A payload whose fields do not decode gets a named refusal, never a silent "handled".
			for typ, code := range map[wire.Type]string{wire.TypeConvIngest: convBatchInvalid, wire.TypeConvStreamOpen: convOpenInvalid} {
				bad := wire.Frame{Type: typ, Payload: json.RawMessage(`{"sessionId":"` + sid + `","batch":9,"items":"x","hasHistory":"x"}`)}
				if !a.handleDaemonConnectionFrame("m-waits", dc, bad) {
					t.Fatalf("%s with a bad payload was not handled", typ)
				}
				var reply struct {
					SessionID string `json:"sessionId"`
					Batch     int64  `json:"batch"`
					Code      string `json:"code"`
				}
				for got := false; !got; {
					select {
					case msg := <-dc.send:
						got = (msg.json.Type == wire.TypeConvIngestAck || msg.json.Type == wire.TypeConvStreamState) && msg.json.Decode(&reply) == nil
					default:
						t.Fatalf("%s with a bad payload got no reply", typ)
					}
				}
				if reply.SessionID != sid || reply.Code != code || (typ == wire.TypeConvIngest && reply.Batch != 9) {
					t.Fatalf("%s refusal = %+v, want code %s", typ, reply, code)
				}
			}
			req := wire.ConvIngest{SessionID: sid, Batch: 1, Through: 1, Cursor: wire.ConvCursor{ReadOff: 5},
				Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "first", Seq: 1, Ver: 1, Kind: wire.ConvKindUser, Text: "hello"}, Src: wire.ConvSrc{Pos: 7}, NavW: 20}}}
			for range 2 {
				out, err := a.convStore.apply(ctx, "m-waits", req)
				if err != nil || out.ack.Result != "ok" || len(out.ack.Rejected) != 0 || out.ack.Through != 1 {
					t.Fatalf("ack=%+v err=%v", out, err)
				}
			}
			withoutRange := wire.ConvIngest{SessionID: sid, Batch: 2, Cursor: wire.ConvCursor{Gen: 1},
				Rebuild: &wire.ConvRebuild{NewGen: 1}}
			refused, err := a.convStore.apply(ctx, "m-waits", withoutRange)
			if err != nil || refused.ack.Result != "refused" || refused.ack.Code != convBatchInvalid {
				t.Fatalf("rebuild without Hide: %+v, %v", refused.ack, err)
			}
			req.Items[0].Item.Ver = 2
			req.Items[0].Item.Text = "updated"
			if out, err := a.convStore.apply(ctx, "m-waits", req); err != nil || len(out.ack.Rejected) != 0 {
				t.Fatalf("replacement ack=%+v err=%v", out, err)
			}
			req.Items[0].Item.Text = "same version, different text"
			out, err := a.convStore.apply(ctx, "m-waits", req)
			if err != nil || len(out.ack.Rejected) != 1 || out.ack.Rejected[0].Code != convItemConflict {
				t.Fatalf("conflict ack=%+v err=%v", out, err)
			}
			state, err := a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open)
			if err != nil || state.Cursor == nil || state.Cursor.ReadOff != 5 || len(state.Committed) != 1 || state.Committed[0].Ver != 2 {
				t.Fatalf("open=%+v err=%v", state, err)
			}
			open.SessionID = "missing"
			if _, err := a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open); !errors.Is(err, errConvSessionUnknown) {
				t.Fatalf("unknown open: %v", err)
			}
			open.Existing = true
			state, err = a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open)
			if err != nil || state.Code != "stream_absent" {
				t.Fatalf("existing open of missing stream: %+v, %v", state, err)
			}
			if _, err := a.convStore.stream(ctx, open.SessionID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("existing probe created a stream: %v", err)
			}
			open.SessionID = sid
			req = wire.ConvIngest{SessionID: sid, Batch: 2, End: &wire.ConvIngestEnd{EndedAt: 5, Complete: true}}
			if out, err := a.convStore.apply(ctx, "m-waits", req); err != nil || out.ack.Result != "ok" {
				t.Fatalf("end: %+v %v", out.ack, err)
			}
			state, err = a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open)
			if err != nil || state.State != convSealed || state.Through != 1 {
				t.Fatalf("existing open changed sealed stream: %+v, %v", state, err)
			}
		})
	}
}

func seedConvStoreItems(t *testing.T, a *App, sid string, count int) {
	t.Helper()
	_, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", 0, wire.ConvStreamOpen{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	for done := 0; done < count; {
		n := min(convMaxBatchItems, count-done)
		items := make([]wire.ConvIngestItem, n)
		for i := range items {
			seq := int64(done + i + 1)
			items[i] = wire.ConvIngestItem{Item: wire.ConvItem{ID: fmt.Sprintf("item-%06d", seq), Seq: seq, Ver: 1, Kind: wire.ConvKindUser, Text: "user message"},
				Src: wire.ConvSrc{Pos: seq}, NavW: 92}
		}
		done += n
		ack, err := a.convStore.apply(t.Context(), "m-waits", wire.ConvIngest{SessionID: sid, Batch: int64(done), Through: int64(done), Items: items})
		if err != nil || ack.ack.Result != "ok" || len(ack.ack.Rejected) != 0 {
			t.Fatalf("seed ack=%+v err=%v", ack, err)
		}
	}
}

func TestConvStoredFirstPageIndependentOfLength(t *testing.T) {
	a, daemon := waitProjectionRig(t)
	a.convStore = newMemConvStore()
	var referenceSize int
	for _, count := range []int{300, 30_000} {
		sid := fmt.Sprintf("stored-%06d", count)
		seedTUISession(t, a, "m-waits", sid, "claude-code")
		seedConvStoreItems(t, a, sid, count)
		web := fakeDaemonConn()
		web.actor = "userA"
		req := wire.ConvSnapshotRequest{SessionID: sid, RequestID: "page", Limit: 60}
		a.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeConvSnapshotRequest, req))
		select {
		case msg := <-web.send:
			var snap wire.ConvSnapshot
			if msg.json.Type != wire.TypeConvSnapshot || msg.json.Decode(&snap) != nil || len(snap.Items) != 60 ||
				snap.Items[0].Seq != int64(count-59) || !snap.Stored {
				t.Fatalf("first page has %d items, stored=%t, type=%s", len(snap.Items), snap.Stored, msg.json.Type)
			}
			size := len(msg.json.Payload)
			if referenceSize == 0 {
				referenceSize = size
			} else if size*100 >= referenceSize*105 {
				t.Fatalf("first page grew from %d to %d bytes", referenceSize, size)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no web snapshot")
		}
	}
	if frames := collectDaemonFrames(daemon); len(frames) != 0 {
		t.Fatalf("opening stored conversation sent %d daemon frames", len(frames))
	}
}

func TestConvBlobRefRoundTrip(t *testing.T) {
	pg, done := openTestMySQL(t, requireMySQLDSN(t))
	t.Cleanup(done)
	a, _ := waitProjectionRig(t)
	a.db = pg
	a.convStore = mysqlConvStore{db: pg.db}
	a.cfg.SessionArchiveEnable = true
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	sid := uuid.NewString()
	seedTUISession(t, a, "m-waits", sid, "claude-code")
	ctx := dbpolicytest.FixtureContext(t.Context())
	_, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,updated_at)
		VALUES (?,'userA','m-waits','claude-code','live',NOW(6))`, sid)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.visibleConvStream(ctx, "userA", sid)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(strings.Repeat("valid text 世界\n", 12000))
	id := sha256Hex(body)
	if err := a.storeConvBlob(ctx, s, id, body); err != nil {
		t.Fatal(err)
	}
	var read bytes.Buffer
	for offset := int64(0); ; {
		raw, _ := json.Marshal(map[string]any{"sessionId": sid, "bodyRef": id, "offset": offset})
		result, err := a.sessionToolRead(ctx, "userA", sessiontools.ReadConversation, raw)
		if err != nil {
			t.Fatal(err)
		}
		page := result.(convBlobPage)
		read.WriteString(page.Content)
		if page.NextOffset == 0 {
			break
		}
		offset = page.NextOffset
	}
	if !bytes.Equal(read.Bytes(), body) {
		t.Fatalf("stored body changed: got %d bytes want %d", read.Len(), len(body))
	}
}

func TestConvArchivePartsAndPrune(t *testing.T) {
	pg, done := openTestMySQL(t, requireMySQLDSN(t))
	t.Cleanup(done)
	ctx := dbpolicytest.FixtureContext(t.Context())
	a := newTestApp()
	a.db, a.convStore = pg, mysqlConvStore{db: pg.db}
	a.cfg.SessionArchiveEnable = true
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	part := convArchivePart{Part: 1, From: 1, To: 2, ObjectKey: "conversation.conv2.1.gz", IndexKey: "conversation.conv2.1.idx.json"}
	var blob bytes.Buffer
	_, accepted, err := appendConvArchiveChunk(&blob, []wire.ConvItem{{ID: "first", Seq: 1, Kind: wire.ConvKindUser}})
	if err != nil || !accepted {
		t.Fatalf("first block: %v", err)
	}
	chunk, accepted, err := appendConvArchiveChunk(&blob, []wire.ConvItem{{ID: "second", Seq: 2, Kind: wire.ConvKindUser}})
	if err != nil || !accepted {
		t.Fatalf("second block: %v", err)
	}
	if err := a.archiveStore.Put(ctx, part.ObjectKey, blob.Bytes(), "application/gzip"); err != nil {
		t.Fatal(err)
	}
	items, err := a.loadConvArchiveChunk(ctx, part, chunk)
	if err != nil || len(items) != 1 || items[0].ID != "second" {
		t.Fatalf("range did not isolate the second block: %+v, %v", items, err)
	}
	sid := uuid.NewString()
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams (session_id,owner,machine_id,state,through_seq,max_seq,archived_through,ended_at,updated_at)
		VALUES (?,'owner','machine','archived',2,2,2,DATE_SUB(NOW(6),INTERVAL 8 DAY),NOW(6))`, sid); err != nil {
		t.Fatal(err)
	}
	initial := convStoredStream{ID: sid, Owner: "owner", Machine: "machine"}
	state, err := a.convStore.open(ctx, initial, wire.ConvStreamOpen{SessionID: sid, Existing: true, Title: "ignored"})
	if err != nil || state.State != convArchived || state.Through != 2 {
		t.Fatalf("existing open changed archived stream: %+v, %v", state, err)
	}
	old := "000-" + sid
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams (session_id,owner,machine_id,state,through_seq,max_seq,ended_at,updated_at)
		VALUES (?,'owner','machine','sealed',2,2,DATE_SUB(NOW(6),INTERVAL 9 DAY),NOW(6))`, old); err != nil {
		t.Fatal(err)
	}
	oldStream, err := a.convStore.stream(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	reserved, ok, err := a.reserveConvArchivePart(ctx, pg.db, oldStream, "old-writer", 2, 2, blob.Len())
	if err != nil || !ok {
		t.Fatalf("reserve: %+v, %t, %v", reserved, ok, err)
	}
	for _, key := range []string{reserved.ObjectKey, reserved.IndexKey} {
		if err := a.archiveStore.Put(ctx, key, blob.Bytes(), "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}
	probe := oldStream
	probe.PrunedThrough = 2
	if parts, err := a.convArchiveParts(ctx, probe, 0, 0, false); err != nil || len(parts) != 0 {
		t.Fatalf("reader exposed unfinished part: %+v, %v", parts, err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE conv_streams SET state='archived',archived_through=2 WHERE session_id=?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_archive_parts (session_id,part_no,from_seq,to_seq,object_key,index_key,items,bytes,created_at)
		VALUES (?,1,1,2,?,?,2,?,NOW(6))`, sid, part.ObjectKey, part.IndexKey, blob.Len()); err != nil {
		t.Fatal(err)
	}
	if outcome, err := a.convPrune(ctx); err != nil || outcome != schedule.Worked {
		t.Fatalf("prune = %v, %v", outcome, err)
	}
	stream, err := a.convStore.stream(ctx, sid)
	if err != nil || stream.PrunedThrough != 2 {
		t.Fatalf("prune watermark = %d, %v", stream.PrunedThrough, err)
	}
	if outcome, err := a.convPrune(ctx); err != nil || outcome != schedule.Idle {
		t.Fatalf("second prune = %v, %v", outcome, err)
	}
	oldStream, err = a.convStore.stream(ctx, old)
	if err != nil || oldStream.PrunedThrough != 0 {
		t.Fatalf("unfinished part advanced prune watermark: %+v, %v", oldStream, err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE conv_archive_parts SET reserved_at=DATE_SUB(NOW(6),INTERVAL 2 HOUR) WHERE session_id=?`, old); err != nil {
		t.Fatal(err)
	}
	// An older reservation whose object cannot be deleted must not hold the queue.
	head := "head-" + sid
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_archive_parts (session_id,part_no,from_seq,to_seq,object_key,index_key,items,bytes,created_at,state,reserved_at,writer_id)
		VALUES (?,1,1,1,'stuck.gz','stuck.idx',1,1,NOW(6),'writing',DATE_SUB(NOW(6),INTERVAL 3 HOUR),'stuck')`, head); err != nil {
		t.Fatal(err)
	}
	defer relaytest.CleanupSQL(t, pg.db, `DELETE FROM conv_archive_parts WHERE session_id=?`, head)
	// A non-empty directory at the object's path makes its delete fail.
	if err := a.archiveStore.Put(ctx, "stuck.gz/keep", blob.Bytes(), "application/gzip"); err != nil {
		t.Fatal(err)
	}
	if outcome, err := a.convPrune(ctx); err != nil || outcome != schedule.Worked {
		t.Fatalf("expired reservation was not reclaimed: %v, %v", outcome, err)
	}
	var headState string
	var headDue bool // still due now: the failed row would sit at the head of the next round
	if err := pg.db.QueryRowContext(ctx, `SELECT state, `+convReapDue+` FROM conv_archive_parts WHERE session_id=?`, head).Scan(&headState, &headDue); err != nil || headState != "reaping" || headDue {
		t.Fatalf("failed reservation was not deferred: %q due=%t %v", headState, headDue, err)
	}
	if count := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conv_archive_parts WHERE session_id=?`, old); count.Scan(&part.Part) != nil || part.Part != 0 {
		t.Fatal("expired reservation row remains")
	}
	// Body reaping has its own share of the run and goes on with archiving turned off.
	for i, reap := range []func() error{
		func() error {
			a.cfg.SessionArchiveEnable = false
			defer func() { a.cfg.SessionArchiveEnable = true }()
			_, err := a.convPrune(ctx)
			return err
		},
		func() error { // the archive parts' share is already spent
			_, err := a.reapConvWrites(ctx, time.Now(), time.Now().Add(time.Minute))
			return err
		},
	} {
		writer := fmt.Sprintf("body-writer-%d", i)
		id := strings.Repeat(fmt.Sprint(i), 64)
		if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_blobs(session_id,blob_id,bytes,created_at,state,reserved_at,writer_id)
			VALUES (?,?,1,NOW(6),'writing',DATE_SUB(NOW(6),INTERVAL 2 HOUR),?)`, old, id, writer); err != nil {
			t.Fatal(err)
		}
		bodyKey := convBlobKey(oldStream, id, writer)
		if err := a.archiveStore.Put(ctx, bodyKey, []byte("body"), "text/plain"); err != nil {
			t.Fatal(err)
		}
		if err := reap(); err != nil {
			t.Fatal(err)
		}
		var left int
		if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conv_blobs WHERE session_id=? AND writer_id=?`, old, writer).Scan(&left); err != nil || left != 0 {
			t.Fatalf("body reservation %d was not reaped: rows=%d %v", i, left, err)
		}
		if _, err := a.archiveStore.Get(ctx, bodyKey); err == nil {
			t.Fatalf("body reservation %d kept its object", i)
		}
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE conv_streams SET state='sealed',archived_through=0 WHERE session_id=?`, old); err != nil {
		t.Fatal(err)
	}
	oldStream, err = a.convStore.stream(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	next, ok, err := a.reserveConvArchivePart(ctx, pg.db, oldStream, "next-writer", 2, 2, blob.Len())
	if err != nil || !ok || next.Part <= reserved.Part {
		t.Fatalf("reservation reused a part number: previous=%d next=%d, %v", reserved.Part, next.Part, err)
	}
	// A publish that commits while the reaper is deciding keeps its object.
	if err := a.archiveStore.Put(ctx, next.ObjectKey, blob.Bytes(), "application/gzip"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE conv_archive_parts SET reserved_at=DATE_SUB(NOW(6),INTERVAL 2 HOUR) WHERE session_id=? AND part_no=?`, old, next.Part); err != nil {
		t.Fatal(err)
	}
	publish, err := pg.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publish.ExecContext(ctx, `UPDATE conv_archive_parts SET state='ready' WHERE session_id=? AND part_no=?`, old, next.Part); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(300 * time.Millisecond); _ = publish.Commit() }()
	if _, err := a.reapConvWrites(ctx, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.archiveStore.Get(ctx, next.ObjectKey); err != nil {
		t.Fatalf("reaper deleted the object of a part published meanwhile: %v", err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE conv_streams SET state='backfilling' WHERE session_id=?`, old); err != nil {
		t.Fatal(err)
	}
	req := wire.ConvIngest{SessionID: old, Batch: 1, CaughtUp: true,
		End: &wire.ConvIngestEnd{EndedAt: time.Now().UnixMilli(), Complete: true}}
	if out, err := a.convStore.apply(ctx, "machine", req); err != nil || out.ack.Result != "ok" {
		t.Fatalf("end during backfill: %+v %v", out.ack, err)
	}
	oldStream, err = a.convStore.stream(ctx, old)
	if err != nil || oldStream.State != convSealed || oldStream.Meta.Complete {
		t.Fatalf("end during backfill did not seal incomplete: %+v %v", oldStream, err)
	}
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO session_archives
		(id,session_id,account_id,machine_id,machine_name,title,vendor,workspace,key_jsonl,key_md,key_meta,status,archive_status,redacted,raw_size,archived_at)
		VALUES (?,?, 'owner','machine','','fixture','claude-code','','','','','archived','stored',TRUE,0,NOW(6))`, "archive-"+sid, sid); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO conv_hides(session_id,from_seq,to_seq,gen,created_at) VALUES (?,1,1,0,NOW(6))`,
		`INSERT INTO conv_paths(session_id,path_hash) VALUES (?,REPEAT('a',64))`,
		`INSERT INTO conv_blobs(session_id,blob_id,bytes,created_at) VALUES (?,REPEAT('b',64),1,NOW(6))`,
	} {
		if _, err := pg.db.ExecContext(ctx, query, sid); err != nil {
			t.Fatal(err)
		}
	}
	// Deleting a session whose stream is still live keeps the stored items once an archive exists.
	live := "live-" + sid
	repo := NewMysqlSessionRepo(pg)
	a.sessions.repo = repo
	if err := repo.SaveSession(Session{ID: live, MachineID: "machine", Agent: "claude", Vendor: "claude-code", StartedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ArchiveSession(live, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams (session_id,owner,machine_id,state,meta_json,updated_at)
		VALUES (?,'owner','machine','live','{"complete":true}',NOW(6))`, live); err != nil {
		t.Fatal(err)
	}
	if out, err := a.convStore.apply(ctx, "machine", wire.ConvIngest{SessionID: live, Batch: 1, Through: 1,
		Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "kept", Seq: 1, Ver: 1, Kind: wire.ConvKindUser, Text: "kept"}}}}); err != nil || out.ack.Result != "ok" {
		t.Fatalf("live ingest: %+v %v", out.ack, err)
	}
	if _, err := pg.db.ExecContext(ctx, `INSERT INTO session_archives
		(id,session_id,account_id,machine_id,machine_name,title,vendor,workspace,key_jsonl,key_md,key_meta,status,archive_status,redacted,raw_size,archived_at)
		VALUES (?,?, 'owner','machine','','fixture','claude-code','','','','','archived','stored',TRUE,0,NOW(6))`, "archive-"+live, live); err != nil {
		t.Fatal(err)
	}
	if code := a.deleteSessionAs(ctx, "web", live, "", true); code != "" {
		t.Fatalf("delete archived session: %s", code)
	}
	if kept, err := a.convStore.stream(ctx, live); err != nil || kept.State != convSealed || kept.Meta.Complete {
		t.Fatalf("live stream with an archive was not sealed incomplete: %+v %v", kept, err)
	}
	if items, err := a.convStore.items(ctx, live, 0, 0, 10, false, ""); err != nil || len(items) != 1 {
		t.Fatalf("archived session lost its stored items: %d %v", len(items), err)
	}
	tx, err := pg.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteSessionTx(ctx, tx, sid); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"conv_streams", "conv_archive_parts", "conv_blobs", "conv_hides", "conv_paths"} {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE session_id=?`, sid).Scan(&count); err != nil || count != 1 {
			t.Fatalf("removing resident session changed archived %s: count=%d err=%v", table, count, err)
		}
	}
	_ = tx.Rollback()
	// A body whose object cannot be deleted keeps its row under the account's tombstone; a rerun finishes.
	stuckBody := convBlobKey(convStoredStream{ID: sid, Owner: "owner", Machine: "machine"}, strings.Repeat("b", 64), "")
	if err := a.archiveStore.Put(ctx, stuckBody+"/keep", blob.Bytes(), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeleteOwnerArchives(ctx, "owner"); err == nil {
		t.Fatal("account removal ignored a failed object delete")
	}
	var stuckState string
	if err := pg.db.QueryRowContext(ctx, `SELECT c.state FROM conv_streams c JOIN conv_blobs b ON b.session_id=c.session_id WHERE c.session_id=?`, sid).Scan(&stuckState); err != nil || stuckState != convDeleted {
		t.Fatalf("failed object delete lost the body's tombstone: %q %v", stuckState, err)
	}
	if err := a.archiveStore.Delete(ctx, stuckBody+"/keep"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeleteOwnerArchives(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.archiveStore.Get(ctx, part.ObjectKey); err == nil {
		t.Fatal("account removal kept an archived part object")
	}
	for _, table := range []string{"conv_streams", "conv_items", "conv_hides", "conv_paths", "conv_blobs", "conv_archive_parts"} {
		var count int
		if err := pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE session_id IN (?,?,?)`, sid, old, live).Scan(&count); err != nil || count != 0 {
			t.Fatalf("account removal left %s rows: count=%d err=%v", table, count, err)
		}
	}
}

func TestConvStoreCapNegotiation(t *testing.T) {
	a, dc := waitProjectionRig(t)
	if a.convStoreEnabled() {
		t.Fatal("relay without conversation storage offered the capability")
	}
	a.convStore = newMemConvStore()
	// The stream belongs to a connection admitted after dc.
	_, err := a.handleConvStreamOpen(context.Background(), "m-waits", "userA", dc.convGen+1, wire.ConvStreamOpen{SessionID: "s-waits"})
	if err != nil || !a.convStoreEnabled() {
		t.Fatalf("configured store unavailable: %v", err)
	}
	seedConvStoreItems(t, a, "s-waits", 1)
	a.cfg.ConvStoreOff = true
	if a.convStoreEnabled() {
		t.Fatal("disabled relay offered the capability")
	}
	gate := a.hub.daemonIngressLock("m-waits")
	gate.Lock()
	detached := make(chan struct{})
	go func() { a.detachLegacyConvStreams("m-waits", dc); close(detached) }()
	select {
	case <-detached:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy detach waited for the machine gate")
	}
	gate.Unlock()
	if state, err := a.convStore.stream(t.Context(), "s-waits"); err != nil || state.State != convLive {
		t.Fatalf("legacy detach took a later connection's stream: %+v %v", state, err)
	}
	seedTUISession(t, a, "m-waits", "s-existing", "codex")
	if _, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", dc.convGen+1, wire.ConvStreamOpen{SessionID: "s-existing"}); err != nil {
		t.Fatal(err)
	}
	a.convIngestQueue.raiseDetach("m-waits", dc.convGen+2)
	if err := a.convStore.detach(t.Context(), "m-waits", dc.convGen+2); err != nil {
		t.Fatal(err)
	}
	state, err := a.convStore.stream(t.Context(), "s-waits")
	if err != nil || state.State != convDetached {
		t.Fatalf("detached state=%+v err=%v", state, err)
	}
	// C2: a newer connection can reopen the detached stream and resume reads after catch-up.
	a.cfg.ConvStoreOff = false
	if page, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", dc.convGen+3, wire.ConvStreamOpen{SessionID: "s-waits", CommittedAfterSeq: 1}); err != nil || page.State != "detached" || page.Code != "batch_invalid" {
		t.Fatalf("C2: continuation reopened a detached stream: %+v err=%v", page, err)
	}
	reopened, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", dc.convGen+3, wire.ConvStreamOpen{SessionID: "s-waits"})
	if err != nil || reopened.State != "backfilling" || reopened.Code != "" || reopened.Gen != 0 ||
		reopened.Through != 1 || reopened.MaxSeq != 1 || reopened.Cursor == nil || len(reopened.Committed) != 1 {
		t.Fatalf("C2: reopen=%+v err=%v", reopened, err)
	}
	if row, err := a.convStore.stream(t.Context(), "s-waits"); err != nil || row.State != "backfilling" || row.Meta.Complete {
		t.Fatalf("C2: reopened row is not incomplete and backfilling: %+v err=%v", row, err)
	}
	caller := convCaller{actor: "userA"}
	read := wire.ConvSnapshotRequest{SessionID: "s-waits", RequestID: "c2", Limit: 10}
	if _, stored, code := a.readConversation(t.Context(), caller, read); stored || code != "" {
		t.Fatalf("C2: backfilling read stored=%t code=%q", stored, code)
	}
	if out, err := a.convStore.apply(t.Context(), "m-waits", wire.ConvIngest{SessionID: "s-waits", Batch: 1, CaughtUp: true}); err != nil || out.ack.Result != "ok" {
		t.Fatalf("C2: catch-up ack=%+v err=%v", out.ack, err)
	}
	if row, err := a.convStore.stream(t.Context(), "s-waits"); err != nil || row.State != "live" {
		t.Fatalf("C2: caught-up row=%+v err=%v", row, err)
	}
	if snap, stored, code := a.readConversation(t.Context(), caller, read); !stored || !snap.Stored || code != "" || len(snap.Items) != 1 {
		t.Fatalf("C2: live read stored=%t snapshot.stored=%t code=%q items=%d", stored, snap.Stored, code, len(snap.Items))
	}
	// C1: a prefix skipped after the open reaches the stored record with the End.
	end := &wire.ConvIngestEnd{EndedAt: 1, Incomplete: "head_skipped"}
	if out, err := a.convStore.apply(t.Context(), "m-waits", wire.ConvIngest{SessionID: "s-waits", Batch: 2, End: end}); err != nil || out.ack.Result != "ok" {
		t.Fatalf("C1: End ack=%+v err=%v", out.ack, err)
	}
	if row, err := a.convStore.stream(t.Context(), "s-waits"); err != nil || row.Meta.Complete || row.Meta.Incomplete != "head_skipped" {
		t.Fatalf("C1: sealed row meta=%+v err=%v", row.Meta, err)
	}
	probe, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", dc.convGen+3, wire.ConvStreamOpen{SessionID: "s-existing", Existing: true})
	if err != nil || probe.State != "detached" || probe.Code != "batch_invalid" {
		t.Fatalf("C2: Existing open=%+v err=%v", probe, err)
	}
	// An open from a connection older than the legacy detach arrives late: it must not create a live stream.
	seedTUISession(t, a, "m-waits", "s-late", "codex")
	late, err := a.handleConvStreamOpen(t.Context(), "m-waits", "userA", dc.convGen-1, wire.ConvStreamOpen{SessionID: "s-late"})
	if err != nil || late.Code != convBatchInvalid {
		t.Fatalf("late open from a detached connection: %+v %v", late, err)
	}
	if created, err := a.convStore.stream(t.Context(), "s-late"); err == nil && created.State == convLive {
		t.Fatalf("late open created a live stream: %+v", created)
	}
}
