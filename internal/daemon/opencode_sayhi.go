package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func prepareOpenCodeSayHi(tempDir string, spec AgentSpec) (sayHiInvocation, error) {
	authSource, err := openCodeAuthPath()
	if err != nil {
		return sayHiInvocation{}, err
	}
	configHome := filepath.Join(tempDir, "opencode-config")
	dataHome := filepath.Join(tempDir, "opencode-data")
	for _, root := range []string{configHome, dataHome} {
		if err := os.Mkdir(root, 0o700); err != nil {
			return sayHiInvocation{}, err
		}
	}
	safeConfig := filepath.Join(configHome, "opencode-safe.json")
	const safeConfigBody = `{"permission":{"*":"deny"},"tools":{"*":false},"plugin":[],"mcp":{}}`
	if err := writePrivateFile(safeConfig, []byte(safeConfigBody)); err != nil {
		return sayHiInvocation{}, err
	}

	if authSource != "" {
		if _, err := writeOpenCodeSayHiAuth(authSource, filepath.Join(dataHome, "opencode", "auth.json")); err != nil {
			return sayHiInvocation{}, fmt.Errorf("%w: OpenCode auth", errSayHiCredentialUnavailable)
		}
	}

	argv := []string{"run", agentSayHiFixedPrompt}
	// 版本判定和下面的启动用同一个程序路径。
	spec.Bin = opencodeProgram(spec.Bin)
	if features, found := opencodeFeaturesForBin(context.Background(), spec.Bin); found {
		if features.refused() {
			return sayHiInvocation{}, errOpencodeUndetermined
		}
		if features.usesStandalone() {
			// 2.x：默认模式会连共享服务，它冻结的环境里没有这里的隔离目录与空配置。
			// 进程生命周期由 runCappedProcess 的硬超时与整组收割兜底。
			standalone, ok := opencodeArgv(opencodeSiteSayHi, features, argv...)
			if !ok {
				return sayHiInvocation{}, errOpencodeUndetermined
			}
			argv = standalone
		}
	}
	invocation, err := isolatedSayHiInvocation(tempDir, spec, argv)
	if err != nil {
		return sayHiInvocation{}, err
	}
	// OpenCode 会合并全局/项目配置并自动加载全局 plugin 目录；因此配置、数据与显式配置文件
	// 都切到临时目录。inline 配置再做一层最高 runtime override（managed policy 除外）。
	invocation.env = envWith(invocation.env, map[string]string{
		"XDG_CONFIG_HOME":         configHome,
		"XDG_DATA_HOME":           dataHome,
		"OPENCODE_CONFIG_DIR":     configHome,
		"OPENCODE_CONFIG":         safeConfig,
		"OPENCODE_CONFIG_CONTENT": safeConfigBody,
	})
	invocation.safeConfigPath = safeConfig
	return invocation, nil
}

func writeOpenCodeSayHiAuth(sourcePath, destination string) (bool, error) {
	body, err := readRegularFileAtMost(sourcePath, agentSayHiMaxCredential)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var source map[string]json.RawMessage
	if err := json.Unmarshal(body, &source); err != nil {
		return false, err
	}
	safe := make(map[string]map[string]string)
	for provider, raw := range source {
		if !validSayHiOptionalText(provider, 128) || strings.TrimSpace(provider) == "" {
			continue
		}
		var entry struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if json.Unmarshal(raw, &entry) != nil || strings.ToLower(strings.TrimSpace(entry.Type)) != "api" ||
			!validSayHiSecret(entry.Key) {
			continue
		}
		safe[provider] = map[string]string{"type": "api", "key": entry.Key}
	}
	if len(safe) == 0 {
		// OpenCode OAuth entries may refresh and rotate. Never clone them into an isolated home.
		return false, errSayHiCredentialUnavailable
	}
	safeBody, err := json.Marshal(safe)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return false, err
	}
	if err := writePrivateFile(destination, safeBody); err != nil {
		return false, err
	}
	return true, nil
}

func openCodeAuthPath() (string, error) {
	root := strings.TrimSpace(os.Getenv("XDG_DATA_HOME"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if home == "" {
			return "", nil
		}
		root = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(root, "opencode", "auth.json"), nil
}
