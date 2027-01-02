//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

const permSID = "s-permission-hook"

type permRig struct {
	t                   *testing.T
	sup                 *ProcSupervisor
	ps                  *ptySession
	keys                *bytes.Buffer
	menus, results      chan wire.Frame
	socket, key, events string
}

type failingKeys struct {
	approvalKeys
	calls *int
}

func (k failingKeys) Write([]byte) (int, error) {
	*k.calls++
	return 0, os.ErrClosed
}

type failingConn struct{ net.Conn }

func (failingConn) Write([]byte) (int, error) { return 0, os.ErrClosed }

type permHook struct {
	out  bytes.Buffer
	done chan error
}

func newPermRig(t *testing.T) *permRig { return newPermRigOn(t, nil) }

// newPermRigOn 用给定的监督器搭台（nil = 自己建一个，帧收进 menus / results）。
func newPermRigOn(t *testing.T, sup *ProcSupervisor) *permRig {
	t.Helper()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
	r := &permRig{t: t, menus: make(chan wire.Frame, 256), results: make(chan wire.Frame, 16), events: filepath.Join(t.TempDir(), "events.jsonl")}
	if r.sup = sup; sup == nil {
		r.sup = NewProcSupervisor(t.Context(), &Config{}, func(f wire.Frame) {
			for typ, ch := range map[wire.Type]chan wire.Frame{wire.TypeTermMenu: r.menus, wire.TypeTermMenuResult: r.results} {
				if f.Type == typ {
					ch <- f
				}
			}
		}, nil, zap.NewNop())
	}
	ep, err := startMCPEndpoint(t.Context(), &RelayLink{sup: r.sup, ctx: t.Context(), log: zap.NewNop(), send: make(chan linkItem, 64)}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := ep.identities.issue(permSID, true)
	if err != nil {
		t.Fatal(err)
	}
	ep.identities.bindPID(permSID, os.Getpid())
	r.socket, r.key = ep.socketPath, key
	if err := os.WriteFile(r.events, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.open()
	return r
}

// open 给同一个对话换上一个新进程，记录里有一轮开着。
func (r *permRig) open() {
	r.keys = &bytes.Buffer{}
	ps := &ptySession{sessionID: permSID, sup: r.sup, emu: drainedEmu(r.t, 162, 45), be: approvalKeys{written: r.keys}}
	ps.configureConv("claude-code")
	ps.tty = ttySpecFor("claude-code")
	r.ps = ps
	r.sup.mu.Lock()
	r.sup.sessions[permSID], r.sup.sessMeta[permSID] = ps, sessionMeta{vendor: "claude-code"}
	r.sup.mu.Unlock()
	if err := r.sup.bindArbiterRun(permSID, "claude-code", fmt.Sprintf("run-%d", time.Now().UnixNano()), ""); err != nil {
		r.t.Fatal(err)
	}
	r.feed(`{"type":"user","uuid":"u1","timestamp":%q,"message":{"role":"user","content":"开始"}}`)
}

func (r *permRig) feed(record string) {
	line := []byte(fmt.Sprintf(record, time.Now().UTC().Format(time.RFC3339Nano)))
	r.ps.queueConvLine(nativeLine{Data: line, Start: 0, End: int64(len(line)) + 1})
	r.ps.flushConvLines(true)
}

func (r *permRig) paint(screen string) {
	r.ps.emuMu.Lock()
	_, _ = r.ps.emu.Write([]byte("\x1b[2J\x1b[H" + strings.ReplaceAll(screen, "\n", "\r\n")))
	r.ps.emuMu.Unlock()
	r.ps.syncConvWaiting()
}

// ask 起一个真的钩子进程。
func (r *permRig) ask(socket, tool string, input any, extra ...string) *permHook {
	r.t.Helper()
	raw, _ := json.Marshal(input)
	payload := fmt.Sprintf(`{"hook_event_name":"PermissionRequest","session_id":"native"%s,"tool_name":%q,"tool_input":%s}`, strings.Join(extra, ""), tool, raw)
	h := &permHook{done: make(chan error, 1)}
	cmd := exec.Command(os.Args[0], "tui-event", "--event-file", r.events, "--token", "token", "--vendor", "claude-code", "--signal", "permission")
	cmd.Env = append(os.Environ(), "KITE_REAL_CLI_TEST=1", waitEventsSocketEnv+"="+socket, waitEventsSessionEnv+"="+permSID, mcpSessionKeyEnv+"="+r.key)
	cmd.Stdin, cmd.Stdout = strings.NewReader(payload), &h.out
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	go func() { h.done <- cmd.Wait() }()
	r.t.Cleanup(func() { _ = cmd.Process.Kill() })
	return h
}

// output 等钩子退出（退出码必须是 0），返回它的标准输出。
func (r *permRig) output(h *permHook) string {
	r.t.Helper()
	select {
	case err := <-h.done:
		if err != nil {
			r.t.Fatalf("hook exit: %v", err)
		}
		h.done <- nil
		return h.out.String()
	case <-time.After(10 * time.Second):
		r.t.Fatal("hook still waiting")
		return ""
	}
}

func (r *permRig) until(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timeout: %s; card %+v", what, r.card())
		}
	}
}

