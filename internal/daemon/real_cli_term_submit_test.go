//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 真机门（追加-3 第 2 轮评审）：term.submit 对着真的 Claude Code 跑——光有假 TUI 的单测证明不了「回车在真 TUI 里
// 到底有没有生效」。三件事：
//  1. /compact、/clear 套着粘贴标记发过去，仍然当命令执行（而不是被当成普通文字交给模型）；
//  2. 一轮结束后输入框里出现灰色的输入建议（prompt suggestion，整句话、暗色）时，提交照常进行，
//     回执不因为建议文字误拒（当草稿）、也不因为它误判回显；
//  3. 忙碌状态下连发 20 条 × 2 轮（短句、折成「[Pasted text …]」的长文），一条回车都不丢，结束后输入框里没有残留。
//
// 只在 KITE_REAL_SUBMIT=1 时跑（会真调模型，有少量消耗）；证据写到 KITE_REAL_EVIDENCE_DIR。

type realSubmitRig struct {
	t      *testing.T
	sup    *ProcSupervisor
	ps     *ptySession
	sid    string
	window string
}

func (r *realSubmitRig) screen() string {
	raw, _, _, _ := r.ps.Snapshot()
	var b strings.Builder
	for _, line := range splitVisibleLines(raw) {
		b.WriteString(line.text)
		b.WriteByte('\n')
	}
	return b.String()
}

func (r *realSubmitRig) raw() []byte { raw, _, _, _ := r.ps.Snapshot(); return raw }

func (r *realSubmitRig) state() string { return deliveryTestScreen("claude-code", r.raw()) }

// busy：底栏写着 esc to interrupt，或工具正在前台运行（2.1.296 这时底栏不写 esc to interrupt，
// 而是任务行里写「ctrl+b to run in background」）。
func (r *realSubmitRig) busy() bool {
	return r.state() == "busy" || strings.Contains(tail(r.screen(), 14), "to run in background") // 只看底部：历史里那一行是过去式
}

func (r *realSubmitRig) idle() bool {
	s := tail(r.screen(), 8) // 只看底部：滚动历史里的「tokens)」「Running…」是过去式
	return r.state() == "ready" && !r.busy() && !strings.Contains(s, "queued messages") && !strings.Contains(s, "Running…") && !strings.Contains(s, "esc to interrupt") && !strings.Contains(s, "tokens)")
}

func (r *realSubmitRig) waitIdle(within time.Duration) bool {
	stable := 0
	return realCLIWait(r.t, r.ps, within, 250*time.Millisecond, func() bool {
		if r.idle() {
			stable++
		} else {
			stable = 0
		}
		return stable >= 12
	})
}

func (r *realSubmitRig) waitState(want string, within time.Duration) bool {
	stable := 0
	return realCLIWait(r.t, r.ps, within, 250*time.Millisecond, func() bool {
		if r.state() == want {
			stable++
		} else {
			stable = 0
		}
		return stable >= 4
	})
}

func (r *realSubmitRig) submit(text string) wire.TermSubmitResult {
	// 与生产同一形态：带上这一轮的标记（Generation）；不带标记 daemon 只回「可写」握手、不写字节。
	id := fmt.Sprintf("real-%d", time.Now().UnixNano())
	return r.sup.submitTermText(wire.TermSubmit{SessionID: r.sid, RequestID: id, Text: text, Generation: "g-" + id})
}

