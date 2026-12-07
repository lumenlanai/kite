//go:build !windows

package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 🔴 真机门：把一条草稿填进**真 TUI 的输入行**，且它真的不会被发出去。
//
// 为什么这一条必须在真机上跑：`ComposeDraft` 的正确性全押在两件只有真 TUI 才有的事上——
//
//	① 它到底有没有开 bracketed paste（?2004）。开了才能用包裹写多行；单测里那是我们自己
//	   喂进去的一段序列，真 claude 开不开是它说了算。
//	② 写进去的字节会不会被当成提交。单测能断言「我们没写 \r」，但断言不了「TUI 没把它当回车」——
//	   那要看真 TUI 收下之后有没有起一轮。
//
// 不花额度：只把字填进输入行，不按回车、不产生任何模型调用。
func TestRealCLIComposeDraftLandsInInputLineWithoutSending(t *testing.T) {
	requireRealCLI(t)
	// Use normal colored native layouts, as the input parser does in production.
	previous, present := os.LookupEnv("NO_COLOR")
	if err := os.Unsetenv("NO_COLOR"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if present {
			_ = os.Setenv("NO_COLOR", previous)
		} else {
			_ = os.Unsetenv("NO_COLOR")
		}
	})
	for _, vendor := range []string{"claude-code", "codex"} {
		t.Run(vendor, func(t *testing.T) { runRealCLIComposeDraft(t, vendor) })
	}
}

func runRealCLIComposeDraft(t *testing.T, vendor string) {
	name := vendor
	if vendor == "claude-code" {
		name = "claude"
	}
	bin, ok := resolveAgentBin(name)
	if !ok {
		t.Skipf("CLI not installed: %s", name)
	}
	workspace := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", workspace).CombinedOutput(); err != nil {
		t.Fatalf("scratch git init: %v %s", err, out)
	}
	changed := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cfg := &Config{Workspace: workspace, AgentBins: map[string]AgentSpec{name: {Bin: bin}}}
	if vendor == "claude-code" {
		cfg.ClaudeBin = bin
	}
	sup := NewProcSupervisor(ctx, cfg, func(wire.Frame) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}, nil, zap.NewNop())
	sid, err := sup.StartAgent(wire.SessionStart{Agent: name, Workspace: workspace, PermissionMode: "auto", Cols: 120, Rows: 40})
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("missing production PTY")
	}
	t.Cleanup(func() { _ = ps.ForceKill() })
	wait := func(stage string, accept func([]byte) bool) []byte {
		t.Helper()
		deadline := time.NewTimer(30 * time.Second)
		defer deadline.Stop()
		for {
			raw, _, _, _ := ps.Snapshot()
			if accept(raw) {
				return raw
			}
			select {
			case <-changed:
			case <-deadline.C:
				t.Fatalf("%s: native input did not reach expected state:\n%s", stage, raw)
			}
		}
	}
	// Bracketed-paste mode is enabled before the input component is ready. Wait for
	// the actual empty native input box; never send and retry lost user text.
	wait("input ready", func(raw []byte) bool {
		return ps.bracketedPasteOn() && deliveryTestScreen(vendor, raw) == "ready"
	})
	const existing = "我本来在写的半句话"
	if err := ps.WriteInput([]byte(existing)); err != nil {
		t.Fatal(err)
	}
	wait("existing input echoed", func(raw []byte) bool {
		box, ok := tuiInputBox(vendor, raw)
		return ok && strings.Contains(box, existing)
	})
	uploadDir := filepath.Join(workspace, ".kite-uploads")
	before, err := filepath.Glob(filepath.Join(uploadDir, "shot-*.png"))
	if err != nil {
		t.Fatal(err)
	}
	known := make(map[string]bool)
	for _, path := range before {
		known[path] = true
	}
	const note = "优惠券为空时不该显示分隔线"
	if err := ps.ComposeDraft(note, []composeAttachment{
		{Name: "shot.png", Mime: "image/png", Data: []byte("\x89PNG\r\n\x1a\nfake")},
	}, true); err != nil {
		t.Fatal(err)
	}
	after, err := filepath.Glob(filepath.Join(uploadDir, "shot-*.png"))
	if err != nil {
		t.Fatal(err)
	}
	var attachment string
	for _, path := range after {
		if !known[path] {
			attachment = path
			t.Cleanup(func() { _ = os.Remove(path); _ = os.Remove(uploadDir) })
		}
	}
	if attachment == "" {
		t.Fatal("attachment was not staged")
	}
	// The production input-box reader joins wrapped rows. Assert the full staged
	// path, rather than searching rendered ANSI bytes for a fragment split by wrap.
	raw := wait("complete unsent draft", func(raw []byte) bool {
		box, ok := tuiInputBox(vendor, raw)
		return ok && strings.Contains(box, existing) && strings.Contains(box, note) &&
			strings.Contains(box, squeezeSpaces(attachment))
	})
	if deliveryTestScreen(vendor, raw) == "busy" {
		t.Fatalf("draft was submitted instead of retained in the input box:\n%s", raw)
	}
	t.Logf("%s: existing input, note and full attachment path remain unsent", vendor)
}
