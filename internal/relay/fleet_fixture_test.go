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

func (f fleetTestLaneLookup) GetLane(ctx context.Context, owner, id, lane string) (ActionLane, bool, error) {
	if err := f.wait(ctx); err != nil {
		return ActionLane{}, false, err
	}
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