func startRealSubmitRig(t *testing.T, model string) *realSubmitRig {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") == "" || os.Getenv("KITE_REAL_SUBMIT") == "" {
		t.Skip("set KITE_REAL_CLI_TEST=1 KITE_REAL_SUBMIT=1 to run the real Claude Code submit gate")
	}
	if _, ok := resolveAgentBin("claude"); !ok {
		t.Skip("claude not installed")
	}
	if prev, present := os.LookupEnv("NO_COLOR"); present {
		_ = os.Unsetenv("NO_COLOR")
		t.Cleanup(func() { _ = os.Setenv("NO_COLOR", prev) })
	}
	// ubuntu 只执行、不编译：用与测试二进制同一次 CI 编出的 daemon（KITE_REAL_CLI_DAEMON_BIN）。
	daemonBin := realCLIDaemonBin(context.Background(), t, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	workspace := t.TempDir()
	sup := NewProcSupervisor(ctx, &Config{Workspace: workspace, ClaudeBin: "claude"}, func(wire.Frame) {}, nil, zap.NewNop())
	sup.daemonBin = daemonBin
	if m := os.Getenv("KITE_REAL_MODEL"); m != "" {
		model = m
	}
	sid, err := sup.StartAgent(wire.SessionStart{Agent: "claude", Model: model, Effort: "low", Cols: 140, Rows: 45})
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("no native PTY")
	}
	t.Cleanup(func() { _ = ps.Close() })
	r := &realSubmitRig{t: t, sup: sup, ps: ps, sid: sid, window: workspace}
	trusted := false
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		raw := r.raw()
		if deliveryTestScreen("claude-code", raw) == "ready" || placeholderPrompt(r.screen()) {
			break
		}
		if !trusted {
			if menu, found := ttySpecFor("claude-code").menuDetect(raw); found && strings.Contains(strings.ToLower(menu.prompt), "trust") {
				_ = ps.WriteInput([]byte("\r"))
				trusted = true
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !r.waitState("ready", 20*time.Second) && !placeholderPrompt(r.screen()) {
		t.Fatalf("native prompt unavailable:\n%s", r.screen())
	}
	time.Sleep(time.Second)
	return r
}

// dimPromptLine 找出输入框那一行里「❯ 之后整段暗色」的文字（灰色输入建议）；没有返回空。
func dimPromptLine(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		if claudeMemberPlaceholderLine(line) && !strings.Contains(line, "Try") && !strings.Contains(line, "queued") { // 排队提示不是输入建议
			return line[strings.Index(line, "❯"):]
		}
	}
	return ""
}

type realEvidence struct {
	mu    sync.Mutex
	Items map[string]any
}

func (e *realEvidence) put(k string, v any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.Items == nil {
		e.Items = map[string]any{}
	}
	e.Items[k] = v
}

