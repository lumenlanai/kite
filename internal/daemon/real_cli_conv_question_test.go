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

// settledCard 等这张卡收成终态（transcript 里有了结果），返回收卡后的卡。
func (r *realDeliveryRig) settledCard(id string, d time.Duration) *wire.ConvItem {
	end := time.Now().Add(d)
	var last *wire.ConvItem
	for time.Now().Before(end) {
		for _, it := range r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items {
			if it.Kind == wire.ConvKindWaiting && it.MenuID == id {
				it := it
				last = &it
			}
		}
		if last != nil && last.State != wire.ConvWaitOpen {
			return last
		}
		time.Sleep(500 * time.Millisecond)
	}
	return last
}

// answerLine 取模型回的那一行：提示词里也有「ANSWER=<…」，要认带 ANSWER= 且不含占位 < 的。
func (r *realDeliveryRig) answerLine(d time.Duration) string {
	pick := func() string {
		for _, line := range strings.Split(r.screen(), "\n") {
			if strings.Contains(line, "ANSWER=") && !strings.Contains(line, "<") {
				return line
			}
		}
		return ""
	}
	end := time.Now().Add(d)
	for time.Now().Before(end) && pick() == "" {
		time.Sleep(500 * time.Millisecond)
	}
	return pick()
}

func (r *realDeliveryRig) waitScreen(want string, d time.Duration) bool {
	if realCLIWait(r.t, r.ps, d, 500*time.Millisecond, func() bool { return strings.Contains(r.screen(), want) }) {
		return true
	}
	return strings.Contains(r.screen(), want)
}

// answerCard 与网页同一个入口（relay 转来的 conv.answer）：必须恰好回一条结局回执。
func (r *realDeliveryRig) answerCard(t *testing.T, card *wire.ConvItem, req, via string, answers []wire.ConvAnswerPick, discuss bool) wire.ConvAnswerResult {
	t.Helper()
	r.mu.Lock()
	before := len(r.convAnswers)
	r.mu.Unlock()
	r.sup.AnswerConv(wire.ConvAnswer{SessionID: r.sid, WaitID: card.MenuID, RequestID: req, Answers: answers, Discuss: discuss, Via: via})
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.convAnswers) != before+1 || r.convAnswers[before].RequestID != req {
		t.Fatalf("作答应恰好回一条结局回执：%+v\n%s", r.convAnswers, r.screen())
	}
	return r.convAnswers[before]
}

// openRealQuestionCard 发提示词、等对话里开出能作答的提问卡，返回这张卡。
func openRealQuestionCard(t *testing.T, r *realDeliveryRig, ev *realEvidence, id, prompt string) *wire.ConvItem {
	t.Helper()
	if res := r.deliver(id, prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}
	var card *wire.ConvItem
	end := time.Now().Add(150 * time.Second)
	for time.Now().Before(end) && card == nil {
		card = waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items)
		if card != nil && (card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitQuestion || card.Phase == wire.ConvPhaseLoading || len(card.Questions) == 0) {
			card = nil
		}
		if card == nil {
			time.Sleep(300 * time.Millisecond)
		}
	}
	if card == nil {
		t.Fatalf("对话里没有开出提问卡：\n终端现场：\n%s", r.screen())
	}
	if card.TerminalOnly || !strings.HasPrefix(card.MenuID, "q:") {
		t.Fatalf("应是能在网页上答的提问卡（编号 q:…）：%+v", card)
	}
	ev.put("card.open", card)
	return card
}

