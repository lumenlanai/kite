package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// A run that stops, fails, cannot be cleaned up or succeeds tells the
// conversation it names. The notice is written with the change of state, as a
// wake the watch service delivers; it is not something the conversation waits for.

const (
	flowNoticeMax       = 10
	flowNoticeRunes     = 1500
	flowNoticeTailLines = 20
	flowNoticeNameRunes = 80
	flowNoticeListRunes = 200
)

// flowNoticer is what a notice needs that must be read before the transaction.
type flowNoticer struct {
	session string
	locale  agenttext.Locale
	now     int64
	app     *App
	zone    *time.Location
}

// noticer reads the run's conversation, which never changes, without a lock: its
// row has to be locked before the run's.
func (s mysqlFlowStore) noticer(ctx context.Context, runID string) (*flowNoticer, error) {
	n := &flowNoticer{app: s.app, zone: time.UTC}
	if s.app == nil || s.app.watch == nil {
		return n, nil
	}
	var owner string
	err := s.db.QueryRowContext(ctx, "SELECT notify_session,owner FROM app_flow_runs WHERE id=?", runID).Scan(&n.session, &owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if n.session != "" {
		n.locale, n.now = s.app.agentLocaleOf(n.session), s.app.watch.st.nowMs()
		if zone, err := s.app.accountTimezone(ctx, owner); err == nil {
			n.zone = zone
		}
	}
	return n, nil
}

// lock takes the conversation's row. A conversation that is gone is told nothing.
func (n *flowNoticer) lock(ctx context.Context, tx *sql.Tx) error {
	if n.session == "" {
		return nil
	}
	err := lockSessionRow(ctx, tx, n.session)
	if errors.Is(err, errWatchSessionGone) {
		n.session = ""
		return nil
	}
	return err
}

// flowNoticeDue says whether entering this state is worth telling. A pause the
// user asked for is not.
func flowNoticeDue(before string, run flowRun) bool {
	if run.State == before {
		return false
	}
	switch run.State {
	case wire.FlowRunPaused:
		return run.Code != wire.FlowReasonByUser
	case wire.FlowRunFailed, wire.FlowRunCleanupFailed, wire.FlowRunSucceeded:
		return true
	}
	return false
}

// flowNoticeAt is the step a notice is about: one that failed or whose result is
// unknown, looking at the cleanup first when that is what went wrong, or the
// first one not done.
func flowNoticeAt(t *flowTx) (wire.FlowStep, flowRunStep, bool) {
	if t.run.State == wire.FlowRunSucceeded {
		return wire.FlowStep{}, flowRunStep{}, false
	}
	groups := []string{wire.FlowGroupSteps, wire.FlowGroupUndo, wire.FlowGroupAlways}
	if t.run.State == wire.FlowRunCleanupFailed {
		groups = []string{wire.FlowGroupAlways, wire.FlowGroupUndo, wire.FlowGroupSteps}
	}
	for _, group := range groups {
		for _, row := range t.steps {
			if row.Group == group && (row.State == wire.FlowStepFailed || row.State == wire.FlowStepUnknown) {
				step, ok := flowGroupStep(t.frozen.Definition, group, row.StepID)
				return step, row, ok
			}
		}
	}
	for _, step := range t.frozen.Definition.Steps {
		if row := t.row(wire.FlowGroupSteps, step.ID); row != nil && row.State != wire.FlowStepDone {
			return step, *row, true
		}
	}
	return wire.FlowStep{}, flowRunStep{}, false
}

// write records the wake for a change of state, inside its transaction. The last
// of a run's notices is kept for how it ends.
func (n *flowNoticer) write(ctx context.Context, tx *sql.Tx, before string, t *flowTx) (*wakeRow, error) {
	if n.session == "" || !flowNoticeDue(before, t.run) {
		return nil, nil
	}
	step, row, at := flowNoticeAt(t)
	id := flows.NoticeID(t.run.ID, row.Group, row.StepID, row.Attempt, t.run.State+":"+t.run.Code)
	if t.run.State == wire.FlowRunCleanupFailed {
		// Retries come back here again and again: told once, and once more after
		// each retry the user asks for.
		id = flows.NoticeID(t.run.ID, flowGroupFinish, "", readFlowBook(t.steps).Asked, t.run.State)
	}
	total, same, err := flowWakes(ctx, tx, n.session, t.run.ID, id)
	if err != nil {
		return nil, err
	}
	limit := flowNoticeMax
	if t.run.State == wire.FlowRunPaused || t.run.State == wire.FlowRunCleanupFailed {
		limit--
	}
	if same != 0 || total >= limit {
		return nil, nil
	}
	var tail string
	err = tx.QueryRowContext(ctx, "SELECT text FROM app_flow_run_events WHERE run_id=? AND level IN (?,'info') AND (?='' OR step_id=?) ORDER BY seq DESC LIMIT 1",
		t.run.ID, flowLogOutput, row.StepID, row.StepID).Scan(&tail)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	wake := wakeRow{Owner: t.run.Owner, SessionID: n.session, DeliveryID: id, Kind: watchWakeKindFlow, RefID: t.run.ID,
		Text: n.text(t, step, at, tail), CreatedAt: n.now}
	if err := insertWake(ctx, tx, wake); err != nil {
		return nil, err
	}
	return &wake, bumpHoldsRev(ctx, tx, n.session)
}

func flowLabel(loc agenttext.Locale, label wire.LocalText) string {
	first, other := label.ZH, label.EN
	if loc == agenttext.EN {
		first, other = other, first
	}
	if first == "" {
		first = other
	}
	return flowClip(first, flowNoticeNameRunes)
}

// flowClip makes one line of at most max characters.
func flowClip(text string, max int) string {
	text = strings.Join(strings.Fields(plainText(text)), " ")
	if utf8.RuneCountInString(text) > max {
		text = string([]rune(text)[:max-1]) + "…"
	}
	return text
}

func (n *flowNoticer) text(t *flowTx, step wire.FlowStep, at bool, tail string) string {
	loc := n.locale
	say := func(key string, p agenttext.P) string { return agenttext.T(loc, key, p) }
	parts := []string{say("flow.notice.head."+t.run.State, agenttext.P{
		"product": flowClip(t.frozen.Definition.Product.Name, flowNoticeNameRunes),
		"version": flowClip(t.run.VersionLabel, flowNoticeNameRunes)})}
	if at {
		parts = append(parts, say("flow.notice.step", agenttext.P{"step": flowLabel(loc, step.Label)}))
	}
	if t.run.Code != "" {
		subjects := n.app.flowSubjectsAt(t.frozen, t.run.ReleaseAt, n.zone, step, func(plugin string) wire.LocalText { return t.frozen.Names[plugin] })
		reason := flowReason(loc, flowReasonKey(step, t.run.Code), subjects)
		parts = append(parts, say("flow.notice.why", agenttext.P{"reason": reason}))
	}
	advice := t.run.State
	if advice == wire.FlowRunPaused {
		advice = t.run.Code
	}
	parts = append(parts, say("flow.notice.next_head", agenttext.P{"next": say("flow.notice.next."+advice, nil)}))
	var done, rest []string
	for _, listed := range t.frozen.Definition.Steps {
		switch row := t.row(wire.FlowGroupSteps, listed.ID); {
		case row == nil || at && listed.ID == step.ID:
		case row.State == wire.FlowStepDone:
			done = append(done, flowLabel(loc, listed.Label))
		case row.State == wire.FlowStepPending || row.State == wire.FlowStepSkipped:
			rest = append(rest, flowLabel(loc, listed.Label))
		}
	}
	for _, list := range []struct {
		key   string
		steps []string
	}{{"flow.notice.done", done}, {"flow.notice.rest", rest}} {
		if len(list.steps) != 0 {
			parts = append(parts, say(list.key, agenttext.P{"steps": flowClip(strings.Join(list.steps, say("flow.notice.sep", nil)), flowNoticeListRunes)}))
		}
	}
	body := strings.Join(parts, "\n")
	output, _ := lastLines([]byte(redact.String(tail)), flowNoticeTailLines, 0)
	if output == "" {
		return body
	}
	head := say("flow.notice.tail", nil)
	// The newest output is what says what happened: what does not fit is cut from the start.
	room := flowNoticeRunes - utf8.RuneCountInString(body+"\n"+head+"\n"+wrapOutput(""))
	if runes := []rune(output); len(runes) > room {
		output = string(runes[len(runes)-max(room, 0):])
	}
	return body + "\n" + head + "\n" + wrapOutput(output)
}
