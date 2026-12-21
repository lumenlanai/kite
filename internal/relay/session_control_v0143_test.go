package relay

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/vt"

	"github.com/lumenlanai/kite/lib/termsnap"
	"github.com/lumenlanai/kite/wire"
)

// 验证 MCP 与网页共用 PTY 会话的权限检查。

func seedTUISession(t *testing.T, a *App, machineID, sessionID, vendor string) {
	t.Helper()
	// This helper models an ordinary owner-created TUI. Persist that identity
	// explicitly; sharing-created/legacy sessions use their own StartedBy fixture.
	owner, _, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		t.Fatal(err)
	}
	agent := "claude"
	if spec, ok := wire.VendorSpecByName(vendor); ok && vendor != "claude-code" {
		agent = spec.Name // 会话的 agent 名与它跑的 vendor 一致，用量按 vendor 换算旧写法才对得上
	}
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{
		SessionID: sessionID, MachineID: machineID, Agent: agent, Vendor: vendor, Workspace: "~/work", TUI: true, StartedBy: owner,
	})
}

// collectDaemonFrames 取走假 daemon 上已排队的帧（非阻塞）。
func collectDaemonFrames(dc *wsConn) []wire.Frame {
	var out []wire.Frame
	for {
		select {
		case m := <-dc.send:
			out = append(out, m.json)
		default:
			return out
		}
	}
}

// 读屏导出：快照的前导 CAN 不进明文；Claude 输入框里的灰字按空框导出、原文给 inputHint，真敲的字照常。
func TestReadSessionScreenMarksClaudeInputHint(t *testing.T) {
	a := newTestApp()
	files := []string{"00-startup.raw", "01-slow-paste.raw", "02-slow-enter.raw", "03-typed.raw", "04-queued.raw"}
	for i, c := range []struct{ box, hint string }{{"❯ 排队的第二条消息", ""}, {"❯", "Press up to edit queued messages"}} {
		screen, modes, z := vt.NewEmulator(80, 24), termsnap.NewModeTracker(24), termsnap.StringSanitizer{}
		go func() { _, _ = io.Copy(io.Discard, screen) }() // 终端查询的应答没人读，排掉
		for _, f := range files[:4+i] {                    // 真敲的字 / 回车进排队后的灰字
			data, err := os.ReadFile(filepath.Join("testdata", "claude_screen", "2.1.330", f))
			if err != nil {
				t.Fatal(err)
			}
			modes.Scan(data)
			termsnap.WriteSanitized(screen, &z, data)
		}
		snap := termsnap.RenderScreenSnapshot(screen, modes.RestoreSeq(), modes.CursorVisible())
		sid := files[3+i]
		mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: sid, MachineID: "m1", Agent: "claude-code", Vendor: "claude-code", TUI: true})
		if err := a.sessions.SetTermSnapshot(sid, base64.StdEncoding.EncodeToString(snap), 1); err != nil {
			t.Fatal(err)
		}
		s, _ := a.sessions.Get(sid)
		s.Running = false
		got, err := a.readSessionScreen(context.Background(), "", s)
		if err != nil {
			t.Fatal(err)
		}
		out := got.(map[string]any)
		text, box := out["text"].(string), ""
		for _, line := range strings.Split(text, "\n") {
			if strings.Contains(line, "❯") {
				box = strings.Join(strings.Fields(line), " ") // Claude 在 ❯ 后用不换行空格
			}
		}
		if hint, _ := out["inputHint"].(string); strings.HasPrefix(text, "\x18") || box != c.box || hint != c.hint {
			t.Fatalf("%s: box=%q hint=%q leadingCAN=%t", sid, box, hint, strings.HasPrefix(text, "\x18"))
		}
	}
}
