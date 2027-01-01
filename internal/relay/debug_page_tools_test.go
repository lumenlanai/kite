package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

func debugAgentCall(t *testing.T, app *App, c agentCredential, name string, args any) (any, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	return app.agentToolCall(t.Context(), c, name, raw)
}

func debugAgentCallOK(t *testing.T, app *App, c agentCredential, name string, args any) map[string]any {
	t.Helper()
	out, err := debugAgentCall(t, app, c, name, args)
	if err != nil {
		t.Fatalf("%s failed: %v", name, err)
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("%s returned %T, want map", name, out)
	}
	return m
}

func debugAgentCallCode(t *testing.T, app *App, c agentCredential, name string, args any, want string) error {
	t.Helper()
	_, err := debugAgentCall(t, app, c, name, args)
	if err == nil || err.Error() != want {
		t.Fatalf("%s error = %v, want %s", name, err, want)
	}
	return err
}

func serveDebugPortsForTest(t *testing.T, app *App, dc *wsConn, machine string, ports []wire.DebugPort) {
	t.Helper()
	go func() {
		for {
			select {
			case <-t.Context().Done():
				return
			case msg := <-dc.send:
				if msg.kind != outJSON || msg.json.Type != wire.TypeDebugPortsRequest {
					continue
				}
				var req wire.DebugPortsRequest
				if msg.json.Decode(&req) != nil || req.ReqID == "" {
					continue
				}
				f, err := wire.NewFrame(wire.TypeDebugPortsResponse, wire.DebugPortsResponse{
					ReqID: req.ReqID, Status: wire.DebugPortsStatusOK, Ports: ports,
				})
				if err == nil {
					app.handleDebugPortsResponse(machine, f)
				}
			}
		}
	}()
}

func debugPendingOf(t *testing.T, app *App, owner, target, command string) []PendingEvent {
	t.Helper()
	var out []PendingEvent
	for _, ev := range app.crossAuthz.ListPending(owner) {
		if ev.Action == wire.RemoteActionDebugPage && ev.TargetMachine == target && ev.Command == command {
			out = append(out, ev)
		}
	}
	return out
}

func debugMapList(t *testing.T, v any, key string) []map[string]any {
	t.Helper()
	list, ok := v.([]map[string]any)
	if !ok {
		t.Fatalf("%s is %T, want []map[string]any", key, v)
	}
	return list
}

