package daemon

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// C3 输入框不变量：残留识别与擦除按键可按纯函数。
func TestStaleLedgerBoxRecognizesDeliveredText(t *testing.T) {
	now := time.Now()
	ledger := &deliveryLedger{Entries: []deliveryEntry{
		{ID: "d1", Text: "这是一条早就送过的云鸢消息", EchoForm: "这是一条早就送过的云鸢消息", Stage: "writing", AcceptedAt: now},
		{ID: "d2", Text: "", Stage: "entered"},
	}}
	if at, ok := staleLedgerBox(ledger, "这是一条早就送过的云鸢消息"); !ok || at != 0 {
		t.Fatalf("应认出账本里的旧正文：at=%d ok=%v", at, ok)
	}
	if _, ok := staleLedgerBox(ledger, "用户自己写的草稿"); ok {
		t.Fatal("用户草稿不应被当成云鸢残留")
	}
	if _, ok := staleLedgerBox(ledger, ""); ok {
		t.Fatal("空输入框不是残留")
	}
	// 超期条目不再比对：旧账本不追着用户当前输入乱删。
	old := &deliveryLedger{Entries: []deliveryEntry{{Text: "很久以前的消息", TerminalAt: now.Add(-25 * time.Hour)}}}
	if _, ok := staleLedgerBox(old, "很久以前的消息"); ok {
		t.Fatal("24 小时之前的送达不应再被当作残留")
	}
	// C5 第 2 条：已结算为没确认、但正文留在框里的云鸢消息，按当时看到的样子或够长的原文尾段认作残留。
	long := strings.Repeat("一条没送成的云鸢长消息，", 12)
	residue := &deliveryLedger{Entries: []deliveryEntry{{ID: "r1", EchoForm: squeezeSpaces(long), Residue: "没送成的云鸢长消息，", Stage: "entered", Outcome: wire.DeliverNotConfirmed, Reason: "echo_mismatch", TerminalAt: now}}}
	if at, ok := staleLedgerBox(residue, "没送成的云鸢长消息，"); !ok || at != 0 {
		t.Fatalf("留在框里的残留应被认出：at=%d ok=%v", at, ok)
	}
	tail := string([]rune(squeezeSpaces(long))[30:])
	if _, ok := staleLedgerBox(residue, tail); !ok {
		t.Fatal("长消息只露出的尾段应被认作残留")
	}
	markStaleDelivery(residue, 0, now)
	if _, ok := staleLedgerBox(residue, "没送成的云鸢长消息，"); ok || residue.Entries[0].Outcome != wire.DeliverNotConfirmed {
		t.Fatalf("擦掉之后不再追着删，原回执不变：%+v", residue.Entries[0])
	}
	imageResidue := &deliveryLedger{Entries: []deliveryEntry{{ID: "image", Residue: "[Image#1]", Outcome: wire.DeliverNotConfirmed, TerminalAt: now}}}
	if at, ok := staleLedgerBox(imageResidue, "[Image #1]", "image"); !ok || at != 0 {
		t.Fatal("same-ID late image residue must be recognized")
	}
	imageResidue.Entries[0].Residue = "user text[Image#1]"
	if _, ok := staleLedgerBox(imageResidue, "user text[Image#1]", "image"); ok {
		t.Fatal("same-ID text residue must remain excluded")
	}
	markStaleDelivery(ledger, 0, now)
	if ledger.Entries[0].Outcome != wire.DeliverFailed || ledger.Entries[0].Reason != wire.DeliverReasonSubmitNotTaken {
		t.Fatalf("旧送达应记 failed/submit_not_taken：%+v", ledger.Entries[0])
	}
}

func TestEraseInputBytesUsesVendorSpec(t *testing.T) {
	for _, spec := range wire.SupportedVendors {
		keys := ttySpecFor(spec.Vendor).eraseInputKeys
		want := "\x7f\x7f"
		if len(keys) > 0 {
			want = keys[0] + keys[0]
		}
		if got := eraseInputBytes(spec.Vendor, 2); got != want {
			t.Errorf("%s erase keys = %q, want %q", spec.Vendor, got, want)
		}
	}
}

