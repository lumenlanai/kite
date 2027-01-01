package relay

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

const permTestOwner, permTestMachine, permTestSID = "owner", "m-perm-req", "s-perm-req"

// newPermissionRequestFixture 装一台在线的新版电脑和一个以「manual」开的对话。
func newPermissionRequestFixture(t *testing.T) (*App, *wsConn, *[]string) {
	t.Helper()
	a := newTestApp()
	a.cfg.DemoActors = []string{"demo"}
	launched := &[]string{}
	a.permissionLaunch = func(_, requestID string) error { *launched = append(*launched, requestID); return nil }
	conn := seedOwnedMachine(a, permTestOwner, permTestMachine, "")
	conn.sessionResumeModeCap, conn.sessionResumeModeV2Cap, conn.switchModelCap, conn.sessionShellsCap = true, true, true, true
	a.registry.ApplyReportedAgents(permTestMachine, []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true, Models: []string{"claude-opus-5-5", "claude-sonnet-5-5"},
		Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"manual", "auto", "acceptEdits"}, SecretModes: []string{"manual", "auto"}}}}, MachineScope{})
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: permTestSID, MachineID: permTestMachine, StartedBy: permTestOwner,
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})
	return a, conn, launched
}

type permissionReply struct {
	Error   string                        `json:"error"`
	Needs   []permissionNeed              `json:"needs"`
	Merged  bool                          `json:"merged"`
	Request wire.SessionPermissionRequest `json:"request"`
}

