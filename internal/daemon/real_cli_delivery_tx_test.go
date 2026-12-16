//go:build !windows

package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type realDeliveryRig struct {
	permissionMode     wire.PermissionMode // beforeStart 里可设；空 = 沿用用户配置
	requireReal        bool
	allowIsolatedTrust bool // only for a test-owned workspace
	initialPrompt      string
	requestedSessionID string
	actionRole         wire.ActionRole
	t                  *testing.T
	vendor             string
	sup                *ProcSupervisor
	ps                 *ptySession
	sid                string
	ws                 string

	mu             sync.Mutex
	last           map[string]wire.TermDelivered // deliverTo 返回的最后一次结果（按送达编号）
	frames         []wire.TermDelivered
	turns          []wire.ConvTurn // daemon 上报的一轮边界（relay 的暂存队列靠它出队）
	completedTurns int
	quiet          bool
	menus          []wire.TermMenuResult   // 点选的结局回执
	convAnswers    []wire.ConvAnswerResult // 提问卡作答的结局回执
	unapplied      []wire.SessionUnapplied
	unappliedAt    int64
	toolStates     []bool
	toolStateAt    int64
}

func (r *realDeliveryRig) screen() string { return string(stripANSI(r.raw())) }

// waitPaired 等配对回报（不是「已排队」那一帧）：忙时先有一帧 delivered/queued，配对到记录后再有一帧。
func (r *realDeliveryRig) waitPaired(id string, within time.Duration) (wire.TermDelivered, bool) {
	var found wire.TermDelivered
	ok := realCLIWait(r.t, r.ps, within, 200*time.Millisecond, func() bool {
		for _, f := range r.results(id) {
			if f.Outcome == wire.DeliverDelivered && f.Reason != "queued" {
				found = f
				return true
			}
		}
		return false
	})
	return found, ok
}

// transcriptTail 取智能体原生记录的最后 n 个字节（失败时看一眼记录里到底写了什么；样本也从这里取）。
func (r *realDeliveryRig) transcriptTail(n int) string {
	path, _ := r.ps.convSrcPath.Load().(string)
	if path == "" {
		return "(没有绑定记录文件)"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "(读记录失败：" + err.Error() + ")"
	}
	if len(raw) > n {
		raw = raw[len(raw)-n:]
	}
	return string(raw)
}

// waitDraft compares the normalized input-box representation, including when
// the CLI is busy. Literal spaces are still sent to the native input unchanged.
func (r *realDeliveryRig) waitDraft(draft string, within time.Duration) (string, bool) {
	want := squeezeSpaces(draft)
	return r.waitBox(func(box string) bool { return box == want }, within)
}

func (r *realDeliveryRig) waitBox(accept func(string) bool, within time.Duration) (string, bool) {
	var last string
	ok := realCLIWait(r.t, r.ps, within, 200*time.Millisecond, func() bool {
		if b, ok := r.box(); ok {
			last = b
			return accept(b)
		}
		return false
	})
	return last, ok
}

// deliverTo 同 deliver，会话编号显式给出（起会话的路上 r.sid 还没有）。最后一次结果记下，供 lastDeliverResult 取。
func (r *realDeliveryRig) deliverTo(sid, id, text string, within time.Duration, atts ...wire.DeliverAttachment) wire.TermDelivered {
	cmd := wire.TermDeliver{SessionID: sid, DeliveryID: id, Text: text, Source: "web", Generation: "g-" + id, Attachments: atts}
	var res wire.TermDelivered
	realCLIWait(r.t, r.ps, within, 300*time.Millisecond, func() bool {
		res = r.sup.deliverOnce(cmd)
		return res.Outcome != wire.DeliverWaiting
	})
	r.mu.Lock()
	if r.last == nil {
		r.last = map[string]wire.TermDelivered{}
	}
	r.last[id] = res
	r.mu.Unlock()
	return res
}

