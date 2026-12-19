package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 防：本机用量账本永远落不了盘。每条记录缩空纠错窗口后仍有一截固定开销，条数上限内就能撑过字节上限；
// 此前窗口都缩空后只会报「usage ledger metadata exceeds bound」，每 30 秒重试、次次失败（2026-11-04 生产：48 条）。
// 断言：窗口都缩空时腾出最久没动的记录，账本落盘且不超过上限；腾出只影响被腾掉的那条——
// 之后完整读到的记录仍是 complete（此前腾一次就把整本账永久标成 partial，2026-12-18 本机 45 条全是 partial）。
func TestUsageLedgerFlushFitsWhenEveryWindowIsAlreadyEmpty(t *testing.T) {
	now := time.Date(2026, 11, 4, 2, 0, 0, 0, time.UTC)
	fact := strings.Repeat("统计", 1500) // 约 9 KB：比生产上缩空后的一条更大，用中文撑字节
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

	if err := u.flush(now, true); err != nil {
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
	if err := u.record(localUsageInput{
		SessionUsage: wire.SessionUsage{SessionID: "s2", NativeSessionID: "native-fresh", EventID: "m1", Kind: "message", Source: "claude.transcript",
			Model: "claude-sonnet-5-5", Usage: &wire.Usage{InputTokens: 3, OutputTokens: 2}, At: now},
		Cursor: &usageReadCursor{PathHash: "h", Offset: 10},
	}, now); err != nil {
		t.Fatal(err)
	}
	if fresh := u.disk.Records["native-fresh"]; fresh == nil || fresh.Report.Coverage != "complete" {
		t.Fatalf("腾位之后完整读到的新记录应是 complete：%+v", fresh)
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

// ACP 一轮的用量两条来路：应答自带用量（agy 等），记 daemon.turn，带这一轮的模型与推理；DSH 的应答不带用量，
// 读它自己写的累计（projcache）扣掉接入时的基线，记 dsh.projcache。后者只发给认得按模型分桶的 relay。
func TestACPTurnUsageEntersLedger(t *testing.T) {
	const model = "deepseek-official/deepseek-flash"
	for _, tc := range []struct {
		name     string
		response map[string]any
		before   string // 接入前 projcache 里的累计（空表示没有这个文件）
		after    string
	}{
		{name: "应答带用量", response: map[string]any{"stopReason": "end_turn", "usage": map[string]int{
			"inputTokens": 20000, "outputTokens": 2090, "cachedReadTokens": 1500,
			"cachedWriteTokens": 500, "thoughtTokens": 90, "totalTokens": 24090,
		}}},
		{name: "DSH 累计", response: map[string]any{"stopReason": "end_turn"},
			// 形态取自本机 DSH 写的 storages/session_projcache/sessions/<id>.json（2026-12-18）。
			before: `{"record":{"rows":{"tokenUsage":{"val":{"totals":{"uncachedInputTokens":1000,"outputTokens":300,"cacheReadTokens":9000,"cacheWriteTokens":0}}}}}}`,
			after:  `{"record":{"rows":{"tokenUsage":{"val":{"totals":{"uncachedInputTokens":21000,"outputTokens":2390,"cacheReadTokens":10500,"cacheWriteTokens":0}}}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("DSH_HOME", home)
			projcache := filepath.Join(home, "storages", "session_projcache", "sessions", "native-send-now.json")
			if tc.before != "" {
				if err := os.MkdirAll(filepath.Dir(projcache), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(projcache, []byte(tc.before), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := newDMTestLink(t)
			link.dmUsage.summaryCap.Store(true)
			link.dmUsage.modelsCap.Store(tc.before == "") // 第二种情形模拟还不认得新来源的 relay
			rig := newSendNowRig(t, "deepseek-harness", "0.0.1", dshHooks{})
			rig.link.sup.emitCritical = link.emitCritical
			rig.s.mu.Lock()
			rig.s.turnArbiter = rig.link.sup.sessionTurnArbiter(rig.s.id, rig.s.vendor)
			rig.s.configOptions = append(rig.s.configOptions, dshConfigOption{ID: dshOptModel, CurrentValue: model})
			rig.s.emitTerminal = link.emitCritical // 生产上 ACP 会话的可靠帧走 ProcSupervisor.emitTerminal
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
			if tc.after != "" {
				if err := os.WriteFile(projcache, []byte(tc.after), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rig.fromAgent(map[string]any{"id": request.ID, "result": tc.response})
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
			eventually(t, "这一轮的用量进了本机账本", func() bool {
				link.dmUsage.mu.Lock()
				defer link.dmUsage.mu.Unlock()
				return len(link.dmUsage.disk.Records) == 1
			})
			if err := rig.s.Close(); err != nil {
				t.Fatal(err)
			}
			journal := func() []eventOutboxEntry {
				box.mu.Lock()
				defer box.mu.Unlock()
				var out []eventOutboxEntry
				for _, e := range box.disk.Entries {
					switch e.Frame.Type {
					case wire.TypeTurnDone, wire.TypeSessionUsageSummary, wire.TypeSessionDone:
						out = append(out, e)
					}
				}
				return out
			}
			entries := journal()
			var completed wire.TurnDone
			if err := entries[0].Frame.Decode(&completed); err != nil || entries[0].Frame.Type != wire.TypeTurnDone {
				t.Fatalf("first journal entry: %s, %v", entries[0].Frame.Type, err)
			}
			var summary wire.Frame
			if tc.before == "" {
				if len(entries) != 3 || entries[1].Frame.Type != wire.TypeSessionUsageSummary || entries[2].Frame.Type != wire.TypeSessionDone ||
					entries[1].Frame.SessionSeq+1 != entries[2].Frame.SessionSeq {
					t.Fatalf("expected turn.done, final summary and session.done, got %d entries", len(entries))
				}
				wantUsage := wire.Usage{InputTokens: 20000, OutputTokens: 2090, CacheReadTokens: 1500, CacheCreationTokens: 500, ReasoningTokens: 90}
				if completed.Usage == nil || *completed.Usage != wantUsage {
					t.Fatalf("ACP turn.done usage: %+v", completed.Usage)
				}
				summary = entries[1].Frame
			} else {
				// relay 没说认得新来源：session.done 照常送出，这份汇总先留在本机。
				if len(entries) != 2 || entries[1].Frame.Type != wire.TypeSessionDone || completed.Usage != nil {
					t.Fatalf("old relay must not receive the DSH summary: %d entries, usage %+v", len(entries), completed.Usage)
				}
				link.dmUsage.modelsCap.Store(true)
				link.flushDMUsage(time.Now().UTC())
				entries = journal()
				if len(entries) != 3 || entries[2].Frame.Type != wire.TypeSessionUsageSummary {
					t.Fatalf("relay that knows the source should get exactly one summary, got %d entries", len(entries))
				}
				summary = entries[2].Frame
			}
			var report wire.SessionUsageReport
			if err := summary.Decode(&report); err != nil {
				t.Fatal(err)
			}
			if tc.before == "" {
				wantTokens := wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500, CacheWrite: 500}
				wantModels := []wire.UsageModelTotal{{Model: model, Tokens: wantTokens, Reasoning: 90, Turns: 1}}
				if report.Source != "daemon.turn" || report.SessionID != rig.s.id || report.NativeSessionID != rig.s.id ||
					!report.Final || report.Messages != 1 || report.Tokens != wantTokens || report.EstimatedUSD != nil || !reflect.DeepEqual(report.Models, wantModels) {
					t.Fatalf("final report lost ACP turn usage: %+v", report)
				}
				return
			}
			// 只计接入之后的部分：after − before。DeepSeek 分时段计价，高峰是 UTC 工作日 01–04 点与 06–10 点。
			wantTokens := wire.UsageTokens{Input: 20000, Output: 2090, CacheRead: 1500}
			at := report.LastAt.UTC()
			wantModel := model + "@offpeak"
			if h := at.Hour(); at.Weekday() != time.Saturday && at.Weekday() != time.Sunday && (h >= 1 && h < 4 || h >= 6 && h < 10) {
				wantModel = model
			}
			if report.Source != wire.UsageSourceDSHProjCache || report.SessionID != rig.s.id || !strings.HasPrefix(report.NativeSessionID, "native-send-now@") ||
				!report.Final || report.Tokens != wantTokens || len(report.Models) != 1 || report.Models[0].Model != wantModel || report.Models[0].Tokens != wantTokens {
				t.Fatalf("DSH cumulative report: %+v", report)
			}
		})
	}
}
