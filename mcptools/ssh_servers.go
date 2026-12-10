package sessiontools

import "github.com/lumenlanai/kite/kit/agenttext"

const OpenDeviceShell = "kite_open_device_shell"

func openDeviceShellTool() Tool {
	return Tool{
		Name:        OpenDeviceShell,
		Description: agenttext.T(agenttext.ZH, "tool.open_device_shell.desc", nil),
		Annotations: Mutating(),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"machine":  map[string]any{"type": "string", "minLength": 1, "maxLength": 191},
				"serverId": map[string]any{"type": "string", "minLength": 1, "maxLength": 191},
			},
			"oneOf": []map[string]any{
				{"required": []string{"machine"}},
				{"required": []string{"serverId"}},
			},
			"additionalProperties": false,
		},
	}
}

const (
	ListSSHServers       = "kite_list_ssh_servers"
	AddSSHServer         = "kite_add_ssh_server"
	UpdateSSHServer      = "kite_update_ssh_server"
	SetSSHServerState    = "kite_set_ssh_server_state"
	RemoveSSHServer      = "kite_remove_ssh_server"
	RequestSSHCredential = "kite_request_ssh_credential"
	TrustSSHHostKey      = "kite_trust_ssh_host_key"
	RunSSHCommand        = "kite_run_ssh_command"
)

func IsSSHServerTool(name string) bool {
	switch name {
	case ListSSHServers, AddSSHServer, UpdateSSHServer, SetSSHServerState, RemoveSSHServer, RequestSSHCredential, TrustSSHHostKey, RunSSHCommand:
		return true
	default:
		return false
	}
}

func SSHServerTools() []Tool {
	text := map[string]any{"type": "string"}
	version := map[string]any{"type": "integer", "minimum": 1}
	port := map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}
	selector := func() map[string]any {
		return map[string]any{"server": text, "expectedVersion": version, "confirmationToken": text}
	}
	makeTool := func(name, desc string, props map[string]any, required ...string) Tool {
		annotations := Mutating()
		if name == ListSSHServers {
			annotations = ReadOnly()
		}
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return Tool{Name: name, Description: desc, Annotations: annotations, InputSchema: schema}
	}
	scope := map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind"},
		"properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"personal", "team", "org"}}, "teamId": text}}
	update := selector()
	update["name"], update["host"], update["port"], update["username"] = text, text, port, text
	state := selector()
	state["state"] = map[string]any{"type": "string", "enum": []string{"active", "disabled"}}
	return []Tool{
		makeTool(ListSSHServers, agenttext.T(agenttext.ZH, "tool.list_ssh_servers.desc", nil), map[string]any{"cursor": text}),
		makeTool(AddSSHServer, agenttext.T(agenttext.ZH, "tool.add_ssh_server.desc", nil), map[string]any{
			"idempotencyKey": text, "name": text, "host": text, "port": port,
			"username": text, "authMethod": map[string]any{"type": "string", "enum": []string{"password", "key"}},
			"scope": scope, "hostKeyFingerprint": text, "confirmationToken": text,
		}),
		makeTool(UpdateSSHServer, agenttext.T(agenttext.ZH, "tool.update_ssh_server.desc", nil), update),
		makeTool(SetSSHServerState, agenttext.T(agenttext.ZH, "tool.set_ssh_server_state.desc", nil), state),
		makeTool(RemoveSSHServer, agenttext.T(agenttext.ZH, "tool.remove_ssh_server.desc", nil), selector()),
		makeTool(RequestSSHCredential, agenttext.T(agenttext.ZH, "tool.request_ssh_credential.desc", nil), map[string]any{"server": text}, "server"),
		makeTool(TrustSSHHostKey, agenttext.T(agenttext.ZH, "tool.trust_ssh_host_key.desc", nil), map[string]any{"server": text}, "server"),
		makeTool(RunSSHCommand, agenttext.T(agenttext.ZH, "tool.run_ssh_command.desc", nil), map[string]any{
			"server": text, "command": map[string]any{"type": "string", "minLength": 1, "maxLength": 16384},
			"sessionRef": text, "timeoutSec": map[string]any{"type": "integer", "minimum": 1, "maximum": 3600},
			"idempotencyKey": map[string]any{"type": "string", "maxLength": 128}, "decisionId": text,
		}, "server", "command"),
	}
}
