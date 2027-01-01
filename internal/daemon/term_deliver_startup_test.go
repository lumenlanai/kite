package daemon

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/lumenlanai/kite/wire"
)

// slowInputClaude 是一个先画出输入框、过一会儿才开始读输入的 Claude 终端：没读之前写进来的字压着，
// 开始读之后按写入先后一段一段处理，每段处理完画一次屏。
type slowInputClaude struct {
	termReplayBackend
	state      sync.Mutex
	reading    bool
	pumping    bool
	pending    []string
	box, stash string
	sent       []string
	onSubmit   func(text string)
	exitAfter  time.Duration
	exitOnce   sync.Once
	exited     chan struct{}
}

func (b *slowInputClaude) Read([]byte) (int, error) { <-b.exited; return 0, io.EOF }
func (b *slowInputClaude) Wait() error              { <-b.exited; return nil }
func (b *slowInputClaude) ForceKill() error         { return b.Close() }
func (b *slowInputClaude) Close() error {
	b.exitOnce.Do(func() { time.AfterFunc(b.exitAfter, func() { close(b.exited) }) })
	return nil
}

func (b *slowInputClaude) Write(data []byte) (int, error) {
	_, _ = b.promptWriteRecorder.Write(data)
	b.state.Lock()
	b.pending = append(b.pending, string(data))
	b.state.Unlock()
	b.pump()
	return len(data), nil
}

// read 让程序开始（或停止）读输入；lose 为真时，此前压着的字全丢了。
func (b *slowInputClaude) read(on, lose bool) {
	b.state.Lock()
	b.reading = on
	if lose {
		b.pending = nil
	}
	b.state.Unlock()
	b.pump()
}

