package daemon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

func TestOpenCodeConvExportBeforeLive(t *testing.T) {
	raw, err := os.ReadFile("../convproj/testdata/opencode/oc-a-tui-export.json")
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile("../convproj/testdata/opencode/oc-a-tui-live.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	sup := &ProcSupervisor{ctx: context.Background(), log: zap.NewNop(), sessions: map[string]adapter.Session{}, sessMeta: map[string]sessionMeta{}}
	s := &ptySession{sessionID: "s-oc", sup: sup}
	s.configureConv("opencode", "2.0.32")
	started, release := make(chan struct{}), make(chan struct{})
	s.openCodeConv.export = func(context.Context, string) ([]byte, error) { close(started); <-release; return raw, nil }
	sup.sessions[s.sessionID] = s
	sup.sessMeta[s.sessionID] = sessionMeta{vendor: "opencode", archiveID: "ses_xkgOCaTui20261105a"}
	send := func(line []byte, native string) {
		body, _ := json.Marshal(map[string]any{"sessionID": native, "event": json.RawMessage(line)})
		sup.observeOpenCodeConv(s.sessionID, body)
	}
	send([]byte(`{"type":"session.execution.started","data":{}}`), "foreign")
	if s.openCodeConv.loading {
		t.Fatal("foreign export accepted")
	}
	for _, line := range bytes.Split(events, []byte("\n")) {
		if len(line) > 0 {
			send(line, "ses_xkgOCaTui20261105a")
		}
	}
	<-started
	if len(s.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items) != 0 {
		t.Fatal("live preceded export baseline")
	}
	close(release)
	s.openCodeConv.mu.Lock()
	done := s.openCodeConv.done
	s.openCodeConv.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("export did not drain")
	}
	items := s.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items
	if len(items) < 30 {
		t.Fatalf("missing native history: %d", len(items))
	}
	seen := map[string]bool{}
	questions := 0
	for _, it := range items {
		if seen[it.ID] {
			t.Fatal("duplicate")
		}
		seen[it.ID] = true
		if it.WaitKind == wire.ConvWaitQuestion {
			questions++
			if it.Answer != "alpha" {
				t.Fatal("missing export answer")
			}
		}
	}
	if questions != 1 {
		t.Fatalf("questions=%d", questions)
	}
	if !s.finishOpenCodeConv() {
		t.Fatal("complete export marked incomplete")
	}
}
func TestOpenCodeConversationVersionSupport(t *testing.T) {
	// C5：读得出 1.x 版本的说「这个版本做不到」，读不出版本的仍是「没有可读记录」。
	const v1, none = convproj.ReasonVersionUnsupported, convproj.ReasonUnsupportedKind
	for _, tc := range []struct {
		version string
		want    bool
		reason  string
	}{{"1.18.0", false, v1}, {"1.17.14", false, v1}, {"opencode v1.19.5", false, v1}, {"2.0.32", true, ""}, {"2.2.6", true, ""},
		{"opencode v2.0.32", true, ""}, {"opencode 2.0.32", true, ""}, {"3.0.0", false, none}, {"20.0.32", false, none}, {"", false, none}} {
		p := convproj.New(convproj.Options{SessionID: "s", Vendor: convproj.VendorOpenCode, Version: tc.version})
		ok, why := p.Supported()
		info := convproj.VendorSupport(convproj.VendorOpenCode, tc.version)
		if ok != tc.want || info.Supported != tc.want || info.Reason != tc.reason || why != tc.reason {
			t.Fatalf("version=%s projection=%v discovery=%+v want reason %q", tc.version, ok, info, tc.reason)
		}
	}
}

func TestOpenCodeExportBudget(t *testing.T) {
	var b bytes.Buffer
	w := &openCodeExportWriter{buffer: &b, remaining: 4}
	if _, err := w.Write([]byte("1234")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("5")); err == nil || b.Len() != 4 {
		t.Fatal("unbounded export")
	}
}

// openCodeFakeTUI 按写入重画 OpenCode 2.x 的输入框（版面同 openCodeInputBox 认的那一种），回车时交给 onEnter。
type openCodeFakeTUI struct {
	promptWriteRecorder
	ps          *ptySession
	box         string
	onEnter     func()
	onPaste     func(string) string // 非空时由它决定贴入之后框里是什么
	beforeEnter func(string)
	delay       time.Duration // 按键生效后隔多久才画到屏上
}

func (b *openCodeFakeTUI) render() { b.draw(b.screen()) }

func (b *openCodeFakeTUI) screen() string {
	box := []rune(b.box)
	if len(box) == 0 {
		box = []rune("Ask anything...")
	}
	var rows []string
	for ; len(box) > 40; box = box[40:] { // 中文一个字占两列
		rows = append(rows, string(box[:40]))
	}
	return "\x1b[2J\x1b[H┃  " + strings.Join(append(rows, string(box)), "\n┃  ") + "\n┃\n┃  Build  DeepSeek V4.1 Flash Free\n╹" + strings.Repeat("▀", 96) + "\n  esc interrupt   ctrl+p commands"
}

func (b *openCodeFakeTUI) draw(screen string) {
	b.ps.emuMu.Lock()
	_, _ = b.ps.emu.Write([]byte(strings.ReplaceAll(screen, "\n", "\r\n")))
	b.ps.emuMu.Unlock()
	select {
	case b.ps.outputTick <- struct{}{}:
	default:
	}
}

