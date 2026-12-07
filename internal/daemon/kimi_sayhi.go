package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

func prepareKimiSayHi(tempDir string, spec AgentSpec) (sayHiInvocation, error) {
	_ = spec // next-gen Kimi Code 的 -p 会强制 auto approval；安全路径故意不启动 CLI。
	request, err := prepareKimiSayHiHTTPRequest()
	if err != nil {
		return sayHiInvocation{}, err
	}
	return sayHiInvocation{dir: tempDir, httpRequest: request}, nil
}

type sayHiKimiOAuthRef struct {
	Storage string `toml:"storage"`
	Key     string `toml:"key"`
}

type sayHiKimiProvider struct {
	Type    string             `toml:"type"`
	BaseURL string             `toml:"base_url"`
	OAuth   *sayHiKimiOAuthRef `toml:"oauth"`
}

type sayHiKimiModel struct {
	Provider string `toml:"provider"`
	Model    string `toml:"model"`
	Protocol string `toml:"protocol"`
	BetaAPI  bool   `toml:"beta_api"`
}

type sayHiKimiConfig struct {
	DefaultModel string                       `toml:"default_model"`
	Providers    map[string]sayHiKimiProvider `toml:"providers"`
	Models       map[string]sayHiKimiModel    `toml:"models"`
}

type sayHiKimiCredential struct {
	AccessToken string  `json:"access_token"`
	ExpiresAt   float64 `json:"expires_at"`
}

func prepareKimiSayHiHTTPRequest() (*sayHiHTTPRequest, error) {
	root, err := sayHiKimiCodeHome()
	if err != nil || root == "" {
		return nil, fmt.Errorf("%w: Kimi Code home", errSayHiCredentialUnavailable)
	}
	body, err := readRegularFileAtMost(filepath.Join(root, "config.toml"), agentSayHiMaxConfig)
	if errors.Is(err, os.ErrNotExist) {
		legacyRoot, legacyErr := sayHiKimiLegacyHome()
		if legacyErr != nil || legacyRoot == "" {
			return nil, fmt.Errorf("%w: Kimi Code config", errSayHiCredentialUnavailable)
		}
		// `.kimi` 只作为完整的旧版 config+credential root 回退；绝不把新配置与旧 token 混配。
		root = legacyRoot
		body, err = readRegularFileAtMost(filepath.Join(root, "config.toml"), agentSayHiMaxConfig)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: Kimi Code config", errSayHiCredentialUnavailable)
	}
	var config sayHiKimiConfig
	if err := toml.Unmarshal(body, &config); err != nil {
		return nil, fmt.Errorf("parse Kimi Code config: %w", err)
	}
	model, ok := config.Models[strings.TrimSpace(config.DefaultModel)]
	if !ok || !validSayHiOptionalText(model.Model, 256) || strings.TrimSpace(model.Model) == "" {
		return nil, fmt.Errorf("Kimi Code selected model is unavailable")
	}
	providerName := strings.TrimSpace(model.Provider)
	provider, ok := config.Providers[providerName]
	if !ok {
		return nil, fmt.Errorf("Kimi Code selected provider is unavailable")
	}

	providerType := strings.ToLower(strings.TrimSpace(provider.Type))
	protocol := strings.ToLower(strings.TrimSpace(model.Protocol))
	baseURL := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	if providerName != "managed:kimi-code" || providerType != "kimi" ||
		(protocol != "" && protocol != "kimi") || model.BetaAPI ||
		(baseURL != "" && baseURL != agentSayHiKimiManagedBase) {
		// BYOK/custom origins are intentionally outside this fixed-origin transport. Running the
		// Kimi CLI is not a fallback: next-gen `-p` forces auto approval.
		return nil, errSayHiUnsupportedConfiguration
	}
	if provider.OAuth == nil || strings.ToLower(strings.TrimSpace(provider.OAuth.Storage)) != "file" ||
		strings.TrimSpace(provider.OAuth.Key) != "oauth/kimi-code" {
		return nil, errSayHiUnsupportedConfiguration
	}
	credentialBody, err := readRegularFileAtMost(
		filepath.Join(root, "credentials", "kimi-code.json"), agentSayHiMaxCredential,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: Kimi Code OAuth", errSayHiCredentialUnavailable)
	}
	var credential sayHiKimiCredential
	if json.Unmarshal(credentialBody, &credential) != nil || !validSayHiSecret(credential.AccessToken) ||
		math.IsNaN(credential.ExpiresAt) || math.IsInf(credential.ExpiresAt, 0) ||
		credential.ExpiresAt <= float64(time.Now().Add(agentSayHiProcessTimeout+30*time.Second).Unix()) {
		return nil, errSayHiCredentialUnavailable
	}

	header := make(http.Header)
	header.Set("Accept", "application/json")
	header.Set("Content-Type", "application/json")
	header.Set("Authorization", "Bearer "+credential.AccessToken)
	payload := map[string]any{
		"model": model.Model, "messages": []map[string]string{{"role": "user", "content": agentSayHiFixedPrompt}},
		"stream": false, "max_tokens": 16,
	}
	requestBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &sayHiHTTPRequest{
		method: http.MethodPost, url: agentSayHiKimiManagedBase + "/chat/completions",
		header: header, body: requestBody,
	}, nil
}

func sayHiKimiCodeHome() (string, error) {
	if root := strings.TrimSpace(os.Getenv("KIMI_CODE_HOME")); root != "" {
		return filepath.Clean(root), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if home == "" {
		return "", nil
	}
	return filepath.Join(home, ".kimi-code"), nil
}

func sayHiKimiLegacyHome() (string, error) {
	if root := strings.TrimSpace(os.Getenv("KIMI_SHARE_DIR")); root != "" {
		return filepath.Clean(root), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if home == "" {
		return "", nil
	}
	return filepath.Join(home, ".kimi"), nil
}
