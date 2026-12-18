package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

const (
	convBackfilling = "backfilling"
	convLive        = "live"
	convSealed      = "sealed"
	convArchived    = "archived"
	convFrozen      = "frozen"
	convDetached    = "detached"
	convDeleted     = "deleted"

	convBatchInvalid     = "batch_invalid"
	convSessionUnknown   = "session_unknown"
	convStreamDeleted    = "stream_deleted"
	convItemConflict     = "item_conflict"
	convArchivedConflict = "archived_conflict"
	convItemTooLarge     = "item_too_large"

	convMaxBatchItems = 128
	convCommittedPage = 2000
)

var errConvSessionUnknown = errors.New(convSessionUnknown)

var convGzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

type convStoreMeta struct {
	Title        string                 `json:"title"`
	Workspace    string                 `json:"workspace"`
	AgentVersion string                 `json:"agentVersion"`
	StartedAt    int64                  `json:"startedAt"`
	EndedAt      int64                  `json:"endedAt"`
	Outcome      wire.ConvRecordOutcome `json:"outcome"`
	Complete     bool                   `json:"complete"`
	Incomplete   string                 `json:"incomplete,omitempty"`
	Counts       wire.ConvRecordCounts  `json:"counts"`
}

type convStoredStream struct {
	ID, Owner, Machine, Vendor, State        string
	Gen                                      int
	Through, MaxSeq                          int64
	Cursor                                   *wire.ConvCursor
	Support                                  *wire.ConvSupport
	Meta                                     convStoreMeta
	NavTotal, ArchivedThrough, PrunedThrough int64
	EndedAt                                  sql.NullTime
	// ConnGen is the opening connection's stamp; only written by open.
	ConnGen int64
	// superseded reports, under the stream's lock, that a later connection
	// without stream storage has detached this machine; such an open must not
	// create or revive a stream. Not stored.
	superseded func() bool
	hold       archiveCredentialHold
}

// convOpenSuperseded answers an open from a connection older than the
// machine's last detach, the same way as an open of a detached stream.
func convOpenSuperseded(req wire.ConvStreamOpen) wire.ConvStreamState {
	return wire.ConvStreamState{SessionID: req.SessionID, State: convDetached, Code: convBatchInvalid}
}

var convConnClock atomic.Int64

// nextConvConnGen stamps a daemon admission. The stamps increase within the
// process and follow the wall clock across relay restarts, so a stream opened
// by a later connection always carries a larger stamp than an earlier one.
func nextConvConnGen() int64 {
	for {
		last := convConnClock.Load()
		next := max(time.Now().UnixNano(), last+1)
		if convConnClock.CompareAndSwap(last, next) {
			return next
		}
	}
}

func (s convStoredStream) readable() bool {
	return s.State == convLive || s.State == convSealed || s.State == convArchived || s.State == convFrozen
}

type convStoredItem struct {
	wire.ConvIngestItem
	Gen              int
	IDHash, BodyHash string
	Nav              *wire.ConvIndexEntry
	NavOff           int64
	Body             []byte
}

type convItemKey struct {
	Seq, Ver         int64
	Gen              int
	IDHash, BodyHash string
}

type convIngestResult struct {
	ack    wire.ConvIngestAck
	hides  []wire.ConvSeqRange
	stored bool
}

type convStore interface {
	stream(ctx context.Context, id string) (convStoredStream, error)
	open(ctx context.Context, initial convStoredStream, req wire.ConvStreamOpen) (wire.ConvStreamState, error)
	apply(ctx context.Context, machine string, req wire.ConvIngest) (convIngestResult, error)
	// detach moves the machine's streams opened before connection stamp below to the legacy path.
	detach(ctx context.Context, machine string, below int64) error
	items(ctx context.Context, id string, after, before int64, limit int, newestFirst bool, kind string) ([]convStoredItem, error)
	hides(ctx context.Context, id string, from, to int64) ([]wire.ConvSeqRange, error)
}

type convStoreTx interface {
	itemKey(seq int64) (convItemKey, error)
	itemSequence(generation int, idHash string) (int64, error)
	writeLiveForkHide(src wire.ConvSrc, gen int, through int64) (wire.ConvSeqRange, error)
	writeItem(it convStoredItem) error
	reanchorItem(seq int64, gen int, src wire.ConvSrc) error
	writeHide(span wire.ConvSeqRange, gen int) error
	bumpStatePending() error
}

func openConvState(stream *convStoredStream, req wire.ConvStreamOpen) wire.ConvStreamState {
	if stream.State == convDeleted || stream.State == convFrozen {
		return wire.ConvStreamState{SessionID: req.SessionID, Code: convStreamDeleted}
	}
	if stream.State == convDetached {
		if req.Existing || req.CommittedAfterSeq != 0 {
			return wire.ConvStreamState{SessionID: req.SessionID, State: stream.State, Code: convBatchInvalid}
		}
		stream.State = convBackfilling
		stream.Meta.Complete = false
	}
	if !req.Existing && req.CommittedAfterSeq == 0 {
		switch stream.State {
		case convSealed, convArchived:
			stream.State, stream.EndedAt = convLive, sql.NullTime{}
			stream.Meta.EndedAt = 0
		}
		if req.Title != "" {
			stream.Meta.Title = req.Title
		}
		if req.Workspace != "" {
			stream.Meta.Workspace = req.Workspace
		}
		if req.AgentVersion != "" {
			stream.Meta.AgentVersion = req.AgentVersion
		}
	}
	return wire.ConvStreamState{SessionID: req.SessionID, State: stream.State, Gen: stream.Gen,
		Through: stream.Through, MaxSeq: stream.MaxSeq, Cursor: stream.Cursor}
}

