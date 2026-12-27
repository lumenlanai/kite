package convproj

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 回放工具 ────────────────────────────────────────────────────────────────

func readSample(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// recorder 收下投影发出的一切，并把变化帧套回一份「网页视角」的条目表，用来和快照互相印证。
type recorder struct {
	deltas []wire.ConvDelta
	turns  []wire.ConvTurn
	shapes []wire.ConvShape
	pairs  []PairEvent
	web    map[string]wire.ConvItem
}

func newRecorder() *recorder { return &recorder{web: map[string]wire.ConvItem{}} }

func (r *recorder) opts(vendor string) Options {
	return Options{
		SessionID: "s1", Vendor: vendor, Version: "test", Epoch: "e1",
		Sink: func(d wire.ConvDelta) {
			r.deltas = append(r.deltas, d)
			switch d.Op {
			case wire.ConvOpUpsert:
				r.web[d.Item.ID] = *d.Item
			case wire.ConvOpRetract:
				delete(r.web, d.ID)
			}
		},
		TurnSink:  func(c wire.ConvTurn) { r.turns = append(r.turns, c) },
		ShapeSink: func(s wire.ConvShape) { r.shapes = append(r.shapes, s) },
		PairSink:  func(e PairEvent) { r.pairs = append(r.pairs, e) },
		Pairing:   NewPairing(),
	}
}

type chunker func(data []byte) [][]byte

func whole(data []byte) [][]byte { return [][]byte{data} }

// replay 把一份样本按给定分块喂完，返回投影和记录器。
func replay(t *testing.T, vendor string, data []byte, ch chunker) (*Projection, *recorder) {
	t.Helper()
	rec := newRecorder()
	p := New(rec.opts(vendor))
	p.SetSource("sample")
	f := NewLineFeeder(p, 0)
	for _, c := range ch(data) {
		f.Write(c)
	}
	p.FlushUnknown()
	return p, rec
}

// snapshotItems 把当前链上的条目分页取全（一页受条数与字节预算封顶）。
func snapshotItems(p *Projection) []wire.ConvItem {
	snap := p.Snapshot(wire.ConvSnapshotRequest{Limit: MaxSnapshotItems})
	items := snap.Items
	for snap.OlderSeq > 0 {
		snap = p.Snapshot(wire.ConvSnapshotRequest{BeforeSeq: snap.OlderSeq, Limit: MaxSnapshotItems})
		items = append(append([]wire.ConvItem(nil), snap.Items...), items...)
	}
	return items
}

// shellOf 取出投影里全部「用户命令」条目（带 Shell 的 user 条目）。
func shellOf(items []wire.ConvItem) []wire.ConvItem {
	var out []wire.ConvItem
	for _, it := range items {
		if it.Kind == wire.ConvKindUser && it.Shell != nil {
			out = append(out, it)
		}
	}
	return out
}

// 判据 C1 / C2 / C4：Claude 的 `!命令` 在记录里是两条用户记录，对话里只能是一条命令条目——
// 输出到达时更新同一条，不再出现带标签的气泡；命令照常开轮；配得上网页发出的那句；被中断落 interrupted；
// 回看归档与进行中的投影是同一口径。夹具是本机真实记录（2.1.318 / 2.1.322 / 2.1.327），只在 interrupted 一例里
// 把真实的「中断」记录接在真实的命令记录后面（见 testdata/claude/shell-README.md）。
func TestClaudeUserShellCommandIsOneItem(t *testing.T) {
	noTags := func(items []wire.ConvItem) {
		t.Helper()
		for _, it := range items {
			if strings.Contains(it.Text, "<bash-") {
				t.Fatalf("条目 %s 的正文里漏出了命令标签：%q", it.ID, it.Text)
			}
		}
	}
	lines := func(rel string) [][]byte {
		out := bytes.SplitAfter(readSample(t, rel), []byte("\n"))
		return out[:len(out)-1] // 最后一个是换行之后的空串
	}
	feedAll := func(rel string, expect *Delivery) (*Projection, *recorder, []wire.ConvItem) {
		rec := newRecorder()
		opts := rec.opts("claude-code")
		if expect != nil {
			opts.Pairing.Expect(*expect)
		}
		p := New(opts)
		p.SetSource("sample")
		f := NewLineFeeder(p, 0)
		f.Write(readSample(t, rel))
		p.FlushUnknown()
		return p, rec, snapshotItems(p)
	}

	// C1 + C2 + C4：kill（无输出占位）。命令记录先到是 running，输出到了变 done，id 不变；配上网页发出的 "!kill 2551014"。
	rec := newRecorder()
	opts := rec.opts("claude-code")
	opts.Pairing.Expect(Delivery{ID: "d-kill", Text: "!kill 2551014", Sender: wire.ConvSender{Kind: "user"}})
	p := New(opts)
	p.SetSource("sample")
	f := NewLineFeeder(p, 0)
	rows := lines("claude/shell-kill.jsonl")
	f.Write(rows[0])
	first := shellOf(snapshotItems(p))
	if len(first) != 1 || first[0].Shell.State != wire.ConvActionRunning || first[0].Shell.Command != "kill 2551014" || first[0].Text != "! kill 2551014" {
		t.Fatalf("命令记录先到：想要一条 running 的命令条目，得到 %+v", first)
	}
	f.Write(rows[1])
	p.FlushUnknown()
	items := snapshotItems(p)
	noTags(items)
	cmds := shellOf(items)
	if len(cmds) != 1 {
		t.Fatalf("两条记录只该有一条命令条目，得到 %d 条：%+v", len(cmds), items)
	}
	c := cmds[0]
	if c.ID != first[0].ID {
		t.Fatalf("输出到达必须更新同一条：id %q → %q", first[0].ID, c.ID)
	}
	if c.Shell.State != wire.ConvActionDone || c.Shell.Stdout != "" || c.Shell.Stderr != "" || c.Shell.ExitCode != nil {
		t.Fatalf("kill 的结果：想要 done、无输出、无退出码，得到 %+v", c.Shell)
	}
	if c.Source != wire.ConvSourceKite || c.DeliveryID != "d-kill" || c.Text != "! kill 2551014" {
		t.Fatalf("配对：想要 kite 来源、送达编号 d-kill、正文 `! kill 2551014`，得到 %q %q %q", c.Source, c.DeliveryID, c.Text)
	}
	if len(rec.pairs) != 1 || rec.pairs[0].Kind != PairPaired || rec.pairs[0].DeliveryID != "d-kill" {
		t.Fatalf("配对进展应恰好一次 paired：%+v", rec.pairs)
	}

	// 带错误输出、该轮正常收尾：命令前后的空白去掉；stderr 原样；退出码不猜；轮是 done；智能体随后的回复照常是另一条。
	_, _, items = feedAll("claude/shell-sudo.jsonl", nil)
	noTags(items)
	cmds = shellOf(items)
	if len(cmds) != 1 {
		t.Fatalf("sudo：想要 1 条命令条目，得到 %d", len(cmds))
	}
	sh := cmds[0].Shell
	if sh.Command != "sudo -u lumenlan-runner rm -rf /home/userymuvkkiskbu/actions-runner-02/_work/kite/kite" || sh.State != wire.ConvActionDone ||
		sh.Stdout != "" || sh.Stderr != "sudo: A terminal is required to authenticate\n" || sh.ExitCode != nil || sh.DurationMs != 37 {
		t.Fatalf("sudo 的结果不对：%+v", sh)
	}
	if cmds[0].Source != wire.ConvSourceTerminal {
		t.Fatalf("没有对应的网页发送时来源是终端：%q", cmds[0].Source)
	}
	turns := 0
	for _, it := range items {
		if it.Kind == wire.ConvKindTurn {
			turns++
			if it.State != wire.ConvTurnDone {
				t.Fatalf("命令开的这一轮该以 done 收尾：%q", it.State)
			}
		}
	}
	if turns != 1 {
		t.Fatalf("想要恰好 1 轮，得到 %d", turns)
	}

	// 输出里有 Claude 自己追加的「Shell cwd was reset」：原样保留，字节数照实记。
	_, _, items = feedAll("claude/shell-exit-cwd.jsonl", nil)
	cmds = shellOf(items)
	if len(cmds) != 1 || !strings.HasSuffix(cmds[0].Shell.Command, "echo exit=$?") || strings.HasPrefix(cmds[0].Shell.Command, " ") {
		t.Fatalf("exit-cwd 的命令不对：%+v", cmds)
	}
	sh = cmds[0].Shell
	if sh.Stdout != "exit=0" || sh.Stderr != "\nShell cwd was reset to /home/you/Projects/kite" || sh.ExitCode != nil || sh.Bytes != int64(len(sh.Stdout)+len(sh.Stderr)) || sh.Truncated {
		t.Fatalf("exit-cwd 的输出不对：%+v", sh)
	}

	// C2：被中断。真实的命令记录后接真实的「中断」记录：命令与这一轮一起落 interrupted。
	_, _, items = feedAll("claude/shell-interrupted.jsonl", nil)
	cmds = shellOf(items)
	if len(cmds) != 1 || cmds[0].Shell.State != wire.ConvActionInterrupted {
		t.Fatalf("被中断的命令该落 interrupted：%+v", cmds)
	}

	// 孤儿输出（回看窗从中间开始，看不到命令那条）：不丢输出，建一条没有命令原文的条目，也不开出带标签的气泡。
	orphanRec := newRecorder()
	orphanProj := New(orphanRec.opts("claude-code"))
	orphanProj.SetSource("sample")
	NewLineFeeder(orphanProj, 0).Write(rows[1])
	orphanProj.FlushUnknown()
	items = snapshotItems(orphanProj)
	noTags(items)
	cmds = shellOf(items)
	if len(cmds) != 1 || cmds[0].Shell.Command != "" || cmds[0].Shell.State != wire.ConvActionDone || cmds[0].Text != "!" {
		t.Fatalf("孤儿输出：想要一条没有命令原文的 done 条目，得到 %+v", cmds)
	}

	// 回看归档与进行中的投影同一口径：只有一条命令条目、没有标签；事实计数里命令记 1 条用户话、输出并进去。
	sudo := readSample(t, "claude/shell-sudo.jsonl")
	legacy := LegacyArchiveItems("s1", "claude-code", sudo, false)
	noTags(legacy)
	cmds = shellOf(legacy)
	if len(cmds) != 1 || cmds[0].Shell.Command != sudoCommand || cmds[0].Shell.State != wire.ConvActionDone || cmds[0].Shell.Stderr != "sudo: A terminal is required to authenticate\n" || cmds[0].Text != "! "+sudoCommand {
		t.Fatalf("回看归档：想要 1 条 done 的命令条目，得到 %+v", cmds)
	}
	facts, err := LegacySourceFacts(sudo)
	if err != nil || facts.UserText != 1 || facts.Ignored["shell-output"] != 1 {
		t.Fatalf("回看事实：想要 userText=1、shell-output 并入 1 条，得到 %+v err=%v", facts, err)
	}

	factOpts := newRecorder().opts("claude-code")
	var proj *Projection
	var userFacts []string
	factOpts.UserFactSink = func(facts []UserFact) {
		proj.CurrentTurn() // A sink that runs under the projection lock would deadlock here.
		for _, fact := range facts {
			userFacts = append(userFacts, fact.Kind)
		}
	}
	proj = New(factOpts)
	model := lines("claude/local-command-model.jsonl")
	batch := make([]Line, 0, len(model)+3)
	for _, data := range model {
		batch = append(batch, Line{Data: data})
	}
	batch = append(batch,
		Line{Data: []byte(`{"type":"user","uuid":"custom","message":{"role":"user","content":"<command-name>/custom</command-name>"}}`)},
		Line{Data: []byte(`{"type":"user","uuid":"stderr","message":{"role":"user","content":"<local-command-stderr>command failed</local-command-stderr>"}}`)},
		Line{Data: []byte(`{"type":"user","uuid":"compact","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`)},
	)
	done := make(chan struct{})
	go func() { proj.FeedBatchNoDefer(batch, 0); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("user-fact delivery held the projection lock")
	}
	if want := []string{UserFactPrompt, UserFactLocalCommand, UserFactLocalCommand, UserFactCompact}; !slices.Equal(userFacts, want) {
		t.Fatalf("ordered user facts = %v, want %v", userFacts, want)
	}

}

const sudoCommand = "sudo -u lumenlan-runner rm -rf /home/userymuvkkiskbu/actions-runner-02/_work/kite/kite"

// 判据 C3：Codex 的用户命令（记录里 source=user_shell）是一条用户命令条目，不是智能体的动作卡；
// 退出码照实：成功样本 0、被中断的样本 -1 落 failed。输出长到要折叠的那条原样带进来。
func TestCodexUserShellCommandIsOneItem(t *testing.T) {
	for _, tc := range []struct {
		rel, command string
		state        string
		exit         int
		stdout       string
		lines        int
	}{
		{"codex/shell-user-pwd.jsonl", "pwd", wire.ConvActionDone, 0, "/home/you/worktree/kite-kbi-probe\n", 1},
		{"codex/shell-user-seq.jsonl", "seq 1 120", wire.ConvActionDone, 0, "", 120},
		{"codex/shell-user-aborted.jsonl", "/usr/bin/python3 '/home/you/Works/demo/screen-clips/示例栏目/EP01-样片/record_screen.py'", wire.ConvActionFailed, -1, "command aborted by user", 1},
	} {
		p, _ := replay(t, "codex", readSample(t, tc.rel), whole)
		if tc.rel == "codex/shell-user-aborted.jsonl" {
			if id, state := p.CurrentTurn(); id == "" || state != wire.ConvTurnInterrupted {
				t.Fatalf("中断样本的轮次应为 interrupted：id=%s state=%s", id, state)
			}
		}
		items := snapshotItems(p)
		cmds := shellOf(items)
		if len(cmds) != 1 {
			t.Fatalf("%s：想要恰好 1 条命令条目，得到 %d", tc.rel, len(cmds))
		}
		for _, it := range items {
			if it.Kind == wire.ConvKindAction && it.ActionKind == wire.ConvActionCommand {
				t.Fatalf("%s：用户命令不该再画成动作卡：%+v", tc.rel, it)
			}
		}
		sh := cmds[0].Shell
		if sh.Command != tc.command || sh.State != tc.state || sh.ExitCode == nil || *sh.ExitCode != tc.exit {
			t.Fatalf("%s：命令 / 状态 / 退出码不对：%+v", tc.rel, sh)
		}
		if tc.stdout != "" && sh.Stdout != tc.stdout {
			t.Fatalf("%s：输出不对：%q", tc.rel, sh.Stdout)
		}
		if got := strings.Count(strings.TrimRight(sh.Stdout, "\n"), "\n") + 1; got != tc.lines {
			t.Fatalf("%s：输出行数想要 %d，得到 %d", tc.rel, tc.lines, got)
		}
		if cmds[0].Text != "! "+tc.command {
			t.Fatalf("%s：正文想要 `! 命令`，得到 %q", tc.rel, cmds[0].Text)
		}
	}
}

// 只记元数据的记录不进对话、也不上报；真认不出的照报。字段结构取自本机真实记录，取值虚构。
func TestMetadataRecordsAreNotReportedAsUnknown(t *testing.T) {
	for vendor, lines := range map[string][]string{
		"claude-code": {
			`{"type":"data-flow-records","v":1,"sessionId":"s","records":[{"response_id":"r","listed":["t"]}]}`,
			`{"type":"api-request-route","provider":"p","credential":"c","sessionId":"s"}`,
			`{"type":"session-owner","accountUuid":"a","organizationUuid":"o","sessionId":"s"}`,
			`{"type":"call-started","sessionId":"s","timestamp":"2026-01-01T00:00:00Z","toolUseId":"toolu_x","name":"Bash","input":{"command":"ls"},"promptUuid":"p","lastRowUuid":"l"}`,
			`{"type":"pr-link","sessionId":"s","prNumber":1,"prUrl":"https://example.com/1","prRepository":"o/r","timestamp":"2026-01-01T00:00:00Z"}`,
			`{"type":"tools-used","tools":["Bash"],"sessionId":"s"}`,
			`{"type":"derived-from","v":1,"sessionId":"s","sessions":[{"type":"local","id":"x","via":"fork"}]}`,
			`{"type":"file-history-delta","messageId":"m","snapshotMessageId":"n","trackingPath":"a.txt","backup":{"backupFileName":null,"version":1,"backupTime":"2026-01-01T00:00:00Z","realParentDir":"/w"},"timestamp":"2026-01-01T00:00:00Z"}`,
			`{"type":"future-record"}`,
		},
		"codex": {
			`{"timestamp":"2026-01-01T00:00:00Z","ordinal":1,"type":"event_msg","payload":{"type":"raw_response_completed","response_id":"r","token_usage":{"total_tokens":1}}}`,
			`{"timestamp":"2026-01-01T00:00:00Z","ordinal":2,"type":"event_msg","payload":{"type":"future_event"}}`,
		},
	} {
		_, rec := replay(t, vendor, []byte(strings.Join(lines, "\n")+"\n"), whole)
		// 旧归档补算的覆盖核对同一口径：元数据不算丢消息，认不出的那一条才算。
		if vendor == "claude-code" {
			if f, err := LegacySourceFacts([]byte(strings.Join(lines, "\n"))); err != nil || f.Other != 1 {
				t.Errorf("legacy facts = %+v %v, want exactly one unknown record", f, err)
			}
		}
		want := map[string]string{"claude-code": "future-record", "codex": "event_msg:future_event"}[vendor]
		if len(rec.shapes) != 1 || rec.shapes[0].RecordType != want || rec.shapes[0].Fatal {
			t.Errorf("%s shapes = %+v, want only %s", vendor, rec.shapes, want)
		}
	}
}
