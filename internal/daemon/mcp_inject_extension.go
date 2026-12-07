package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
)

func writePiMCPExtension(flag string, servers []mcpServerCommand) (mcpArgsResult, error) {
	config := make(map[string]any, len(servers))
	for _, server := range servers {
		entry := map[string]any{"command": server.command, "args": append([]string{}, server.args...), "exposure": "direct"}
		env := make(map[string]string, len(server.envVars)+2)
		for _, key := range server.envVars {
			env[key] = "${" + key + "}"
		}
		if _, set := server.env[mcpSessionKeyEnv]; set {
			env[mcpSessionKeyEnv] = "${" + mcpSessionKeyEnv + "}"
		}
		if edition, set := server.env[daemonEditionEnv]; set {
			env[daemonEditionEnv] = edition
		}
		if len(env) != 0 {
			entry["env"] = env
		}
		config[server.name] = entry
	}
	data, err := json.Marshal(config)
	if err != nil {
		return mcpArgsResult{}, err
	}

	// Load the extension once per process. The generated file contains env
	// references, and the CLI expands them when it starts each stdio server.
	body := `export default function registerTools(pi) {
  for (const [name, config] of Object.entries(` + string(data) + `)) {
    pi.registerMcpServer(name, config);
  }
}
`
	dir, err := stageSessionMCPFile("bridge.ts", []byte(body))
	if err != nil {
		return mcpArgsResult{}, err
	}
	return mcpArgsResult{args: []string{flag, filepath.Join(dir, "bridge.ts")}, cleanupDir: dir}, nil
}

func stageSessionMCPFile(name string, data []byte) (string, error) {
	dir, err := os.MkdirTemp("", "kite-session-tools-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