func (r *permRig) card() *wire.ConvItem {
	items := r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: permSID}).Items
	slices.Reverse(items)
	return waitingOf(items) // 最新的那一张
}

// conn 是 daemon 手里这次等待的连接。
func (r *permRig) conn() net.Conn {
	r.ps.convMu.Lock()
	defer r.ps.convMu.Unlock()
	return r.ps.permWait.conn
}

// held 起钩子并等到卡开出来。
func (r *permRig) held(screen, tool string, input any) (*permHook, *wire.ConvItem) {
	r.t.Helper()
	before := r.card()
	h := r.ask(r.socket, tool, input)
	r.until("held", r.ps.permHeld.Load)
	r.t.Cleanup(r.ps.releasePermission)
	r.paint(screen)
	var card *wire.ConvItem
	r.until("card", func() bool {
		card = r.card()
		return card != nil && card.State == wire.ConvWaitOpen && strings.HasPrefix(card.MenuID, wire.ConvPermissionMenuPrefix) && (before == nil || card.MenuID != before.MenuID)
	})
	return h, card
}

func (r *permRig) records() (records []tuiCompletionRecord) {
	raw, _ := os.ReadFile(r.events)
	for scan := bufio.NewScanner(bytes.NewReader(raw)); scan.Scan(); {
		var record tuiCompletionRecord
		if json.Unmarshal(scan.Bytes(), &record) == nil {
			records = append(records, record)
		}
	}
	return records
}

// deliver 把钩子落盘的事件交给监督器。
func (r *permRig) deliver() {
	for _, record := range r.records() {
		r.sup.reportTUIOutcome(permSID, "claude-code", record)
	}
}

// pick 走网页点选的同一个入口，返回失败原因（成功为空）。
func (r *permRig) pick(menuID string, index int) string {
	r.sup.SelectTermMenu(wire.TermMenuSelect{SessionID: permSID, MenuID: menuID, OptionIndex: index, RequestID: "r"})
	var result wire.TermMenuResult
	frame := <-r.results
	_ = frame.Decode(&result)
	return result.Reason
}

// elapse 把「框没了 / 答过了」的起点往前拨过宽限，再重算。
func (r *permRig) elapse() {
	r.ps.convMu.Lock()
	if w := r.ps.permWait; w != nil && !w.goneAt.IsZero() {
		w.goneAt = w.goneAt.Add(-convWaitGrace)
	}
	r.ps.convMu.Unlock()
	r.ps.syncConvWaiting()
}

func (r *permRig) tuiBlocked() bool {
	r.sup.mu.Lock()
	defer r.sup.mu.Unlock()
	_, blocked := r.sup.tuiBlocked[permSID]
	return blocked
}

func permScreenFixture(t *testing.T, name string, swap ...string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/claude_tool_confirm/" + name + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer(swap...).Replace(strings.TrimRight(string(raw), "\n"))
}

var (
	permInputScreen = strings.Repeat("─", 162) + "\n❯ \n" + strings.Repeat("─", 162) + "\n  ? for shortcuts"
	permEcho        = map[string]any{"command": "echo probe one"}
)

const (
	permAllowed = `"behavior":"allow"`
	permDenied  = `"behavior":"deny"`
)

