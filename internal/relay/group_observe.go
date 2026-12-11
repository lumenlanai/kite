package relay

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/wire"
)

const groupReconcileInterval = 30 * time.Second

var groupSkip = regexp.MustCompile(`^(` + regexp.QuoteMeta(agenttext.T(agenttext.ZH, "group.skip", nil)) + `|pass|PASS|\[` + regexp.QuoteMeta(agenttext.T(agenttext.ZH, "group.skip", nil)) + `\]|skip)[\x{3002}.!\x{ff01}]?$`)

func (a *App) groupEnqueue(work groupWork) {
	if a.groups == nil || work.SessionID == "" {
		return
	}
	a.groups.membersMu.RLock()
	interested := a.groups.sessions[work.SessionID]
	a.groups.membersMu.RUnlock()
	if !interested {
		return
	}
	select {
	case a.groups.work <- work:
	default:
		a.groups.dropped.Add(1)
	}
}

func (a *App) groupOnTurnDone(sessionID, generation string) {
	if generation != "" {
		a.groupEnqueue(groupWork{SessionID: sessionID, Generation: generation})
	}
}

func (a *App) groupOnDeliveryResult(sessionID, deliveryID string) {
	a.groupEnqueue(groupWork{SessionID: sessionID, DeliveryID: deliveryID})
}

func (a *App) groupObserveUsageReport(machine string, report wire.SessionUsageReport) {
	if report.EstimatedUSD == nil || a.groups == nil {
		return
	}
	groups := a.groups
	groups.membersMu.RLock()
	isMember := groups.sessions[report.SessionID]
	groups.membersMu.RUnlock()
	if !isMember {
		return
	}
	observed, ok := a.sessions.Get(report.SessionID)
	if !ok || observed.MachineID != machine {
		return
	}
	counter := digest.SHA256Hex(report.NativeSessionID) + "." + digest.SHA256Hex(report.LedgerEpoch)
	reading := groupCost{
		NativeID: counter,
		Micros:   int64(math.Round(*report.EstimatedUSD * 1e6)),
		At:       report.At.UTC(),
		Revision: report.Revision,
	}
	groups.membersMu.Lock()
	old := groups.costs[report.SessionID]
	if old.NativeID == counter && reading.Revision <= old.Revision ||
		old.NativeID != counter && !reading.At.After(old.At) {
		groups.membersMu.Unlock()
		return
	}
	groups.costs[report.SessionID] = reading
	groups.membersMu.Unlock()
	a.groupEnqueue(groupWork{SessionID: report.SessionID})
}

func (a *App) runGroupWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case work := <-a.groups.work:
			a.groupAdvance(ctx, work, false)
		}
	}
}

func (a *App) runGroupReconcile(ctx context.Context) {
	ticker := time.NewTicker(groupReconcileInterval)
	defer ticker.Stop()
	lastProbe := time.Now()
	lastCleanup := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			a.groupReconcile(ctx)
			if now.Sub(lastProbe) >= 5*time.Minute {
				_ = a.groupObjects.probe(ctx)
				lastProbe = now
			}
			if now.Sub(lastCleanup) >= 24*time.Hour {
				a.groupSweepOrphanObjects(ctx)
				lastCleanup = now
			}
		}
	}
}

func (a *App) groupReconcile(ctx context.Context) {
	sessions, err := a.groups.store.activeSessions(ctx)
	if err != nil {
		a.log.Warn("group: could not reconcile member sessions")
		return
	}
	a.groups.membersMu.Lock()
	current := make(map[string]bool, len(sessions))
	for _, sid := range sessions {
		current[sid] = true
	}
	a.groups.sessions = current
	for sid := range a.groups.costs {
		if !current[sid] {
			delete(a.groups.costs, sid)
		}
	}
	a.groups.membersMu.Unlock()
	for _, sid := range sessions {
		a.groupAdvance(ctx, groupWork{SessionID: sid}, true)
	}
}

func (a *App) groupAdvance(ctx context.Context, work groupWork, reconcile bool) {
	rows, err := a.groups.store.sessionGroups(ctx, work.SessionID)
	if err != nil {
		return
	}
	for _, row := range rows {
		a.groupAdvanceOne(ctx, row, work, reconcile)
	}
}