func (b *openCodeFakeTUI) Write(data []byte) (int, error) {
	_, _ = b.promptWriteRecorder.Write(data)
	switch s := string(data); {
	case s == "\r":
		if b.beforeEnter != nil {
			b.beforeEnter(b.box)
		}
		b.box = ""
		if b.onEnter != nil {
			b.onEnter()
		}
	case strings.Contains(s, "\x7f"):
		r := []rune(b.box)
		b.box = string(r[:max(0, len(r)-strings.Count(s, "\x7f"))])
	default:
		text := strings.TrimSuffix(strings.TrimPrefix(s, bracketedPasteStart), bracketedPasteEnd)
		if b.onPaste != nil {
			b.box = b.onPaste(text)
		} else {
			b.box += text
		}
	}
	if screen := b.screen(); b.delay > 0 {
		time.AfterFunc(b.delay, func() { b.draw(screen) })
	} else {
		b.draw(screen)
	}
	return len(data), nil
}

// 没发出去的那段字晚到进了 OpenCode 的框：重试先清掉它，下一轮再写，只提交一次；框里有用户的字就一个键都不按。
func TestOpenCodeLeftoverTextIsClearedBeforeRetry(t *testing.T) {
	oldStep, oldMax := termLockStepTimeout, termLockMax
	t.Cleanup(func() { termLockStepTimeout, termLockMax = oldStep, oldMax })
	// 带空格：框读出来不带空白，按读到的字数退格删不干净。
	const text = "把 报告 第 一 节 重新 改 一 遍 then OK"
	long := strings.TrimSpace(strings.Repeat("ab ", 400))
	const late, early, garbled, typing = "晚到的残留", "赶在重试写入时才到", "没核对上、之后才画全", "读框之后用户按了键"
	for _, tc := range []struct{ name, text, box string }{ // box：重试前框里的字
		{late, text, text},
		{"空白很多的长文", long, long},
		{early, text, ""},
		{garbled, text, text},
		{typing, text, text},
		{"用户的字", text, "这是我自己正在写的另一段话，还没有写完"},
		{"混着用户的字", text, "先等一下 " + text},
		{"短得分不清", text, "继续"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beforeWrite func()
			log := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), zap.DebugLevel),
				zap.Hooks(func(e zapcore.Entry) error {
					if e.Message == "term.deliver 开始写入" && beforeWrite != nil {
						beforeWrite()
					}
					return nil
				}))
			sup := NewProcSupervisor(t.Context(), &Config{}, func(wire.Frame) {}, nil, log)
			sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
			tui := &openCodeFakeTUI{}
			// 第一次本来就要等到超时：时限缩短（比例同线上），当场重画，结果不看机器快慢。
			termLockStepTimeout, termLockMax = 80*time.Millisecond, 300*time.Millisecond
			ps := newPTYSession(sup, "s-oc-left", ttySpecFor("opencode"), "", tui, 100, 60)
			tui.ps, ps.convVendor = ps, "opencode"
			ps.openCodeConv = &openCodeConvState{bridge: &openCodeBridge{}}
			ps.convPairing = convproj.NewPairing()
			ps.pairer = convPairer{s: ps}
			defer closeFixtureEmulator(ps)
			defer time.Sleep(60 * time.Millisecond) // 等延迟的重画落完
			sup.sessions[ps.sessionID] = ps
			sup.sessMeta[ps.sessionID] = sessionMeta{agent: "opencode", vendor: "opencode", ocStandalone: true}
			var sent []string
			tui.beforeEnter = func(box string) { sent = append(sent, box) }
			tui.onEnter = func() { ps.openCodeConv.noteEnqueued() }
			tui.onPaste = func(string) string {
				if tc.name == garbled {
					return "别处的字"
				}
				return ""
			}
			tui.render()
			deliver := func(id string) wire.TermDelivered {
				return sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: id, Text: tc.text, Generation: "g-" + id, Source: "web"})
			}
			first := deliver("first")
			wantOutcome, wantReason := wire.DeliverFailed, wire.DeliverReasonSubmitNotTaken
			if tc.name == garbled {
				wantOutcome, wantReason = wire.DeliverNotConfirmed, "echo_mismatch"
			}
			if first.Outcome != wantOutcome || first.Reason != wantReason || first.Erased {
				t.Fatalf("没擦过就不能说擦净了：%+v", first)
			}
			tui.onPaste, tui.box = nil, tc.box
			if tc.name == early {
				tui.onPaste = func(body string) string { tui.onPaste = nil; return tc.text + body }
			}
			// 清理这一步用线上时限、延迟重画。
			termLockStepTimeout, termLockMax, tui.delay = oldStep, oldMax, 30*time.Millisecond
			tui.render()
			if tc.name == typing {
				beforeWrite = func() {
					beforeWrite = nil
					sup.WriteTermInput(wire.TermInput{SessionID: ps.sessionID}, []byte("x"))
				}
			}
			writes := func() int { return len(writesOf(&tui.promptWriteRecorder, "")) }
			erases := func() (n int) {
				for _, w := range tui.writes {
					n += strings.Count(w.data, "\x7f")
				}
				return n
			}
			before := writes()
			got := deliver("retry")
			switch tc.name {
			case typing:
				if got.Outcome != wire.DeliverWaiting || erases() != 0 || tui.box != tc.box+"x" {
					t.Fatalf("读框之后按过键就不能退格：%+v box=%q", got, tui.box)
				}
				return
			case late, garbled, "空白很多的长文", early:
				// 这一轮只清，一次清净；清掉的那条不再等配对。
				if got.Outcome != wire.DeliverWaiting || len(sent) != 0 || tui.box != "" {
					t.Fatalf("应只清掉、下一轮再写：%+v box=%q", got, tui.box)
				}
				if _, waiting := ps.convPairing.Text("first"); waiting {
					t.Fatal("清掉的旧条目还在等配对，同文的重发会配给它")
				}
				if tc.name == late { // 清过一次后同一段字再出现，就是用户自己的。
					tui.box = tc.box
					tui.render()
					n := writes()
					if got := deliver("retry"); got.Reason != wire.WaitDraft || writes() != n {
						t.Fatalf("清过的条目不能再认：%+v", got)
					}
					tui.box = ""
					tui.render()
				}
				tui.delay = 0 // 最后这次正常提交当场重画
				got = deliver("retry")
			default:
				if got.Outcome != wire.DeliverWaiting || got.Reason != wire.WaitDraft || writes() != before || tui.box != tc.box {
					t.Fatalf("用户的字一个键都不按：%+v box=%q", got, tui.box)
				}
				return
			}
			if got.Outcome != wire.DeliverWritten || len(sent) != 1 || sent[0] != tc.text {
				t.Fatalf("应清掉残留后只提交一次原文：%+v sent=%q", got, sent)
			}
			if _, waiting := ps.convPairing.Text("retry"); !waiting {
				t.Fatal("记录应配给重试这一条")
			}
		})
	}
	// Claude 不变：贴完框空那条仍按已擦净记。
	t.Run("claude", func(t *testing.T) {
		sup, ps, b, body, _ := claudeRecordedRig(t, "2.1.330/suggestion-hint")
		claudeReplayBefore(t, b, "03-paste.raw")
		b.segments = b.segments[:b.next] // 收下粘贴，但不重画
		ps.startupSettled()
		got := sup.deliverOnce(wire.TermDeliver{SessionID: ps.sessionID, DeliveryID: "late", Text: body, Generation: "g-late", Source: "mcp"})
		if got.Outcome != wire.DeliverFailed || got.Reason != wire.DeliverReasonSubmitNotTaken || !got.Erased {
			t.Fatalf("Claude 的回执不该变：%+v", got)
		}
	})
}