// T1：认不出屏幕也能答、内容完整；认得出时额外选项按键、钩子空返回。
func TestPermissionHookAnswersCard(t *testing.T) {
	var lines []string
	for i := 1; i <= 27; i++ {
		lines = append(lines, fmt.Sprintf("echo line %02d", i))
	}
	long := strings.Join(lines, "\n")
	r := newPermRig(t)
	h, card := r.held(permScreenFixture(t, "bash-truncated"), "Bash", map[string]any{"command": long})
	var menu wire.TermMenu
	frame := <-r.menus
	_ = frame.Decode(&menu)
	if card.Detail != long || len(card.Options) != 2 || menu.MenuID != card.MenuID || len(menu.Options) != 0 {
		t.Fatalf("truncated screen: card %+v menu %+v", card, menu)
	}
	if reason := r.pick(card.MenuID, 0); reason != "" || !strings.Contains(r.output(h), permAllowed) || r.keys.Len() != 0 {
		t.Fatalf("allow: %q out=%q keys=%q", reason, h.out.String(), r.keys.String())
	}

	full := map[string]any{"command": "env | grep -i -E '^KITE[A-Z_]*(SESSION|ACTION)[A-Z_]*ID=' "}
	screen := permScreenFixture(t, "bash-four-options")
	r.open()
	h, card = r.held(screen, "Bash", full)
	if len(card.Options) != 4 || card.Options[0].Decision != wire.DecisionAllowOnce || card.Options[3].Decision != wire.DecisionDenyOnce {
		t.Fatalf("recognized options: %+v", card.Options)
	}
	if reason := r.pick(card.MenuID, 1); reason != "" || r.output(h) != "" || r.keys.String() != "2\r" {
		t.Fatalf("extra option: %q out=%q keys=%q", reason, h.out.String(), r.keys.String())
	}

	r.open()
	h, card = r.held(screen, "Bash", full)
	r.ps.emuMu.Lock()
	r.ps.modes = newTermModeTracker()
	r.ps.emuMu.Unlock()
	filter := newSecretOutputFilter("fixture", 0)
	r.ps.feedEmu(filter.Filter([]byte("\x1b[?2026h\x1b[2J"), "fixture"), 1) // 半帧：不收卡
	r.elapse()
	if now := r.card(); now.State != wire.ConvWaitOpen {
		t.Fatalf("a half frame closed the card: %+v", now)
	}
	r.ps.feedEmu(filter.Filter([]byte("\x1b[?2026l"), "fixture"), 2)
	r.paint(permScreenFixture(t, "bash"))
	if reason := r.pick(card.MenuID, 1); reason != wire.MenuReasonChanged || r.keys.Len() != 0 {
		t.Fatalf("extra option on another panel: %q keys=%q", reason, r.keys.String())
	}
	if reason := r.pick(card.MenuID, 3); reason != "" || !strings.Contains(r.output(h), permDenied) {
		t.Fatalf("deny: %q out=%q", reason, h.out.String())
	}

	r.open()
	h, card = r.held(strings.Repeat("─", 162)+"\n Edit file\n\n Esc to cancel", "Edit", map[string]any{"file_path": "/ws/a.txt", "old_string": "a", "new_string": "b"})
	if card.Tool != "Edit" || card.Detail != "/ws/a.txt\n- a\n+ b" {
		t.Fatalf("edit card: %+v", card)
	}
	if reason := r.pick(card.MenuID, 0); reason != "" || !strings.Contains(r.output(h), permAllowed) {
		t.Fatalf("edit: %q out=%q", reason, h.out.String())
	}
}

