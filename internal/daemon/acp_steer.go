package daemon

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

// A held message is also offered to the running turn when the peer declares it can take one.
// The relay keeps seeing the turn-end mode: only the agent's "read" answer marks it delivered.

const (
	dshSteerSettleWait = 3 * time.Second // turn ended, the steer has no answer yet
	dshSteerForceWait  = time.Second     // force waits for the answer before cancelling the turn
)

type steerResult int

const (
	steerRead    steerResult = iota // written into the conversation
	steerNotRead                    // will never be read
	steerUnknown                    // cannot tell: never resent
)

// steerLocked offers the head of held to the running turn, at most one at a time. A head already
// tried in this turn blocks the ones behind it, so they are never read out of order.
func (s *acpSession) steerLocked() {
	if !s.steerCap || s.sendNowMode != wire.SendNowTurnEnd || s.state != dshRunning || s.turn == nil ||
		len(s.turnPrompts) == 0 || s.stopRequested || s.forcePending || s.steering != nil || len(s.held) == 0 {
		return
	}
	it := s.held[0]
	if it.steerTurn == s.turn.key || it.hasDeadline && !s.clock.Now().Before(it.deadline) {
		return
	}
	_, entry := s.led.entry(it.id)
	if entry == nil {
		return
	}
	entry.Stage = deliveryStageWriting // a crash from here on recovers as uncertain
	if err := s.saveLedgerLocked(); err != nil {
		s.logLedgerErr("steer", err)
		entry.Stage, it.steerTurn = deliveryStageHeld, s.turn.key
		return
	}
	s.held = s.held[1:] // the deadline timer keeps running
	s.steering = it
	it.stage, it.turnKey = deliveryStageWriting, s.turn.key
	it.plan = acpAttachmentPlan(it.cmd.Attachments, s.imageReadyLocked(), os.Stat)
	it.user = dshHistoryFact{Kind: dshHistoryUserJoin, TurnID: it.turnKey, Text: secretText(s.id, it.cmd.Text),
		At: s.clock.Now().UnixMilli(), ProjectionID: "user:" + it.id, Source: wire.ConvSourceKite,
		DeliveryID: it.id, Attachments: acpConvAttachments(s.id, it.cmd.Attachments, it.plan)}
	s.lane.submit(func() { s.writeSteer(it) })
}

func (s *acpSession) writeSteer(it *deliveryItem) {
	blocks, sent := s.writePromptBlocks(it)
	s.mu.Lock()
	if s.state == dshClosed || s.steering != it {
		s.mu.Unlock()
		return
	}
	if it.withdrawn || it.expired || s.stopRequested {
		s.settleSteerLocked(it, steerNotRead)
		s.mu.Unlock()
		return
	}
	if !slices.Equal(sent, it.plan) {
		it.plan, it.user.Attachments = sent, acpConvAttachments(s.id, it.cmd.Attachments, sent)
		s.log.Warn("ACP 图片读入失败，按文件发送", zap.String("session", s.id))
	}
	agentID := s.agentID
	s.mu.Unlock()
	pd, err := s.peer.Send("_kite/steer", map[string]any{"sessionId": agentID, "prompt": blocks})
	s.mu.Lock()
	if s.state == dshClosed {
		s.mu.Unlock()
		if pd != nil {
			pd.Abandon()
		}
		return
	}
	if err != nil {
		s.closeLocked(dshCloseViaWrite, "write_failed", err.Error(), err)
		s.mu.Unlock()
		s.killProcess()
		return
	}
	it.acpPending = pd
	s.mu.Unlock()
	go s.awaitSteer(it, pd)
}

func (s *acpSession) awaitSteer(it *deliveryItem, pd *acp.Pending) {
	var answer struct {
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}
	err := pd.Wait(context.Background(), &answer)
	if errors.Is(err, acp.ErrClosed) {
		return // the close path settles it
	}
	s.flushOutputPumps()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == dshClosed {
		return
	}
	result := steerUnknown
	var rpcErr *acp.Error
	switch {
	case errors.As(err, &rpcErr):
		if rpcErr.Code == -32601 {
			s.steerCap = false
		}
		if rpcErr.Code == -32601 || rpcErr.Code == -32602 {
			result = steerNotRead
		}
	case err == nil && answer.Outcome == "read":
		result = steerRead
	case err == nil && answer.Outcome == "not_read":
		result = steerNotRead
	}
	s.rec.add(s.clock.Now(), "steer", map[string]any{"deliveryId": it.id, "outcome": truncateACPRunes(answer.Outcome, 16), "reason": truncateACPRunes(secretText(s.id, answer.Reason), 32)})
	switch {
	case s.steering == it:
		s.settleSteerLocked(it, result)
	case result == steerRead:
		s.steerReadLocked(it) // answered after the wait ran out: correct the uncertain receipt once
	}
}

