package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

const daemonCapabilityFixture = "../../web/src/test/fixtures/agentInfos.daemon.json"
const relayCapabilityFixture = "../../web/src/test/fixtures/fleetSnapshot.relay.json"

func openCapabilityDaemon(t *testing.T, app *App, machine string, agents []wire.AgentInfo, caps ...string) *wsConn {
	t.Helper()
	dialCapabilityDaemon(t, app, machine, agents, caps...)
	conn, _ := app.hub.DaemonConn(machine)
	return conn
}

func dialCapabilityDaemon(t *testing.T, app *App, machine string, agents []wire.AgentInfo, caps ...string) fleetFixtureDaemon {
	t.Helper()
	socket := openDaemonWS(t, app, machine)
	pong := make(chan struct{}, 1)
	socket.SetPongHandler(func(string) error {
		pong <- struct{}{}
		return nil
	})
	log := startDaemonFrameLog(socket)
	writeDaemonFrame(t, socket, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Agents: agents, Caps: caps}))
	log.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second)
	daemon := fleetFixtureDaemon{socket: socket, pong: pong}
	daemon.sync(t)
	return daemon
}

type fleetFixtureDaemon struct {
	socket *websocket.Conn
	pong   <-chan struct{}
}

// The daemon read loop handles the ping after every preceding application frame.
func (d fleetFixtureDaemon) sync(t *testing.T) {
	t.Helper()
	mcpCheck.NoError(t, d.socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)))
	select {
	case <-d.pong:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not reach the read loop")
	}
}

func fleetFrameOf(t *testing.T, app *App, actor string) json.RawMessage {
	t.Helper()
	web := fakeWebConn(actor, false)
	app.hub.addWeb(web)
	defer app.hub.removeWeb(web)
	app.broadcastFleetNow()
	for _, frame := range collectDaemonFrames(web) {
		if frame.Type == wire.TypeFleetSnapshot {
			return frame.Payload
		}
	}
	t.Fatal("no fleet.snapshot")
	return nil
}

func loadCapabilityFixture(t *testing.T) []wire.AgentInfo {
	t.Helper()
	raw, err := os.ReadFile(daemonCapabilityFixture)
	mcpCheck.NoError(t, err)
	var agents []wire.AgentInfo
	mcpCheck.NoError(t, json.Unmarshal(raw, &agents))
	mcpCheck.True(t, len(agents) > 0)
	return agents
}

func TestFleetCapabilityFixture(t *testing.T) {
	current, legacy := loadCapabilityFixture(t), loadCapabilityFixture(t)
	for i := range legacy {
		if legacy[i].Conversation != nil {
			legacy[i].Conversation.Features = nil
		}
	}
	app := newTestApp()
	app.registry.now = func() time.Time { return time.Unix(1760000000, 0).UTC() }
	app.agentKeys.now = app.registry.now
	// Resolve the owner's key status before either handshake can trigger a background check.
	mcpCheck.NoError(t, app.agentKeys.Recheck(t.Context(), "userA", true))
	openCapabilityDaemon(t, app, "fixture-current", current, "agent.conv.page.v1", "tty.model.v1")
	openCapabilityDaemon(t, app, "fixture-legacy", legacy)
	mcpCheck.NoError(t, app.shares.SaveGrant(t.Context(), ShareGrant{
		ID: "fixture-share", MachineID: "fixture-current", SharerAccount: "userA", GranteeAccount: "userB", Status: ShareStatusActive,
		Scope: MachineScope{Agents: []string{"claude", "codex", "opencode", "qwen-code"}},
	}))
	snapshots := map[string]json.RawMessage{"owner": fleetFrameOf(t, app, "userA"), "shared": fleetFrameOf(t, app, "userB")}
	payload, err := json.MarshalIndent(snapshots, "", "  ")
	mcpCheck.NoError(t, err)
	payload = append(payload, '\n')
	if update := flag.Lookup("update"); update != nil && update.Value.String() == "true" {
		mcpCheck.NoError(t, os.WriteFile(relayCapabilityFixture, payload, 0o644))
		return
	}
	want, err := os.ReadFile(relayCapabilityFixture)
	if err != nil || !bytes.Equal(payload, want) {
		encoded := base64.StdEncoding.EncodeToString(payload)
		for i := 0; i < len(encoded); i += 1000 {
			t.Logf("CAP_RELAY_FIXTURE %d %s", i, encoded[i:min(i+1000, len(encoded))])
		}
		t.Fatal("relay fixture differs from actual fleet snapshot")
	}
}

const fleetFramesFixture = "../../web/src/test/fixtures/fleetFrames.relay.json"

