package relay

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestListActionOptionsCarriesAgentCaps(t *testing.T) {
	app := newTestApp()
	seedOwnedMachine(app, "alice", "M1", "")
	rev := int64(4)
	reported := []AgentInfo{
		{Name: "codex", Vendor: "codex", Installed: true, Caps: &wire.AgentCaps{Dispatchable: true}},
		{Name: "kimi", Vendor: "kimi", Installed: true, Caps: &wire.AgentCaps{Dispatchable: false}},
		{Name: "custom:c0123abcd", Installed: true, Tier: "custom", Caps: &wire.AgentCaps{},
			Custom: &wire.CustomAgent{ID: "c0123abcd", Display: "Example", Argv: []string{"example", "--chat"}}},
	}
	app.registry.Connect("M1", "owner-machine", "~/work", reported, MachineScope{}, &rev)

	options, err := app.agentListActionOptions(t.Context(), localSessionAgent("alice", "host"), json.RawMessage(`{"machineId":"M1"}`))
	if err != nil {
		t.Fatal(err)
	}
	agents := options.(map[string]any)["agents"].(map[string][]AgentInfo)["M1"]
	if len(agents) != len(reported) {
		t.Fatalf("action options omitted reported agents: %+v", agents)
	}
	for _, want := range reported {
		at := slices.IndexFunc(agents, func(info AgentInfo) bool { return info.Name == want.Name })
		if at < 0 || agents[at].Tier != want.Tier || agents[at].Caps == nil ||
			agents[at].Caps.Dispatchable != want.Caps.Dispatchable {
			t.Fatalf("action options differ from the machine roster for %s: %+v", want.Name, agents)
		}
		if want.Custom != nil {
			got := agents[at].Custom
			if got == nil || got.ID != want.Custom.ID || got.Display != want.Custom.Display || !slices.Equal(got.Argv, want.Custom.Argv) {
				t.Fatalf("action options omitted the owner's custom agent definition: %+v", got)
			}
		}
	}

	tiers := app.dispatchMachineOptions(t.Context(), "alice")
	if len(tiers) != 1 || len(tiers[0].Agents) != 1 || tiers[0].Agents[0].Agent != "codex" {
		t.Fatalf("dispatch settings must only offer the dispatchable agent: %+v", tiers)
	}
}
