package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// Trust only the canonical working directory for this process. Never broaden trust
// to HOME or the filesystem root; inability to resolve a path leaves it untrusted.
func codexWorkspaceTrustArgs(workspace string, strict bool) []string {
	if strict || workspace == "" {
		return nil
	}
	path, err := filepath.Abs(workspace)
	if err != nil {
		return nil
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil || path == filepath.Dir(path) {
		return nil
	}
	home := userHome()
	if home == "" {
		return nil
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil || path == home {
		return nil
	}
	key, err := json.Marshal(path)
	if err != nil {
		return nil
	}
	// 必须写成内联表：codex 的 -c 按点拆键路径，`projects."<路径>".trust_level` 里的引号不会被当成
	// TOML 引号键，信任不生效（0.161.0 / 0.167.0 实测仍报「项目目录未信任」）。内联表与用户
	// config.toml 里已有的 projects 合并，不覆盖别的目录的信任；路径里带点也不受影响。
	return []string{"-c", "projects={" + string(key) + "={trust_level=\"trusted\"}}"}
}

// codexTrustProfileAllowed：用户自己选了配置档、或明确把这个目录标成不信任时，不替他改信任。
func codexTrustProfileAllowed(dir, workspace string, args []string) bool {
	for _, arg := range args {
		key, _, hasValue := strings.Cut(arg, "=")
		key = strings.TrimSpace(key)
		if strings.HasPrefix(arg, "-p") || arg == "--profile" || strings.HasPrefix(arg, "--profile=") || (hasValue && key == "profile") || (hasValue && strings.HasPrefix(key, "projects.") && strings.HasSuffix(key, ".trust_level")) {
			return false
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	var config struct {
		Profile  string `toml:"profile"`
		Projects map[string]struct {
			TrustLevel string `toml:"trust_level"`
		} `toml:"projects"`
	}
	if toml.Unmarshal(raw, &config) != nil || config.Profile != "" {
		return false
	}
	current, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return false
	}
	current, err = filepath.Abs(current)
	if err != nil {
		return false
	}
	for project, setting := range config.Projects {
		if setting.TrustLevel != "untrusted" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(project)
		if err != nil {
			continue
		}
		resolved, err = filepath.Abs(resolved)
		if err == nil && resolved == current {
			return false
		}
	}
	return true
}
