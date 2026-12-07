package relay

import "encoding/json"

type machineMode uint8

const (
	modeInvalid machineMode = iota
	modeAll
	modeListed
	modeExhausted
)

// credentialMachines keeps an exhausted machine range distinct from unrestricted.
// Unknown, malformed and zero values deny every machine.
type credentialMachines struct {
	mode machineMode
	ids  []string
}

func (m credentialMachines) Unrestricted() bool { return m.mode == modeAll }
func (m credentialMachines) Exhausted() bool {
	return m.mode != modeAll && !(m.mode == modeListed && len(m.ids) > 0)
}

// decodeCredentialMachines is the sole legacy compatibility boundary: only a
// missing mode is interpreted as the historical empty-list-means-all format.
func decodeCredentialMachines(raw json.RawMessage) credentialMachines {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return credentialMachines{}
	}
	var ids []string
	if value, ok := fields["machines"]; ok {
		if json.Unmarshal(value, &ids) != nil {
			return credentialMachines{}
		}
	}
	value, present := fields["machineMode"]
	if !present {
		if len(ids) == 0 {
			return credentialMachines{mode: modeAll}
		}
		return credentialMachines{mode: modeListed, ids: ids}
	}
	var mode string
	if json.Unmarshal(value, &mode) != nil {
		return credentialMachines{}
	}
	switch mode {
	case "all":
		return credentialMachines{mode: modeAll}
	case "listed":
		return credentialMachines{mode: modeListed, ids: ids}
	case "exhausted":
		return credentialMachines{mode: modeExhausted}
	default:
		return credentialMachines{}
	}
}
