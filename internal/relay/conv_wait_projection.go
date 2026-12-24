package relay

import (
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// FK-C2: source revision deduplicates daemon input. Only the transactionally
// committed relay revision is sent to consumers, including relay-authored edits.
type waitProjectionResult struct {
	// private marks a snapshot that answers one requester: it must not count as
	// daemon input already delivered to everyone watching.
	private   bool
	position  sessionWaitPosition
	rows      map[string]sessionWait
	duplicate bool
	retired   []wire.ConvItem
}

func (a *App) persistConversationFrame(sid string, f wire.Frame) wire.Frame {
	var delta wire.ConvDelta
	var snap wire.ConvSnapshot
	var epoch string
	var rev int64
	var items []wire.ConvItem
	switch f.Type {
	case wire.TypeConvEvent:
		if f.Decode(&delta) != nil {
			return wire.Frame{}
		}
		epoch, rev = delta.Epoch, delta.Rev
		if delta.Item != nil {
			items = []wire.ConvItem{*delta.Item}
		}
	case wire.TypeConvSnapshot:
		if f.Decode(&snap) != nil {
			return wire.Frame{}
		}
		epoch, rev, items = snap.Epoch, snap.Rev, snap.Items
	default:
		return f
	}
	result := &waitProjectionResult{private: snap.RequestID != ""}
	if err := a.rememberDSHAsks(sid, epoch, rev, items, result); err != nil {
		return wire.Frame{}
	}
	fix := func(it *wire.ConvItem) {
		if it == nil || it.Kind != wire.ConvKindWaiting {
			return
		}
		row, ok := result.rows[it.MenuID]
		if !ok || row.PayloadKind != "conv_item" {
			return
		}
		var stored wire.ConvItem
		if json.Unmarshal(row.Payload, &stored) == nil {
			*it = stored
		}
	}
	announceRetired := func(first int64) {
		for i, it := range result.retired {
			if extra, err := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: sid, Epoch: epoch, Rev: first + int64(i), Op: "upsert", Item: &it}); err == nil {
				a.broadcastConversation(sid, extra)
			}
		}
	}
	var out wire.Frame
	var err error
	if f.Type == wire.TypeConvEvent {
		if result.duplicate {
			return wire.Frame{}
		}
		// The event itself takes the last revision.
		announceRetired(result.position.Rev - int64(len(result.retired)))
		fix(delta.Item)
		delta.Rev = result.position.Rev
		out, err = wire.NewFrame(f.Type, delta)
	} else {
		if result.private {
			announceRetired(result.position.Rev - int64(len(result.retired)) + 1)
		}
		for i := range snap.Items {
			fix(&snap.Items[i])
		}
		snap.Rev = result.position.Rev
		out, err = wire.NewFrame(f.Type, snap)
	}
	if err != nil {
		return wire.Frame{}
	}
	return withEnvelope(f, out)
}

func (a *App) persistedQuestionItem(sid, waitID string) (wire.ConvItem, bool) {
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return wire.ConvItem{}, false
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].WaitID < rows[j].WaitID })
	for _, row := range rows {
		if row.Kind != "question" || row.PayloadKind != "conv_item" || waitID != "" && row.WaitID != waitID {
			continue
		}
		var it wire.ConvItem
		if json.Unmarshal(row.Payload, &it) == nil && (waitID != "" || row.State == "open") {
			return it, true
		}
	}
	return wire.ConvItem{}, false
}

func termQuestionsFromItem(sid string, it wire.ConvItem) wire.TermQuestions {
	answerable := it.State == wire.ConvWaitOpen && !it.TerminalOnly && (it.Phase == "" || it.Phase == wire.ConvPhaseDriving)
	if r := it.Reply; r != nil && r.State != wire.ConvReplyFailed && r.State != wire.ConvReplyNotConfirmed {
		answerable = false
	}
	q := wire.TermQuestions{SessionID: sid, BatchID: it.MenuID, Complete: true, Card: &wire.TermQuestionCard{WaitID: it.MenuID, Answerable: answerable, Queued: it.WaitQueued, Dismissible: it.Dismissible, Phase: it.Phase}}
	questions := it.Questions
	if len(questions) == 0 && len(it.Options) > 0 {
		one := wire.ConvQuestion{Text: it.Prompt, Multi: it.Multi}
		for _, o := range it.Options {
			one.Options = append(one.Options, wire.ConvQuestionOption{Label: o.Label})
		}
		questions = []wire.ConvQuestion{one}
	}
	for _, one := range questions {
		w := wire.Question{Text: one.Text, Header: one.Header, MultiSelect: one.Multi, Free: one.Free}
		for _, o := range one.Options {
			w.Options = append(w.Options, wire.QuestionOption{Label: o.Label, Description: o.Hint, Preview: o.Preview})
		}
		q.Questions = append(q.Questions, w)
	}
	q.Count = len(q.Questions)
	return q
}

