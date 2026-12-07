package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const codexPermissionProbeTimeout = 10 * time.Second

// app-server does not accept --profile in Codex 0.162.1. The runtime diagnostic
// resolves the same profile and CLI overrides as the TUI without starting a model
// turn. Inspect only its native developer permission block, never project prose.
func preflightCodexStrictApproval(ctx context.Context, spec AgentSpec, args []string, workspace string) error {
	profileArgs, path, err := createCodexReadOnlyProfile(codexHomeDir(userHome()), workspace)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	args = append(append([]string{}, args...), profileArgs...)
	args = append(args, ttySpecFor("codex").startupArgs...)
	args = append(args, spec.ExtraArgs...)
	args = enforceCodexHumanReviewer(args)
	args = append(args, "debug", "prompt-input")
	probeCtx, cancel := context.WithTimeout(ctx, codexPermissionProbeTimeout)
	defer cancel()
	cmd := agentExecCmd(probeCtx, spec.Bin, args)
	cmd.Dir = workspace
	result := runCappedProcess(probeCtx, cmd, codexPermissionProbeTimeout)
	if result.startErr != nil || result.timedOut || result.exitCode != 0 {
		return errors.New("installed Codex could not verify the selected strict read-only profile")
	}
	return verifyCodexPermissionContext(result.stdout)
}

func verifyCodexPermissionContext(raw string) error {
	var messages []struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &messages) != nil {
		return errors.New("installed Codex returned no verifiable runtime permissions")
	}
	found := 0
	for _, m := range messages {
		if m.Type != "message" || m.Role != "developer" {
			continue
		}
		for _, c := range m.Content {
			text := strings.TrimSpace(c.Text)
			if c.Type != "input_text" || !strings.HasPrefix(text, "<permissions instructions>\n") {
				continue
			}
			found++
			if !strings.HasSuffix(text, "</permissions instructions>") ||
				!strings.Contains(text, "`sandbox_mode` is `read-only`") ||
				!strings.Contains(text, "`approval_policy` is `unless-trusted`") {
				return errors.New("installed Codex did not retain strict read-only approval")
			}
		}
	}
	if found != 1 {
		return errors.New("installed Codex returned ambiguous runtime permissions")
	}
	return nil
}

func userHome() string { home, _ := os.UserHomeDir(); return home }

// The selected profile derives strict approval. The explicit -s read-only in
// ttySpec is also required: it removes the persistent Trust-and-continue choice.
func codexReadOnlyProfileContent(workspace string) ([]byte, error) {
	if workspace == "" {
		return nil, errors.New("strict read-only approval requires a workspace")
	}
	path, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	key, _ := json.Marshal(path)
	return []byte(fmt.Sprintf("sandbox_mode = \"read-only\"\napprovals_reviewer = \"user\"\n[apps._default]\napprovals_reviewer = \"user\"\n[projects.%s]\ntrust_level = \"untrusted\"\n", key)), nil
}

func createCodexReadOnlyProfile(configDir, workspace string) (args []string, path string, err error) {
	content, err := codexReadOnlyProfileContent(workspace)
	if err != nil {
		return nil, "", err
	}
	if configDir == "" {
		return nil, "", errors.New("Codex config directory unavailable")
	}
	f, err := os.CreateTemp(configDir, fmt.Sprintf("kite-readonly-%d-*.config.toml", os.Getpid()))
	if err != nil {
		return nil, "", err
	}
	path = f.Name()
	if _, err = f.Write(content); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, "", err
	}
	if err = f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, "", err
	}
	name := strings.TrimSuffix(filepath.Base(path), ".config.toml")
	return []string{"--profile", name}, path, nil
}

// Keep explicit human review after user ExtraArgs in both diagnostics and TUI.
// Otherwise a user-level startup override could quietly re-enable auto-review.
func enforceCodexHumanReviewer(args []string) []string {
	return append(args, "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'")
}