// 审批框的风险标记：被终端收起一截的框认得出；警示区不认措辞；命令对不上就按认不出；
// 服务端没声明认得标记时，收起的框仍不带可点项。
func TestPermissionBoxRiskMarks(t *testing.T) {
	command := "set -eu\n"
	for i := 1; i <= 17; i++ {
		command += fmt.Sprintf("echo step %02d\n", i)
	}
	command += "rm -rf /srv/demo/build-artifacts"
	warning := " │ Dangerous rm operation on working directory or its ancestor:\n │ /srv/demo/build-artifacts\n" +
		" ⚠ Claude Code will automatically block this request in 1:49, to avoid holding\n up an unattended session"
	r := newPermRig(t)
	open := func(screen, run string) (wire.ConvItem, wire.TermMenu) {
		t.Helper()
		r.open()
		_, card := r.held(screen, "Bash", map[string]any{"command": run})
		var menu wire.TermMenu
		r.until("menu frame", func() bool {
			for len(r.menus) > 0 {
				frame := <-r.menus
				_ = frame.Decode(&menu)
			}
			return menu.MenuID == card.MenuID
		})
		return *card, menu
	}
	marked := func(name string, menu wire.TermMenu, risk string, ownerOnly bool, options int) {
		t.Helper()
		a := menu.Approval
		if a == nil || a.Risk != risk || a.OwnerOnly != ownerOnly || a.DenyIndex == nil || *a.DenyIndex != 1 || len(menu.Options) != options {
			t.Fatalf("%s: approval %+v options %+v", name, a, menu.Options)
		}
	}

	// 服务端没声明：标记照带，可点项照旧是空的。
	_, menu := open(permScreenFixture(t, "bash-collapsed-dangerous"), command)
	marked("old server", menu, "high", true, 0)

	r.sup.menuApprovalAck.Store(true)
	before := time.Now()
	card, menu := open(permScreenFixture(t, "bash-collapsed-dangerous"), command)
	marked("collapsed dangerous", menu, "high", true, 2)
	note := "Dangerous rm operation on working directory or its ancestor:\n/srv/demo/build-artifacts\n" +
		"⚠ Claude Code will automatically block this request in 1:49, to avoid holding\nup an unattended session"
	if card.Risk != "high" || card.RiskNote != note || card.AutoDenyAt < before.Add(109*time.Second).UnixMilli() || card.AutoDenyAt > time.Now().Add(109*time.Second).UnixMilli() {
		t.Fatalf("collapsed dangerous card: risk=%q note=%q autoDenyAt=%d", card.Risk, card.RiskNote, card.AutoDenyAt)
	}

	// 另一种警示措辞、没有倒计时。
	card, menu = open(permScreenFixture(t, "bash-collapsed-dangerous", warning, " ⚠ This command removes files outside the project"), command)
	marked("other wording", menu, "high", true, 2)
	if card.RiskNote != "⚠ This command removes files outside the project" || card.AutoDenyAt != 0 {
		t.Fatalf("other wording card: note=%q autoDenyAt=%d", card.RiskNote, card.AutoDenyAt)
	}

	// 收起的普通框：风险 normal，但只给本人。
	ordinary := permScreenFixture(t, "bash-collapsed-dangerous", warning, " Rule Bash(echo:*) from shared project settings says to ask.\n /permissions to update rules")
	card, menu = open(ordinary, command)
	marked("collapsed ordinary", menu, "normal", true, 2)
	if card.Risk != "normal" || card.RiskNote != "" {
		t.Fatalf("collapsed ordinary card: risk=%q note=%q", card.Risk, card.RiskNote)
	}

	// 屏上最后一行命令和钩子给的差一个字：按认不出处理。
	card, menu = open(ordinary, strings.TrimSuffix(command, "s")+"z")
	marked("mismatched command", menu, "unknown", true, 0)
	if card.Risk != "unknown" {
		t.Fatalf("mismatched command card: %q", card.Risk)
	}

	// 危险提示夹在折行的规则说明里，照样是高风险。
	_, menu = open(permScreenFixture(t, "bash-collapsed-dangerous", warning, " Rule Bash(echo:*) from shared project settings\n Dangerous rm operation below\n says to ask."), command)
	marked("warning inside a rule note", menu, "high", true, 2)

	// 「先问」规则盖过自动档的说明：整段认得出才是普通，多出任何别的文字都是高风险。
	const autoNote = " Rule Bash from user settings overrides auto mode. /permissions to let auto mode decide"
	for _, sample := range []struct{ name, area, risk string }{
		{"auto mode rule", autoNote, "normal"},
		{"auto mode rule folded", " Rule Bash(git push:*) from shared project settings overrides auto\n mode. /permissions to let auto mode decide", "normal"},
		{"auto mode rule with a warning", autoNote + "\n ⚠ This command removes files outside the project", "high"},
		{"text before the note", " This command removes files\n" + autoNote, "high"},
		{"text after the note", autoNote + " and removes files", "high"},
		{"text inside the rule name", " Rule Bash removes files from user settings overrides auto mode. /permissions to let auto mode decide", "high"},
		{"condition across rows", " Rule Bash(git push:*\n --force) from user settings overrides auto mode. /permissions to let auto mode decide", "high"},
		{"warning inside the condition", " Rule Bash(git push:*\n ⚠ This command removes files\n ) from user settings overrides auto mode. /permissions to let auto mode decide", "high"},
		{"warning inside an ask rule", " Rule Bash(echo:*) from shared project settings\n ⚠ This command removes files\n says to ask.", "high"},
		{"extra text ahead of another rule", autoNote + " and removes files\n Rule Bash(echo:*) from shared project settings says to ask.", "high"},
	} {
		_, menu = open(permScreenFixture(t, "bash-collapsed-dangerous", warning, sample.area), command)
		marked(sample.name, menu, sample.risk, true, 2)
	}

	// 倒计时只认警示区：命令正文里的同样文字不算；之后警示区真的出现倒计时才补到卡上。
	plain := " Rule Bash(echo:*) from shared project settings says to ask.\n /permissions to update rules"
	quoting := permScreenFixture(t, "bash-collapsed-dangerous", warning, plain, "echo step 08", "echo will automatically block this request in 9:00\n │ echo step 08")
	card, _ = open(quoting, strings.Replace(command, "echo step 08", "echo will automatically block this request in 9:00\necho step 08", 1))
	r.paint(quoting)
	if now := r.card(); now.AutoDenyAt != 0 {
		t.Fatalf("countdown read from the command body: %d", now.AutoDenyAt)
	}
	counting := strings.Replace(quoting, plain, plain+"\n ⚠ Claude Code will automatically block this request in 0:40, to avoid holding", 1)
	before = time.Now()
	r.paint(counting)
	if now := r.card(); now.State != wire.ConvWaitOpen || now.AutoDenyAt < before.Add(40*time.Second).UnixMilli() || now.AutoDenyAt > time.Now().Add(40*time.Second).UnixMilli() {
		t.Fatalf("late countdown: %+v", now)
	}
	// 卡已经收起后到的倒计时不能把它开回来。
	r.ps.convMu.Lock()
	r.ps.convProj.ResolveWaiting(card.MenuID, wire.ConvWaitAnswered, "")
	r.ps.permWait.autoDenyAt = 0
	r.ps.noteCountdownLocked(r.ps.permWait, []byte(counting))
	r.ps.convMu.Unlock()
	if now := r.card(); now.State != wire.ConvWaitAnswered {
		t.Fatalf("countdown reopened an answered card: %+v", now)
	}

	// 「Approve」开头的项只有单独的和 once 是只同意这一次。
	labels := []string{"Approve", "Approve once", "Approve for this session", "Approve and remember this command"}
	asked := detectedMenu{approval: &menuApproval{}}
	for i, label := range labels {
		asked.options = append(asked.options, menuOpt{index: i, label: label})
	}
	if got, _ := offeredMenuOptions(asked); len(got) != 4 || got[0].Widens || got[1].Widens || !got[2].Widens || !got[3].Widens {
		t.Fatalf("approve options: %+v", got)
	}

	// 完整可见的普通框智能体可答；「以后不再询问」这类项单独标出。
	card, menu = open(permScreenFixture(t, "bash-four-options"), "env | grep -i -E '^KITE[A-Z_]*(SESSION|ACTION)[A-Z_]*ID=' ")
	if a := menu.Approval; a == nil || a.Risk != "normal" || a.OwnerOnly || card.Risk != "normal" || len(menu.Options) != 3 || // 切自动档那一项本来就不带
		menu.Options[0].Widens || !menu.Options[1].Widens || menu.Options[2].Widens {
		t.Fatalf("four options: approval %+v options %+v", a, menu.Options)
	}
}