func (a *App) persistedQuestionCard(sid, waitID string) (wire.TermQuestions, *wire.TermQuestionCard, bool) {
	it, ok := a.persistedQuestionItem(sid, waitID)
	if !ok {
		return wire.TermQuestions{}, nil, false
	}
	q := termQuestionsFromItem(sid, it)
	return q, q.Card, true
}

func (a *App) persistedQuestionInteractions(sid string) ([]any, error) {
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return nil, err
	}
	var cards []wire.ConvItem
	for _, row := range rows {
		if row.PayloadKind != "conv_item" || row.Kind != "question" || row.State != "open" {
			continue
		}
		var it wire.ConvItem
		if err := json.Unmarshal(row.Payload, &it); err != nil {
			return nil, err
		}
		cards = append(cards, it)
	}
	sort.Slice(cards, func(i, j int) bool {
		if cards[i].Seq == cards[j].Seq {
			return cards[i].MenuID < cards[j].MenuID
		}
		return cards[i].Seq < cards[j].Seq
	})
	out := []any{}
	for _, it := range cards {
		q := termQuestionsFromItem(sid, it)
		m := map[string]any{"kind": "question", "waitId": it.MenuID, "questions": q.Questions, "phase": it.Phase, "answerable": q.Card.Answerable, "batchId": q.BatchID, "waitQueued": it.WaitQueued}
		if it.Reply != nil {
			m["reply"] = it.Reply
		}
		if q.Card.Answerable {
			m["useInstead"] = sessiontools.Menu
		}
		out = append(out, m)
	}
	return out, nil
}

// Delivery transitions write the canonical card and its outbound version in one
// CAS. A restart needs neither a cached frame nor a delivery query on every read.
func (a *App) persistQuestionDelivery(d sessionDelivery) {
	var waitID string
	var reply *wire.ConvReply
	if d.Source == wire.DeliverSourceAskReply {
		var err error
		waitID, _, err = wire.ParseReplyDeliveryID(d.DeliveryID)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		attempts, err := a.deliveries.replyAttempts(ctx, d.SessionID, waitID)
		cancel()
		if err != nil {
			return
		}
		reply = deriveConvReply(attempts)
		if reply == nil {
			return
		}
	} else if d.Source != "web" || d.Owner != d.Recipient || d.Outcome != wire.DeliverDelivered {
		return
	}
	lock := a.questionInputLock(d.SessionID)
	lock.Lock()
	defer lock.Unlock()
	rows, err := a.sessions.repo.LoadSessionWaits(d.SessionID)
	if err != nil {
		return
	}
	pos, err := a.sessions.repo.LoadSessionWaitPosition(d.SessionID)
	if err != nil || pos == nil {
		return
	}
	for _, row := range rows {
		if row.PayloadKind != "conv_item" || row.Kind != "question" || waitID != "" && row.WaitID != waitID {
			continue
		}
		var it wire.ConvItem
		if json.Unmarshal(row.Payload, &it) != nil {
			return
		}
		old := it
		if reply != nil {
			it = withReply(it, reply)
		} else {
			if it.State != wire.ConvWaitOpen || it.AnswerBy != wire.ConvAnswerByMessage || it.Reply != nil && it.Reply.State != wire.ConvReplyFailed && it.Reply.State != wire.ConvReplyNotConfirmed {
				continue
			}
			// Only a message accepted after this question can retire it.
			if it.At > 0 && !d.CreatedAt.After(time.UnixMilli(it.At)) {
				continue
			}
			it.State, it.CloseReason = wire.ConvWaitWithdrawn, wire.ConvCloseUserMovedOn
		}
		if reflect.DeepEqual(old, it) {
			continue
		}
		raw, err := json.Marshal(it)
		if err != nil {
			return
		}
		next := row
		next.Payload = raw
		next.Rev++
		next.State = it.State
		if it.State != wire.ConvWaitOpen && it.State != wire.ConvWaitAnswered {
			next.State = "retired"
		}
		nextPos := *pos
		nextPos.Rev++
		if err := a.sessions.repo.SaveSessionWaits(d.SessionID, []sessionWaitChange{{Previous: &row, Next: next}}, &sessionWaitPositionChange{Previous: pos, Next: nextPos}); err != nil {
			return
		}
		pos = &nextPos
		a.dshAsks.forget(d.SessionID)
		if f, err := wire.NewFrame(wire.TypeConvEvent, wire.ConvDelta{SessionID: d.SessionID, Epoch: pos.Epoch, Rev: pos.Rev, Op: "upsert", Item: &it}); err == nil {
			a.broadcastConversation(d.SessionID, f)
		}
		if it.State != wire.ConvWaitOpen {
			a.releaseQuestionAnswerClaim(d.SessionID, row.WaitID, "")
		}
	}
}
