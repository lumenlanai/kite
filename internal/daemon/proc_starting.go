package daemon

import (
	"context"
	"errors"
	"sync"
)

// startingSession is a session that is starting but not yet registered. Its
// context is the parent of the startup: closing the session cancels it with
// errStartCancelled (a resume's context is its run's).
type startingSession struct {
	count  int
	runID  string
	ctx    context.Context
	cancel context.CancelCauseFunc
	gen    uint64
}

var errStartCancelled = errors.New("session startup cancelled")
var errKillSessionStarting = errors.New("session is still starting")

// markStarting 把会话记进「在起」集合，返回结束时要调的收尾函数：幂等，拿掉这一份记录并叫醒送达队列。
// 同一会话可以被几处同时记（恢复帧一到就记、spawn 里再记；重复的恢复请求也各记一份），所以按份计数：
// 一份收尾不会把还没结束的另一份提前摘掉。会话登记时整条摘除（见 registerSessionLocked）。
func (p *ProcSupervisor) markStarting(sessionID string) func() {
	return p.markStartingRun(sessionID, "")
}

func (p *ProcSupervisor) markStartingRun(sessionID, runID string) (settle func()) {
	p.mu.Lock()
	if p.starting == nil {
		p.starting = make(map[string]*startingSession)
	}
	start := p.starting[sessionID]
	if start == nil || (runID != "" && start.runID != "" && start.runID != runID) {
		if start != nil {
			start.cancel(nil)
		}
		parent := p.ctx
		if resume := p.resumeRuns[sessionID]; resume != nil && (runID == "" || resume.runID == runID) {
			parent = resume.ctx
		}
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithCancelCause(parent)
		p.startingGen++
		start = &startingSession{ctx: ctx, cancel: cancel, gen: p.startingGen}
		p.starting[sessionID] = start
	}
	if runID != "" {
		start.runID = runID
	}
	start.count++
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			if current := p.starting[sessionID]; current != nil && current.gen == start.gen {
				start.count--
				if start.count == 0 {
					delete(p.starting, sessionID)
					start.cancel(nil)
				}
			}
			p.mu.Unlock()
			if p.sessionSettled != nil {
				p.sessionSettled(sessionID)
			}
		})
	}
}

func (p *ProcSupervisor) startContext(sessionID string) context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	if start := p.starting[sessionID]; start != nil {
		return start.ctx
	}
	return p.ctx
}
