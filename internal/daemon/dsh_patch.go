package daemon

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/ext/daemonext"
)

const (
	dshACPDefaultProvider = "deepseek-official"
	dshACPDefaultModel    = "deepseek-flash"
	dshACPLegacyModel     = "deepseek-v4-flash"
	dshACPPluginName      = "@deepseek-ai/dsh-acp"
	dshUserPatchMaxBytes  = 1 << 20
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
	return dshPatchEntry{ID: "acp", Name: dshACPPluginName, Config: map[string]string{"provider": provider, "model": model}}
}

func dshACPLaunchEntryWithConfig(provider, model string, userConfig *yaml.Node) dshPatchEntry {
	config := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if userConfig != nil && userConfig.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(userConfig.Content); i += 2 {
			if key := userConfig.Content[i].Value; key != "provider" && key != "model" {
				config.Content = append(config.Content, userConfig.Content[i], userConfig.Content[i+1])
			}
		}
	}
	setHeadlessSelectionField(config, "provider", provider)
	setHeadlessSelectionField(config, "model", model)
	return dshPatchEntry{ID: "acp", Name: dshACPPluginName, Config: config}
}

// dshSavedKeyEnv 是云鸢保存的 DeepSeek 钥匙交给 DSH 时用的变量名。DSH 先查自己的登录文件、再查启动环境：
// 沿用 DEEPSEEK_API_KEY 时，登录文件里的同名项会盖住保存的这把。
const dshSavedKeyEnv = "KITE_DEEPSEEK_API_KEY"

// dshACPPatch 是一次对话启动要叠加的全部配置：选定的模型，以及保存钥匙来源下的专用变量名。
func dshACPPatch(ctx context.Context, cmd *exec.Cmd, vendor string, extraArgs []string, launch *managedLaunch, savedKey, selected bool, provider, model string, userConfig *yaml.Node) (patch []dshPatchEntry) {
	if selected {
		patch = []dshPatchEntry{dshACPLaunchEntryWithConfig(provider, model, userConfig)}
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

func dshACPModelIsLegacy(raw string) bool {
	provider, model, ok := dshModelPair(raw)
	return ok && provider == dshACPDefaultProvider && model == dshACPLegacyModel
}

func dshACPStoredModelValid(raw string) bool {
	_, _, ok := dshModelPair(raw)
	return ok && !dshACPModelIsLegacy(raw)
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
	if resume && dshACPStoredModelValid(stored) {
		p, m, _ := dshModelPair(stored)
		return p, m, stored, true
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
	userConfig := dshUserACPConfig(cmd.Env, cmd.Dir)
	configured := dshACPConfigConfigured(userConfig)
	provider, model, raw, selected := dshACPLaunchModel(resume, requested, original, configured)
	if selected && resume && stored != nil {
		*stored = raw
	}
	restoreStored := resume && dshACPStoredModelValid(original)
	if !selected && !savedKey {
		return restoreStored, none, nil
	}
	patch := dshACPPatch(ctx, cmd, vendor, extraArgs, launch, savedKey, selected, provider, model, userConfig)
	if len(patch) == 0 {
		return restoreStored, none, nil
	}
	args, cleanup, err := stageDSHPatch("", patch)
	if err != nil {
		return restoreStored, none, err
	}
	cmd.Args = append(cmd.Args, args...)
	return restoreStored, cleanup, nil
}

func dshACPDefaultPatch(env []string, workdir string) []dshPatchEntry {
	config := dshUserACPConfig(env, workdir)
	if dshACPConfigConfigured(config) {
		return nil
	}
	return []dshPatchEntry{dshACPLaunchEntryWithConfig(dshACPDefaultProvider, dshACPDefaultModel, config)}
}

// dshUserACPConfig returns the final acp config mapping from the user's own DSH patch
// files. DSH applies bundle, profile, home, then --patch layers, so reading the two user
// patch files in order avoids starting another Node process just to inspect them.
func dshUserACPConfig(env []string, workdir string) *yaml.Node {
	return dshUserACPConfigForOS(env, workdir, runtime.GOOS)
}

func dshUserACPConfigForOS(env []string, workdir, goos string) *yaml.Node {
	home := dshHomePathForOS(env, goos)
	if home == "" {
		return nil
	}
	if !filepath.IsAbs(home) && workdir != "" {
		home = filepath.Join(workdir, home)
	}
	var final *yaml.Node
	for _, path := range []string{
		filepath.Join(home, "profiles", "acp", "cordis.patch.yml"),
		filepath.Join(home, "cordis.patch.yml"),
	} {
		body, ok := dshReadUserPatch(path)
		if !ok {
			continue
		}
		var doc yaml.Node
		if yaml.Unmarshal(body, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.SequenceNode {
			continue
		}
		for _, entry := range doc.Content[0].Content {
			dshApplyACPPatchEntry(&final, entry)
		}
	}
	return final
}

func dshReadUserPatch(path string) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(io.LimitReader(file, dshUserPatchMaxBytes+1))
	if err != nil || len(body) > dshUserPatchMaxBytes {
		return nil, false
	}
	return body, true
}

func dshApplyACPPatchEntry(final **yaml.Node, node *yaml.Node) {
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	var id, name string
	var config, insert *yaml.Node
	hasConfig := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i].Value, node.Content[i+1]
		switch key {
		case "id":
			if value.Kind == yaml.ScalarNode {
				id = value.Value
			}
		case "name":
			if value.Kind == yaml.ScalarNode {
				name = value.Value
			}
		case "config":
			config, hasConfig = value, true
		case "insert":
			insert = value
		}
	}
	if (id == "acp" || name == dshACPPluginName) && hasConfig {
		if config != nil && config.Kind == yaml.MappingNode {
			*final = config
		} else {
			*final = nil
		}
	}
	if insert != nil && insert.Kind == yaml.SequenceNode {
		for _, child := range insert.Content {
			dshApplyACPPatchEntry(final, child)
		}
	}
}

func dshACPConfigConfigured(config *yaml.Node) bool {
	provider := dshACPConfigValue(config, "provider")
	model := dshACPConfigValue(config, "model")
	if provider != "" && provider != dshACPDefaultProvider {
		return true
	}
	return model != "" && !((provider == "" || provider == dshACPDefaultProvider) && model == dshACPLegacyModel)
}

func dshACPConfigValue(config *yaml.Node, key string) string {
	if config == nil || config.Kind != yaml.MappingNode {
		return ""
	}
	value := ""
	for i := 0; i+1 < len(config.Content); i += 2 {
		if config.Content[i].Value != key {
			continue
		}
		node := config.Content[i+1]
		if node.Kind != yaml.ScalarNode || node.Tag == "!!null" {
			value = ""
			continue
		}
		value = strings.TrimSpace(node.Value)
	}
	return value
}

func dshHomePathForOS(env []string, goos string) string {
	home := strings.TrimSpace(dshEnvValue(env, "DSH_HOME", goos))
	userHome := strings.TrimSpace(dshEnvValue(env, "USERPROFILE", goos))
	if goos != "windows" {
		userHome = strings.TrimSpace(dshEnvValue(env, "HOME", goos))
	} else if userHome == "" {
		userHome = strings.TrimSpace(dshEnvValue(env, "HOME", goos))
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

func dshEnvValue(env []string, key, goos string) string {
	for i := len(env) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(env[i], "=")
		if ok && managedEnvKey(name, key, goos) {
			return value
		}
	}
	return ""
}

func (s *acpSession) dshModelIsLegacy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return dshACPModelIsLegacy(s.modelNativeLocked())
}
