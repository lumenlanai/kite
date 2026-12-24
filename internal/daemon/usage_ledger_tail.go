package daemon

import (
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// This reader has its own cursor: presentation tail windows must never exclude
// billable history. Only complete lines committed with their aggregate are used
// after a crash; an unfinished line is read again.
//
// since 是本会话接入的时刻：之前写进原生记录的用量（续接带过来的历史）只读不计，不算进本行动。
// 已有游标时从游标接着读，since 不会挡掉接入之后、重启之前的记录。
// model 是 codex 最近一条 turn_context 的模型，随游标一起落盘，重启后接着用。
type usageTranscriptTail struct {
	nativeTail
	sessionID       string
	nativeID        string
	source          string
	partialCoverage bool
	since           time.Time
	model           string
}

// usageSinceSkew 放宽接入时刻：原生记录与 daemon 用同一台机器的时钟，留两秒容差。
const usageSinceSkew = 2 * time.Second

func newUsageTranscriptTail(path, sid, native, source, machine string, since time.Time) *usageTranscriptTail {
	if !since.IsZero() {
		since = since.Add(-usageSinceSkew)
	}
	t := &usageTranscriptTail{nativeTail: nativeTail{path: path}, sessionID: sid, nativeID: native, source: source, since: since}
	ledgerPath := filepath.Join(filepath.Dir(daemonEventOutboxPath()), "usage-ledger.json")
	if d, err := readUsageLedger(ledgerPath); err == nil && d.MachineID == machine {
		if r := d.Records[native]; r != nil && r.Cursor != nil && r.Cursor.PathHash == usagePathHash(path) && r.Cursor.Offset >= 0 && !usageRecordExpired(r, time.Now()) {
			t.offset = r.Cursor.Offset
			t.partialCoverage = r.Cursor.Partial
			t.model = r.Cursor.Model
		}
	}
	return t
}

func (p *ProcSupervisor) emitNativeUsageCursor(v wire.SessionUsage, cursor *usageReadCursor) bool {
	f, err := wire.NewFrame(wire.TypeSessionUsage, localUsageInput{SessionUsage: p.usageModelOut(v), Cursor: cursor})
	return err == nil && p.emitTerminal(f)
}

func (t *usageTranscriptTail) drain(p *ProcSupervisor) {
	if p == nil || t.path == "" || t.nativeID == "" {
		return
	}
	limits := nativeLimits{chunk: 512 * 1024, timeout: 2 * time.Second}
	for i := 0; i < 4; i++ {
		before := t.clone() // 深拷贝：半截行与瘦身器都不能与回退点共享
		beforeModel := t.model
		chunk, ok, rewound := t.readChunk(limits)
		if !ok {
			return
		}
		if rewound {
			t.partialCoverage = true
			continue
		}
		if len(chunk) == 0 {
			return
		}
		accepted := true
		t.splitLines(chunk, nativeSink{line: func(l nativeLine) {
			if !accepted {
				return
			}
			line, end := l.Data, l.End
			var v wire.SessionUsage
			var valid bool
			switch t.source {
			case "claude.transcript":
				v, valid = claudeNativeUsage(line, t.sessionID, t.nativeID, t.since)
			case "codex.rollout":
				if model, ok := codexTurnModel(line); ok {
					t.model = model
					return
				}
				v, valid = codexNativeUsage(line, t.sessionID, t.nativeID, t.model, t.since)
			}
			if valid {
				accepted = p.emitNativeUsageCursor(v, &usageReadCursor{PathHash: usagePathHash(t.path), Offset: end, Partial: t.partialCoverage, Model: t.model})
			}
		}, drop: func(d nativeDrop) {
			t.partialCoverage = true
			logNativeDrop(p.log, t.sessionID, t.path, d)
		}})
		if !accepted {
			t.nativeTail = before
			t.model = beforeModel
			return
		}
		if len(chunk) < int(limits.chunk) {
			return
		}
	}
}

func (t *claudeTodoTailer) drainUsageLedger() {
	if t.sup == nil || t.path == "" {
		return
	}
	if t.usageTail == nil || t.usageTail.path != t.path {
		machine := ""
		if t.sup.cfg != nil {
			machine = t.sup.cfg.MachineID
		}
		t.usageTail = newUsageTranscriptTail(t.path, t.sessionID, t.transcript, "claude.transcript", machine, t.spawnedAt)
	}
	drainFinalUsageTail(t.usageTail, t.sup, t.sess != nil && t.sess.waitDone.Load())
}
func (t *codexPanelTailer) drainUsageLedger() {
	if t.sup == nil || t.path == "" || t.nativeUsageID == "" {
		return
	}
	if t.usageTail == nil || t.usageTail.path != t.path {
		machine := ""
		if t.sup.cfg != nil {
			machine = t.sup.cfg.MachineID
		}
		t.usageTail = newUsageTranscriptTail(t.path, t.sessionID, t.nativeUsageID, "codex.rollout", machine, t.spawnedAt)
		if t.root != "" && t.root != t.path {
			t.usageTail.partialCoverage = true
		}
	}
	drainFinalUsageTail(t.usageTail, t.sup, t.sess != nil && t.sess.waitDone.Load())
}

// The UI reader may already be at its EOF while the usage reader is still
// catching up from the durable cursor. Join its bounded final pass separately.
func drainFinalUsageTail(reader *usageTranscriptTail, p *ProcSupervisor, ended bool) {
	passes := 1
	if ended {
		passes = 32
	}
	for i := 0; i < passes; i++ {
		before := reader.offset
		reader.drain(p)
		if reader.offset == before {
			return
		}
	}
}
