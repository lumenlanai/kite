package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
)

const (
	dshACPDefaultProvider = "deepseek-official"
	dshACPDefaultModel    = "deepseek-flash"
	dshACPLegacyModel     = "deepseek-v4-flash"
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

func dshModelPairValue(provider, model string) string {
	raw, _ := json.Marshal([]string{provider, model})
	return string(raw)
}

// dshACPLaunchModel picks the model overlay for a non-team managed DSH ACP process.
// Explicit selections and valid stored selections win; otherwise the supported default
// replaces the upstream stale default unless the user's own DSH patch files configure acp.
func dshACPLaunchModel(resume bool, requested, stored string, localOverride bool) (provider, model, raw string, ok bool) {
	if !resume && requested != "" {
		if p, m, paired := dshModelPair(requested); paired {
			return p, m, dshModelPairValue(p, m), true
		}
		return dshACPDefaultProvider, requested, dshModelPairValue(dshACPDefaultProvider, requested), true
	}
	if resume {
		if p, m, paired := dshModelPair(stored); paired && !(p == dshACPDefaultProvider && m == dshACPLegacyModel) {
			return p, m, stored, true
		}
	}
	if localOverride {
		return "", "", "", false
	}
	return dshACPDefaultProvider, dshACPDefaultModel, dshModelPairValue(dshACPDefaultProvider, dshACPDefaultModel), true
}

func dshManagedACPPatch(ctx context.Context, cmd *exec.Cmd, vendor string, extraArgs []string, launch *managedLaunch, savedKey, resume bool, requested string, stored *string) (bool, func(), error) {
	none := func() {}
	original := ""
	if stored != nil {
		original = *stored
	}
	configured := dshUserACPModelConfigured(cmd.Env, cmd.Dir)
	provider, model, raw, selected := dshACPLaunchModel(resume, requested, original, configured)
	if selected && resume && stored != nil {
		*stored = raw
	}
	if !selected && !savedKey {
		return selected, none, nil
	}
	patch := dshACPPatch(ctx, cmd, vendor, extraArgs, launch, savedKey, selected, provider, model)
	if len(patch) == 0 {
		return selected, none, nil
	}
	args, cleanup, err := stageDSHPatch("", patch)
	if err != nil {
		return selected, none, err
	}
	cmd.Args = append(cmd.Args, args...)
	return selected, cleanup, nil
}

func dshACPDefaultPatch(env []string, workdir string) []dshPatchEntry {
	if dshUserACPModelConfigured(env, workdir) {
		return nil
	}
	return []dshPatchEntry{dshACPLaunchEntry(dshACPDefaultProvider, dshACPDefaultModel)}
}

// dshUserACPModelConfigured reports whether the user's own DSH patch files set the
// acp provider or model. DSH applies bundle, profile, home, then --patch layers, so an
// unconditional default --patch would override those local choices. Reading the two
// user patch files avoids starting another Node process just to inspect them.
func dshUserACPModelConfigured(env []string, workdir string) bool {
	home := dshHomePath(env)
	if home == "" {
		return false
	}
	if !filepath.IsAbs(home) && workdir != "" {
		home = filepath.Join(workdir, home)
	}
	for _, path := range []string{
		filepath.Join(home, "profiles", "acp", "cordis.patch.yml"),
		filepath.Join(home, "cordis.patch.yml"),
	} {
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var doc yaml.Node
		if yaml.Unmarshal(body, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.SequenceNode {
			continue
		}
		for _, entry := range doc.Content[0].Content {
			if dshPatchEntrySetsACPModel(entry) {
				return true
			}
		}
	}
	return false
}

func dshHomePath(env []string) string {
	home := strings.TrimSpace(dshEnvValue(env, "DSH_HOME"))
	userHome := strings.TrimSpace(dshEnvValue(env, "HOME"))
	if userHome == "" {
		userHome = strings.TrimSpace(dshEnvValue(env, "USERPROFILE"))
	}
	if home == "" {
		if userHome == "" {
			userHome, _ = os.UserHomeDir()
		}
		if userHome == "" {
			return ""
		}
		return filepath.Join(userHome, ".dsh")
	}
	if home == "~" || strings.HasPrefix(home, "~/") || strings.HasPrefix(home, "~\\") {
		if userHome == "" {
			userHome, _ = os.UserHomeDir()
		}
		if userHome == "" {
			return ""
		}
		if home == "~" {
			return userHome
		}
		return filepath.Join(userHome, home[2:])
	}
	return home
}

func dshEnvValue(env []string, key string) string {
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}

func dshPatchEntrySetsACPModel(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	var id string
	var config, insert *yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		switch node.Content[i].Value {
		case "id":
			if node.Content[i+1].Kind == yaml.ScalarNode {
				id = node.Content[i+1].Value
			}
		case "config":
			config = node.Content[i+1]
		case "insert":
			insert = node.Content[i+1]
		}
	}
	if id == "acp" && config != nil && config.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(config.Content); i += 2 {
			key := config.Content[i].Value
			value := config.Content[i+1]
			if (key == "provider" || key == "model") && value.Kind == yaml.ScalarNode &&
				value.Tag != "!!null" && strings.TrimSpace(value.Value) != "" {
				return true
			}
		}
	}
	if insert != nil && insert.Kind == yaml.SequenceNode {
		for _, child := range insert.Content {
			if dshPatchEntrySetsACPModel(child) {
				return true
			}
		}
	}
	return false
}