func openFleetFixture10(t *testing.T) (*App, fleetFixtureDaemon) {
	t.Helper()
	app := newTestApp()
	// Keep broadcasts synchronous so fixture assertions see exactly the frames
	// from the operation under test, including the real websocket heartbeat.
	app.fleetCoalescer = nil
	now := time.Unix(1760000000, 0).UTC()
	app.registry.now = func() time.Time { return now }
	app.agentKeys.now = app.registry.now
	app.sessions.now = app.registry.now
	mcpCheck.NoError(t, app.agentKeys.Recheck(t.Context(), "userA", true))

	var heartbeat fleetFixtureDaemon
	agents := loadCapabilityFixture(t)
	caps := []string{"agent.conv.page.v1", "tty.model.v1"}
	for i := range 10 {
		id := fmt.Sprintf("fleet-%02d", i)
		// The heartbeat test needs the client side of the first connection.
		if i == 0 {
			heartbeat = dialCapabilityDaemon(t, app, id, agents, caps...)
		} else {
			openCapabilityDaemon(t, app, id, agents, caps...)
		}
	}
	for i := range 20 {
		at := now.Add(time.Duration(max(0, i-5)) * time.Second)
		session := Session{
			ID: fmt.Sprintf("fleet-session-%02d", i), MachineID: fmt.Sprintf("fleet-%02d", i%10),
			Agent: "claude", Vendor: "claude-code", Workspace: "~/work", StartedBy: "userA",
			Phase: wire.PhaseReady, PhaseAt: at.UnixMilli(), Running: true, StartedAt: at, UpdatedAt: at,
		}
		mcpCheck.NoError(t, app.sessions.repo.SaveSession(session))
		app.sessions.mu.Lock()
		app.sessions.sessions[session.ID] = &session
		app.sessions.mu.Unlock()
	}
	return app, heartbeat
}

func openFleetFixtureWebs(t *testing.T, app *App) (legacy, split *wsConn) {
	t.Helper()
	legacy, split = fakeWebConn("userA", false), fakeWebConn("userA", false)
	split.fleetDelta, split.sessionPaging = true, true
	app.hub.addWeb(legacy)
	app.hub.addWeb(split)
	t.Cleanup(func() {
		app.hub.removeWeb(split)
		app.hub.removeWeb(legacy)
	})
	return legacy, split
}

func fleetFixtureFrameTypes(t *testing.T, frames []wire.Frame, want ...wire.Type) {
	t.Helper()
	got := make([]wire.Type, 0, len(frames))
	for _, f := range frames {
		got = append(got, f.Type)
	}
	mcpCheck.Equal(t, want, got)
}

func TestFleetFrameSkipsUnchangedState(t *testing.T) {
	app, _ := openFleetFixture10(t)
	legacy, split := openFleetFixtureWebs(t, app)
	app.broadcastFleetNow()
	app.broadcastFleetNow()

	frames := collectDaemonFrames(split)
	fleetFixtureFrameTypes(t, frames, wire.TypeFleetAgents, wire.TypeFleetSnapshot, wire.TypeFleetSame)
	var snapshot fleetSnapshot
	mcpCheck.NoError(t, frames[1].Decode(&snapshot))
	mcpCheck.True(t, snapshot.AgentsSplit)
	mcpCheck.Len(t, snapshot.Sessions, 20)
	for i, session := range snapshot.Sessions[14:] {
		mcpCheck.Equal(t, fmt.Sprintf("fleet-session-%02d", i), session.ID)
	}

	frames = collectDaemonFrames(legacy)
	fleetFixtureFrameTypes(t, frames, wire.TypeFleetSnapshot, wire.TypeFleetSnapshot)
	mcpCheck.True(t, bytes.Equal(frames[0].Payload, frames[1].Payload))
	var legacyPayload map[string]json.RawMessage
	mcpCheck.NoError(t, frames[0].Decode(&legacyPayload))
	_, hasSplitMarker := legacyPayload["agentsSplit"]
	mcpCheck.False(t, hasSplitMarker)
	mcpCheck.NoError(t, frames[0].Decode(&snapshot))
	for _, machine := range snapshot.Machines {
		mcpCheck.True(t, len(machine.SupportedAgents) > 0)
	}
}