func permissionPost(t *testing.T, a *App, id Identity, path string, body any) (int, permissionReply) {
	t.Helper()
	w := lifecycleRequest(coreLifecycleRouter(a, id), http.MethodPost, "/v1/sessions/"+path, body)
	var out permissionReply
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func startPermissionTurn(t *testing.T, a *App) {
	t.Helper()
	if _, ok := a.prepareTurnStarted(permTestSID); !ok {
		t.Fatal("turn did not start")
	}
}

func TestPermissionSwitchWho(t *testing.T) {
	a, _, _ := newPermissionRequestFixture(t)
	startPermissionTurn(t, a)
	owner := Identity{Actor: permTestOwner, Kind: credentialWeb}
	guest := Identity{Actor: "guest", Kind: credentialWeb}
	if err := a.shares.SaveGrant(t.Context(), ShareGrant{ID: "shr-perm", MachineID: permTestMachine, SharerAccount: permTestOwner, GranteeAccount: "guest", Status: ShareStatusActive}); err != nil {
		t.Fatal(err)
	}
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "s-guest", MachineID: permTestMachine, StartedBy: "guest",
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})
	seedOwnedMachine(a, "demo", "m-demo", "")
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "s-demo", MachineID: "m-demo", StartedBy: "demo",
		Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})

	body := map[string]any{"mode": "auto", "when": "after_turn"}
	code, queued := permissionPost(t, a, owner, permTestSID+"/permission-switch", body)
	if code != http.StatusOK || queued.Request.State != wire.PermissionRequestQueued {
		t.Fatalf("owner request = %d %+v", code, queued)
	}
	for _, row := range []struct {
		name, sid string
		id        Identity
	}{
		{"受享者在自己开的对话里", "s-guest", guest},
		{"机主对别人开的对话", "s-guest", owner},
		{"演示账号", "s-demo", Identity{Actor: "demo", Kind: credentialWeb}},
	} {
		for _, path := range []string{"/permission-switch", "/permission-switch/" + queued.Request.RequestID + "/cancel"} {
			if code, got := permissionPost(t, a, row.id, row.sid+path, body); code != http.StatusForbidden || got.Error != "not_owner" {
				t.Fatalf("%s %s = %d %+v", row.name, path, code, got)
			}
		}
	}
	// 智能体手里的票与委托短票：发起、取消都进不来，请求还在。
	for _, id := range []Identity{{Actor: permTestOwner, Kind: credentialDelegated}, {Actor: permTestOwner}} {
		for _, path := range []string{"/permission-switch", "/permission-switch/" + queued.Request.RequestID + "/cancel"} {
			if code, got := permissionPost(t, a, id, permTestSID+path, body); code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Fatalf("kind %q %s = %d %+v", id.Kind, path, code, got)
			}
		}
		session, _ := a.sessions.Get(permTestSID)
		if a.canSwitchPermission(id, session) {
			t.Fatalf("kind %q may switch", id.Kind)
		}
	}
	if session, _ := a.sessions.Get(permTestSID); session.PermissionRecord.Pending == nil {
		t.Fatal("request disappeared")
	}
	if code, got := permissionPost(t, a, owner, permTestSID+"/permission-switch/"+queued.Request.RequestID+"/cancel", nil); code != http.StatusOK || got.Request.State != wire.PermissionRequestCancelled {
		t.Fatalf("owner cancel = %d %+v", code, got)
	}

	demoConn, _ := a.hub.DaemonConn("m-demo")
	demoConn.sessionResumeModeV2Cap = true
	a.registry.ApplyReportedAgents("m-demo", []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true,
		Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"manual", "auto"}}}}, MachineScope{})
	// 换不了的人申请也建不出卡：受享者自己开的对话，和机主对别人开的对话。
	for _, row := range []struct{ owner, caller, sid string }{
		{"guest", "s-guest", "s-guest"}, {permTestOwner, permTestSID, "s-guest"}, {"demo", "s-demo", "s-demo"},
	} {
		raw, _ := json.Marshal(map[string]any{"sessionId": row.sid, "mode": "auto", "reason": "要跑部署脚本"})
		_, err := a.agentToolCall(t.Context(), localSessionAgent(row.owner, row.caller), "kite_request_permission_switch", raw)
		if err == nil || err.Error() != "not_owner" {
			t.Fatalf("%s asked for %s: %v", row.owner, row.sid, err)
		}
		if cards, _ := a.decisions.ListDecisions(t.Context(), row.owner, true, 0); len(cards) != 0 {
			t.Fatalf("%s got a card: %+v", row.owner, cards)
		}
		read, err := a.sessionToolRead(t.Context(), row.owner, "kite_get_session", json.RawMessage(`{"sessionId":"`+row.sid+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		if view := read.(map[string]any)["permission"].(map[string]any); view["available"] != false || view["blocked"] != "not_owner" {
			t.Fatalf("%s view = %+v", row.owner, view)
		}
	}

	// 答申请卡：只有对话主人本人的网页登录算数。
	card := askPermission(t, a, permTestOwner, permTestSID, "auto", "after_turn")
	for _, row := range []struct {
		name, card string
		id         Identity
	}{
		{"受享者在自己开的对话里", strayPermissionCard(t, a, card, "guest", "s-guest"), guest},
		{"演示账号", strayPermissionCard(t, a, card, "demo", "s-demo"), Identity{Actor: "demo", Kind: credentialWeb}},
		{"委托短票", card, Identity{Actor: permTestOwner, Kind: credentialDelegated}},
		{"智能体手里的票", card, Identity{Actor: permTestOwner}},
	} {
		if code, _ := answerPermissionCard(t, a, row.id, row.card, "permission_switch.approve", permissionCard(t, a, row.id.Actor, row.card).Snapshot); code != http.StatusForbidden && code != http.StatusUnauthorized {
			t.Fatalf("%s answered the card: %d", row.name, code)
		}
	}
	answer := mustFrame(t, wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: card, Answer: "同意"})
	for _, row := range []struct {
		name string
		send func()
	}{
		{"WS", func() { a.handleWebCommandCtx(permTestOwner, "", "", nil, answer) }},
		{"语音", func() { hostSessions{a}.ResolveSessionReview(permTestOwner, answer, "voice") }},
		{"智能体", func() { a.resolveSessionReview(permTestOwner, answer, decisionViaAgent) }},
	} {
		row.send()
		if d, _, _ := a.decisions.GetDecision(t.Context(), permTestOwner, card); !d.pending() {
			t.Fatalf("%s answered the card: %+v", row.name, d)
		}
	}
	if code, got := answerPermissionCard(t, a, owner, card, "permission_switch.approve", permissionCard(t, a, permTestOwner, card).Snapshot); code != http.StatusOK || got.Decision.Status != decisionAnswered {
		t.Fatalf("owner answer = %d %+v", code, got)
	}
	if session, _ := a.sessions.Get(permTestSID); session.PermissionRecord.Pending == nil || session.PermissionRecord.Pending.Card != card {
		t.Fatalf("approved card did not become the request: %+v", session.PermissionRecord)
	}

	// 用户身份的调用（不是这个对话里的智能体）申请的卡，答复不送进目标对话。
	raw, _ := json.Marshal(map[string]any{"sessionId": permTestSID, "mode": "acceptEdits", "reason": "要改文件"})
	out, err := a.sessionToolWrite(t.Context(), permTestOwner, "kite_request_permission_switch", raw)
	if err != nil {
		t.Fatal(err)
	}
	outside := out.(map[string]any)["decisionId"].(string)
	if code, got := answerPermissionCard(t, a, owner, outside, "不同意", ""); code != http.StatusOK {
		t.Fatalf("decline = %d %+v", code, got)
	}
	rows, err := a.deliveries.list(t.Context(), "", permTestSID, false)
	if err != nil {
		t.Fatal(err)
	}
	told := map[string]bool{}
	for _, row := range rows {
		told[row.DeliveryID] = true
	}
	if !told["decision:"+card] || told["decision:"+outside] {
		t.Fatalf("answers delivered = %v", told)
	}
}

