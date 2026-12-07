package relay

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestModelStopReadbackAcrossPhaseAndTools(t *testing.T) {
	const owner, machine, vendor = "user-" + stagedCoreUser, "M1", "claude-code"
	now := time.Now().UTC().Truncate(time.Second)
	next, later := now.Add(time.Hour), now.Add(2*time.Hour)
	for _, tc := range []struct {
		name, code, limit, resumeAt string
		windows                     []wire.AgentQuotaWindow
	}{
		{name: "login", code: wire.ModelStopCodeLogin},
		{name: "immediate", code: wire.ModelStopCodeLogin},
		{name: "usage", code: wire.ModelStopCodeQuota, limit: "usage", resumeAt: later.Format(time.RFC3339), windows: []wire.AgentQuotaWindow{
			{UsedPercent: 100, ResetsAt: next.Unix()}, {UsedPercent: 100, ResetsAt: later.Unix()},
		}},
		{name: "rate", code: wire.ModelStopCodeQuota, limit: "rate", windows: []wire.AgentQuotaWindow{{UsedPercent: 40, ResetsAt: next.Unix()}}},
		{name: "usage-unknown-reset", code: wire.ModelStopCodeQuota, limit: "usage", windows: []wire.AgentQuotaWindow{{UsedPercent: 100}}},
		{name: "transient", code: wire.ModelStopCodeStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newStagedCoreEnv(t)
			a, sid := e.app, e.sid
			e.dc.quotaCap = true
			clock := now
			a.modelStopRuntime.now = func() time.Time { return clock }
			if len(tc.windows) != 0 {
				a.actionQuotaReqs.store(actionQuotaKey{owner: owner, machineID: machine, agent: "claude", vendor: vendor}, wire.AgentQuotaResponse{
					Status: wire.AgentQuotaStatusOK, FetchedAtMs: now.UnixMilli(), Buckets: []wire.AgentQuotaBucket{{ID: "primary", Windows: tc.windows}},
				})
			}
			snapshotStop := func(app *App) *wire.ModelStopView {
				t.Helper()
				conn := fakeWebConn(owner, false)
				app.pushSnapshots(conn)
				for _, f := range collectDaemonFrames(conn) {
					if f.Type == wire.TypeFleetSnapshot {
						var snap fleetSnapshot
						if err := f.Decode(&snap); err != nil {
							t.Fatal(err)
						}
						for _, s := range snap.Sessions {
							if s.ID == sid {
								return s.ModelStop
							}
						}
					}
				}
				t.Fatal("首连机群快照缺少会话")
				return nil
			}
			stage := func(id string) {
				t.Helper()
				if code, out := e.call(http.MethodPost, "", map[string]any{"id": id, "text": "queued " + id}); code != http.StatusAccepted || string(out["result"]) != `"staged"` {
					t.Fatalf("暂存 %s 失败：%d %v", id, code, out)
				}
			}
			assertDelivered := func(id string) {
				t.Helper()
				if _, ok := e.delivery(id); !ok {
					t.Fatalf("未转入送达：%s", id)
				}
			}
			class := wire.ModelStopClassGeneral
			if tc.name == "transient" {
				class = wire.ModelStopClassTransient
			} else {
				stage("head")
				stage("tail")
			}
			stop := &wire.ModelStop{Class: class, Code: tc.code, Vendor: vendor, At: now.Format(time.RFC3339)}
			a.handleDaemonFrame(machine, mustFrame(t, wire.TypeTurnDone, wire.TurnDone{SessionID: sid, Generation: e.gen, Code: "completed", ModelStop: stop}))
			view := snapshotStop(a)
			if view == nil || view.Vendor != vendor || view.Class != class || view.Code != tc.code || view.Limit != tc.limit || view.ResumeAt != tc.resumeAt || view.Breaker != nil {
				t.Fatalf("首连快照未读回正确的停下原因与额度：%+v", view)
			}
			for _, method := range []string{sessiontools.Get, sessiontools.List} {
				args := json.RawMessage(`{}`)
				if method == sessiontools.Get {
					args = json.RawMessage(`{"sessionId":"s1"}`)
				}
				result, err := a.sessionToolRead(t.Context(), owner, method, args)
				if err != nil {
					t.Fatal(err)
				}
				var decoded struct {
					ModelStop *wire.ModelStopView
					Sessions  []struct{ ModelStop *wire.ModelStopView }
				}
				raw, err := json.Marshal(result)
				if err != nil || json.Unmarshal(raw, &decoded) != nil {
					t.Fatalf("%s 结果解不开：%s (%v)", method, raw, err)
				}
				view := decoded.ModelStop
				if method == sessiontools.List && len(decoded.Sessions) == 1 {
					view = decoded.Sessions[0].ModelStop
				}
				if view == nil || view.Class != class || view.Code != tc.code || view.ResumeAt != tc.resumeAt || method == sessiontools.Get && view.Limit != tc.limit {
					t.Fatalf("%s 的停下原因与快照不一致：%s", method, raw)
				}
			}
			if tc.name != "transient" && tc.name != "rate" {
				if ids := e.ids(); len(ids) != 2 || ids[0] != "head" {
					t.Fatalf("停下后暂存队列应保留且不出队，得到 %v", ids)
				}
				e.noDelivery("head")
			}
			switch tc.name {
			case "immediate":
				if code, out := e.call(http.MethodPost, "/tail/send", map[string]any{"rev": e.rev}); code != http.StatusOK || string(out["sent"]) != `"tail"` {
					t.Fatalf("暂停时立即发送失败：%d %v", code, out)
				}
				assertDelivered("tail")
				e.noDelivery("head")
				return
			case "login":
				at := now.Add(time.Second).Format(time.RFC3339)
				signal := mustFrame(t, wire.TypeSessionModelSignal, wire.SessionModelSignal{SessionID: sid, Vendor: vendor, Signal: wire.ModelSignalLoginOK, At: at})
				a.handleDaemonFrame(machine, signal)
				if view := snapshotStop(a); view == nil || view.RecoveredAt != at {
					t.Fatalf("登录恢复应进快照：%+v", view)
				}
				assertDelivered("head")
				a.handleDaemonFrame(machine, signal)
				e.noDelivery("tail")
			case "rate":
				assertDelivered("head")
			case "usage":
				if !a.sessions.Suspend(sid, "") {
					t.Fatal("无法模拟 daemon 重连前的挂起")
				}
				clock = later.Add(time.Second)
				if _, err := a.runModelStops(t.Context()); err != nil {
					t.Fatal(err)
				}
				e.noDelivery("head")
				if _, ok := a.sessions.Resume(sid); !ok {
					t.Fatal("无法模拟 daemon 重连")
				}
				clock = clock.Add(time.Minute)
				if _, err := a.runModelStops(t.Context()); err != nil {
					t.Fatal(err)
				}
				assertDelivered("head")
				e.noDelivery("tail")
				restarted := newTestApp()
				seedOwnedMachine(restarted, owner, machine, "")
				restarted.modelStops, restarted.staged, restarted.deliveries = a.modelStops, a.staged, a.deliveries
				restarted.sessions = NewSessionStore(200, a.sessions.repo)
				if err := restarted.sessions.Hydrate(); err != nil {
					t.Fatal(err)
				}
				restarted.modelStopRuntime.now = a.modelStopRuntime.now
				restarted.restoreModelStops(t.Context())
				if view := snapshotStop(restarted); view == nil || view.ResumeAt != tc.resumeAt {
					t.Fatalf("重启应恢复预计时刻：%+v", view)
				}
				if _, err := restarted.runModelStops(t.Context()); err != nil {
					t.Fatal(err)
				}
				e.noDelivery("tail")
			}
			e.turnStarts()
			if view := snapshotStop(a); (view == nil) != (tc.name == "transient") {
				t.Fatalf("手动开轮后的停下原因：%+v", view)
			}
			if tc.name == "login" {
				e.turnDone("cancelled")
				if view := snapshotStop(a); view == nil || view.Code != tc.code {
					t.Fatalf("取消不应清掉登录状态：%+v", view)
				}
				e.turnStarts()
			}
			e.turnDone("completed")
			if view := snapshotStop(a); view != nil {
				t.Fatalf("后续成功应清掉停下原因：%+v", view)
			}
			events, err := a.agentEvents.ListAgentEvents(t.Context(), owner, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, event := range events {
				if event.Kind == sessiontools.EventSessionStalledByModel && event.SessionID == sid {
					var view wire.ModelStopView
					if json.Unmarshal(event.Payload, &view) != nil || view.Vendor != vendor || view.Code != tc.code || view.Limit != tc.limit || view.ResumeAt != tc.resumeAt {
						t.Fatalf("成员动态与停下原因不一致：%s", event.Payload)
					}
					count++
				}
			}
			if count != 1 {
				t.Fatalf("应只有一条停下事件，得到 %d 条", count)
			}
		})
	}
}
