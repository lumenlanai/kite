package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
)

// dshPatchEntry 是 DeepSeek 运行包的插件配置补丁里的一项（headless 选型与团队通道共用，定义在 daemonext）。
type dshPatchEntry = daemonext.DSHPatchEntry

func stageDSHPatch(tempDir string, patch []dshPatchEntry) ([]string, func(), error) {
	none := func() {} // 出错时也交回能直接调用的清理函数：调用方常把它覆盖进已经 defer 的变量。
	body, err := yaml.Marshal(patch)
	if err != nil {
		return nil, none, err
	}
	dir, err := os.MkdirTemp(tempDir, "kite-headless-selection-*")
	if err != nil {
		return nil, none, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "selection.yaml")
	if err := os.WriteFile(path, body, 0600); err != nil {
		cleanup()
		return nil, none, err
	}
	return []string{"--patch", path}, cleanup, nil
}

func dshACPLaunchEntry(provider, model string) dshPatchEntry {
	return dshPatchEntry{ID: "acp", Name: "@deepseek-ai/dsh-acp", Config: map[string]string{"provider": provider, "model": model}}
}

// dshSavedKeyEnv 是云鸢保存的 DeepSeek 钥匙交给 DSH 时用的变量名。DSH 先查自己的登录文件、再查启动环境：
// 沿用 DEEPSEEK_API_KEY 时，登录文件里的同名项会盖住保存的这把。
const dshSavedKeyEnv = "KITE_DEEPSEEK_API_KEY"

// dshACPPatch 是一次对话启动要叠加的全部配置：选定的模型，以及保存钥匙来源下的专用变量名。
func dshACPPatch(ctx context.Context, cmd *exec.Cmd, vendor string, extraArgs []string, launch *managedLaunch, savedKey, selected bool, provider, model string) (patch []dshPatchEntry) {
	if selected {
		patch = []dshPatchEntry{dshACPLaunchEntry(provider, model)}
	}
	if savedKey {
		patch = append(patch, dshSavedKeyPatch(headlessSelectionSource{ctx: ctx, vendor: vendor, dir: cmd.Dir, env: cmd.Env,
			extraArgs: extraArgs, profile: "acp", savedKey: true, launch: launch})...)
	}
	return patch
}

// dshSavedKeyPatch 把读 DeepSeek 钥匙的三个插件指到 dshSavedKeyEnv。补丁会整项替换 config，所以先带上现有配置；
// 读不到配置时只写变量名。明文 apiKey 一项去掉：它优先于变量名，也不能落进补丁文件。
func dshSavedKeyPatch(source headlessSelectionSource) []dshPatchEntry {
	configs := headlessDumpConfigs(source)
	var patch []dshPatchEntry
	for _, plugin := range [][2]string{
		{"llm-deepseek", "@deepseek-ai/dsh-llm-deepseek-api-key"},
		{"web-search-deepseek", "@deepseek-ai/dsh-web-search-deepseek"},
		{"web-deepseek-api", "@deepseek-ai/dsh-web-deepseek-api"},
	} {
		config := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if current := configs[plugin[0]]; current != nil {
			for i := 0; i+1 < len(current.Content); i += 2 {
				if current.Content[i].Value != "apiKey" {
					config.Content = append(config.Content, current.Content[i], current.Content[i+1])
				}
			}
		}
		setHeadlessSelectionField(config, "apiKeyEnv", dshSavedKeyEnv)
		patch = append(patch, dshPatchEntry{ID: plugin[0], Name: plugin[1], Config: config})
	}
	return patch
}

func dshModelPair(raw string) (provider, model string, ok bool) {
	var pair []string
	if json.Unmarshal([]byte(raw), &pair) != nil || len(pair) != 2 || pair[0] == "" || pair[1] == "" {
		return "", "", false
	}
	return pair[0], pair[1], true
}
