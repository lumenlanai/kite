package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// ============================================================================
// 会话/归档多租户隔离红线测试：分享 scope 收窄须**下沉到会话粒度**——
// grantee 命中机器 grant 但只能看/驱动 grant 的 workspace/agent 内会话，不得越 grant 读写该机
// 任意会话（实时层越权根因）。整机分享（grant 空 scope）协作零回归。
//
// 复用 authz_test.go 的 fakeDaemonConn/daemonGotFrame/drain、binary_transport_test.go 的
// fakeWebConn/reassembleWeb、app_test.go 的 mustFrame/newTestApp、enroll_test.go 的 newEnrollApp。
// ============================================================================

// seedSharedMachine 造一台 owner 拥有 + 在线的机器，给 grantee 一枚 active grant（scope=grantScope），
// 并挂一条**真** fakeDaemonConn（供路由断言）。返回该 daemon 连接。
func seedSharedMachine(app *App, owner, grantee, machineID string, ownerScope, grantScope MachineScope) *wsConn {
	app.authn.Issue(machineID, ownerScope)
	app.authn.BindOwner(machineID, owner)
	app.registry.Connect(machineID, "host-"+machineID, "/home/a",
		[]AgentInfo{{Name: "claude", Installed: true, State: AgentIdle}}, ownerScope)
	_ = app.shares.SaveGrant(context.Background(), ShareGrant{
		ID:             "shr_" + machineID + "_" + grantee,
		MachineID:      machineID,
		SharerAccount:  owner,
		GranteeAccount: grantee,
		GranteePhone:   "13900008888",
		Scope:          grantScope,
		Status:         ShareStatusActive,
	})
	dc := fakeDaemonConn()
	if prev := app.hub.addDaemon(machineID, dc); prev != nil {
		prev.close()
	}
	return dc
}

// startSession 直接在 store 层登记一条会话（模拟 daemon 回流 session.started）。
func startSession(app *App, sessionID, machineID, agent, workspace, startedBy string) {
	mustStartSessionFixture(app.sessions, wire.SessionStarted{
		SessionID: sessionID, MachineID: machineID, Agent: agent, Vendor: "claude-code",
		Workspace: workspace, StartedBy: startedBy,
	})
}

// ── AC-5：JSON 直播越权拒 —— broadcastSessionEvent 只达 grant 内会话 ──
func TestBroadcastSessionEventGranteeScope(t *testing.T) {
	app := newTestApp()
	seedSharedMachine(app, "alice", "bob", "M1",
		MachineScope{}, MachineScope{Workspaces: []string{"/home/a/proj"}})
	startSession(app, "sIn", "M1", "claude", "/home/a/proj/x", "alice")
	startSession(app, "sOut", "M1", "claude", "/home/a/secret", "alice")

	router := coreLifecycleRouter(app, Identity{Actor: "bob", Kind: credentialWeb})
	response := lifecycleRequest(router, http.MethodGet, "/v1/fleet", nil)
	var fleet fleetSnapshot
	if err := json.Unmarshal(response.Body.Bytes(), &fleet); err != nil || response.Code != http.StatusOK || len(fleet.Machines) != 1 {
		t.Fatalf("grantee fleet: HTTP %d, machines=%d, decode=%v", response.Code, len(fleet.Machines), err)
	}
	shared := fleet.Machines[0]
	if shared.ID != "M1" || shared.SharedFrom == nil || !slices.Equal(shared.Workspaces, []string{"/home/a/proj"}) {
		t.Fatalf("grantee projection: id=%s shared=%v workspaces=%v", shared.ID, shared.SharedFrom, shared.Workspaces)
	}

	webAlice := fakeWebConn("alice", false)
	webBob := fakeWebConn("bob", false)
	app.hub.addWeb(webAlice)
	app.hub.addWeb(webBob)

	// grant 外会话 sOut 产事件 → bob 收不到、alice 收到。
	app.streamToWeb("sOut", wire.TypeTurnDelta, wire.TurnDelta{SessionID: "sOut", Text: "secret-out"})
	if drainHasText(webBob, "secret-out") {
		t.Error("[AC-5] grantee 不应收到 grant 外会话 sOut 的 JSON 直播（越权读）")
	}
	if !drainHasText(webAlice, "secret-out") {
		t.Error("[AC-5] owner 应收到自机会话 sOut 的直播")
	}

	// grant 内会话 sIn 产事件 → bob 收到。
	app.streamToWeb("sIn", wire.TypeTurnDelta, wire.TurnDelta{SessionID: "sIn", Text: "shared-in"})
	if !drainHasText(webBob, "shared-in") {
		t.Error("[AC-5] grantee 应收到 grant 内会话 sIn 的直播（协作不回归）")
	}

	if !app.registry.setCloudServerProjection("M1", "srv_owner_only", "") {
		t.Fatal("cloud-host projection was not applied")
	}
	for _, check := range []struct{ actor, serverID string }{{"alice", "srv_owner_only"}, {"bob", ""}} {
		snapshot := app.buildFleetSnapshotFor(check.actor)
		found := false
		for _, machine := range snapshot.Machines {
			if machine.ID != "M1" {
				continue
			}
			found = true
			if machine.DeviceKind != "cloud_host" || machine.ServerID != check.serverID {
				t.Fatalf("%s cloud-host view: kind=%s server=%s", check.actor, machine.DeviceKind, machine.ServerID)
			}
		}
		if !found {
			t.Fatalf("%s cloud-host view missing", check.actor)
		}
	}

	t.Run("Windows 路径", func(t *testing.T) { // KZ2 v3  P1：大小写与分隔符不同也算同一目录，前缀相同的兄弟目录不算
		seedSharedMachine(app, "alice", "bob", "W1", MachineScope{}, MachineScope{Workspaces: []string{`C:\Users\A\Proj`}})
		startSession(app, "wIn", "W1", "opencode", `c:/users/a/PROJ/x`, "alice")
		startSession(app, "wOut", "W1", "opencode", `C:\Users\A\Project2`, "alice")
		app.streamToWeb("wOut", wire.TypeTurnDelta, wire.TurnDelta{SessionID: "wOut", Text: "win-out"})
		out := drainHasText(webBob, "win-out")
		app.streamToWeb("wIn", wire.TypeTurnDelta, wire.TurnDelta{SessionID: "wIn", Text: "win-in"})
		if out || !drainHasText(webBob, "win-in") {
			t.Error("Windows 授权目录应不区分大小写与分隔符，且不放行前缀相同的兄弟目录")
		}
	})
}
