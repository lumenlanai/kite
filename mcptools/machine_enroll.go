package sessiontools

// machine_enroll.go —— 接入新电脑的授权进「等你决定」：单一来源的工具定义。
//
// 两件工具同时出现在 relay 的智能体 MCP 与对话本地 MCP 里；发起只限有人在看的对话，或带 sessions.write 的
// 远程凭据。凭证只出现一次（start 的返回里），之后由智能体交给那台电脑的安装脚本，不写进记忆与文件。

const (
	// StartMachineEnrollment 签发一张接入凭证（一次性、10 分钟、绑本账号与发起的对话），返回 requestId、
	// 凭证与两条安装命令。
	StartMachineEnrollment = "kite_start_machine_enrollment"
	// GetMachineEnrollment 按 requestId 查询本次接入状态。
	GetMachineEnrollment = "kite_get_machine_enrollment"
)

// MachineEnrollTools 是「接入新电脑」两件工具的名称、描述与 schema（给智能体看的英文）。
func MachineEnrollTools() []Tool {
	obj := func(p map[string]any, required ...string) map[string]any {
		if required == nil {
			required = []string{}
		}
		return map[string]any{"type": "object", "properties": p, "required": required, "additionalProperties": false}
	}
	return []Tool{
		{
			Name:        StartMachineEnrollment,
			Annotations: Mutating(),
			Description: "Start connecting one computer to this account and return requestId, a one-time ticket and the install command for unix and windows. " +
				"Use it only when the user asked to connect a computer that list_machines does not show. " +
				"Give the ticket only to that computer's install command: never write it into memory or a file, never paste it anywhere else, and never show it to the user. " +
				"After the command runs, tell the user to allow this computer under Waiting for you in Kite, then poll get_machine_enrollment. " +
				"The ticket is one-time and expires in 10 minutes; machine_enroll_unavailable means the computer version installed by this Kite does not support it yet — tell the user to update the computer first, do not work around it. " +
				"too_many_pending means several unused tickets are already open: finish or let them expire before starting another. " +
				"Retry with the same idempotencyKey within 10 minutes returns the same result; a new enrollment needs a new key.",
			InputSchema: obj(map[string]any{"idempotencyKey": map[string]any{"type": "string", "maxLength": 160, "description": "Optional. The same key within 10 minutes returns the same requestId, ticket and install commands. Change it to start a different enrollment."}}),
		},
		{
			Name:        GetMachineEnrollment,
			Annotations: ReadOnly(),
			Description: "Read where one enrollment request stands: status is waiting_user (the user has not acted yet), approving (the user allowed it and the account service call is in progress), approved, enrolled (the computer is connected), rejected, expired or failed, plus code when it failed, hostname and os of the computer, machineId only once enrolled, and expiresAt. " +
				"Never tell the user the computer is connected before status is enrolled. rejected and expired are not failures to retry by yourself: ask the user first. " +
				"machine_quota_exceeded means the account has no slot for a new computer. A request that this Kite restarted past is gone and returns not_found, so start again.",
			InputSchema: obj(map[string]any{"requestId": map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": "The requestId returned by start_machine_enrollment."}}, "requestId"),
		},
	}
}

// IsMachineEnroll 报告这个名字是不是本组工具。
func IsMachineEnroll(name string) bool {
	return name == StartMachineEnrollment || name == GetMachineEnrollment
}

// MachineEnrollToolForMethod 把转发方法名映射回工具名；不是本组返回空。
func MachineEnrollToolForMethod(method string) string {
	switch Canonical(method) {
	case StartMachineEnrollment:
		return StartMachineEnrollment
	case GetMachineEnrollment:
		return GetMachineEnrollment
	}
	return ""
}
