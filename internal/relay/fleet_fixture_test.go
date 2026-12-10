package relay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

const daemonCapabilityFixture = "../../web/src/test/fixtures/agentInfos.daemon.json"
const relayCapabilityFixture = "../../web/src/test/fixtures/fleetSnapshot.relay.json"

func openCapabilityDaemon(t *testing.T, app *App, machine string, agents []wire.AgentInfo, caps ...string) *wsConn {
	t.Helper()
	socket := openDaemonWS(t, app, machine)
	log := startDaemonFrameLog(socket)
	writeDaemonFrame(t, socket, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Agents: agents, Caps: caps}))
	log.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second)
	conn, _ := app.hub.DaemonConn(machine)
	return conn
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
