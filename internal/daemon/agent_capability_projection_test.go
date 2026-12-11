package daemon

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestDiscoveredAgentCapabilityFacts(t *testing.T) {
	rows := daemonCapabilityRows(t)
	wantResume := map[string]bool{"claude": false, "codex": true}
	var hasLimit bool
	for _, agent := range rows {
		t.Run(agent.Name, func(t *testing.T) {
			caps := agent.Caps
			if caps == nil {
				t.Fatal("installed agent has no caps")
			}
			var modes []string
			for _, mode := range caps.PermissionModeInfo {
				modes = append(modes, mode.Mode)
				hasLimit = hasLimit || len(mode.Limits) != 0
			}
			if !slices.Equal(modes, caps.PermissionModes) {
				t.Fatalf("permission mode information %v misses selectable modes %v", modes, caps.PermissionModes)
			}
			wantBackground, wantSelection := agent.Name == "opencode", agent.Name == "codex"
			if caps.OpaqueBackground == nil || *caps.OpaqueBackground != wantBackground ||
				caps.NativeSelectionCopy == nil || *caps.NativeSelectionCopy != wantSelection {
				t.Fatalf("background and selection flags must be explicit: %+v", caps)
			}
			if want, checked := wantResume[agent.Name]; checked && (caps.ResumeKeepsContext == nil || *caps.ResumeKeepsContext != want) {
				t.Fatal("resume context flag did not preserve the expected boolean")
			}
			if agent.Name == "claude" && (caps.Login == nil || *caps.Login != (wire.AgentLogin{Where: "tui", Command: "/login"}) ||
				caps.SayHi == nil || caps.SayHi.Offered || caps.SayHi.Reason != "billing_risk") {
				t.Fatalf("Claude login or automatic greeting capability is wrong: %+v", caps)
			}
			if agent.Name == "claude" {
				payload, err := json.Marshal(caps.SayHi)
				if err != nil || !bytes.Contains(payload, []byte(`"offered":false`)) {
					t.Fatalf("explicit unavailability must serialize: %s", payload)
				}
			}
		})
	}
	if !hasLimit {
		t.Fatal("fixture is missing a permission mode with limits")
	}
}
