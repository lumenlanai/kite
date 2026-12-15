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
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

const (
	convBackfilling = "backfilling"
	convLive        = "live"
	convSealed      = "sealed"
	convArchived    = "archived"
	convDetached    = "detached"
	convDeleted     = "deleted"

	convBatchInvalid     = "batch_invalid"
	convSessionUnknown   = "session_unknown"
	convStreamDeleted    = "stream_deleted"
	convItemConflict     = "item_conflict"
	convArchivedConflict = "archived_conflict"
	convItemTooLarge     = "item_too_large"

	convMaxBatchItems = 128
	convMaxItemText   = 512 << 10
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
}

func (s convStoredStream) readable() bool {
	return s.State == convLive || s.State == convSealed || s.State == convArchived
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
	detach(ctx context.Context, machine string) error
	items(ctx context.Context, id string, after, before int64, limit int, newestFirst bool, kind string) ([]convStoredItem, error)
	hides(ctx context.Context, id string, from, to int64) ([]wire.ConvSeqRange, error)
}

type convStoreTx interface {
	itemKey(seq int64) (convItemKey, error)
	itemSequence(generation int, idHash string) (int64, error)
	sourceBoundary(src wire.ConvSrc) (int64, error)
	writeItem(it convStoredItem) error
	writeHide(span wire.ConvSeqRange, gen int) error
	bumpStatePending() error
}

func openConvState(stream *convStoredStream, req wire.ConvStreamOpen) wire.ConvStreamState {
	if stream.State == convDeleted {
		return wire.ConvStreamState{SessionID: req.SessionID, Code: convStreamDeleted}
	}
	if stream.State == convDetached {
		return wire.ConvStreamState{SessionID: req.SessionID, State: stream.State, Code: convBatchInvalid}
	}
	if req.CommittedAfterSeq == 0 {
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

func applyConvIngest(s *convStoredStream, tx convStoreTx, req wire.ConvIngest) (convIngestResult, error) {
	out := convIngestResult{ack: wire.ConvIngestAck{SessionID: req.SessionID, Batch: req.Batch, Result: "ok", Through: s.Through}}
	switch {
	case s.State == convDeleted:
		out.ack.Result, out.ack.Code = "refused", convStreamDeleted
		return out, nil
	case s.State == convDetached:
		out.ack.Result, out.ack.Code = "refused", convBatchInvalid
		return out, nil
	case req.Gen < s.Gen:
		// The acknowledgment for the batch that switched generation may have been lost.
		return out, nil
	case !validConvIngest(req) || req.Gen != s.Gen:
		s.State = convDetached
		out.ack.Result, out.ack.Code = "refused", convBatchInvalid
		return out, nil
	case s.State == convSealed || s.State == convArchived:
		return out, nil
	}

	for _, input := range req.Items {
		it, code, err := prepareConvItem(input, req.Gen)
		if err != nil {
			return convIngestResult{}, err
		}
		var existing convItemKey
		if code == "" {
			existing, err = tx.itemKey(it.Item.Seq)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return convIngestResult{}, err
			}
			seq, err := tx.itemSequence(req.Gen, it.IDHash)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return convIngestResult{}, err
			}
			switch {
			case existing.Seq != 0 && existing.Gen == req.Gen && existing.IDHash == it.IDHash && existing.Ver == it.Item.Ver && existing.BodyHash == it.BodyHash:
				continue
			case it.Item.Seq <= s.ArchivedThrough:
				code = convArchivedConflict
			case (seq != 0 && seq != it.Item.Seq) || (existing.Seq != 0 && (existing.Gen != req.Gen || existing.IDHash != it.IDHash || it.Item.Ver <= existing.Ver)):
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

	hides := slices.Clone(req.Hides)
	for _, source := range []*wire.ConvSrc{req.HideFromSrc, rebuildSource(req.Rebuild)} {
		if source == nil {
			continue
		}
		from, err := tx.sourceBoundary(*source)
		if err != nil {
			return convIngestResult{}, err
		}
		if from > 0 {
			hides = append(hides, wire.ConvSeqRange{From: from, To: s.MaxSeq})
		}
	}
	if req.Rebuild != nil {
		if req.Rebuild.FromSrc == nil && req.HideFromSrc == nil && s.MaxSeq > 0 {
			hides = append(hides, wire.ConvSeqRange{From: 1, To: s.MaxSeq})
		}
		s.Gen = req.Rebuild.NewGen
	}
	for _, span := range hides {
		if err := tx.writeHide(span, req.Gen); err != nil {
			return convIngestResult{}, err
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
	if s.State == convBackfilling && req.CaughtUp {
		s.State, out.stored = convLive, true
	}
	if s.State == convLive && req.End != nil {
		s.State = convSealed
		s.EndedAt = sql.NullTime{Time: time.UnixMilli(req.End.EndedAt).UTC(), Valid: true}
		s.Meta.EndedAt, s.Meta.Outcome = req.End.EndedAt, req.End.Outcome
		s.Meta.Complete = s.Meta.Complete && req.End.Complete
		if err := tx.bumpStatePending(); err != nil {
			return convIngestResult{}, err
		}
	}
	out.ack.Through = s.Through
	return out, nil
}

func rebuildSource(rebuild *wire.ConvRebuild) *wire.ConvSrc {
	if rebuild == nil {
		return nil
	}
	return rebuild.FromSrc
}

func validConvIngest(req wire.ConvIngest) bool {
	targetGen := req.Gen
	if req.Rebuild != nil {
		targetGen++
		if req.Rebuild.NewGen != targetGen {
			return false
		}
	}
	if req.Batch <= 0 || req.Gen < 0 || req.Through < 0 || req.Cursor.Gen != targetGen ||
		req.Cursor.File < 0 || req.Cursor.File > 32767 || req.Cursor.ReadOff < 0 ||
		len(req.Items) > convMaxBatchItems || (req.End != nil && req.End.EndedAt <= 0) {
		return false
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
	if convItemTextBytes(*it) > convMaxItemText {
		return convStoredItem{}, convItemTooLarge, nil
	}
	redactConvItem(it)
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

func convItemTextBytes(it wire.ConvItem) int {
	n := len(it.Text) + len(it.Prompt) + len(it.Detail) + len(it.Answer) + len(it.MentionText)
	if it.Shell != nil {
		n += len(it.Shell.Command) + len(it.Shell.Stdout) + len(it.Shell.Stderr)
	}
	if it.Result != nil {
		n += len(it.Result.Preview)
	}
	if it.Summary != nil {
		n += len(it.Summary.Command) + len(it.Summary.Desc) + len(it.Summary.Path) + len(it.Summary.Pattern) + len(it.Summary.URL)
	}
	if child := it.Subtask; child != nil {
		n += len(child.Title) + len(child.Role) + len(child.Result) + len(child.Failure)
		for _, step := range child.Recent {
			n += len(step.Label)
		}
	}
	for _, question := range it.Questions {
		n += len(question.Text) + len(question.Header)
		if question.Answer != nil {
			n += len(question.Answer.Text) + len(question.Answer.Raw)
		}
		for _, option := range question.Options {
			n += len(option.Label) + len(option.Hint) + len(option.Preview)
		}
	}
	for _, option := range it.Options {
		n += len(option.Label) + len(option.Hint) + len(option.Hotkey)
	}
	return n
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