// 🔴 真机门（MENU）：对着真的 Claude Code，提问卡开出之后终端里有过输入（网页终端视图回送的焦点字节、
// 用户挪了一下高亮），经网页同一入口作答仍然生效——模型收到的答案就是选的那一项。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionClickAfterInput -v
//
// 会真调模型，消耗很小。2026-10-23 用户实撞：卡开着、菜单在屏上，终端里一有输入，网页上点选全被判「菜单已变更」。
func TestRealCLIConvQuestionClickAfterInput(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "conv-question-click-after-input")
	card := openRealQuestionCard(t, r, ev, "ask-1", realQuestionPrompt)

	// 终端视图获得焦点时 xterm 回送的字节，再加用户在终端里上下挪了一下高亮。
	for _, in := range []string{"\x1b[I", "\x1b[B", "\x1b[A"} {
		if err := r.ps.WriteInput([]byte(in)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1500 * time.Millisecond)

	again := waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items)
	if again == nil || again.State != wire.ConvWaitOpen || again.MenuID != card.MenuID {
		t.Fatalf("终端里有过输入，开着的卡不该变：%+v", again)
	}
	pick := optionNamed(card.Questions[0], "两条都放下一版")
	if pick < 0 {
		t.Fatalf("卡上没有要选的选项：%+v", card.Questions)
	}
	res := r.answerCard(t, card, "req-click", wire.ConvViaCard, []wire.ConvAnswerPick{{Picks: []int{pick}}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("终端里有过输入之后作答应回 applied：%+v\n%s", res, r.screen())
	}
	if !r.waitScreen("ANSWER=两条都放下一版", 120*time.Second) {
		t.Fatalf("模型收到的答案应是选的那一项：\n%s", r.screen())
	}
	ev.put("screen.after", r.screen())
	done := r.settledCard(card.MenuID, 30*time.Second)
	if done == nil || done.State != wire.ConvWaitAnswered || done.AnsweredVia != wire.ConvViaCard {
		t.Fatalf("收卡后应是已回答、来源是卡：%+v", done)
	}
}

const realQuestionPrompt = "Use the AskUserQuestion tool to ask me ONE single-select question (header 排期, question text: 两条新要求放进哪个版本？) with exactly three options: 流量进本版 (description: 本版加流量显示), 两条都放下一版 (description: 尽快投产), 两条都进本版 (description: 等改名做完再投产). After I answer, reply with exactly: ANSWER=<the answer text you received>"

func optionNamed(q wire.ConvQuestion, prefix string) int {
	for _, o := range q.Options {
		if strings.HasPrefix(o.Label, prefix) {
			return o.Index
		}
	}
	return -1
}

// 🔴 真机门（CONV-Q 验收）：三道题分页的一次提问，经同一张卡一次交完——模型收到的是三份答案，
// 收卡后每道题上都有从记录反解出来的答案。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionThreePaged -v
func TestRealCLIConvQuestionThreePaged(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "conv-question-three-paged")
	card := openRealQuestionCard(t, r, ev, "ask-three", realThreeQuestionPrompt)
	if len(card.Questions) != 3 {
		t.Fatalf("应是三道题的一张卡：%+v", card.Questions)
	}
	big := optionNamed(card.Questions[0], "大范围")
	login, notice := optionNamed(card.Questions[1], "登录"), optionNamed(card.Questions[1], "通知")
	if big < 0 || login < 0 || notice < 0 || !card.Questions[1].Multi {
		t.Fatalf("三道题的选项不对：%+v", card.Questions)
	}
	const week = "下周三上线"
	res := r.answerCard(t, card, "req-three", wire.ConvViaAgent, []wire.ConvAnswerPick{
		{Picks: []int{big}},
		{Picks: []int{login, notice}},
		{Text: week},
	}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("三道题应一次交完并回 applied：%+v\n%s", res, r.screen())
	}
	ev.put("screen.after", r.screen())
	line := r.answerLine(150 * time.Second)
	for _, want := range []string{"大范围", "登录", "通知", week} {
		if !strings.Contains(line, want) {
			t.Fatalf("模型收到的三份答案里应有 %q：%q\n%s", want, line, r.screen())
		}
	}
	if strings.Count(line, "|") < 2 {
		t.Fatalf("应是三份答案（两个分隔）：%q", line)
	}
	done := r.settledCard(card.MenuID, 30*time.Second)
	if done == nil || done.State != wire.ConvWaitAnswered || done.AnsweredVia != wire.ConvViaAgent {
		t.Fatalf("收卡后应是已回答、来源是智能体：%+v", done)
	}
	for i, q := range done.Questions {
		if q.Answer == nil {
			t.Fatalf("第 %d 题收卡后应带答案：%+v", i+1, done.Questions)
		}
	}
	ev.put("card.done", done)
}

