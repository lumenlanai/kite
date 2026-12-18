package daemon

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

var enterTurnClosed = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kite_daemon_enter_turn_closed_total",
	Help: "Outcomes of terminal Enter boundaries closed without an agent turn.",
}, []string{"result"})

func init() { prometheus.MustRegister(enterTurnClosed) }

var enterTurnRetryDelays = [...]time.Duration{200 * time.Millisecond, time.Second, 5 * time.Second}

type enterTurnState struct {
	mu     sync.Mutex
	record *enterTurnRecord
	// beforeCommit is a test seam between the projection check and the arbiter commit.
	// It is set before the session receives input and is nil in production.
	beforeCommit func()
}

// All mutable fields are guarded by the owning PTY's enterTurn.mu.
type enterTurnRecord struct {
	runID, gen                      string
	atMs                            int64
	capability                      *atomic.Bool
	active, confirmed, localCommand bool
	committing, retained            bool
	retries                         int
}

func (p *ProcSupervisor) enterTurnSession(sessionID string) (*ptySession, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps, _ := p.sessions[sessionID].(*ptySession)
	meta := p.sessMeta[sessionID]
	if ps == nil || carrierFor(meta.vendor) != carrierClaudeTx || ps.waitDone.Load() {
		return nil, ""
	}
	return ps, meta.lifecycleRunID
}

func (p *ProcSupervisor) armEnterTurn(sessionID, gen string, capability *atomic.Bool) *ptySession {
	ps, runID := p.enterTurnSession(sessionID)
	if ps == nil {
		return nil
	}
	a := p.sessionTurnArbiter(sessionID, "")
	if !a.ArmEnterTurn(runID, gen) {
		return nil
	}
	ps.enterTurn.mu.Lock()
	exited := ps.waitDone.Load()
	if !exited {
		ps.enterTurn.record = &enterTurnRecord{runID: runID, gen: gen, atMs: time.Now().UnixMilli(), capability: capability}
	}
	ps.enterTurn.mu.Unlock()
	if exited {
		a.DropEnterTurn(gen)
		return nil
	}
	return ps
}

// writeTermEnterInput writes a non-paste terminal input. A bare Enter that carries a relay
// generation is registered before the write and becomes active only once it reached the PTY.
func (l *RelayLink) writeTermEnterInput(cmd wire.TermInput, data []byte) {
	var ps *ptySession
	if cmd.Generation != "" && l.noAgentTurnCap.Load() && (string(data) == "\r" || string(data) == "\n") {
		ps = l.sup.armEnterTurn(cmd.SessionID, cmd.Generation, &l.noAgentTurnCap)
	}
	result := l.sup.writeTermInput(cmd, data, nil)
	if ps == nil {
		return
	}
	if result == "written" {
		l.sup.activateEnterTurn(ps, cmd.Generation)
	} else {
		l.sup.dropEnterTurn(ps, cmd.Generation)
	}
}

func (p *ProcSupervisor) activateEnterTurn(ps *ptySession, gen string) {
	ps.enterTurn.mu.Lock()
	defer ps.enterTurn.mu.Unlock()
	if turn := ps.enterTurn.record; turn != nil && turn.gen == gen {
		turn.active = true
		if turn.localCommand && !turn.confirmed && !turn.committing {
			turn.committing = true
			go p.runEnterTurnCommit(ps, turn)
		}
	}
}

func (p *ProcSupervisor) dropEnterTurn(ps *ptySession, gen string) {
	ps.enterTurn.mu.Lock()
	turn := ps.enterTurn.record
	drop := turn != nil && (gen == "" || turn.gen == gen)
	if drop {
		ps.enterTurn.record = nil
	}
	ps.enterTurn.mu.Unlock()
	if drop {
		p.sessionTurnArbiter(ps.sessionID, "").DropEnterTurn(turn.gen)
	}
}

func (p *ProcSupervisor) confirmEnterTurn(sessionID string) {
	ps, runID := p.enterTurnSession(sessionID)
	if ps == nil {
		return
	}
	a := p.sessionTurnArbiter(sessionID, "")
	gen := a.ConfirmEnterTurn(runID)
	if gen == "" {
		return
	}
	ps.enterTurn.mu.Lock()
	turn := ps.enterTurn.record
	retained := turn != nil && turn.gen == gen && turn.retained
	if turn != nil && turn.gen == gen {
		turn.confirmed = true
		if retained {
			ps.enterTurn.record = nil
		}
	}
	ps.enterTurn.mu.Unlock()
	if retained {
		a.DropEnterTurn(gen)
	}
}

func (p *ProcSupervisor) recordLocalCommand(sessionID string, atMs int64) {
	ps, _ := p.enterTurnSession(sessionID)
	if ps == nil {
		return
	}
	ps.enterTurn.mu.Lock()
	defer ps.enterTurn.mu.Unlock()
	turn := ps.enterTurn.record
	if turn == nil || atMs < turn.atMs || turn.confirmed || turn.localCommand {
		return
	}
	turn.localCommand = true
	if turn.active {
		turn.committing = true
		go p.runEnterTurnCommit(ps, turn)
	}
}

