package relay

import (
	"github.com/lumenlanai/kite/wire"
)

// The compatibility row is a projection of the two independent state tables.
// Discovery and acquisition states cannot alter the key row.
func projectAgentKey(account wire.AgentKeyAccount, machine wire.AgentKeyMachine, actions wire.AgentKeyActions) agentKeyResult {
	out := agentKeyResult{UIRow: 6, Code: "key_retrying", Actions: []string{}}
	switch {
	case machine.State == "M0":
		out.UIRow = 1
		out.Code = "machine_offline"
		return out
	case machine.Code == wire.DSRErrorKeyPlatformUnsupported && account.State != "A0":
		out.UIRow = 5
		out.Code = wire.DSRErrorKeyPlatformUnsupported
	case machine.State == "M1" && account.State != "A0":
		out.UIRow = 3
		out.Code = "injection_update_required"
		out.Actions = append(out.Actions, "update")
	case account.State == "A3" && account.Code == "version_conflict":
		out.UIRow = 6
		out.Code = "key_sync_pending"
	case account.State == "A0":
		out.UIRow = 10
		out.Code = "local_unverified"
		if machine.Local == wire.AgentRuntimeKeyLocalVerified {
			out.Code = "local_config"
		}
		if machine.Local == wire.AgentRuntimeKeyLocalMissing {
			out.UIRow = 11
			out.Code = "local_key_missing"
		}
	case account.State == "A1" && machine.State == "M2":
		out.UIRow = 5
		out.Code = "machine_unavailable"
	case account.State == "A1":
		out.UIRow = 9
		out.Code = "saved_key_provided"
	case account.State == "A2":
		out.UIRow = 7
		out.Code = "key_unusable"
		if view := keyReplyFor(account.Code); view.Row != 0 {
			out.UIRow = view.Row
			out.Code = view.Code
		}
	}
	// Preserve the old row's closed action vocabulary. The new agentKey
	// actions retain the more precise manage/retry choices from the two tables.
	allowed := map[int][]string{3: {"update", "stop"}, 4: {"manage_keytail", "stop"}, 5: {"stop"}, 6: {"retry", "replace", "stop"}, 7: {"replace", "stop"}, 9: {"replace", "stop"}, 10: {"setup"}, 11: {"setup"}}
	out.Actions = []string{}
	choices := allowed[out.UIRow]
	if out.Code == "key_sync_pending" {
		choices = []string{"manage_keytail", "retry", "stop"}
	}
	for _, action := range choices {
		ok := action == "update"
		switch action {
		case "setup":
			ok = actions.CanSetup
		case "replace":
			ok = actions.CanReplace
		case "stop":
			ok = actions.CanStop
		case "manage_keytail":
			ok = actions.CanManage
		case "retry":
			ok = actions.CanRetry
		}
		if ok {
			out.Actions = append(out.Actions, action)
		}
	}

	return out
}
