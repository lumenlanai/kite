package daemon

import (
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 会话「在等用户」这一阶段的置起与清除。

func (p *ProcSupervisor) setTUIBlocked(sessionID, vendor string, blocked bool, tool, source, detail string, atMs int64, proofs ...*convSignal) bool {
	applied, _ := p.applyTUIBlocked(sessionID, vendor, blocked, tool, source, detail, atMs, proofs...)
	return applied
}

// applyTUIBlocked 是 setTUIBlocked 的本体；stale 表示取快照之后阶段已被推进，这次观察整条没有生效。
func (p *ProcSupervisor) applyTUIBlocked(sessionID, vendor string, blocked bool, tool, source, detail string, atMs int64, proofs ...*convSignal) (applied, stale bool) {
	vendor = wire.VendorOf(vendor)
	if blocked {
		tool = tuiToolName(tool)
	} else {
		tool = ""
	}
	// First take a signal-time snapshot without nesting the outcome mutex under p.mu. All final
	// mutations use outcome.mu→p.mu, so no path can invert the lock order while turn.done holds the
	// per-session latch across an outbox fsync.
	p.mu.Lock()
	sess := p.sessions[sessionID]
	meta, metaOK := p.sessMeta[sessionID]
	_, tuiOK := sess.(termSession)
	if sess == nil || !metaOK || !tuiOK || meta.kind == wire.SessionKindShell || wire.VendorOf(meta.vendor) != vendor {
		p.mu.Unlock()
		return false, false
	}
	observedSess := sess
	latch := p.tuiOutcomeLatchLocked(sessionID)
	token := p.tuiOutcomeTokenLocked(sessionID, latch)
	p.mu.Unlock()

	latch.mu.Lock()
	defer latch.mu.Unlock()
	p.mu.Lock()
	sess = p.sessions[sessionID]
	meta, metaOK = p.sessMeta[sessionID]
	_, tuiOK = sess.(termSession)
	if sess != observedSess || !metaOK || !tuiOK || meta.kind == wire.SessionKindShell ||
		wire.VendorOf(meta.vendor) != vendor {
		p.mu.Unlock()
		return false, false
	}
	// 授权钩子已经作答或收卡的那一次，它的 blocked 事件晚到就整条丢弃。
	if ps, ok := sess.(*ptySession); ok && blocked && len(proofs) > 0 && proofs[0] != nil && ps.takeDroppedPermission(proofs[0].eventID) {
		p.mu.Unlock()
		return false, false
	}
	// A successful user input / active transition that linearized after this signal moved epoch.
	// Do not let a stale blocked observation relight a prompt, or an old active observation clear a
	// newer blocked phase.
	if latch.epoch != token.epoch {
		p.mu.Unlock()
		return false, true
	}
	prev, had := p.tuiBlocked[sessionID]
	if source == "workspace-trust" && had && prev.source != source {
		p.mu.Unlock()
		return false, false
	}
	if blocked {
		tool, source = strings.TrimSpace(tool), strings.TrimSpace(source)
		if latch.claims[token] == tuiOutcomeCompleted {
			if carrierFor(vendor) == carrierClaudeTx && source == "vendor-hook" {
				latch.epoch++
				latch.generation = ""
				token = tuiOutcomeToken{epoch: latch.epoch}
			} else {
				p.mu.Unlock()
				return false, false // durable done already owns this exact turn/interaction phase
			}
		}
		if had && prev.outcome == token && prev.tool == tool && prev.source == source {
			if atMs > prev.atMs {
				prev.atMs = atMs
				p.tuiBlocked[sessionID] = prev
			}
			p.mu.Unlock()
			if ps, ok := sess.(*ptySession); ok && len(proofs) > 0 && proofs[0] != nil {
				ps.acceptConvSignal(vendor, blocked, tool, source, proofs)
			}
			return false, false
		}
		if p.tuiBlocked == nil {
			p.tuiBlocked = make(map[string]tuiBlockedState)
		}
		latch.claimLocked(token, tuiOutcomeBlocked)
		p.tuiBlocked[sessionID] = tuiBlockedState{tool: tool, source: source, atMs: atMs, outcome: token, detail: tuiSummaryText(detail, tuiSummaryMaxRunes)}
	} else {
		if !had {
			p.mu.Unlock()
			return false, false
		}
		p.clearTUIBlockedLocked(sessionID, latch)
	}
	p.mu.Unlock()
	if ps, ok := sess.(*ptySession); ok && trustedConvSignalSource(vendor, source) {
		ps.acceptConvSignal(vendor, blocked, tool, source, proofs)
	}
	f, err := wire.NewFrame(wire.TypeSessionBlocked, wire.SessionBlocked{
		SessionID: sessionID, Blocked: blocked, Tool: tool, Source: source,
		Detail: tuiSummaryText(detail, tuiSummaryMaxRunes),
	})
	if err != nil {
		return false, false
	}
	p.emit(f)
	p.log.Info("真 TUI 等待用户事件已归一化", zap.String("session", sessionID), zap.String("vendor", vendor),
		zap.Bool("blocked", blocked), zap.String("tool", tool), zap.String("source", source))
	return true, false
}

func (p *ProcSupervisor) clearTUIBlockedLocked(sessionID string, latch *tuiOutcomeLatch) {
	p.dropTUIBlockedLocked(sessionID)
	// A new epoch keeps the older blocked claim intact so earlier completions stay dismissed.
	latch.epoch++
	latch.generation = ""
}