// strayPermissionCard 照抄一张卡挂到换不了的账号名下（建卡之后归属变了就是这种卡），验答卡这一道。
func strayPermissionCard(t *testing.T, a *App, from, owner, sid string) string {
	t.Helper()
	d, _, err := a.decisions.GetDecision(t.Context(), permTestOwner, from)
	if err != nil {
		t.Fatal(err)
	}
	d.ID, d.Owner, d.SessionID = "ps_stray_"+owner, owner, sid
	if _, _, err := a.decisions.CreateDecision(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	return d.ID
}

// askPermission 经对话里的智能体调 MCP 工具申请，回卡编号。
func askPermission(t *testing.T, a *App, owner, sid, mode, when string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"sessionId": sid, "mode": mode, "when": when, "reason": "要跑部署脚本"})
	out, err := a.agentToolCall(t.Context(), localSessionAgent(owner, sid), "kite_request_permission_switch", raw)
	receipt, ok := out.(map[string]any)
	if err != nil || !ok || receipt["state"] != "pending" {
		t.Fatalf("ask %s %s = %+v %v", sid, mode, out, err)
	}
	id := receipt["decisionId"].(string)
	if n := decisionNotices(t, a, owner, id); n != 1 {
		t.Fatalf("card %s sent %d notices", id, n)
	}
	return id
}

// 版本插件发的卡：有智能体在等、有选项要选的才提醒；记结果的卡和用户自己留下的提醒卡不打扰。
func TestPluginCardNotifiesOnlyWhenAgentWaits(t *testing.T) {
	a, _, _ := newPermissionRequestFixture(t)
	for _, row := range []struct {
		id, sid string
		options []string
		want    int
	}{
		{"xx_waiting", permTestSID, []string{"approve", "reject"}, 1},
		{"xx_result", permTestSID, nil, 0},
		{"xx_own", "", []string{"open", "discard"}, 0},
	} {
		if _, _, err := (hostAgents{a}).RecordReviewDecision(t.Context(), permTestOwner, wire.ReviewRequest{
			ReqID: row.id, SessionID: row.sid, Question: "要继续吗？", Options: row.options, Persistent: true,
		}, "", ""); err != nil {
			t.Fatal(err)
		}
		if n := decisionNotices(t, a, permTestOwner, row.id); n != row.want {
			t.Fatalf("%s sent %d notices, want %d", row.id, n, row.want)
		}
	}
}

// permissionCard 按网页读法取卡上那份内容。
func permissionCard(t *testing.T, a *App, owner, id string) permissionAsk {
	t.Helper()
	d, _, err := a.decisions.GetDecision(t.Context(), owner, id)
	if err != nil {
		t.Fatal(err)
	}
	if owner != d.Owner { // 别人的卡：按卡主读
		t.Fatalf("card %s not found for %s", id, owner)
	}
	var ask permissionAsk
	if err := json.Unmarshal([]byte(d.Context), &ask); err != nil {
		t.Fatal(err)
	}
	return ask
}