type convPreparedItem struct {
	item convStoredItem
	code string
}

// prepareConvIngest masks, encodes and compresses a batch before the stream
// row is locked; the transaction only writes the prepared rows.
func prepareConvIngest(req wire.ConvIngest) ([]convPreparedItem, error) {
	if !validConvIngest(req) {
		return nil, nil
	}
	prepared := make([]convPreparedItem, len(req.Items))
	for i, input := range req.Items {
		it, code, err := prepareConvItem(input, req.Gen)
		if err != nil {
			return nil, err
		}
		prepared[i] = convPreparedItem{item: it, code: code}
	}
	return prepared, nil
}

func applyConvIngest(s *convStoredStream, tx convStoreTx, req wire.ConvIngest, prepared []convPreparedItem) (convIngestResult, error) {
	out := convIngestResult{ack: wire.ConvIngestAck{SessionID: req.SessionID, Batch: req.Batch, Result: "ok", Through: s.Through}}
	switch {
	case s.State == convDeleted || s.State == convFrozen:
		out.ack.Result, out.ack.Code = "refused", convStreamDeleted
		return out, nil
	case s.State == convDetached:
		out.ack.Result, out.ack.Code = "refused", convBatchInvalid
		return out, nil
	case !validConvIngest(req):
		out.ack.Result, out.ack.Code = "refused", convBatchInvalid
		return out, nil
	case req.Gen < s.Gen:
		// The acknowledgment for the batch that switched generation may have been lost.
		return out, nil
	case req.Gen != s.Gen:
		out.ack.Result, out.ack.Code = "refused", convBatchInvalid
		return out, nil
	case s.State == convSealed || s.State == convArchived:
		return out, nil
	}

	for i, input := range req.Items {
		it, code := prepared[i].item, prepared[i].code
		var existing convItemKey
		var err error
		if code == "" {
			existing, err = tx.itemKey(it.Item.Seq)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return convIngestResult{}, err
			}
			seq, err := tx.itemSequence(req.Gen, it.IDHash)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return convIngestResult{}, err
			}
			carriedUpdate := existing.Gen < req.Gen && existing.IDHash == it.IDHash && it.Item.Ver > existing.Ver
			switch {
			case existing.Seq != 0 && existing.Gen == req.Gen && existing.IDHash == it.IDHash && existing.Ver == it.Item.Ver && existing.BodyHash == it.BodyHash:
				continue
			case it.Item.Seq <= s.ArchivedThrough:
				code = convArchivedConflict
			case (seq != 0 && seq != it.Item.Seq) || (existing.Seq != 0 && (existing.Gen != req.Gen || existing.IDHash != it.IDHash || it.Item.Ver <= existing.Ver) && !carriedUpdate):
				code = convItemConflict
			}
		}
		if code != "" {
			s.Meta.Complete = false
			out.ack.Rejected = append(out.ack.Rejected, wire.ConvIngestReject{Seq: input.Item.Seq, Code: code})
			s.MaxSeq = max(s.MaxSeq, input.Item.Seq)
			continue
		}
		if existing.Seq == 0 {
			it.NavOff = s.NavTotal
			s.NavTotal += int64(it.NavW)
		}
		if err := tx.writeItem(it); err != nil {
			return convIngestResult{}, err
		}
		s.MaxSeq = max(s.MaxSeq, it.Item.Seq)
	}

	// Reanchors go before the hides: a fork in this batch finds the carried
	// items at their current position.
	for _, r := range req.Reanchor {
		if err := reanchorConvItem(tx, req.Gen, r); err != nil {
			return convIngestResult{}, err
		}
	}

	hides := slices.Clone(req.Hides)
	if req.Rebuild != nil {
		if req.Hide.FromSeq > 0 {
			hides = append(hides, wire.ConvSeqRange{From: req.Hide.FromSeq, To: req.Hide.ToSeq})
		}
		s.Gen = req.Rebuild.NewGen
	}
	for _, span := range hides {
		if err := tx.writeHide(span, req.Gen); err != nil {
			return convIngestResult{}, err
		}
	}
	// A live Claude fork can refer to ancestry read before the confirmed
	// cursor. Rebuilds always carry their exact sequence ranges.
	if req.HideFromSrc != nil {
		span, err := tx.writeLiveForkHide(*req.HideFromSrc, req.Gen, s.MaxSeq)
		if err != nil {
			return convIngestResult{}, err
		}
		if span.From > 0 {
			hides = append(hides, span)
		}
	}
	out.hides = hides

	if req.Through >= s.Through {
		s.Through, s.Cursor = req.Through, &req.Cursor
	}
	s.MaxSeq = max(s.MaxSeq, s.Through)
	if req.Support != nil {
		s.Support = req.Support
	}
	if s.State == convBackfilling && req.CaughtUp && req.End == nil {
		s.State, out.stored = convLive, true
	}
	if (s.State == convLive || s.State == convBackfilling) && req.End != nil {
		s.Meta.Complete = s.State == convLive && s.Meta.Complete && req.End.Complete
		s.State = convSealed
		s.EndedAt = sql.NullTime{Time: time.UnixMilli(req.End.EndedAt).UTC(), Valid: true}
		s.Meta.EndedAt, s.Meta.Outcome = req.End.EndedAt, req.End.Outcome
		if req.End.Incomplete != "" {
			s.Meta.Incomplete = req.End.Incomplete // C1
		}
		if err := tx.bumpStatePending(); err != nil {
			return convIngestResult{}, err
		}
	}
	out.ack.Through = s.Through
	return out, nil
}