func (s *acpSession) steerReadLocked(it *deliveryItem) {
	if !s.deliveryCoreLocked().finish(it, wire.DeliverDelivered, "", true, true) {
		return
	}
	s.closeDeliveredAskLocked(it)
	if s.turn == nil {
		return // no open turn to hold the line: a row under a closed turn would break replay
	}
	s.flushTextLocked()
	u := it.user
	u.TurnID = s.turn.key // a late answer may arrive in a later turn
	s.proj.DSHUser(u.ProjectionID, u.Text, u.At, u.DeliveryID, u.Source, u.Sender, u.Attachments)
	s.recordHistoryLocked(u)
}

func (s *acpSession) settleSteerLocked(it *deliveryItem, result steerResult) {
	s.steering = nil
	if s.steerSettle != nil {
		s.steerSettle.Stop()
		s.steerSettle = nil
	}
	switch result {
	case steerRead:
		s.steerReadLocked(it)
	case steerUnknown:
		s.finishItemLocked(it, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, true)
	case steerNotRead:
		switch {
		case it.withdrawn:
			s.finishItemLocked(it, wire.DeliverFailed, "canceled", true)
		case it.expired || it.hasDeadline && !s.clock.Now().Before(it.deadline):
			s.finishItemLocked(it, wire.DeliverFailed, wire.DeliverReasonTimeout, true)
		default:
			it.stage, it.steerTurn = deliveryStageHeld, it.turnKey
			it.acpPending = nil // the steer answer must not pass for a later prompt's
			s.held = append([]*deliveryItem{it}, s.held...)
			if _, entry := s.led.entry(it.id); entry != nil {
				entry.Stage = deliveryStageHeld
				s.logLedgerErr("steer return", s.saveLedgerLocked())
			}
		}
	}
	// Nothing else waiting: a forced cancel would send nothing and cost the agent its answer.
	s.resolveForceLocked(len(s.held) == 0)
	if len(s.turnPrompts) == 0 {
		s.closeTurnIfDoneLocked()
	} else {
		s.steerLocked()
	}
}

// abortSteerLocked asks the peer to take the message back. It shares the write lane, so the request
// can never overtake the steer it cancels.
func (s *acpSession) abortSteerLocked(it *deliveryItem) {
	s.lane.submit(func() {
		s.mu.Lock()
		pd, live := it.acpPending, s.state != dshClosed && s.steering == it
		s.mu.Unlock()
		if live && pd != nil {
			_ = pd.Cancel()
		}
	})
}

// awaitSteerBeforeCloseLocked holds the finished turn open until the steer is answered, bounded.
func (s *acpSession) awaitSteerBeforeCloseLocked() {
	if s.cancelKill != nil {
		s.cancelKill.Stop()
		s.cancelKill = nil
	}
	if s.steerSettle != nil {
		return
	}
	it, turn := s.steering, s.turn
	s.steerSettle = s.clock.AfterFunc(dshSteerSettleWait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.state != dshClosed && s.turn == turn && s.steering == it {
			s.settleSteerLocked(it, steerUnknown)
		}
	})
}

// forceSteerLocked asks for the steered message back before cancelling the turn: cancelling after it
// was read would leave the agent no chance to answer it.
func (s *acpSession) forceSteerLocked(reply func(string)) {
	if previous := s.forceReply; previous != nil {
		s.forceReply = func(result string) { previous(result); reply(result) }
		return
	}
	s.forcePending, s.forceReply = true, reply
	it, turn := s.steering, s.turn
	s.abortSteerLocked(it)
	s.forceTimer = s.clock.AfterFunc(dshSteerForceWait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.state != dshClosed && s.turn == turn && s.steering == it {
			s.resolveForceLocked(false)
		}
	})
}

// resolveForceLocked ends a force that was waiting for the steer answer, if there is one.
func (s *acpSession) resolveForceLocked(nothingLeft bool) {
	reply := s.takeForceLocked()
	if reply == nil {
		return
	}
	if nothingLeft {
		s.forcePending = false
		reply("nothing_queued")
		return
	}
	if len(s.turnPrompts) != 0 && s.state == dshRunning {
		s.cancelTurnLocked(true)
	}
	reply("written")
}

func (s *acpSession) takeForceLocked() func(string) {
	reply := s.forceReply
	s.forceReply = nil
	if s.forceTimer != nil {
		s.forceTimer.Stop()
		s.forceTimer = nil
	}
	return reply
}

// closeSteerLocked: a closing session cannot tell whether the message was read.
func (s *acpSession) closeSteerLocked() {
	if reply := s.takeForceLocked(); reply != nil {
		reply(wire.DeliverReasonForceNotStopped)
	}
	if s.steerSettle != nil {
		s.steerSettle.Stop()
		s.steerSettle = nil
	}
	if it := s.steering; it != nil {
		s.steering = nil
		s.finishItemLocked(it, wire.DeliverNotConfirmed, wire.DeliverReasonUncertain, true)
	}
}