// 服务端重启后手上没有菜单帧：电脑端重连、认过能力后补发停在菜单上的当前帧，带不带可点项按这一刻算。
func TestPermissionMenuResentAfterReconnect(t *testing.T) {
	frames := make(chan wire.TermMenu, 256)
	var r *permRig // 连上之前就建好
	var connections atomic.Int32
	drop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
		var caps []string
		if connections.Add(1) > 1 { // 第一次连上的是还不认得审批标记的服务端
			caps = []string{"menu.approval.v1"}
		}
		ack, _ := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{OK: true, Caps: caps})
		if ws.WriteJSON(ack) != nil {
			return
		}
		go func() { <-drop; _ = ws.Close() }()
		for {
			var frame wire.Frame
			if ws.ReadJSON(&frame) != nil {
				return
			}
			var menu wire.TermMenu
			if frame.Type == wire.TypeTermMenuResult {
				r.results <- frame
			} else if frame.Type == wire.TypeTermMenu && frame.Decode(&menu) == nil {
				frames <- menu
			}
		}
	}))
	defer server.Close()
	link := NewRelayLinkWithProbe(t.Context(), &Config{MachineID: "m-resend", RelayURL: "ws" + strings.TrimPrefix(server.URL, "http"),
		Workspace: t.TempDir(), Heartbeat: time.Second, MenuDetect: true}, zap.NewNop(),
		func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
	r = newPermRigOn(t, link.sup)
	var done chan error
	connect := func() {
		done = make(chan error, 1)
		go func(done chan error) { done <- link.ConnectOnce(t.Context()) }(done)
	}
	disconnect := func() {
		t.Helper()
		drop <- struct{}{}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("daemon did not notice the disconnect")
		}
		if link.sup.menuApprovalAck.Load() {
			t.Fatal("server capability survived the disconnect")
		}
	}
	await := func(what string, match func(wire.TermMenu) bool) wire.TermMenu {
		t.Helper()
		for timeout := time.After(5 * time.Second); ; {
			select {
			case menu := <-frames:
				if match(menu) {
					return menu
				}
			case <-timeout:
				t.Fatalf("no menu frame: %s", what)
			}
		}
	}

	command := "set -eu\n"
	for i := 1; i <= 17; i++ {
		command += fmt.Sprintf("echo step %02d\n", i)
	}
	command += "rm -rf /srv/demo/build-artifacts"
	connect()
	_, card := r.held(permScreenFixture(t, "bash-collapsed-dangerous"), "Bash", map[string]any{"command": command})
	of := func(options int) func(wire.TermMenu) bool {
		return func(m wire.TermMenu) bool { return m.MenuID == card.MenuID && len(m.Options) == options }
	}
	await("first card", of(0))
	disconnect()
	connect()
	if menu := await("resent hook card", of(2)); menu.Approval == nil || menu.Approval.Risk != "high" || !menu.Approval.OwnerOnly {
		t.Fatalf("resent approval: %+v", menu.Approval)
	}

	// 答过的不补。
	if reason := r.pick(card.MenuID, 1); reason != "" {
		t.Fatalf("deny: %q", reason)
	}
	disconnect()
	for len(frames) > 0 {
		<-frames
	}
	connect()
	for quiet := time.After(time.Second); ; {
		select {
		case menu := <-frames:
			if menu.MenuID == card.MenuID && len(menu.Options) > 0 {
				t.Fatalf("answered card resent: %+v", menu)
			}
			continue
		case <-quiet:
		}
		break
	}

	// 读屏认出的菜单同样补发。
	r.ps.releasePermission()
	r.paint(permScreenFixture(t, "bash"))
	r.ps.maybeDetectMenu()
	read := await("screen menu", func(m wire.TermMenu) bool { return !strings.HasPrefix(m.MenuID, "conv:") && len(m.Options) == 2 })
	disconnect()
	for len(frames) > 0 {
		<-frames
	}
	connect()
	await("resent screen menu", func(m wire.TermMenu) bool { return m.MenuID == read.MenuID && len(m.Options) == 2 })
	disconnect()
}