type permissionCardReply struct {
	Error    string       `json:"error"`
	Decision decisionView `json:"decision"`
}

func answerPermissionCard(t *testing.T, a *App, id Identity, card, answer, snapshot string) (int, permissionCardReply) {
	t.Helper()
	w := lifecycleRequest(coreLifecycleRouter(a, id), http.MethodPost, "/v1/decisions/"+card+"/answer", map[string]any{"answer": answer, "snapshot": snapshot})
	var out permissionCardReply
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestPermissionSwitchCardSnapshot(t *testing.T) {
	owner := Identity{Actor: permTestOwner, Kind: credentialWeb}
	a, _, launched := newPermissionRequestFixture(t)
	a.sessions.SetBackgroundShells(permTestSID, 1)
	card := askPermission(t, a, permTestOwner, permTestSID, "auto", "now")
	if again := askPermission(t, a, permTestOwner, permTestSID, "auto", "now"); again != card {
		t.Fatalf("same target opened a second card: %s %s", card, again)
	}
	w := lifecycleRequest(coreLifecycleRouter(a, owner), http.MethodGet, "/v1/decisions?kind=permission_switch", nil)
	var inbox struct{ Decisions []decisionView }
	if err := json.Unmarshal(w.Body.Bytes(), &inbox); err != nil || len(inbox.Decisions) != 1 ||
		inbox.Decisions[0].Kind != "permission_switch" || inbox.Decisions[0].SessionID != permTestSID {
		t.Fatalf("inbox = %d %s", w.Code, w.Body.String())
	}
	var old permissionAsk
	if err := json.Unmarshal([]byte(inbox.Decisions[0].Context), &old); err != nil || old.From != "manual" || old.Mode != "auto" ||
		old.When != "now" || len(old.Needs) != 1 || old.Needs[0] != (permissionNeed{Kind: "background", Count: 1}) || old.Snapshot == "" {
		t.Fatalf("card = %+v %v", old, err)
	}

	// 后台任务数变了：旧的那一份被拒，卡还在、内容已更新，什么都没换。
	a.sessions.SetBackgroundShells(permTestSID, 2)
	code, got := answerPermissionCard(t, a, owner, card, "同意", old.Snapshot)
	fresh := permissionCard(t, a, permTestOwner, card)
	if code != http.StatusConflict || got.Error != "acknowledgement_required" || got.Decision.Status != decisionPending ||
		fresh.Snapshot == old.Snapshot || len(fresh.Needs) != 1 || fresh.Needs[0].Count != 2 || len(*launched) != 0 {
		t.Fatalf("stale answer = %d %+v / %+v / %v", code, got, fresh, *launched)
	}

	// 同意了但没换成：卡留着。再同意要真的重新提请。
	launch := a.permissionLaunch
	var failed string
	a.permissionLaunch = func(sid, requestID string) error {
		failed = requestID
		a.concludePermissionSwitch(a.permissionSwitchOf(sid), wire.PermissionRequestFailed, "machine_offline")
		return rejectPermission("machine_offline")
	}
	if code, got := answerPermissionCard(t, a, owner, card, "同意", fresh.Snapshot); code != http.StatusConflict || got.Error != "machine_offline" || got.Decision.Status != decisionPending {
		t.Fatalf("failed switch = %d %+v", code, got)
	}
	a.permissionLaunch = launch

	// 按新的一份同意才换；再点不重复。
	if code, got := answerPermissionCard(t, a, owner, card, "同意", fresh.Snapshot); code != http.StatusOK || got.Decision.Status != decisionAnswered {
		t.Fatalf("fresh answer = %d %+v", code, got)
	}
	if code, got := answerPermissionCard(t, a, owner, card, "同意", fresh.Snapshot); code != http.StatusConflict || got.Error != "decision_not_pending" {
		t.Fatalf("second answer = %d %+v", code, got)
	}
	if len(*launched) != 1 || (*launched)[0] == failed {
		t.Fatalf("launched = %v, want one new request for %s", *launched, card)
	}

	// 已经换成了目标档、对话结束了：没答的卡自己撤下。
	withdrawn := func(id string) func() bool {
		return func() bool {
			d, _, _ := a.decisions.GetDecision(t.Context(), permTestOwner, id)
			return d.Status == decisionWithdrawn
		}
	}
	reached := askPermission(t, a, permTestOwner, permTestSID, "auto", "after_turn")
	ended := askPermission(t, a, permTestOwner, permTestSID, "acceptEdits", "after_turn")
	a.settlePermissionSwitch(permTestSID, (*launched)[0], wire.PermissionRequestApplied, "")
	waitFor(t, withdrawn(reached), "card for the mode now in effect stayed open")
	if withdrawn(ended)() {
		t.Fatal("card for another mode was withdrawn")
	}
	a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: permTestSID, Code: "exit_0"}))
	waitFor(t, withdrawn(ended), "card outlived its conversation")
}

