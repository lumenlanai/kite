package relay

import (
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/lumenlanai/kite/wire"
)

// Called with the per-session question lock held. Persist before publishing the
// cache, so a failed CAS cannot expose an uncommitted state to answerers.
func (a *App) persistTermQuestions(ev wire.TermQuestions) error {
	rows, err := a.sessions.repo.LoadSessionWaits(ev.SessionID)
	if err != nil {
		return err
	}
	waitID := ev.BatchID
	if ev.Card != nil && ev.Card.WaitID != "" {
		waitID = ev.Card.WaitID
	}
	open := ev.BatchID != "" && ev.Count > 0
	var changes []sessionWaitChange
	var current *sessionWait
	for _, row := range rows {
		if open && row.WaitID == waitID && row.PayloadKind == "conv_item" {
			return nil
		}
		if row.PayloadKind != "term_questions" {
			continue
		}
		if open && row.WaitID == waitID {
			copy := row
			current = &copy
			continue
		}
		if row.State == "open" {
			next := row
			next.State = "retired"
			next.Rev++
			prev := row
			changes = append(changes, sessionWaitChange{Previous: &prev, Next: next})
		}
	}
	if open {
		payload, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		carrier := ""
		if s, ok := a.sessions.Get(ev.SessionID); ok {
			carrier = s.Vendor
			if carrier == "" {
				carrier = s.Agent
			}
		}
		next := sessionWait{SessionID: ev.SessionID, WaitID: waitID, Kind: "question", Carrier: carrier, Epoch: ev.BatchID, Rev: 1, PayloadKind: "term_questions", Payload: payload, State: "open"}
		var existing wire.TermQuestions
		same := current != nil && json.Unmarshal(current.Payload, &existing) == nil && reflect.DeepEqual(existing, ev)
		if current == nil || current.State != "open" || current.Carrier != carrier || !same {
			if current != nil {
				next.Rev = current.Rev + 1
			}
			changes = append(changes, sessionWaitChange{Previous: current, Next: next})
		}
	}
	if len(changes) == 0 {
		return nil
	}
	return a.sessions.repo.SaveSessionWaits(ev.SessionID, changes, nil)
}

// Restoration has no synthetic answers or notifications: it repopulates only
// the cache that the existing PTY question path already reads.
func (a *App) restoreSessionWaits() error {
	rows, err := a.sessions.repo.LoadOpenSessionWaits()
	if err != nil {
		return err
	}
	seenTerm := map[string]bool{}
	for _, row := range rows {
		if row.State != "open" {
			continue
		}
		switch row.PayloadKind {
		case "term_questions":
			if seenTerm[row.SessionID] {
				return fmt.Errorf("multiple open question batches for session %s", row.SessionID)
			}
			seenTerm[row.SessionID] = true
			var ev wire.TermQuestions
			if err := json.Unmarshal(row.Payload, &ev); err != nil {
				return fmt.Errorf("restore session questions: %w", err)
			}
			if ev.SessionID != row.SessionID || ev.BatchID == "" {
				return fmt.Errorf("invalid session question payload")
			}
			a.sessionQuestions.Store(ev.SessionID, ev)
		case "conv_item":
			if !isACPWaitCarrier(row.Carrier) {
				continue
			}
			if _, err := a.restoreDSHAsks(row.SessionID); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown session wait payload kind %q", row.PayloadKind)
		}
	}
	return nil
}

func (a *App) permissionWaitCard(sid, waitID string) (wire.TermQuestions, *wire.TermQuestionCard, bool) {
	session, ok := a.sessions.Get(sid)
	if !ok || session.EndedAt != nil {
		return wire.TermQuestions{}, nil, false
	}
	position, err := a.sessions.repo.LoadSessionWaitPosition(sid)
	if err != nil {
		return wire.TermQuestions{}, nil, false
	}
	rows, err := a.sessions.repo.LoadSessionWaits(sid)
	if err != nil {
		return wire.TermQuestions{}, nil, false
	}
	for _, row := range rows {
		if row.WaitID != waitID || row.Kind != "permission" || row.State != "open" || row.PayloadKind != "conv_item" {
			continue
		}
		if position != nil && row.Epoch != "" && row.Epoch != position.Epoch {
			return wire.TermQuestions{}, nil, false
		}
		var it wire.ConvItem
		if json.Unmarshal(row.Payload, &it) != nil || it.MenuID != waitID {
			return wire.TermQuestions{}, nil, false
		}
		card := &wire.TermQuestionCard{WaitID: waitID, Answerable: true}
		question := wire.Question{Text: it.Prompt}
		for _, option := range it.Options {
			question.Options = append(question.Options, wire.QuestionOption{Label: option.Label, Description: option.Hint})
		}
		q := wire.TermQuestions{SessionID: sid, BatchID: waitID, Count: 1, Card: card, Questions: []wire.Question{question}}
		return q, card, true
	}
	return wire.TermQuestions{}, nil, false
}
