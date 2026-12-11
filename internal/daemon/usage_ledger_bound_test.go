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
	var written []byte
	u := &daemonUsageState{
		disk:    usageLedgerDisk{Version: 1, MachineID: "m", Records: records},
		dirty:   true,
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
	if _, kept := u.disk.Records[fmt.Sprintf("native-%02d", usageLedgerMaxSessions-2)]; !kept {
		t.Fatal("最近的记录被腾掉了")
	}
	if !u.disk.Partial {
		t.Fatal("腾出过记录，账本却没标 partial")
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
	link.onDMHelloAck(wire.HelloAck{OK: true, Caps: []string{wire.CapDaemonEventAck}})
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
	if !record.Rejected || record.Report.Coverage != "partial" || record.Report.Revision != final.Revision+1 {
		t.Fatalf("withdrawn summary record: rejected=%v report=%+v", record.Rejected, record.Report)
	}
}
