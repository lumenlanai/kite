package relay

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestAutoTitleFollowsConversationUntilUserRenames(t *testing.T) {
	a := newTestApp()
	a.fleetCoalescer = nil
	const owner, machine, sid = "alice", "m-title", "s-codex-title"
	seedOwnedMachine(a, owner, machine, "")
	web := fakeWebConn(owner, false)
	a.hub.addWeb(web)
	start := func(id, agent, vendor string) {
		a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
			SessionID: id, MachineID: machine, Agent: agent, Vendor: vendor, Workspace: "/work/ws", TUI: true,
		}))
		waitUpgradeExecutorIdle(t, a, machine)
		drain(web)
	}
	report := func(from, id, title string, explicit bool) {
		a.handleDaemonFrame(from, mustFrame(t, wire.TypeSessionAITitle, wire.SessionAITitle{
			SessionID: id, Title: title, Explicit: explicit,
		}))
	}
	expect := func(label, id, title, source string) Session {
		t.Helper()
		s, ok := a.sessions.Get(id)
		if !ok || s.Title != title || s.TitleSource != source {
			t.Fatalf("%s：标题/来源=%q/%q，要 %q/%q", label, s.Title, s.TitleSource, title, source)
		}
		view := a.sessionToolViewOf(s, sessionPendingIndex{})
		if view.Title != title || view.TitleAuto != (source == "default" || source == "ai") {
			t.Fatalf("%s：工具视图 title=%q titleAuto=%v", label, view.Title, view.TitleAuto)
		}
		return s
	}
	start(sid, "codex", "codex")
	expect("started", sid, "codex · ws", "default")
	report(machine, sid, "A", false)
	expect("ai A → A", sid, "A", "ai")
	select {
	case m := <-web.send:
		var snap fleetSnapshot
		if m.json.Type != wire.TypeFleetSnapshot || m.json.Decode(&snap) != nil ||
			len(snap.Sessions) != 1 || snap.Sessions[0].Title != "A" {
			t.Fatalf("ai A 没有广播标题快照：%+v", m.json)
		}
	default:
		t.Fatal("ai A 没有广播")
	}
	report(machine, sid, "B", false)
	b := expect("ai B → B", sid, "B", "ai")
	drain(web)
	report(machine, sid, "B", false)
	if again := expect("同名 B", sid, "B", "ai"); again.UpdatedAt != b.UpdatedAt || len(web.send) != 0 {
		t.Fatal("同名 B 更新了时刻或广播了快照")
	}
	rename := func(actor, title string) (any, error) {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"sessionId": sid, "title": title})
		return a.sessionToolWrite(context.Background(), actor, sessiontools.Rename, raw)
	}
	out, err := rename(owner, "U")
	result, ok := out.(map[string]any)
	if err != nil || !ok || result["changed"] != true || result["title"] != "U" || result["sessionId"] != sid {
		t.Fatalf("改名工具：%+v, %v", out, err)
	}
	expect("改为 U", sid, "U", "user")
	drain(web)
	out, err = rename(owner, "U")
	result, ok = out.(map[string]any)
	if err != nil || !ok || result["changed"] != false || len(web.send) != 0 {
		t.Fatalf("同名工具改名：%+v, %v", out, err)
	}
	if _, err := rename(owner, strings.Repeat("字", 121)); err == nil || err.Error() != "invalid_arguments" {
		t.Fatalf("超长标题：%v", err)
	}
	if _, err := rename("someone-else", "X"); err == nil || err.Error() != "not_found" {
		t.Fatalf("他人改名：%v", err)
	}
	report(machine, sid, "C", false)
	expect("仍是 U", sid, "U", "user")
	report(machine, sid, "D", true)
	expect("CLI → D", sid, "D", "user")
	if changed, err := a.renameSession(owner, sid, ""); err != nil || !changed {
		t.Fatalf("网页清空标题：%v, %v", changed, err)
	}
	report(machine, sid, "Cleared", false)
	if s, _ := a.sessions.Get(sid); s.Title != "" || s.TitleSource != "user" {
		t.Fatalf("网页清空后的标题与来源：%q/%q", s.Title, s.TitleSource)
	}
	start("s-action-title", "codex", "codex")
	if changed, err := a.sessions.SetActionTitle("s-action-title", "行动名"); err != nil || !changed {
		t.Fatalf("初始化行动名：%v, %v", changed, err)
	}
	report(machine, "s-action-title", "E", false)
	expect("行动名保护", "s-action-title", "行动名", "action")
	start("s-claude-title", "claude", "claude-code")
	report("m-other", "s-claude-title", "F", false)
	expect("他机帧", "s-claude-title", "claude · ws", "default")
	report(machine, "s-claude-title", "Claude 名", false)
	expect("Claude 自动名", "s-claude-title", "Claude 名", "ai")
}