// deliver 像 relay 那样把一条消息交给 daemon：在等就隔一会再试，写下去为止（最多 within）。
func (r *realDeliveryRig) deliver(id, text string, within time.Duration, atts ...wire.DeliverAttachment) wire.TermDelivered {
	return r.deliverTo(r.sid, id, text, within, atts...)
}

func (r *realDeliveryRig) waitResult(id, outcome string, within time.Duration) (wire.TermDelivered, bool) {
	var found wire.TermDelivered
	ok := realCLIWait(r.t, r.ps, within, 200*time.Millisecond, func() bool {
		for _, f := range r.results(id) {
			if f.Outcome == outcome {
				found = f
				return true
			}
		}
		return false
	})
	return found, ok
}

func (r *realDeliveryRig) results(id string) []wire.TermDelivered {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []wire.TermDelivered
	for _, f := range r.frames {
		if f.DeliveryID == id {
			out = append(out, f)
		}
	}
	return out
}

func (r *realDeliveryRig) box() (string, bool) { return r.ps.deliveryInputBox(r.vendor) }

func (r *realDeliveryRig) raw() []byte { raw, _, _, _ := r.ps.Snapshot(); return raw }

func startRealDeliveryRig(t *testing.T, vendor string) *realDeliveryRig {
	t.Helper()
	return startRealDeliveryRigWith(t, vendor, nil, nil)
}