// persistedSwitchSnapshot 读回最后一条落库快照里的两半。
func persistedSwitchSnapshot(t *testing.T, a *App) (*switchSlot, *permissionRecord) {
	t.Helper()
	repo := a.sessions.repo.(*memSessionRepo) // 回放读接口不带槽快照
	repo.mu.RLock()
	defer repo.mu.RUnlock()
	var raw []byte
	for _, event := range repo.events[permTestSID] {
		if event.Type == switchSlotEvent {
			raw, _ = json.Marshal(event.Frame)
		}
	}
	return decodeSwitchSlot(raw, permTestSID)
}

func TestPermissionSwitchGuards(t *testing.T) {
	owner := Identity{Actor: permTestOwner, Kind: credentialWeb}
	a, conn, launched := newPermissionRequestFixture(t)
	view := func() *wire.SessionPermissionControl {
		session, _ := a.sessions.Get(permTestSID)
		return a.decorateSessionView(nil, session).PermissionControl
	}
	request := func(sid, mode, when string, ack ...string) (int, permissionReply) {
		return permissionPost(t, a, owner, sid+"/permission-switch", map[string]any{"mode": mode, "when": when, "acknowledge": ack})
	}
	refuse := func(sid, mode string, status int, want string) {
		t.Helper()
		if code, got := request(sid, mode, "after_turn"); code != status || got.Error != want {
			t.Fatalf("%s → %d %+v, want %d %s", mode, code, got, status, want)
		}
	}
	modelSwitch := func() (int, permissionReply) {
		return permissionPost(t, a, owner, permTestSID+"/switch", map[string]any{"model": "claude-sonnet-5-5", "acknowledgeQualityImpact": true})
	}

	refuse("s-none", "auto", 404, "session_not_found")
	refuse(permTestSID, "bogus", 400, "permission_mode_invalid")
	tracked := true
	if _, err := a.sessions.SetRuntimeOptions(permTestSID, wire.RuntimeOptions{Source: "user_switch", At: a.sessions.now(), PermissionLive: "manual", PermissionTracked: &tracked}); err != nil {
		t.Fatal(err)
	}
	refuse(permTestSID, "manual", 409, "permission_unchanged")
	conn.sessionResumeModeV2Cap = false
	refuse(permTestSID, "auto", 409, "machine_outdated")
	conn.sessionResumeModeV2Cap = true
	if v := view(); !v.Available || v.Approved != "manual" {
		t.Fatalf("view = %+v", v)
	}

	// 换模型还排着时不能换权限。
	startPermissionTurn(t, a)
	code, model := modelSwitch()
	if code != http.StatusOK {
		t.Fatalf("model switch = %d %+v", code, model)
	}
	refuse(permTestSID, "auto", 409, "switch_in_progress")
	if err := a.switchSessionPermission(t.Context(), permTestOwner, permTestSID, "auto"); err == nil || err.Error() != "switch_in_progress" {
		t.Fatalf("secret card over a queued model switch = %v", err)
	}
	if _, err := a.cancelSessionSwitch(permTestOwner, permTestSID, model.Request.RequestID); err != nil {
		t.Fatal(err)
	}

	// 「现在就换」先要确认会打断什么。
	a.sessions.SetBackgroundShells(permTestSID, 2)
	session, _ := a.sessions.Get(permTestSID)
	written, err := a.deliveries.create(t.Context(), sessionDelivery{Owner: permTestOwner, SessionID: permTestSID, DeliveryID: "queued-in-agent", Text: "next", Source: "web"})
	if err != nil {
		t.Fatal(err)
	}
	written.Generation, written.Outcome, written.Reason = session.PhaseGeneration, wire.DeliverWritten, "native_queued"
	if err := a.deliveries.update(t.Context(), written); err != nil {
		t.Fatal(err)
	}
	code, got := request(permTestSID, "auto", "now", "interrupt")
	want := []permissionNeed{{Kind: "interrupt"}, {Kind: "background", Count: 2}, {Kind: "queued", Count: 1}}
	if code != http.StatusConflict || got.Error != "acknowledgement_required" || len(got.Needs) != len(want) || got.Needs[0] != want[0] || got.Needs[1] != want[1] || got.Needs[2] != want[2] {
		t.Fatalf("needs = %d %+v", code, got)
	}

	// 排队、改目标、重复提请都是同一个编号；占着位时换模型与密钥卡都进不来。
	_, first := request(permTestSID, "auto", "after_turn")
	_, again := request(permTestSID, "auto", "after_turn")
	_, changed := request(permTestSID, "acceptEdits", "after_turn")
	if first.Request.State != wire.PermissionRequestQueued || first.Merged || !again.Merged || !changed.Merged ||
		again.Request.RequestID != first.Request.RequestID || changed.Request.RequestID != first.Request.RequestID || len(*launched) != 0 {
		t.Fatalf("queued = %+v / %+v / %+v", first, again, changed)
	}
	if v := view(); !v.Available || v.Pending == nil || v.Pending.Mode != "acceptEdits" || a.isPermissionSwitching(permTestSID) || a.permissionSwitchView(permTestSID) != nil {
		t.Fatalf("queued view = %+v", v)
	}
	if code, got := modelSwitch(); code != http.StatusConflict || got.Error != "switch_in_progress" {
		t.Fatalf("model switch during permission request = %d %+v", code, got)
	}
	if err := a.switchSessionPermission(t.Context(), permTestOwner, permTestSID, "auto"); err == nil || err.Error() != "switch_in_progress" {
		t.Fatalf("secret card during permission request = %v", err)
	}

	// 两个写入函数互不覆盖。
	if slot, record := persistedSwitchSnapshot(t, a); slot == nil || slot.Last == nil || record == nil || record.Pending == nil {
		t.Fatalf("permission write dropped the model slot: %+v %+v", slot, record)
	}
	if err := a.sessions.SetSwitchSlot(permTestSID, &switchSlot{}); err != nil {
		t.Fatal(err)
	}
	if _, record := persistedSwitchSnapshot(t, a); record == nil || record.Pending == nil {
		t.Fatalf("slot write dropped the permission record: %+v", record)
	}

	// 服务端重启后占位按 pending 重建。
	a.permissionSwitching = nil
	a.restorePermissionSwitches()
	if code, got := modelSwitch(); code != http.StatusConflict || got.Error != "switch_in_progress" {
		t.Fatalf("model switch after restart = %d %+v", code, got)
	}

	// 确认齐了就开始换，启动接缝只走一次。
	code, now := request(permTestSID, "auto", "now", "interrupt", "background", "queued")
	_, repeat := request(permTestSID, "auto", "now", "interrupt", "background", "queued")
	if code != http.StatusOK || now.Request.State != wire.PermissionRequestApplying || now.Request.RequestID != first.Request.RequestID ||
		!repeat.Merged || len(*launched) != 1 || (*launched)[0] != first.Request.RequestID {
		t.Fatalf("now = %d %+v / %+v / %v", code, now, repeat, *launched)
	}
	refuse(permTestSID, "acceptEdits", 409, "switch_in_progress")
	if code, got := permissionPost(t, a, owner, permTestSID+"/permission-switch/"+now.Request.RequestID+"/cancel", nil); code != http.StatusConflict || got.Error != "switch_in_progress" {
		t.Fatalf("cancel while applying = %d %+v", code, got)
	}
	if frames := collectDaemonFrames(conn); len(frames) != 0 {
		for _, f := range frames {
			if f.Type == wire.TypeSessionKill || f.Type == wire.TypeSessionResume {
				t.Fatalf("request path sent %s", f.Type)
			}
		}
	}

	// 明确选的原生默认和「没指定」不是一档：提请默认照样受理，请求里记下原来是哪一种。
	a, _, _ = newPermissionRequestFixture(t)
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "s-native", MachineID: permTestMachine, StartedBy: permTestOwner, Agent: "claude", Vendor: "claude-code",
		Workspace: "~/work", TUI: true, PermissionMode: "default", RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceStartup, At: a.sessions.now(), PermissionSource: wire.RuntimePermissionMachine}})
	if _, err := a.sessions.SetRuntimeOptions("s-native", wire.RuntimeOptions{Source: "user_switch", At: a.sessions.now(), PermissionLive: "default", PermissionTracked: &tracked}); err != nil {
		t.Fatal(err)
	}
	code, native := request("s-native", "default", "after_turn")
	if session, _ := a.sessions.Get("s-native"); code != http.StatusOK || native.Request.From != "default" || !session.PermissionRecord.Pending.FromNative {
		t.Fatalf("native default → %d %+v", code, native)
	}

	// 已在目标档位：密钥卡什么都不做，不停对话；用户正把它换去别的档位时仍回换档进行中。
	a, conn, _ = newPermissionRequestFixture(t)
	mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: "s-auto", MachineID: permTestMachine, StartedBy: permTestOwner, Agent: "claude", Vendor: "claude-code",
		Workspace: "~/work", TUI: true, PermissionMode: "auto"})
	if err := a.switchSessionPermission(t.Context(), permTestOwner, "s-auto", "auto"); !errors.Is(err, ext.ErrPermissionAlreadySet) {
		t.Fatalf("switch to the current mode = %v", err)
	}
	for _, f := range collectDaemonFrames(conn) {
		if f.Type == wire.TypeSessionKill {
			t.Fatal("switch to the current mode stopped the session")
		}
	}
	if session, _ := a.sessions.Get("s-auto"); session.PermissionRecord != nil && session.PermissionRecord.Pending != nil || a.permissionSwitchOf("s-auto") != nil {
		t.Fatalf("refused switch left a record: %+v", session.PermissionRecord)
	}
	request("s-auto", "acceptEdits", "after_turn")
	if err := a.switchSessionPermission(t.Context(), permTestOwner, "s-auto", "auto"); err == nil || err.Error() != "switch_in_progress" {
		t.Fatalf("secret card while the user is switching away = %v", err)
	}

	// 密钥卡正在换时，换权限进不来。
	a, _, _ = newPermissionRequestFixture(t)
	fakeSwitchDeadlines(a)
	if err := a.switchSessionPermission(t.Context(), permTestOwner, permTestSID, "auto"); err != nil {
		t.Fatal(err)
	}
	refuse(permTestSID, "acceptEdits", 409, "switch_in_progress")
}

