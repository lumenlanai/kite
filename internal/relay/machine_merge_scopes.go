package relay

import (
	"encoding/json"
	"errors"
)

// replaceMachineID swaps from for to in a list, keeps order and drops duplicates.
func replaceMachineID(ids []string, from, to string) ([]string, bool) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	changed := false
	for _, id := range ids {
		if id == from {
			id, changed = to, true
		}
		if seen[id] {
			changed = true
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, changed
}

func hasMachineID(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// replaceMachineCredentialScope only touches explicitly listed ranges: unrestricted,
// exhausted and malformed ranges are never widened by a merge.
func replaceMachineCredentialScope(raw json.RawMessage, from, to string) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, false, errors.New("invalid credential payload")
	}
	scope := decodeCredentialMachines(raw)
	if scope.mode != modeListed || !hasMachineID(scope.ids, from) {
		return raw, false, nil
	}
	ids, _ := replaceMachineID(scope.ids, from, to)
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, false, err
	}
	fields["machines"] = list
	fields["machineMode"] = json.RawMessage(`"listed"`)
	out, err := json.Marshal(fields)
	return out, true, err
}

// replaceMachineGrantList keeps the strict list semantics: an empty list stays empty.
func replaceMachineGrantList(raw json.RawMessage, from, to string) (json.RawMessage, bool, error) {
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil || ids == nil {
		return nil, false, errors.New("invalid grant machines")
	}
	if !hasMachineID(ids, from) {
		return raw, false, nil
	}
	next, _ := replaceMachineID(ids, from, to)
	out, err := json.Marshal(next)
	return out, true, err
}

// replaceMachineDeviceScope moves an undelivered device authorization's range.
func replaceMachineDeviceScope(raw json.RawMessage, from, to string) (json.RawMessage, bool, error) {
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
	if (status != "pending" && status != "allowed") || !hasMachineID(ids, from) {
		return raw, false, nil
	}
	next, _ := replaceMachineID(ids, from, to)
	fields["machines"], _ = json.Marshal(next)
	out, err := json.Marshal(fields)
	return out, true, err
}
