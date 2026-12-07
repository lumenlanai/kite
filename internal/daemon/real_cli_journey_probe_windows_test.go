//go:build windows

package daemon

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// Start the installed OpenCode through the same ConPTY factory used by the
// daemon, then verify input reaches its live TUI. No model request is sent
// unless a second, explicit interaction opt-in is present.
func TestRealCLIJourneyWindowsOpenCodeTUI(t *testing.T) {
	requireRealCLI(t)
	bin, ok := resolveAgentBin("opencode")
	if !ok {
		t.Fatal("installed OpenCode unavailable")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	spec := ttySpecFor("opencode")
	sess, err := newTermSession(sup, "windows-journey-tui", spec, bin, spec.startupArgs, t.TempDir(), nil, 120, 40)
	if err != nil {
		t.Fatal(err)
	}
	ps, ok := sess.(*ptySession)
	if !ok {
		t.Fatalf("not a real terminal session: %T", sess)
	}
	done := make(chan struct{})
	go func() { defer close(done); ps.Run() }()
	t.Cleanup(func() {
		_ = ps.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("isolated OpenCode did not stop")
		}
	})
	waitScreen := func(contains string, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			raw, _, _, _ := ps.Snapshot()
			if strings.Contains(stripANSI(raw), contains) {
				return true
			}
			select {
			case <-done:
				return false
			case <-time.After(100 * time.Millisecond):
			}
		}
		return false
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && !ps.bracketedPasteOn() {
		select {
		case <-done:
			t.Fatal("OpenCode exited before terminal readiness")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !ps.bracketedPasteOn() {
		t.Fatal("OpenCode did not enable its terminal input mode")
	}
	if !waitScreen("Ask anything", 30*time.Second) {
		t.Fatal("OpenCode did not render its input screen")
	}
	// The installed CLI can display its own update dialog over the editor.
	// Dismiss only the observed optional update prompt; never accept an update,
	// tool permission, provider login, or another unrecognized modal.
	raw, _, _, _ := ps.Snapshot()
	if screen := stripANSI(raw); strings.Contains(screen, "Update Available") && strings.Contains(screen, "Skip") {
		if err = ps.WriteInput([]byte{0x1b}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(interruptFlushDelay)
		if err = ps.WriteInput([]byte{0x1b}); err != nil {
			t.Fatal(err)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			raw, _, _, _ = ps.Snapshot()
			if !strings.Contains(stripANSI(raw), "Update Available") {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if strings.Contains(stripANSI(raw), "Update Available") {
			t.Fatal("optional OpenCode update dialog did not close")
		}
		t.Log("dismissed the optional OpenCode update dialog without installing")
	}
	const draft = "Join these three uppercase words using underscores: KITE, JOURNEY, READY. Reply only the joined text. Do not use tools."
	if err = ps.WriteInput([]byte(draft)); err != nil {
		t.Fatal(err)
	}
	if !waitScreen("Join these three", 10*time.Second) {
		raw, _, _, _ := ps.Snapshot()
		t.Fatalf("draft did not reach the real OpenCode input line; isolated terminal: %q", stripANSI(raw))
	}
	t.Log("ConPTY started; real OpenCode rendered the draft input")
	if os.Getenv("KITE_REAL_CLI_INTERACTION") != "1" {
		return
	}
	// The expected output is absent from the prompt, so input echo cannot pass.
	if err = ps.WriteInput([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	if !waitScreen("KITE_JOURNEY_READY", 60*time.Second) {
		t.Fatal("no expected response to the single bounded OpenCode request")
	}
	t.Log("real OpenCode returned the expected response after submitted input")

	// KZ2 v3 第 6 步：按生产路径起（插件桥 + MCP 端点 + 预编译 daemon），依次核 W3/W8、W6、一轮与导出一致、W4/W5、换模型、W9。
	t.Run("production launch", func(t *testing.T) {
		model, to := os.Getenv("KITE_REAL_CLI_OPENCODE_MODEL"), os.Getenv("KITE_REAL_CLI_OPENCODE_SWITCH_MODEL")
		if model == "" || to == "" || model == to {
			t.Fatal("set KITE_REAL_CLI_OPENCODE_MODEL and a different KITE_REAL_CLI_OPENCODE_SWITCH_MODEL")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		sup, ps, sid := startRealOpenCode(t, ctx, wire.SessionStart{Model: model}) // 返回即 W3 / W8：桥的问候帧已被收下
		screen := func() string { r, _, _, _ := ps.Snapshot(); return stripANSI(r) }
		wait := func(what string, d time.Duration, ok func() bool) {
			for end := time.Now().Add(d); !ok(); time.Sleep(200 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("%s；屏幕：%q", what, screen())
				}
			}
		}
		deliver := func(id, text string, join bool) wire.TermDelivered {
			cmd := wire.TermDeliver{SessionID: sid, DeliveryID: id, Text: text, Generation: "g-" + id, Source: "web", Join: join}
			if join {
				cmd.WhenBusy = "interject"
			}
			got := sup.deliverOnce(cmd)
			for end := time.Now().Add(30 * time.Second); got.Outcome == wire.DeliverWaiting && time.Now().Before(end); got = sup.deliverOnce(cmd) {
				time.Sleep(200 * time.Millisecond)
			}
			return got
		}
		// W6：空闲且输入框为空可以发；输入框有字就等草稿。
		wait("空闲时应可以发", 30*time.Second, func() bool { r, _ := sup.deliveryWait(ps, "opencode"); return r == "" })
		const draft = "KZ2B draft probe"
		_ = ps.WriteInput([]byte(draft))
		wait("有草稿时应是 waiting_draft", 10*time.Second, func() bool { r, _ := sup.deliveryWait(ps, "opencode"); return r == wire.WaitDraft })
		_ = ps.WriteInput(bytes.Repeat([]byte{0x7f}, len(draft)))
		wait("草稿应删干净", 10*time.Second, func() bool { r, _ := sup.deliveryWait(ps, "opencode"); return r == "" })

		// 一轮：送达只认收件箱计数，结束后导出回放与实时投影逐条一致（W10）。
		if got := deliver("oc-one", "Reply exactly KZW_ONE_OK. Do not use tools.", false); got.Outcome != wire.DeliverWritten {
			t.Fatalf("第一条没送达：%+v", got)
		}
		brief := func(items []wire.ConvItem) (out []string) {
			for _, it := range items {
				out = append(out, it.Kind+"|"+it.ActionKind+"|"+it.State+"|"+strings.TrimSpace(it.Text))
			}
			return out
		}
		turnDone := func() bool {
			for _, it := range ps.conversationSnapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
				if it.Kind == wire.ConvKindTurn && it.State == "done" {
					return true
				}
			}
			return false
		}
		wait("第一轮应在投影里结束", 120*time.Second, turnDone)
		time.Sleep(2 * time.Second)
		sup.mu.Lock()
		native := sup.sessMeta[sid].archiveID
		sup.mu.Unlock()
		exp, err := ps.openCodeConv.export(ctx, native)
		replay := convproj.New(convproj.Options{SessionID: "replay", Vendor: convproj.VendorOpenCode, Version: "2.2.6"})
		if err != nil || replay.ReplayOpenCodeExport(exp) != nil {
			t.Fatalf("导出不可回放：%v", err)
		}
		live, back := brief(ps.conversationSnapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items), brief(replay.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items)
		if strings.Join(live, "\n") != strings.Join(back, "\n") {
			t.Fatalf("导出回放与实时投影不一致：\nlive=%q\nexport=%q", live, back)
		}

		// W5：忙时立即发送是 steer（native_queued）、当前一轮不被打断；W4：强制送达与 relay 同一序列
		// （term.input：ESC → 300 ms → ESC）之后马上处理插进来的那条（Q3）。
		if got := deliver("oc-long", "Write the integers from 1 to 600, one per line, digits only. Do not use tools.", false); got.Outcome != wire.DeliverWritten {
			t.Fatalf("长任务没送达：%+v", got)
		}
		wait("应在数数", 90*time.Second, func() bool { sc := screen(); return strings.Contains(sc, "45") && strings.Contains(sc, "46") })
		_, before := openCodeInputState(ps)
		if got := deliver("oc-steer", "Stop counting and reply only KZSTEER plus OK joined by an underscore.", true); got.Outcome != wire.DeliverWritten || got.Reason != "native_queued" {
			t.Fatalf("忙时插话没写入：%+v", got)
		}
		if _, after := openCodeInputState(ps); after <= before || strings.Contains(screen(), "KZSTEER_OK") {
			t.Fatalf("插话应被收件箱收下且不打断当前一轮（%d→%d）", before, after)
		}
		sup.WriteTermInput(wire.TermInput{SessionID: sid}, []byte{0x1b})
		time.Sleep(300 * time.Millisecond)
		sup.WriteTermInput(wire.TermInput{SessionID: sid}, []byte{0x1b})
		wait("强制送达后应处理插话", 90*time.Second, func() bool { return strings.Contains(screen(), "KZSTEER_OK") })

		// 对话中换模型：结论与快照只认读回。
		wait("这一轮应结束", 90*time.Second, func() bool { r, _ := sup.deliveryWait(ps, "opencode"); return r == "" })
		res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: "oc-win-switch", Model: to})
		if o := realOpenCodeOptions(sup, sid); res.Outcome != wire.SwitchOutcomeApplied || o.Model != to || o.Source != wire.RuntimeSourceReadback {
			t.Fatalf("换到 %s：%+v，快照 %+v", to, res, o)
		}
		// W9：对话关掉后不留桥子进程。
		_ = ps.ForceKill()
		exe := os.Getenv("KITE_PREBUILT_DAEMON")
		query := `@(Get-CimInstance Win32_Process -Filter "Name='` + filepath.Base(exe) + `'" | ?{ $_.ExecutablePath -eq '` + exe + `' -and $_.CommandLine -like '*--signal bridge*' }).Count`
		wait("桥子进程应随对话退出", 15*time.Second, func() bool {
			out, err := exec.Command("powershell", "-NoProfile", "-Command", query).Output()
			return err == nil && strings.TrimSpace(string(out)) == "0"
		})
	})
}

// Runs the installed CLI through the production probe; this is a zero-inference
// version check, separate from synthetic cmd.exe quotation fixtures.
func TestRealCLIJourneyWindowsInstalledScan(t *testing.T) {
	requireRealCLI(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info := probeOneAgent(ctx, "opencode", []string{"opencode"})
	if !info.Installed || info.Diagnostic == nil || info.Diagnostic.VersionStatus != "ok" || info.Diagnostic.Version == "" {
		t.Fatalf("installed OpenCode scan failed: %+v", info.Diagnostic)
	}
	t.Logf("real OpenCode: wrapper=%s version=%s duration=%dms", info.Diagnostic.Wrapper, info.Diagnostic.Version, info.Diagnostic.DurationMS)
}