func TestFleetFrameHeartbeatSendsDelta(t *testing.T) {
	t.Run("historical activities after restart", func(t *testing.T) {
		app, _ := newReliableResumeFixture(t)
		for i, id := range []string{"dec8-a", "dec8-b", "dec5", "nov6"} {
			day := []int{8, 8, 5, 6}[i]
			month := time.December
			if id == "nov6" {
				month = time.November
			}
			ended := time.Date(2026, month, day, 0, 0, 0, 0, time.UTC)
			polluted := Session{ID: id, MachineID: resumeTestMachine, StartedBy: resumeTestOwner,
				Agent: "claude", Vendor: "claude-code", StartedAt: ended.Add(-time.Hour),
				Phase: wire.PhaseEnded, EndedAt: &ended, UpdatedAt: time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)}
			mcpCheck.NoError(t, app.sessions.repo.SaveSession(polluted))
			mcpCheck.Equal(t, ended, app.archivedSessionToolView(polluted).Session.UpdatedAt)
		}
		mcpCheck.NoError(t, app.sessions.Hydrate())
		page := app.sessionPageFor(resumeTestOwner, "ended", 2, nil)
		mcpCheck.Len(t, page.Items, 2)
		mcpCheck.Equal(t, []string{"dec8-a", "dec8-b"}, []string{page.Items[0].ID, page.Items[1].ID})
		after, ok := decodeCursor(page.Next)
		mcpCheck.True(t, ok)
		page = app.sessionPageFor(resumeTestOwner, "ended", 2, after)
		mcpCheck.Len(t, page.Items, 2)
		mcpCheck.Equal(t, []string{"dec5", "nov6"}, []string{page.Items[0].ID, page.Items[1].ID})
		rows, err := app.sessions.repo.LoadSessions()
		mcpCheck.NoError(t, err)
		for _, row := range rows {
			if row.EndedAt != nil && row.UpdatedAt.Day() != 12 {
				t.Fatalf("Hydrate rewrote the stored activity for %s: %v", row.ID, row.UpdatedAt)
			}
		}
	})

	app, daemon := openFleetFixture10(t)
	legacy, split := openFleetFixtureWebs(t, app)
	app.broadcastFleetNow()
	initial := collectDaemonFrames(split)
	fleetFixtureFrameTypes(t, initial, wire.TypeFleetAgents, wire.TypeFleetSnapshot)
	fleetFixtureFrameTypes(t, collectDaemonFrames(legacy), wire.TypeFleetSnapshot)

	hb := wire.Heartbeat{MemUsedPercent: 41.5, DiskUsedPercent: 63}
	writeDaemonFrame(t, daemon.socket, mustFrame(t, wire.TypeHeartbeat, hb))
	var delta, full []wire.Frame
	waitFor(t, func() bool {
		delta = append(delta, collectDaemonFrames(split)...)
		full = append(full, collectDaemonFrames(legacy)...)
		return len(delta) != 0 && len(full) != 0
	}, "heartbeat worker did not broadcast the fleet update")
	fleetFixtureFrameTypes(t, delta, wire.TypeFleetDelta)
	mcpCheck.True(t, len(delta[0].Payload) < 2048)
	var payload fleetDeltaPayload
	mcpCheck.NoError(t, delta[0].Decode(&payload))
	mcpCheck.Len(t, payload.Machines, 1)
	machine := payload.Machines[0]
	mcpCheck.Equal(t, "fleet-00", machine.ID)
	mcpCheck.True(t, machine.Metrics != nil)
	mcpCheck.Equal(t, hb.MemUsedPercent, machine.Metrics.MemUsedPercent)
	mcpCheck.Equal(t, hb.DiskUsedPercent, machine.Metrics.DiskUsedPercent)

	fleetFixtureFrameTypes(t, full, wire.TypeFleetSnapshot)
	recording := struct {
		Legacy wire.Frame   `json:"legacy"`
		Split  []wire.Frame `json:"split"`
	}{Legacy: full[0], Split: append(initial, delta...)}
	actual, err := json.MarshalIndent(recording, "", "  ")
	mcpCheck.NoError(t, err)
	if update := flag.Lookup("update"); update != nil && update.Value.String() == "true" {
		mcpCheck.NoError(t, os.WriteFile(fleetFramesFixture, append(actual, '\n'), 0o644))
		return
	}
	want, err := os.ReadFile(fleetFramesFixture)
	mcpCheck.NoError(t, err)
	var expectedJSON, actualJSON any
	mcpCheck.NoError(t, json.Unmarshal(want, &expectedJSON))
	mcpCheck.NoError(t, json.Unmarshal(actual, &actualJSON))
	if !reflect.DeepEqual(expectedJSON, actualJSON) {
		t.Fatal("fleet frames differ from fixture; regenerate with -update")
	}
}