// 覆盖插件桥经过实际 MCP 端点时的握手、投影、送达计数、模型切换和断开。
// 事件夹具是第 0 步在 @win-lab 上录的 OpenCode 2.2.6 一轮插话 + 强制送达。
func TestOpenCodeBridge(t *testing.T) {
	isolateMCPSocketDir(t)
	const sid, native = "s-oc-bridge", "ses_01c2b34df0e7b897c5a0a2d0c9"
	events, err := os.ReadFile("testdata/opencode-2.2.6-bridge.jsonl")
	export, err2 := os.ReadFile("testdata/opencode-2.2.6-export.json")
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := NewProcSupervisor(ctx, &Config{Archive: true}, func(wire.Frame) {}, nil, zap.NewNop())
	usageFrames := make(chan wire.SessionUsage, 8)
	sup.SetCriticalEmitter(func(f wire.Frame) bool {
		var v wire.SessionUsage
		if f.Type == wire.TypeSessionUsage && f.Decode(&v) == nil && v.Source == wire.UsageSourceOpenCodePlugin {
			select {
			case usageFrames <- v:
			default:
			}
		}
		return true
	})
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	link := &RelayLink{ctx: ctx, cfg: sup.cfg, sup: sup, log: zap.NewNop(), send: make(chan linkItem, 64), remote: newRemoteInitiator()}
	sup.convLink = link
	link.onConvHelloAck([]string{"conv.store.v1"})
	tui := &openCodeFakeTUI{}
	ps := newPTYSession(sup, sid, ttySpecFor("opencode"), "", tui, 100, 30)
	tui.ps = ps
	tui.render()
	defer closeFixtureEmulator(ps)
	ps.configureConv("opencode", "2.2.6")
	exports := make(chan string, 16)
	ps.openCodeConv.export = func(context.Context, string) ([]byte, error) { exports <- "export"; return export, nil }
	meta := sessionMeta{agent: "opencode", vendor: "opencode", ocStandalone: true}
	sup.sessions[sid], sup.sessMeta[sid] = ps, meta
	sup.prepareRuntimeOptions(sid, meta, false, true)
	endpoint, err := startMCPEndpoint(ctx, link, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, key, _ := endpoint.identities.issue(sid, false)
	dial := func(key string) (net.Conn, *bufio.Reader, string) {
		conn, err := net.Dial("unix", endpoint.socketPath)
		if err != nil {
			t.Fatal(err)
		}
		hello, _ := json.Marshal(map[string]any{"kiteTUIBridge": map[string]string{"sessionId": sid, "sessionKey": key, "token": "t"}})
		_, _ = conn.Write(append(hello, '\n'))
		r := bufio.NewReader(conn)
		ack, _ := r.ReadString('\n')
		return conn, r, strings.TrimSpace(ack)
	}
	eventually := func(what string, ok func() bool) {
		for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	ready := func() bool { r, _ := openCodeInputState(ps); return r }
	exported := func(what string, st *openCodeConvState, done func() bool) {
		eventually(what, func() bool {
			st.mu.Lock()
			defer st.mu.Unlock()
			return !st.loading && done()
		})
	}
	// A change sealed while an acknowledged batch is still in pending freezes its items again ahead of the Rebuild.
	settled := func(st *convStream) {
		eventually("acknowledged batch not settled", func() bool {
			st.mu.Lock()
			defer st.mu.Unlock()
			return len(st.settled) == 0 && st.settling == 0 && len(st.pending) == 0
		})
	}
	nextFrame := func(link *RelayLink, typ wire.Type, into any) {
		t.Helper()
		for timeout := time.After(5 * time.Second); ; {
			select {
			case f := <-link.send:
				if f.Type == typ && f.Decode(into) == nil {
					return
				}
			case <-timeout:
				t.Fatalf("no OpenCode %s frame", typ)
			}
		}
	}
	next := func(typ wire.Type, into any) { t.Helper(); nextFrame(link, typ, into) }
	reply := func(typ wire.Type, value any) {
		frame, err := wire.NewFrame(typ, value)
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
	}
	ackBatch := func(batch wire.ConvIngest) {
		reply(wire.TypeConvIngestAck, wire.ConvIngestAck{SessionID: sid, Batch: batch.Batch, Through: batch.Through, Result: "ok"})
	}
	var committed []wire.ConvSeqID
	if _, _, ack := dial("wrong"); ack != `{"ok":false}` || ready() {
		t.Fatalf("密钥不对的问候帧不该被收下：%s", ack)
	}
	conn, r, ack := dial(key)
	if ack != `{"ok":true}` {
		t.Fatalf("问候帧被拒：%s", ack)
	}
	eventually("问候帧通过后应可以发", ready)
	// 2.x 的根会话在首条消息时才建，它的 id 比桥上的收件箱事件晚登记：登记前收下的那条也要算数。
	_, _ = conn.Write([]byte(`{"kind":"conv-part","sessionID":"` + native + `","event":{"type":"session.inbox.enqueued","data":{}}}` + "\n"))
	eventually("根会话登记前收下的一条应计数", func() bool { _, n := openCodeInputState(ps); return n == 1 })
	meta.archiveID = native // native-session 那条路登记根会话 id
	sup.mu.Lock()
	sup.sessMeta[sid] = meta
	sup.mu.Unlock()

	t.Run("首行 replay 重拉导出，逐事件进投影，插话与强制送达后是新的一轮", func(t *testing.T) {
		_, _ = conn.Write([]byte(`{"kind":"conv-part","sessionID":"` + native + `","replay":true}` + "\n"))
		_, _ = conn.Write(events)
		_, _ = conn.Write([]byte(`{"kind":"model-state","sessionID":"` + native + `","model":{"providerID":"opencode","id":"fixture-history-drained"}}` + "\n"))
		eventually("投影应有两轮：被打断的一轮 + 处理插话的新一轮", func() bool {
			_, enqueued := openCodeInputState(ps)
			ps.openCodeConv.mu.Lock()
			defer ps.openCodeConv.mu.Unlock()
			var turns []string
			for _, it := range ps.convProj.Snapshot(wire.ConvSnapshotRequest{Limit: 1000}).Items {
				if it.Kind == "turn" {
					turns = append(turns, it.State)
				}
			}
			return ps.openCodeConv.ready && enqueued == 3 && len(exports) == 1 && realOpenCodeOptions(sup, sid).Model == "opencode/fixture-history-drained" && strings.Join(turns, ",") == "interrupted,done"
		})
		var open wire.ConvStreamOpen
		next("conv.stream.open", &open)
		if open.Vendor != "opencode" || !open.HasHistory {
			t.Fatalf("OpenCode open: %+v", open)
		}
		reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live"})
		seen := make(map[string]bool)
		for len(ps.convProj.ReconcileIngest(committed)) != 0 {
			var batch wire.ConvIngest
			next("conv.ingest", &batch)
			for _, input := range batch.Items {
				it := input.Item
				if it.Seq != int64(len(committed)+1) || !strings.HasPrefix(it.ID, sid+":") || seen[it.ID] {
					t.Fatalf("unexpected OpenCode item %s sequence %d", it.ID, it.Seq)
				}
				seen[it.ID] = true
				committed = append(committed, wire.ConvSeqID{Seq: it.Seq, Ver: it.Ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(it.ID)))})
			}
			ackBatch(batch)
		}
		if len(committed) == 0 {
			t.Fatal("OpenCode export uploaded no items")
		}
		link.onConvHelloAck([]string{"conv.store.v1"})
		next("conv.stream.open", &open)
		reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live", Committed: committed})
		var batch wire.ConvIngest
		next("conv.ingest", &batch)
		if len(exports) != 1 || len(batch.Items) != 0 {
			t.Fatalf("ordinary reconnect exported %d times and sent %d items", len(exports), len(batch.Items))
		}
		ackBatch(batch)
	})
	t.Run("忙时立即发送：收件箱收下即在 OpenCode 自己的排队里（Q3）", func(t *testing.T) {
		live := func(inbox string) []byte {
			return []byte(`{"kind":"conv-part","sessionID":"` + native + `","event":{"type":"session.inbox.enqueued","data":{"sessionID":"` + native + `","inboxID":"` + inbox + `","item":{"type":"user","payload":{"text":"` + inbox + `"}}}}}` + "\n")
		}
		_, _ = conn.Write(live("msg_kz2b_long"))
		eventually("应在跑一轮", func() bool { _, state := ps.convProj.CurrentTurn(); return state == wire.ConvTurnRunning })
		tui.onEnter = func() { _, _ = conn.Write(live("msg_kz2b_steer")) }
		res := sup.deliverOnce(wire.TermDeliver{SessionID: sid, DeliveryID: "oc-steer", Text: "插一句", Generation: "g-steer", Source: "web", Join: true, WhenBusy: "interject"})
		if _, n := openCodeInputState(ps); res.Outcome != wire.DeliverWritten || res.Reason != "native_queued" || n != 5 {
			t.Fatalf("忙时 steer 应回 written + native_queued 且计数到 5：%+v n=%d", res, n)
		}
	})

	t.Run("model-state：不选模型起会话也写读回值（C8）", func(t *testing.T) {
		_, _ = conn.Write([]byte(`{"kind":"model-state","sessionID":"` + native + `","model":{"providerID":"opencode","id":"deepseek-v4.1-flash-free","variant":"high"}}` + "\n"))
		eventually("快照应为读回值", func() bool {
			o := realOpenCodeOptions(sup, sid)
			return o.Model == "opencode/deepseek-v4.1-flash-free" && o.Effort == "high" && o.Source == wire.RuntimeSourceReadback && o.ModelUnknown == "" && o.EffortUnknown == ""
		})
	})

	t.Run("每次模型调用的用量带模型记账，推理并进输出", func(t *testing.T) {
		// 插件转出的一行：tokens 与 cost 原样取自 testdata 里 2.2.6 的 session.step.ended。
		step := `{"kind":"usage","sessionID":"` + native + `","messageID":"msg_1bf49fae9001Pvxma4fX78f1Go","step":1,"model":{"providerID":"opencode","id":"deepseek-v4.1-flash-free"},"cost":0,` +
			`"tokens":{"input":624,"output":7,"reasoning":30,"cache":{"read":7424,"write":0}},"at":1794210660827}`
		_, _ = conn.Write([]byte(step + "\n"))
		var got wire.SessionUsage
		select {
		case got = <-usageFrames:
		case <-time.After(5 * time.Second):
			t.Fatal("插件转出的用量没有记账")
		}
		want := wire.Usage{InputTokens: 624, OutputTokens: 37, CacheReadTokens: 7424, ReasoningTokens: 30}
		if got.SessionID != sid || got.Source != wire.UsageSourceOpenCodePlugin || got.Kind != "message" || got.Model != "opencode/deepseek-v4.1-flash-free" ||
			got.EventID != "oc:"+native+":msg_1bf49fae9001Pvxma4fX78f1Go:1" || got.Usage == nil || *got.Usage != want || got.EstimatedUSD == nil || *got.EstimatedUSD != 0 {
			t.Fatalf("OpenCode 用量：%+v usage=%+v", got, got.Usage)
		}
	})

	t.Run("换模型只认读回", func(t *testing.T) {
		reply := func(state, model string) {
			for line, _ := r.ReadString('\n'); !strings.Contains(line, `"switch-model"`); line, _ = r.ReadString('\n') {
			}
			provider, id, _ := strings.Cut(model, "/")
			_, _ = conn.Write([]byte(`{"kind":"switch-result","requestId":"` + state + model + `","state":"armed"}` + "\n"))
			_, _ = conn.Write([]byte(`{"kind":"switch-result","requestId":"` + state + model + `","state":"` + state + `","reason":"session_unknown","model":{"providerID":"` + provider + `","id":"` + id + `"}}` + "\n"))
		}
		for _, tc := range []struct{ state, want, readback, reason string }{
			{"applied", wire.SwitchOutcomeApplied, "huggingface/deepseek-ai/DeepSeek-R1", ""},
			{"not_applied", wire.SwitchOutcomeNotApplied, "opencode/big-pickle", ""},
			{"rejected", wire.SwitchOutcomeNotApplied, "", wire.SwitchReasonNotApplied}, // Q5：首条消息前还没有根会话
		} {
			go reply(tc.state, tc.readback)
			res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: tc.state + tc.readback, Model: "huggingface/deepseek-ai/DeepSeek-R1"})
			if got := realOpenCodeOptions(sup, sid).Model; res.Outcome != tc.want || res.Reason != tc.reason || res.Model != tc.readback || got != tc.readback && tc.readback != "" {
				t.Fatalf("%s：结局 %+v、快照 %q，应为 %s 且写读回值 %s", tc.state, res, got, tc.want, tc.readback)
			}
		}
		opencodeSwitchWait = 200 * time.Millisecond
		defer func() { opencodeSwitchWait = wire.SwitchTxMax }()
		if res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: "timeout", Model: "opencode/big-pickle"}); res.Outcome != wire.SwitchOutcomeUnconfirmed {
			t.Fatalf("到点没有读回应是没能确认：%+v", res)
		}
	})

	t.Run("桥断开就不能发，重连后首行 replay 再拉导出", func(t *testing.T) {
		_ = conn.Close()
		eventually("桥断开后不该还能发", func() bool { return !ready() })
		if reason, _ := sup.deliveryWait(ps, "opencode"); reason != wire.WaitTerminal {
			t.Fatalf("桥不在时应等终端：%q", reason)
		}
		if res := sup.SwitchModel(wire.SessionSwitchModel{SessionID: sid, RequestID: "no-bridge", Model: "opencode/big-pickle"}); res.Outcome != wire.SwitchOutcomeUnconfirmed {
			t.Fatalf("桥不在时换模型应是没能确认：%+v", res)
		}
		again, _, _ := dial(key)
		defer again.Close()
		_, _ = again.Write([]byte(`{"kind":"conv-part","sessionID":"` + native + `","replay":true}` + "\n"))
		eventually("新桥首行 replay 应再拉一次导出", func() bool { return len(exports) == 2 })
	})
	var restartedDoc struct {
		Info     json.RawMessage
		Messages []json.RawMessage
	}
	if err := json.Unmarshal(export, &restartedDoc); err != nil {
		t.Fatal(err)
	}
	restartedDoc.Messages = append(restartedDoc.Messages, json.RawMessage(`{"id":"restart-user","type":"user","text":"after restart","time":{"created":1800000000000}}`),
		json.RawMessage(`{"type":"idle","outcome":"succeeded","time":{"created":1800000000001}}`))
	restartedExport, err := json.Marshal(restartedDoc)
	if err != nil {
		t.Fatal(err)
	}
	restarted := &ptySession{sessionID: sid, sup: sup}
	restarted.configureConv("opencode", "2.2.6")
	restarted.openCodeConv.export = func(context.Context, string) ([]byte, error) { exports <- "restart"; return restartedExport, nil }
	sup.mu.Lock()
	sup.sessions[sid] = restarted
	sup.mu.Unlock()
	again, _, _ := dial(key)
	defer again.Close()
	_, _ = again.Write([]byte(`{"kind":"conv-part","sessionID":"` + native + `","replay":true}` + "\n"))
	next("conv.stream.open", new(wire.ConvStreamOpen))
	n := int64(len(committed))
	reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live", Cursor: &wire.ConvCursor{}, Committed: committed, MaxSeq: n})
	var batch wire.ConvIngest
	next("conv.ingest", &batch)
	if len(exports) != 4 || len(batch.Items) != 2 || batch.Items[0].Item.Seq != n+1 || batch.Items[1].Item.Seq != n+2 {
		t.Fatalf("restarted export count=%d, sent %d items after seq %d", len(exports), len(batch.Items), n)
	}
	withRestart := append([]wire.ConvSeqID(nil), committed...)
	for _, input := range batch.Items {
		withRestart = append(withRestart, wire.ConvSeqID{Seq: input.Item.Seq, Ver: input.Item.Ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(input.Item.ID)))})
	}
	ackBatch(batch)
	settled(restarted.convStream)
	// Renumbered with a failed export, the old generation stays until an export drops the two restart items.
	failures := make(chan error, 1)
	failures <- fmt.Errorf("export failed")
	restarted.openCodeConv.export = func(context.Context, string) ([]byte, error) { exports <- "renumbered"; return export, <-failures }
	meta.archiveID = "ses_01c2b34df0e7b897c5a0a2d0d1"
	sup.mu.Lock()
	sup.sessMeta[sid] = meta
	sup.mu.Unlock()
	renumbered := []byte(`{"kind":"conv-part","sessionID":"` + meta.archiveID + `","replay":true}` + "\n")
	_, _ = again.Write(renumbered)
	eventually("failed OpenCode export finished", func() bool {
		restarted.openCodeConv.mu.Lock()
		defer restarted.openCodeConv.mu.Unlock()
		return len(exports) == 5 && !restarted.openCodeConv.loading
	})
	failures <- nil
	_, _ = again.Write(renumbered)
	// firstOfChange returns the first batch after a native session change. A change that comes before
	// the uploader has settled the acknowledgement of acked seals its items again: that exact batch may
	// precede the change once. Any other batch is returned, so a lost or late Rebuild still shows.
	firstOfChange := func(l *RelayLink, st *convStream, acked wire.ConvIngest) (first wire.ConvIngest) {
		t.Helper()
		nextFrame(l, wire.TypeConvIngest, &first)
		acked.Batch, acked.Support, acked.CaughtUp = acked.Batch+1, nil, false
		if len(acked.Items) > 0 && reflect.DeepEqual(first, acked) {
			st.onAck(wire.ConvIngestAck{Batch: first.Batch, Result: "ok", Through: first.Through})
			first = wire.ConvIngest{}
			nextFrame(l, wire.TypeConvIngest, &first)
		}
		return first
	}
	// collect acknowledges batches before the one stop accepts; rebuilt: the change begins with its Rebuild.
	collect := func(l *RelayLink, st *convStream, stop func(wire.ConvIngest) bool) (rebuilt bool, items []wire.ConvIngestItem, hides []wire.ConvSeqRange, reanchors int) {
		for first := true; ; first = false {
			if first {
				batch = firstOfChange(l, st, batch)
			} else {
				batch = wire.ConvIngest{}
				nextFrame(l, wire.TypeConvIngest, &batch)
			}
			rebuilt = rebuilt || first && batch.Rebuild != nil
			items, hides, reanchors = append(items, batch.Items...), append(hides, batch.Hides...), reanchors+len(batch.Reanchor)
			if stop(batch) {
				return
			}
			st.onAck(wire.ConvIngestAck{Batch: batch.Batch, Result: "ok", Through: batch.Through})
		}
	}
	// The first hide batch is refused: after the reopen the export is replayed
	// on the relay's generation and hides the two restart items again.
	for _, refuse := range []bool{true, false} {
		rebuilt, _, hides, _ := collect(link, restarted.convStream, func(b wire.ConvIngest) bool { return refuse && len(b.Hides) > 0 || b.CaughtUp })
		if !rebuilt || len(hides) != 1 || hides[0] != (wire.ConvSeqRange{From: n + 1, To: n + 2}) {
			t.Fatalf("OpenCode renumbering after a failed export (refuse=%t): rebuild sent=%t, hides %+v", refuse, rebuilt, hides)
		}
		if !refuse {
			ackBatch(batch)
			break
		}
		failures <- nil
		reply(wire.TypeConvIngestAck, wire.ConvIngestAck{SessionID: sid, Batch: batch.Batch, Result: "refused", Code: "batch_invalid"})
		next("conv.stream.open", new(wire.ConvStreamOpen))
		reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live", Gen: 1, Cursor: &wire.ConvCursor{Gen: 1}, Committed: withRestart, MaxSeq: n + 2, Through: n + 2})
	}
	// B's release is acknowledged only after the change to C: a refused hide of C still rebuilds C.
	switchTo := func(id string, doc []byte) {
		restarted.openCodeConv.export = func(context.Context, string) ([]byte, error) { return doc, nil }
		meta.archiveID = id
		sup.mu.Lock()
		sup.sessMeta[sid] = meta
		sup.mu.Unlock()
		_, _ = again.Write([]byte(`{"kind":"conv-part","sessionID":"` + id + `","replay":true}` + "\n"))
	}
	switchTo("ses_01c2b34df0e7b897c5a0a2d0d2", restartedExport)
	_, added, _, _ := collect(link, restarted.convStream, func(b wire.ConvIngest) bool { return len(b.Reanchor) > 0 })
	released := batch
	switchTo("ses_01c2b34df0e7b897c5a0a2d0d1", export)
	exported("export after the second change did not finish", restarted.openCodeConv, func() bool { return restarted.openCodeConv.native == meta.archiveID })
	ackBatch(released)
	collect(link, restarted.convStream, func(b wire.ConvIngest) bool { return len(b.Hides) > 0 })
	relayed := append([]wire.ConvSeqID(nil), committed...)
	for _, input := range added {
		relayed = append(relayed, wire.ConvSeqID{Seq: input.Item.Seq, Ver: input.Item.Ver, IDHash: fmt.Sprintf("%x", sha256.Sum256([]byte(input.Item.ID)))})
	}
	reply(wire.TypeConvIngestAck, wire.ConvIngestAck{SessionID: sid, Batch: batch.Batch, Result: "refused", Code: "batch_invalid"})
	next("conv.stream.open", new(wire.ConvStreamOpen))
	reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live", Gen: batch.Gen, Cursor: &wire.ConvCursor{Gen: batch.Gen}, Committed: relayed, MaxSeq: added[1].Item.Seq, Through: added[1].Item.Seq})
	rebuilt, _, hides, _ := collect(link, restarted.convStream, func(b wire.ConvIngest) bool { return b.CaughtUp })
	ackBatch(batch)
	if len(added) != 2 || !rebuilt || len(hides) != 1 || hides[0] != (wire.ConvSeqRange{From: added[0].Item.Seq, To: added[1].Item.Seq}) {
		t.Fatalf("refused hide after a late OK of the previous change: rebuild sent=%t, hides %+v for items %d", rebuilt, hides, len(added))
	}
	sup.recordUpload = func(string, []byte) error { return nil }
	if gz := restarted.recordPayload(meta); len(gz) != 0 {
		t.Fatal("streaming OpenCode sent a second record")
	}
	next("conv.ingest", &batch)
	if batch.End == nil {
		t.Fatal("OpenCode shutdown did not send End")
	}
	ackBatch(batch)
	// The session ends before the relay answers the open: the resync replays the export at the relay's sequence.
	closing := &ptySession{sessionID: sid, sup: sup}
	closing.configureConv("opencode", "2.2.6")
	closing.openCodeConv.export = func(context.Context, string) ([]byte, error) { exports <- "closing"; return restartedExport, nil }
	sup.mu.Lock()
	sup.sessions[sid] = closing
	sup.mu.Unlock()
	last, _, _ := dial(key)
	_, _ = last.Write(renumbered)
	next("conv.stream.open", new(wire.ConvStreamOpen))
	_ = closing.recordPayload(meta)
	reply(wire.TypeConvStreamState, wire.ConvStreamState{SessionID: sid, State: "live", Cursor: &wire.ConvCursor{Gen: 1}, Committed: committed, MaxSeq: n + 2})
	var sent []int64
	for batch.End = nil; batch.End == nil; ackBatch(batch) {
		batch = wire.ConvIngest{}
		next("conv.ingest", &batch)
		for _, input := range batch.Items {
			sent = append(sent, input.Item.Seq)
		}
	}
	if len(sent) != 2 || sent[0] != n+3 || sent[1] != n+4 {
		t.Fatalf("OpenCode closed before resync sent sequences %v after %d", sent, n+2)
	}
	failingSup := &ProcSupervisor{ctx: ctx, cfg: sup.cfg, log: sup.log, recordUpload: sup.recordUpload}
	failingLink := &RelayLink{ctx: ctx, cfg: sup.cfg, sup: failingSup, log: sup.log, send: make(chan linkItem, 8)}
	failingSup.convLink = failingLink
	failingLink.onConvHelloAck([]string{"conv.store.v1"})
	failing := &ptySession{sessionID: "s-oc-failing", sup: failingSup}
	failing.configureConv("opencode", "2.2.6")
	failing.openCodeConv.export = func(context.Context, string) ([]byte, error) { return export, nil }
	failing.acceptOpenCodeConv(native, nil, true)
	nextFrame(failingLink, wire.TypeConvStreamOpen, new(wire.ConvStreamOpen))
	failing.convStream.onState(wire.ConvStreamState{SessionID: failing.sessionID, State: "live"})
	var normal, rebuild wire.ConvIngest
	nextFrame(failingLink, wire.TypeConvIngest, &normal)
	failing.convStream.onAck(wire.ConvIngestAck{Batch: normal.Batch, Result: "ok", Through: normal.Through})
	settled(failing.convStream)
	st := failing.openCodeConv
	st.export = func(context.Context, string) ([]byte, error) { return nil, fmt.Errorf("export failed") }
	failing.acceptOpenCodeConv(meta.archiveID, nil, true)
	exported("failed rebuild export did not finish", st, func() bool { return st.rebuilding })
	rebuild = firstOfChange(failingLink, failing.convStream, normal)
	failing.convStream.onAck(wire.ConvIngestAck{Batch: rebuild.Batch, Result: "ok", Through: rebuild.Through})
	gz := failing.recordPayload(meta)
	if failing.convStream.flush(time.Now().Add(time.Minute)) || len(failingLink.send) != 0 {
		t.Fatal("failed rebuild export left the uploader sending after exit")
	}
	reader, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var record wire.ConvRecord
	if err := json.NewDecoder(reader).Decode(&record); err != nil || record.Complete || failing.convStream.mode != convStreamClosed || rebuild.Rebuild == nil {
		t.Fatalf("failed export exit: rebuild=%+v gzip decode error=%v complete=%t mode=%s", rebuild.Rebuild, err, record.Complete, failing.convStream.mode)
	}
	// The session exits while a resync exports again for the refused rebuild:
	// the record closes incomplete and the resync does not reopen the uploader.
	racing := &ptySession{sessionID: "s-oc-racing", sup: failingSup}
	racing.configureConv("opencode", "2.2.6")
	racing.openCodeConv.export = func(context.Context, string) ([]byte, error) { return export, nil }
	racing.acceptOpenCodeConv(native, nil, true)
	nextFrame(failingLink, wire.TypeConvStreamOpen, new(wire.ConvStreamOpen))
	racing.convStream.onState(wire.ConvStreamState{SessionID: racing.sessionID, State: "live"})
	normal = wire.ConvIngest{}
	nextFrame(failingLink, wire.TypeConvIngest, &normal)
	racing.convStream.onAck(wire.ConvIngestAck{Batch: normal.Batch, Result: "ok", Through: normal.Through})
	settled(racing.convStream)
	racing.openCodeConv.export = func(context.Context, string) ([]byte, error) { return nil, fmt.Errorf("export failed") }
	racing.acceptOpenCodeConv(meta.archiveID, nil, true)
	rebuild = firstOfChange(failingLink, racing.convStream, normal)
	exported("failed rebuild export did not finish", racing.openCodeConv, func() bool { return true })
	var exited []byte
	racing.openCodeConv.export = func(context.Context, string) ([]byte, error) {
		exited = racing.recordPayload(meta)
		return nil, fmt.Errorf("export failed")
	}
	resynced := make(chan struct{})
	resyncWith := racing.convStream.resyncWith
	racing.convStream.resyncWith = func(state wire.ConvStreamState) { resyncWith(state); close(resynced) }
	racing.convStream.onAck(wire.ConvIngestAck{Batch: rebuild.Batch, Result: "refused", Code: "batch_invalid"})
	nextFrame(failingLink, wire.TypeConvStreamOpen, new(wire.ConvStreamOpen))
	racing.convStream.onState(wire.ConvStreamState{SessionID: racing.sessionID, State: "live", Gen: rebuild.Gen, Cursor: &wire.ConvCursor{Gen: rebuild.Gen}})
	select {
	case <-resynced:
	case <-time.After(3 * opencodeSessionListTimeout):
		t.Fatal("resync during exit did not finish")
	}
	if racing.convStream.mode != convStreamClosed || racing.convStream.flush(time.Now().Add(time.Minute)) || len(failingLink.send) != 0 || len(exited) == 0 {
		t.Fatalf("resync reopened the uploader after exit: mode=%s queued=%d record=%d", racing.convStream.mode, len(failingLink.send), len(exited))
	}
	// The session changes and exports before storage is confirmed: the Seed after the handshake rebuilds the change.
	failingLink.onConvHelloAck(nil)
	early := &ptySession{sessionID: sid, sup: failingSup}
	early.configureConv("opencode", "2.2.6")
	early.openCodeConv.export = func(_ context.Context, id string) ([]byte, error) {
		return map[bool][]byte{true: restartedExport, false: export}[id == native], nil
	}
	for _, id := range []string{native, meta.archiveID} {
		early.acceptOpenCodeConv(id, nil, true)
		exported("export before the handshake did not finish", early.openCodeConv, func() bool { return !early.openCodeConv.rebuilding })
	}
	failingLink.onConvHelloAck([]string{"conv.store.v1"})
	nextFrame(failingLink, wire.TypeConvStreamOpen, new(wire.ConvStreamOpen))
	early.convStream.onState(wire.ConvStreamState{SessionID: sid, State: "live", Cursor: &wire.ConvCursor{}, Committed: withRestart, MaxSeq: n + 2, Through: n + 2})
	rebuilt, _, earlyHides, reanchored := collect(failingLink, early.convStream, func(b wire.ConvIngest) bool {
		if b.CaughtUp {
			early.recordPayload(meta)
		}
		return b.End != nil
	})
	if !rebuilt || len(earlyHides) != 1 || earlyHides[0] != (wire.ConvSeqRange{From: n + 1, To: n + 2}) || reanchored != int(n) {
		t.Fatalf("change before the handshake: first batch rebuild=%t, hides %+v and %d reanchors before End", rebuilt, earlyHides, reanchored)
	}
}
