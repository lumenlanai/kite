package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
)

// dshPatchEntry 是 DeepSeek 运行包的插件配置补丁里的一项（headless 选型与团队通道共用，定义在 daemonext）。
type dshPatchEntry = daemonext.DSHPatchEntry

func stageDSHPatch(tempDir string, patch []dshPatchEntry) ([]string, func(), error) {
	body, err := yaml.Marshal(patch)
	if err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp(tempDir, "kite-headless-selection-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "selection.yaml")
	if err := os.WriteFile(path, body, 0600); err != nil {
		cleanup()
		return nil, nil, err
	}
	return []string{"--patch", path}, cleanup, nil
}

func dshACPLaunchEntry(provider, model string) dshPatchEntry {
	return dshPatchEntry{ID: "acp", Name: "@deepseek-ai/dsh-acp", Config: map[string]string{"provider": provider, "model": model}}
}

func dshModelPair(raw string) (provider, model string, ok bool) {
	var pair []string
	if json.Unmarshal([]byte(raw), &pair) != nil || len(pair) != 2 || pair[0] == "" || pair[1] == "" {
		return "", "", false
	}
	return pair[0], pair[1], true
}
