package daemon

import (
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// This reader has its own cursor: presentation tail windows and spawnedAt must
// never exclude billable history. Only complete lines committed with their
// aggregate are used after a crash; an unfinished line is read again.
type usageTranscriptTail struct {
	nativeTail
	sessionID       string
	nativeID        string
	source          string
	partialCoverage bool
}

func newUsageTranscriptTail(path, sid, native, source, machine string) *usageTranscriptTail {
	t := &usageTranscriptTail{nativeTail: nativeTail{path: path}, sessionID: sid, nativeID: native, source: source}
	ledgerPath := filepath.Join(filepath.Dir(daemonEventOutboxPath()), "usage-ledger.json")
	if d, err := readUsageLedger(ledgerPath); err == nil && d.MachineID == machine {
		if r := d.Records[native]; r != nil && r.Cursor != nil && r.Cursor.PathHash == usagePathHash(path) && r.Cursor.Offset >= 0 && !usageRecordExpired(r, time.Now()) {
			t.offset = r.Cursor.Offset
			t.partialCoverage = r.Cursor.Partial
		}
	}
	return t
}

func (p *ProcSupervisor) emitNativeUsageCursor(v wire.SessionUsage, cursor *usageReadCursor) bool {
	f, err := wire.NewFrame(wire.TypeSessionUsage, localUsageInput{SessionUsage: v, Cursor: cursor})
	return err == nil && p.emitTerminal(f)
}

func (t *usageTranscriptTail) drain(p *ProcSupervisor) {
	if p == nil || t.path == "" || t.nativeID == "" {
		return
	}
	limits := nativeLimits{chunk: 512 * 1024, maxLine: 1024 * 1024, timeout: 2 * time.Second}
	for i := 0; i < 4; i++ {
		before := t.nativeTail
		before.partial = append([]byte(nil), t.partial...)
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
		t.splitLines(chunk, limits.maxLine, func(line []byte, _ int64, end int64) {
			if !accepted {
				return
			}
			var v wire.SessionUsage
			var valid bool
			switch t.source {
			case "claude.transcript":
				v, valid = claudeNativeUsage(line, t.sessionID, t.nativeID, time.Time{})
			case "codex.rollout":
				v, valid = codexNativeUsage(line, t.sessionID, t.nativeID)
			}
			if valid {
				accepted = p.emitNativeUsageCursor(v, &usageReadCursor{PathHash: usagePathHash(t.path), Offset: end, Partial: t.partialCoverage})
			}
		}, func() { t.partialCoverage = true })
		if !accepted {
			t.nativeTail = before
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
		t.usageTail = newUsageTranscriptTail(t.path, t.sessionID, t.transcript, "claude.transcript", machine)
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
		t.usageTail = newUsageTranscriptTail(t.path, t.sessionID, t.nativeUsageID, "codex.rollout", machine)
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