// reanchorConvItem moves a row carried unchanged from an earlier generation to
// gen and its current source position. Content is never written here: a row
// at another version, or one already in gen, is left as it is.
func reanchorConvItem(tx convStoreTx, gen int, r wire.ConvReanchor) error {
	key, err := tx.itemKey(r.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	hash := sha256Hex([]byte(r.ID))
	if key.IDHash != hash || key.Ver != r.Ver || key.Gen >= gen {
		return nil
	}
	if _, err := tx.itemSequence(gen, hash); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return tx.reanchorItem(r.Seq, gen, r.Src)
}

func validConvIngest(req wire.ConvIngest) bool {
	targetGen := req.Gen
	if req.Rebuild != nil {
		targetGen++
		h := req.Hide
		if req.Rebuild.NewGen != targetGen || req.HideFromSrc != nil || h == nil || h.Gen != req.Gen ||
			h.ToSeq < h.FromSeq || h.FromSeq < 0 || (h.FromSeq == 0 && h.ToSeq != 0) {
			return false
		}
	} else if req.Hide != nil {
		return false
	}
	if req.Batch <= 0 || req.Gen < 0 || req.Through < 0 || req.Cursor.Gen != targetGen ||
		req.Cursor.File < 0 || req.Cursor.File > 32767 || req.Cursor.ReadOff < 0 ||
		len(req.Items) > convMaxBatchItems || len(req.Reanchor) > convMaxBatchItems || (req.End != nil && req.End.EndedAt <= 0) {
		return false
	}
	for _, r := range req.Reanchor {
		if r.ID == "" || r.Seq <= 0 || r.Ver <= 0 || r.Src.File < 0 || r.Src.File > 32767 || r.Src.Pos < 0 {
			return false
		}
	}
	for _, input := range req.Items {
		it := input.Item
		if it.ID == "" || it.Seq <= 0 || it.Ver <= 0 || it.Provisional || input.Src.File < 0 ||
			input.Src.File > 32767 || input.Src.Pos < 0 || input.NavW < 0 {
			return false
		}
		switch it.Kind {
		case wire.ConvKindUser, wire.ConvKindText, wire.ConvKindThinking, wire.ConvKindAction,
			wire.ConvKindWaiting, wire.ConvKindNote, wire.ConvKindTurn:
		default:
			return false
		}
	}
	for _, span := range req.Hides {
		if span.From <= 0 || span.To < span.From {
			return false
		}
	}
	return true
}

func prepareConvItem(input wire.ConvIngestItem, gen int) (convStoredItem, string, error) {
	it := &input.Item
	if wire.ConvItemTextBytes(*it) > wire.ConvMaxItemText {
		return convStoredItem{}, convItemTooLarge, nil
	}
	if err := redactConvItem(it); err != nil {
		return convStoredItem{}, "", err
	}
	raw, err := json.Marshal(it)
	if err != nil {
		return convStoredItem{}, "", err
	}
	var buf bytes.Buffer
	zw := convGzipWriters.Get().(*gzip.Writer)
	zw.Reset(&buf)
	defer func() {
		zw.Reset(io.Discard)
		convGzipWriters.Put(zw)
	}()
	if _, err := zw.Write(raw); err != nil {
		return convStoredItem{}, "", err
	}
	if err := zw.Close(); err != nil {
		return convStoredItem{}, "", err
	}
	item := convStoredItem{ConvIngestItem: input, Gen: gen, IDHash: sha256Hex([]byte(it.ID)), BodyHash: sha256Hex(raw), Body: buf.Bytes()}
	if it.Kind == wire.ConvKindUser {
		index := convproj.BuildNavIndex([]*wire.ConvItem{it}, 0)
		if len(index.Entries) > 0 {
			item.Nav = &index.Entries[0]
		}
	}
	return item, "", nil
}

func decodeConvStoredItem(body []byte) (wire.ConvItem, error) {
	var it wire.ConvItem
	r, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return it, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, 8<<20))
	if err == nil {
		err = json.Unmarshal(b, &it)
	}
	return it, err
}

func compareConvSeq(a, b int64) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
