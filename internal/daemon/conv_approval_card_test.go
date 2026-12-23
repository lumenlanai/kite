//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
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

// 2.1.357 实拍确认框（标识换成等长中性值）：对得上钩子的工具与参数才出按钮；无编号框只收用户本人点选。
func TestClaudeToolApprovalCard(t *testing.T) {
	const sid, vendor = "s-tool-approval", "claude-code"
	const del, search, read = "mcp__claude-artifacts__delete_artifact", "mcp__acmedemo__kite_search_memory", "mcp__acmedemo__kite_read_action_doc"
	const query = "取画面用的一段比较长的查询文字，用来看终端在一行放不下时会怎样折行，内容本身没有意义 probe one two three four five six seven eight nine ten eleven twelve"
	delInput := `{"slug":"00000000-0000-4000-8000-000000000000","artifact_title":"取画面用，不存在的页面"}`
	delDetail := "slug: \"00000000-0000-4000-8000-000000000000\"\nartifact_title: \"取画面用，不存在的页面\""
	screen := func(name string, swap ...string) []string {
		raw, _ := os.ReadFile("testdata/claude_tool_confirm/" + name + ".txt")
		return strings.Split(strings.NewReplacer(swap...).Replace(strings.TrimRight(string(raw), "\n")), "\n")
	}
	rule := strings.Repeat("─", 162)
	input := []string{rule, "❯ ", rule, "  ? for shortcuts"}
	const newFooter = " tab to amend · ctrl+x r to report unwanted prompt · esc to cancel"

	type rig struct { // draw 只换屏不同步，paint 换屏并同步
		ps          *ptySession
		keys        *bytes.Buffer
		frames      chan wire.Frame
		draw, paint func([]string)
		card        func() *wire.ConvItem
		feed        func(string)
	}
	open := func(t *testing.T, screen []string, hookTool, toolInput string) rig {
		t.Helper()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
		r := rig{keys: &bytes.Buffer{}, frames: make(chan wire.Frame, 256)}
		emit := func(f wire.Frame) {
			if f.Type == wire.TypeTermMenu {
				r.frames <- f
			}
		}
		sup := NewProcSupervisor(t.Context(), &Config{}, emit, nil, zap.NewNop())
		emu := drainedEmu(t, 162, 37)
		r.ps = &ptySession{sessionID: sid, sup: sup, emu: emu, be: approvalKeys{written: r.keys}}
		r.ps.configureConv(vendor)
		sup.sessions[sid], sup.sessMeta[sid] = r.ps, sessionMeta{vendor: vendor}
		if err := sup.bindArbiterRun(sid, vendor, "run-tool-approval", ""); err != nil {
			t.Fatal(err)
		}
		r.draw = func(lines []string) {
			_, _ = emu.Write([]byte("\x1b[2J\x1b[H" + strings.Join(lines, "\r\n")))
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
		r.feed(`{"type":"user","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"开始"}}`)
		r.feed(`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"` + hookTool + `","input":` + toolInput + `}],"stop_reason":"tool_use"}}`)
		r.paint(screen)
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
			ask, _ := parseTUIEventAsk(line)
			sent <- ask.body
			_, _ = conn.Write([]byte(`{"ok":true}` + "\n"))
		}()
		if !sendTUIEventBody(socket, sid, "key", "token", record) {
			t.Fatal("hook body not handed over")
		}
		onDisk := stripTUIEventBody(record)
		if raw, err := json.Marshal(onDisk); err != nil || bytes.Contains(raw, []byte("toolCall")) {
			t.Fatalf("parameters reached the event file: %s (%v)", raw, err)
		}
		bodies := &tuiEventBodies{}
		for len(sent) > 0 { // 命令框没有正文可交，钩子不连
			bodies.put(sid, "token", record.EventID, <-sent)
		}
		bodies.fill(sid, &onDisk)
		if !sup.reportTUIOutcome(sid, vendor, onDisk) {
			t.Fatal("permission hook not applied")
		}
		return r
	}
	stray := []string{"● Calling acmedemo, Claude Artifacts 2 times…", "  Tool use"}
	inCommand := func(first string) []string { return screen("bash", " echo probe one\n╌", first+"\n Tool use\n╌") }
	scrolled := screen("unnumbered")
	scrolled = scrolled[slices.IndexFunc(scrolled, func(l string) bool { return strings.HasPrefix(l, "╌") }):]
	for _, tc := range []struct {
		name, tool, input, detail string
		screen, stale             []string
		labels                    string
		pick                      int
		keys                      string
	}{
		{"unnumbered", del, delInput, delDetail, screen("unnumbered"), screen("unnumbered", "不存在的页面", "另一个页面"), "No|Yes", 1, "\x1b[B\r"},
		{"unnumbered, Tool use elsewhere", del, delInput, delDetail, screen("unnumbered", stray...), screen("unnumbered", append(stray, "不存在的页面", "另一个页面")...), "No|Yes", 1, "\x1b[B\r"},
		{"command containing the title", "Bash", `{"command":"echo probe one\nTool use"}`, "echo probe one\nTool use", inCommand(" echo probe one"), inCommand(" echo probe two"), "Yes|No", 0, "1\r"},
		{"long parameter", search, `{"query":"` + query + `"}`, `query: "` + query + `"`, screen("long-param"), screen("long-param", "twelve", "thirteen"), "Yes|Yes, and|No", 2, "3\r"},
		{"command", "Bash", `{"command":"echo probe one"}`, "echo probe one", screen("bash"), screen("bash", " echo probe one\n╌", " echo probe two\n╌"), "Yes|No", 0, "1\r"},
		{"several parameters", read, `{"actionId":"tk_000000000000000000000000","path":"任务单/EXAMPLE00.md","offset":0,"limit":10}`,
			"actionId: \"tk_000000000000000000000000\"\npath: \"任务单/EXAMPLE00.md\"\noffset: 0\nlimit: 10", screen("numbers"), screen("numbers", "limit: 10", "limit: 11"), "Yes|Yes, and|No", 0, "1\r"},
		{"older footer", "Bash", `{"command":"echo probe one"}`, "echo probe one", screen("bash", newFooter, " Esc to cancel · Tab to amend"), input, "Yes|No", 1, "2\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, tc.screen, tc.tool, tc.input)
			card := r.card()
			if card == nil || card.State != wire.ConvWaitOpen || card.Tool != strings.TrimPrefix(tc.tool, "Bash") || card.ActionID != sid+":toolu_1" || card.Detail != tc.detail {
				t.Fatalf("card: %+v", card)
			}
			var labels []string
			for _, o := range card.Options {
				label, _, _ := strings.Cut(o.Label, " don't")
				labels = append(labels, label)
			}
			if strings.Join(labels, "|") != tc.labels {
				t.Fatalf("options: %v", labels)
			}
			r.ps.emitMenu(detectClaudeMenuFull([]byte(convViewport(r.ps.emu))))
			var sent wire.TermMenu
			for len(r.frames) > 0 {
				f := <-r.frames
				_ = f.Decode(&sent)
			}
			if strings.HasPrefix(tc.name, "unnumbered") { // 智能体看得到在等什么，拿不到可点的项，按菜单编号硬点也不落键
				if err := r.ps.SelectMenu(sent.MenuID, 1); len(sent.Options) != 0 || sent.Prompt != tc.tool+"\n"+tc.detail || err == nil || r.keys.Len() != 0 {
					t.Fatalf("user-only menu: %+v keys=%q err=%v", sent, r.keys.String(), err)
				}
			} else if len(sent.Options) != len(labels) {
				t.Fatalf("term menu: %+v", sent)
			}
			r.draw(tc.stale)
			if err := r.ps.SelectMenu(card.MenuID, tc.pick); err == nil || r.keys.Len() != 0 {
				t.Fatalf("stale panel was driven: keys=%q err=%v", r.keys.String(), err)
			}
			r.draw(tc.screen)
			if err := r.ps.SelectMenu(card.MenuID, tc.pick); err != nil || r.keys.String() != tc.keys {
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
		name        string
		screen      []string
		tool, input string
		shows       string
	}{
		{"parallel call with other parameters", screen("unnumbered"), del, `{"slug":"other"}`, del},
		{"parallel tool with the same parameters", screen("unnumbered"), "mcp__claude-artifacts__unpin_artifact", delInput, ""},
		{"truncated parameter", screen("unnumbered", "不存在的页面\"", "不…"), del, delInput, del},
		{"quoted long parameter", screen("long-param", "twelve", `"twelve"`), search, `{"query":"` + query[:len(query)-6] + `\"twelve\""}`, search},
		{"title scrolled away", scrolled, del, delInput, ""},
		{"same words in another order", screen("unnumbered", "Claude Artifacts — Delete this artifact", "demo — Copy a b"), "mcp__demo__copy_b_a", delInput, ""},
		{"unknown panel", []string{rule, " Something new", " Continue?", "", " ❯ Sure", "   Never", "", newFooter}, del, delInput, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := open(t, tc.screen, tc.tool, tc.input)
			card := r.card()
			if card == nil || card.State != wire.ConvWaitOpen || card.WaitKind != wire.ConvWaitApproval || len(card.Options) != 0 || card.Detail != "" || card.Tool != tc.shows {
				t.Fatalf("card: %+v", card)
			}
			if m, ok := detectClaudeMenuFull([]byte(convViewport(r.ps.emu))); ok && !m.userOnly && tc.name != "quoted long parameter" {
				t.Fatalf("an agent could click this: %+v", m)
			}
			if err := r.ps.SelectMenu(card.MenuID, 0); err == nil || r.keys.Len() != 0 {
				t.Fatalf("unverified panel was driven: keys=%q err=%v", r.keys.String(), err)
			}
			r.paint(input) // 框没了：提示整张撤掉
			if left := r.card(); left != nil {
				t.Fatalf("notice stayed: %+v", left)
			}
			r.ps.acceptConvSignal(vendor, true, "", "vendor-hook", nil) // 单独一条通知不开这张卡
			r.paint(tc.screen)
			if again := r.card(); again != nil {
				t.Fatalf("a notification opened it: %+v", again)
			}
		})
	}
}