func TestFleetSnapshotSizeDropsWithAgentSplit(t *testing.T) {
	app, _ := openFleetFixture10(t)
	legacy, split := openFleetFixtureWebs(t, app)
	app.broadcastFleetNow()
	oldFrames, newFrames := collectDaemonFrames(legacy), collectDaemonFrames(split)
	fleetFixtureFrameTypes(t, oldFrames, wire.TypeFleetSnapshot)
	fleetFixtureFrameTypes(t, newFrames, wire.TypeFleetAgents, wire.TypeFleetSnapshot)
	full, slim := len(oldFrames[0].Payload), len(newFrames[1].Payload)
	if slim*10 > full*3 {
		t.Fatalf("split snapshot %d bytes, full snapshot %d bytes; want at least 70%% reduction", slim, full)
	}

	const sessionID, title = "fleet-session-00", "Updated fleet session"
	changed, err := app.sessions.SetAITitle(sessionID, title)
	mcpCheck.NoError(t, err)
	mcpCheck.True(t, changed)
	app.broadcastFleetNow()
	newFrames = collectDaemonFrames(split)
	fleetFixtureFrameTypes(t, newFrames, wire.TypeFleetSnapshot)
	var snapshot fleetSnapshot
	mcpCheck.NoError(t, newFrames[0].Decode(&snapshot))
	mcpCheck.True(t, slices.ContainsFunc(snapshot.Sessions, func(session Session) bool {
		return session.ID == sessionID && session.Title == title
	}))

	const removed = "fleet-09"
	mcpCheck.True(t, app.registry.Remove(removed))
	app.broadcastFleetNow()
	newFrames = collectDaemonFrames(split)
	mcpCheck.True(t, len(newFrames) > 0)
	last := newFrames[len(newFrames)-1]
	mcpCheck.Equal(t, wire.TypeFleetSnapshot, last.Type)
	mcpCheck.NoError(t, last.Decode(&snapshot))
	mcpCheck.Len(t, snapshot.Machines, 9)
	mcpCheck.False(t, slices.ContainsFunc(snapshot.Machines, func(machine Machine) bool { return machine.ID == removed }))
	_, found := split.fleetSent.agents[removed]
	mcpCheck.False(t, found)
}

type fleetTestOwnerLookup struct {
	Authn
	wait func()
}

func (f fleetTestOwnerLookup) MachineIDsForOwnerChecked(owner string) ([]string, error) {
	if owner == "userB" {
		f.wait()
	}
	return f.Authn.MachineIDsForOwnerChecked(owner)
}

type fleetTestLaneLookup struct {
	ActionDossierStore
	wait func(context.Context) error
}

func (f fleetTestLaneLookup) ListLanes(ctx context.Context, owner, id string) ([]ActionLane, error) {
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	return f.ActionDossierStore.ListLanes(ctx, owner, id)
}

func (f fleetTestLaneLookup) GetLane(ctx context.Context, owner, id, lane string) (ActionLane, bool, error) {
	return f.ActionDossierStore.GetLane(ctx, owner, id, lane)
}