// T2：绝不自动允许；没接住就回原来的路径。
func TestPermissionHookFallsBack(t *testing.T) {
	refusing := fmt.Sprintf("/tmp/kite-pw-%d", time.Now().UnixNano()) // macOS 限制 socket 路径长度
	listener, err := net.Listen("unix", refusing)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = bufio.NewReader(conn).ReadBytes('\n')
			_, _ = conn.Write([]byte(`{"ok":false}` + "\n"))
			_ = conn.Close()
		}
	}()
	screen := permScreenFixture(t, "bash")
	drop := func(r *permRig) { _ = r.conn().Close() }
	for _, tc := range []struct {
		name, tool string
		input      any
		extra      string
		setup      func(*permRig)
		end        func(*permRig) // 非空表示接住了，由它结束这次等待
	}{
		{name: "disconnected", tool: "Bash", input: permEcho, end: drop},
		{name: "daemon lets go", tool: "Bash", input: permEcho, end: func(r *permRig) {
			r.ps.convMu.Lock()
			defer r.ps.convMu.Unlock()
			r.ps.handOverPermissionLocked()
		}},
		{name: "bad reply", tool: "Bash", input: permEcho, end: func(r *permRig) {
			conn := r.conn()
			_, _ = conn.Write([]byte(`{"decision":"maybe"}` + "\n"))
			_ = conn.Close()
		}},
		{name: "half a reply", tool: "Bash", input: permEcho, end: func(r *permRig) {
			conn := r.conn()
			_, _ = conn.Write([]byte(`{"decision":"allow"}`))
			_ = conn.Close()
		}},
		{name: "not held", tool: "Bash", input: permEcho},
		{name: "subagent", tool: "Bash", input: permEcho, extra: `,"agent_id":"a1"`},
		{name: "over the cap", tool: "Bash", input: permEcho, setup: func(r *permRig) { r.sup.permWaits.Store(permissionWaitCap) }},
		{name: "too long", tool: "Bash", input: map[string]any{"command": strings.Repeat("字", 11_000)}},
		{name: "mcp not an object", tool: "mcp__demo__run", input: []int{1}},
		{name: "edit misses a field", tool: "Edit", input: map[string]any{"file_path": "/a", "old_string": "a"}},
		{name: "unknown field", tool: "Bash", input: map[string]any{"command": "ls", "dangerouslyDisableSandbox": true}},
		{name: "question", tool: "AskUserQuestion", input: map[string]any{"questions": []any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPermRig(t)
			if tc.setup != nil {
				tc.setup(r)
			}
			socket := r.socket
			if tc.name == "not held" {
				socket = refusing
			}
			h := r.ask(socket, tc.tool, tc.input, tc.extra)
			if tc.end != nil {
				r.until("held", r.ps.permHeld.Load)
				r.until("event", func() bool { return len(r.records()) == 1 })
				tc.end(r)
			}
			if out := r.output(h); out != "" || len(r.records()) != 1 || r.records()[0].Outcome != "blocked" {
				t.Fatalf("out=%q records=%+v", out, r.records())
			}
			r.paint(screen)
			if r.ps.permHeld.Load() {
				t.Fatal("still held")
			}
			r.deliver()
			signal := r.ps.convSignal.Load()
			if signal == nil || (signal.Kind == "question") != (tc.tool == "AskUserQuestion") {
				t.Fatalf("old path got no signal: %+v", signal)
			}
			if tc.tool == "Bash" && tc.name != "too long" && tc.name != "unknown field" {
				r.until("old card with buttons", func() bool { c := r.card(); return c != nil && len(c.Options) == 2 })
			}
		})
	}
	t.Run("limit sized chinese command", func(t *testing.T) {
		r := newPermRig(t)
		command := strings.Repeat("字", 10_922) + "ab" // 正好 32768 字节
		if _, card := r.held(screen, "Bash", map[string]any{"command": command}); card.Detail != command {
			t.Fatalf("detail cut: %d bytes", len(card.Detail))
		}
	})
}

