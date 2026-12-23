package relay

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

const permTestOwner, permTestMachine, permTestSID = "owner", "m-perm-req", "s-perm-req"

// newPermissionRequestFixture 装一台在线的新版电脑和一个以「manual」开的对话，入口打开。
func newPermissionRequestFixture(t *testing.T) (*App, *wsConn, *[]string) {
	t.Helper()
	permissionSwitchOpen.Store(true)
	t.Cleanup(func() { permissionSwitchOpen.Store(false) })
	a := newTestApp()
	a.cfg.DemoActors = []string{"demo"}
	launched := &[]string{}
	a.permissionLaunch = func(_, requestID string) { *launched = append(*launched, requestID) }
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
		return a.decorateSessionView(session).PermissionControl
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
	permissionSwitchOpen.Store(false)
	refuse(permTestSID, "auto", 409, "machine_outdated")
	if v := view(); v.Available || v.Approved != "manual" {
		t.Fatalf("closed view = %+v", v)
	}
	permissionSwitchOpen.Store(true)

	// 换模型还排着时不能换权限。
	startPermissionTurn(t, a)
	code, model := modelSwitch()
	if code != http.StatusOK {
		t.Fatalf("model switch = %d %+v", code, model)
	}
	refuse(permTestSID, "auto", 409, "switch_in_progress")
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

	// 密钥卡正在换时，换权限进不来。
	a, _, _ = newPermissionRequestFixture(t)
	fakeSwitchDeadlines(a)
	if err := a.switchSessionPermission(t.Context(), permTestOwner, permTestSID, "auto"); err != nil {
		t.Fatal(err)
	}
	refuse(permTestSID, "acceptEdits", 409, "switch_in_progress")
}
