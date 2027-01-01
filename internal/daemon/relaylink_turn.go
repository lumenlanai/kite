package daemon

import (
	"encoding/json"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

func (l *RelayLink) noteTurnStarted(started wire.TurnStarted) {
	if started.SessionID == "" || started.Generation == "" {
		return
	}
	// The link only names a turn the arbiter accepted: both change in the arbiter's critical section.
	l.acceptArbiterTurnStarted(started, func() {
		l.turnMu.Lock()
		defer l.turnMu.Unlock()
		if l.latestTurn == nil {
			l.latestTurn = make(map[string]string)
		}
		l.latestTurn[started.SessionID] = started.Generation
	})
}

// peekTUITurnGeneration 在 vendor 原生完成信号出现的当下捕获代际。只 peek、不提前删除：若短
// 仲裁窗内 blocked 胜出而不发 done，原代际仍可供后续真实完成；成功 emit 时 attachTurnGeneration
// 会在值仍相等时清掉。后续新 Enter 即刻覆盖 latest，但不会改写已捕获到旧完成闭包里的值。
func (l *RelayLink) peekTUITurnGeneration(sessionID string) string {
	l.turnMu.Lock()
	generation := l.latestTurn[sessionID]
	l.turnMu.Unlock()
	return generation
}

func (l *RelayLink) attachTurnGeneration(f wire.Frame) wire.Frame {
	l.turnMu.Lock()
	defer l.turnMu.Unlock()
	bound := l.previewTurnGenerationLocked(f)
	l.commitTurnGenerationLocked(bound)
	return bound
}

// previewTurnGenerationLocked binds the generation without mutating the queues. Reliable emit
// keeps turnMu across preview→fsync→commit, so a disk failure cannot advance a generation and a
// concurrent turn.started cannot race into the event being persisted.
func (l *RelayLink) previewTurnGenerationLocked(f wire.Frame) wire.Frame {
	if f.Type != wire.TypeTurnDone {
		return f
	}
	var done wire.TurnDone
	if f.Decode(&done) != nil || done.SessionID == "" {
		return f
	}
	if done.Generation == "" {
		// Bind native completion to the latest relay-issued turn.
		done.Generation = l.latestTurn[done.SessionID]
	}
	if done.Generation == "" {
		return f // 旧 relay 未下发边界：保持 legacy 空 generation
	}
	raw, err := json.Marshal(done)
	if err != nil {
		return f
	}
	bound := f
	bound.Payload = raw
	return bound
}

func (l *RelayLink) commitTurnGenerationLocked(f wire.Frame) {
	switch f.Type {
	case wire.TypeTurnStarted:
		var started wire.TurnStarted
		if f.Decode(&started) == nil && started.SessionID != "" && strings.HasPrefix(started.Generation, "d:") {
			if kept := l.keptTurn[started.SessionID]; kept != "" && l.latestTurn[started.SessionID] == kept {
				return
			}
			if l.latestTurn == nil {
				l.latestTurn = make(map[string]string)
			}
			l.latestTurn[started.SessionID] = started.Generation
		}
	case wire.TypeSessionDone:
		var done wire.SessionDone
		if f.Decode(&done) == nil {
			delete(l.latestTurn, done.SessionID)
		}
	case wire.TypeTurnDone:
		var done wire.TurnDone
		if f.Decode(&done) != nil || done.SessionID == "" || done.Generation == "" {
			return
		}
		// TUI captured generation: only clear latest if it still names the same turn, never a
		// newer Enter that arrived before persistence completed.
		if l.latestTurn[done.SessionID] == done.Generation {
			delete(l.latestTurn, done.SessionID)
		}

	}
}
