package relay

import (
	"encoding/json"
	"errors"
)

// removeMachineCredentialScope preserves unrelated payload fields and writes an
// explicit mode so deleting the final listed machine can never mean unrestricted.
func removeMachineCredentialScope(raw json.RawMessage, machineID string) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false, errors.New("invalid credential payload")
	}
	scope := decodeCredentialMachines(raw)
	switch scope.mode {
	case modeAll:
		// Legacy unrestricted credentials are left unchanged.
		return raw, false, nil
	case modeExhausted:
		return raw, false, nil
	case modeListed:
		remaining := make([]string, 0, len(scope.ids))
		removed := false
		for _, id := range scope.ids {
			if id == machineID {
				removed = true
				continue
			}
			remaining = append(remaining, id)
		}
		if !removed {
			return raw, false, nil
		}
		ids, err := json.Marshal(remaining)
		if err != nil {
			return nil, false, err
		}
		fields["machines"] = ids
		if len(remaining) == 0 {
			fields["machineMode"] = json.RawMessage(`"exhausted"`)
		} else {
			fields["machineMode"] = json.RawMessage(`"listed"`)
		}
		out, err := json.Marshal(fields)
		return out, true, err
	default:
		// A bad range never acquires wider authority during cleanup.
		fields["machineMode"] = json.RawMessage(`"exhausted"`)
		fields["machines"] = json.RawMessage(`[]`)
		out, err := json.Marshal(fields)
		return out, true, err
	}
}

// removeMachineGrantList preserves an empty list rather than passing it through
// the grant-creation normalizer that automatically populates machines.
func removeMachineGrantList(raw json.RawMessage, machineID string) (json.RawMessage, bool, error) {
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil || ids == nil {
		return nil, false, errors.New("invalid grant machines")
	}
	remaining := make([]string, 0, len(ids))
	removed := false
	for _, id := range ids {
		if id == machineID {
			removed = true
			continue
		}
		remaining = append(remaining, id)
	}
	if !removed {
		return raw, false, nil
	}
	out, err := json.Marshal(remaining)
	return out, true, err
}

// removeMachineDeviceScope invalidates an undelivered device authorization
// when removing its final explicitly listed machine.
func removeMachineDeviceScope(raw json.RawMessage, machineID string) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false, errors.New("invalid device payload")
	}
	var ids []string
	if value, ok := fields["machines"]; ok {
		if err := json.Unmarshal(value, &ids); err != nil {
			return nil, false, err
		}
	}
	var status string
	if value, ok := fields["status"]; ok {
		if err := json.Unmarshal(value, &status); err != nil {
			return nil, false, err
		}
	}
	if status != "pending" && status != "allowed" {
		return raw, false, nil
	}
	remaining := make([]string, 0, len(ids))
	removed := false
	for _, id := range ids {
		if id == machineID {
			removed = true
			continue
		}
		remaining = append(remaining, id)
	}
	if !removed {
		return raw, false, nil
	}
	fields["machines"], _ = json.Marshal(remaining)
	if len(remaining) == 0 {
		fields["status"] = json.RawMessage(`"denied"`)
	}
	out, err := json.Marshal(fields)
	return out, true, err
}
