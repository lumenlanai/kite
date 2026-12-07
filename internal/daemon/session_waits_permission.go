package daemon

import "github.com/lumenlanai/kite/wire"

func permissionOptionDecision(kind string) wire.Decision {
	switch kind {
	case "allow_once":
		return wire.DecisionAllowOnce
	case "allow_always":
		return wire.DecisionAllowAlways
	case "reject_once":
		return wire.DecisionDenyOnce
	case "reject_always":
		return wire.DecisionDenyAlways
	default:
		return ""
	}
}