// 用户在终端里换了权限档，对话结束后点继续：按最后那一档起，显示也是那一档；超出这台电脑设的档就按原来的起。
func TestContinueUsesLastChosenPermission(t *testing.T) {
	for _, tc := range []struct {
		name, machine, startedBy, live string
		tracked                        bool
		want                           wire.PermissionMode
	}{
		{"电脑没设档", "", permTestOwner, "auto", true, "auto"},
		{"电脑设的档更宽", "bypassPermissions", permTestOwner, "auto", true, "auto"},
		{"超出电脑设的档", "manual", permTestOwner, "auto", true, ""},
		{"超出没设档时的上限", "", permTestOwner, "bypassPermissions", true, ""},
		{"换成更严的档", "manual", permTestOwner, "plan", true, "plan"},
		{"别人开的对话不放宽", "", "guest", "auto", true, ""},
		{"认不出现在的档", "", permTestOwner, "", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestApp()
			scope := MachineScope{}
			if tc.machine != "" {
				scope.AgentPermissions = map[string]string{"claude": tc.machine}
			}
			conn := seedOwnedMachineScoped(a, permTestOwner, permTestMachine, scope)
			conn.sessionResumeModeCap, conn.sessionResumeModeV2Cap = true, true
			a.registry.ApplyReportedAgents(permTestMachine, []AgentInfo{{Name: "claude", Vendor: "claude-code", Installed: true,
				Caps: &wire.AgentCaps{Resume: true, PermissionModes: []string{"acceptEdits", "auto", "bypassPermissions", "manual", "plan"}}}}, scope)
			mustStartLegacySessionFixture(a.sessions, wire.SessionStarted{SessionID: permTestSID, MachineID: permTestMachine, StartedBy: tc.startedBy,
				Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: "manual"})
			// 之前在网页上换成过 manual，续接后不能还显示它。
			if err := a.sessions.SetPermissionRecord(permTestSID, &permissionRecord{Approved: "manual"}); err != nil {
				t.Fatal(err)
			}
			a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionRuntimeOptions, wire.SessionRuntimeOptions{SessionID: permTestSID,
				Options: wire.RuntimeOptions{Source: wire.RuntimeSourceUserSwitch, At: a.sessions.now(), PermissionLive: tc.live, PermissionTracked: &tc.tracked}}))
			if _, _, err := a.sessions.DoneDurable(permTestSID, "closed", true); err != nil {
				t.Fatal(err)
			}
			if code := a.reopenSessionAs(t.Context(), permTestOwner, permTestSID, "", ""); code != "" {
				t.Fatalf("reopen: %s", code)
			}
			var resume wire.SessionResume
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil {
				t.Fatal(err)
			}
			if resume.PermissionMode != tc.want || resume.PermissionResolve != (tc.want != "") {
				t.Fatalf("续接的档 = %q resolve=%v，应为 %q", resume.PermissionMode, resume.PermissionResolve, tc.want)
			}
			if tc.want == "" {
				return
			}
			approved := func(step string, want wire.PermissionMode) {
				t.Helper()
				if r := mustGetContinueSession(t, a, permTestSID).PermissionRecord; r == nil || r.Approved != want {
					t.Fatalf("%s后批准的档 = %+v，应为 %q", step, r, want)
				}
			}
			approved("只发出续接", "manual")
			// 这次没起来：批准的档不动；再点一次继续，仍按最后那一档起。
			a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionError, wire.SessionError{SessionID: permTestSID, RunID: resume.RunID, Code: "resume_failed"}))
			approved("续接失败", "manual")
			if code := a.reopenSessionAs(t.Context(), permTestOwner, permTestSID, "", ""); code != "" {
				t.Fatalf("reopen again: %s", code)
			}
			if err := receiveResumeFixtureFrame(t, conn, wire.TypeSessionResume).Decode(&resume); err != nil || resume.PermissionMode != tc.want {
				t.Fatalf("再次续接的档 = %q（%v），应为 %q", resume.PermissionMode, err, tc.want)
			}
			a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{SessionID: permTestSID, RunID: resume.RunID, AwaitReady: true,
				MachineID: permTestMachine, StartedBy: tc.startedBy, Agent: "claude", Vendor: "claude-code", Workspace: "~/work", TUI: true, PermissionMode: string(tc.want),
				RuntimeOptions: &wire.RuntimeOptions{Source: wire.RuntimeSourceUserSwitch, At: a.sessions.now(), Permission: string(tc.want), PermissionSource: wire.RuntimePermissionMachine}}))
			approved("只登记、还没起好", "manual")
			a.handleDaemonFrame(permTestMachine, mustFrame(t, wire.TypeSessionReady, wire.SessionReady{SessionID: permTestSID, RunID: resume.RunID}))
			approved("续接成功", tc.want)
			if v := a.decorateSessionView(nil, mustGetContinueSession(t, a, permTestSID)).PermissionControl; v == nil || v.Approved != string(tc.want) {
				t.Fatalf("续接后显示的档 = %+v，应为 %q", v, tc.want)
			}
		})
	}
}
