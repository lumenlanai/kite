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
