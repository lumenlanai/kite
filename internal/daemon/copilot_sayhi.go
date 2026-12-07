package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func prepareCopilotSayHi(tempDir string, spec AgentSpec) (sayHiInvocation, error) {
	sourcePath, err := copilotConfigPath()
	if err != nil {
		return sayHiInvocation{}, err
	}
	packageCache, err := copilotPackageCachePath()
	if err != nil {
		return sayHiInvocation{}, err
	}
	copilotHome := filepath.Join(tempDir, "copilot-home")
	if err := os.Mkdir(copilotHome, 0o700); err != nil {
		return sayHiInvocation{}, err
	}
	safeConfig := filepath.Join(copilotHome, "config.json")
	hasIdentity, err := writeCopilotSayHiConfig(sourcePath, safeConfig)
	if err != nil {
		return sayHiInvocation{}, err
	}
	if !hasIdentity && os.Getenv("COPILOT_GITHUB_TOKEN") == "" && os.Getenv("GH_TOKEN") == "" &&
		os.Getenv("GITHUB_TOKEN") == "" {
		return sayHiInvocation{}, errSayHiCredentialUnavailable
	}
	invocation, err := isolatedSayHiInvocation(tempDir, spec, []string{
		"-p", agentSayHiFixedPrompt,
		"--silent",
		"--output-format", "json",
		"--no-custom-instructions",
		"--disable-builtin-mcps",
		"--available-tools=" + agentSayHiCopilotNoTools,
		// Copilot 将 availability 与 permission 分开：prompt 模式要求后者，而前者已把
		// 实际工具集过滤为空，因此 allow-all 只作用于空集，不会重新暴露任何工具。
		"--allow-all-tools",
		"--secret-env-vars=COPILOT_GITHUB_TOKEN,GH_TOKEN,GITHUB_TOKEN",
		"--no-ask-user",
		"--no-bash-env",
		"--no-experimental",
		"--no-remote",
		"--no-remote-export",
		"--no-auto-update",
		"-C", tempDir,
		"--max-ai-credits", "30",
	})
	if err != nil {
		return sayHiInvocation{}, err
	}
	// Copilot 的小型 SEA 启动器仍要从安装缓存加载其 JS runtime。只复用该 package
	// cache；配置、状态、插件与工作目录继续全部隔离，并关闭自动更新，避免问候改写缓存。
	invocation.env = envWith(invocation.env, map[string]string{
		"COPILOT_HOME":        copilotHome,
		"COPILOT_CACHE_HOME":  packageCache,
		"COPILOT_AUTO_UPDATE": "false",
	})
	invocation.env = inheritSayHiEnvironment(invocation.env,
		"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_HOST", "COPILOT_GH_HOST",
		"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR",
	)
	invocation.safeConfigPath = safeConfig
	return invocation, nil
}

func copilotConfigPath() (string, error) {
	root := strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if home == "" {
			return "", os.ErrNotExist
		}
		root = filepath.Join(home, ".copilot")
	}
	return filepath.Join(root, "config.json"), nil
}

func copilotPackageCachePath() (string, error) {
	if root := strings.TrimSpace(os.Getenv("COPILOT_CACHE_HOME")); root != "" {
		if !filepath.IsAbs(root) || !validSayHiOptionalText(root, 4096) {
			return "", fmt.Errorf("Copilot package cache must be absolute")
		}
		return filepath.Clean(root), nil
	}
	root, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve Copilot package cache: %w", err)
	}
	if root == "" || !filepath.IsAbs(root) || !validSayHiOptionalText(root, 4096) {
		return "", fmt.Errorf("resolve Copilot package cache")
	}
	return filepath.Join(root, "copilot"), nil
}

type copilotSayHiIdentity struct {
	Host  string `json:"host"`
	Login string `json:"login"`
}

func writeCopilotSayHiConfig(sourcePath, destination string) (bool, error) {
	hasIdentity := false
	safe := map[string]any{
		"disableAllHooks": true,
		"memory":          false,
		"autoUpdate":      false,
		"bashEnv":         false,
		"experimental":    false,
		"ide":             map[string]any{"autoConnect": false, "openDiffOnEdit": false},
	}
	body, err := readRegularFileAtMost(sourcePath, agentSayHiMaxConfig)
	if err == nil {
		clean, err := stripJSONComments(body)
		if err != nil {
			return false, fmt.Errorf("parse Copilot config: %w", err)
		}
		var source struct {
			LastLoggedInUser *copilotSayHiIdentity  `json:"lastLoggedInUser"`
			LoggedInUsers    []copilotSayHiIdentity `json:"loggedInUsers"`
		}
		if err := json.Unmarshal(clean, &source); err != nil {
			return false, fmt.Errorf("parse Copilot config: %w", err)
		}
		if validCopilotIdentity(source.LastLoggedInUser) {
			safe["lastLoggedInUser"] = source.LastLoggedInUser
			hasIdentity = true
		}
		identities := make([]copilotSayHiIdentity, 0, len(source.LoggedInUsers))
		for _, identity := range source.LoggedInUsers {
			candidate := identity
			if validCopilotIdentity(&candidate) {
				identities = append(identities, candidate)
			}
		}
		if len(identities) > 0 {
			safe["loggedInUsers"] = identities
			hasIdentity = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	safeBody, err := json.Marshal(safe)
	if err != nil {
		return false, err
	}
	if err := writePrivateFile(destination, safeBody); err != nil {
		return false, err
	}
	return hasIdentity, nil
}

func validCopilotIdentity(identity *copilotSayHiIdentity) bool {
	return identity != nil && strings.TrimSpace(identity.Host) != "" && strings.TrimSpace(identity.Login) != "" &&
		validSayHiOptionalText(identity.Host, 512) && validSayHiOptionalText(identity.Login, 512)
}
