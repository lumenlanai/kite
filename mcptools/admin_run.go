package sessiontools

const (
	RequestAdminRun = "kite_request_admin_run"
	GetAdminRun     = "kite_get_admin_run"
	CancelAdminRun  = "kite_cancel_admin_run"
)

func AdminRunTools() []Tool {
	str := map[string]any{"type": "string"}
	tool := func(name, description string, readOnly bool, fields map[string]any, required ...string) Tool {
		return Tool{
			Name: name, Description: description, Annotations: &ToolAnnotations{ReadOnlyHint: readOnly},
			InputSchema: map[string]any{"type": "object", "properties": fields, "required": required, "additionalProperties": false},
		}
	}
	return []Tool{
		tool(RequestAdminRun, "Ask to run one administrator (sudo) operation on a computer the user owns. Only templates listed under adminRun.templates in kite_get_machine_settings are accepted. You never see or type the password: the user reviews the exact command in Waiting for you and confirms there, typing the computer's password when it asks. Returns runId; follow it with kite_get_admin_run.", false, map[string]any{
			"machineId": str, "template": str,
			"args":           map[string]any{"type": "object", "additionalProperties": str},
			"idempotencyKey": str,
		}, "machineId", "template"),
		tool(GetAdminRun, "Read one administrator operation you asked for: state is preparing / requested (waiting for the user) / awaiting_password / running / succeeded / failed / auth_failed / timeout / cancelled / machine_offline / daemon_restarted / expired / stale. meaning says what to tell the user. Do not ask again after auth_failed or cancelled without the user saying so.", true, map[string]any{
			"runId": str, "waitSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 60},
		}, "runId"),
		tool(CancelAdminRun, "Cancel an administrator operation you asked for. If it is already running, Kite asks it to stop; exitConfirmed says whether it did.", false, map[string]any{"runId": str}, "runId"),
	}
}

func AdminRunToolForMethod(method string) string {
	switch method {
	case RequestAdminRun, GetAdminRun, CancelAdminRun:
		return method
	}
	return ""
}
