package daemon

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 防：本机用量账本永远落不了盘。每条记录缩空纠错窗口后仍有一截固定开销，条数上限内就能撑过字节上限；
// 此前窗口都缩空后只会报「usage ledger metadata exceeds bound」，每 30 秒重试、次次失败（2026-11-04 生产：48 条）。
// 断言：窗口都缩空时腾出最久没动的记录，账本落盘且不超过上限；腾出后整本账如实标成 partial。
func TestUsageLedgerFlushFitsWhenEveryWindowIsAlreadyEmpty(t *testing.T) {
	now := time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC)
	fact := strings.Repeat("统计", 400) // 约 2.4 KB：比生产上缩空后的一条更大，用中文撑字节
	records := map[string]*usageLedgerRecord{}
	for i := 0; i < usageLedgerMaxSessions-1; i++ {
		id := fmt.Sprintf("native-%02d", i)
		agg, _ := json.Marshal(map[string]any{"fact": fact, "messages": map[string]any{}})
		records[id] = &usageLedgerRecord{
			TouchedAt: now.Add(-time.Duration(usageLedgerMaxSessions-i) * time.Minute),
			Report:    wire.SessionUsageReport{SessionID: "s", NativeSessionID: id, LedgerEpoch: "e", Revision: 1, LastAt: now.Add(-time.Duration(usageLedgerMaxSessions-i) * time.Minute)},
			Aggregate: agg,
		}
	}
	finalID := fmt.Sprintf("native-%02d", usageLedgerMaxSessions-2)
	final := records[finalID]
	final.Report.Final = true
	final.Report.At = final.Report.LastAt
	final.SummaryQueued = final.Report.Revision
	finalRevision := final.Report.Revision
	var written []byte
	u := &daemonUsageState{
		disk:    usageLedgerDisk{Version: 1, MachineID: "m", Records: records},
		dirty:   true,
		sent:    make(map[string]usageSentState),
		persist: func(b []byte) error { written = append([]byte(nil), b...); return nil },
	}
	if raw, _ := json.Marshal(u.disk); len(raw) <= usageLedgerMaxBytes {
		t.Fatalf("夹具没撑过上限（%d 字节），测不到这一维", len(raw))
	}

	if err := u.flushLocked(now, true); err != nil {
		t.Fatalf("账本落盘失败：%v", err)
	}
	if len(written) == 0 || len(written) > usageLedgerMaxBytes {
		t.Fatalf("落盘大小 %d，上限 %d", len(written), usageLedgerMaxBytes)
	}
	if _, kept := u.disk.Records["native-00"]; kept {
		t.Fatal("最久没动的那条应当先腾出")
	}
	if _, kept := u.disk.Records[finalID]; !kept {
		t.Fatal("最近的记录被腾掉了")
	}
	if !u.disk.Partial {
		t.Fatal("腾出过记录，账本却没标 partial")
	}
	if final.Report.Revision != finalRevision {
		t.Fatalf("eviction changed final revision from %d to %d", finalRevision, final.Report.Revision)
	}
	link := newDMTestLink(t)
	link.dmUsage = u
	u.summaryCap.Store(true)
	link.flushDMUsage(now)
	if got := link.currentEventOutbox().Len(); got != 0 {
		t.Fatalf("eviction caused %d reliable events to be queued again", got)
	}
}