func TestFleetBroadcastOffCallerAndOutsideLock(t *testing.T) {
	t.Run("accounts", func(t *testing.T) {
		a := newTestApp()
		seedOwnedMachine(a, "userA", "m-a", "s-a")
		seedOwnedMachine(a, "userB", "m-b", "s-b")
		entered, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		a.authn = fleetTestOwnerLookup{Authn: a.authn, wait: sync.OnceFunc(func() { close(entered); <-resume })}
		a.hub.addWeb(fakeWebConn("userB", false))
		done := make(chan struct{})
		go func() { a.broadcastFleetNow(); close(done) }()
		srvTestWait(t, entered, time.Second, "account B broadcast did not reach its owner query")
		web := fakeWebConn("userA", false)
		pushed := make(chan struct{})
		go func() { a.pushSnapshots(web); close(pushed) }()
		srvTestWait(t, pushed, 300*time.Millisecond, "account A snapshot waited for account B")
		if len(web.send) == 0 || (<-web.send).json.Type != wire.TypeFleetSnapshot {
			t.Fatal("account A did not receive its snapshot")
		}
		release()
		srvTestWait(t, done, time.Second, "account B did not finish its broadcast")
	})

	// The coordinator case keeps sMember a dispatched member, so the build resolves its notification recipient first.
	for _, name := range []string{"round", "lane deadline", "coordinator deadline"} {
		timeout := name != "round"
		t.Run(name, func(t *testing.T) {
			a := newTestApp()
			seedOwnedMachine(a, "userA", "m1", "")
			taskID := seedCodenameTask(t, a, "fleet-lane")
			if name != "coordinator deadline" {
				// Former members still get a lane view without resolving a notification recipient.
				sessionMutationOK(a.sessions.SetTask("sMember", taskID, taskRoleFormer))
			}
			task, ok := a.taskOf(taskID)
			if !ok {
				t.Fatal("fixture task missing")
			}
			if _, ok := a.laneNamesOf(task); !ok {
				t.Fatal("fixture lane names did not preload")
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			var first atomic.Bool
			a.dossier = fleetTestLaneLookup{ActionDossierStore: a.dossier, wait: func(ctx context.Context) error {
				if !first.CompareAndSwap(false, true) {
					return nil
				}
				close(entered)
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			web := fakeWebConn("userA", false)
			a.hub.addWeb(web)
			done := make(chan struct{})
			var broadcasts atomic.Int32
			a.fleetCoalescer = newFleetCoalescer(fleetBroadcastWindow, func() {
				a.broadcastFleetNow()
				if count := broadcasts.Add(1); count == 2 && timeout || count == 1 && !timeout {
					close(done)
				}
			})
			go a.broadcastFleet()
			srvTestWait(t, entered, time.Second, "fleet build did not look up the lane")
			if timeout {
				other := fakeWebConn("userB", false)
				a.hub.addWeb(other) // Not in the connection list captured by the first round.
				go a.broadcastFleet()
				srvTestWait(t, done, 2600*time.Millisecond, "fleet worker did not continue after the lane query deadline")
				if len(other.send) == 0 || (<-other.send).json.Type != wire.TypeFleetSnapshot {
					t.Fatal("next account did not receive a fleet snapshot")
				}
				return
			}

			seedTUISession(t, a, "m1", "s-new", "claude-code")
			pushed := make(chan struct{})
			go func() { a.pushSnapshots(web); close(pushed) }()
			srvTestWait(t, pushed, 300*time.Millisecond, "new fleet round waited for older build")
			var snapshot fleetSnapshot
			if f := (<-web.send).json; f.Type != wire.TypeFleetSnapshot || f.Decode(&snapshot) != nil {
				t.Fatalf("expected full snapshot from the new round, got %s", f.Type)
			}
			if !slices.ContainsFunc(snapshot.Sessions, func(s Session) bool { return s.ID == "s-new" }) {
				t.Fatal("new fleet round omitted the new session")
			}
			release()
			srvTestWait(t, done, time.Second, "older fleet build did not finish")
			for _, f := range collectDaemonFrames(web) {
				if f.Type == wire.TypeFleetSnapshot {
					t.Fatal("older fleet round enqueued a snapshot after the new round")
				}
			}
		})
	}
}

type snapshotReadTestCounts struct {
	listLanes, getLane, readinessGet, openWaits, answeredWaits atomic.Int64
	optionsMu                                                  sync.Mutex
	options                                                    map[string]int
	deadlineMu                                                 sync.Mutex
	listDeadline, getDeadline                                  time.Time
}

func (c *snapshotReadTestCounts) reset() {
	c.listLanes.Store(0)
	c.getLane.Store(0)
	c.readinessGet.Store(0)
	c.openWaits.Store(0)
	c.answeredWaits.Store(0)
	c.optionsMu.Lock()
	c.options = nil
	c.optionsMu.Unlock()
	c.deadlineMu.Lock()
	c.listDeadline, c.getDeadline = time.Time{}, time.Time{}
	c.deadlineMu.Unlock()
}

func (c *snapshotReadTestCounts) addOptions(ids []string) {
	c.optionsMu.Lock()
	if c.options == nil {
		c.options = map[string]int{}
	}
	for _, id := range ids {
		c.options[id]++
	}
	c.optionsMu.Unlock()
}

func (c *snapshotReadTestCounts) optionCount(machine string) int {
	c.optionsMu.Lock()
	defer c.optionsMu.Unlock()
	return c.options[machine]
}

func (c *snapshotReadTestCounts) setDeadline(list bool, d time.Time) {
	c.deadlineMu.Lock()
	if list {
		c.listDeadline = d
	} else {
		c.getDeadline = d
	}
	c.deadlineMu.Unlock()
}

type snapshotReadTestDossier struct {
	ActionDossierStore
	counts   *snapshotReadTestCounts
	truncate bool
}

func (d snapshotReadTestDossier) ListLanes(ctx context.Context, owner, id string) ([]ActionLane, error) {
	d.counts.listLanes.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		d.counts.setDeadline(true, deadline)
	}
	rows, err := d.ActionDossierStore.ListLanes(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if d.truncate {
		slices.SortFunc(rows, func(a, b ActionLane) int {
			if a.SortOrder != b.SortOrder {
				if a.SortOrder < b.SortOrder {
					return -1
				}
				return 1
			}
			if a.LaneKey < b.LaneKey {
				return -1
			}
			if a.LaneKey > b.LaneKey {
				return 1
			}
			return 0
		})
		if len(rows) > 200 {
			rows = rows[:200]
		}
	}
	return rows, nil
}

func (d snapshotReadTestDossier) GetLane(ctx context.Context, owner, id, lane string) (ActionLane, bool, error) {
	d.counts.getLane.Add(1)
	if deadline, ok := ctx.Deadline(); ok {
		d.counts.setDeadline(false, deadline)
	}
	return d.ActionDossierStore.GetLane(ctx, owner, id, lane)
}

type snapshotReadTestReadiness struct {
	ext.AgentReadinessStore
	counts *snapshotReadTestCounts
}

func (s snapshotReadTestReadiness) Get(ctx context.Context, machine, agent string) (wire.AgentReadiness, bool, error) {
	s.counts.readinessGet.Add(1)
	return s.AgentReadinessStore.Get(ctx, machine, agent)
}

type snapshotReadTestSessionRepo struct {
	SessionRepo
	counts *snapshotReadTestCounts
}

func (r snapshotReadTestSessionRepo) LoadOpenSessionWaits() ([]sessionWait, error) {
	r.counts.openWaits.Add(1)
	return r.SessionRepo.LoadOpenSessionWaits()
}

func (r snapshotReadTestSessionRepo) LoadAnsweredPermissionWaits(limit int) ([]sessionWait, error) {
	r.counts.answeredWaits.Add(1)
	return r.SessionRepo.LoadAnsweredPermissionWaits(limit)
}

type snapshotReadTestOptions struct {
	agentRunOptionsStore
	counts *snapshotReadTestCounts
}

func (s snapshotReadTestOptions) ListAgentRunOptions(ctx context.Context, ids []string) (map[string]agentRunOptionsSnapshot, error) {
	s.counts.addOptions(ids)
	return s.agentRunOptionsStore.ListAgentRunOptions(ctx, ids)
}

func TestFleetBuildReadsEachSourceOnce(t *testing.T) {
	const owner = "userA"
	app := newTestApp()
	ctx := context.Background()
	_ = app.agentKeys.Recheck(ctx, owner, true)
	yes := true
	const installVersion = "9.9.9-test"
	dcDSH := seedOwnedMachine(app, owner, "m-dsh", "")
	app.registry.Connect("m-dsh", "host-m-dsh", "~/work", []AgentInfo{{
		Name: "deepseek", Vendor: "deepseek-harness", Installed: true, State: AgentIdle, Readiness: &yes,
		InstallState: wire.AgentInstallStateReady, InstallVersion: installVersion,
	}}, MachineScope{})
	dcDSH.dshACPCap, dcDSH.switchModelCap = true, true
	dcTUI := seedOwnedMachine(app, owner, "m-tui", "")
	app.registry.Connect("m-tui", "host-m-tui", "~/work", []AgentInfo{{
		Name: "claude", Vendor: "claude-code", Installed: true, State: AgentIdle,
	}}, MachineScope{})
	dcTUI.switchModelCap = true

	now := time.Now().UnixMilli()
	if err := app.agentReadiness.store.Put(ctx, wire.AgentReadiness{
		Version: 1, CheckID: "rd_fresh", MachineID: "m-dsh", Agent: "deepseek", Ready: true,
		CheckedAt: now, ExpiresAt: now + wire.AgentReadinessTTLMillis, Items: []wire.ReadinessItem{},
		Catalog: &wire.ReadinessCatalog{
			Default: wire.ReadinessSelection{Model: "deepseek-v4"},
			Models:  []wire.ReadinessModel{{ID: "deepseek-v4", Efforts: []string{}}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.agentOptions.PutAgentRunOptions(ctx, agentRunOptionsSnapshot{
		MachineID: "m-tui", Agent: "claude", Status: wire.AgentRunOptionsOK,
		Models: []string{"claude-sonnet-4-5"}, ProbedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	taskID := seedCodenameTask(t, app, "perf-once")
	for _, item := range []struct {
		id, machine string
	}{{"dsh-1", "m-dsh"}, {"dsh-2", "m-dsh"}} {
		mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
			SessionID: item.id, MachineID: item.machine, Agent: "deepseek", Vendor: "deepseek-harness",
			Workspace: "~/work", Transport: wire.SessionTransportACP, StartedBy: owner,
		})
	}
	seedTUISession(t, app, "m-tui", "tui-1", "claude-code")
	seedTUISession(t, app, "m-tui", "tui-2", "claude-code")
	for _, lane := range []ActionLane{
		{TaskID: taskID, Owner: owner, LaneKey: "K", Title: "K 路", Status: laneStatusRunning, SessionID: "dsh-1", UpdatedAt: time.Now()},
		{TaskID: taskID, Owner: owner, LaneKey: "L", Title: "L 路", Status: laneStatusRunning, SessionID: "tui-1", UpdatedAt: time.Now()},
	} {
		if _, err := app.dossier.UpsertLane(ctx, lane); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct{ id, lane string }{{"dsh-1", "K"}, {"tui-1", "L"}} {
		if ok, err := app.sessions.SetTask(item.id, taskID, taskRoleMember); !ok || err != nil {
			t.Fatalf("set task for %s: ok=%v err=%v", item.id, ok, err)
		}
		sessionMutationOK(app.sessions.SetTaskLane(item.id, item.lane))
	}
	waitItem := wire.ConvItem{ID: "w-perf", Kind: "waiting", State: "open", WaitKind: wire.ConvWaitApproval,
		MenuID: "perm-perf", Prompt: "echo", At: time.Now().UnixMilli(),
		Permission: &wire.PermissionRequest{ReqID: "perm-perf", SessionID: "dsh-1", Vendor: "deepseek-harness", Action: "exec", Command: "echo hi"},
	}
	waitPayload, err := json.Marshal(waitItem)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.sessions.repo.SaveSessionWaits("dsh-1", []sessionWaitChange{{Next: sessionWait{
		SessionID: "dsh-1", WaitID: "perm-perf", Kind: "permission", Carrier: "acp", Epoch: "e-perf",
		Rev: 1, PayloadKind: "conv_item", Payload: waitPayload, State: "open",
	}}}, nil); err != nil {
		t.Fatal(err)
	}
	if app.approvals.common != app {
		t.Fatal("approvals.common is not wired to app")
	}

	legacy := fakeWebConn(owner, false)
	runtimeView := fakeWebConn(owner, false)
	runtimeView.agentRuntimeView, runtimeView.fleetDelta = true, true
	devWeb := fakeWebConn("web", false)
	for _, c := range []*wsConn{legacy, runtimeView, devWeb} {
		app.hub.addWeb(c)
		t.Cleanup(func() { app.hub.removeWeb(c) })
	}
	counts := &snapshotReadTestCounts{}
	app.dossier = snapshotReadTestDossier{ActionDossierStore: app.dossier, counts: counts}
	app.agentReadiness.store = snapshotReadTestReadiness{AgentReadinessStore: app.agentReadiness.store, counts: counts}
	app.sessions.repo = snapshotReadTestSessionRepo{SessionRepo: app.sessions.repo, counts: counts}
	app.agentOptions = snapshotReadTestOptions{agentRunOptionsStore: app.agentOptions, counts: counts}
	check := func(point string) {
		t.Helper()
		if got := counts.listLanes.Load(); got != 1 {
			t.Fatalf("%s: ListLanes = %d, want 1", point, got)
		}
		if got := counts.getLane.Load(); got != 0 {
			t.Fatalf("%s: GetLane = %d, want 0", point, got)
		}
		if got := counts.readinessGet.Load(); got != 1 {
			t.Fatalf("%s: readiness Get = %d, want 1", point, got)
		}
		if got := counts.openWaits.Load(); got != 1 {
			t.Fatalf("%s: LoadOpenSessionWaits = %d, want 1", point, got)
		}
		if got := counts.answeredWaits.Load(); got != 1 {
			t.Fatalf("%s: LoadAnsweredPermissionWaits = %d, want 1", point, got)
		}
		if got := counts.optionCount("m-tui"); got != 1 {
			t.Fatalf("%s: ListAgentRunOptions(m-tui) = %d, want 1", point, got)
		}
	}

	counts.reset()
	app.broadcastFleetNow()
	check("first broadcast")
	legacyFrames, runtimeFrames := collectDaemonFrames(legacy), collectDaemonFrames(runtimeView)
	collectDaemonFrames(devWeb)

	counts.reset()
	app.broadcastFleetNow()
	check("warm broadcast")
	collectDaemonFrames(legacy)
	collectDaemonFrames(runtimeView)
	collectDaemonFrames(devWeb)

	counts.reset()
	app.pushSnapshots(runtimeView)
	check("userA push")
	collectDaemonFrames(runtimeView)

	counts.reset()
	app.pushSnapshots(devWeb)
	if counts.openWaits.Load() != 1 || counts.answeredWaits.Load() != 1 {
		t.Fatalf("dev push: open = %d answered = %d, want 1 and 1", counts.openWaits.Load(), counts.answeredWaits.Load())
	}
	collectDaemonFrames(devWeb)

	var legacySnap fleetSnapshot
	for _, frame := range legacyFrames {
		if frame.Type == wire.TypeFleetSnapshot && frame.Decode(&legacySnap) == nil {
			break
		}
	}
	var runtimeMachine fleetMachineAgents
	for _, frame := range runtimeFrames {
		if frame.Type != wire.TypeFleetAgents {
			continue
		}
		var payload fleetAgentsPayload
		if frame.Decode(&payload) == nil {
			for _, machine := range payload.Machines {
				if machine.ID == "m-dsh" {
					runtimeMachine = machine
				}
			}
		}
	}
	agentRow := func(rows []SupportedAgentView) *SupportedAgentView {
		for i := range rows {
			if rows[i].Vendor == "deepseek-harness" || rows[i].Name == "deepseek" {
				return &rows[i]
			}
		}
		return nil
	}
	var oldRow *SupportedAgentView
	for i := range legacySnap.Machines {
		if legacySnap.Machines[i].ID == "m-dsh" {
			oldRow = agentRow(legacySnap.Machines[i].SupportedAgents)
		}
	}
	newRow := agentRow(runtimeMachine.SupportedAgents)
	if oldRow == nil || newRow == nil {
		t.Fatal("missing DeepSeek agent row in fleet snapshot")
	}
	if newRow.InstallState != "ready" {
		t.Fatalf("runtime view installState = %q, want ready", newRow.InstallState)
	}
	if oldRow.InstallState != "" {
		t.Fatalf("legacy view installState = %q, want empty", oldRow.InstallState)
	}
	oldKeySupport, _ := json.Marshal(oldRow.KeySupport)
	newKeySupport, _ := json.Marshal(newRow.KeySupport)
	oldKeyResult, _ := json.Marshal(oldRow.KeyResult)
	newKeyResult, _ := json.Marshal(newRow.KeyResult)
	if !bytes.Equal(oldKeySupport, newKeySupport) || !bytes.Equal(oldKeyResult, newKeyResult) {
		t.Fatalf("key projection differs: old=%s/%s runtime=%s/%s", oldKeySupport, oldKeyResult, newKeySupport, newKeyResult)
	}
	for _, id := range []string{"dsh-1", "dsh-2", "tui-1", "tui-2"} {
		found := false
		for i := range legacySnap.Sessions {
			s := &legacySnap.Sessions[i]
			if s.ID != id {
				continue
			}
			found = true
			if s.SwitchModel == nil || !s.SwitchModel.Available {
				t.Fatalf("%s switchModel = %+v, want available", id, s.SwitchModel)
			}
		}
		if !found {
			t.Fatalf("snapshot missing session %s", id)
		}
	}

	t.Run("lane truncation and shared deadline", func(t *testing.T) {
		a := newTestApp()
		seedOwnedMachine(a, owner, "m-trunc", "")
		id := seedCodenameTask(t, a, "fleet-trunc")
		for _, item := range []struct{ sid, key string }{{"sCoord", "L001"}, {"sMemberTrunc", "L201"}} {
			a.sessions.NoteDispatch(item.sid, sessionDispatch{BySession: "sLead", TaskID: id, TaskRole: taskRoleMember, TaskLane: item.key})
			seedTUISession(t, a, "m-trunc", item.sid, "claude-code")
		}
		for i := 1; i <= 201; i++ {
			lane := ActionLane{TaskID: id, Owner: owner, LaneKey: fmt.Sprintf("L%03d", i), Title: fmt.Sprintf("L%03d", i), Status: laneStatusRunning, SortOrder: i, UpdatedAt: time.Now()}
			if i == 1 {
				lane.Role, lane.SessionID = "coordinator", "sCoord"
			}
			if i == 201 {
				lane.Coordinator, lane.SessionID = "L001", "sMemberTrunc"
			}
			if _, err := a.upsertLane(ctx, lane); err != nil {
				t.Fatalf("upsert lane %d: %v", i, err)
			}
		}
		c := &snapshotReadTestCounts{}
		a.dossier = snapshotReadTestDossier{ActionDossierStore: a.dossier, counts: c, truncate: true}
		web := fakeWebConn(owner, false)
		a.hub.addWeb(web)
		a.broadcastFleetNow()
		if got := c.getLane.Load(); got != 1 {
			t.Fatalf("GetLane = %d, want 1", got)
		}
		if got := c.listLanes.Load(); got != 1 {
			t.Fatalf("ListLanes = %d, want 1", got)
		}
		c.deadlineMu.Lock()
		listDeadline, getDeadline := c.listDeadline, c.getDeadline
		c.deadlineMu.Unlock()
		if listDeadline.IsZero() || getDeadline.IsZero() || !listDeadline.Equal(getDeadline) {
			t.Fatalf("lane deadlines differ: list=%v get=%v", listDeadline, getDeadline)
		}
		var snapshot fleetSnapshot
		for _, frame := range collectDaemonFrames(web) {
			if frame.Type == wire.TypeFleetSnapshot && frame.Decode(&snapshot) == nil {
				break
			}
		}
		var member *Session
		for i := range snapshot.Sessions {
			if snapshot.Sessions[i].ID == "sMemberTrunc" {
				member = &snapshot.Sessions[i]
			}
		}
		if member == nil || member.Task == nil {
			t.Fatal("missing truncated member session task view")
		}
		if member.Task.Coordinator {
			t.Fatal("member lane must not be marked coordinator")
		}
		if member.NotifyDispatcher == nil || !member.NotifyDispatcher.Enabled {
			t.Fatalf("notifyDispatcher = %+v, want enabled", member.NotifyDispatcher)
		}
	})
}
