package relay

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"sync"

	"github.com/lumenlanai/kite/wire"
)

type memConvSession struct {
	stream convStoredStream
	items  map[int64]convStoredItem
	ids    map[struct {
		gen  int
		hash string
	}]int64
	hides []wire.ConvSeqRange
}

type memConvStore struct {
	mu       sync.Mutex
	sessions map[string]*memConvSession
}

func newMemConvStore() *memConvStore {
	return &memConvStore{sessions: make(map[string]*memConvSession)}
}

func (m *memConvStore) stream(_ context.Context, id string) (convStoredStream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return convStoredStream{}, sql.ErrNoRows
	}
	return s.stream, nil
}

func (m *memConvStore) open(_ context.Context, initial convStoredStream, req wire.ConvStreamOpen) (wire.ConvStreamState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !req.Existing && initial.superseded != nil && initial.superseded() {
		return convOpenSuperseded(req), nil
	}
	s := m.sessions[req.SessionID]
	if s == nil && !req.Existing && initial.ID == req.SessionID && req.CommittedAfterSeq == 0 {
		s = &memConvSession{stream: initial, items: make(map[int64]convStoredItem), ids: make(map[struct {
			gen  int
			hash string
		}]int64)}
		m.sessions[req.SessionID] = s
	}
	if s == nil && req.Existing {
		return wire.ConvStreamState{SessionID: req.SessionID, Code: "stream_absent"}, nil
	}
	if s == nil || s.stream.Machine != initial.Machine || s.stream.Owner != initial.Owner {
		return wire.ConvStreamState{SessionID: req.SessionID}, errConvSessionUnknown
	}
	out := openConvState(&s.stream, req)
	if out.Code == "" && !req.Existing {
		s.stream.ConnGen = max(s.stream.ConnGen, initial.ConnGen)
	}
	if out.Code != "" || s.stream.State != convLive && s.stream.State != convBackfilling {
		return out, nil
	}
	for seq, it := range s.items {
		if it.Gen <= out.Gen && seq > req.CommittedAfterSeq && !convSeqHidden(s.hides, seq) {
			out.Committed = append(out.Committed, wire.ConvSeqID{Seq: seq, IDHash: it.IDHash, Ver: it.Item.Ver})
		}
	}
	slices.SortFunc(out.Committed, func(a, b wire.ConvSeqID) int { return compareConvSeq(a.Seq, b.Seq) })
	if len(out.Committed) > convCommittedPage {
		out.More = true
		out.Committed = out.Committed[:convCommittedPage]
	}
	return out, nil
}

func (m *memConvStore) apply(_ context.Context, machine string, req wire.ConvIngest) (convIngestResult, error) {
	prepared, err := prepareConvIngest(req)
	if err != nil {
		return convIngestResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[req.SessionID]
	if s == nil || s.stream.Machine != machine {
		return convIngestResult{}, errConvSessionUnknown
	}
	updated := s.stream
	tx := memConvTx{session: s, items: make(map[int64]convStoredItem)}
	out, err := applyConvIngest(&updated, &tx, req, prepared)
	if err != nil {
		return convIngestResult{}, err
	}
	s.stream = updated
	for seq, it := range tx.items {
		if prev, ok := s.items[seq]; ok && prev.Gen != it.Gen {
			delete(s.ids, struct {
				gen  int
				hash string
			}{prev.Gen, prev.IDHash})
		}
		s.ids[struct {
			gen  int
			hash string
		}{it.Gen, it.IDHash}] = seq
	}
	maps.Copy(s.items, tx.items)
	s.hides = append(s.hides, tx.hides...)
	return out, nil
}

type memConvTx struct {
	session *memConvSession
	items   map[int64]convStoredItem
	hides   []wire.ConvSeqRange
}

func (m *memConvTx) itemKey(seq int64) (convItemKey, error) {
	it, ok := m.items[seq]
	if !ok {
		it, ok = m.session.items[seq]
	}
	if !ok {
		return convItemKey{}, sql.ErrNoRows
	}
	return convItemKey{Seq: seq, Ver: it.Item.Ver, Gen: it.Gen, IDHash: it.IDHash, BodyHash: it.BodyHash}, nil
}

func (m *memConvTx) itemSequence(gen int, hash string) (int64, error) {
	for seq, it := range m.items {
		if it.Gen == gen && it.IDHash == hash {
			return seq, nil
		}
	}
	seq, ok := m.session.ids[struct {
		gen  int
		hash string
	}{gen, hash}]
	if !ok {
		return 0, sql.ErrNoRows
	}
	return seq, nil
}

func (m *memConvTx) writeLiveForkHide(src wire.ConvSrc, gen int, through int64) (wire.ConvSeqRange, error) {
	span := wire.ConvSeqRange{To: through}
	for _, items := range []map[int64]convStoredItem{m.session.items, m.items} {
		for seq, it := range items {
			if it.Gen == gen && it.Src.File == src.File && it.Src.Pos >= src.Pos && (span.From == 0 || seq < span.From) {
				span.From = seq
			}
		}
	}
	if span.From > 0 {
		return span, m.writeHide(span, gen)
	}
	return span, nil
}

func (m *memConvTx) writeItem(it convStoredItem) error {
	if prev, ok := m.session.items[it.Item.Seq]; ok {
		it.NavOff = prev.NavOff
		if prev.Gen == it.Gen {
			it.Src = prev.Src
		}
	}
	m.items[it.Item.Seq] = it
	return nil
}

func (m *memConvTx) reanchorItem(seq int64, gen int, src wire.ConvSrc) error {
	it, ok := m.items[seq]
	if !ok {
		it = m.session.items[seq]
	}
	it.Gen, it.Src = gen, src
	m.items[seq] = it
	return nil
}

func (m *memConvTx) writeHide(span wire.ConvSeqRange, _ int) error {
	if !slices.Contains(m.session.hides, span) && !slices.Contains(m.hides, span) {
		m.hides = append(m.hides, span)
	}
	return nil
}

func (*memConvTx) bumpStatePending() error { return nil }

func (m *memConvStore) detach(_ context.Context, machine string, below int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.stream.Machine == machine && s.stream.ConnGen < below && (s.stream.State == convLive || s.stream.State == convBackfilling) {
			s.stream.State = convDetached
		}
	}
	return nil
}

func (m *memConvStore) items(_ context.Context, id string, after, before int64, limit int, newestFirst bool, kind string) ([]convStoredItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return nil, nil
	}
	var out []convStoredItem
	for seq, item := range s.items {
		if seq > after && (before == 0 || seq < before) && (kind == "" || item.Item.Kind == kind) {
			if item.Nav != nil {
				entry := *item.Nav
				entry.Off = item.NavOff
				item.Nav = &entry
			}
			out = append(out, item)
		}
	}
	slices.SortFunc(out, func(a, b convStoredItem) int {
		if newestFirst {
			return compareConvSeq(b.Item.Seq, a.Item.Seq)
		}
		return compareConvSeq(a.Item.Seq, b.Item.Seq)
	})
	return out[:min(limit, len(out))], nil
}

func (m *memConvStore) hides(_ context.Context, id string, from, to int64) ([]wire.ConvSeqRange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return nil, nil
	}
	var out []wire.ConvSeqRange
	for _, span := range s.hides {
		if span.From <= to && span.To >= from {
			out = append(out, span)
		}
	}
	return out, nil
}