// T3：只答当次、只答一次、结果如实。
func TestPermissionHookSettles(t *testing.T) {
	screen := permScreenFixture(t, "bash")
	answered := func(r *permRig, state, answer string) {
		r.t.Helper()
		if c := r.card(); c == nil || c.State != state || c.Answer != answer {
			r.t.Fatalf("card: %+v, want %s %q", c, state, answer)
		}
	}
	const use = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":%q,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo probe one"}}],"stop_reason":"tool_use"}}`
	for name, run := range map[string]func(*testing.T, *permRig){
		"new process refuses the old id": func(t *testing.T, r *permRig) {
			first, old := r.held(screen, "Bash", permEcho)
			r.ps.releasePermission()
			r.output(first)
			r.open()
			if reason := r.pick(old.MenuID, 0); reason != wire.MenuReasonChanged {
				t.Fatalf("old id while idle: %q", reason)
			}
			h, card := r.held(screen, "Bash", permEcho)
			if reason := r.pick(old.MenuID, 0); card.MenuID == old.MenuID || reason != wire.MenuReasonChanged || r.keys.Len() != 0 {
				t.Fatalf("old id: %q, new %s", reason, card.MenuID)
			}
			r.ps.releasePermission()
			if out := r.output(h); out != "" {
				t.Fatalf("new hook answered: %q", out)
			}
		},
		"two clicks write once": func(t *testing.T, r *permRig) {
			h, card := r.held(screen, "Bash", permEcho)
			reasons := make(chan string, 2)
			for range 2 {
				go func() { reasons <- r.pick(card.MenuID, 0) }()
			}
			got := []string{<-reasons, <-reasons}
			slices.Sort(got)
			if !slices.Equal(got, []string{"", wire.MenuReasonAnswerTaken}) || strings.Count(r.output(h), permAllowed) != 1 {
				t.Fatalf("reasons %v out %q", got, h.out.String())
			}
		},
		"failed key write is not repeated": func(t *testing.T, r *permRig) {
			calls := 0
			r.ps.be = failingKeys{approvalKeys: approvalKeys{written: r.keys}, calls: &calls}
			_, card := r.held(permScreenFixture(t, "bash-four-options"), "Bash", map[string]any{"command": "env | grep -i -E '^KITE[A-Z_]*(SESSION|ACTION)[A-Z_]*ID=' "})
			first, second := r.pick(card.MenuID, 1), r.pick(card.MenuID, 1)
			if first != wire.MenuReasonWriteFailed || second != wire.MenuReasonAnswerTaken || calls != 1 {
				t.Fatalf("reasons %q %q writes %d", first, second, calls)
			}
			r.elapse() // 框还在：交给读屏那条路，不能卡死
			r.until("handed over", func() bool { return !r.ps.permHeld.Load() })
		},
		"reply that never reaches the hook": func(t *testing.T, r *permRig) {
			h, card := r.held(screen, "Bash", permEcho)
			r.ps.convMu.Lock()
			r.ps.permWait.conn = failingConn{r.ps.permWait.conn}
			r.ps.convMu.Unlock()
			if reason := r.pick(card.MenuID, 0); reason != wire.MenuReasonNotWritten || r.output(h) != "" || r.ps.permHeld.Load() {
				t.Fatalf("reason %q out %q", reason, h.out.String())
			}
		},
		"box gone": func(t *testing.T, r *permRig) {
			_, card := r.held(screen, "Bash", permEcho)
			r.paint(permInputScreen)
			if reason := r.pick(card.MenuID, 0); reason != wire.MenuReasonAnswerTaken {
				t.Fatalf("late click: %q", reason)
			}
		},
		"long command then late denial": func(t *testing.T, r *permRig) {
			for i, result := range []string{"The user doesn't want to proceed with this tool use.", "Permission for this command was denied by a built-in Claude Code safety check, not by the user."} {
				if i > 0 {
					r.open()
				}
				r.feed(use)
				h, card := r.held(screen, "Bash", permEcho)
				if reason := r.pick(card.MenuID, 0); reason != "" {
					t.Fatal(reason)
				}
				r.output(h)
				r.paint(permInputScreen)
				r.elapse()
				answered(r, wire.ConvWaitAnswered, "")
				if slices.Contains(inputBlockers(r.ps), "wait") {
					t.Fatal("deliveries still held by the card")
				}
				r.feed(`{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"` + result + `"}]}}`)
				answered(r, wire.ConvWaitAnswered, []string{wire.ConvAnswerDenied, wire.ConvAnswerAutoDenied}[i])
			}
		},
		"answer not taken": func(t *testing.T, r *permRig) {
			h, card := r.held(screen, "Bash", permEcho)
			r.until("event", func() bool { return len(r.records()) == 1 })
			r.deliver()
			if reason := r.pick(card.MenuID, 0); reason != "" {
				t.Fatal(reason)
			}
			r.output(h)
			r.elapse()
			r.until("old card", func() bool {
				c := r.card()
				return c != nil && c.State == wire.ConvWaitOpen && !strings.HasPrefix(c.MenuID, wire.ConvPermissionMenuPrefix)
			})
			if c := r.card(); len(c.Options) != 2 {
				t.Fatalf("old card: %+v", c)
			}
		},
		"unrecognized screen": func(t *testing.T, r *permRig) {
			h, card := r.held(screen, "Bash", permEcho)
			if reason := r.pick(card.MenuID, 0); reason != "" {
				t.Fatal(reason)
			}
			r.output(h)
			r.paint(" 设置面板")
			r.elapse()
			answered(r, wire.ConvWaitOpen, "")
		},
		"blocked event after the answer": func(t *testing.T, r *permRig) {
			h, card := r.held(screen, "Bash", permEcho)
			if reason := r.pick(card.MenuID, 0); reason != "" {
				t.Fatal(reason)
			}
			r.output(h)
			r.deliver()
			if r.tuiBlocked() {
				t.Fatal("a late blocked event relit the wait")
			}
		},
		"forged request": func(t *testing.T, r *permRig) {
			real, _ := r.held(screen, "Bash", permEcho)
			forged := r.ask(r.socket, "Bash", map[string]any{"command": "true"})
			if out := r.output(real); out != "" {
				t.Fatalf("real hook answered: %q", out)
			}
			r.ps.releasePermission()
			r.output(forged)
		},
		"handover survives a phase change": func(t *testing.T, r *permRig) {
			h, _ := r.held(screen, "Bash", permEcho)
			err := r.sup.withTUIInputEpoch(permSID, r.ps, func() error {
				r.ps.convMu.Lock()
				r.ps.handOverPermissionLocked()
				r.ps.convMu.Unlock()
				time.Sleep(200 * time.Millisecond) // 移交的那一次已经取了快照、等在 latch 上
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			r.output(h)
			r.until("handed over", r.tuiBlocked)
		},
		"shutdown never waits for convMu": func(t *testing.T, r *permRig) {
			for i, stop := range []func(*ptySession) error{(*ptySession).Close, (*ptySession).ForceKill} {
				if i > 0 {
					r.open()
				}
				h, _ := r.held(screen, "Bash", permEcho)
				ps, done := r.ps, make(chan error, 1)
				ps.convMu.Lock() // 投影回调持着它往回拿 p.mu 时，关停正持着 p.mu
				go func() { done <- stop(ps) }()
				select {
				case <-done:
					ps.convMu.Unlock()
				case <-time.After(time.Second):
					ps.convMu.Unlock()
					t.Fatal("shutdown waited for convMu")
				}
				if out := r.output(h); out != "" {
					t.Fatalf("shutdown answered: %q", out)
				}
				r.until("released", func() bool { return !ps.permHeld.Load() })
			}
		},
		"another box within the grace": func(t *testing.T, r *permRig) {
			h, first := r.held(screen, "Bash", permEcho)
			r.until("event", func() bool { return len(r.records()) == 1 })
			r.deliver()
			r.paint(permInputScreen) // 终端里答完了第一框
			other := r.ask(r.socket, "Bash", map[string]any{"command": "env | grep -i -E '^KITE[A-Z_]*(SESSION|ACTION)[A-Z_]*ID=' "}, `,"agent_id":"a1"`)
			r.output(other)
			r.deliver()
			r.paint(permScreenFixture(t, "bash-four-options"))
			r.elapse() // 此后画面不再变化
			r.until("next card", func() bool {
				c := r.card()
				return c != nil && c.State == wire.ConvWaitOpen && !strings.HasPrefix(c.MenuID, wire.ConvPermissionMenuPrefix)
			})
			for _, item := range r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: permSID}).Items {
				if item.ID == first.ID && item.State != wire.ConvWaitAnswered {
					t.Fatalf("first card left open: %+v", item)
				}
			}
			r.output(h)
		},
		"its own box comes back unrecognized": func(t *testing.T, r *permRig) {
			_, card := r.held(screen, "Bash", map[string]any{"command": "echo not the command on screen"})
			r.paint(permInputScreen)
			r.paint(screen)
			r.elapse()
			if now := r.card(); now.MenuID != card.MenuID || now.State != wire.ConvWaitOpen {
				t.Fatalf("own card closed: %+v", now)
			}
		},
	} {
		t.Run(name, func(t *testing.T) { run(t, newPermRig(t)) })
	}
}
