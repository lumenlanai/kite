package relay

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/wire"
)

const (
	groupReconcileInterval = 30 * time.Second
	groupAskTimeout        = 10 * time.Minute
	groupReconcileBatch    = 100
)

var groupJoinDeadline = 90 * time.Second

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
	a.groupExpireJoins(ctx)
	for after := ""; ctx.Err() == nil; {
		rows, err := a.groups.store.pendingGroups(ctx, after, groupReconcileBatch)
		if err != nil {
			a.log.Warn("group: could not list groups with pending turns")
			return
		}
		for _, row := range rows {
			changed := false
			state, err := a.groupMutate(ctx, row.Owner, row.ID, func(tx *groupTransaction) error {
				rev := tx.state.Rev
				a.groupAdvanceTurn(tx)
				changed = tx.state.Rev != rev
				return nil
			})
			if err == nil && changed {
				a.groupStateChanged(ctx, state)
			}
			after = row.ID
		}
		if len(rows) < groupReconcileBatch {
			return
		}
	}
}

func (a *App) groupExpireJoins(ctx context.Context) {
	groups := a.groups
	rows, err := groups.store.startingGroups(ctx)
	if err != nil {
		a.log.Warn("group: could not list groups with pending joins")
		return
	}
	type join struct {
		memberID, key string
		attempt       int
	}
	starting := make(map[groupRow][]join)
	for _, row := range rows {
		g, err := groups.store.get(ctx, row.Owner, row.ID)
		if err != nil {
			continue
		}
		for _, m := range g.Members {
			if m.JoinState == "starting" && m.LeftAt == nil {
				key := g.ID + "/" + m.ID + "/" + strconv.Itoa(m.JoinAttempt)
				starting[row] = append(starting[row], join{memberID: m.ID, key: key, attempt: m.JoinAttempt})
			}
		}
	}

	due := make(map[groupRow][]join)
	seen := make(map[string]time.Time)
	groups.membersMu.Lock()
	now := time.Now()
	for row, joins := range starting {
		for _, j := range joins {
			first, ok := groups.joinSeen[j.key]
			if !ok {
				first = now
			} else if now.Sub(first) >= groupJoinDeadline {
				due[row] = append(due[row], j)
			}
			seen[j.key] = first
		}
	}
	groups.joinSeen = seen
	groups.membersMu.Unlock()

	for row, joins := range due {
		changed := false
		state, err := a.groupMutate(ctx, row.Owner, row.ID, func(tx *groupTransaction) error {
			for _, j := range joins {
				m := tx.state.Members[j.memberID]
				if m.JoinState != "starting" || m.JoinAttempt != j.attempt || m.LeftAt != nil {
					continue
				}
				m.JoinState, m.JoinFail = "failed", "start_timeout"
				m.PendingReason, m.PendingRound = "", 0
				tx.state.Members[m.ID] = m
				groupSystem(tx, "join_failed", map[string]string{"memberId": m.ID, "reason": m.JoinFail})
				changed = true
			}
			if changed {
				a.groupAdvanceTurn(tx)
				tx.state.touch()
			}
			return nil
		})
		if err != nil {
			continue
		}
		if changed {
			a.groupStateChanged(ctx, state)
		}
		groups.membersMu.Lock()
		for _, j := range joins {
			delete(groups.joinSeen, j.key)
		}
		groups.membersMu.Unlock()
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
		if m.Start.ClosePending {
			a.groupReconcileClose(ctx, g, m)
		}
	}
	if !ask.open() {
		return
	}
	s, found := a.sessions.Get(work.SessionID)
	if !found || s.EndedAt != nil {
		a.groupCloseAsk(ctx, g, ask, "withdrawn", "session_ended", nil)
		return
	}
	if reconcile && time.Since(ask.CreatedAt) >= groupAskTimeout && ask.State == "created" {
		// 超时结案前先对账同编号 waiting 暂存项；清理失败保持 created 等下一轮重试。
		if err := a.removeGroupStagedAsk(ctx, ask); err != nil {
			a.log.Warn("group: 清理超时旧暂存项失败，稍后重试", zap.String("ask", ask.ID), zap.Error(err))
			return
		}
		a.groupCloseAsk(ctx, g, ask, "failed", "timeout", nil)
		return
	}
	if ask.State == "created" {
		if reconcile && time.Since(ask.UpdatedAt) >= groupReconcileInterval && ask.Dispatches <= 1 {
			a.groupDispatchAsk(ctx, g.Owner, g.ID, ask)
		}
		return
	}
	delivery, err := a.deliveries.lookup(ctx, g.Owner, ask.SessionID, ask.deliveryID())
	if reconcile && err != nil && time.Since(ask.CreatedAt) >= groupAskTimeout {
		a.groupCloseAsk(ctx, g, ask, "failed", "timeout", nil)
		return
	}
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
		current := updated.Asks[ask.MemberID]
		if current.ID != ask.ID || !current.open() {
			return
		}
		g, ask = updated, current
		a.groupPublish(ctx, g)
	}
	if ask.State != "delivered" {
		if reconcile && time.Since(ask.CreatedAt) >= groupAskTimeout {
			a.groupCloseAsk(ctx, g, ask, "failed", "timeout", nil)
		}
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
				// poll-ok: a one-time read covers history written after the phase event.
				time.AfterFunc(25*time.Millisecond, func() { a.groupEnqueue(groupWork{SessionID: work.SessionID}) })
			}
		}
	}
	if reconcile && time.Since(ask.CreatedAt) >= groupAskTimeout {
		a.groupCloseAsk(ctx, g, ask, "failed", "timeout", nil)
	} else if reconcile && s.Phase != wire.PhaseTurnRunning && ask.DeliveredAt != nil && time.Since(*ask.DeliveredAt) >= 2*groupReconcileInterval {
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
			case ask.Reason == "minutes":
				status, failure = "failed", "minutes_missing"
			case scanDossierText(text) != nil:
				status, failure = "failed", "secret_like_content"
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

func (a *App) groupReconcileClose(ctx context.Context, g groupState, member groupMember) {
	session, found := a.sessions.Get(member.SessionID)
	if found && session.EndedAt == nil {
		a.groupCloseMember(ctx, g.Owner, member)
		return
	}
	changed := false
	state, err := a.groupMutate(ctx, g.Owner, g.ID, func(tx *groupTransaction) error {
		current := tx.state.Members[member.ID]
		session, found := a.sessions.Get(current.SessionID)
		if !current.Start.ClosePending || current.SessionID != member.SessionID || found && session.EndedAt == nil {
			return nil
		}
		current.Start.ClosePending = false
		tx.state.Members[current.ID] = current
		tx.state.touch()
		changed = true
		return nil
	})
	if err == nil && changed {
		a.groupStateChanged(ctx, state)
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