func (p *ProcSupervisor) runEnterTurnCommit(ps *ptySession, turn *enterTurnRecord) {
	session, runID := p.enterTurnSession(ps.sessionID)
	ps.enterTurn.mu.Lock()
	matches := ps.enterTurn.record == turn && turn.active && turn.localCommand && turn.committing
	confirmed := turn.confirmed
	ps.enterTurn.mu.Unlock()
	if !matches {
		return
	}
	a := p.sessionTurnArbiter(ps.sessionID, "")
	if session != ps || runID != turn.runID || !turn.capability.Load() || confirmed {
		p.dropEnterTurn(ps, turn.gen)
		result := "rejected"
		if confirmed {
			result = "confirmed"
		}
		a.logEnterTurn(turn.gen, result)
		return
	}
	if ps.convProj != nil {
		if _, state := ps.convProj.CurrentTurn(); state == wire.ConvTurnRunning {
			p.dropEnterTurn(ps, turn.gen)
			a.logEnterTurn(turn.gen, "projection_running")
			return
		}
	}
	if ps.enterTurn.beforeCommit != nil {
		ps.enterTurn.beforeCommit()
	}

	fact := Fact{Kind: FactTurnSucceeded, Code: wire.TurnDoneCodeNoAgentTurn, Source: "process",
		SessionID: ps.sessionID, RunID: turn.runID, Generation: turn.gen}
	switch a.observePrompt(fact, "") {
	case turnAccepted:
		ps.enterTurn.mu.Lock()
		if ps.enterTurn.record == turn {
			ps.enterTurn.record = nil
			ps.memberWorking.Store(false)
		}
		ps.enterTurn.mu.Unlock()
		p.settlePendingInterjects(ps, false, turn.gen)
		a.logEnterTurn(turn.gen, "no_agent")
	case turnDuplicate:
		p.dropEnterTurn(ps, turn.gen)
		a.logEnterTurn(turn.gen, "duplicate")
	case turnRejected:
		p.dropEnterTurn(ps, turn.gen)
	case turnAppendFailed:
		a.logEnterTurn(turn.gen, "append_failed")
		ps.enterTurn.mu.Lock()
		if ps.enterTurn.record == turn {
			switch {
			case turn.confirmed:
				ps.enterTurn.record = nil
			case turn.retries < len(enterTurnRetryDelays):
				delay := enterTurnRetryDelays[turn.retries]
				turn.retries++
				// poll-ok: 投递触发的额外尝试；这里只是追加失败后的有限退避，不等任何状态变化
				time.AfterFunc(delay, func() { p.runEnterTurnCommit(ps, turn) })
			default:
				turn.committing = false
				turn.retained = true
			}
		}
		confirmed = turn.confirmed
		ps.enterTurn.mu.Unlock()
		if confirmed {
			a.DropEnterTurn(turn.gen)
		}
	}
}

func (p *ProcSupervisor) retryRetainedEnterTurn(sessionID string) {
	ps, _ := p.enterTurnSession(sessionID)
	if ps == nil {
		return
	}
	ps.enterTurn.mu.Lock()
	defer ps.enterTurn.mu.Unlock()
	if turn := ps.enterTurn.record; turn != nil && turn.retained && !turn.committing {
		turn.committing = true
		go p.runEnterTurnCommit(ps, turn)
	}
}

func (a *turnArbiter) logEnterTurn(gen, result string) {
	enterTurnClosed.WithLabelValues(result).Inc()
	if a.log != nil {
		a.log.Info("terminal Enter outcome", zap.String("session", a.sessionID), zap.String("generation", gen), zap.String("result", result))
	}
}

// rejectTurnLocked refuses a terminal fact; a refused no-agent close is counted. Caller holds a.mu.
func (a *turnArbiter) rejectTurnLocked(fact Fact) turnObservation {
	if fact.Code == wire.TurnDoneCodeNoAgentTurn {
		a.logEnterTurn(fact.Generation, "rejected")
	}
	return turnRejected
}

// enterTurnCommittableLocked is the final check of a no-agent close: the Enter boundary is
// still the open one and nothing confirmed an agent turn. Caller holds a.mu, so the check
// and the commit that follows see the same confirmation state.
func (a *turnArbiter) enterTurnCommittableLocked(gen string) bool {
	if a.enterGen == gen && a.openGen == gen && !a.enterConfirmed {
		return true
	}
	if a.enterGen == gen && a.enterConfirmed {
		a.logEnterTurn(gen, "confirmed")
	} else {
		a.logEnterTurn(gen, "rejected")
	}
	return false
}

// settleTerminalLocked records what an accepted terminal fact leaves behind. A no-agent
// close only clears the Enter boundary: background work and shell counts of the previous
// agent turn stay as they were. Caller holds a.mu.
func (a *turnArbiter) settleTerminalLocked(fact Fact, noAgent bool) {
	if noAgent {
		a.enterGen, a.enterConfirmed = "", false
		return
	}
	a.backgroundLive = fact.Completion != nil && hasLiveBackground(fact.Completion.Background)
	if carrierExact(a.vendor) == carrierClaudeTx && a.onShells != nil {
		var tasks []wire.BackgroundTask
		if fact.Completion != nil {
			tasks = fact.Completion.Background
		}
		a.onShells(liveShellCount(tasks), fact.RunID, fact.Generation)
	}
}

// noteTerminalAtLocked advances the terminal watermark that stale native opens are judged by.
// Caller holds a.mu.
func (a *turnArbiter) noteTerminalAtLocked(at time.Time) {
	ms := at.UnixMilli()
	if at.IsZero() {
		ms = time.Now().UnixMilli()
	}
	if ms > a.lastTerminalAt {
		a.lastTerminalAt = ms
	}
}
