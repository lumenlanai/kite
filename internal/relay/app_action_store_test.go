package relay

import (
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
)

func TestAppActionCarrierMustBeExplicit(t *testing.T) {
	base := ext.ActionStartParams{MachineID: "m1", Workspace: "/work", Agent: "agent", Model: "model", Effort: "high"}
	resolved, missing, err := appLaunchCarrier(base)
	if err != nil || len(missing) != 0 || !resolved.TierResolved {
		t.Fatalf("complete carrier: %#v %v %v", resolved, missing, err)
	}
	incomplete := base
	incomplete.Model = ""
	incomplete.Workspace = "relative"
	_, missing, err = appLaunchCarrier(incomplete)
	if err == nil || err.Error() != "host_carrier_required" || strings.Join(missing, ",") != "workspace,model" {
		t.Fatalf("missing carrier: %v %v", missing, err)
	}
	conflict := base
	conflict.Tier = "design"
	if _, _, err := appLaunchCarrier(conflict); err == nil || err.Error() != "host_carrier_conflict" {
		t.Fatalf("conflicting carrier: %v", err)
	}
	tier := ext.ActionStartParams{MachineID: "m1", Workspace: "/work", Tier: "design"}
	if p, _, err := appLaunchCarrier(tier); err != nil || p.TierResolved {
		t.Fatalf("tier must resolve through dispatch: %#v %v", p, err)
	}
}
