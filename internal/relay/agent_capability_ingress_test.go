package relay

import (
	"encoding/json"
	"slices"
	"testing"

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
	assertPage := func(t *testing.T, point string, online bool, agent string, want bool) {
		t.Helper()
		m, ok := app.registry.Get(machine)
		index := slices.IndexFunc(m.ReportedAgents, func(info AgentInfo) bool { return info.Name == agent })
		if !ok || m.Online != online || index < 0 {
			t.Fatalf("machine or agent unavailable: machine=%+v, agent=%s", m, agent)
		}
		conversation := m.ReportedAgents[index].Conversation
		if got := conversation != nil && slices.Contains(conversation.Features, page); got != want {
			t.Errorf("%s: %s capability = %v, want %v", point, agent, got, want)
		}
	}
	assertPage(t, "hydrated offline", false, "claude", false)
	old := openCapabilityDaemon(t, app, machine, agents)
	assertPage(t, "legacy hello", true, "claude", true)
	assertPage(t, "unverified vendor", true, "qwen-code", false)
	assertPage(t, "missing conversation", true, "opencode", false)
	update := mustFrame(t, wire.TypeAgentsUpdated, wire.AgentsUpdated{Agents: agents})
	mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, old, update))
	assertPage(t, "legacy re-probe", true, "claude", true)
	newConn := openCapabilityDaemon(t, app, machine, agents, wire.CapConvPageV1)
	assertPage(t, "new hello omits feature", true, "claude", false)
	assertPage(t, "new hello reports feature", true, "codex", true)
	mcpCheck.False(t, dispatchDaemonFixtureFrame(t, app, machine, old, update))
	assertPage(t, "retired connection", true, "claude", false)
	mcpCheck.True(t, dispatchDaemonFixtureFrame(t, app, machine, newConn, update))
	assertPage(t, "new re-probe", true, "claude", false)
	newConn.close()
	waitFor(t, func() bool {
		m, ok := app.registry.Get(machine)
		return ok && !m.Online
	}, "current connection becomes offline")
	openCapabilityDaemon(t, app, machine, agents)
	assertPage(t, "legacy reconnect", true, "claude", true)
	if converted := agentInfosFromWire(agents, true); !slices.Contains(converted[0].Conversation.Features, page) || legacyFeatures[:2][1] != "" {
		t.Fatal("legacy projection must clone the features before appending")
	}
}
