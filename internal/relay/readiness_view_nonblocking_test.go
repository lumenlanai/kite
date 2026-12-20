package relay

import (
	"context"
	"sync"
	"testing"
	"time"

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
	go func() {
		app.invalidateReadiness(machine)
		close(invalidated)
	}()
	srvTestWait(t, entered, time.Second, "invalidateReadiness did not reach its write segment")
	drain(web)
	broadcastDone := make(chan struct{})
	go func() {
		app.broadcastFleetNow()
		close(broadcastDone)
	}()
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