func (b *slowInputClaude) pump() {
	b.state.Lock()
	defer b.state.Unlock()
	if b.pumping || !b.reading {
		return
	}
	b.pumping = true
	go func() {
		for {
			b.state.Lock()
			if !b.reading || len(b.pending) == 0 {
				b.pumping = false
				b.state.Unlock()
				return
			}
			key := b.pending[0]
			b.pending = b.pending[1:]
			b.apply(key)
			b.renderLocked()
			b.state.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

func (b *slowInputClaude) apply(key string) {
	switch {
	case key == "\r":
		if b.box == "" {
			return
		}
		text := b.box
		b.sent = append(b.sent, text)
		b.box, b.stash = b.stash, "" // 提交时 Claude 自己把暂存的草稿弹回来
		if b.onSubmit != nil {
			go b.onSubmit(text)
		}
	case key == "\x13":
		b.box, b.stash = b.stash, b.box
	case strings.Trim(key, "\x7f") == "":
		runes := []rune(b.box)
		b.box = string(runes[:max(0, len(runes)-len(key))])
	case key == keyLeft || key == keyRight:
	default:
		text := strings.TrimSuffix(strings.TrimPrefix(key, bracketedPasteStart), bracketedPasteEnd)
		if n := strings.Count(text, "\n"); n > 2 { // Claude 把多行的粘贴折叠成占位
			text = fmt.Sprintf("[Pasted text #1 +%d lines]", n)
		}
		b.box += text
	}
}

func (b *slowInputClaude) renderLocked() {
	rule := strings.Repeat("─", 90)
	var lines []string // Claude 自己折行：续行缩进两格，不靠终端自动换行
	for row := range slices.Chunk([]rune(b.box), 40) {
		lines = append(lines, string(row))
	}
	b.feed([]byte("\x1b[2J\x1b[H\x1b[?2004h● Ready\r\n\r\n" + rule + "\r\n❯ " + strings.Join(lines, "\r\n  ") + "\r\n" + rule + "\r\n  ⏵⏵ auto mode on (shift+tab to cycle)"))
}

func (b *slowInputClaude) screen() (box string, sent []string) {
	b.state.Lock()
	defer b.state.Unlock()
	return b.box, slices.Clone(b.sent)
}

// typed 数写进终端、内容恰好是 text 的次数（粘贴标记不算内容）。
func (b *slowInputClaude) typed(text string) (n int) {
	b.promptWriteRecorder.mu.Lock()
	defer b.promptWriteRecorder.mu.Unlock()
	for _, w := range b.writes {
		if strings.TrimSuffix(strings.TrimPrefix(w.data, bracketedPasteStart), bracketedPasteEnd) == text {
			n++
		}
	}
	return n
}

type slowInputRig struct {
	t    *testing.T
	sup  *ProcSupervisor
	ps   *ptySession
	be   *slowInputClaude
	link *RelayLink
	got  []wire.TermDelivered
	// usageStall：上报用量时发送被堵住多久，记录读取器跟着停这么久。
	usageStall time.Duration
}

const slowInputSID = "s-slow-input"

// newSlowInputRig 在 synctest 里搭一个刚起来的 Claude 对话：真实的送达队列、真实的输入框识别、真实的配对。
func newSlowInputRig(t *testing.T, workspace, dir string) *slowInputRig {
	t.Helper()
	r := &slowInputRig{t: t, be: &slowInputClaude{exited: make(chan struct{})}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r.link = &RelayLink{ctx: ctx, log: zap.NewNop(), send: make(chan linkItem, 1024)}
	r.sup = NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) {
		switch f.Type {
		case wire.TypeTermDelivered:
			r.link.send <- linkItem{Frame: f}
		case wire.TypeSessionUsage:
			time.Sleep(r.usageStall)
		}
	}, nil, zap.NewNop())
	r.sup.state = &sessionStateStore{path: filepath.Join(dir, "sessions.json")}
	r.link.sup = r.sup
	r.link.wireSessionSettled()
	r.ps = newPTYSession(r.sup, slowInputSID, ttySpecFor("claude-code"), workspace, r.be, 100, 30)
	r.be.ps = r.ps
	r.ps.configureConv("claude-code", "2.1.330")
	r.sup.sessions[slowInputSID] = r.ps
	r.sup.sessMeta[slowInputSID] = sessionMeta{agent: "claude-code", vendor: "claude-code"}
	if err := r.sup.bindArbiterRun(slowInputSID, "claude-code", "run-slow-input", ""); err != nil {
		t.Fatal(err)
	}
	r.be.state.Lock()
	r.be.renderLocked()
	r.be.state.Unlock()
	return r
}

func (r *slowInputRig) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (r *slowInputRig) dispatch(typ wire.Type, v any) {
	r.t.Helper()
	f, err := wire.NewFrame(typ, v)
	if err != nil {
		r.t.Fatal(err)
	}
	r.link.dispatch(f)
	synctest.Wait()
}

func (r *slowInputRig) deliver(id, text string) {
	r.t.Helper()
	r.dispatch(wire.TypeTermDeliver, wire.TermDeliver{SessionID: slowInputSID, DeliveryID: id, Text: text, Generation: "g-" + id, Source: "web", NativeQueue: true})
}

func (r *slowInputRig) typeKeys(keys string) {
	r.t.Helper()
	r.dispatch(wire.TypeTermInput, wire.TermInput{SessionID: slowInputSID, DataB64: base64.StdEncoding.EncodeToString([]byte(keys))})
}

// outcomes 是这条消息到此刻为止报过的结果，按先后。
func (r *slowInputRig) outcomes(id string) (all []string) {
	for len(r.link.send) > 0 {
		var got wire.TermDelivered
		if f := (<-r.link.send).Frame; f.Type == wire.TypeTermDelivered && f.Decode(&got) == nil {
			r.got = append(r.got, got)
		}
	}
	for _, g := range r.got {
		if g.DeliveryID == id {
			all = append(all, strings.TrimSuffix(g.Outcome+" "+g.Reason, " "))
		}
	}
	return all
}

func (r *slowInputRig) record(uuid, text string) []byte {
	return nativeRecord(r.t, map[string]any{"type": "user", "uuid": uuid, "isSidechain": false, "userType": "external", "promptId": "p-" + uuid,
		"origin": map[string]any{"kind": "human"}, "message": map[string]any{"role": "user", "content": text}})
}

// 对话刚起来、程序还没开始读输入时发的消息：字晚到、丢了一份、先后到了两份，最终都只发出一遍；
// 用户自己打的字原样留着；有人按过回车就不再重发；一直没动静才请用户看一眼终端。
func TestClaudeMessageSentWhileStarting(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	const body, draft = "先看一下这个目录里有什么，再告诉我从哪里开始", "等等我自己写的半句"
	run := func(name string, recorded bool, scene func(t *testing.T, r *slowInputRig)) {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				r := newSlowInputRig(t, dir, dir)
				defer closeFixtureEmulator(r.ps)
				if recorded {
					r.be.onSubmit = func(text string) {
						line := r.record("sent", text)
						r.ps.queueConvLine(nativeLine{Data: line, End: int64(len(line)) + 1})
						r.ps.flushConvLines(true)
					}
				}
				scene(t, r)
			})
		})
	}
	expect := func(t *testing.T, r *slowInputRig, wantBox string, wantSent []string, last string) {
		t.Helper()
		box, sent := r.be.screen()
		all := r.outcomes("first")
		if box != wantBox || !slices.Equal(sent, wantSent) || len(all) == 0 || all[len(all)-1] != last {
			t.Fatalf("输入框 = %q，应为 %q；发出 = %q，应为 %q；结果 = %q，最后应为 %q", box, wantBox, sent, wantSent, all, last)
		}
	}
	for _, late := range []struct {
		name string
		at   time.Duration
		lose bool
	}{{"字晚到", 3 * time.Second, false}, {"再贴的途中先后到齐", 7 * time.Second, false}, {"两份都贴了才到", 10 * time.Second, false}, {"先贴的丢了", 4 * time.Second, true}} {
		run(late.name, true, func(t *testing.T, r *slowInputRig) {
			r.deliver("first", body)
			r.pass(2 * time.Second)
			if all := r.outcomes("first"); !slices.Equal(all, []string{"waiting waiting_start"}) {
				t.Fatalf("还没动静时应说对话正在启动：%q", all)
			}
			r.pass(late.at - 2*time.Second)
			// 固定先后：队列记完结果、发回执之前停一秒，配对观察若已经起了，「已送达」必然抢在「已写入」前面。
			r.link.log = zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(io.Discard), zap.InfoLevel),
				zap.Hooks(func(zapcore.Entry) error { time.Sleep(time.Second); return nil }))
			r.be.read(true, late.lose)
			r.pass(12 * time.Second)
			expect(t, r, "", []string{body}, "delivered")
			for _, o := range r.outcomes("first") {
				if strings.HasPrefix(o, "failed") || strings.HasPrefix(o, "not_confirmed") {
					t.Fatalf("途中误报过没送成：%q", r.outcomes("first"))
				}
			}
		})
	}
	run("只有用户的草稿", true, func(t *testing.T, r *slowInputRig) {
		r.deliver("first", body)
		r.pass(3 * time.Second)
		r.be.read(true, true)
		r.typeKeys(draft)
		r.pass(12 * time.Second)
		expect(t, r, draft, []string{body}, "delivered")
	})
	run("草稿接在我们的字后面", true, func(t *testing.T, r *slowInputRig) {
		r.deliver("first", body)
		r.pass(3 * time.Second)
		r.typeKeys(draft)
		r.pass(time.Second)
		r.be.read(true, false)
		r.pass(30 * time.Second)
		expect(t, r, body+draft, nil, "not_confirmed start_unconfirmed")
		if n := r.be.typed(body); n != 1 {
			t.Fatalf("分不开时不该再贴：贴了 %d 次", n)
		}
	})
	run("用户自己按了回车", true, func(t *testing.T, r *slowInputRig) {
		r.deliver("first", body)
		r.pass(3 * time.Second)
		r.typeKeys("\r")
		r.pass(time.Second)
		r.be.read(true, false)
		r.pass(30 * time.Second)
		expect(t, r, "", []string{body}, "delivered")
		if n := r.be.typed(body); n != 1 {
			t.Fatalf("按过回车就不该再贴：贴了 %d 次", n)
		}
		r.deliver("second", "一\n二\n三\n四") // 之后的长消息照常发，不因为用户动过键盘就请人看终端
		r.pass(3 * time.Second)
		if box, sent := r.be.screen(); box != "" || !slices.Equal(sent, []string{body, "[Pasted text #1 +3 lines]"}) {
			t.Fatalf("下一条长消息应照常发出：输入框 = %q，发出 = %q，结果 = %q", box, sent, r.outcomes("second"))
		}
	})
	run("按过回车后别的消息先进来", false, func(t *testing.T, r *slowInputRig) {
		r.deliver("first", body)
		r.pass(2 * time.Second)
		r.typeKeys("\r") // 程序还没读到，等着的那条也还没轮到
		r.dispatch(wire.TypeTermDeliver, wire.TermDeliver{SessionID: slowInputSID, DeliveryID: "second", Text: "第二句", Generation: "g-second", Source: "web", WhenBusy: "interject", NativeQueue: true})
		r.pass(time.Second)
		r.be.read(true, false)
		r.pass(12 * time.Second)
		expect(t, r, "", []string{body, "第二句"}, "not_confirmed start_unconfirmed")
		if n := r.be.typed(body); n != 1 {
			t.Fatalf("按过回车就不该再贴：贴了 %d 次", n)
		}
	})
	run("用户先粘过一段长文字", true, func(t *testing.T, r *slowInputRig) {
		r.typeKeys(bracketedPasteStart + "一\n二\n三\n四" + bracketedPasteEnd)
		r.deliver("first", body)
		r.pass(3 * time.Second)
		r.be.read(true, false)
		r.pass(30 * time.Second)
		expect(t, r, "[Pasted text #1 +3 lines]"+body, nil, "not_confirmed start_unconfirmed")
		if n := r.be.typed(body); n != 1 {
			t.Fatalf("分不清是谁的字时不该再贴：贴了 %d 次", n)
		}
	})
	run("历史里有同一句话", true, func(t *testing.T, r *slowInputRig) {
		old := r.record("old", body)
		r.pass(time.Second)
		r.deliver("first", body)
		r.pass(2 * time.Second)
		r.ps.convSource("resumed.jsonl") // 贴的时候还没找到记录文件，这时才找到并读进历史
		r.ps.queueConvLine(nativeLine{Data: old, End: int64(len(old)) + 1})
		r.ps.flushConvLines(true)
		r.pass(time.Second)
		r.be.read(true, true)
		r.pass(12 * time.Second)
		expect(t, r, "", []string{body}, "delivered")
	})
	run("一直不读", true, func(t *testing.T, r *slowInputRig) {
		r.deliver("first", body)
		r.pass(40 * time.Second)
		expect(t, r, "", nil, "not_confirmed start_unconfirmed")
		if n := r.be.typed(body); n != 3 || r.be.typed("\r") != 0 {
			t.Fatalf("应恰好试三次、一次回车都不按：贴了 %d 次，回车 %d 次", n, r.be.typed("\r"))
		}
		// 之后才开始读：压着的三份不能混进下一条。
		r.be.read(true, false)
		r.pass(time.Second)
		r.deliver("second", "第二句")
		r.pass(10 * time.Second)
		if box, sent := r.be.screen(); box != "" || !slices.Equal(sent, []string{"第二句"}) {
			t.Fatalf("下一条应干净发出：输入框 = %q，发出 = %q", box, sent)
		}
	})
	// 启动期已经贴过的提醒，同编号换了正文重送：仍按贴过的那份发出，只发一遍。
	run("贴过的提醒换了正文", true, func(t *testing.T, r *slowInputRig) {
		notice := func(text, generation string) {
			r.dispatch(wire.TypeMemberNotice, wire.MemberNotice{SessionID: slowInputSID, NoticeID: "notice:host:1", Text: text, Generation: generation})
		}
		notice(body, "g1")
		r.pass(3 * time.Second)
		r.be.read(true, false)
		r.pass(time.Second)
		notice(body+"（已更新）", "g2")
		r.pass(12 * time.Second)
		if box, sent := r.be.screen(); box != "" || !slices.Equal(sent, []string{body}) {
			t.Fatalf("输入框 = %q，发出 = %q，应只发出 %q", box, sent, body)
		}
	})
	// 不是刚启动的，照旧报没送成。
	run("起来很久了", false, func(t *testing.T, r *slowInputRig) {
		r.pass(31 * time.Second)
		r.deliver("first", body)
		r.pass(5 * time.Second)
		expect(t, r, "", nil, "failed submit_not_taken")
	})
	run("已经读过输入", false, func(t *testing.T, r *slowInputRig) {
		r.be.read(true, false)
		r.deliver("zero", "第一句")
		r.pass(5 * time.Second)
		r.be.read(false, false)
		r.deliver("first", body)
		r.pass(5 * time.Second)
		expect(t, r, "", []string{"第一句"}, "failed submit_not_taken")
	})
}

