package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const convRedactionFixture = "ghp_" + "0123456789abcdefghijklmnopqrstuvwxyz"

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
				t.Cleanup(func() {
					for _, table := range []string{"conv_items", "conv_hides", "conv_streams"} {
						relaytest.CleanupSQL(t, pg.db, "DELETE FROM "+table+" WHERE session_id=?", sid)
					}
				})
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
			open = wire.ConvStreamOpen{SessionID: sid, Vendor: "claude-code"}
			rebuild := wire.ConvIngest{SessionID: sid, Batch: 3, Through: 3, Cursor: wire.ConvCursor{Gen: 1},
				Items: []wire.ConvIngestItem{
					{Item: wire.ConvItem{ID: "old-visible", Seq: 2, Ver: 1, Kind: wire.ConvKindText}},
					{Item: wire.ConvItem{ID: "old-hidden", Seq: 3, Ver: 1, Kind: wire.ConvKindText}},
				}, Rebuild: &wire.ConvRebuild{NewGen: 1}, Hide: &wire.ConvHideRange{}}
			rebuilt, err := a.convStore.apply(ctx, "m-waits", rebuild)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, "ok", rebuilt.ack.Result)
			update := wire.ConvIngest{SessionID: sid, Batch: 4, Gen: 1, Through: 3, Cursor: wire.ConvCursor{Gen: 1},
				Hides: []wire.ConvSeqRange{{From: 3, To: 3}},
				Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "first", Seq: 1, Ver: 3, Kind: wire.ConvKindUser, Text: "carried edit"}, Src: wire.ConvSrc{Pos: 30}}}}
			updated, err := a.convStore.apply(ctx, "m-waits", update)
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, 0, len(updated.ack.Rejected), "carried update")
			var generation int
			var version, pos int64
			switch store := a.convStore.(type) {
			case mysqlConvStore:
				mcpCheck.NoError(t, store.db.QueryRowContext(ctx, `SELECT gen,ver,src_pos FROM conv_items WHERE session_id=? AND seq=1`, sid).Scan(&generation, &version, &pos))
			case *memConvStore:
				item := store.sessions[sid].items[1]
				generation, version, pos = item.Gen, item.Item.Ver, item.Src.Pos
			}
			mcpCheck.Equal(t, 1, generation, "carried update generation")
			mcpCheck.Equal(t, int64(3), version, "carried update version")
			mcpCheck.Equal(t, int64(30), pos, "carried update source")
			state, err = a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open)
			if err != nil || len(state.Committed) != 2 || state.Committed[0].Seq != 1 || state.Committed[0].Ver != 3 ||
				state.Committed[1].Seq != 2 || state.Committed[1].Ver != 1 {
				t.Fatalf("reopen committed: %+v %v", state.Committed, err)
			}
			// Only the carried row still at its version moves; a fork in the
			// same batch then finds it at its current position.
			forked, err := a.convStore.apply(ctx, "m-waits", wire.ConvIngest{SessionID: sid, Batch: 5, Gen: 1, Through: 3,
				Cursor: wire.ConvCursor{Gen: 1}, HideFromSrc: &wire.ConvSrc{Pos: 35}, Reanchor: []wire.ConvReanchor{
					{ID: "first", Seq: 1, Ver: 2, Src: wire.ConvSrc{Pos: 99}}, {ID: "old-visible", Seq: 2, Ver: 1, Src: wire.ConvSrc{Pos: 40}}}})
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, []wire.ConvSeqRange{{From: 2, To: 3}}, forked.hides, "fork inside the carried prefix")
			dc.convStoreCap = true
			waiting := wire.ConvItem{ID: "waiting", Seq: 4, Ver: 1, Kind: wire.ConvKindWaiting,
				Permission: &wire.PermissionRequest{ReqID: "permission", SessionID: sid, Action: "exec", Command: convRedactionFixture},
				Questions:  []wire.ConvQuestion{{Text: "Question", Answer: &wire.ConvQuestionAnswer{Text: convRedactionFixture}}},
				Embeds:     []wire.ConvEmbed{{Kind: "followup", Layout: "inline", Directive: "followup", Prompt: convRedactionFixture}}}
			frame := mustFrame(t, wire.TypeConvIngest, wire.ConvIngest{SessionID: sid, Batch: 5, Gen: 1, Through: 4,
				Cursor: wire.ConvCursor{Gen: 1}, Items: []wire.ConvIngestItem{{Item: waiting}}})
			mcpCheck.True(t, a.handleDaemonConnectionFrame("m-waits", dc, frame), "waiting frame handled")
			var ack wire.ConvIngestAck
			mcpCheck.NoError(t, nextConvTestFrame(t, dc, wire.TypeConvIngestAck).Decode(&ack))
			mcpCheck.Equal(t, "ok", ack.Result)
			rows, err := a.convStore.items(ctx, sid, 3, 0, 1, false, "")
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, 1, len(rows))
			item, err := decodeConvStoredItem(rows[0].Body)
			raw, jsonErr := json.Marshal(item)
			const masked = "[REDACTED:github-token]"
			if err != nil || jsonErr != nil || bytes.Contains(raw, []byte(convRedactionFixture)) ||
				item.ID != "waiting" || item.Seq != 4 || item.Ver != 1 || item.Permission == nil || item.Permission.Command != masked ||
				len(item.Questions) != 1 || item.Questions[0].Answer == nil || item.Questions[0].Answer.Text != masked ||
				len(item.Embeds) != 1 || item.Embeds[0].Prompt != masked {
				t.Fatalf("waiting item was not fully redacted or lost its identity")
			}
			req = wire.ConvIngest{SessionID: sid, Batch: 6, Gen: 1, Through: 5, Cursor: wire.ConvCursor{Gen: 1},
				Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "oversize", Seq: 5, Ver: 1, Kind: wire.ConvKindText, Text: strings.Repeat("中", 174763)}}}}
			if out, err := a.convStore.apply(ctx, "m-waits", req); err != nil || len(out.ack.Rejected) != 1 || out.ack.Rejected[0].Code != "item_too_large" {
				t.Fatalf("text limit: %+v %v", out.ack, err)
			}
			stream, err := a.convStore.stream(ctx, sid)
			mcpCheck.NoError(t, err)
			mcpCheck.False(t, stream.Meta.Complete)
			rows, err = a.convStore.items(ctx, sid, 4, 0, 1, false, "")
			mcpCheck.NoError(t, err)
			mcpCheck.Equal(t, 0, len(rows))
			open.Existing = true
			req = wire.ConvIngest{SessionID: sid, Batch: 7, Gen: 1, Through: 5, Cursor: wire.ConvCursor{Gen: 1}, End: &wire.ConvIngestEnd{EndedAt: 5, Complete: true}}
			if out, err := a.convStore.apply(ctx, "m-waits", req); err != nil || out.ack.Result != "ok" {
				t.Fatalf("end: %+v %v", out.ack, err)
			}
			state, err = a.handleConvStreamOpen(ctx, "m-waits", "userA", 0, open)
			if err != nil || state.State != "sealed" || state.Through != 5 {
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
	token, err := a.authn.(*memAuthn).IssueOwnedChecked("m-waits", "userA", MachineScope{})
	mcpCheck.NoError(t, err)
	router := gin.New()
	router.PUT("/v1/conv/blobs/:id", a.putConvBlob)
	upload := func(body []byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/v1/conv/blobs/"+sha256Hex(body)+"?sessionId="+sid, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token.Token)
		req.Header.Set("Content-Type", "text/plain")
		router.ServeHTTP(w, req)
		return w
	}
	body := []byte(strings.Repeat("valid text 世界\n", 12000))
	id := sha256Hex(body)
	mcpCheck.Equal(t, 200, upload(body).Code)
	if w := upload(bytes.Repeat([]byte("a"), 8388609)); w.Code != 413 || w.Body.String() != `{"error":"blob_too_large"}` {
		t.Fatalf("body limit: %d %s", w.Code, w.Body.String())
	}
	_, err = pg.db.ExecContext(ctx, `INSERT INTO conv_blobs(session_id,blob_id,bytes,created_at) VALUES(?,REPEAT('f',64),?,NOW(6))`, sid, 67108854-len(body))
	mcpCheck.NoError(t, err)
	if w := upload([]byte("12345678901")); w.Code != 413 || w.Body.String() != `{"error":"blob_quota"}` {
		t.Fatalf("body quota: %d %s", w.Code, w.Body.String())
	}
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM conv_streams WHERE session_id=?", sid)
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM conv_blobs WHERE session_id=?", sid)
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
	archiveRepo := a.archiveRepo
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	scheduled := "archive-generated-" + uuid.NewString()
	overdue := "overdue-" + scheduled
	for _, id := range []string{scheduled, overdue} {
		for _, table := range []string{"conv_items", "conv_archive_parts", "conv_streams", "session_record_text", "session_archives"} {
			defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM "+table+" WHERE session_id=?", id)
		}
	}
	for id, vendor := range map[string]string{scheduled: "claude-code", overdue: "opencode"} {
		_, err := pg.db.ExecContext(ctx, `INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,meta_json,updated_at)
			VALUES (?,'archive-fixture','machine',?,'live','{"complete":true}',NOW(6))`, id, vendor)
		mcpCheck.NoError(t, err)
	}
	ended := time.Now().UTC().Add(-31 * time.Minute)
	mcpCheck.NoError(t, NewMysqlSessionRepo(pg).SaveSession(Session{ID: overdue, MachineID: "machine", Agent: "opencode", Vendor: "opencode",
		StartedAt: ended.Add(-time.Minute), UpdatedAt: ended, EndedAt: &ended}))
	defer relaytest.CleanupSQL(t, pg.db, "DELETE FROM sessions WHERE id=?", overdue)
	waiting := wire.ConvItem{ID: "a2", Seq: 2, Ver: 1, Kind: wire.ConvKindWaiting,
		Permission: &wire.PermissionRequest{Command: convRedactionFixture}}
	reqArchive := wire.ConvIngest{SessionID: scheduled, Batch: 1, Through: 3,
		Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "a1", Seq: 1, Ver: 1, Kind: wire.ConvKindText}},
			{Item: waiting}, {Item: wire.ConvItem{ID: "a3", Seq: 3, Ver: 1, Kind: wire.ConvKindText}}},
		End: &wire.ConvIngestEnd{EndedAt: 1, Complete: true}}
	if out, err := a.convStore.apply(ctx, "machine", reqArchive); err != nil || out.ack.Result != "ok" || len(out.ack.Rejected) != 0 {
		t.Fatalf("archive ingest: %+v %v", out.ack, err)
	}
	outcome, err := a.convArchive(ctx)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, schedule.Worked, outcome)
	if stream, err := a.convStore.stream(ctx, overdue); err != nil || stream.State != "sealed" || stream.Meta.Complete {
		t.Fatalf("OpenCode overdue: state=%q complete=%v %v", stream.State, stream.Meta.Complete, err)
	}
	_, err = pg.db.ExecContext(ctx, `DELETE FROM conv_streams WHERE session_id=?`, overdue)
	mcpCheck.NoError(t, err)
	var generated convArchivePart
	var stateGenerated string
	var partCount int
	if err := pg.db.QueryRowContext(ctx, `SELECT part_no,from_seq,to_seq,object_key,index_key,state,
		(SELECT COUNT(*) FROM conv_archive_parts WHERE session_id=?) FROM conv_archive_parts WHERE session_id=?`, scheduled, scheduled).
		Scan(&generated.Part, &generated.From, &generated.To, &generated.ObjectKey, &generated.IndexKey, &stateGenerated, &partCount); err != nil ||
		partCount != 1 || stateGenerated != "ready" || generated.From != 1 || generated.To != 3 {
		t.Fatalf("generated archive part = %+v %s (%d rows), %v", generated, stateGenerated, partCount, err)
	}
	idx, err := a.loadConvArchiveIndex(ctx, generated, scheduled)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, 1, len(idx.Chunks))
	generatedItems, err := a.loadConvArchiveChunk(ctx, generated, idx.Chunks[0])
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, 3, len(generatedItems))
	mcpCheck.Equal(t, []string{"a1", "a2", "a3"}, []string{generatedItems[0].ID, generatedItems[1].ID, generatedItems[2].ID})
	rawObject, err := a.archiveStore.Get(ctx, generated.ObjectKey)
	mcpCheck.NoError(t, err)
	unzip, err := gzip.NewReader(bytes.NewReader(rawObject))
	mcpCheck.NoError(t, err)
	unpacked, err := io.ReadAll(unzip)
	mcpCheck.NoError(t, errors.Join(err, unzip.Close()))
	mcpCheck.True(t, !bytes.Contains(unpacked, []byte(convRedactionFixture)), "unmasked conversation in archive")
	mcpCheck.Contains(t, string(unpacked), "[REDACTED:github-token]")
	a.archiveRepo = archiveRepo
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
	for i, id := range []string{"first", "second"} {
		entry, _, err := prepareConvItem(wire.ConvIngestItem{Item: wire.ConvItem{ID: id, Seq: int64(i + 1), Ver: 1, Kind: "user"}}, 0)
		mcpCheck.NoError(t, err)
		_, err = pg.db.ExecContext(ctx, `INSERT INTO conv_items(session_id,seq,gen,id_hash,ver,kind,src_file,src_pos,body_hash,body)
			VALUES (?,?,0,?,1,'user',0,0,?,?)`, sid, entry.Item.Seq, entry.IDHash, entry.BodyHash, entry.Body)
		mcpCheck.NoError(t, err)
	}
	store := a.archiveStore
	a.archiveStore = &noopArchiveStore{}
	outcome, err = a.convPrune(ctx)
	a.archiveStore = store
	var remaining int
	mcpCheck.NoError(t, pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conv_items WHERE session_id=?`, sid).Scan(&remaining))
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, 2, remaining, "items kept without object storage")
	mcpCheck.Equal(t, schedule.Idle, outcome)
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
	if err := deleteSessionTx(ctx, tx, sid, false); err != nil {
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

func TestDeleteMachinePurgeArchivesDeletesStoredConversation(t *testing.T) {
	t.Setenv("KITE_RELAY_DB_POLICY", "strict")
	pg, fixtureCtx := historyTestMySQL(t)
	// The helper's 15s deadline suits a short fixture. This test runs longer, and once it passed
	// every authn query through pg.ctx failed with 503, whichever subtest happened to be running.
	var stopPG context.CancelFunc
	pg.ctx, stopPG = context.WithCancel(context.Background())
	t.Cleanup(stopPG)
	ctx := context.Background()
	type barrier struct {
		match       func(context.Context, schedule.Statement) bool
		after       bool
		hit, resume chan struct{}
	}
	var armed atomic.Pointer[barrier]
	hook := func(ctx context.Context, st schedule.Statement, after bool) error {
		b := armed.Load()
		if b != nil && b.after == after && b.match(ctx, st) && armed.CompareAndSwap(b, nil) {
			close(b.hit)
			<-b.resume
		}
		return nil
	}
	arm := func(t *testing.T, after bool, match func(context.Context, schedule.Statement) bool) (<-chan struct{}, func()) {
		b := &barrier{match: match, after: after, hit: make(chan struct{}), resume: make(chan struct{})}
		armed.Store(b)
		release := sync.OnceFunc(func() { armed.CompareAndSwap(b, nil); close(b.resume) })
		t.Cleanup(release)
		return b.hit, release
	}
	armWithArg := func(t *testing.T, after bool, matches func(string, string) bool, query, value string) (<-chan struct{}, func()) {
		return arm(t, after, func(_ context.Context, s schedule.Statement) bool {
			return matches(s.Query, query) && slices.ContainsFunc(s.Args, func(arg driver.NamedValue) bool { return arg.Value == value })
		})
	}
	dsn := mysqlDSN(t)
	cfg, err := mysql.ParseDSN(dsn)
	mcpCheck.NoError(t, err)
	connector, err := mysql.NewConnector(cfg)
	mcpCheck.NoError(t, err)
	db := sql.OpenDB(schedule.Instrument(connector, dbpolicy.Enforcer(dbpolicy.ModeStrict, nil),
		schedule.WithStatementHook(func(c context.Context, s schedule.Statement) error { return hook(c, s, false) },
			func(c context.Context, s schedule.Statement) error { return hook(c, s, true) })))
	t.Cleanup(func() { _ = db.Close() })
	testPG := &MySQLStore{db: db, ctx: pg.ctx, log: pg.log}
	store := &localArchiveStore{base: t.TempDir()}
	newApp := func() *App {
		app := NewAppWithDeps(&Config{SessionArchiveEnable: true, HistoryBackfillEnable: true, SessionArchiveLocalDir: store.base, StorageBucketAlias: "test"}, zap.NewNop(), AppDeps{
			DB: testPG, Authn: NewMysqlAuthn(testPG, "", "", MachineScope{}), Repo: NewMysqlSessionRepo(testPG),
			MachineRepo: NewMysqlMachineRepo(pg), Audit: NewMysqlAudit(testPG), Archive: NewMysqlArchiveRepo(testPG),
			Purposes: NewMysqlPurposeRepo(pg),
		})
		app.bootAt = time.Now().Add(-2 * reservationReconnectGrace)
		app.registry.now = func() time.Time { return app.bootAt }
		useTestWebAuthn(app, expiredTokenWebAuthn{})
		return app
	}
	a := newApp()
	router := gin.New()
	a.RegisterRoutes(router)
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := pg.db.ExecContext(fixtureCtx, query, args...)
		mcpCheck.NoError(t, err)
	}
	cleanup := func(t *testing.T, q string, args ...any) { t.Cleanup(func() { exec(t, q, args...) }) }
	scalar := func(t *testing.T, query string, args ...any) string {
		t.Helper()
		var value string
		mcpCheck.NoError(t, pg.db.QueryRowContext(fixtureCtx, query, args...).Scan(&value))
		return value
	}
	assert := func(t *testing.T, want string, query string, args ...any) {
		t.Helper()
		mcpCheck.Equal(t, want, scalar(t, query, args...), query)
	}
	suffix := uuid.NewString()
	issue := func(t *testing.T, machine, owner string) string {
		token, err := issueOwnedMachineToken(a.authn, machine, owner, MachineScope{})
		mcpCheck.NoError(t, err)
		return token.Token
	}
	register := func(t *testing.T, machine, owner string) {
		issue(t, machine, owner)
		a.registry.Connect(machine, machine, "~/work", nil, MachineScope{})
		a.registry.Disconnect(machine)
		a.opPassword.Grant(owner)
		cleanup(t, "DELETE FROM machines WHERE id=?", machine)
		cleanup(t, "DELETE FROM machine_tokens WHERE machine_id=?", machine)
	}
	cleanTickets := func(t *testing.T, owner string) {
		for _, table := range []string{"storage_cleanup_tickets", "storage_file_keys", "storage_file_audit", "storage_purge_objects"} {
			cleanup(t, "DELETE FROM "+table+" WHERE owner=?", owner)
		}
	}
	seedMachine := func(t *testing.T, label string) (machine, owner, bearer string) {
		machine, owner, bearer = "m-"+label+suffix, "user-"+label+suffix, label+suffix
		register(t, machine, owner)
		cleanTickets(t, owner)
		return machine, owner, bearer
	}
	cleanSession := func(t *testing.T, sid string) {
		for _, table := range []string{"sessions", "conv_items", "conv_hides", "conv_paths", "conv_blobs", "conv_archive_parts", "conv_streams", "session_archives", "session_record_text"} {
			cleanup(t, "DELETE FROM "+table+" WHERE "+map[bool]string{true: "id", false: "session_id"}[table == "sessions"]+"=?", sid)
		}
	}
	send := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	makeRequest := func(bearer, method, path, body string) *http.Request {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	request := func(t *testing.T, bearer, method, path, body string, want int) string {
		t.Helper()
		w := send(makeRequest(bearer, method, path, body))
		mcpCheck.Equal(t, want, w.Code, method, path, w.Body.String())
		return w.Body.String()
	}
	delPath := func(machine string) string { return "/v1/machines/" + machine + "?purgeArchives=true" }
	readTicket := func(t *testing.T, owner, id string) storageCleanup {
		t.Helper()
		ticket, err := a.storage.getStorageCleanup(ctx, owner, id)
		mcpCheck.NoError(t, err)
		return ticket
	}
	onlyTicket := func(t *testing.T, owner string) storageCleanup {
		t.Helper()
		assert(t, "1", "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=?", owner)
		return readTicket(t, owner, scalar(t, "SELECT id FROM storage_cleanup_tickets WHERE owner=?", owner))
	}
	preview := func(t *testing.T, machine, owner, bearer string) storageCleanup {
		t.Helper()
		request(t, bearer, "DELETE", delPath(machine), "", 200)
		return onlyTicket(t, owner)
	}
	archive := func() error {
		_, err := a.convArchive(ctx)
		return err
	}
	state := func(t *testing.T, sid, want string) {
		assert(t, want, "SELECT state FROM conv_streams WHERE session_id=?", sid)
	}
	answerRequest := func(bearer, ticket, action string) *http.Request {
		return makeRequest(bearer, "POST", "/v1/decisions/"+ticket+"/answer", `{"answer":"`+action+`","idempotencyKey":"conv-purge-`+ticket+`"}`)
	}
	answer := func(t *testing.T, bearer, ticket, action string) {
		t.Helper()
		w := send(answerRequest(bearer, ticket, action))
		mcpCheck.Equal(t, 200, w.Code, w.Body.String())
	}
	confirm := func(t *testing.T, owner, bearer string, ticket storageCleanup) {
		t.Helper()
		answer(t, bearer, ticket.ID, "confirm")
		mcpCheck.NoError(t, a.storage.executeStorageTicketAt(ctx, owner, ticket.ID, time.Now().UTC()))
		mcpCheck.Equal(t, "done", readTicket(t, owner, ticket.ID).State)
	}
	async := func(r *http.Request) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- send(r) }()
		return done
	}
	check := func(t *testing.T, done <-chan *httptest.ResponseRecorder, want int) {
		t.Helper()
		w := receiveConvPurge(t, done)
		mcpCheck.Equal(t, want, w.Code, w.Body.String())
	}
	update := func(machine string) func(context.Context, schedule.Statement) bool {
		return func(_ context.Context, s schedule.Statement) bool {
			return strings.HasPrefix(strings.TrimSpace(s.Query), "UPDATE machine_tokens") &&
				slices.ContainsFunc(s.Args, func(arg driver.NamedValue) bool { return arg.Value == machine })
		}
	}
	upload := func(token, path string, payload []byte) *http.Request {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write(payload)
		_ = z.Close()
		r := httptest.NewRequest("POST", path, &b)
		r.Header.Set("Authorization", "Bearer "+token)
		return r
	}
	uploadArchive := func(token, sid string) *http.Request {
		return upload(token, "/v1/sessions/archive?sessionId="+sid,
			[]byte(`{"type":"user","message":{"role":"user","content":"归档回归正文"}}`+"\n"))
	}
	uploadRecord := func(token, sid string, endedAt int64) *http.Request {
		record := wire.ConvRecord{Schema: wire.ConvRecordSchema, Version: wire.ConvRecordVersion, SessionID: sid,
			Vendor: "claude-code", EndedAt: endedAt, Complete: true, LastSeq: 1,
			Items: []wire.ConvItem{{ID: "first", Kind: "user", Seq: 1, Ver: 1, Text: "记录代际正文"}}}
		body, _ := json.Marshal(record)
		return upload(token, "/v1/sessions/record?sessionId="+sid, body)
	}
	files := func(t *testing.T, sid string) []string {
		keys, _, err := store.ListStorageKeys(ctx, "", "")
		mcpCheck.NoError(t, err)
		return slices.DeleteFunc(keys, func(k string) bool { return !strings.Contains(k, sid) })
	}
	saveSession := func(t *testing.T, sid, machine, actor string, resident bool) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		cleanSession(t, sid)
		mcpCheck.NoError(t, a.sessions.repo.(*mysqlSessionRepo).SaveSession(Session{ID: sid, MachineID: machine, StartedBy: actor,
			Vendor: "claude-code", Agent: "claude", StartedAt: now.Add(-time.Minute), UpdatedAt: now, EndedAt: &now}))
		if resident {
			mcpCheck.NoError(t, a.sessions.Hydrate())
		} else {
			mcpCheck.NoError(t, a.sessions.repo.ArchiveSession(sid, now))
		}
	}
	streamBodies := []string{"第一条", "第二条", "第三条"}
	openAndIngest := func(t *testing.T, machine, owner, sid, label, streamState string) {
		opened, err := a.handleConvStreamOpen(t.Context(), machine, owner, 1, wire.ConvStreamOpen{SessionID: sid, HasHistory: streamState == "backfilling"})
		mcpCheck.True(t, err == nil && opened.Code == "", opened.Code, err)
		req := wire.ConvIngest{SessionID: sid, Batch: 1, Through: 3, Hides: []wire.ConvSeqRange{{From: 4, To: 4}}}
		for n, body := range streamBodies {
			if label == "ce" {
				body = strings.Repeat("过", wire.ConvMaxItemText)
			}
			req.Items = append(req.Items, wire.ConvIngestItem{Item: wire.ConvItem{ID: fmt.Sprint(n), Seq: int64(n + 1), Ver: 1, Kind: "text", Text: body}})
		}
		req.Items[0].Paths = []string{"file"}
		if streamState == "sealed" {
			req.End = &wire.ConvIngestEnd{EndedAt: time.Now().UnixMilli(), Complete: true}
		}
		result, err := a.convStore.apply(t.Context(), machine, req)
		mcpCheck.True(t, err == nil && result.ack.Result == "ok", result.ack, err)
		wantRejected := 0
		if label == "ce" {
			wantRejected = 3
			assert(t, "0", "SELECT COUNT(*) FROM conv_items WHERE session_id=?", sid)
		}
		mcpCheck.Equal(t, wantRejected, len(result.ack.Rejected))
		if streamState == "detached" {
			mcpCheck.NoError(t, a.convStore.detach(ctx, machine, 2))
		}
	}
	seedConv := func(t *testing.T, machine, owner, actor, label, streamState string, resident bool) string {
		sid := label + "-" + suffix
		saveSession(t, sid, machine, actor, resident)
		openAndIngest(t, machine, owner, sid, label, streamState)
		return sid
	}
	fileArchive := func(t *testing.T, token, sid string) string {
		w := send(uploadArchive(token, sid))
		mcpCheck.Equal(t, 200, w.Code, w.Body.String())
		var row struct{ ID string }
		mcpCheck.NoError(t, json.Unmarshal(w.Body.Bytes(), &row))
		return row.ID
	}
	seedArchive := func(t *testing.T, machine, owner, label string) (string, string) {
		sid := seedConv(t, machine, owner, owner, label, "sealed", false)
		return sid, fileArchive(t, issue(t, machine, owner), sid)
	}
	const archiveCount = "SELECT COUNT(*) FROM session_archives WHERE session_id=?"
	itemFor := func(t *testing.T, ticket storageCleanup, sid string) storageFileItem {
		t.Helper()
		index := slices.IndexFunc(ticket.Items, func(item storageFileItem) bool { return item.Path == sid })
		mcpCheck.True(t, index >= 0, "ticket missing session", sid)
		return ticket.Items[index]
	}
	snapshotFor := func(app *App, actor, sid string) ([]wire.ConvItem, bool) {
		snap, found, _ := app.readConversation(ctx, convCaller{actor: actor}, wire.ConvSnapshotRequest{SessionID: sid, Record: true})
		return snap.Items, found
	}
	pausePut := func(t *testing.T) (<-chan struct{}, func()) {
		put, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		a.archiveStore = &convPurgePutStore{localArchiveStore: store, before: sync.OnceFunc(func() { close(put); <-resume })}
		t.Cleanup(func() { release(); a.archiveStore = store })
		return put, release
	}
	pauseAdmit := func(t *testing.T) (<-chan struct{}, func()) {
		hit, resume := make(chan struct{}), make(chan struct{})
		previous := a.accountOps
		release := sync.OnceFunc(func() { a.accountOps = previous; close(resume) })
		t.Cleanup(release)
		var gated atomic.Bool
		a.accountOps = folderTestGate{admit: func(c context.Context) (context.Context, func(), error) {
			if gated.CompareAndSwap(false, true) {
				close(hit)
				<-resume
			}
			return c, func() {}, nil
		}}
		return hit, release
	}
	probe, err := sql.Open("mysql", dsn)
	mcpCheck.NoError(t, err)
	t.Cleanup(func() { _ = probe.Close() })
	// An empty table matches any table in the test database.
	waitLock := func(t *testing.T, table, row string, finished func() bool, allowFinished ...bool) {
		t.Helper()
		wait, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		for {
			var blocked bool
			mcpCheck.NoError(t, probe.QueryRowContext(wait, `SELECT EXISTS(SELECT 1 FROM performance_schema.data_locks l
				WHERE l.LOCK_STATUS='WAITING' AND l.OBJECT_SCHEMA=DATABASE()
					AND ? IN ('', l.OBJECT_NAME) AND l.LOCK_DATA LIKE CONCAT('%', ?, '%'))`, table, row).Scan(&blocked))
			if blocked || finished() {
				mcpCheck.True(t, blocked || (len(allowFinished) > 0 && allowFinished[0]), "finished before waiting on", table)
				return
			}
		}
	}
	t.Run("H1", func(t *testing.T) {
		m, o, b := seedMachine(t, "H1")
		sid := "fresh-" + suffix
		saveSession(t, sid, m, o, false)
		token := issue(t, m, o)
		put, releasePut := pausePut(t)
		up := async(uploadArchive(token, sid))
		receiveConvPurge(t, put)
		hit, release := arm(t, false, update(m))
		remove := async(makeRequest(b, "DELETE", delPath(m), ""))
		receiveConvPurge(t, hit)
		release()
		waitLock(t, "machine_tokens", m, func() bool { return len(remove) != 0 })
		releasePut()
		check(t, up, 200)
		check(t, remove, 200)
		ticket := onlyTicket(t, o)
		item := itemFor(t, ticket, sid)
		mcpCheck.Equal(t, 3, len(item.Objects))
		confirm(t, o, b, ticket)
		mcpCheck.Equal(t, 0, len(files(t, sid)))
		request(t, b, "GET", "/v1/archives/"+item.ID, "", 404)
	})
	for _, scenario := range []string{"H2", "H3", "H4"} {
		t.Run(scenario, func(t *testing.T) {
			m, o, b := seedMachine(t, scenario)
			actor := o
			if scenario == "H3" {
				actor = "user-grantee-" + suffix
				cleanTickets(t, actor)
				a.opPassword.Grant(actor)
			}
			sid := seedConv(t, m, o, actor, "late-"+scenario, "sealed", false)
			base := "base-" + scenario + "-" + suffix
			cleanSession(t, base)
			fileArchive(t, issue(t, m, o), base)
			hit, release := arm(t, scenario == "H4", func(_ context.Context, s schedule.Statement) bool {
				if scenario == "H4" {
					return s.Source == "route:/v1/machines/:id" && s.Kind == schedule.StmtCommit
				}
				return s.Source == "route:/v1/machines/:id" && strings.HasPrefix(s.Query, "SELECT session_id FROM conv_streams WHERE machine_id IN")
			})
			done := async(makeRequest(b, "DELETE", delPath(m), ""))
			receiveConvPurge(t, hit)
			mcpCheck.NoError(t, archive())
			keys := files(t, sid)
			if scenario == "H4" {
				assert(t, "0", archiveCount, sid)
				state(t, sid, "deleted")
			}
			release()
			if scenario == "H3" {
				check(t, done, 503)
				assert(t, "0", "SELECT COUNT(*) FROM conv_streams WHERE machine_id=? AND state='frozen'", m)
				request(t, b, "DELETE", delPath(m), "", 200)
				ticket, gb := onlyTicket(t, actor), "grantee-"+suffix
				item := itemFor(t, ticket, sid)
				mcpCheck.NoError(t, archive())
				state(t, sid, "frozen")
				mcpCheck.Equal(t, 2, len(keys))
				mcpCheck.True(t, slices.Contains(item.Keys, keys[0]) && slices.Contains(item.Keys, keys[1]), item.Keys, keys)
				mcpCheck.Equal(t, 404, send(answerRequest(b, ticket.ID, "confirm")).Code)
				confirm(t, o, b, onlyTicket(t, o))
				mcpCheck.Equal(t, "previewed", readTicket(t, actor, ticket.ID).State)
				confirm(t, actor, gb, ticket)
				for _, reader := range []string{o, actor} {
					_, found := snapshotFor(a, reader, sid)
					mcpCheck.True(t, !found, reader)
				}
				assert(t, "deleted:0", "SELECT CONCAT(GROUP_CONCAT(state), ':', (SELECT COUNT(*) FROM conv_items WHERE session_id=?)) FROM conv_streams WHERE session_id=?", sid, sid)
				mcpCheck.Equal(t, 0, len(files(t, sid)))
				request(t, gb, "GET", "/v1/archives/"+item.ID, "", 404)
				return
			}
			check(t, done, 200)
			if scenario == "H2" {
				ticket := onlyTicket(t, o)
				item := itemFor(t, ticket, sid)
				mcpCheck.Equal(t, 2, len(keys))
				mcpCheck.True(t, slices.Contains(item.Keys, keys[0]) && slices.Contains(item.Keys, keys[1]), item.Keys, keys)
				confirm(t, o, b, ticket)
				_, found := snapshotFor(a, o, sid)
				mcpCheck.False(t, found)
				mcpCheck.Equal(t, 0, len(files(t, sid)))
				request(t, b, "GET", "/v1/archives/"+item.ID, "", 404)
			}
		})
	}
	t.Run("H5", func(t *testing.T) {
		m, o, b := seedMachine(t, "H5")
		sid := "nf-" + suffix
		saveSession(t, sid, m, o, true)
		token := issue(t, m, o)
		id := fileArchive(t, token, sid)
		before := files(t, sid)
		admitted, admit := pauseAdmit(t)
		recorded := async(historyUploadRequest(t, token, sid, id, "撤销后记录"))
		receiveConvPurge(t, admitted)
		hit, release := arm(t, true, update(m))
		done := async(makeRequest(b, "DELETE", delPath(m), ""))
		receiveConvPurge(t, hit)
		admit()
		check(t, recorded, 404)
		mcpCheck.Equal(t, before, files(t, sid))
		assert(t, "1", "SELECT record_state IS NULL FROM session_archives WHERE id=?", id)
		out, err := a.handleConvStreamOpen(t.Context(), m, o, 1, wire.ConvStreamOpen{SessionID: sid})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "stream_deleted", out.Code)
		assert(t, "0", "SELECT COUNT(*) FROM conv_streams WHERE session_id=?", sid)
		release()
		check(t, done, 200)
		ticket := onlyTicket(t, o)
		mcpCheck.Equal(t, id, itemFor(t, ticket, sid).ID)
		confirm(t, o, b, ticket)
		request(t, b, "GET", "/v1/archives/"+id, "", 404)
	})
	t.Run("J", func(t *testing.T) {
		m, o, b := seedMachine(t, "J")
		sid := seedConv(t, m, o, o, "j1", "sealed", true)
		body := strings.Repeat("1", 64)
		exec(t, `INSERT INTO conv_blobs(session_id,blob_id,bytes,created_at,state,writer_id,reserved_at) VALUES(?,?,1,NOW(6),'ready','',NOW(6))`, sid, body)
		mcpCheck.NoError(t, store.Put(ctx, convBlobKey(convStoredStream{ID: sid, Owner: o, Machine: m}, body, ""), []byte("a"), "text/plain"))
		mcpCheck.Equal(t, "", a.deleteSessionAs(ctx, o, sid, "", true))
		state(t, sid, "deleted")
		for range 2 {
			_, err := a.convPrune(ctx)
			mcpCheck.NoError(t, err)
		}
		assert(t, "0", "SELECT COUNT(*) FROM conv_blobs WHERE session_id=?", sid)
		assert(t, "1", "SELECT COUNT(*) FROM conv_streams WHERE session_id=? AND state='deleted'", sid)
		request(t, b, "POST", "/v1/machines/"+m+"/revoke", "", 200)
		token := issue(t, m, o)
		mcpCheck.Equal(t, 403, send(uploadArchive(token, sid)).Code)
		assert(t, "0", archiveCount, sid)
		fresh := "j2-" + suffix
		cleanSession(t, fresh)
		mcpCheck.Equal(t, 200, send(uploadArchive(token, fresh)).Code)
		assert(t, "1", archiveCount, fresh)
		late := "j3-" + suffix
		saveSession(t, late, m, o, true)
		put, releasePut := pausePut(t)
		up := async(uploadArchive(token, late))
		receiveConvPurge(t, put)
		opened, err := a.handleConvStreamOpen(t.Context(), m, o, 1, wire.ConvStreamOpen{SessionID: late})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "", opened.Code)
		mcpCheck.Equal(t, "", a.deleteSessionAs(ctx, o, late, "", true))
		state(t, late, "deleted")
		releasePut()
		check(t, up, 403)
		assert(t, "0", archiveCount, late)
		// No stream at the last check: a first open waits for the upload, and the
		// deletion waiting on that open finds the archive and keeps the conversation.
		raced := "j4-" + suffix
		saveSession(t, raced, m, o, true)
		saving, releaseSave := armWithArg(t, false, strings.Contains, "INSERT INTO session_archives", raced)
		up = async(uploadArchive(token, raced))
		receiveConvPurge(t, saving)
		opening, deleting := make(chan error, 1), make(chan string, 1)
		go func() {
			_, err := a.handleConvStreamOpen(ctx, m, o, 1, wire.ConvStreamOpen{SessionID: raced})
			opening <- err
		}()
		waitLock(t, "sessions", raced, func() bool { return len(opening) != 0 })
		go func() { deleting <- a.deleteSessionAs(ctx, o, raced, "", true) }()
		waitLock(t, "", raced, func() bool { return len(deleting) != 0 })
		releaseSave()
		check(t, up, 200)
		mcpCheck.NoError(t, receiveConvPurge(t, opening))
		mcpCheck.Equal(t, "", receiveConvPurge(t, deleting))
		state(t, raced, "sealed")
		assert(t, "1", archiveCount, raced)
	})
	t.Run("A", func(t *testing.T) {
		m, o, b := seedMachine(t, "A")
		sid, _ := seedArchive(t, m, o, "purge-inventory")
		orphan := seedConv(t, m, o, o, "a-unarchived", "sealed", false)
		ticket := preview(t, m, o, b)
		request(t, b, "DELETE", delPath(m), "", 200)
		mcpCheck.Equal(t, ticket.Items, onlyTicket(t, o).Items)
		mcpCheck.Equal(t, [2]int{1, 3}, [2]int{len(ticket.Items), len(itemFor(t, ticket, sid).Objects)})
		mcpCheck.NoError(t, archive())
		state(t, sid, "frozen")
		confirm(t, o, b, ticket)
		for _, table := range []string{"conv_items", "conv_hides", "conv_paths", "conv_archive_parts", "conv_blobs"} {
			assert(t, "0", "SELECT COUNT(*) FROM "+table+" WHERE session_id=?", sid)
		}
		mcpCheck.Equal(t, 0, len(files(t, sid)))
		assert(t, "deleted:0", "SELECT CONCAT(state, ':', (SELECT COUNT(*) FROM session_archives WHERE session_id=?)) FROM conv_streams WHERE session_id=?", orphan, orphan)
		t.Run("backfill", func(t *testing.T) {
			m, o, b := seedMachine(t, "backfill")
			sid := "unstreamed-" + suffix
			cleanSession(t, sid)
			id := fileArchive(t, issue(t, m, o), sid)
			ticket := preview(t, m, o, b)
			assert(t, "0", "SELECT COUNT(*) FROM conv_streams WHERE session_id=?", sid)
			mcpCheck.NoError(t, pg.db.QueryRowContext(fixtureCtx, "SELECT archived_at FROM session_archives WHERE id=?", id).Scan(&a.historyBackfillAt))
			defer func() { a.historyBackfillAt, a.historyBackfillID = time.Time{}, "" }()
			n, err := a.runHistoryBackfill(ctx, 1)
			mcpCheck.NoError(t, err)
			keys := files(t, sid)
			confirm(t, o, b, ticket)
			mcpCheck.Equal(t, [2]int{3, 0}, [2]int{len(keys), n})
			assert(t, "1", "SELECT record_state IS NULL FROM session_archives WHERE id=?", id)
			mcpCheck.Equal(t, 0, len(files(t, sid)))
		})
	})
	t.Run("C2", func(t *testing.T) {
		m, o, b := seedMachine(t, "C2")
		token, sids, ids := issue(t, m, o), make([]string, 101), make([]string, 101)
		for n := range sids {
			sids[n] = fmt.Sprintf("c2-%d-%s", n, suffix)
			saveSession(t, sids[n], m, o, false)
			ids[n] = fileArchive(t, token, sids[n])
		}
		slices.Sort(ids)
		var removed struct{ ArchivePurge map[string]any }
		mcpCheck.NoError(t, json.Unmarshal([]byte(request(t, b, "DELETE", delPath(m), "", 200)), &removed))
		group, _ := removed.ArchivePurge["decisionId"].(string)
		mcpCheck.Equal(t, float64(101), removed.ArchivePurge["archives"])
		assert(t, "2:2", "SELECT CONCAT(COUNT(*), ':', SUM(decision_id=?)) FROM storage_cleanup_tickets WHERE owner=?", group, o)
		var inbox struct{ Decisions []decisionView }
		mcpCheck.NoError(t, json.Unmarshal([]byte(request(t, b, "GET", "/v1/decisions?kind=storage_cleanup&status=pending", "", 200)), &inbox))
		mcpCheck.Equal(t, 1, len(inbox.Decisions))
		card := inbox.Decisions[0]
		mcpCheck.True(t, card.Kind == decisionKindStorage && card.ID == group && card.Status == decisionPending &&
			card.Storage.Group.Items == 101 && len(card.Storage.Items) == 100, card)
		var byID struct{ Decision decisionView }
		mcpCheck.NoError(t, json.Unmarshal([]byte(request(t, b, "GET", "/v1/decisions/"+group, "", 200)), &byID))
		cred := agentCredential{ID: "cred-c2", Owner: o}
		listed, err := a.agentLoopTool(ctx, cred, sessiontools.ListDecisions, json.RawMessage(`{"kind":"storage_cleanup","status":"pending"}`))
		mcpCheck.NoError(t, err)
		got, err := a.agentLoopTool(ctx, cred, sessiontools.GetDecision, json.RawMessage(`{"decisionId":"`+group+`"}`))
		mcpCheck.NoError(t, err)
		for _, read := range []any{byID.Decision, listed.(map[string]any)["decisions"].([]map[string]any)[0], got} {
			var view decisionView
			raw, _ := json.Marshal(read)
			mcpCheck.NoError(t, json.Unmarshal(raw, &view))
			mcpCheck.Equal(t, *card.Storage.Group, *view.Storage.Group)
		}
		// One stale member leaves the whole group uncovering, the last archive's own ticket included.
		hash := scalar(t, "SELECT items_hash FROM storage_cleanup_tickets WHERE id=?", group)
		exec(t, "UPDATE storage_cleanup_tickets SET items_hash='stale' WHERE id=?", group)
		fence, err := pg.db.BeginTx(fixtureCtx, nil)
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, storageFileLock(fixtureCtx, fence, o))
		covered, err := a.storage.purgeTicketCoversTx(fixtureCtx, fence, o, ids[100], map[string]bool{})
		mcpCheck.True(t, err == nil && !covered, err)
		mcpCheck.NoError(t, fence.Rollback())
		exec(t, "UPDATE storage_cleanup_tickets SET items_hash=? WHERE id=?", hash, group)
		answer(t, b, group, "confirm")
		assert(t, "purging", "SELECT state FROM session_archives WHERE id=?", ids[100])
		for _, id := range strings.Split(scalar(t, "SELECT GROUP_CONCAT(id ORDER BY id) FROM storage_cleanup_tickets WHERE decision_id=?", group), ",") {
			mcpCheck.NoError(t, a.storage.executeStorageTicketAt(ctx, o, id, time.Now().UTC()))
		}
		assert(t, "2", "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE decision_id=? AND state='done'", group)
		for n, sid := range sids {
			request(t, b, "GET", "/v1/archives/"+ids[n], "", 404)
			mcpCheck.Equal(t, 0, len(files(t, sid)))
		}
		assert(t, "0", "SELECT COUNT(*) FROM session_archives WHERE account_id=? AND state<>'purged'", o)
		answer(t, b, group, "confirm")
	})
	t.Run("C5", func(t *testing.T) {
		m, o, _ := seedMachine(t, "C5")
		_, id := seedArchive(t, m, o, "c5")
		holder, err := pg.db.BeginTx(t.Context(), nil)
		mcpCheck.NoError(t, err)
		defer func() { _ = holder.Rollback() }()
		mcpCheck.NoError(t, storageFileLock(fixtureCtx, holder, o))
		previewed := make(chan error, 3)
		for range 3 {
			go func() {
				_, err := a.storage.previewStorage(ctx, o, "user", o, "purge", []storageSelection{{Kind: "archive", ID: id}}, false)
				previewed <- err
			}()
		}
		wait, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		for waiting := 0; waiting < 3; {
			mcpCheck.NoError(t, probe.QueryRowContext(wait, `SELECT COUNT(DISTINCT l.ENGINE_TRANSACTION_ID) FROM performance_schema.data_locks l
				WHERE l.LOCK_STATUS='WAITING' AND l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME='storage_file_keys'
					AND l.INDEX_NAME='PRIMARY' AND l.LOCK_DATA LIKE CONCAT('%', ?, '%')`, o).Scan(&waiting))
		}
		mcpCheck.NoError(t, holder.Commit())
		for range 3 {
			mcpCheck.NoError(t, receiveConvPurge(t, previewed))
		}
		assert(t, "3", "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=?", o)
	})
	t.Run("M", func(t *testing.T) {
		ma, o, b := seedMachine(t, "M")
		mb := "into-" + ma
		register(t, mb, o)
		cleanup(t, "DELETE FROM machine_id_aliases WHERE old_id=?", ma)
		first := seedConv(t, ma, o, o, "ma1", "sealed", true)
		last := seedConv(t, ma, o, o, "ma3", "sealed", true)
		fileArchive(t, issue(t, ma, o), first)
		var previewResult machineMergePreview
		path := "/v1/machines/" + ma
		mcpCheck.NoError(t, json.Unmarshal([]byte(request(t, b, "GET", path+"/merge-preview?into="+mb, "", 200)), &previewResult))
		request(t, b, "POST", path+"/merge", fmt.Sprintf(`{"into":%q,"previewHash":%q,"idemKey":"merge-bnd"}`, mb, previewResult.PreviewHash), 200)
		targetToken := issue(t, mb, o)
		id := fileArchive(t, targetToken, last)
		assert(t, ma, "SELECT machine_id FROM session_archives WHERE id=?", id)
		if !t.Run("M2", func(t *testing.T) {
			request(t, b, "DELETE", delPath(ma), "", 404)
			_, err := a.authn.Verify(targetToken)
			mcpCheck.NoError(t, err)
			assert(t, "0", "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=?", o)
			for _, sid := range []string{first, last} {
				state(t, sid, "sealed")
				assert(t, "3", "SELECT COUNT(*) FROM conv_items WHERE session_id=?", sid)
			}
		}) {
			return
		}
		ticket := preview(t, mb, o, b)
		mcpCheck.Equal(t, 2, len(ticket.Items))
		confirm(t, o, b, ticket)
		for _, sid := range []string{first, last} {
			request(t, b, "GET", "/v1/archives/"+itemFor(t, ticket, sid).ID, "", 404)
			mcpCheck.Equal(t, 0, len(files(t, sid)))
		}
	})
	checkItems := func(t *testing.T, app *App, actor, sid string) {
		t.Helper()
		items, found := snapshotFor(app, actor, sid)
		mcpCheck.True(t, found, sid)
		mcpCheck.True(t, slices.EqualFunc(items, streamBodies,
			func(item wire.ConvItem, body string) bool { return item.Text == body }), sid, items)
	}
	checkKeptArchive := func(t *testing.T, sid, owner string) {
		t.Helper()
		assert(t, "1", "SELECT COUNT(*) FROM session_archives WHERE session_id=? AND account_id=? AND state='active' AND record_state='pending' AND record_at IS NOT NULL", sid, owner)
	}
	t.Run("D", func(t *testing.T) {
		m, o, b := seedMachine(t, "keep")
		cl := seedConv(t, m, o, o, "cl", "live", true)
		ca := seedConv(t, m, o, o, "ca", "live", false)
		cs := seedConv(t, m, o, o, "cs", "sealed", false)
		cd := seedConv(t, m, o, o, "cd", "detached", false)
		ce := seedConv(t, m, o, o, "ce", "live", false)
		ct := seedConv(t, m, o, o, "ct", "sealed", true)
		cb := seedConv(t, m, o, o, "cb", "backfilling", true)
		token := issue(t, m, o)
		fileArchive(t, token, cb)
		mcpCheck.Equal(t, 200, send(historyUploadRequest(t, token, ct, "", "仅记录")).Code)
		var trashID string
		mcpCheck.NoError(t, pg.db.QueryRowContext(fixtureCtx, "SELECT id FROM session_archives WHERE session_id=?", ct).Scan(&trashID))
		selections := []storageSelection{{Kind: "archive", ID: trashID}}
		trash, err := a.storage.previewStorage(ctx, o, "user", o, "trash", selections, false)
		mcpCheck.NoError(t, err)
		answer(t, b, trash.ID, "confirm")
		sealed, err := a.convStore.stream(ctx, cs)
		mcpCheck.NoError(t, err)
		request(t, b, "DELETE", "/v1/machines/"+m, "", 200)
		for _, sid := range []string{cs, cl, ca, cd} {
			checkKeptArchive(t, sid, o)
			state(t, sid, "sealed")
		}
		state(t, cb, "sealed")
		for _, sid := range []string{cl, cd, cb} {
			assert(t, "false", "SELECT JSON_EXTRACT(meta_json,'$.complete') FROM conv_streams WHERE session_id=?", sid)
		}
		state(t, ce, "deleted")
		assert(t, "0", archiveCount, ce)
		assert(t, "trashed", "SELECT state FROM session_archives WHERE id=? AND session_id=?", trashID, ct)
		_, err = a.storage.restoreStorage(ctx, o, "restore-ct", selections)
		mcpCheck.NoError(t, err)
		checkItems(t, a, o, ct)
		after, err := a.convStore.stream(ctx, cs)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, [2]any{sealed.EndedAt, sealed.Meta.Complete}, [2]any{after.EndedAt, after.Meta.Complete})
		checkItems(t, a, o, cs)
		var keptID string
		mcpCheck.NoError(t, pg.db.QueryRowContext(fixtureCtx, "SELECT id FROM session_archives WHERE session_id=?", cl).Scan(&keptID))
		for range 10 {
			mcpCheck.NoError(t, archive())
		}
		state(t, cl, "archived")
		assert(t, "ready", "SELECT record_state FROM session_archives WHERE id=?", keptID)
		assert(t, "1", archiveCount, cl)
		checkItems(t, a, o, cl)
	})
	t.Run("GS", func(t *testing.T) {
		m, o, b := seedMachine(t, "GS")
		g, gb := "user-gs-grantee-"+suffix, "gs-grantee-"+suffix
		first := seedConv(t, m, o, g, "g1", "live", true)
		second := seedConv(t, m, o, g, "g2", "live", true)
		token := issue(t, m, o)
		id := fileArchive(t, token, first)
		mcpCheck.Equal(t, 200, send(historyUploadRequest(t, token, first, id, "授权发起人")).Code)
		mcpCheck.Equal(t, "", a.deleteSessionAs(ctx, o, first, "", true))
		for _, sid := range []string{first, second} {
			if sid == second {
				request(t, b, "DELETE", "/v1/machines/"+m, "", 200)
			}
			assert(t, "1", archiveCount, sid)
			assert(t, g+":pending", "SELECT CONCAT(account_id,':',record_state) FROM session_archives WHERE session_id=?", sid)
			mcpCheck.True(t, strings.Contains(request(t, gb, "GET", "/v1/archives", "", 200), sid))
			checkItems(t, a, g, sid)
		}
	})
	t.Run("D2", func(t *testing.T) {
		m, o, b := seedMachine(t, "D2")
		hot := seedConv(t, m, o, o, "d2", "live", true)
		cold := seedConv(t, m, o, o, "d2a", "live", false)
		file := seedConv(t, m, o, o, "d2b", "backfilling", true)
		token := issue(t, m, o)
		fileArchive(t, token, file)
		first := "d2c-" + suffix
		saveSession(t, first, m, o, true)
		opened, err := a.handleConvStreamOpen(t.Context(), m, o, 1, wire.ConvStreamOpen{SessionID: first})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "", opened.Code)
		var p machineRemovalPreview
		path := "/v1/machines/" + m
		mcpCheck.NoError(t, json.Unmarshal([]byte(request(t, b, "GET", path+"/removal-preview", "", 200)), &p))
		mcpCheck.False(t, p.Machine.Online)
		path += "?previewHash=" + url.QueryEscape(p.PreviewHash) + "&idemKey=offline-keep"
		lock, err := pg.db.BeginTx(t.Context(), nil)
		mcpCheck.NoError(t, err)
		defer func() { _ = lock.Rollback() }()
		_, err = lockConvStream(fixtureCtx, lock, hot)
		mcpCheck.NoError(t, err)
		wait, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		w := send(makeRequest(b, "DELETE", path, "").WithContext(wait))
		cancel()
		mcpCheck.Equal(t, 503, w.Code, w.Body.String())
		mcpCheck.NoError(t, lock.Rollback())
		_, err = a.authn.Verify(token)
		mcpCheck.NoError(t, err)
		assert(t, "1", "SELECT COUNT(*) FROM machines WHERE id=?", m)
		assert(t, "0", archiveCount, hot)
		state(t, hot, "live")
		batch, releaseBatch := armWithArg(t, true, strings.HasPrefix, "INSERT INTO conv_items", first)
		ingested := make(chan error, 1)
		go func() {
			_, err := a.convStore.apply(t.Context(), m, wire.ConvIngest{SessionID: first, Batch: 1, Through: 1,
				Items: []wire.ConvIngestItem{{Item: wire.ConvItem{ID: "0", Seq: 1, Ver: 1, Kind: "text", Text: "首批正文"}}}})
			ingested <- err
		}()
		receiveConvPurge(t, batch)
		streams, releaseStreams := arm(t, false, func(_ context.Context, s schedule.Statement) bool {
			return s.Source == "route:/v1/machines/:id" && strings.Contains(s.Query, "AND state IN ('live','backfilling','sealed','detached')")
		})
		done := async(makeRequest(b, "DELETE", path, ""))
		receiveConvPurge(t, streams)
		hit, release := arm(t, true, func(_ context.Context, s schedule.Statement) bool {
			return s.Source == "route:/v1/machines/:id" && s.Kind == schedule.StmtCommit
		})
		releaseBatch()
		mcpCheck.NoError(t, receiveConvPurge(t, ingested))
		releaseStreams()
		receiveConvPurge(t, hit)
		reopened := newApp()
		for _, sid := range []string{hot, cold, file} {
			state(t, sid, "sealed")
			checkItems(t, reopened, o, sid)
		}
		for _, sid := range []string{hot, cold, first} {
			checkKeptArchive(t, sid, o)
		}
		release()
		check(t, done, 200)
		items, found := snapshotFor(a, o, first)
		mcpCheck.True(t, found && len(items) == 1 && items[0].Text == "首批正文", items)
	})
	t.Run("R", func(t *testing.T) {
		m, o, b := seedMachine(t, "R")
		sid := seedConv(t, m, o, o, "r1", "sealed", true)
		token := issue(t, m, o)
		mcpCheck.Equal(t, 200, send(uploadRecord(token, sid, 1000)).Code)
		before := files(t, sid)
		hit, release := pauseAdmit(t)
		done := async(uploadRecord(token, sid, 2000))
		receiveConvPurge(t, hit)
		mcpCheck.Equal(t, "", a.deleteSessionAs(ctx, o, sid, "", true))
		release()
		check(t, done, 404)
		assert(t, "1", archiveCount, sid)
		mcpCheck.Equal(t, before, files(t, sid))
		var locks []string
		recordLocks := func(_ context.Context, s schedule.Statement) bool {
			if s.Source != "route:/v1/sessions/record" {
				return false
			}
			if strings.HasSuffix(s.Query, " FOR SHARE") || strings.HasSuffix(s.Query, " FOR UPDATE") {
				locks = append(locks, strings.Fields(s.Query[strings.Index(s.Query, " FROM ")+6:])[0])
			}
			return strings.HasPrefix(s.Query, "SELECT state FROM conv_streams WHERE session_id=? FOR SHARE")
		}
		reclaim := seedConv(t, m, o, o, "r-reclaim", "sealed", true)
		writing, releaseWrite := arm(t, true, recordLocks)
		recorded := async(uploadRecord(token, reclaim, 1000))
		receiveConvPurge(t, writing)
		mcpCheck.NoError(t, a.sessions.repo.ArchiveSession(reclaim, time.Now().UTC()))
		reclaimed := make(chan error, 1)
		go func() { _, err := a.sessions.repo.DeleteArchivedSessionIfUnreferenced(reclaim); reclaimed <- err }()
		waitLock(t, "conv_streams", reclaim, func() bool { return len(reclaimed) != 0 })
		releaseWrite()
		check(t, recorded, 200)
		mcpCheck.NoError(t, receiveConvPurge(t, reclaimed))
		assert(t, "1", archiveCount, reclaim)
		// An open arriving while reclamation holds the stream, with and without a stream row.
		for _, label := range []string{"r-tomb", "r-first"} {
			gone := label + "-" + suffix
			if label == "r-tomb" {
				seedConv(t, m, o, o, label, "sealed", true)
			} else {
				saveSession(t, gone, m, o, true)
			}
			mcpCheck.NoError(t, a.sessions.repo.ArchiveSession(gone, time.Now().UTC()))
			held, releaseHeld := armWithArg(t, true, strings.HasPrefix, "SELECT session_id FROM conv_streams WHERE session_id=? FOR UPDATE", gone)
			reclaimed, opened := make(chan error, 1), make(chan error, 1)
			go func() { _, err := a.sessions.repo.DeleteArchivedSessionIfUnreferenced(gone); reclaimed <- err }()
			receiveConvPurge(t, held)
			var out wire.ConvStreamState
			go func() {
				var err error
				out, err = a.handleConvStreamOpen(ctx, m, o, 1, wire.ConvStreamOpen{SessionID: gone})
				opened <- err
			}()
			waitLock(t, "conv_streams", map[string]string{"r-tomb": gone}[label], func() bool { return len(opened) != 0 })
			releaseHeld()
			mcpCheck.NoError(t, receiveConvPurge(t, reclaimed))
			err := receiveConvPurge(t, opened)
			assert(t, "0", "SELECT COUNT(*) FROM sessions WHERE id=?", gone)
			if label == "r-tomb" {
				mcpCheck.NoError(t, err)
				mcpCheck.Equal(t, "stream_deleted", out.Code)
			} else {
				mcpCheck.Equal(t, "session_unknown", fmt.Sprint(err))
				assert(t, "0", "SELECT COUNT(*) FROM conv_streams WHERE session_id=?", gone)
			}
		}
		file := seedConv(t, m, o, o, "r-file", "sealed", true)
		id := fileArchive(t, token, file)
		locks = nil
		writing, releaseWrite = arm(t, true, recordLocks)
		native := async(historyUploadRequest(t, token, file, id, "并发更新"))
		receiveConvPurge(t, writing)
		mcpCheck.Equal(t, []string{"machine_tokens", "conv_streams"}, locks)
		clearing := async(makeRequest(b, "DELETE", delPath(m), ""))
		waitLock(t, "machine_tokens", m, func() bool { return len(clearing) != 0 })
		releaseWrite()
		check(t, native, 200)
		check(t, clearing, 200)
	})
	for _, label := range []string{"B", "C", "E", "G", "T", "refs", "reject"} {
		t.Run(label, func(t *testing.T) {
			m, o, b := seedMachine(t, label)
			sid, id := seedArchive(t, m, o, label)
			key := files(t, sid)[0]
			// A purge preview that would not run leaves the archive for a new ticket.
			if label == "T" || label == "refs" || label == "reject" {
				archived := []storageSelection{{Kind: "archive", ID: id}}
				selected, task, doc := archived, "task-"+label+suffix, "报告/附件.md"
				if label == "T" {
					trash, err := a.storage.previewStorage(ctx, o, "user", o, "trash", archived, false)
					mcpCheck.NoError(t, err)
					answer(t, b, trash.ID, "confirm")
					selected = []storageSelection{{Kind: "trash", ID: id}}
				}
				if label == "refs" {
					content := "附件正文"
					exec(t, "INSERT INTO agent_tasks(id,owner,created_at,updated_at) VALUES(?,?,NOW(6),NOW(6))", task, o)
					exec(t, "INSERT INTO agent_task_docs(task_id,path,version,owner,sha256,size,content,created_at) VALUES(?,?,1,?,SHA2(?,256),?,?,NOW(6))", task, doc, o, content, len(content), content)
					for _, table := range []string{"agent_tasks", "agent_task_docs", "action_file_refs"} {
						cleanup(t, "DELETE FROM "+table+" WHERE "+map[bool]string{true: "id", false: "task_id"}[table == "agent_tasks"]+"=?", task)
					}
					mcpCheck.NoError(t, a.storage.backfillStorageTaskRefs(ctx, o, task))
					selected = append(archived, storageSelection{Kind: "action_file", ActionID: task, Path: doc})
				}
				stale, err := a.storage.previewStorage(ctx, o, "user", o, "purge", selected, false)
				mcpCheck.NoError(t, err)
				switch label {
				case "T":
					_, err = a.storage.restoreStorage(ctx, o, "restore-"+id, archived)
					mcpCheck.NoError(t, err)
				case "refs":
					exec(t, "INSERT INTO action_file_refs(owner,task_id,target_path,target_version,source_kind,source_id,created_at) VALUES(?,?,?,0,'lane_report','J',UTC_TIMESTAMP(6))", o, task, doc)
				}
				if label == "reject" {
					listed, release := arm(t, true, func(_ context.Context, s schedule.Statement) bool {
						return s.Source == "route:/v1/machines/:id" && strings.Contains(s.Query, "JSON_OBJECT('kind','archive','id',?)) ORDER BY t.id")
					})
					done := async(makeRequest(b, "DELETE", delPath(m), ""))
					receiveConvPurge(t, listed)
					answer(t, b, stale.ID, "reject")
					release()
					check(t, done, 200)
				} else {
					request(t, b, "DELETE", delPath(m), "", 200)
				}
				var fresh string
				mcpCheck.NoError(t, pg.db.QueryRowContext(fixtureCtx, `SELECT id FROM storage_cleanup_tickets WHERE owner=? AND mode='purge' AND id<>?
					AND JSON_CONTAINS(items,JSON_OBJECT('kind','archive','id',?))`, o, stale.ID, id).Scan(&fresh))
				confirm(t, o, b, readTicket(t, o, fresh))
				mcpCheck.Equal(t, 0, len(files(t, sid)))
				return
			}
			if label == "E" {
				data, err := store.Get(ctx, key)
				mcpCheck.NoError(t, err)
				mcpCheck.NoError(t, store.Delete(ctx, key))
				request(t, b, "DELETE", delPath(m), "", 503)
				assert(t, "0", "SELECT COUNT(*) FROM storage_cleanup_tickets WHERE owner=?", o)
				state(t, sid, "sealed")
				assert(t, "1", "SELECT COUNT(*) FROM machines WHERE id=?", m)
				mcpCheck.NoError(t, store.Put(ctx, key, data, "application/octet-stream"))
				preview(t, m, o, b)
				return
			}
			ticket := preview(t, m, o, b)
			switch label {
			case "B":
				answer(t, b, ticket.ID, "reject")
			case "C":
				exec(t, "UPDATE storage_cleanup_tickets SET expires_at=DATE_SUB(UTC_TIMESTAMP(6),INTERVAL 1 SECOND) WHERE id=?", ticket.ID)
			case "G":
				answer(t, b, ticket.ID, "confirm")
				mcpCheck.NoError(t, store.Delete(ctx, key))
				mcpCheck.NoError(t, store.Put(ctx, key+"/keep", []byte("blocked"), "text/plain"))
				now := time.Now().UTC()
				for range storageCleanupMaxAttempts {
					mcpCheck.NoError(t, a.storage.executeStorageTicketAt(ctx, o, ticket.ID, now))
					now = now.Add(storageCleanupRetryDelay(storageCleanupMaxAttempts) + time.Second)
				}
				mcpCheck.Equal(t, "failed", readTicket(t, o, ticket.ID).State)
			}
			mcpCheck.NoError(t, archive())
			if label == "G" {
				state(t, sid, "frozen")
			} else {
				state(t, sid, "archived")
			}
		})
	}
	rows := func(t *testing.T, table, sid string) string {
		return scalar(t, "SELECT COUNT(*) FROM "+table+" WHERE session_id=?", sid)
	}
	stageRows := func(t *testing.T, stage string) [3]string {
		return [3]string{rows(t, "conv_streams", stage), rows(t, "conv_items", stage), rows(t, "conv_paths", stage)}
	}
	seedV1 := func(t *testing.T, machine, owner, sid string, archivedAt time.Time) (string, SessionArchive) {
		if sid == "" {
			sid = "legacy-" + uuid.NewString()
			saveSession(t, sid, machine, owner, false)
		}
		row := SessionArchive{ID: uuid.NewString(), SessionID: sid, AccountID: owner, MachineID: machine, Vendor: "claude-code",
			Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: archivedAt}
		cleanSession(t, v1cStagingID(row.ID))
		mcpCheck.NoError(t, a.archiveRepo.Save(ctx, row))
		rec := wire.ConvRecord{Schema: wire.ConvRecordSchema, Version: 1, SessionID: sid, MachineID: machine, Vendor: row.Vendor,
			StartedAt: archivedAt.Add(-time.Minute).UnixMilli(), EndedAt: archivedAt.UnixMilli(), Complete: true, LastSeq: 3,
			Source: wire.ConvRecordSourceNative, Outcome: wire.ConvRecordOutcome{Code: "ok"}, Counts: wire.ConvRecordCounts{Messages: 3},
			Items: []wire.ConvItem{{ID: "one", Seq: 1, Ver: 1, Kind: "user", Text: "旧记录第一条", Attachments: []wire.ConvAttachment{{Path: "/tmp/old.txt"}}},
				{ID: "two", Seq: 2, Ver: 1, Kind: "text", Text: "旧记录第二条"}, {ID: "three", Seq: 3, Ver: 1, Kind: "text", Text: "旧记录第三条"}}}
		digest, err := a.putSessionRecord(ctx, row, rec)
		mcpCheck.NoError(t, err)
		mcpCheck.NoError(t, a.archiveRepo.(archiveRecordStore).SetArchiveRecord(ctx, row, ArchiveRecordState{
			State: "ready", Source: rec.Source, Version: 1, Items: 3, Digest: digest, At: archivedAt}))
		return sid, row
	}
	due := func(t *testing.T, id string) {
		exec(t, "UPDATE session_archives SET record_at=NOW(6)-INTERVAL 1 HOUR WHERE id=?", id)
	}
	runV1 := func(t *testing.T, retry ...string) {
		t.Helper()
		for _, id := range retry {
			due(t, id)
		}
		_, err := a.convertConvV1(ctx)
		mcpCheck.NoError(t, err)
	}
	resetV1 := func(t *testing.T) {
		a.convV1.after = ""
		t.Cleanup(func() { a.convV1.beforeSwitch = nil })
	}
	type taskResult struct {
		outcome schedule.Outcome
		err     error
	}
	startTask := func(t *testing.T, release func(), run schedule.RunFunc) <-chan taskResult {
		done, stopped := make(chan taskResult, 1), make(chan struct{})
		go func() { defer close(stopped); outcome, err := run(ctx); done <- taskResult{outcome, err} }()
		t.Cleanup(func() { release(); <-stopped })
		return done
	}
	previewV1 := func(t *testing.T, owner, id string) storageCleanup {
		ticket, err := a.storage.previewStorage(ctx, owner, "user", owner, "purge", []storageSelection{{Kind: "archive", ID: id}}, false)
		mcpCheck.NoError(t, err)
		return ticket
	}
	const recordFailure = "SELECT COALESCE(record_failure,'') FROM session_archives WHERE id=?"
	const rowState = "SELECT state FROM session_archives WHERE id=?"
	const streamState = "SELECT COALESCE((SELECT state FROM conv_streams WHERE session_id=?),'')"
	emptyStage := [3]string{"0", "0", "0"}
	t.Run("V1", func(t *testing.T) {
		resetV1(t)
		m, o, b := seedMachine(t, "V1")
		now := time.Now().UTC()
		sid, row := seedV1(t, m, o, "", now)
		ticket := preview(t, m, o, b)
		runV1(t)
		failure := scalar(t, recordFailure, row.ID)
		counts := [3]string{rows(t, "conv_streams", sid), rows(t, "conv_streams", v1cStagingID(row.ID)), rows(t, "conv_archive_parts", sid)}
		w := send(answerRequest(b, ticket.ID, "confirm"))
		executionErr := a.storage.executeStorageTicketAt(ctx, o, ticket.ID, time.Now().UTC())
		finished, remaining := readTicket(t, o, ticket.ID).State, files(t, sid)
		missing := send(makeRequest(b, "GET", "/v1/archives/"+row.ID, "")).Code
		mcpCheck.Equal(t, 200, w.Code, w.Body.String())
		mcpCheck.NoError(t, executionErr)
		mcpCheck.Equal(t, [2]string{"done", "v1c_refused"}, [2]string{finished, failure})
		mcpCheck.Equal(t, emptyStage, counts)
		mcpCheck.Equal(t, [2]int{0, 404}, [2]int{len(remaining), missing})
		s2, old := seedV1(t, m, o, "", now.Add(-time.Hour))
		_, current := seedV1(t, m, o, s2, now)
		p := previewV1(t, o, old.ID)
		runV1(t)
		blocked, before := scalar(t, recordFailure, current.ID), rows(t, "conv_streams", s2)
		confirm(t, o, b, p)
		exec(t, "UPDATE storage_cleanup_tickets SET state='partially_failed' WHERE id=?", p.ID)
		runV1(t, current.ID)
		after, stage := scalar(t, streamState, s2), rows(t, "conv_streams", v1cStagingID(current.ID))
		mcpCheck.Equal(t, [2]string{"v1c_refused", "0"}, [2]string{blocked, before})
		mcpCheck.True(t, (after == "sealed" || after == "archived") && stage == "0", after, stage)
		s3, old := seedV1(t, m, o, "", now.Add(-time.Hour))
		seedV1(t, m, o, s3, now)
		p = previewV1(t, o, old.ID)
		answer(t, b, p.ID, "confirm")
		exec(t, "UPDATE session_archives SET state='purging' WHERE id=?", old.ID)
		job, err := json.Marshal([]storageCleanupResult{{Kind: "archive", ID: old.ID, Path: s3, State: "failed",
			Attempts: storageCleanupMaxAttempts, Exhausted: true, Error: "storage_delete_failed"}})
		mcpCheck.NoError(t, err)
		exec(t, "UPDATE storage_cleanup_tickets SET state='failed',updated_at='9999-01-01',job=? WHERE id=?", job, p.ID)
		runV1(t)
		stream, archiveStatus, ticketStatus := scalar(t, streamState, s3), scalar(t, rowState, old.ID), readTicket(t, o, p.ID).State
		mcpCheck.True(t, stream == "sealed" || stream == "archived", stream)
		mcpCheck.Equal(t, [2]string{"purging", "failed"}, [2]string{archiveStatus, ticketStatus})
	})
	t.Run("V9", func(t *testing.T) {
		resetV1(t)
		original := convV1SwitchLockWait
		convV1SwitchLockWait = 30
		t.Cleanup(func() { convV1SwitchLockWait = original })
		priorLog := a.log
		core, logs := observer.New(zap.WarnLevel)
		a.log = zap.New(core)
		t.Cleanup(func() { a.log = priorLog })
		m, o, b := seedMachine(t, "V9")
		sid, row := seedV1(t, m, o, "", time.Now().UTC())
		hit, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		a.convV1.beforeSwitch = func() error { close(hit); <-resume; return nil }
		converted := startTask(t, release, a.convertConvV1)
		receiveConvPurge(t, hit)
		openAndIngest(t, m, o, sid, "", "live")
		locked, unlock := armWithArg(t, true, strings.Contains, "FROM conv_streams WHERE session_id=? FOR UPDATE", sid)
		removed := async(makeRequest(b, "DELETE", "/v1/machines/"+m, ""))
		receiveConvPurge(t, locked)
		release()
		waitLock(t, "conv_streams", sid, func() bool { return len(converted) != 0 })
		unlock()
		w, conversion := receiveConvPurge(t, removed), receiveConvPurge(t, converted)
		entries := logs.FilterField(zap.String("archive", row.ID)).All()
		realState, realCount := scalar(t, streamState, sid), rows(t, "conv_items", sid)
		stage, hidden := stageRows(t, v1cStagingID(row.ID)), rows(t, "conv_hides", v1cStagingID(row.ID))
		items, found := snapshotFor(a, o, sid)
		archives, recordState := scalar(t, archiveCount, sid), scalar(t, "SELECT record_state FROM session_archives WHERE id=?", row.ID)
		mcpCheck.True(t, len(entries) == 1 && entries[0].ContextMap()["code"] == "v1c_stream_exists", entries)
		mcpCheck.Equal(t, 200, w.Code, w.Body.String())
		mcpCheck.NoError(t, conversion.err)
		mcpCheck.Equal(t, [2]string{"sealed", "3"}, [2]string{realState, realCount})
		mcpCheck.True(t, found && slices.EqualFunc(items, streamBodies, func(item wire.ConvItem, body string) bool { return item.Text == body }), items)
		mcpCheck.True(t, stage == emptyStage && hidden == "0", stage, hidden)
		mcpCheck.Equal(t, [2]string{"1", "pending"}, [2]string{archives, recordState})

		a.convV1.beforeSwitch = nil
		m, o, b = seedMachine(t, "V9b")
		_, row = seedV1(t, m, o, "", time.Now().UTC())
		stageID := v1cStagingID(row.ID)
		ticket := previewV1(t, o, row.ID)
		inserting, release := armWithArg(t, false, strings.HasPrefix, "INSERT INTO conv_streams", stageID)
		converted = startTask(t, release, a.convertConvV1)
		receiveConvPurge(t, inserting)
		check(t, async(answerRequest(b, ticket.ID, "confirm").WithContext(t.Context())), 200)
		executed := startTask(t, release, func(ctx context.Context) (schedule.Outcome, error) {
			return schedule.Idle, a.storage.executeStorageTicketAt(ctx, o, ticket.ID, time.Now().UTC())
		})
		waitLock(t, "session_archives", row.ID, func() bool { return len(executed) != 0 }, true)
		release()
		execution, conversion := receiveConvPurge(t, executed), receiveConvPurge(t, converted)
		finished, archived := readTicket(t, o, ticket.ID).State, scalar(t, rowState, row.ID)
		entries, stage = logs.FilterField(zap.String("archive", row.ID)).All(), stageRows(t, stageID)
		mcpCheck.True(t, execution.err == nil && finished == "done" && archived == "purged", execution.err, finished, archived)
		mcpCheck.True(t, len(entries) == 1 && entries[0].ContextMap()["code"] == "v1c_refused", entries)
		mcpCheck.True(t, stage == emptyStage && conversion.err == nil, stage, conversion.err)
	})
	t.Run("V10", func(t *testing.T) {
		resetV1(t)
		m, o, b := seedMachine(t, "V10")
		_, row := seedV1(t, m, o, "", time.Now().UTC())
		stage := v1cStagingID(row.ID)
		a.convV1.beforeSwitch = func() error { return errors.New("interrupted after staging") }
		runV1(t)
		initial := stageRows(t, stage)
		mcpCheck.True(t, initial[1] == "3" && initial[2] != "0", initial)
		off := newApp()
		off.cfg.SessionArchiveEnable, off.archiveStore = false, &noopArchiveStore{}
		archiveTasks := slices.DeleteFunc(newRelaySchedule(off, nil).Snapshot(), func(spec schedule.SpecView) bool {
			return spec.Name != "conv.archive" && spec.Name != "conv.v1.convert" && spec.Name != "conv.prune"
		})
		const ageStage = "UPDATE conv_streams SET updated_at=NOW(6)-INTERVAL 2 HOUR WHERE session_id=?"
		exec(t, ageStage, stage)
		_, err := off.convPrune(ctx)
		removed := stageRows(t, stage)
		mcpCheck.Equal(t, emptyStage, removed)
		mcpCheck.True(t, len(archiveTasks) == 1 && archiveTasks[0].Name == "conv.prune" && err == nil, archiveTasks, err)
		runV1(t, row.ID)
		exec(t, ageStage, stage)
		selected, release := arm(t, true, func(_ context.Context, s schedule.Statement) bool {
			return strings.HasPrefix(s.Query, "SELECT session_id FROM conv_streams WHERE session_id LIKE")
		})
		pruned := startTask(t, release, off.convPrune)
		receiveConvPurge(t, selected)
		runV1(t, row.ID)
		release()
		result := receiveConvPurge(t, pruned)
		items, fresh := rows(t, "conv_items", stage), scalar(t, "SELECT updated_at>=NOW(6)-INTERVAL 1 HOUR FROM conv_streams WHERE session_id=?", stage)
		mcpCheck.True(t, result.err == nil && items == "3" && fresh == "1", items, fresh, result.err)
		first, second := "v1c:"+suffix+"-a", "v1c:"+suffix+"-b"
		for _, id := range []string{first, second} {
			cleanSession(t, id)
			exec(t, "INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,through_seq,max_seq,ended_at,updated_at) VALUES(?,?,?,'claude-code','converting',1,1,NOW(6),NOW(6)-INTERVAL 2 HOUR)", id, o, "reap-"+suffix)
			exec(t, `INSERT INTO conv_items(session_id,seq,gen,id_hash,ver,kind,src_file,src_pos,nav_off,nav_json,body_hash,body)
				SELECT ?,seq,gen,id_hash,ver,kind,src_file,src_pos,nav_off,nav_json,body_hash,body FROM conv_items WHERE session_id=? AND seq=1`, id, stage)
		}
		due(t, row.ID)
		ticket := preview(t, m, o, b)
		before := rows(t, "conv_streams", stage)
		runV1(t, row.ID)
		written := rows(t, "conv_items", stage)
		answer(t, b, ticket.ID, "confirm")
		err = a.storage.executeStorageTicketAt(ctx, o, ticket.ID, time.Now().UTC())
		finished, after := readTicket(t, o, ticket.ID).State, stageRows(t, stage)
		mcpCheck.Equal(t, [2]string{"0", "3"}, [2]string{before, written})
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, [4]string{"done", "0", "0", "0"}, [4]string{finished, after[0], after[1], after[2]})
		original := convV1StageReapWork
		convV1StageReapWork = 200 * time.Millisecond
		t.Cleanup(func() { convV1StageReapWork = original })
		deleted, release := armWithArg(t, true, strings.HasPrefix, "DELETE FROM conv_streams", first)
		pruned = startTask(t, release, off.convPrune)
		receiveConvPurge(t, deleted)
		time.Sleep(250 * time.Millisecond)
		release()
		result = receiveConvPurge(t, pruned)
		remaining := [2]string{rows(t, "conv_streams", first), rows(t, "conv_streams", second)}
		mcpCheck.True(t, result.err == nil && result.outcome == schedule.Worked, result)
		mcpCheck.Equal(t, [2]string{"0", "1"}, remaining)
	})
}

func receiveConvPurge[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for purge")
		var zero T
		return zero
	}
}

type convPurgePutStore struct {
	*localArchiveStore
	before func()
}

func (s *convPurgePutStore) Put(ctx context.Context, key string, data []byte, contentType string) error {
	s.before()
	return s.localArchiveStore.Put(ctx, key, data, contentType)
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
	for _, storeOff := range []bool{false, true} {
		relay := newTestApp()
		relay.convStore = newMemConvStore()
		const machine, sid = "m-waits", "legacy-page"
		seedOwnedMachine(relay, "userA", machine, "")
		seedTUISession(t, relay, machine, sid, "codex")
		seedConvStoreItems(t, relay, sid, 1)
		relay.cfg.ConvStoreOff = storeOff
		socket := openDaemonWS(t, relay, machine)
		log := startDaemonFrameLog(socket)
		caps := map[bool][]string{true: {"conv.store.v1", wire.CapMenuApprovalV1}}
		agents := []wire.AgentInfo{{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{Supported: true}}}
		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Agents: agents, Caps: caps[storeOff], RunningSessions: []string{sid}}))
		isType := func(typ wire.Type) func(wire.Frame) bool { return func(f wire.Frame) bool { return f.Type == typ } }
		var ack wire.HelloAck
		mcpCheck.NoError(t, log.wait(t, isType(wire.TypeHelloAck), 3*time.Second).Decode(&ack))
		mcpCheck.False(t, slices.Contains(ack.Caps, "conv.store.v1"))
		mcpCheck.True(t, slices.Contains(ack.Caps, wire.CapMenuApprovalV1), "relay declares approval marks")
		mcpCheck.Equal(t, storeOff, relay.hub.DaemonSupportsMenuApproval(machine))
		waitFor(t, func() bool {
			stream, err := relay.convStore.stream(t.Context(), sid)
			return err == nil && stream.State == "detached"
		}, "legacy hello did not detach the stored stream")
		for _, before := range []int64{0, 5} {
			web := fakeWebConn("userA", false)
			request := wire.ConvSnapshotRequest{SessionID: sid, Limit: 4, BeforeSeq: before, RequestID: fmt.Sprint(before)}
			relay.handleWebCommandCtx("userA", "", "", web, mustFrame(t, wire.TypeConvSnapshotRequest, request))
			var forwarded wire.ConvSnapshotRequest
			mcpCheck.NoError(t, log.wait(t, isType(wire.TypeConvSnapshotRequest), 3*time.Second).Decode(&forwarded))
			mcpCheck.Equal(t, before, forwarded.BeforeSeq)
			replyFixtureSnapshot(t, relay, sid, mustFrame(t, wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: sid,
				RequestID: forwarded.RequestID, Support: wire.ConvSupport{Supported: true}, Items: []wire.ConvItem{{ID: "legacy", Seq: 1}}}))
			var snapshot wire.ConvSnapshot
			mcpCheck.NoError(t, nextConvTestFrame(t, web, wire.TypeConvSnapshot).Decode(&snapshot))
			mcpCheck.Equal(t, int64(0), snapshot.OlderSeq)
		}
	}
}
