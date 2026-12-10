package relay

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

func dispatchDaemonFixtureFrame(t *testing.T, a *App, machine string, conn *wsConn, frame wire.Frame) bool {
	t.Helper()
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	return a.dispatchCurrentDaemonMessage(machine, conn, websocket.TextMessage, raw)
}

type storedLegacyCapability struct {
	MachineRepo
	row MachineRecord
}

func (r storedLegacyCapability) LoadMachines() ([]MachineRecord, error) {
	return []MachineRecord{r.row}, nil
}
func (storedLegacyCapability) SaveMachine(MachineRecord) error { return nil }

func TestConversationPageCapabilityIngress(t *testing.T) {
	const machine, page = "m-conversation-page", "conv.page.v1"
	app := newTestApp()
	legacyFeatures := append(make([]string, 0, 2), "conv.nav.v1")
	agents := []wire.AgentInfo{
		{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{Features: legacyFeatures}},
		{Name: "codex", Installed: true, Conversation: &wire.ConvSupport{Features: []string{page}}},
		{Name: "qwen-code", Installed: true, Conversation: &wire.ConvSupport{}},
		{Name: "opencode", Installed: true},
	}
	app.registry = NewRegistryWithRepo(storedLegacyCapability{row: MachineRecord{
		ID: machine, Agents: []AgentInfo{{Name: "claude", Installed: true, Conversation: &wire.ConvSupport{}}},
	}}, app.log)
	if err := app.registry.Hydrate(); err != nil {
		t.Fatal(err)
	}
	assertPage := func(t *testing.T, online bool, agent string, want bool) {
		t.Helper()
		m, ok := app.registry.Get(machine)
		index := slices.IndexFunc(m.ReportedAgents, func(info AgentInfo) bool { return info.Name == agent })
		if !ok || m.Online != online || index < 0 {
			t.Fatalf("machine or agent unavailable: machine=%+v, agent=%s", m, agent)
		}
		conversation := m.ReportedAgents[index].Conversation
		if got := conversation != nil && slices.Contains(conversation.Features, page); got != want {
			t.Fatalf("%s capability = %v, want %v (conversation=%+v)", agent, got, want, conversation)
		}
	}
	assertPage(t, false, "claude", false)
	connect := func(caps ...string) *wsConn {
		socket := openDaemonWS(t, app, machine)
		log := startDaemonFrameLog(socket)
		writeDaemonFrame(t, socket, mustFrame(t, wire.TypeHello, wire.Hello{MachineID: machine, Agents: agents, Caps: caps}))
		log.wait(t, func(f wire.Frame) bool { return f.Type == wire.TypeHelloAck }, 3*time.Second)
		conn, _ := app.hub.DaemonConn(machine)
		return conn
	}
	old := connect()
	assertPage(t, true, "claude", true)
	assertPage(t, true, "qwen-code", false)
	assertPage(t, true, "opencode", false)
	update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: agents})
	if !dispatchDaemonFixtureFrame(t, app, machine, old, update) {
		t.Fatal("current legacy update was rejected")
	}
	assertPage(t, true, "claude", true)
	newConn := connect("agent.conv.page.v1")
	assertPage(t, true, "claude", false)
	assertPage(t, true, "codex", true)
	if dispatchDaemonFixtureFrame(t, app, machine, old, update) {
		t.Fatal("retired connection's update was admitted")
	}
	assertPage(t, true, "claude", false)
	if !dispatchDaemonFixtureFrame(t, app, machine, newConn, update) {
		t.Fatal("current new update was rejected")
	}
	assertPage(t, true, "claude", false)
	if converted := agentInfosFromWire(agents, true); !slices.Contains(converted[0].Conversation.Features, page) || legacyFeatures[:2][1] != "" {
		t.Fatal("legacy projection must clone the features before appending")
	}
}