// 新对话的记录文件到第一句话才出现。进程紧接着停下时，先把记录找到、读完，再说这条送没送到；哪种都不重发，也不拖住关对话。
func TestClaudeRecordReadBeforeEndedSessionSettles(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	const body = "把测试跑一遍"
	const other = "别处的另一句话"
	for _, tc := range []struct {
		name, native, recorded, want string
		history                      []string      // 对话起来之前文件里就有的话
		replaced                     bool          // 送出那一刻文件被换成一份更短的
		atExit                       bool          // 记录到进程停下前一刻才落盘，读取器还没看到
		stall                        time.Duration // 读取器停下多久才读到
		limit                        time.Duration // 收尾最多多久
	}{
		// 前两条与最后一条：记录到停下前才落盘，要靠收尾时补找才读得到；最后一条读得慢过收尾时限，封板后仍要等它读完再下结论。
		// 中间两条读取器在停下前就挂上了：一条守着历史里的同一句话不算这次送达，一条守着文件换过后从头读。
		{name: "记录里有", native: "late-answered", recorded: body, want: "delivered", atExit: true, limit: 2 * time.Second},
		{name: "记录里没有", native: "late-missing", recorded: other, want: "not_confirmed session_ended", atExit: true, limit: 2 * time.Second},
		{name: "历史里有同一句话", native: "same-in-history", recorded: other, want: "not_confirmed session_ended", history: []string{body}, limit: 2 * time.Second},
		{name: "文件换过", native: "replaced", recorded: body, want: "delivered", history: []string{body, strings.Repeat("很久以前说的话", 200)}, replaced: true, limit: 2 * time.Second},
		{name: "读取超过两秒", native: "slow-reader", recorded: body, want: "delivered", atExit: true, stall: 3 * time.Second, limit: 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(config, "projects", encodeClaudeCwd(workspace), tc.native+".jsonl")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				r := newSlowInputRig(t, workspace, dir)
				r.usageStall = tc.stall
				write := func(mode int, lines ...[]byte) {
					f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|mode, 0o600)
					if err != nil {
						t.Error(err)
						return
					}
					defer f.Close()
					for _, line := range lines {
						_, _ = f.Write(append(line, '\n'))
					}
				}
				for i, text := range tc.history {
					write(os.O_APPEND, r.record(fmt.Sprintf("old-%d", i), text))
				}
				r.pass(time.Second)
				r.be.exitAfter = 500 * time.Millisecond
				flush := func() {}
				r.be.onSubmit = func(string) {
					mode := os.O_APPEND
					if tc.replaced {
						mode = os.O_TRUNC
					}
					lines := [][]byte{r.record("late", tc.recorded), nativeRecord(t, map[string]any{"type": "assistant", "uuid": "answer", "parentUuid": "late", "sessionId": tc.native,
						"message": map[string]any{"role": "assistant", "id": "msg-answer", "model": "claude-opus-5-6", "content": []any{map[string]any{"type": "text", "text": "好了"}},
							"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})}
					flush = func() { write(mode, lines...) }
					if !tc.atExit {
						flush()
					}
				}
				r.be.read(true, false)
				r.ps.startClaudeTodoPanel(tc.native, time.Now())
				ended, meta := make(chan struct{}), r.sup.sessMeta[slowInputSID]
				go func() {
					r.ps.Run()
					r.sup.finishTermSession(slowInputSID, r.ps, meta)
					close(ended)
				}()
				defer func() { _ = r.be.Close(); <-ended }()
				if len(tc.history) == 0 || tc.replaced {
					r.pass(time.Second)
				} // 历史里有同一句的那条：趁读取器还没找到文件就送
				r.deliver("first", body)
				r.pass(3 * time.Second)
				before := r.outcomes("first")
				if len(before) == 0 || !strings.HasPrefix(before[0], "written") || !tc.replaced && len(before) != 1 {
					t.Fatalf("停下之前应只报已写入：%q", before)
				}
				if tc.atExit {
					flush()
				}
				asked := time.Now()
				if err := r.sup.Kill(wire.SessionKill{SessionID: slowInputSID}); err != nil || !time.Now().Equal(asked) {
					t.Fatalf("关对话不该等结论：等了 %v，err = %v", time.Since(asked), err)
				}
				<-ended
				if took := time.Since(asked); took > tc.limit {
					t.Fatalf("收尾被拖住了：%v", took)
				}
				r.pass(20 * time.Second)
				all := r.outcomes("first")
				if len(all) != 2 || all[1] != tc.want {
					t.Fatalf("结果 = %q，应恰好再报一次 %q", all, tc.want)
				}
				if _, sent := r.be.screen(); !slices.Equal(sent, []string{body}) || r.be.typed(body) != 1 {
					t.Fatalf("不该重发：发出 = %q，贴了 %d 次", sent, r.be.typed(body))
				}
			})
		})
	}
}