// 三道题一次问完（分页）：单选 / 多选 / 单选，答案经同一张卡交完。
const realThreeQuestionPrompt = "Call the AskUserQuestion tool ONCE with exactly three questions in the same call. " +
	"Question 1: header 范围, text 这次放多大范围？, single-select, options 小范围 (description: 只改登录页) and 大范围 (description: 登录页加计费页). " +
	"Question 2: header 模块, text 要带上哪些模块？, multiSelect true, options 登录 (description: 登录页), 计费 (description: 计费页), 通知 (description: 通知页). " +
	"Question 3: header 时间, text 什么时候投产？, single-select, options 本周 (description: 周五前) and 下周 (description: 下周一). " +
	"After I answer, reply with exactly one line: ANSWER=<answer 1>|<answer 2>|<answer 3> using the answers you received (for question 2 join the chosen ones with +)."

// 🔴 真机门（MENU）：多选题一次交完，勾了自己填写的再带内容——模型收到的就是勾选项与所填的字。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionMulti -v
func TestRealCLIConvQuestionMulti(t *testing.T) {
	requireRealCLI(t)
	if _, ok := resolveAgentBin("claude"); !ok {
		t.Fatal("Claude Code is required for this gate")
	}
	isolatedDir := isolateQuestionRealRig(t)
	scrubParentClaudeEnv(t)
	bin := realCLIDaemonBin(context.Background(), t, t.TempDir()) // ubuntu 只执行、不编译
	t.Setenv("KITE_PREBUILT_DAEMON", bin)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ep, err := startMCPEndpoint(ctx, &mockDelegate{}, nil)
	if err != nil {
		t.Fatalf("start isolated endpoint: %v", err)
	}
	base, err := filepath.Abs(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(base, ep.socketDir); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		t.Fatalf("endpoint outside test temp directory: %q", ep.socketDir)
	}
	r := startRealDeliveryRigWith(t, "claude-code", nil, func(r *realDeliveryRig) {
		if r.sup.state.path != filepath.Join(isolatedDir, "tui-sessions.json") || credFilePath() != filepath.Join(isolatedDir, "credentials.json") {
			t.Fatal("daemon state or credential path is outside the test configuration directory")
		}
		rel, err := filepath.Rel(base, r.ws)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			t.Fatalf("workspace outside test temp directory: %q", r.ws)
		}
		r.sup.SetMCPEndpoint(ep.socketPath, bin)
		r.sup.SetMCPIdentities(ep.identities)
		r.allowIsolatedTrust = true
	})
	t.Logf("isolated config=%s socket=%s workspace=%s", isolatedDir, ep.socketPath, r.ws)
	ev := &realEvidence{}
	defer ev.flush(t, "conv-question-multi")
	card := timedOpenRealQuestionCard(t, r, ev, "ask-multi", realMultiPrompt)
	q := card.Questions[0]
	if !q.Multi {
		t.Fatalf("多选题应带 multi 标记：%+v", q)
	}
	traffic, docs := optionNamed(q, "流量显示"), optionNamed(q, "文档")
	if traffic < 0 || docs < 0 {
		t.Fatalf("卡上选项不全：%+v", q.Options)
	}
	res := r.answerCard(t, card, "req-multi", wire.ConvViaCard, []wire.ConvAnswerPick{{Picks: []int{traffic, docs}, Text: "补一句测试"}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("多选提交应回 applied：%+v\n%s", res, r.screen())
	}
	ev.put("screen.after", r.screen())
	line := r.answerLine(120 * time.Second)
	for _, want := range []string{"流量显示", "文档", "补一句测试"} {
		if !strings.Contains(line, want) {
			t.Fatalf("模型收到的答案里应有 %q：%q\n%s", want, line, r.screen())
		}
	}
}

const realMultiPrompt = "Use the AskUserQuestion tool to ask me ONE multi-select question (header 范围, question text: 哪些要进本版？, multiSelect true) with exactly three options: 流量显示 (description: 本版加流量), 改名 (description: 全站改名), 文档 (description: 补文档). After I answer, reply with exactly: ANSWER=<all answers you received, joined by |>"