func TestWithdrawnUsageCapabilityDoesNotBlockSessionDone(t *testing.T) {
	link := newDMTestLink(t)
	box := link.currentEventOutbox()
	link.eventEpoch.Store(1)
	link.onDMHelloAck(wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck, wire.CapSessionUsageSummary}})
	usage, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
		SessionID: "s", NativeSessionID: "native", EventID: "message", Kind: "message",
		Source: "claude.transcript", Usage: &wire.Usage{InputTokens: 13, OutputTokens: 5}, At: time.Now().UTC(),
	})
	if err != nil || !link.emitCritical(usage) {
		t.Fatalf("record native usage: %v", err)
	}
	done, err := wire.NewFrame(wire.TypeSessionDone, wire.SessionDone{SessionID: "s", Code: "ok"})
	if err != nil || !link.emitCritical(done) {
		t.Fatalf("enqueue session.done: %v", err)
	}
	first, ok := box.nextEligible(1, true, true)
	if !ok || first.Type != wire.TypeSessionUsageSummary {
		t.Fatalf("first deliverable with capability: %s (%v)", first.Type, ok)
	}
	box.MarkSent(first.DeliveryID, 1)

	link.resetDMConnection()
	link.eventEpoch.Store(2)
	if head, ok := box.nextEligible(2, true, true); !ok || head.DeliveryID != first.DeliveryID {
		t.Fatalf("summary must remain in journal until hello.ack: %+v (%v)", head, ok)
	}
	link.onDMHelloAck(wire.HelloAck{OK: true})
	eventually(t, "session.done eligible after capability withdrawal", func() bool {
		head, ok := box.nextEligible(2, true, link.dmCanSendUsage())
		return ok && head.Type == wire.TypeSessionDone && head.SessionSeq == first.SessionSeq+1
	})

	var final wire.SessionUsageReport
	if err := first.Decode(&final); err != nil {
		t.Fatal(err)
	}
	link.dmUsage.mu.Lock()
	record := *link.dmUsage.disk.Records[final.NativeSessionID]
	link.dmUsage.mu.Unlock()
	if record.Rejected || record.SummaryQueued != 0 || record.Report.Revision != final.Revision || box.Has(first.DeliveryID) {
		t.Fatalf("withdrawn summary record: rejected=%v queued=%d report=%+v", record.Rejected, record.SummaryQueued, record.Report)
	}
	doneHead, _ := box.nextEligible(2, true, false)
	if err := box.Ack(doneHead.DeliveryID); err != nil {
		t.Fatal(err)
	}
	link.resetDMConnection()
	link.eventEpoch.Store(3)
	link.onDMHelloAck(wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck, wire.CapSessionUsageSummary}})
	link.flushDMUsage(time.Now().UTC())
	link.flushDMUsage(time.Now().UTC())
	requeued, ok := box.nextEligible(3, true, true)
	var report wire.SessionUsageReport
	if !ok || requeued.Type != wire.TypeSessionUsageSummary || box.Len() != 1 || requeued.Decode(&report) != nil ||
		report.Revision != final.Revision || requeued.DeliveryID == first.DeliveryID || requeued.SessionSeq != doneHead.SessionSeq+1 {
		t.Fatalf("expected exactly one summary at revision %d after recovery, got %+v, entries=%d", final.Revision, report, box.Len())
	}
}

func TestACPTurnUsageEntersLedger(t *testing.T) {
	link := newDMTestLink(t)
	link.dmUsage.summaryCap.Store(true)
	rig := newSendNowRig(t, "deepseek-harness", "0.0.1", dshHooks{})
	rig.link.sup.emitCritical = link.emitCritical
	rig.s.mu.Lock()
	rig.s.turnArbiter = rig.link.sup.sessionTurnArbiter(rig.s.id, rig.s.vendor)
	rig.s.mu.Unlock()
	rig.s.outMu.Lock()
	rig.s.rawEmit = func(frame wire.Frame) {
		if frame.Type == wire.TypeSessionDone {
			_ = link.emitCritical(frame)
		}
		rig.out.emit(frame)
	}
	rig.s.outMu.Unlock()

	request := rig.open()
	rig.fromAgent(map[string]any{"id": request.ID, "result": map[string]any{
		"stopReason": "end_turn", "usage": map[string]int{
			"inputTokens": 20000, "outputTokens": 2090, "cachedReadTokens": 1500,
			"cachedWriteTokens": 500, "totalTokens": 24090,
		},
	}})
	box := link.currentEventOutbox()
	eventually(t, "ACP turn.done in the durable outbox", func() bool {
		box.mu.Lock()
		defer box.mu.Unlock()
		for _, entry := range box.disk.Entries {
			if entry.Frame.Type == wire.TypeTurnDone {
				return true
			}
		}
		return false
	})
	if err := rig.s.Close(); err != nil {
		t.Fatal(err)
	}
	box.mu.Lock()
	entries := append([]eventOutboxEntry(nil), box.disk.Entries...)
	box.mu.Unlock()
	if len(entries) < 3 {
		t.Fatalf("expected turn.done, final summary and session.done in journal, got %d entries", len(entries))
	}
	turn := entries[len(entries)-3].Frame
	summary := entries[len(entries)-2].Frame
	done := entries[len(entries)-1].Frame
	if turn.Type != wire.TypeTurnDone || summary.Type != wire.TypeSessionUsageSummary ||
		done.Type != wire.TypeSessionDone || summary.SessionSeq+1 != done.SessionSeq {
		t.Fatalf("last events in journal: %s, %s, %s", turn.Type, summary.Type, done.Type)
	}
	var completed wire.TurnDone
	wantUsage := wire.Usage{InputTokens: 20000, OutputTokens: 2090, CacheReadTokens: 1500, CacheCreationTokens: 500}
	if err := turn.Decode(&completed); err != nil || completed.Usage == nil || *completed.Usage != wantUsage {
		t.Fatalf("ACP turn.done usage: %+v, %v", completed.Usage, err)
	}
	var report wire.SessionUsageReport
	if err := summary.Decode(&report); err != nil {
		t.Fatal(err)
	}
	wantTokens := wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500, CacheWrite: 500}
	if report.Source != "daemon.turn" || report.SessionID != rig.s.id || report.NativeSessionID != rig.s.id ||
		!report.Final || report.Messages != 1 || report.Tokens != wantTokens || report.EstimatedUSD != nil {
		t.Fatalf("final report lost ACP turn usage: %+v", report)
	}
}