// TestDebugPageToolsCoverTheConsole 覆盖 D1：智能体经 agentToolCall 顺序做人类能做的全部操作，
// 结果与网页一致；跨电脑授权、允许一次复用、凭据机器范围、无会话身份、演示账号与已结束翻页。
func TestDebugPageToolsCoverTheConsole(t *testing.T) {
	app := newTestApp()
	app.cfg.TunnelDomain = "debug.test"
	app.tunnelEdge.domain = "debug.test"
	app.cfg.TunnelTTL = time.Hour
	const owner = "user-debug-tools"

	daemonA := seedOwnedMachine(app, owner, "m-a", "s-a")
	daemonA.debugTunnelCap, daemonA.debugPortsCap = true, true
	daemonB := seedOwnedMachine(app, owner, "m-b", "")
	daemonB.debugTunnelCap, daemonB.debugPortsCap = true, true
	daemonOther := seedOwnedMachine(app, "user-other", "m-other", "")
	daemonOther.debugTunnelCap, daemonOther.debugPortsCap = true, true
	serveDebugPortsForTest(t, app, daemonA, "m-a", []wire.DebugPort{{Port: 5173, PID: 4321, Command: "vite"}})
	serveDebugPortsForTest(t, app, daemonB, "m-b", []wire.DebugPort{{Port: 5174, PID: 4322, Command: "node"}, {Port: 5175, PID: 4323, Command: "python"}})
	serveDebugPortsForTest(t, app, daemonOther, "m-other", []wire.DebugPort{{Port: 5174, PID: 4324, Command: "node"}})

	cSession := localSessionAgent(owner, "s-a")
	cRemote := agentCredential{ID: "ac_remote_debug", Owner: owner, Name: "Remote debug", Scopes: agentScopes}
	cScoped := agentCredential{ID: "ac_scoped_debug", Owner: owner, Name: "Scoped debug", Scopes: agentScopes, Machines: []string{"m-a"}}

	// ── 1. 本电脑：列端口 → 打开 → 进入 → 检查 → 续期 → 再开复用 → 关闭 ──
	listed := debugAgentCallOK(t, app, cSession, wbListListeningPorts, map[string]any{"machineId": "m-a"})
	if listed["status"] != "ok" {
		t.Fatalf("list ports status = %#v", listed["status"])
	}
	ports := debugMapList(t, listed["ports"], "ports")
	if len(ports) != 1 || ports[0]["port"] != 5173 || ports[0]["command"] != "vite" || ports[0]["openable"] != true {
		t.Fatalf("list ports = %#v", ports)
	}
	if raw, _ := json.Marshal(listed); strings.Contains(string(raw), "pid") || strings.Contains(string(raw), "4321") {
		t.Fatalf("list ports leaked pid: %s", raw)
	}

	opened := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5173, "path": "/login", "title": "Login page"})
	pageID, _ := opened["pageId"].(string)
	if pageID == "" || opened["port"] != 5173 || opened["path"] != "/login" || opened["reused"] != false {
		t.Fatalf("open page = %#v", opened)
	}
	if _, hasKey := opened["enterUrl"]; hasKey {
		t.Fatalf("open page returned enterUrl: %#v", opened)
	}
	openedExpires, _ := opened["expiresAt"].(time.Time)
	if openedExpires.IsZero() {
		t.Fatalf("open page expiresAt = %#v", opened["expiresAt"])
	}

	entered := debugAgentCallOK(t, app, cSession, wbEnterDebugPage, map[string]any{"pageId": pageID, "path": "/login"})
	enterURL, _ := entered["enterUrl"].(string)
	if !strings.Contains(enterURL, "/__kite/enter?t=") || entered["validForSec"] != 60 {
		t.Fatalf("enter = %#v", entered)
	}
	parsed, err := url.Parse(enterURL)
	if err != nil {
		t.Fatalf("parse enterUrl: %v", err)
	}
	ticket := parsed.Query().Get("t")
	if ticket == "" {
		t.Fatalf("enterUrl has no ticket: %s", enterURL)
	}
	if _, ok := app.tunnelStore.RedeemTicket(ticket); !ok {
		t.Fatal("first ticket redemption failed")
	}
	if _, ok := app.tunnelStore.RedeemTicket(ticket); ok {
		t.Fatal("ticket worked twice")
	}

	checked := debugAgentCallOK(t, app, cSession, wbCheckDebugPage, map[string]any{"pageId": pageID})
	if checked["status"] != "ok" {
		t.Fatalf("check page = %#v", checked)
	}
	renewed := debugAgentCallOK(t, app, cSession, wbRenewDebugPage, map[string]any{"pageId": pageID})
	if renewed["pageId"] != pageID {
		t.Fatalf("renew = %#v", renewed)
	}
	renewedExpires, _ := renewed["expiresAt"].(time.Time)
	if renewedExpires.IsZero() || renewedExpires.Before(openedExpires) {
		t.Fatalf("renew expiresAt = %#v before %v", renewed["expiresAt"], openedExpires)
	}
	reopened := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5173, "path": "/login", "title": "Login page"})
	if reopened["pageId"] != pageID || reopened["reused"] != true {
		t.Fatalf("reopen page = %#v", reopened)
	}
	closed := debugAgentCallOK(t, app, cSession, wbCloseDebugPage, map[string]any{"pageId": pageID})
	if closed["status"] != "closed" {
		t.Fatalf("close page = %#v", closed)
	}
	_ = debugAgentCallCode(t, app, cSession, wbEnterDebugPage, map[string]any{"pageId": pageID}, "not_found")
	openAfterClose := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"open"}})
	if got := debugMapList(t, openAfterClose["open"], "open"); len(got) != 0 {
		t.Fatalf("open pages after close = %#v", got)
	}
	if _, has := openAfterClose["nextAfter"]; has {
		t.Fatalf("groups without ended returned nextAfter: %#v", openAfterClose)
	}

	// 审计 Detail 带上 by=agent，且没有新增审计名。
	byAgentOpen := false
	for _, entry := range app.audit.Query(AuditQuery{Kind: AuditDebugTunnelOpen, Actor: owner, Limit: 50}) {
		if strings.Contains(entry.Detail, "by=agent") {
			byAgentOpen = true
		}
	}
	byAgentClose := false
	for _, entry := range app.audit.Query(AuditQuery{Kind: AuditDebugTunnelClose, Actor: owner, Limit: 50}) {
		if strings.Contains(entry.Detail, "by=agent") {
			byAgentClose = true
		}
	}
	if !byAgentOpen || !byAgentClose {
		t.Fatalf("debug tunnel audits missing by=agent: open=%t close=%t", byAgentOpen, byAgentClose)
	}

	// ── 2. 同一账号另一台没授权的电脑：列端口与打开各回 op_password_required、各出一张申请、隧道数不变 ──
	tunnelsBefore := len(app.tunnelStore.ListAll())
	pendingBefore := len(app.crossAuthz.ListPending(owner))
	listErr := debugAgentCallCode(t, app, cSession, wbListListeningPorts, map[string]any{"machineId": "m-b"}, "op_password_required")
	if !strings.Contains(mcpErrorText(listErr), "已请用户同意") {
		t.Fatalf("pending hint = %q", mcpErrorText(listErr))
	}
	if got := len(app.crossAuthz.ListPending(owner)); got != pendingBefore+1 {
		t.Fatalf("pending after list ports = %d, want %d", got, pendingBefore+1)
	}
	listPending := debugPendingOf(t, app, owner, "m-b", "list ports")
	if len(listPending) != 1 || listPending[0].OriginMachine != "m-a" {
		t.Fatalf("list ports pending = %#v", listPending)
	}
	_ = debugAgentCallCode(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-b", "port": 5174}, "op_password_required")
	if got := len(app.crossAuthz.ListPending(owner)); got != pendingBefore+2 {
		t.Fatalf("pending after open = %d, want %d", got, pendingBefore+2)
	}
	openPending := debugPendingOf(t, app, owner, "m-b", "port 5174")
	if len(openPending) != 1 || openPending[0].OriginMachine != "m-a" {
		t.Fatalf("open pending = %#v", openPending)
	}
	if len(app.tunnelStore.ListAll()) != tunnelsBefore {
		t.Fatal("pending open changed tunnels")
	}
	deniedAudit := app.audit.Query(AuditQuery{Kind: AuditDebugTunnelDenied, Actor: owner, Limit: 50})
	deniedFound := false
	for _, entry := range deniedAudit {
		if strings.Contains(entry.Detail, "source=m-a") && strings.Contains(entry.Detail, "waiting approval") && strings.Contains(entry.Detail, "by=agent") {
			deniedFound = true
		}
	}
	if !deniedFound {
		t.Fatalf("denied audit missing source/waiting/by: %#v", deniedAudit)
	}

	// 特权端口在授权之前就拒绝，不出一张无效待授权卡。
	pendingBeforePriv := len(app.crossAuthz.ListPending(owner))
	_ = debugAgentCallCode(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-b", "port": 22}, "tunnel.port_privileged")
	if got := len(app.crossAuthz.ListPending(owner)); got != pendingBeforePriv {
		t.Fatalf("privileged port created pending: %d -> %d", pendingBeforePriv, got)
	}

	// 「允许一次」后打开成功；进入、检查、续期、再打开不再问。
	if _, ok := app.crossAuthz.SettlePending(owner, openPending[0].ID, PendingSettleAllowOnce, time.Minute); !ok {
		t.Fatal("allow once for open failed")
	}
	pageB := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-b", "port": 5174})
	pageBID, _ := pageB["pageId"].(string)
	if pageBID == "" || pageB["reused"] != false {
		t.Fatalf("open after allow once = %#v", pageB)
	}
	recB, ok := app.tunnelStore.Get(pageBID)
	if !ok || recB.openedFor.Origin != "m-a" || recB.openedFor.MachineID != "m-b" || recB.openedFor.Port != 5174 {
		t.Fatalf("openedFor = %+v", recB.openedFor)
	}
	if _, err := debugAgentCall(t, app, cSession, wbEnterDebugPage, map[string]any{"pageId": pageBID}); err != nil {
		t.Fatalf("enter after allow once: %v", err)
	}
	if out := debugAgentCallOK(t, app, cSession, wbCheckDebugPage, map[string]any{"pageId": pageBID}); out["status"] != "ok" {
		t.Fatalf("check after allow once = %#v", out)
	}
	if _, err := debugAgentCall(t, app, cSession, wbRenewDebugPage, map[string]any{"pageId": pageBID}); err != nil {
		t.Fatalf("renew after allow once: %v", err)
	}
	if again := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-b", "port": 5174}); again["reused"] != true || again["pageId"] != pageBID {
		t.Fatalf("reopen after allow once = %#v", again)
	}
	if got := len(debugPendingOf(t, app, owner, "m-b", "port 5174")); got != 0 {
		t.Fatalf("allow once page asked again: %d pending", got)
	}
	if _, ok := app.crossAuthz.SettlePending(owner, listPending[0].ID, PendingSettleReject, 0); !ok {
		t.Fatal("cleanup list ports pending failed")
	}
	if got := len(app.crossAuthz.ListPending(owner)); got != 0 {
		t.Fatalf("unexpected pending after allowed page flow: %d", got)
	}

	// 本人打开的页不算：用户（网页）开出来的隧道没有 openedFor，同机智能体进入仍要申请。
	userOpened, _, err := app.tunnelStore.Create(owner, "m-b", 5179, tunnelMeta{Title: "User opened"}, time.Hour)
	if err != nil {
		t.Fatalf("seed user-opened tunnel: %v", err)
	}
	_ = debugAgentCallCode(t, app, cSession, wbEnterDebugPage, map[string]any{"pageId": userOpened.ID}, "op_password_required")
	userOpenedPending := debugPendingOf(t, app, owner, "m-b", "port 5179")
	if len(userOpenedPending) != 1 {
		t.Fatalf("user-opened page pending = %#v", userOpenedPending)
	}
	if _, ok := app.crossAuthz.SettlePending(owner, userOpenedPending[0].ID, PendingSettleReject, 0); !ok {
		t.Fatal("cleanup user-opened pending failed")
	}
	app.closeDebugTunnel(userOpened.ID, "user")

	// ── 3. 凭据范围外的电脑、别人的电脑：统一 not_found，且不出申请 ──
	before := len(app.crossAuthz.ListPending(owner))
	_ = debugAgentCallCode(t, app, cScoped, wbListListeningPorts, map[string]any{"machineId": "m-b"}, "not_found")
	_ = debugAgentCallCode(t, app, cScoped, wbOpenDebugPage, map[string]any{"machineId": "m-b", "port": 5175}, "not_found")
	_ = debugAgentCallCode(t, app, cScoped, wbCheckDebugPage, map[string]any{"pageId": pageBID}, "not_found")
	_ = debugAgentCallCode(t, app, cScoped, wbRenewDebugPage, map[string]any{"pageId": pageBID}, "not_found")
	_ = debugAgentCallCode(t, app, cScoped, wbEnterDebugPage, map[string]any{"pageId": pageBID}, "not_found")
	_ = debugAgentCallCode(t, app, cScoped, wbCloseDebugPage, map[string]any{"pageId": pageBID}, "not_found")
	_ = debugAgentCallCode(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-other", "port": 5174}, "not_found")
	_ = debugAgentCallCode(t, app, cSession, wbListListeningPorts, map[string]any{"machineId": "m-other"}, "not_found")
	if got := len(app.crossAuthz.ListPending(owner)); got != before {
		t.Fatalf("scope/other machine created pending: %d -> %d", before, got)
	}
	scopedList := debugAgentCallOK(t, app, cScoped, wbListDebugPages, map[string]any{"groups": []string{"open"}})
	if raw, _ := json.Marshal(scopedList); strings.Contains(string(raw), pageBID) || strings.Contains(string(raw), "m-b") {
		t.Fatalf("scoped list leaked out-of-scope page: %s", raw)
	}

	// ── 4. 没有会话身份的凭据：对任何电脑都要申请 ──
	_ = debugAgentCallCode(t, app, cRemote, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5177}, "op_password_required")
	remotePending := debugPendingOf(t, app, owner, "m-a", "port 5177")
	if len(remotePending) != 1 || remotePending[0].OriginMachine != "ac_remote_debug" {
		t.Fatalf("remote pending = %#v", remotePending)
	}

	// ── 5. 演示账号：写操作打开直接 demo_denied ──
	priorDemo := app.cfg.DemoActors
	app.cfg.DemoActors = []string{owner}
	_ = debugAgentCallCode(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5178}, "demo_denied")
	app.cfg.DemoActors = priorDemo

	// ── 6. 列表字段与已结束翻页：51 条只给最近 50 条，不重不漏，同刻次序固定 ──
	focus := &wire.ReviewFocus{Items: []wire.ReviewFocusItem{{Text: "Check the header"}}}
	waitingRes, err := app.views.CreateOrMerge(t.Context(), ViewCreate{
		Owner: owner, MachineID: "m-a", Port: 5190, Title: "Waiting page", Note: "Look here", ReviewFocus: focus,
	})
	if err != nil {
		t.Fatalf("seed waiting view: %v", err)
	}
	waitingOut := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"waiting"}})
	waiting := debugMapList(t, waitingOut["waiting"], "waiting")
	if len(waiting) != 1 || waiting[0]["id"] != waitingRes.View.ID || waiting[0]["machineId"] != "m-a" || waiting[0]["reviewFocus"] == nil {
		t.Fatalf("waiting entry = %#v", waiting)
	}
	waitingCheck := debugAgentCallOK(t, app, cSession, wbCheckDebugPage, map[string]any{"requestId": waitingRes.View.ID})
	if status, _ := waitingCheck["status"].(string); status == "" {
		t.Fatalf("check waiting request = %#v", waitingCheck)
	}
	// 从待看请求进入：端口与电脑取自那条记录；进入后待看记录落成已打开。
	waitingEnter := debugAgentCallOK(t, app, cSession, wbEnterDebugPage, map[string]any{"pageId": waitingRes.View.ID, "path": "/focus"})
	if enterURL, _ := waitingEnter["enterUrl"].(string); !strings.Contains(enterURL, "/__kite/enter?t=") {
		t.Fatalf("enter waiting request = %#v", waitingEnter)
	}
	if openedView, found, gerr := app.views.Get(t.Context(), owner, waitingRes.View.ID); gerr != nil || !found || openedView.Status != decisionAnswered {
		t.Fatalf("waiting view after enter = %+v found=%t err=%v", openedView, found, gerr)
	}
	waitingRec, found := app.tunnelStore.FindLive(owner, "m-a", 5190)
	if !found || waitingRec.ID == "" {
		t.Fatal("enter waiting request did not open its recorded machine and port")
	}
	openPages := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"open"}})
	gotRequestID := ""
	for _, page := range debugMapList(t, openPages["open"], "open") {
		if page["id"] == waitingRec.ID {
			gotRequestID, _ = page["requestId"].(string)
		} else if _, has := page["requestId"]; has {
			t.Fatalf("non-view open page carries requestId: %#v", page)
		}
	}
	if gotRequestID != waitingRes.View.ID {
		t.Fatalf("open page requestId = %q, want %q", gotRequestID, waitingRes.View.ID)
	}

	memStore, ok := app.views.(*memAgentViewStore)
	if !ok {
		t.Fatalf("views store is %T", app.views)
	}
	baseTime := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	memStore.mu.Lock()
	for i := 0; i < 51; i++ {
		id := fmt.Sprintf("vw_ended_%02d", i)
		handled := baseTime.Add(time.Duration(i/3) * time.Second)
		resolved := handled
		// 同一处理时刻的几条故意让来源按 CreatedAt 倒序时与 id 倒序相反，
		// 这样去掉 (handledAt, id) 里的 id 次序时，同刻样例就会变红。
		created := handled.Add(-time.Duration(i%3)*time.Second - time.Minute)
		memStore.rows[id] = &AgentView{
			ID: id, Owner: owner, MachineID: "m-a", Port: 6000 + i,
			Title: fmt.Sprintf("Ended %02d", i), ReviewFocus: &wire.ReviewFocus{Items: []wire.ReviewFocusItem{{Text: "Ended focus"}}},
			Status: decisionWithdrawn, ResolvedBy: decisionByUser, ResolvedVia: viewViaWeb,
			CreatedAt: created, ResolvedAt: &resolved, ExpiresAt: handled.Add(time.Hour),
		}
	}
	memStore.mu.Unlock()

	firstPage := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "limit": 20})
	firstAttempt, _ := firstPage["nextAfter"].(string)
	if len(firstAttempt) == 0 {
		t.Fatal("first ended page has no nextAfter")
	}
	first := debugMapList(t, firstPage["ended"], "ended")
	if len(first) != 20 || first[0]["id"] != "vw_ended_50" || first[15]["id"] != "vw_ended_35" || first[19]["id"] != "vw_ended_31" {
		t.Fatalf("first ended page order: %v", endedPageIDs(first))
	}
	if first[0]["machineId"] != "m-a" || first[0]["reviewFocus"] == nil {
		t.Fatalf("ended entry missing fields: %#v", first[0])
	}
	secondPage := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "limit": 20, "after": firstAttempt})
	secondAttempt, _ := secondPage["nextAfter"].(string)
	if secondAttempt == "" {
		t.Fatal("second ended page has no nextAfter")
	}
	second := debugMapList(t, secondPage["ended"], "ended")
	if len(second) != 20 || second[0]["id"] != "vw_ended_30" || second[19]["id"] != "vw_ended_11" {
		t.Fatalf("second ended page order: %v", endedPageIDs(second))
	}
	thirdPage := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "limit": 20, "after": secondAttempt})
	if _, has := thirdPage["nextAfter"]; has {
		t.Fatalf("last ended page returned nextAfter: %#v", thirdPage["nextAfter"])
	}
	third := debugMapList(t, thirdPage["ended"], "ended")
	if len(third) != 10 || third[0]["id"] != "vw_ended_10" || third[len(third)-2]["id"] != "vw_ended_02" || third[len(third)-1]["id"] != "vw_ended_01" {
		t.Fatalf("third ended page order: %v", endedPageIDs(third))
	}
	seen := map[string]bool{}
	for _, page := range [][]map[string]any{first, second, third} {
		for _, item := range page {
			id, _ := item["id"].(string)
			if seen[id] {
				t.Fatalf("duplicate ended id %s", id)
			}
			seen[id] = true
		}
	}
	if len(seen) != 50 || seen["vw_ended_00"] {
		t.Fatalf("ended total = %d, oldest included = %t", len(seen), seen["vw_ended_00"])
	}
	_ = debugAgentCallCode(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "after": "not-a-cursor"}, "invalid_arguments")
	_ = debugAgentCallCode(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "limit": 51}, "invalid_arguments")
	_ = debugAgentCallCode(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"bogus"}}, "invalid_arguments")

	// 智能体「不用看了」：忽略并幂等，列表里不再等你看。
	dismissView, err := app.views.CreateOrMerge(t.Context(), ViewCreate{
		Owner: owner, MachineID: "m-a", Port: 5192, Title: "Dismiss me",
	})
	if err != nil {
		t.Fatalf("seed dismiss view: %v", err)
	}
	for i := 0; i < 2; i++ {
		dismissed := debugAgentCallOK(t, app, cSession, wbDismissDebugRequest, map[string]any{"requestId": dismissView.View.ID})
		if dismissed["requestId"] != dismissView.View.ID || dismissed["outcome"] != "ignored" {
			t.Fatalf("dismiss #%d = %#v", i+1, dismissed)
		}
	}
	remainingWaiting := debugAgentCallOK(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"waiting"}})
	if raw, _ := json.Marshal(remainingWaiting); strings.Contains(string(raw), dismissView.View.ID) {
		t.Fatalf("dismissed request still waiting: %s", raw)
	}
	if got := debugAgentCallOK(t, app, cSession, wbCheckDebugPage, map[string]any{"requestId": dismissView.View.ID}); got["status"] != "ended" {
		t.Fatalf("check dismissed request = %#v", got)
	}

	// 动作名映射与通知目标落到新地址。
	if got := authzActionLabel(wire.RemoteActionDebugPage); got != "打开调试页" {
		t.Fatalf("authzActionLabel = %q", got)
	}
	if got := notify.TargetFor(notify.TypeDebugTunnelAsk, "n1", json.RawMessage(`{"askId":"vw_abc"}`)).Route(""); got != "/apps/debug-pages?ask=vw_abc" {
		t.Fatalf("debug notification route = %q", got)
	}

	// 游标缺 HandledAt 归零 / 缺时间拒绝。
	zeroCursor := base64.RawURLEncoding.EncodeToString([]byte(`{"id":"vw_ended_01"}`))
	_ = debugAgentCallCode(t, app, cSession, wbListDebugPages, map[string]any{"groups": []string{"ended"}, "after": zeroCursor}, "invalid_arguments")

	// openedFor 免检的 TOCTOU：指定隧道失效时不得静默新建，必须回来补授权。
	raceOpen := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5180})
	raceID, _ := raceOpen["pageId"].(string)
	if !validTunnelID(raceID) {
		t.Fatalf("race page id = %q", raceID)
	}
	app.closeDebugTunnel(raceID, "user")
	raceTunnels := len(app.tunnelStore.ListAll())
	if _, fail, lost := app.openTunnelForReuse(t.Context(), owner, tunnelOpenRequest{Port: 5180}, "m-a", "agent", raceID); !lost || fail != nil {
		t.Fatalf("gone required tunnel: lost=%t fail=%v", lost, fail)
	}
	if _, found := app.tunnelStore.FindLive(owner, "m-a", 5180); found {
		t.Fatal("openTunnelForReuse recreated a tunnel after required tunnel closed")
	}
	if got := len(app.tunnelStore.ListAll()); got != raceTunnels {
		t.Fatalf("tunnel count after lost reuse = %d, want %d", got, raceTunnels)
	}
	raceAgain := debugAgentCallOK(t, app, cSession, wbOpenDebugPage, map[string]any{"machineId": "m-a", "port": 5180})
	if raceAgain["reused"] != false || raceAgain["pageId"] == raceID {
		t.Fatalf("reopen after lost reuse = %#v", raceAgain)
	}
	raceView, err := app.views.CreateOrMerge(t.Context(), ViewCreate{
		Owner: owner, MachineID: "m-a", Port: 5173, Title: "Race view",
	})
	if err != nil {
		t.Fatalf("seed race view: %v", err)
	}
	viewTunnels := len(app.tunnelStore.ListAll())
	if _, oerr := app.openView(t.Context(), viewOpenIn{Actor: owner, ViewID: raceView.View.ID, Via: viewViaMCP, RequiredTunnelID: "00000000000000000000"}); oerr == nil || oerr.Code != viewCodeTunnelGone {
		t.Fatalf("required tunnel gone openView = %#v", oerr)
	}
	if _, found := app.tunnelStore.FindLive(owner, "m-a", 5173); found {
		t.Fatal("openView recreated a tunnel after required tunnel missing")
	}
	if got := len(app.tunnelStore.ListAll()); got != viewTunnels {
		t.Fatalf("tunnel count after lost view tunnel = %d, want %d", got, viewTunnels)
	}

	// 卡面事实取不到机器名时落可读通用称呼，不露原始机器编号。
	goneView, err := app.views.CreateOrMerge(t.Context(), ViewCreate{Owner: owner, MachineID: "m-gone", Port: 5194, Title: "Gone machine"})
	if err != nil {
		t.Fatalf("seed gone-machine view: %v", err)
	}
	cardArgs, _ := json.Marshal(map[string]any{"requestId": goneView.View.ID})
	face, err := appWriteTable[wbDismissDebugRequest].card(app, t.Context(), appWriteCall{actor: owner, tool: wbDismissDebugRequest, args: cardArgs})
	if err != nil {
		t.Fatalf("dismiss card for gone machine: %v", err)
	}
	wantMachine := agenttext.T(app.accountAgentLocale(owner), "debug.card.machine_unknown", nil)
	if len(face.Facts) != 2 || face.Facts[0].Code != "machine" || face.Facts[0].Params["name"] != wantMachine || face.Facts[0].Params["name"] == "m-gone" {
		t.Fatalf("gone machine fact = %#v, want %q", face.Facts, wantMachine)
	}

	// ── 7. 团队端口池 http 放行标记 ──
	app.tunnelEdge.portHost, app.tunnelEdge.portScheme = "debug-host.test", "http"
	httpView := app.tunnelViewOf(&tunnelRecord{ID: "abc", MachineID: "m-a", Port: 5173, ExternalPort: 41000}, "")
	if !httpView.PlainHttp {
		t.Fatal("plainHttp not set for http team port")
	}
	app.tunnelEdge.portScheme = "https"
	if httpsView := app.tunnelViewOf(&tunnelRecord{ID: "abc", MachineID: "m-a", Port: 5173, ExternalPort: 41000}, ""); httpsView.PlainHttp {
		t.Fatal("plainHttp set for https team port")
	}
}

