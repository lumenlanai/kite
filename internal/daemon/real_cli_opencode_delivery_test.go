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
