package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func claudeSignedInByState(home string) bool {
	for _, p := range claudeStateFiles(home) {
		if claudeStateDeclaresLogin(p) {
			return true
		}
	}
	return false
}

func readClaudeAgentDefaults(home string, workspace ...string) (model, effort string) {
	configDir := claudeConfigDir(home)
	paths := []string{filepath.Join(configDir, "settings.json")}
	if len(workspace) > 0 && workspace[0] != "" {
		paths = append(paths, filepath.Join(workspace[0], ".claude", "settings.json"), filepath.Join(workspace[0], ".claude", "settings.local.json"))
	}
	// Managed/enterprise selection can include remote policy, MDM and OS registry.
	// Never claim a file-derived value when that higher tier cannot be verified read-only.
	if runtime.GOOS != "linux" || os.Getenv("CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST") != "" {
		return "", ""
	}
	for _, path := range []string{"/etc/claude-code/managed-settings.json", "/etc/claude-code/managed-settings.d", filepath.Join(configDir, "managed-settings.json")} {
		if _, e := fsCall(500*time.Millisecond, func() (os.FileInfo, error) { return os.Stat(path) }); !os.IsNotExist(e) {
			return "", ""
		}
	}

	values := map[string]string{"ANTHROPIC_MODEL": os.Getenv("ANTHROPIC_MODEL"), "ANTHROPIC_DEFAULT_MODEL": os.Getenv("ANTHROPIC_DEFAULT_MODEL"), "CLAUDE_CODE_EFFORT_LEVEL": os.Getenv("CLAUDE_CODE_EFFORT_LEVEL")}
	for _, path := range paths {
		data, e := readRunOptionsFile(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return "", ""
		}
		var cfg struct {
			Model           string            `json:"model"`
			Env             map[string]string `json:"env"`
			AvailableModels json.RawMessage   `json:"availableModels"`
			DeniedModels    json.RawMessage   `json:"deniedModels"`
		}
		if json.Unmarshal(data, &cfg) != nil || len(cfg.AvailableModels) > 0 || len(cfg.DeniedModels) > 0 {
			return "", ""
		}
		if cfg.Model != "" {
			model = cfg.Model
		}
		for key := range values {
			if value, ok := cfg.Env[key]; ok {
				values[key] = value
			}
		}
	}
	if v := values["ANTHROPIC_MODEL"]; v != "" {
		model = v
	}
	if model == "" {
		model = values["ANTHROPIC_DEFAULT_MODEL"]
	}
	effort = values["CLAUDE_CODE_EFFORT_LEVEL"]
	return model, effort
}

// claudeEffectiveEnvSetting resolves a Claude env setting with process environment taking
// precedence over settings files. The bool distinguishes an explicit value (including empty)
// from an absent setting so compatibility defaults never overwrite user intent.
func claudeEffectiveEnvSetting(home, workspace, key string) (string, bool) {
	if v, ok := os.LookupEnv(key); ok {
		return v, true
	}
	paths, _ := vendorSettingsFiles("claude-code", home, workspace)
	value := ""
	found := false
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s struct {
			Env map[string]string `json:"env"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			continue
		}
		if v, ok := s.Env[key]; ok {
			value = v
			found = true
		}
	}
	return value, found
}

// claudeEffectiveBaseURL resolves the effective ANTHROPIC_BASE_URL. Empty means the official
// default endpoint.
func claudeEffectiveBaseURL(home, workspace string) string {
	if value := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")); value != "" {
		return value
	}
	paths, _ := vendorSettingsFiles("claude-code", home, workspace)
	value := ""
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var settings struct {
			Env map[string]string `json:"env"`
		}
		if json.Unmarshal(b, &settings) == nil {
			if candidate := strings.TrimSpace(settings.Env["ANTHROPIC_BASE_URL"]); candidate != "" {
				value = candidate
			}
		}
	}
	return value
}