func (e *realEvidence) flush(t *testing.T, name string) {
	dir := os.Getenv("KITE_REAL_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	raw, _ := json.MarshalIndent(e.Items, "", " ")
	if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o644); err != nil {
		t.Logf("写证据失败：%v", err)
	}
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func TestRealCLITermSubmitCommandsAndPromptSuggestion(t *testing.T) {
	requireRealCLI(t)
	r := startRealSubmitRig(t, "haiku")
	ev := &realEvidence{}
	defer ev.flush(t, "commands-and-suggestion")

	// 先来一轮，让会话里有内容、一轮结束后才可能出现输入建议。
	// 开放式的问题：一轮结束后模型才有「用户下一句多半会说什么」可猜，灰色输入建议才可能出现。
	res := r.submit("OK-ALPHA：我想在家做番茄炒蛋，先只用一两句话告诉我需要准备哪些食材。")
	ev.put("first", res)
	if res.Submit != wire.TermSubmitConfirmed {
		t.Fatalf("第一条应确认：%+v\n%s", res, r.screen())
	}
	if !r.waitIdle(120 * time.Second) {
		t.Fatalf("第一轮没有结束：\n%s", r.screen())
	}

	// Claude Code 只在会话里已有至少两条助手回复时才生成输入建议（二进制里的 early_conversation 抑制）：再来一轮。
	res = r.submit("OK-GAMMA：好，那接着用一两句话告诉我下锅的先后顺序。")
	ev.put("second", res)
	if res.Submit != wire.TermSubmitConfirmed {
		t.Fatalf("第二轮应确认：%+v\n%s", res, r.screen())
	}
	if !r.waitIdle(120 * time.Second) {
		t.Fatalf("第二轮没有结束：\n%s", r.screen())
	}
	// 等灰色建议出现（不一定会出：取决于 CLI 版本与设置——没出现就如实记 N/A，单测里另有合成覆盖）。
	var suggestion string
	seenLines := map[string]bool{}
	for end := time.Now().Add(75 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		for _, line := range strings.Split(string(r.raw()), "\n") {
			if i := strings.Index(line, "❯"); i >= 0 && len(seenLines) < 12 {
				seenLines[fmt.Sprintf("%q", line[i:])] = true
			}
		}
		if suggestion = dimPromptLine(r.raw()); suggestion != "" {
			break
		}
	}
	lines := make([]string, 0, len(seenLines))
	for l := range seenLines {
		lines = append(lines, l)
	}
	ev.put("promptLinesSeenWhileWaiting", lines)
	ev.put("suggestionSeen", suggestion != "")
	ev.put("suggestionRawLine", suggestion)
	box, boxOK := tuiInputBox("claude-code", r.raw())
	ev.put("boxReadAsEmptyWithSuggestion", boxOK && box == "")
	if suggestion != "" && (!boxOK || box != "") {
		t.Fatalf("带灰色建议的空输入框被读成了非空：%q ok=%v 原始=%q", box, boxOK, suggestion)
	}
	if st := r.state(); st != "ready" { // 与 idle() 同口径：输入框空
		t.Fatalf("带建议的空输入框不该被判成草稿 / 忙碌：%s", st)
	}
	res = r.submit("只回复 OK-BETA")
	ev.put("withSuggestion", res)
	if res.Submit != wire.TermSubmitConfirmed || res.Reason == "draft_in_input" {
		t.Fatalf("带建议的空输入框应正常提交并确认：%+v\n%s", res, r.screen())
	}
	if !r.waitIdle(120 * time.Second) {
		t.Fatalf("第二轮没有结束：\n%s", r.screen())
	}

	// /compact：当命令执行，而不是被当成普通文字让模型回答。
	res = r.submit("/compact")
	ev.put("compactResult", res)
	if res.Submit != wire.TermSubmitConfirmed {
		t.Fatalf("/compact 应确认：%+v\n%s", res, r.screen())
	}
	compacted := false
	for end := time.Now().Add(120 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		s := strings.ToLower(r.screen())
		if strings.Contains(s, "compacted") || strings.Contains(s, "compacting") || strings.Contains(s, "not enough messages") || strings.Contains(s, "conversation compacted") {
			compacted = true
			break
		}
	}
	ev.put("compactExecutedAsCommand", compacted)
	ev.put("compactScreenTail", tail(r.screen(), 14))
	if !compacted {
		t.Fatalf("/compact 没有当命令执行：\n%s", r.screen())
	}
	if !r.waitIdle(120 * time.Second) {
		t.Fatalf("/compact 之后没有回到空闲：\n%s", r.screen())
	}

	// /clear：转录被清空。
	before := r.screen()
	res = r.submit("/clear")
	ev.put("clearResult", res)
	if res.Submit != wire.TermSubmitConfirmed {
		t.Fatalf("/clear 应确认：%+v\n%s", res, r.screen())
	}
	cleared := false
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if clearedScreen(r.screen()) {
			cleared = true
			break
		}
	}
	ev.put("clearExecutedAsCommand", cleared)
	ev.put("screenBeforeClearTail", tail(before, 10))
	ev.put("screenAfterClearTail", tail(r.screen(), 10))
	if !cleared {
		t.Fatalf("/clear 没有当命令执行（转录还在）：\n%s", r.screen())
	}
}

// clearedScreen：/clear 之后 Claude 2.1.318 重新打印启动横幅，但终端回滚区里旧对话还在（重绘时机不定）。
// 判据：最后一次启动横幅出现在所有旧对话标记之后——执行前最后一个横幅在 OK-ALPHA 之前，不会误判。
func clearedScreen(s string) bool {
	banner := strings.LastIndex(s, "Claude Code v")
	if banner < 0 {
		return false
	}
	for _, m := range []string{"OK-ALPHA", "OK-GAMMA", "OK-BETA", "/compact"} {
		if strings.LastIndex(s, m) > banner {
			return false
		}
	}
	return true
}
