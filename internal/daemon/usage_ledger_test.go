package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func newDMTestLink(t *testing.T) *RelayLink {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "event-outbox.json")
	box, err := newEventOutbox(path, "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { box.Retire(nil) })
	return &RelayLink{cfg: &Config{MachineID: "m"}, log: zap.NewNop(), ctx: context.Background(), eventOutbox: box, eventOutboxPath: path, eventWake: make(chan struct{}, 1), send: make(chan linkItem, 128), dmUsage: newUsageLedger(filepath.Join(dir, "usage-ledger.json"), "m", time.Now().UTC())}
}

func TestUsageDeltaCarriesStatuslineCumulativeUSD(t *testing.T) {
	link := newDMTestLink(t)
	link.dmUsage.summaryCap.Store(true)
	data, err := os.ReadFile("../wire/testdata/usage_delta_statusline.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var previous wire.SessionUsageReport
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var fixture wire.Frame
		var expected wire.SessionUsageReport
		if json.Unmarshal(line, &fixture) != nil || fixture.Decode(&expected) != nil || expected.EstimatedUSD == nil {
			t.Fatalf("invalid usage fixture: %s", line)
		}
		frame, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
			SessionID: expected.SessionID, NativeSessionID: expected.NativeSessionID,
			EventID: "cost", Kind: "cost", Source: "claude.statusline", Model: "claude-sonnet-5-5",
			Effort: "high", EstimatedUSD: expected.EstimatedUSD, At: expected.LastAt,
		})
		if err != nil || !link.emitCritical(frame) {
			t.Fatalf("emit cost: %v", err)
		}
		link.flushDMUsage(expected.At)
		select {
		case got := <-link.send:
			var report wire.SessionUsageReport
			if got.Decode(&report) != nil || got.Type != fixture.Type || report.NativeSessionID != expected.NativeSessionID ||
				report.Source != expected.Source || report.Mode != expected.Mode || report.EstimatedUSD == nil ||
				*report.EstimatedUSD != *expected.EstimatedUSD || report.LedgerEpoch == "" ||
				report.Revision <= previous.Revision || report.PrevRevision != previous.Revision {
				t.Fatalf("usage frame = %+v, want %+v", report, expected)
			}
			previous = report
		default:
			t.Fatal("usage frame was not queued")
		}
	}

	lastAt := previous.LastAt
	for i, sample := range []struct {
		name  string
		after time.Duration
		raw   float64
		want  *float64
	}{
		{"resume keeps accumulating", time.Second, 0.75, new(0.75)},
		{"resume resets", 2 * time.Second, 0, new(0.75)},
		{"old lower snapshot arrives late", time.Second, 0.25, nil},
		{"reset is redelivered", 2 * time.Second, 0, nil},
		{"new run accumulates", 3 * time.Second, 0.125, new(0.875)},
		{"old reset arrives late", 2 * time.Second, 0, nil},
		{"current snapshot is redelivered", 3 * time.Second, 0.125, nil},
		{"new run accumulates again", 4 * time.Second, 0.25, new(1.0)},
	} {
		at := lastAt.Add(sample.after)
		frame, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
			SessionID: previous.SessionID, NativeSessionID: previous.NativeSessionID,
			EventID: "cost", Kind: "cost", Source: "claude.statusline", EstimatedUSD: &sample.raw, At: at,
		})
		if err != nil || !link.emitCritical(frame) {
			t.Fatalf("%s: emit cost: %v", sample.name, err)
		}
		link.flushDMUsage(lastAt.Add(time.Duration(i+1) * 20 * time.Second))
		select {
		case got := <-link.send:
			var report wire.SessionUsageReport
			if sample.want == nil || got.Decode(&report) != nil || report.EstimatedUSD == nil ||
				*report.EstimatedUSD != *sample.want || report.PrevRevision != previous.Revision || report.Revision <= previous.Revision {
				t.Fatalf("%s: unexpected usage frame: %+v, expected amount %v", sample.name, report, sample.want)
			}
			previous = report
		default:
			if sample.want != nil {
				t.Fatalf("%s: usage frame was not queued", sample.name)
			}
		}
	}

}