func (a *App) groupAdvanceOne(ctx context.Context, row groupRow, work groupWork, reconcile bool) {
	g, err := a.groups.store.get(ctx, row.Owner, row.ID)
	if err != nil {
		return
	}
	m := groupMemberBySession(g, work.SessionID)
	ask := g.Asks[m.ID]
	if m.ID == "" || work.DeliveryID != "" && work.DeliveryID != ask.deliveryID() {
		return
	}
	if reconcile {
		a.groupFlushCost(ctx, g, m)
	}
	if !ask.open() {
		return
	}
	s, found := a.sessions.Get(work.SessionID)
	if !found || s.EndedAt != nil {
		a.groupCloseAsk(ctx, g, ask, "withdrawn", "session_ended", nil)
		return
	}
	if ask.State == "created" {
		if reconcile && time.Since(ask.UpdatedAt) >= groupReconcileInterval && ask.Dispatches <= 1 {
			a.groupDispatchAsk(ctx, g.Owner, g.ID, ask)
		}
		return
	}
	delivery, err := a.deliveries.lookup(ctx, g.Owner, ask.SessionID, ask.deliveryID())
	if errors.Is(err, sql.ErrNoRows) && ask.State == "staged" && reconcile {
		if list, readErr := a.staged.snapshot(ctx, ask.SessionID); readErr == nil {
			switch {
			case slices.Contains(list.Void, ask.deliveryID()):
				a.groupCloseAsk(ctx, g, ask, "withdrawn", "merged", nil)
			case !stagedHas(list.Items, ask.deliveryID()) && !slices.Contains(list.Sent, ask.deliveryID()):
				a.groupCloseAsk(ctx, g, ask, "withdrawn", "removed", nil)
			}
		}
		return
	}
	if err != nil {
		return
	}
	receipt := receiptOf(delivery)
	if receipt == "failed" || delivery.State == "canceled" || delivery.State == "cancelled" {
		a.groupCloseAsk(ctx, g, ask, "failed", delivery.Reason, nil)
		return
	}
	next := ask.State
	if next == "staged" {
		next = "sent"
	}
	if receipt == "delivered" || receipt == "committed" || receipt == "queued" {
		next = "delivered"
	}
	if next != ask.State {
		now := time.Now().UTC()
		updated, err := a.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
			current := tx.state.Asks[ask.MemberID]
			if current.ID != ask.ID || current.State != ask.State {
				return nil
			}
			current.State, current.UpdatedAt = next, now
			if next == "delivered" {
				current.DeliveredAt = &now
			}
			tx.state.Asks[ask.MemberID] = current
			tx.state.touch()
			return nil
		})
		if err != nil {
			return
		}
		g, ask = updated, updated.Asks[ask.MemberID]
		if ask.open() {
			a.groupPublish(ctx, g)
		}
	}
	if ask.State != "delivered" {
		return
	}
	generation := delivery.Generation
	if work.Generation != "" {
		if generation != "" && work.Generation != generation {
			return
		}
		generation = work.Generation
	}
	if generation != "" {
		if opened, ok := a.sessions.TurnStartedBy(ask.SessionID, generation); ok && groupOwnsTurn(delivery, ask, opened) {
			stored, done, err := a.sessions.TurnDoneByGeneration(ask.SessionID, generation)
			if err == nil && done {
				var ev wire.TurnDone
				if stored.Frame.Decode(&ev) == nil && ev.Generation == generation {
					a.groupCloseAsk(ctx, g, ask, "", "", &ev)
					return
				}
			}
			if work.Generation != "" && !reconcile {
				// The legacy completion writes history after publishing the phase.
				// A delayed read covers the gap without adding another delivery hook.
				time.AfterFunc(25*time.Millisecond, func() { a.groupEnqueue(groupWork{SessionID: work.SessionID}) })
			}
		}
	}
	if reconcile && s.Phase != wire.PhaseTurnRunning && ask.DeliveredAt != nil && time.Since(*ask.DeliveredAt) >= 2*groupReconcileInterval {
		a.groupCloseAsk(ctx, g, ask, "failed", "no_reply", nil)
	}
}

