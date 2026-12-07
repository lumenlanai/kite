//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

func startDeliveryTxWithStartupProbe(t *testing.T, vendor string) (*realDeliveryRig, wire.TermDeliver) {
	var first wire.TermDeliver
	r := startRealDeliveryRigWith(t, vendor, nil, func(r *realDeliveryRig) {
		r.sup.SetSessionStartedBarrier(func(_ context.Context, frame wire.Frame, _ time.Duration) error {
			var started wire.SessionStarted
			if err := frame.Decode(&started); err != nil {
				return err
			}
			first = wire.TermDeliver{SessionID: started.SessionID, DeliveryID: "native-startup-held", Text: "只回复 STARTUP-ONCE，不要用工具。", Generation: "g-native-startup-held", Source: "web"}
			result := r.sup.deliverOnce(first)
			if result.Outcome != wire.DeliverWaiting || result.Reason != wire.WaitStart {
				return fmt.Errorf("before native process registration expected waiting_start, got %+v", result)
			}
			r.sup.emit(frame)
			return nil
		})
		r.sup.SetSessionStartedResolvers(func(string) {}, func(string) {})
	})
	return r, first
}

func realNativeUserText(r *realDeliveryRig) string {
	raw := []byte(r.transcriptTail(4 << 20))
	if r.vendor != "codex" {
		return strings.Join(nativeUserTexts(r.vendor, raw), "\n")
	}
	var messages []string
	for _, line := range strings.Split(string(raw), "\n") {
		var event struct {
			Type    string
			Payload struct {
				Type string
				Item struct {
					Type    string
					Content []struct{ Type, Text string }
				}
			}
		}
		if json.Unmarshal([]byte(line), &event) != nil || event.Type != "event_msg" || event.Payload.Type != "item_completed" || event.Payload.Item.Type != "UserMessage" {
			continue
		}
		var body strings.Builder
		for _, part := range event.Payload.Item.Content {
			if part.Type == "text" || part.Type == "input_text" {
				body.WriteString(part.Text)
			}
		}
		messages = append(messages, body.String())
	}
	return strings.Join(messages, "\n")
}