// codex 按调用记账：每条 token_count 的 last_token_usage 是一次调用，记在最近一条 turn_context 的模型名下；
// 同一次调用重复写出的 token_count、只报额度的 info:null 不算；接入之前写进 rollout 的用量（续接带来的历史）不计；
// 输入超过 272K 的调用记在「模型@long」名下。行的形态取自本机 codex 2026-12-18 的 rollout。
func TestCodexRolloutUsageReachesLedgerByModel(t *testing.T) {
	spawned := time.Date(2026, 12, 18, 5, 59, 0, 0, time.UTC)
	at := func(d time.Duration) string { return spawned.Add(d).Format("2006-01-02T15:04:05.000Z") }
	turn := func(d time.Duration, model string) string {
		return `{"timestamp":"` + at(d) + `","type":"turn_context","payload":{"turn_id":"t","cwd":"/w","model":"` + model + `","effort":"medium","summary":"auto"}}`
	}
	tokens := func(d time.Duration, last, total string) string {
		info := `null`
		if last != "" {
			info = `{"total_token_usage":` + total + `,"last_token_usage":` + last + `,"last_usage_includes_reasoning":true,"model_context_window":475000}`
		}
		return `{"timestamp":"` + at(d) + `","ordinal":18,"type":"event_msg","payload":{"type":"token_count","info":` + info + `,"rate_limits":{"limit_id":"codex","primary":{"used_percent":40.0,"window_minutes":300}}}}`
	}
	counts := func(input, cached, write, output, reasoning, total int) string {
		return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d,"reasoning_output_tokens":%d,"total_tokens":%d}`, input, cached, write, output, reasoning, total)
	}
	call1 := counts(14470, 11648, 0, 56, 0, 14526)
	lines := []string{
		turn(-10*time.Minute, "gpt-6.2-sol"),
		tokens(-5*time.Minute, counts(5000, 0, 0, 50, 0, 5050), counts(5000, 0, 0, 50, 0, 5050)), // 接入前
		turn(time.Second, "gpt-6.2-sol"),
		tokens(2*time.Second, "", ""), // 只报额度
		tokens(4*time.Second, call1, counts(19470, 11648, 0, 106, 0, 19576)),
		tokens(5*time.Second, call1, counts(19470, 11648, 0, 106, 0, 19576)), // 同一次调用重复写出
		turn(6*time.Second, "gpt-6.3-astra"),
		tokens(11*time.Second, counts(25290, 14467, 1000, 73, 20, 25363), counts(44760, 26115, 1000, 179, 20, 44939)),
		tokens(30*time.Second, counts(300000, 200000, 0, 500, 100, 300500), counts(344760, 226115, 1000, 679, 120, 345439)),
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-2026-12-18T05-59-00-01a287bb-71a7-7a52-b66d-87782299e1df.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const sid, native = "s-codex", "01a287bb-71a7-7a52-b66d-87782299e1df"
	l := newDMTestLink(t)
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(filepath.Dir(l.eventOutboxPath), "daemon.env"))
	sup := NewProcSupervisor(t.Context(), l.cfg, l.emit, nil, zap.NewNop())
	l.sup = sup
	sup.SetCriticalEmitter(l.emitCritical)
	l.dmUsage.summaryCap.Store(true)
	l.modelKeyCap.Store(true) // relay 声明了 model.key.v1：新帧的桶键是「键@分档」
	sup.modelKeys = l.modelKeyOn
	tail := &codexPanelTailer{sup: sup, sessionID: sid, workspace: dir, nativeUsageID: native, root: path, spawnedAt: spawned, nativeTail: nativeTail{path: path}}
	tail.drainUsageLedger()
	tail.drainUsageLedger() // 读到文件尾后再读一次不重复记账

	l.dmUsage.mu.Lock()
	record := l.dmUsage.disk.Records[native]
	l.dmUsage.mu.Unlock()
	if record == nil {
		t.Fatal("codex 用量没有进本机账本")
	}
	got := record.Report
	wantTokens := wire.UsageTokens{Input: 2822 + 9823 + 100000, Output: 56 + 73 + 500, CacheRead: 11648 + 14467 + 200000, CacheWrite: 1000}
	wantModels := []wire.UsageModelTotal{
		{Model: "openai/gpt-6.2-sol", Tokens: wire.UsageTokens{Input: 2822, Output: 56, CacheRead: 11648}, Calls: 1},
		{Model: "openai/gpt-6.3-astra", Tokens: wire.UsageTokens{Input: 9823, Output: 73, CacheRead: 14467, CacheWrite: 1000}, Reasoning: 20, Calls: 1},
		{Model: "openai/gpt-6.3-astra@long", Tokens: wire.UsageTokens{Input: 100000, Output: 500, CacheRead: 200000}, Reasoning: 100, Calls: 1},
	}
	if got.SessionID != sid || got.Source != "codex.rollout" || got.Coverage != "complete" || got.Messages != 3 || got.Tokens != wantTokens || !reflect.DeepEqual(got.Models, wantModels) {
		t.Fatalf("codex 账本：%+v\nmodels=%+v", got, got.Models)
	}
}
