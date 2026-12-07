package wire

// LegacyAgentInstallFields 从安装状态和原因码推导兼容字段。
// 只用于 relay 向未声明 agent.runtime.v1 的接收方生成出站投影；
// daemon 上报与 relay 存储的原始状态、原因码不变。
// 空状态与 installing 兼容 N2 状态机接入前的 agent.install.v1 安装器。
func LegacyAgentInstallFields(state, reason string) (install, installReason string) {
	switch state {
	case AgentInstallStatePreparing, AgentInstallStateRepairing, AgentInstalling:
		return AgentInstalling, ""
	case AgentInstallStateFailed:
		switch reason {
		case AgentInstallReasonNodeMissing, AgentInstallReasonDownload,
			AgentInstallReasonIntegrity, AgentInstallReasonInstall,
			AgentInstallReasonSelfCheck, AgentInstallReasonSwitch:
			return AgentInstallFailed, reason
		default:
			return AgentInstallFailed, ""
		}
	default:
		// absent/ready/updating/updateFailed 以及未知状态均不暴露后台失败给旧 web。
		return "", ""
	}
}
