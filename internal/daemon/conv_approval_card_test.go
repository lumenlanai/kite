//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

type approvalKeys struct {
	fakeSizeBackend
	written *bytes.Buffer
}

func (k approvalKeys) Write(p []byte) (int, error) { return k.written.Write(p) }

// 「Tool use」确认框（2.1.357 实拍版式）：钩子给工具与参数，屏上一框对得上才出按钮；认不出只请用户去终端。
func TestClaudeToolApprovalCard(t *testing.T) {
	const sid, vendor, tool = "s-tool-approval", "claude-code", "mcp__claude-artifacts__delete_artifact"
	const slug, title = "158d85c7-d761-4d98-8e1d-343f293e4a5d", "zzZ 图标三种改法"
	rule, dashed := strings.Repeat("─", 100), strings.Repeat("╌", 100)
	input, args := []string{rule, "❯ ", rule, "  ? for shortcuts"}, map[string]string{"slug": slug, "artifact_title": title}
	box := func(params []string, tail ...string) []string {
		lines := []string{rule, " Tool use", " Claude Artifacts — Delete this artifact Tool: (MCP)", dashed}
		lines = append(append(lines, params...), dashed,
			" About the Claude Artifacts — Delete this artifact Tool:",
			" │ Permanently delete an artifact the user owns. This cannot be…",
			" (ctrl+o to expand description)", "", " Do you want to proceed?")
		return append(lines, tail...)
	}
	params, noFirst := []string{fmt.Sprintf(" slug: %q", slug), fmt.Sprintf(" artifact_title: %q", title)}, []string{" ❯ No", "   Yes"}
	numbered := []string{" ❯ 1. Yes", "   2. No", "", " Esc to cancel · Tab to amend"}
	long := strings.Repeat("长标题", 60)
	folded := []rune(fmt.Sprintf("artifact_title: %q", long))
	wrapped := []string{params[0], " " + string(folded[:40]), " " + string(folded[40:80]), " " + string(folded[80:120]), " " + string(folded[120:160]), " " + string(folded[160:])}

	type rig struct { // draw 只换屏不同步，paint 换屏并同步
		ps     *ptySession
		keys   *bytes.Buffer
		frames chan wire.Frame
		draw   func([]string)
		paint  func([]string)
		card   func() *wire.ConvItem
		feed   func(string)
	}
	// open 走生产链路：钩子载荷 → 事件文件记录（无正文）+ 本机 socket 正文 → supervisor。
	open := func(t *testing.T, screen []string, hookTool string, args map[string]string) rig {
		t.Helper()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
		r := rig{keys: &bytes.Buffer{}, frames: make(chan wire.Frame, 256)}
		emit := func(f wire.Frame) {
			if f.Type == wire.TypeTermMenu {
				r.frames <- f
			}
		}
		sup := NewProcSupervisor(t.Context(), &Config{}, emit, nil, zap.NewNop())
		emu := drainedEmu(t, 100, 40)
		r.ps = &ptySession{sessionID: sid, sup: sup, emu: emu, be: approvalKeys{written: r.keys}}
		r.ps.configureConv(vendor)
		sup.sessions[sid], sup.sessMeta[sid] = r.ps, sessionMeta{vendor: vendor}
		if err := sup.bindArbiterRun(sid, vendor, "run-tool-approval", ""); err != nil {
			t.Fatal(err)
		}
		r.draw = func(lines []string) {
			if _, err := emu.Write([]byte("\x1b[2J\x1b[H" + strings.Join(lines, "\r\n"))); err != nil {
				t.Fatal(err)
			}
		}
		r.paint = func(lines []string) { r.draw(lines); r.ps.syncConvWaiting() }
		r.feed = func(record string) {
			line := []byte(fmt.Sprintf(record, time.Now().UTC().Format(time.RFC3339Nano)))
			r.ps.queueConvLine(nativeLine{Data: line, Start: 0, End: int64(len(line)) + 1})
			r.ps.flushConvLines(true)
		}
		r.card = func() *wire.ConvItem {
			return waitingOf(r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: sid}).Items)
		}
		r.feed(`{"type":"user","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"删掉它"}}`)
		r.feed(`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"` + tool + `","input":{}}],"stop_reason":"tool_use"}}`)
		r.paint(screen)
		toolInput := fmt.Sprintf(`{"slug":%q,"artifact_title":%q}`, args["slug"], args["artifact_title"])
		payload := []byte(fmt.Sprintf(`{"hook_event_name":"PermissionRequest","session_id":"native-tool","tool_name":%q,"tool_input":%s}`, hookTool, toolInput))
		record, ok := normalizeVendorWaitOutcome(vendor, "blocked", payload)
		if !ok {
			t.Fatal("permission hook rejected")
		}
		record.ObservedAtMs, record.Token = time.Now().UnixMilli(), "token"
		socket := fmt.Sprintf("/tmp/kite-ap-%d", time.Now().UnixNano()) // macOS 限制 socket 路径长度；关闭监听即删除
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		sent := make(chan tuiEventBody, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var got struct {
				Event struct {
					Body tuiEventBody `json:"body"`
				} `json:"kiteTUIEvent"`
			}
			_ = json.Unmarshal(line, &got)
			sent <- got.Event.Body
			_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
		}()
		if !sendTUIEventBody(socket, sid, "key", "token", record) {
			t.Fatal("hook body not handed over")
		}
		onDisk := stripTUIEventBody(record)
		if raw, err := json.Marshal(onDisk); err != nil || bytes.Contains(raw, []byte(slug)) {
			t.Fatalf("parameters reached the event file: %s (%v)", raw, err)
		}
		bodies := &tuiEventBodies{}
		bodies.put(sid, "token", record.EventID, <-sent)
		bodies.fill(sid, &onDisk)
		if !sup.reportTUIOutcome(sid, vendor, onDisk) {
			t.Fatal("permission hook not applied")
		}
		return r
	}
	for _, tc := range []struct {
		name   string
		screen []string
		title  string
		labels []string
		pick   string
		keys   string
	}{
		{"unnumbered yes", box(params, noFirst...), title, []string{"No", "Yes"}, "Yes", "\x1b[B\r"},
		{"unnumbered no", box(params, noFirst...), title, []string{"No", "Yes"}, "No", "\r"},
		{"numbered yes", box(params, numbered...), title, []string{"Yes", "No"}, "Yes", "1\r"},
		{"numbered no", box(params, numbered...), title, []string{"Yes", "No"}, "No", "2\r"},
		{"wrapped parameter", box(wrapped, noFirst...), long, []string{"No", "Yes"}, "No", "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, tc.screen, tool, map[string]string{"slug": slug, "artifact_title": tc.title})
			card := r.card()
			if card == nil || card.State != wire.ConvWaitOpen || card.Tool != tool || card.ActionID != sid+":toolu_1" ||
				card.Detail != fmt.Sprintf("slug: %q\nartifact_title: %q", slug, tc.title) {
				t.Fatalf("card: %+v", card)
			}
			var labels []string
			index := -1
			for _, o := range card.Options {
				labels = append(labels, o.Label)
				if o.Label == tc.pick {
					index = o.Index
				}
			}
			if strings.Join(labels, "|") != strings.Join(tc.labels, "|") {
				t.Fatalf("options: %v", labels)
			}
			menu, ok := detectClaudeMenuFull([]byte(convViewport(r.ps.emu)))
			if !ok {
				t.Fatal("no terminal menu")
			}
			r.ps.emitMenu(menu, ok)
			var sent wire.TermMenu
			for len(r.frames) > 0 {
				f := <-r.frames
				if err := f.Decode(&sent); err != nil {
					t.Fatal(err)
				}
			}
			if sent.Prompt != tool+"\n"+card.Detail || len(sent.Options) != 2 {
				t.Fatalf("term menu: %+v", sent)
			}
			r.draw(box([]string{` slug: "another"`, params[1]}, noFirst...))
			if err := r.ps.SelectMenu(card.MenuID, index); err == nil || r.keys.Len() != 0 {
				t.Fatalf("stale panel was driven: keys=%q err=%v", r.keys.String(), err)
			}
			r.draw(tc.screen)
			if err := r.ps.SelectMenu(card.MenuID, index); err != nil || r.keys.String() != tc.keys {
				t.Fatalf("keys=%q err=%v", r.keys.String(), err)
			}
			r.paint(input)
			r.feed(`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`)
			if closed := r.card(); closed == nil || closed.State != wire.ConvWaitAnswered {
				t.Fatalf("closed: %+v", closed)
			}
		})
	}
	for _, tc := range []struct {
		name     string
		screen   []string
		hookTool string
		args     map[string]string
		tool     string
	}{
		{"parallel call with other parameters", box(params, noFirst...), tool, map[string]string{"slug": "other", "artifact_title": title}, tool},
		{"parallel tool with the same parameters", box(params, noFirst...), "mcp__claude-artifacts__unpin_artifact", args, ""},
		{"truncated parameter", box([]string{params[0], ` artifact_title: "zzZ 图标…`}, noFirst...), tool, args, tool},
		{"unknown panel", []string{rule, " Something new", " Continue?", "", " ❯ Sure", "   Never"}, tool, args, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, tc.screen, tc.hookTool, tc.args)
			card := r.card()
			if card == nil || card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitApproval || len(card.Options) != 0 || card.Detail != "" || card.Tool != tc.tool {
				t.Fatalf("card: %+v", card)
			}
			if err := r.ps.SelectMenu(card.MenuID, 0); err == nil || r.keys.Len() != 0 {
				t.Fatalf("unverified panel was driven: keys=%q err=%v", r.keys.String(), err)
			}
			r.paint(input) // 框没了：提示整张撤掉
			if left := r.card(); left != nil {
				t.Fatalf("notice stayed: %+v", left)
			}
		})
	}

}