func groupOwnsTurn(delivery sessionDelivery, ask groupAsk, opened string) bool {
	return delivery.DeliveryID == ask.deliveryID() && delivery.SessionID == ask.SessionID &&
		opened == daemonDeliveryID(sessionDelivery{Owner: delivery.Owner, SessionID: ask.SessionID, DeliveryID: ask.deliveryID()})
}

func (a *App) groupCloseAsk(ctx context.Context, g groupState, ask groupAsk, status, failure string, ev *wire.TurnDone) {
	updated, err := a.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
		current := tx.state.Asks[ask.MemberID]
		if current.ID != ask.ID || !current.open() {
			return nil
		}
		var reply uint64
		if ev != nil {
			text := groupSanitizeText(ev.Message)
			switch {
			case !turnDoneSucceeded(*ev):
				status, failure = "failed", "turn_failed"
			case scanDossierText(text) != nil:
				status, failure = "failed", "secret_like_content"
			case ask.Reason == "minutes":
				if text == "" || tx.state.Topic.State != "ending" || tx.state.Topic.Writer != ask.MemberID {
					status, failure = "failed", "turn_failed"
					break
				}
				if err := a.groupCommitMinutes(tx, ask.MemberID, text); err != nil {
					return err
				}
				status, reply = "answered", tx.state.Topic.MinutesSeq
			default:
				status = "answered"
				kind := "say"
				if text == "" || groupSkip.MatchString(text) {
					status, kind = "skipped", "skip"
					if text == "" {
						text = agenttext.T(a.agentLocaleOf(ask.SessionID), "group.skip", nil)
					}
				}
				m, err := a.groupAppendSay(tx, groupMessage{GroupMessageView: wire.GroupMessageView{
					Kind: kind, AuthorKind: "member", AuthorMemberID: ask.MemberID, Text: text,
				}, IdemKey: "ask:" + ask.ID})
				if err != nil {
					return err
				}
				reply = m.Seq
			}
		}
		removed, err := a.groupSettle(tx, current, status, failure, reply)
		if err != nil {
			return err
		}
		tx.state.RemoveStaged = append(tx.state.RemoveStaged, removed...)
		tx.state.touch()
		return nil
	})
	if err == nil {
		a.groupStateChanged(ctx, updated)
	}
}

func (a *App) groupFlushCost(ctx context.Context, g groupState, m groupMember) {
	if !a.groupLatestCost(m.SessionID, m.Cost).At.After(m.Cost.At) {
		return
	}
	updated, err := a.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
		member := tx.state.Members[m.ID]
		latest := a.groupLatestCost(member.SessionID, member.Cost)
		if member.LeftAt != nil || !latest.At.After(member.Cost.At) || tx.state.Asks[m.ID].open() {
			return nil
		}
		if tx.state.Topic.State == "discussing" || tx.state.Topic.State == "paused" {
			if latest.NativeID == member.Cost.NativeID {
				tx.state.Topic.Used += max(0, latest.Micros-member.Cost.Micros)
			}
			if tx.state.Topic.State == "discussing" && tx.state.Topic.Used >= tx.state.Topic.Budget {
				tx.state.Topic.State, tx.state.Topic.PauseReason = "paused", "budget"
				groupSystem(tx, "paused_budget", nil)
				tx.state.RemoveStaged = append(tx.state.RemoveStaged, groupWithdraw(tx, "budget")...)
			}
		}
		member.Cost = latest
		tx.state.Members[m.ID] = member
		tx.state.touch()
		return nil
	})
	if err == nil && updated.Rev != g.Rev {
		a.groupStateChanged(ctx, updated)
	}
}

func (a *App) groupStagedName(sid, id string) string {
	if !strings.HasPrefix(id, "group:") || a.groups == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), time.Second)
	defer cancel()
	rows, err := a.groups.store.sessionGroups(ctx, sid)
	if err != nil {
		return ""
	}
	for _, row := range rows {
		g, err := a.groups.store.get(ctx, row.Owner, row.ID)
		if err == nil && g.Asks[groupMemberBySession(g, sid).ID].deliveryID() == id {
			return g.Name
		}
	}
	return ""
}