// startRealDeliveryRigWith 多两个口子：log 换掉 daemon 的日志（默认丢弃），beforeStart 在起会话之前调用
// （C21 用它挂 session.started 屏障，在 relay 确认的那一刻投首句）。
func startRealDeliveryRigWith(t *testing.T, vendor string, log *zap.Logger, beforeStart func(*realDeliveryRig)) *realDeliveryRig {
	t.Helper()
	if log == nil {
		log = zap.NewNop()
	}
	if os.Getenv("KITE_REAL_CLI_TEST") == "" {
		t.Skip("真机门：设 KITE_REAL_CLI_TEST=1 才跑（起真 PTY，会少量消耗额度）")
	}
	if prev, present := os.LookupEnv("NO_COLOR"); present {
		_ = os.Unsetenv("NO_COLOR")
		t.Cleanup(func() { _ = os.Setenv("NO_COLOR", prev) })
	}
	spec, registered := wire.VendorSpecByName(vendor)
	if !registered || len(spec.Bins) == 0 {
		t.Fatalf("no CLI registered for %s", vendor)
	}
	var model, effort string
	switch vendor {
	case "claude-code":
		model, effort = os.Getenv("KITE_REAL_MODEL"), "low"
		if model == "" {
			model = "haiku"
		}
	case "codex":
		model = os.Getenv("KITE_REAL_CODEX_MODEL")
		effort = "low"
	}
	bin, ok := resolveAgentBin(preferredRunnableAgentBin(vendor, spec.Bins[0]))
	if !ok {
		t.Skipf("CLI not installed: %s", spec.Name)
	}
	ws := t.TempDir()
	if vendor == "codex" {
		// 沿用这个工作树 已建立的信任，不去改用户的信任配置。
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		ws = wd
	}
	daemonBin := os.Getenv("KITE_PREBUILT_DAEMON")
	if daemonBin == "" {
		var err error
		daemonBin, err = os.Executable()
		if err != nil {
			t.Fatalf("test executable: %v", err)
		}
	}
	r := &realDeliveryRig{t: t, vendor: vendor, ws: ws}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := &Config{Workspace: ws, AgentBins: map[string]AgentSpec{vendor: {Bin: bin}}}
	r.sup = NewProcSupervisor(ctx, cfg, func(f wire.Frame) {
		switch f.Type {
		case wire.TypeTermDelivered:
			var res wire.TermDelivered
			if f.Decode(&res) == nil {
				r.mu.Lock()
				r.frames = append(r.frames, res)
				r.mu.Unlock()
			}
		case wire.TypeConvAnswerResult:
			var ev wire.ConvAnswerResult
			if f.Decode(&ev) == nil {
				r.mu.Lock()
				r.convAnswers = append(r.convAnswers, ev)
				r.mu.Unlock()
			}
		case wire.TypeTermMenuResult:
			var ev wire.TermMenuResult
			if f.Decode(&ev) == nil {
				r.mu.Lock()
				r.menus = append(r.menus, ev)
				r.mu.Unlock()
			}
		case wire.TypeConvTurn:
			var ev wire.ConvTurn
			if f.Decode(&ev) == nil {
				r.mu.Lock()
				r.turns = append(r.turns, ev)
				r.mu.Unlock()
			}
		case wire.TypeTurnDone:
			r.mu.Lock()
			r.completedTurns++
			r.mu.Unlock()
		case wire.TypeSessionQuiet:
			var event wire.SessionQuiet
			if f.Decode(&event) == nil && event.Quiet {
				r.mu.Lock()
				r.quiet = true
				r.mu.Unlock()
			}
		case wire.TypeSessionMCPState:
			var ev wire.SessionMCPState
			if f.Decode(&ev) == nil && ev.ToolsAttached != nil {
				r.mu.Lock()
				r.toolStates = append(r.toolStates, *ev.ToolsAttached)
				r.toolStateAt = time.Now().UnixMilli()
				r.mu.Unlock()
			}
		case wire.TypeSessionUnapplied:
			var ev wire.SessionUnapplied
			if f.Decode(&ev) == nil {
				r.mu.Lock()
				r.unapplied = append(r.unapplied, ev)
				r.unappliedAt = time.Now().UnixMilli()
				r.mu.Unlock()
			}
		}
	}, nil, log)
	r.sup.daemonBin = daemonBin
	if beforeStart != nil {
		beforeStart(r)
	}
	r.sup.cfg.Workspace = r.ws
	sid, err := r.sup.StartAgent(wire.SessionStart{
		Agent: spec.Name, Workspace: r.ws, Model: model, Effort: effort, PermissionMode: r.permissionMode, Cols: realRigCols(), Rows: 45,
		InitialPrompt: r.initialPrompt, ActionRole: r.actionRole, RequestedSessionID: r.requestedSessionID,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.sid = sid
	ps, _ := r.sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("no native PTY")
	}
	r.ps = ps
	// 真 CLI 忙着一轮时 SIGTERM 不一定理它，Close 把兜底强杀放在 3 秒后的协程里，测试进程一退出就成了孤儿；
	// 夹具收尾要同步强杀整个进程组。
	t.Cleanup(func() { _ = ps.ForceKill() })
	trusted := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		raw := r.raw()
		if b, ok := ps.deliveryInputBox(vendor); ok && b == "" && ps.bracketedPasteOn() {
			break
		}
		if !trusted {
			if r.allowIsolatedTrust && strings.Contains(string(stripANSI(raw)), "Yes, I trust this folder") && strings.Contains(string(stripANSI(raw)), "❯ No, exit") {
				_ = ps.WriteInput([]byte("\x1b[B\r"))
				trusted = true
				continue
			}
			if vendor == "codex" {
				if strings.Contains(strings.ToLower(string(stripANSI(raw))), "do you trust") {
					if r.requireReal {
						t.Fatalf("Codex 信任提示未解决，真机门未运行: %s", r.ws)
					}
					t.Skipf("Codex 在 %s 弹了信任确认；不替用户改信任配置，换一个已信任的目录再跑", r.ws)
				}
			} else if spec := ttySpecFor(vendor); spec.menuDetect != nil {
				if menu, found := spec.menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
					_ = ps.WriteInput([]byte("\r"))
					trusted = true
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if b, ok := ps.deliveryInputBox(vendor); !ok || b != "" {
		t.Fatalf("输入框没有就绪：%q ok=%v\n%s", b, ok, r.screen())
	}
	time.Sleep(time.Second)
	return r
}

// realRigCols：真机门的终端宽度，默认 140；KITE_REAL_COLS 可改窄，用来复现长题干的折行。
func realRigCols() int {
	if v, err := strconv.Atoi(os.Getenv("KITE_REAL_COLS")); err == nil && v >= 40 && v <= 400 {
		return v
	}
	return 140
}

func countDeliveredPairs(r *realDeliveryRig, id string) int {
	n := 0
	for _, f := range r.results(id) {
		if f.Outcome == wire.DeliverDelivered && f.Reason != "queued" {
			n++
		}
	}
	return n
}

// waitRealIdle 等智能体回到空闲（输入框空、没有进行中的一轮）。
func waitRealIdle(t *testing.T, r *realDeliveryRig, within time.Duration) {
	t.Helper()
	stable := 0
	if realCLIWait(t, r.ps, within, 300*time.Millisecond, func() bool {
		b, ok := r.box()
		turn := ""
		if r.ps.convProj != nil {
			_, turn = r.ps.convProj.CurrentTurn()
		}
		if ok && b == "" && turn != wire.ConvTurnRunning {
			stable++
		} else {
			stable = 0
		}
		return stable >= 10
	}) {
		return
	}
	t.Fatalf("智能体没有回到空闲\n%s", r.screen())
}

func TestRealCLIDeliveryTxCodex(t *testing.T) { requireRealCLI(t); runRealCLIDeliveryTx(t, "codex") }

func runRealCLIDeliveryTx(t *testing.T, vendor string) {
	if vendor == "codex" && os.Getenv("KITE_REAL_CLI_TEST") != "" {
		isolateAgentHome(t, vendor)
	}
	r, startup := startDeliveryTxWithStartupProbe(t, vendor)
	runRealDeliveryDraftAndRetryCases(t, r, startup)
	ev := &realEvidence{}
	defer ev.flush(t, "delivery-tx-"+vendor)

	// 一、空闲：整条提交，记录里出现这一条（配对回报已送达），输入框不留残字。
	t.Run("idle", func(t *testing.T) {
		res := r.deliver("idle-1", "只回复两个字母：OK", 60*time.Second)
		ev.put("idle.deliver", res)
		if res.Outcome != wire.DeliverWritten {
			t.Fatalf("空闲时应一次提交：%+v\n%s", res, r.screen())
		}
		if _, ok := r.waitResult("idle-1", wire.DeliverDelivered, 90*time.Second); !ok {
			t.Fatalf("记录里没有配对到这一条：%+v\n%s", r.results("idle-1"), r.screen())
		}
		if b, ok := r.waitBox(func(b string) bool { return b == "" }, 60*time.Second); !ok {
			t.Fatalf("提交后输入框里还有残字：%q", b)
		}
		waitRealIdle(t, r, 120*time.Second)
	})

	// 二、草稿在场：用户半句话在输入框里，发一条，发完半句话一字不少地回来。
	t.Run("draft_present", func(t *testing.T) {
		const draft = "我本来在写的半句话"
		if err := r.ps.WriteInput([]byte(draft)); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.waitBox(func(b string) bool { return strings.Contains(b, draft) }, 20*time.Second); !ok {
			t.Fatalf("草稿没有出现在输入框里\n%s", r.screen())
		}
		res := r.deliver("draft-1", "只回复一个词：DRAFT-OK", 60*time.Second)
		ev.put("draft.deliver", res)
		if res.Outcome != wire.DeliverWritten {
			t.Fatalf("草稿在场也应整条提交：%+v\n%s", res, r.screen())
		}
		if _, ok := r.waitResult("draft-1", wire.DeliverDelivered, 90*time.Second); !ok {
			t.Fatalf("记录里没有配对到这一条：%+v\n%s", r.results("draft-1"), r.screen())
		}
		b, ok := r.waitBox(func(b string) bool { return strings.TrimSpace(b) == draft }, 30*time.Second)
		if !ok {
			t.Fatalf("草稿没有原样放回：%q\n%s", b, r.screen())
		}
		ev.put("draft.restored", b)
		// 清掉这半句话，免得影响下一个情形。
		for range []rune(draft) {
			_ = r.ps.WriteInput([]byte{0x7f})
		}
		if _, ok := r.waitBox(func(b string) bool { return b == "" }, 20*time.Second); !ok {
			t.Fatal("清不掉测试用的草稿")
		}
		waitRealIdle(t, r, 120*time.Second)
	})

	// 三、忙：先让智能体做一件要几十秒的事，再发一条——进它自己的排队，做完后被处理。
	t.Run("busy", func(t *testing.T) {
		first := r.deliver("busy-0", "请用命令行执行 python3 -c \"import time; time.sleep(25)\"，执行完回复 SLEPT", 60*time.Second)
		if first.Outcome != wire.DeliverWritten {
			t.Fatalf("起一轮长任务失败：%+v\n%s", first, r.screen())
		}
		if _, ok := r.waitResult("busy-0", wire.DeliverDelivered, 90*time.Second); !ok {
			t.Fatalf("长任务那条没有配对：%+v", r.results("busy-0"))
		}
		res := r.deliver("busy-1", "只回复一个词：QUEUED-OK", 60*time.Second)
		ev.put("busy.deliver", res)
		if res.Outcome != wire.DeliverWritten {
			t.Fatalf("忙时应直接交给各家自己的排队：%+v\n%s", res, r.screen())
		}
		got, ok := r.waitPaired("busy-1", 180*time.Second)
		if !ok {
			t.Fatalf("排队的那条没有被处理：%+v\n%s", r.results("busy-1"), r.screen())
		}
		ev.put("busy.paired", got)
		// 不丢不重：记录里这一条恰好一次。
		if n := countDeliveredPairs(r, "busy-1"); n != 1 {
			t.Fatalf("busy-1 配对了 %d 次", n)
		}
		if b, ok := r.waitBox(func(b string) bool { return b == "" }, 60*time.Second); !ok {
			t.Fatalf("排队的那条处理完，输入框里还有残字：%q", b)
		}
		waitRealIdle(t, r, 180*time.Second)
	})

	// 四、混发：图片 + 文本 + 视频 + zip 一条消息。
	t.Run("mixed_attachments", func(t *testing.T) {
		atts := stageRealAttachments(t, r.ws)
		res := r.deliver("mixed-1", "收到几个附件不用读取，只回复一个词：MIXED-OK", 90*time.Second, atts...)
		ev.put("mixed.deliver", res)
		if res.Outcome != wire.DeliverWritten {
			t.Fatalf("混发应一次提交：%+v\n%s", res, r.screen())
		}
		ev.put("mixed.asFile", res.AsFile)
		if _, ok := r.waitPaired("mixed-1", 120*time.Second); !ok {
			ev.put("mixed.transcript", r.transcriptTail(6000))
			t.Fatalf("混发那条没有配对：%+v\n记录尾部：%s\n%s", r.results("mixed-1"), r.transcriptTail(3000), r.screen())
		}
		ev.put("mixed.transcript", r.transcriptTail(6000))
		if b, ok := r.waitBox(func(b string) bool { return b == "" }, 60*time.Second); !ok {
			t.Fatalf("混发后输入框里还有残字：%q", b)
		}
		waitRealIdle(t, r, 180*time.Second)
	})

	// 五、只发图片、不带文字：空闲和忙时都不报「没确认」，记录里恰好配上一次。
	imageOnly := func(t *testing.T, id string, busy bool) {
		if busy {
			first := r.deliver(id+"-0", "请用命令行执行 python3 -c \"import time; time.sleep(25)\"，执行完回复 SLEPT", 60*time.Second)
			if _, ok := r.waitResult(id+"-0", wire.DeliverDelivered, 90*time.Second); first.Outcome != wire.DeliverWritten || !ok {
				t.Fatalf("起一轮长任务失败：%+v %+v\n%s", first, r.results(id+"-0"), r.screen())
			}
		}
		res := r.deliver(id, "", 60*time.Second, stageRealAttachments(t, r.ws)[0])
		ev.put(id+".deliver", res)
		if res.Outcome != wire.DeliverWritten {
			t.Fatalf("纯图片应一次提交：%+v\n%s", res, r.screen())
		}
		if _, ok := r.waitPaired(id, 180*time.Second); !ok || countDeliveredPairs(r, id) != 1 {
			t.Fatalf("纯图片没有恰好配对一次：%+v\n%s", r.results(id), r.screen())
		}
		for _, f := range r.results(id) {
			if f.Outcome == wire.DeliverNotConfirmed {
				t.Fatalf("纯图片中途报了没确认：%+v", r.results(id))
			}
		}
		ev.put(id+".results", r.results(id))
		if b, ok := r.waitBox(func(b string) bool { return b == "" }, 60*time.Second); !ok {
			t.Fatalf("纯图片提交后输入框里还有残字：%q", b)
		}
		waitRealIdle(t, r, 180*time.Second)
	}
	t.Run("image_only_idle", func(t *testing.T) { imageOnly(t, "image-idle", false) })
	t.Run("image_only_busy", func(t *testing.T) { imageOnly(t, "image-busy", true) })
}

// stageRealAttachments 在工作区的 .kite-uploads 里放好四个真文件：一张 PNG、一段文本、一个“视频”、一个 zip。
func stageRealAttachments(t *testing.T, ws string) []wire.DeliverAttachment {
	t.Helper()
	dir := filepath.Join(ws, ".kite-uploads")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	img := image.NewRGBA(image.Rect(0, 0, 48, 48))
	for y := 0; y < 48; y++ {
		for x := 0; x < 48; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 5), G: uint8(y * 5), B: 160, A: 255})
		}
	}
	var pbuf bytes.Buffer
	if err := png.Encode(&pbuf, img); err != nil {
		t.Fatal(err)
	}
	pngData := pbuf.Bytes()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, _ := zw.Create("hello.txt")
	_, _ = w.Write([]byte("hello"))
	_ = zw.Close()
	files := []struct {
		name, mime string
		data       []byte
	}{
		{"u1-界面截图.png", "image/png", pngData},
		{"u2-说明.txt", "text/plain", []byte("这是一段说明文字。\n第二行。\n")},
		{"u3-录屏.mp4", "video/mp4", append([]byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}, bytes.Repeat([]byte{0}, 2048)...)},
		{"u4-打包.zip", "application/zip", zbuf.Bytes()},
	}
	var out []wire.DeliverAttachment
	for _, f := range files {
		p := filepath.Join(dir, f.name)
		if err := os.WriteFile(p, f.data, 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, wire.DeliverAttachment{Path: p, Name: f.name[3:], Mime: f.mime, Size: int64(len(f.data))})
	}
	return out
}

// 🔴 真机门（N2 · C15）：发给会话的话直接进智能体自己的输入。
//
// 对着真的 Claude Code 与 Codex 各跑三种情形，断言“送达”与“草稿还原”：
//
//	空闲   输入框空着，整条消息提交，原生记录里出现这一条，输入框里不留残字；
//	忙     智能体正在做事，消息进各家自己的排队，不插话、不丢、不重；
//	草稿在场  用户半句话还在输入框里，送达事务把它暂存、发完放回，一个字不少。
//
// 外加一组“图片 + 文本 + 视频 + zip”混发（只录一次，样本落 KITE_REAL_EVIDENCE_DIR）。
// 会真调模型（提示词都只要一个词的回答，消耗很小）。运行：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIDeliveryTx -v
//
// 模型可用 KITE_REAL_MODEL / KITE_REAL_CODEX_MODEL 覆盖；在 Linux 上用 flock 限 3G 跑。
func TestRealCLIDeliveryTxClaudeCode(t *testing.T) {
	requireRealCLI(t)
	runRealCLIDeliveryTx(t, "claude-code")
}