// isolateQuestionRealRig redirects the supervisor's session state and socket
// before the supervisor is created. The CLI keeps its normal login context.
func isolateQuestionRealRig(t *testing.T) string {
	t.Helper()
	if tmp := os.Getenv("KITE_QM_TMPDIR"); tmp != "" {
		if !filepath.IsAbs(tmp) {
			t.Fatal("KITE_QM_TMPDIR must be absolute")
		}
		t.Setenv("TMPDIR", tmp)
	} else if tmp := os.Getenv("TMPDIR"); tmp != "" && !filepath.IsAbs(tmp) {
		root, err := filepath.Abs(filepath.Join("..", "..", "..", tmp))
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", root)
	}
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	// Use a short, private runtime directory under the designated test temp root.
	runtimeDir, err := os.MkdirTemp(os.TempDir(), "qm-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	return dir
}

// timedOpenRealQuestionCard starts observing before delivery, so even a fast
// redraw cannot happen before the clock starts. time.Time retains its monotonic
// component: elapsed time is independent of wall-clock corrections.
func timedOpenRealQuestionCard(t *testing.T, r *realDeliveryRig, ev *realEvidence, id, prompt string) *wire.ConvItem {
	t.Helper()
	type observation struct {
		elapsed  time.Duration
		timedOut bool
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := make(chan observation, 1)
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		var appeared time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				if appeared.IsZero() && !askPanelGone("claude-code", convCanonicalScreen(r.raw())) {
					appeared = now
				}
				if appeared.IsZero() {
					continue
				}
				elapsed := now.Sub(appeared)
				if info := r.ps.askInfo.Load(); info != nil && info.Answerable {
					observed <- observation{elapsed: elapsed}
					return
				}
				if elapsed > 5*time.Second {
					observed <- observation{elapsed: elapsed, timedOut: true}
					return
				}
			}
		}
	}()
	if res := r.deliver(id, prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}
	var measurement observation
	select {
	case measurement = <-observed:
	case <-time.After(150 * time.Second):
		t.Fatalf("终端没有出现提问面板：\n%s", r.screen())
	}
	if measurement.timedOut || measurement.elapsed > 5*time.Second {
		t.Fatalf("提问出现后 %s 内仍不可作答，超过 5 秒：\n%s", measurement.elapsed, r.screen())
	}
	t.Logf("question visible to answerable: %s (limit 5s; observation interval 10ms)", measurement.elapsed)
	ev.put("card.answerableElapsedMs", measurement.elapsed.Milliseconds())
	card := waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items)
	if card == nil || card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitQuestion || card.Phase == wire.ConvPhaseLoading || card.TerminalOnly || !strings.HasPrefix(card.MenuID, "q:") {
		t.Fatalf("可作答状态与对话卡不一致：%+v", card)
	}
	ev.put("card.open", card)
	return card
}

// 🔴 真机门（MENU）：单选题里的「自己填写」——模型收到的答案就是所填的原文。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionFreeText -v
func TestRealCLIConvQuestionFreeText(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "conv-question-free-text")
	card := openRealQuestionCard(t, r, ev, "ask-free", realQuestionPrompt)
	if !card.Questions[0].Free {
		t.Fatalf("这道题应允许自己填写：%+v", card.Questions[0])
	}
	const answer = "先放下一版再看流量"
	res := r.answerCard(t, card, "req-free", wire.ConvViaAgent, []wire.ConvAnswerPick{{Text: answer}}, false)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("自己填写应回 applied：%+v\n%s", res, r.screen())
	}
	ev.put("screen.after", r.screen())
	if !r.waitScreen("ANSWER="+answer, 120*time.Second) {
		t.Fatalf("模型收到的答案应是所填的原文：\n%s", r.screen())
	}
	if done := r.settledCard(card.MenuID, 30*time.Second); done == nil || done.AnsweredVia != wire.ConvViaAgent {
		t.Fatalf("智能体经工具答的，来源应是 agent：%+v", done)
	}
}

// 🔴 真机门（MENU）：放弃这一组问题改成对话——提问作废、卡收起，终端回到输入框。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIConvQuestionChat -v
func TestRealCLIConvQuestionChat(t *testing.T) {
	requireRealCLI(t)
	r := startRealDeliveryRig(t, "claude-code")
	ev := &realEvidence{}
	defer ev.flush(t, "conv-question-chat")
	card := openRealQuestionCard(t, r, ev, "ask-chat", realQuestionPrompt)
	res := r.answerCard(t, card, "req-chat", wire.ConvViaCard, nil, true)
	if res.Result != wire.ConvAnswerApplied {
		t.Fatalf("放弃改对话应回 applied：%+v\n%s", res, r.screen())
	}
	end := time.Now().Add(60 * time.Second)
	for time.Now().Before(end) {
		if c := waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid}).Items); c == nil || c.State != wire.ConvWaitOpen {
			ev.put("screen.after", r.screen())
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("放弃改对话之后卡应收起：\n%s", r.screen())
}
