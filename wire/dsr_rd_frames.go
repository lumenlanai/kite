package wire

func dsrRDFrames() map[Type]any {
	return map[Type]any{TypeAgentReadiness: AgentReadiness{}, TypeAgentReadinessCheck: AgentReadinessCheck{}}
}
