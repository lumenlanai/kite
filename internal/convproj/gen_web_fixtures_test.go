package convproj

// 生成网页（apps/kite-web）本地调试页与组件测试用的对话夹具：把 testdata 里的真实记录样本按 N1 的投影重放，
// 把投影出的统一消息（ConvItem）连同每处编辑的差异原文写成 JSON。夹具只来自样本，不手写。
// 重新生成：KITE_GEN_WEB_FIXTURES=$PWD/out go test ./internal/convproj -run TestGenWebFixtures -count=1，
// 把需要的几份拷进 apps/kite-web/src/api/chatFixtures/；TestWebFixturesUpToDate 保证提交进去的那几份与样本重放结果逐字节一致。
import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

type webFixture struct {
	Scene   string                     `json:"scene"`
	Source  string                     `json:"source"`
	Support wire.ConvSupport           `json:"support"`
	Items   []wire.ConvItem            `json:"items"`
	Patches map[string]webFixturePatch `json:"patches,omitempty"`
}

type webFixturePatch struct {
	Path  string `json:"path"`
	Patch string `json:"patch"`
}

func buildWebFixture(p *Projection, scene, source, vendor string) webFixture {
	items := snapshotItems(p)
	// 等待卡是生成时才开的，时间取「现在」会让每次生成的结果都不同：压到前一条的时间上。
	var last int64
	for _, it := range items {
		if it.Kind != wire.ConvKindWaiting && it.At > last {
			last = it.At
		}
	}
	for i := range items {
		if items[i].Kind == wire.ConvKindWaiting && items[i].At > last {
			items[i].At = last
		}
	}
	fx := webFixture{Scene: scene, Source: source, Support: wire.ConvSupport{Vendor: vendor, Supported: true}, Items: items, Patches: map[string]webFixturePatch{}}
	for _, it := range items {
		if it.Kind != wire.ConvKindAction {
			continue
		}
		for i := range it.Changes {
			path, patch, reason := p.EditPatch(it.ID, i)
			if reason == "" {
				fx.Patches[it.ID+"#"+itoa(i)] = webFixturePatch{Path: path, Patch: patch}
			}
		}
	}
	return fx
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// 样本是在开发机上录的，里面带着当时的工作目录；夹具里换成演示目录，不留开发机路径。
var sampleWorkdir = regexp.MustCompile(`(?:/w)?/home/worktree/[^/"\\ ]+/samples/edits/[a-z]+-ws`)

var sampleLabdir = regexp.MustCompile(`/w/lab/[a-z]+-ws`)

var sampleTmpdir = regexp.MustCompile(`/tmp/claude-1000/-home-[a-z]+-worktree-[a-z0-9-]+-samples-[a-z]+-[a-z]+-ws`)

func writeWebFixture(t *testing.T, dir string, fx webFixture) {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(fx); err != nil {
		t.Fatal(err)
	}
	out := sampleWorkdir.ReplaceAll(buf.Bytes(), []byte("/home/demo/notes"))
	out = sampleLabdir.ReplaceAll(out, []byte("/home/demo/notes"))
	out = sampleTmpdir.ReplaceAll(out, []byte("/tmp/claude-1000/-home-demo-notes"))
	out = bytes.ReplaceAll(out, []byte(" you you "), []byte(" demo demo "))
	if err := os.WriteFile(filepath.Join(dir, fx.Scene+".json"), out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 网页夹具目录里提交的那几份（其余的生成结果网页用不到，不提交）。
const webFixtureDir = "../../web/src/api/chatFixtures"

// 提交进网页的夹具必须就是样本重放的结果：不手写、不手改。
func TestWebFixturesUpToDate(t *testing.T) {
	entries, err := os.ReadDir(webFixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	genWebFixtures(t, dir)
	for _, e := range entries {
		want, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Errorf("%s：样本重放里没有这一份（夹具不能手写）", e.Name())
			continue
		}
		got, err := os.ReadFile(filepath.Join(webFixtureDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s 与样本重放结果不一致；重新生成并拷过去（见文件头注释）", e.Name())
		}
	}

	raw, err := os.ReadFile(filepath.Join(webFixtureDir, "claude-bash-edits.json"))
	if err != nil {
		t.Fatal(err)
	}
	var bash webFixture
	if err := json.Unmarshal(raw, &bash); err != nil {
		t.Fatal(err)
	}
	expected := []struct {
		op             string
		added, removed int
	}{
		{wire.ConvChangeCreate, 55, 0},
		{wire.ConvChangeDelete, 0, 55},
	}
	i := 0
	for _, item := range bash.Items {
		if item.ActionKind != wire.ConvActionCommand {
			continue
		}
		if i >= len(expected) || len(item.Changes) != 1 {
			t.Fatalf("命令 %q 应恰有一处改动：%+v", item.ID, item.Changes)
		}
		change, want := item.Changes[0], expected[i]
		patch := bash.Patches[item.ID+"#0"]
		if change.Op != want.op || change.Added == nil || *change.Added != want.added ||
			change.Removed == nil || *change.Removed != want.removed || !change.Diffable ||
			patch.Path != change.Path || patch.Patch == "" {
			t.Fatalf("命令 %q 的改动或差异不符：%+v", item.ID, change)
		}
		i++
	}
	if i != len(expected) {
		t.Fatalf("预期 cp 和 rm 两条命令，实际 %d 条", i)
	}
}

func genWebFixtures(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// C11: scenes are generated from the unchanged interactive native sample.
	oc := ocProjection()
	if err := oc.ReplayOpenCodeExport(readSample(t, "opencode/oc-a-tui-export.json")); err != nil {
		t.Fatal(err)
	}
	writeWebFixture(t, dir, buildWebFixture(oc, "opencode-replayed", "opencode/oc-a-tui-export.json", VendorOpenCode))
	liveOC := ocProjection()
	for _, line := range ocLines(t) {
		liveOC.FeedBatchNoDefer([]Line{line}, 0)
		var ev struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(line.Data, &ev)
		if ev.Type == "form.created" {
			writeWebFixture(t, dir, buildWebFixture(liveOC, "opencode-question", "opencode/oc-a-tui-live.jsonl until form.created", VendorOpenCode))
			break
		}
	}
	samples := []struct{ vendor, file, scene string }{
		{VendorClaude, "subtask/claude-completed.jsonl", "claude-subtask-completed"},
		{VendorClaude, "subtask/claude-killed.jsonl", "claude-subtask-killed"},
		{VendorClaude, "subtask/claude-stopped.jsonl", "claude-subtask-stopped"},
		{VendorClaude, "subtask/claude-foreground.jsonl", "claude-subtask-foreground"},
		{VendorClaude, "subtask/claude-failed.jsonl", "claude-subtask-failed"},
		{VendorClaude, "claude/e1c.jsonl", "claude-e1c"},
		{VendorClaude, "claude/e2-kill.jsonl", "claude-e2-kill"},
		{VendorClaude, "claude/e3-resume-ask.jsonl", "claude-e3-resume-ask"},
		{VendorClaude, "claude/edits.jsonl", "claude-edits"},
		{VendorClaude, "claude/bash-edits.jsonl", "claude-bash-edits"},
		{VendorClaude, "claude/stage.jsonl", "claude-stage"},
		{VendorClaude, "claude/thoughts-between-commands.jsonl", "claude-thoughts-replay"},
		{VendorCodex, "codex/apply-patch.jsonl", "codex-apply-patch"},
		{VendorCodex, "codex/c2.jsonl", "codex-c2"},
		{VendorCodex, "codex/c3.jsonl", "codex-c3"},
	}
	for _, s := range samples {
		raw := readSample(t, s.file)
		lines := bytes.Split(bytes.TrimRight(raw, "\n"), []byte("\n"))
		// 整份。
		p, _ := replay(t, s.vendor, raw, whole)
		writeWebFixture(t, dir, buildWebFixture(p, s.scene, s.file, s.vendor))

		// 这一轮还在跑：从头喂，停在「最后一轮开着、已经有十几条」的最早一行；再放一张等待卡（批准命令 / 没有选项的提问）。
		rec := newRecorder()
		q := New(rec.opts(s.vendor))
		q.SetSource("sample")
		f := NewLineFeeder(q, 0)
		cut := -1
		for i, l := range lines {
			f.Write(append(append([]byte(nil), l...), '\n'))
			if _, state := q.CurrentTurn(); state == wire.ConvTurnRunning && len(snapshotItems(q)) >= 12 {
				cut = i
				break
			}
		}
		if cut < 0 {
			t.Logf("%s: 没有找到「还在跑」的切点，跳过 running 变体", s.scene)
			continue
		}
		writeWebFixture(t, dir, buildWebFixture(q, s.scene+"-running", s.file, s.vendor))
		running := ""
		for _, it := range snapshotItems(q) {
			if it.Kind == wire.ConvKindAction && it.State == wire.ConvActionRunning {
				running = it.ID // 这张演示卡等的就是样本里最后一条还在跑的动作
			}
		}
		q.OpenWaiting(WaitingSpec{
			Kind: "approval", MenuID: "m-approve", Prompt: "要运行这条命令吗？", Detail: "rm -rf ./build && make release", ActionID: running,
			Options: []wire.ConvOption{{Index: 1, Label: "是，运行一次"}, {Index: 2, Label: "是，且本会话内不再询问"}, {Index: 3, Label: "否，告诉智能体换个做法"}},
		})
		writeWebFixture(t, dir, buildWebFixture(q, s.scene+"-approve", s.file, s.vendor))
		q.ResolveWaiting("m-approve", wire.ConvWaitAnswered, "是，运行一次")
		q.OpenWaiting(WaitingSpec{Kind: "question", MenuID: "", Prompt: "要把 release 分支也一起更新吗？", Detail: "分支名：release/v0.25.1"})
		writeWebFixture(t, dir, buildWebFixture(q, s.scene+"-question", s.file, s.vendor))
	}
	genCodexSubtaskWebFixtures(t, dir)
	genShellWebFixtures(t, dir)
}

// genShellWebFixtures 生成「用户在对话里运行的命令」各态：全部取自 testdata 里的真实记录（见 testdata/claude/shell-README.md）。
// 记录里带开发机路径的几份（exit-cwd / pwd / aborted）不进网页夹具。
func genShellWebFixtures(t *testing.T, dir string) {
	t.Helper()
	feed := func(vendor, rel string, keep func(i int) bool) *Projection {
		raw := readSample(t, rel)
		lines := bytes.Split(bytes.TrimRight(raw, "\n"), []byte("\n"))
		p := New(Options{SessionID: "s-web-shell", Vendor: vendor, Pairing: NewPairing()})
		p.SetSource("sample")
		f := NewLineFeeder(p, 0)
		for i, l := range lines {
			if keep == nil || keep(i) {
				f.Write(append(append([]byte(nil), l...), '\n'))
			}
		}
		p.FlushUnknown()
		return p
	}
	scenes := []struct {
		vendor, rel, scene string
		keep               func(i int) bool
	}{
		{VendorClaude, "claude/shell-kill.jsonl", "claude-shell-running", func(i int) bool { return i == 0 }},
		{VendorClaude, "claude/shell-kill.jsonl", "claude-shell-kill", nil},
		{VendorClaude, "claude/shell-sudo.jsonl", "claude-shell-sudo", nil},
		{VendorClaude, "claude/shell-interrupted.jsonl", "claude-shell-interrupted", nil},
		{VendorClaude, "claude/shell-kill.jsonl", "claude-shell-orphan", func(i int) bool { return i == 1 }},
		{VendorCodex, "codex/shell-user-seq.jsonl", "codex-shell-seq", nil},
	}
	for _, sc := range scenes {
		writeWebFixture(t, dir, buildWebFixture(feed(sc.vendor, sc.rel, sc.keep), sc.scene, sc.rel, sc.vendor))
	}
}

func TestGenWebFixtures(t *testing.T) {
	dir := os.Getenv("KITE_GEN_WEB_FIXTURES")
	if dir == "" {
		dir = t.TempDir()
	}
	genWebFixtures(t, dir)
}

func genCodexSubtaskWebFixtures(t *testing.T, dir string) {
	p := New(Options{SessionID: "s-web-codex-subtask", Vendor: VendorCodex})
	NewLineFeeder(p, 0).Write(readSample(t, "subtask/codex-parent.jsonl"))
	writeWebFixture(t, dir, buildWebFixture(p, "codex-subtask-running", "subtask/codex-parent.jsonl", VendorCodex))
	feedCodexChildSample(t, p, "child-completed")
	feedCodexChildSample(t, p, "child-interrupted")
	writeWebFixture(t, dir, buildWebFixture(p, "codex-subtask-terminal", "subtask/codex-parent.jsonl + native children", VendorCodex))
}
