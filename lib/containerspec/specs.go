package containerspec

// Spec is the shared contract for one managed agent. Credentials are never data in this table.
type Spec struct {
	Agent, SessionAgent, Model, Spec, Workdir, DefaultChannel, ByokKeyAgent, KeyEnv, BaseURLEnv string
	Persist, PersistExclude, ComputeCategory, Channels                                          []string
	HostedRun, PersistsAgentAccounts                                                            bool
}

var Specs = []Spec{
	{Agent: "deepseek-harness", SessionAgent: "deepseek", Persist: []string{"/workspace", "/home/kite/.dsh"}, PersistExclude: []string{"**/.env", "**/.env.*", "**/.credentials.yaml*"}, Spec: "1c2g", ComputeCategory: []string{"economy", "general"}, Workdir: "/workspace", Channels: []string{"platform", "byok", "team"}, DefaultChannel: "platform", ByokKeyAgent: "deepseek", KeyEnv: "DEEPSEEK_API_KEY", BaseURLEnv: "DEEPSEEK_BASE_URL", HostedRun: true},
	{Agent: "opencode", SessionAgent: "opencode", PersistsAgentAccounts: true, Model: "deepseek/deepseek-flash", Persist: []string{"/workspace", "/home/kite/.config/opencode", "/home/kite/.local/share/opencode", "/home/kite/.local/state/opencode"}, PersistExclude: []string{"/home/kite/.local/share/opencode/auth.json"}, Spec: "1c2g", ComputeCategory: []string{"economy", "general"}, Workdir: "/workspace", Channels: []string{"byok"}, DefaultChannel: "byok", ByokKeyAgent: "deepseek", KeyEnv: "DEEPSEEK_API_KEY"},
}

func For(agent string) (Spec, bool) {
	for _, spec := range Specs {
		if spec.Agent == agent {
			return spec, true
		}
	}
	return Spec{}, false
}
func ChannelAllowed(agent, channel string) bool {
	spec, ok := For(agent)
	if !ok {
		return false
	}
	for _, candidate := range spec.Channels {
		if candidate == channel {
			return true
		}
	}
	return false
}