func endedPageIDs(items []map[string]any) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		id, _ := item["id"].(string)
		out = append(out, id)
	}
	return out
}

// TestDebugPagesAppNeverSeesEntry 覆盖 D2：应用逐个调用允许的调试页工具，响应全文都不含进入链接与票；
// 进入与打开工具没有声明权限，应用调用得到 app_tool_undeclared。第三方应用写操作只出确认卡。
func TestDebugPagesAppNeverSeesEntry(t *testing.T) {
	app, router, _ := setupMCP(t)
	const token, actor, machine = "b3d2", "user-b3d2", "m-b3d2"
	daemon := seedOwnedMachine(app, actor, machine, "")
	daemon.debugTunnelCap, daemon.debugPortsCap = true, true
	app.cfg.TunnelDomain = "debug.test"
	app.tunnelEdge.domain = "debug.test"
	app.cfg.TunnelTTL = time.Hour
	serveDebugPortsForTest(t, app, daemon, machine, []wire.DebugPort{{Port: 5173, PID: 999, Command: "vite"}})
	focus := &wire.ReviewFocus{Items: []wire.ReviewFocusItem{{Text: "Check header"}}}
	ctx := t.Context()

	rec, _, err := app.tunnelStore.Create(actor, machine, 5173, tunnelMeta{Title: "Demo page", Path: "/demo", Focus: focus}, time.Hour)
	if err != nil {
		t.Fatalf("seed tunnel: %v", err)
	}
	waiting, err := app.views.CreateOrMerge(ctx, ViewCreate{
		Owner: actor, MachineID: machine, Port: 5174, Title: "Waiting demo", ReviewFocus: focus,
	})
	if err != nil {
		t.Fatalf("seed waiting view: %v", err)
	}
	cardRec, _, err := app.tunnelStore.Create(actor, machine, 5176, tunnelMeta{Title: "Card page", Path: "/card"}, time.Hour)
	if err != nil {
		t.Fatalf("seed card tunnel: %v", err)
	}
	cardWaiting, err := app.views.CreateOrMerge(ctx, ViewCreate{
		Owner: actor, MachineID: machine, Port: 5177, Title: "Waiting card",
	})
	if err != nil {
		t.Fatalf("seed card waiting view: %v", err)
	}

	installID := installWriteTestApp(t, app, router, token, "b3debugapp", "official", "debug_manage")
	chooseWritePermission(t, router, token, installID, gin.H{"debug_manage": "allow"})
	web := relaytestHTTP(router, token)

	for _, tool := range []string{wbOpenDebugPage, wbEnterDebugPage} {
		if perms := appToolPermissions(tool); len(perms) != 0 {
			t.Fatalf("%s opened by permissions %v", tool, perms)
		}
		if _, ok := appWriteTable[tool]; ok {
			t.Fatalf("%s registered in appWriteTable", tool)
		}
	}

	scanNoEntry := func(tool string, reply wire.AppCallReply) {
		t.Helper()
		raw, err := json.Marshal(reply)
		if err != nil {
			t.Fatalf("marshal %s reply: %v", tool, err)
		}
		text := string(raw)
		for _, needle := range []string{"enterUrl", "/__kite/enter", "?t=", "openUrl", "validForSec"} {
			if strings.Contains(text, needle) {
				t.Fatalf("%s response contains %q: %s", tool, needle, text)
			}
		}
	}

	listPages := postAppWrite(t, web, installID, wbListDebugPages, "d2-list-pages", gin.H{"groups": []string{"waiting", "open"}})
	if listPages.Status != "done" {
		t.Fatalf("list_debug_pages = %#v", listPages)
	}
	scanNoEntry(wbListDebugPages, listPages)
	if !strings.Contains(string(listPages.Result), waiting.View.ID) || !strings.Contains(string(listPages.Result), rec.ID) {
		t.Fatalf("list_debug_pages missing seeded entries: %s", listPages.Result)
	}

	listPorts := postAppWrite(t, web, installID, wbListListeningPorts, "d2-list-ports", gin.H{"machineId": machine})
	if listPorts.Status != "done" {
		t.Fatalf("list_listening_ports = %#v", listPorts)
	}
	scanNoEntry(wbListListeningPorts, listPorts)
	if raw, _ := json.Marshal(listPorts); strings.Contains(string(raw), "pid") || strings.Contains(string(raw), "999") {
		t.Fatalf("list_listening_ports leaked pid: %s", raw)
	}

	checkPage := postAppWrite(t, web, installID, wbCheckDebugPage, "d2-check", gin.H{"pageId": rec.ID})
	if checkPage.Status != "done" {
		t.Fatalf("check_debug_page = %#v", checkPage)
	}
	scanNoEntry(wbCheckDebugPage, checkPage)
	renewPage := postAppWrite(t, web, installID, wbRenewDebugPage, "d2-renew", gin.H{"pageId": rec.ID})
	if renewPage.Status != "done" {
		t.Fatalf("renew_debug_page = %#v", renewPage)
	}
	scanNoEntry(wbRenewDebugPage, renewPage)
	dismiss := postAppWrite(t, web, installID, wbDismissDebugRequest, "d2-dismiss", gin.H{"requestId": waiting.View.ID})
	if dismiss.Status != "done" {
		t.Fatalf("dismiss_debug_request = %#v", dismiss)
	}
	scanNoEntry(wbDismissDebugRequest, dismiss)
	if !strings.Contains(string(dismiss.Result), "outcome") || !strings.Contains(string(dismiss.Result), "ignored") {
		t.Fatalf("dismiss outcome missing: %s", dismiss.Result)
	}
	closePage := postAppWrite(t, web, installID, wbCloseDebugPage, "d2-close", gin.H{"pageId": rec.ID})
	if closePage.Status != "done" {
		t.Fatalf("close_debug_page = %#v", closePage)
	}
	scanNoEntry(wbCloseDebugPage, closePage)
	// 应用直写关闭幂等：已关闭 / 不存在 / 非本人的合法编号统一回 closed 且零副作用。
	closeAgain := postAppWrite(t, web, installID, wbCloseDebugPage, "d2-close-again", gin.H{"pageId": rec.ID})
	if closeAgain.Status != "done" || !strings.Contains(string(closeAgain.Result), "closed") {
		t.Fatalf("close_debug_page idempotent = %#v", closeAgain)
	}
	scanNoEntry(wbCloseDebugPage, closeAgain)
	otherRec, _, err := app.tunnelStore.Create("user-b3d2-other", machine, 5178, tunnelMeta{Title: "Other page"}, time.Hour)
	if err != nil {
		t.Fatalf("seed other-owner tunnel: %v", err)
	}
	for _, tc := range []struct{ key, pageID string }{
		{"d2-close-missing", "0123456789abcdef0123"},
		{"d2-close-other", otherRec.ID},
	} {
		reply := postAppWrite(t, web, installID, wbCloseDebugPage, tc.key, gin.H{"pageId": tc.pageID})
		if reply.Status != "done" || !strings.Contains(string(reply.Result), "closed") {
			t.Fatalf("close_debug_page %s = %#v, want closed", tc.key, reply)
		}
		scanNoEntry(wbCloseDebugPage, reply)
	}
	if _, ok := app.tunnelStore.Get(otherRec.ID); !ok {
		t.Fatal("app close with another owner's page id changed that tunnel")
	}
	badClose := postAppWrite(t, web, installID, wbCloseDebugPage, "d2-close-bad", gin.H{"pageId": "not-a-tunnel-id"})
	if badClose.Status != "failed" || badClose.Code != "invalid_arguments" {
		t.Fatalf("close_debug_page bad format = %#v", badClose)
	}
	// 应用桥接业务审计带 via=app install=<安装编号>。
	auditHas := func(kind ext.AuditKind, needles ...string) bool {
		for _, entry := range app.audit.Query(AuditQuery{Kind: kind, Actor: actor, Limit: 50}) {
			matched := true
			for _, needle := range needles {
				if !strings.Contains(entry.Detail, needle) {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
		return false
	}
	if !auditHas(AuditDebugTunnelOpen, "renew by=app", "via=app install="+installID) {
		t.Fatalf("app renew audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelOpen, Actor: actor, Limit: 50}))
	}
	if !auditHas(AuditDebugTunnelClose, "reason=app by=app", "via=app install="+installID) {
		t.Fatalf("app close audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelClose, Actor: actor, Limit: 50}))
	}
	if !auditHas(AuditDebugTunnelAsk, "skipped view="+waiting.View.ID, "by=app", "via=app install="+installID) {
		t.Fatalf("app dismiss audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelAsk, Actor: actor, Limit: 50}))
	}
	machines := postAppWrite(t, web, installID, "kite_list_machines", "d2-machines", gin.H{})
	if machines.Status != "done" {
		t.Fatalf("list machines = %#v", machines)
	}
	scanNoEntry("kite_list_machines", machines)

	// 进入与打开不在应用的权限表里：直接回 app_tool_undeclared。
	for _, tool := range []string{wbEnterDebugPage, wbOpenDebugPage} {
		args := gin.H{"pageId": cardRec.ID}
		if tool == wbOpenDebugPage {
			args = gin.H{"machineId": machine, "port": 5173}
		}
		reply := postAppWrite(t, web, installID, tool, "d2-"+tool, args)
		if reply.Status != "failed" || reply.Code != "app_tool_undeclared" {
			t.Fatalf("%s app reply = %#v, want app_tool_undeclared", tool, reply)
		}
	}

	// 第三方应用调 renew / close / dismiss：直写转成应用卡，卡面有完整信息且不泄露链接。
	third := installWriteTestApp(t, app, router, token, "b3thirddebug", "third_party", "debug_manage")
	chooseWritePermission(t, router, token, third, gin.H{"debug_manage": "allow"})
	thirdCards := map[string]wire.AppCallReply{}
	for _, tc := range []struct {
		tool, variant, subject, key string
		args                        gin.H
	}{
		{wbRenewDebugPage, appActionDebugRenew, "Card page", "d2-card-renew", gin.H{"pageId": cardRec.ID}},
		{wbCloseDebugPage, appActionDebugClose, "Card page", "d2-card-close", gin.H{"pageId": cardRec.ID}},
		{wbDismissDebugRequest, appActionDebugDismiss, "Waiting card", "d2-card-dismiss", gin.H{"requestId": cardWaiting.View.ID}},
	} {
		reply := postAppWrite(t, web, third, tc.tool, tc.key, tc.args)
		if reply.Status != "needs_confirmation" {
			t.Fatalf("%s third-party reply = %#v", tc.tool, reply)
		}
		thirdCards[tc.key] = reply
		scanNoEntry(tc.tool, reply)
		ap := appCardFaceOfVariant(t, app, reply.CallID)
		if ap.Kind != approvalAppAction || ap.Payload.Variant != tc.variant || ap.Payload.Subject != tc.subject ||
			len(ap.Payload.Facts) != 2 || ap.Payload.Facts[0].Code != "machine" || ap.Payload.Facts[1].Code != "port" {
			t.Fatalf("%s card payload = %#v", tc.tool, ap.Payload)
		}
		if ap.Payload.App == nil || ap.Payload.App.InstallID != third || !ap.Payload.App.ThirdParty {
			t.Fatalf("%s card app = %#v", tc.tool, ap.Payload.App)
		}
	}
	// 第三方对不存在 / 他人的对象不发卡。
	for _, tc := range []struct {
		tool, key string
		args      gin.H
	}{
		{wbCloseDebugPage, "d2-card-missing-close", gin.H{"pageId": "fedcba9876543210fedc"}},
		{wbCloseDebugPage, "d2-card-other-close", gin.H{"pageId": otherRec.ID}},
		{wbDismissDebugRequest, "d2-card-missing-dismiss", gin.H{"requestId": "vw_missing_request_0001"}},
	} {
		reply := postAppWrite(t, web, third, tc.tool, tc.key, tc.args)
		if reply.Status != "failed" || reply.Code != "not_found" || reply.CallID != "" {
			t.Fatalf("%s %s = %#v, want failed not_found without card", tc.tool, tc.key, reply)
		}
	}
	if _, ok := app.tunnelStore.Get(otherRec.ID); !ok {
		t.Fatal("third-party close card creation changed another owner's tunnel")
	}
	// 同意第三方卡后执行，业务审计仍带该应用的安装编号。
	for _, key := range []string{"d2-card-renew", "d2-card-close", "d2-card-dismiss"} {
		if code := answerAppApproval(t, web, thirdCards[key].CallID, "approval.approve"); code != http.StatusOK {
			t.Fatalf("approve %s card = %d", key, code)
		}
	}
	if !auditHas(AuditDebugTunnelOpen, "renew by=app", "via=app install="+third) {
		t.Fatalf("third-party renew audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelOpen, Actor: actor, Limit: 50}))
	}
	if !auditHas(AuditDebugTunnelClose, "reason=app by=app", "via=app install="+third) {
		t.Fatalf("third-party close audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelClose, Actor: actor, Limit: 50}))
	}
	if !auditHas(AuditDebugTunnelAsk, "skipped view="+cardWaiting.View.ID, "by=app", "via=app install="+third) {
		t.Fatalf("third-party dismiss audit missing install: %#v", app.audit.Query(AuditQuery{Kind: AuditDebugTunnelAsk, Actor: actor, Limit: 50}))
	}
}
