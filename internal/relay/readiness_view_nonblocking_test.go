package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type blockingInvalidateReadinessStore struct {
	ext.AgentReadinessStore
	entered, release chan struct{}
	once             sync.Once
}

func (s *blockingInvalidateReadinessStore) Invalidate(ctx context.Context, machine, agent string) error {
	err := s.AgentReadinessStore.Invalidate(ctx, machine, agent)
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return err
}

// 防：机群快照在 daemon 读循环里同步组装，组装时为 DeepSeek 会话判「能不能换模型」若现场核实，
// 就会在读循环里等那台机器回话——回话正要经同样被卡住的读循环送回来，所有机器一起收不到 pong、
// 60 秒后整体掉线（2026-11-07 生产：核实结果每 10 分钟过期一次，机群每 10 分钟整体断一次）。
// 走真入口 broadcastFleet：核实结果已过期、目标机器永远不回话，快照仍要立刻发出、
// 用旧清单判出「能换模型」，同时后台真的向那台机器发起了一次核实。
func TestFleetBroadcastNeverWaitsOnExpiredDeepSeekReadiness(t *testing.T) {
	app := newTestApp()
	const owner, machine, sid = "alice", "PC-DS", "s_ds_1"
	yes := true
	// 稳态：账号的密钥状态早已核过（首次核出时 relay 会把这个账号名下的核实结果作废重核，那是另一件事）。
	_ = app.agentKeys.Recheck(context.Background(), owner, true)
	dc := seedOwnedMachine(app, owner, machine, "")
	app.registry.Connect(machine, "host-"+machine, "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
	dc.dshACPCap = true
	dc.switchModelCap = true
	expired := time.Now().Add(-time.Minute).UnixMilli()
	if err := app.agentReadiness.store.Put(context.Background(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_old", MachineID: machine, Agent: "deepseek", Ready: true,
		CheckedAt: expired - wire.AgentReadinessTTLMillis, ExpiresAt: expired, Items: []wire.ReadinessItem{},
		Catalog: &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: "deepseek-v4"}, Models: []wire.ReadinessModel{{ID: "deepseek-v4", Efforts: []string{}}}},
	}); err != nil {
		t.Fatal(err)
	}
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: sid, MachineID: machine, Agent: "deepseek", Vendor: "deepseek-harness", Workspace: "~/work", Transport: wire.SessionTransportACP,
	})
	web := fakeWebConn(owner, false)
	app.hub.addWeb(web)
	drain(dc)

	done := make(chan struct{})
	go func() { app.broadcastFleet(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("机群快照卡在等 DeepSeek 核实回话上：daemon 读循环会被拖到 pong 超时")
	}

	var view *Session
	snapshotDeadline := time.After(2 * time.Second)
	for view == nil {
		select {
		case m := <-web.send:
			var snap fleetSnapshot
			if m.json.Type != wire.TypeFleetSnapshot || m.json.Decode(&snap) != nil {
				continue
			}
			for i := range snap.Sessions {
				if snap.Sessions[i].ID == sid {
					view = &snap.Sessions[i]
				}
			}
		case <-snapshotDeadline:
			t.Fatal("等待包含 DeepSeek 会话及其模型切换状态的机群快照超时")
		}
	}
	if view == nil || view.SwitchModel == nil || !view.SwitchModel.Available {
		t.Fatalf("过期的核实结果仍是最近的事实，快照应据它判出能换模型：%+v", view)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	app.agentReadiness.store = &blockingInvalidateReadinessStore{
		AgentReadinessStore: app.agentReadiness.store,
		entered:             entered,
		release:             release,
	}
	invalidated := make(chan struct{})
	go func() { app.invalidateReadiness(machine); close(invalidated) }()
	srvTestWait(t, entered, time.Second, "invalidateReadiness did not reach its write segment")
	drain(web)
	broadcastDone := make(chan struct{})
	go func() { app.broadcastFleetNow(); close(broadcastDone) }()
	srvTestWait(t, broadcastDone, 300*time.Millisecond, "broadcast waited on the readiness write segment")
	available := false
	for _, frame := range collectDaemonFrames(web) {
		var snap fleetSnapshot
		if frame.Type == wire.TypeFleetSnapshot && frame.Decode(&snap) == nil {
			for _, session := range snap.Sessions {
				if session.ID == sid && session.SwitchModel != nil && session.SwitchModel.Available {
					available = true
				}
			}
		}
	}
	if !available {
		t.Fatal("broadcast during invalidation lost the pre-write readiness result")
	}
	unblock()
	srvTestWait(t, invalidated, time.Second, "invalidateReadiness did not finish after release")
	deadline := time.After(3 * time.Second)
waitForRefresh:
	for {
		select {
		case m := <-dc.send:
			if m.json.Type == wire.TypeAgentReadinessCheck {
				break waitForRefresh
			}
		case <-deadline:
			t.Fatal("结果已过期却没有在后台向那台机器发起核实：清单会一直停在旧的")
		}
	}
	if err := app.agentReadiness.store.Invalidate(t.Context(), machine, "deepseek"); err != nil {
		t.Fatal(err)
	}
	dc.acpSwitchCap = true
	if _, err := app.sessions.SetRuntimeOptions(sid, wire.RuntimeOptions{
		Source: wire.RuntimeSourceObserved, At: time.Now(),
		Model: "deepseek-v4", Choices: &wire.RuntimeChoices{Models: []wire.RuntimeChoice{{Value: "deepseek-v4"}}},
	}); err != nil {
		t.Fatal(err)
	}
	dc.acpSwitchCap = false
	session, _ := app.sessions.Get(sid)
	if view := app.decorateSessionSwitch(nil, session); view.SwitchModel == nil || view.SwitchModel.Available {
		t.Fatalf("legacy DSH daemon must still need a readable catalogue: %+v", view.SwitchModel)
	}
	dc.acpSwitchCap = true
	drain(web)
	app.broadcastFleetNow()
	for _, frame := range collectDaemonFrames(web) {
		var snap fleetSnapshot
		if frame.Type == wire.TypeFleetSnapshot && frame.Decode(&snap) == nil {
			for _, session := range snap.Sessions {
				if session.ID == sid && session.SwitchModel != nil && session.SwitchModel.Available {
					return
				}
			}
		}
	}
	t.Fatal("DSH session choices should keep switching available after the readiness catalogue is lost")
}

// 防：打开新对话读就绪结果时要等电脑现场检查完，电脑一忙就半分钟开不了对话。
// 读（GET）立刻给最近一次结果、过期的只在后台补查一次，没有结果就直说；重新检查（POST）仍要等电脑回话。
func TestReadinessGetReturnsLatestResultWithoutWaiting(t *testing.T) {
	app := newTestApp()
	const owner, machine = "user-alice", "PC-SLOW"
	yes := true
	useTestWebAuthn(app, stubWebAuthn{})
	_ = app.agentKeys.Recheck(t.Context(), owner, true)
	dc := seedOwnedMachine(app, owner, machine, "")
	app.registry.Connect(machine, "host-"+machine, "~/work", []AgentInfo{{Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes}}, MachineScope{})
	expired := time.Now().Add(-time.Minute).UnixMilli()
	if err := app.agentReadiness.store.Put(t.Context(), wire.AgentReadiness{
		Version: 1, CheckID: "rd_old", MachineID: machine, Agent: "deepseek", Ready: true,
		CheckedAt: expired - wire.AgentReadinessTTLMillis, ExpiresAt: expired, Items: []wire.ReadinessItem{},
	}); err != nil {
		t.Fatal(err)
	}
	drain(dc)
	router := gin.New()
	app.RegisterRoutes(router)
	request := func(method string, wait time.Duration) (int, wire.AgentReadiness) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		req := httptest.NewRequest(method, "/v1/machines/"+machine+"/agents/deepseek/readiness", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer alice")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		var result wire.AgentReadiness
		_ = json.Unmarshal(res.Body.Bytes(), &result)
		return res.Code, result
	}
	// 电脑收到的下一次检查；回话由用例决定什么时候给。
	nextCheck := func() string {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case m := <-dc.send:
				var check wire.AgentReadinessCheck
				if m.json.Type == wire.TypeAgentReadinessCheck && m.json.Decode(&check) == nil {
					return check.CheckID
				}
			case <-deadline:
				t.Fatal("the computer was never asked to check")
			}
		}
	}
	reply := func(checkID string) {
		result := readinessInitial(machine, "deepseek")
		result.CheckID = checkID
		app.handleReadinessResponse(machine, mustFrame(t, wire.TypeAgentReadiness, result))
	}

	for range 2 {
		if code, got := request(http.MethodGet, 2*time.Second); code != http.StatusOK || got.CheckID != "rd_old" || got.ExpiresAt != expired {
			t.Fatalf("GET should return the expired result as is: %d %+v", code, got)
		}
	}
	refreshed := nextCheck()
	reply(refreshed)
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, got := request(http.MethodGet, 2*time.Second); got.CheckID == refreshed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the background check never replaced the expired result")
		}
	}
	for _, frame := range collectDaemonFrames(dc) {
		if frame.Type == wire.TypeAgentReadinessCheck {
			t.Fatal("one expired result started more than one background check")
		}
	}

	type outcome struct {
		code   int
		result wire.AgentReadiness
	}
	posted := make(chan outcome, 1)
	go func() {
		code, result := request(http.MethodPost, 5*time.Second)
		posted <- outcome{code, result}
	}()
	live := nextCheck()
	reply(live)
	if got := <-posted; got.code != http.StatusOK || got.result.CheckID != live {
		t.Fatalf("POST must return this live check, not the stored result: %d %+v", got.code, got.result)
	}

	app.invalidateReadiness(machine)
	if code, _ := request(http.MethodGet, 2*time.Second); code != http.StatusNoContent {
		t.Fatalf("GET without a usable result: %d", code)
	}
}
