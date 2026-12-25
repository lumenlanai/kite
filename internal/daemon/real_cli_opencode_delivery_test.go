//go:build !windows

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// TestRealCLIOpenCodeDelivery exercises the actual daemon/PTy path, including an
// argv initial prompt, bridge-counted submission confirmation and two later messages (KZ2 v3 I3、W4)。
func TestRealCLIOpenCodeDelivery(t *testing.T) {
	requireRealCLI(t)
	for _, k := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(t.TempDir(), strings.ToLower(k))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(k, dir)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	first := "DAB1_OC_FIRST"
	p, ps, sid := startRealOpenCode(t, ctx, wire.SessionStart{InitialPrompt: "Reply exactly " + first + ". Do not use tools."})
	wait := func(label string, limit time.Duration, pred func() bool) {
		t.Helper()
		end := time.Now().Add(limit)
		for time.Now().Before(end) {
			if pred() {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("%s timed out; screen=%s", label, screenText(ps))
	}
	// 屏上首轮标记会出现三处：会话标题（取自首句，如「DAB1_OC_FIRST exact reply」）、用户那句、回复。
	// 只数到两处时回复还没出来，这一轮还在跑，接着送的消息会被判没提交（2026-11-06 实测）。
	wait("initial reply", 120*time.Second, func() bool { return strings.Count(screenText(ps), first) >= 3 })
	deliver := func(cmd wire.TermDeliver) (got wire.TermDelivered) {
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if got = p.deliverOnce(cmd); got.Outcome != wire.DeliverWaiting {
				break
			}
		}
		return got
	}
	for i, marker := range []string{"DAB1_OC_NEXT_A", "DAB1_OC_NEXT_B"} {
		got := deliver(wire.TermDeliver{SessionID: sid, DeliveryID: marker, Text: "Reply exactly " + marker + ". Do not use tools.", Generation: "g-" + marker, Source: "web", WhenBusy: "queue"})
		if got.Outcome != wire.DeliverWritten {
			t.Fatalf("message %d: %+v screen=%s", i+1, got, screenText(ps))
		}
		wait("reply "+marker, 120*time.Second, func() bool { return strings.Count(screenText(ps), marker) >= 2 })
	}

	// 框里是一段没提交、账本记为没送成的长文：新编号送达先清掉它，只收到一次；账本里没有的字原样留下。
	t.Run("leftover text", func(t *testing.T) {
		idle := func() bool { _, state := ps.convProj.CurrentTurn(); return state != wire.ConvTurnRunning }
		wait("idle", 120*time.Second, idle)
		box := func() string { b, _ := ps.deliveryInputBox("opencode"); return b }
		paste := func(text string) {
			t.Helper()
			if _, _, err := p.txPaste(ps, text); err != nil {
				t.Fatal(err)
			}
			end := time.Now().Add(10 * time.Second)
			for box() != squeezeSpaces(text) {
				if time.Now().After(end) {
					t.Fatalf("框读出来对不上：box=%q want=%q screen=%s", box(), squeezeSpaces(text), screenText(ps))
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
		text := strings.Repeat("this is a long note that was never sent, so it has a lot of spaces in it. ", 5) +
			"中英文混排 mixed English words 和路径 /tmp/demo/report.md、数字 12345。请不要调用任何工具，只回复一个词 OK。暗号是 KZLEFT。"
		paste(text)
		ledger, err := loadDeliveryLedger(p.deliveryDir(sid)) // 此刻空闲，没有别的送达在写账本
		if err != nil {
			t.Fatal(err)
		}
		ledger.Entries = append(ledger.Entries, deliveryEntry{ID: "oc-left", Hash: "oc-left", Stage: "entered", Outcome: wire.DeliverFailed,
			Reason: wire.DeliverReasonSubmitNotTaken, Text: text, EchoForm: squeezeSpaces(text), AcceptedAt: time.Now()})
		if err := saveDeliveryLedger(p.deliveryDir(sid), ledger); err != nil {
			t.Fatal(err)
		}
		got := deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "oc-again", Text: text, Generation: "g-again", Source: "web"})
		if got.Outcome != wire.DeliverWritten {
			t.Fatalf("残留应被清掉再写：%+v screen=%s", got, screenText(ps))
		}
		received := func() (n int) {
			for _, it := range ps.conversationSnapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
				if it.Kind == wire.ConvKindUser {
					n += strings.Count(it.Text, "KZLEFT")
				}
			}
			return n
		}
		wait("leftover delivered", 60*time.Second, func() bool { return received() > 0 })
		wait("idle after leftover", 120*time.Second, idle)
		if n := received(); n != 1 {
			t.Fatalf("应只收到一次，得 %d", n)
		}
		own := "这几个字是用户自己写在框里的，账本里没有，一个都不能动。"
		paste(own)
		if got := p.deliverOnce(wire.TermDeliver{SessionID: sid, DeliveryID: "oc-own", Text: "不该写进去", Generation: "g-own", Source: "web"}); got.Outcome != wire.DeliverWaiting || got.Reason != wire.WaitDraft {
			t.Fatalf("用户的字应让消息等着：%+v", got)
		}
		time.Sleep(time.Second)
		if box() != squeezeSpaces(own) {
			t.Fatalf("用户的字被动过：%q", box())
		}
		for n := 0; box() != "" && n < 5; n++ {
			if err := p.txWrite(ps, eraseInputBytes("opencode", len([]rune(box())))); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
		}
	})

	t.Run("force deliver", func(t *testing.T) {
		// 忙时立即发送是 steer（native_queued）；强制送达同 relay：ESC → 300 ms → ESC，2 s 内打断、插话只出现一次（W4、Q3）。
		long := deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "oc-long", Text: "Write the integers from 1 to 600, one per line, digits only. Do not use tools.", Generation: "g-long", Source: "web"})
		wait("busy counting", 90*time.Second, func() bool { sc := screenText(ps); return strings.Contains(sc, "45") && strings.Contains(sc, "46") })
		_, before := openCodeInputState(ps)
		steer := deliver(wire.TermDeliver{SessionID: sid, DeliveryID: "oc-steer", Text: "Stop counting and reply only KZSTEER plus OK joined by an underscore.", Generation: "g-steer", Source: "web", Join: true, WhenBusy: "interject"})
		if _, after := openCodeInputState(ps); long.Outcome != wire.DeliverWritten || steer.Outcome != wire.DeliverWritten || steer.Reason != "native_queued" || after <= before {
			t.Fatalf("忙时插话应写入并被收件箱收下：long=%+v steer=%+v enqueued %d→%d", long, steer, before, after)
		}
		count := func(state, text string) (n int) {
			for _, it := range ps.conversationSnapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
				if state != "" && it.Kind == wire.ConvKindTurn && it.State == state || text != "" && it.Kind == wire.ConvKindUser && strings.Contains(it.Text, text) {
					n++
				}
			}
			return n
		}
		p.WriteTermInput(wire.TermInput{SessionID: sid}, []byte{0x1b})
		time.Sleep(300 * time.Millisecond)
		p.WriteTermInput(wire.TermInput{SessionID: sid}, []byte{0x1b})
		wait("interrupted within 2 s", 2*time.Second, func() bool { return count("interrupted", "") > 0 })
		wait("steer handled after force deliver", 90*time.Second, func() bool { return strings.Contains(screenText(ps), "KZSTEER_OK") })
		if n := count("", "KZSTEER plus OK"); n != 1 {
			t.Fatalf("插进来的那条在对话里应只出现一次，得 %d", n)
		}
	})
}