func TestStaleLedgerBoxRejectsUserDraft(t *testing.T) {
	const long = "这是一条已记录回显但是尚未确认提交的云鸢长消息，用户的其他文字不能被删除，而且必须完整保留原文。"
	cases := []struct{ name, text, echo, box, outcome, exclude string }{
		{"unrecorded_claude_paste", long, long, "[Pasted text #9 +3 lines]", "", ""},
		{"unrecorded_codex_paste", long, long, "[PastedContent 180 chars]", "", ""},
		{"user_substring", long, long, "已记录回显但是尚未确认", "", ""},
		{"confirmed_short_sentence", "继续", "继续", "继续", wire.DeliverDelivered, ""},
		{"confirmed_full_text", long, long, long, wire.DeliverDelivered, ""},
		{"current_delivery_id", long, long, long, "", "old"},
		{"unconfirmed_short_sentence", "继续", "继续", "继续", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &deliveryLedger{Entries: []deliveryEntry{{ID: "old", Text: tc.text, EchoForm: tc.echo, Outcome: tc.outcome, AcceptedAt: time.Now()}}}
			if _, ok := staleLedgerBox(ledger, tc.box, tc.exclude); ok {
				t.Fatalf("user draft recognized as stale: %q", tc.box)
			}
		})
	}
	// 记过残留的条目：短的尾段、从中间截的一段都可能是用户自己的字，照旧不认。
	for name, box := range map[string]string{"residue_short_tail": "必须完整保留原文。", "residue_middle": "用户的其他文字不能被删除，而且必须完整"} {
		t.Run(name, func(t *testing.T) {
			ledger := &deliveryLedger{Entries: []deliveryEntry{{ID: "old", EchoForm: squeezeSpaces(long), Residue: "完全不同的样子", Stage: "entered", Outcome: wire.DeliverNotConfirmed, TerminalAt: time.Now()}}}
			if _, ok := staleLedgerBox(ledger, box); ok {
				t.Fatalf("user draft recognized as residue: %q", box)
			}
		})
	}
	t.Run("exact_recorded_placeholder", func(t *testing.T) {
		ledger := &deliveryLedger{Entries: []deliveryEntry{{ID: "old", Text: long, EchoForm: "[Pasted text #4 +3 lines]", AcceptedAt: time.Now()}}}
		if _, ok := staleLedgerBox(ledger, "[Pasted text #4 +3 lines]"); !ok {
			t.Fatal("exact recorded placeholder not recognized")
		}
	})
}

func TestDraftWithoutVerifiedStashKeyWaits(t *testing.T) {
	sup := NewProcSupervisor(t.Context(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	w := &promptWriteRecorder{}
	ps := newPTYSession(sup, "s-draft-qwen", ttySpecFor("qwen-code"), "", w, 100, 30)
	t.Cleanup(func() { closeFixtureEmulator(ps) })
	ps.convVendor = "qwen-code"
	sup.sessions[ps.sessionID] = ps
	sup.sessMeta[ps.sessionID] = sessionMeta{agent: "qwen-code", vendor: "qwen-code"}
	installEgressGuard(t, ps.sessionID)
	const hint = "\x1b[48;2;212;212;212m \x1b[38;2;108;112;134;49m Type your message or @path/to/file\x1b[m" // cursor cell, then the grey placeholder
	show := func(screen string) {
		filter := newSecretOutputFilter(ps.sessionID, 0)
		ps.emitOutput(filter.Filter([]byte("\x1b[2J\x1b[HQwen Code\r\n"+screen), "test").Join(filter.Flush("test")))
	}
	deliver := func(id, gen string) wire.TermDelivered {
		return sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: id, Text: "host message", Generation: gen, Source: "web"})
	}
	// D3-1
	show("────\r\n> keep this draft\r\n────\r\n")
	if res := deliver("d-draft", "g-draft"); res.Outcome != wire.DeliverWaiting || res.Reason != wire.WaitDraft || len(writesOf(w, "")) != 0 {
		t.Fatalf("user draft without a verified stash key: %+v writes=%d", res, len(writesOf(w, "")))
	}
	// D3-2
	show("────\r\n> " + hint + "\r\n────\r\n")
	if res := deliver("d-clear", ""); res.Outcome != wire.DeliverReady || len(writesOf(w, "")) != 0 {
		t.Fatalf("cleared composer: %+v", res)
	}
	// D3-3
	const stale = "云鸢上一条没送成的旧消息正文还在框里"
	old := newDeliveryEntry(wire.TermDeliver{DeliveryID: "d-old", Text: stale}, deliveryDigest(stale), time.Now())
	old.EchoForm = stale
	if err := saveDeliveryLedger(sup.deliveryDir(ps.sessionID), deliveryLedger{Entries: []deliveryEntry{old}}); err != nil {
		t.Fatal(err)
	}
	show("────\r\n> " + stale + "\r\n────\r\n")
	if res := deliver("d-stale", ""); res.Outcome != wire.DeliverReady {
		t.Fatalf("Kite's own stale text was held as a draft: %+v", res)
	}
	// D3-6: the value is drawn in two parts, so only the rendered screen holds it whole.
	show("\x1b[2;15H48213-quietly\x1b[2;1Hzebra-lantern-\r\n────\r\n> " + hint + "\r\n────\r\n")
	if snap, _, _, _ := ps.Snapshot(); strings.Contains(string(snap), egressValue) || strings.Contains(string(snap), "\x1b[38;2;108;112;134") {
		t.Fatal("the masked plain-text snapshot branch was not reached")
	}
	if box, ok := ps.deliveryInputBox("qwen-code"); box != "" || !ok {
		t.Fatalf("masked screen composer = %q, %t", box, ok)
	}
	if res := deliver("d-masked", ""); res.Outcome != wire.DeliverReady || len(writesOf(w, "")) != 0 {
		t.Fatalf("placeholder under masking: %+v", res)
	}
	// D3-7
	show("────\r\n\x1b[3;17H48213-quietly\x1b[3;1H> zebra-lantern-\r\n────\r\n")
	if box, ok := ps.deliveryInputBox("qwen-code"); ok || box != "" {
		t.Fatalf("composer holding a secret was recognized: %t", ok)
	}
}