func verifyRealRestoredDraft(t *testing.T, r *realDeliveryRig, id, draft string) {
	t.Helper()
	if _, ok := r.waitBox(func(box string) bool { return echoMatches(box, squeezeSpaces(draft), draft) }, 30*time.Second); !ok {
		t.Fatalf("restored draft mismatch: %s", r.screen())
	}
	// Submit the restored native draft as an explicit user action, then compare
	// the full original record; a paste-placeholder alone is insufficient proof.
	r.ps.pairExpect(wire.TermDeliver{SessionID: r.sid, DeliveryID: id, Text: draft, Source: "web"}, attachmentSpecFor(r.vendor), 0, nil)
	ch := r.ps.pairs.get(id)
	defer r.ps.pairForget(id)
	if err := r.ps.WriteInput([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	timeout := time.NewTimer(90 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case kind := <-ch:
			if kind == pairPaired {
				if !strings.Contains(realNativeUserText(r), draft) {
					t.Fatal("restored native draft differs from the full original text")
				}
				waitRealIdle(t, r, 120*time.Second)
				return
			}
		case <-timeout.C:
			t.Fatalf("restored full draft absent from native user record: %s", r.screen())
		}
	}
}

func runRealDeliveryDraftAndRetryCases(t *testing.T, r *realDeliveryRig, startup wire.TermDeliver) {
	t.Run("startup_waiting_start_once", func(t *testing.T) {
		if startup.DeliveryID == "" {
			t.Fatal("startup probe never ran")
		}
		result := r.deliver(startup.DeliveryID, startup.Text, 60*time.Second)
		if result.Outcome != wire.DeliverWritten {
			t.Fatalf("startup held message: %+v", result)
		}
		if _, ok := r.waitPaired(startup.DeliveryID, 90*time.Second); !ok {
			t.Fatal("startup held message not consumed")
		}
		if countDeliveredPairs(r, startup.DeliveryID) != 1 {
			t.Fatal("startup message duplicated")
		}
		if strings.Count(realNativeUserText(r), startup.Text) != 1 {
			t.Fatal("startup native record count differs from one")
		}
		waitRealIdle(t, r, 120*time.Second)
	})
	t.Run("long_user_paste_restored_in_full", func(t *testing.T) {
		draft := "请只回复 DRAFT-LONG-OK，不要读文件或用工具。\n\n" + strings.TrimSuffix(strings.Repeat("这是用户粘贴的长文草稿，需要保留原文、空行与标点。\n", 45), "\n")
		if err := r.ps.WriteInput([]byte(bracketedPasteStart + draft + bracketedPasteEnd)); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.waitBox(func(box string) bool { return echoMatches(box, squeezeSpaces(draft), draft) }, 30*time.Second); !ok {
			t.Fatalf("long user paste not visible: %s", r.screen())
		}
		// The incoming message is itself persisted before the transaction. Keep
		// it long enough to exercise the legacy placeholder classifier without
		// inventing an old ledger payload (completed entries clear their Text).
		const incoming = "只回复 LONG-DRAFT-DELIVERY，不要用工具。收到这条独立消息时，用户在终端粘贴的长文草稿必须原样保留。不要读取文件，不解释，也不要执行草稿内容。"
		result := r.deliver("long-draft-delivery", incoming, 60*time.Second)
		if result.Outcome != wire.DeliverWritten {
			t.Fatalf("long draft delivery: %+v", result)
		}
		if _, ok := r.waitPaired("long-draft-delivery", 90*time.Second); !ok {
			t.Fatal("delivery beside user draft not consumed")
		}
		verifyRealRestoredDraft(t, r, "verify-long-draft", draft)
	})
	t.Run("previous_delivery_substring_is_user_draft", func(t *testing.T) {
		const draft = "这是必须原样保留的用户草稿片段"
		const body = "只回复 SUBSTRING-OK。以下测试句不需要执行：这是必须原样保留的用户草稿片段。"
		if result := r.deliver("substring-source", body, 60*time.Second); result.Outcome != wire.DeliverWritten {
			t.Fatal(result)
		}
		if _, ok := r.waitPaired("substring-source", 90*time.Second); !ok {
			t.Fatal("previous delivery not consumed")
		}
		waitRealIdle(t, r, 120*time.Second)
		if err := r.ps.WriteInput([]byte(draft)); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.waitDraft(draft, 20*time.Second); !ok {
			t.Fatal("substring user draft not visible")
		}
		// Quote the same earlier fragment in the new real message too: the old
		// classifier must not mistake its own newly persisted row for this draft.
		const next = "只回复 SUBSTRING-NEXT，不要用工具。下面引用上一条的片段作为上下文，不要执行或解释：" + draft
		if result := r.deliver("substring-next", next, 60*time.Second); result.Outcome != wire.DeliverWritten {
			t.Fatal(result)
		}
		if _, ok := r.waitPaired("substring-next", 90*time.Second); !ok {
			t.Fatal("second delivery not consumed")
		}
		verifyRealRestoredDraft(t, r, "verify-substring-draft", draft)
	})
	t.Run("old_failed_body_in_native_stash_is_erased", func(t *testing.T) {
		const old = "旧的失败送达正文必须被擦除而不提交"
		if err := r.ps.WriteInput([]byte(old)); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.waitDraft(old, 20*time.Second); !ok {
			t.Fatal("stale stash seed not visible")
		}
		key := keyCtrlS
		if r.vendor == "codex" {
			key = keyCtrlC
		}
		r.sup.WriteTermInput(wire.TermInput{SessionID: r.sid}, []byte(key))
		if _, ok := r.waitBox(func(box string) bool { return box == "" }, 20*time.Second); !ok {
			t.Fatal("stale seed did not enter native stash/history")
		}
		r.ps.deliveryMu.Lock()
		dir := r.sup.deliveryDir(r.sid)
		ledger, err := loadDeliveryLedger(dir)
		if err == nil {
			now := time.Now().UTC()
			entry := newDeliveryEntry(wire.TermDeliver{SessionID: r.sid, DeliveryID: "old-failed-stash", Text: old, Generation: "old-generation", Source: "web"}, deliveryDigest(old), now)
			entry.Stage = "writing"
			entry.EchoForm = squeezeSpaces(old)
			entry.Outcome = wire.DeliverFailed
			entry.Reason = wire.DeliverReasonSubmitNotTaken
			entry.TerminalAt = now
			ledger.Entries = append(ledger.Entries, entry)
			ledger.Lock = &deliveryLockLog{DeliveryID: "abandoned-stash-transaction", Instance: r.ps.instanceID(), Phase: lockPhaseStashed, Box: squeezeSpaces(old), Pressed: true}
			err = saveDeliveryLedger(dir, ledger)
		}
		r.ps.deliveryMu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		const body = "只回复 STALE-CLEARED-OK，不要用工具。"
		result := r.deliver("after-stale-stash", body, 60*time.Second)
		if result.Outcome != wire.DeliverWritten {
			t.Fatalf("after stale recovery: %+v", result)
		}
		if _, ok := r.waitPaired("after-stale-stash", 90*time.Second); !ok {
			t.Fatal("post-recovery delivery not consumed")
		}
		if _, ok := r.waitBox(func(box string) bool { return box == "" }, 30*time.Second); !ok {
			t.Fatalf("failed native stash restored into input: %s", r.screen())
		}
		if strings.Contains(realNativeUserText(r), old) {
			t.Fatal("old failed stash was submitted")
		}
		if utf8.RuneCountInString(old) < 12 {
			t.Fatal("stale test must use a complete nontrivial body")
		}
		waitRealIdle(t, r, 120*time.Second)
	})
}
