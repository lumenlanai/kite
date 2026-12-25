package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

func readinessFakeVersion() bool {
	if os.Getenv("KITE_READINESS_FAKE_VERSION") != "1" {
		return false
	}
	if os.Getenv("DEEPSEEK_API_KEY")+os.Getenv(dshSavedKeyEnv) != "" {
		os.Exit(2)
	}
	fmt.Print("v1.2.3\n")
	return true
}

func readinessFakeACP() bool {
	if os.Getenv("KITE_READINESS_FAKE_ACP") != "1" {
		return false
	}
	withKey := os.Getenv(dshSavedKeyEnv) == runtimeSentinel
	scanner := bufio.NewScanner(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			continue
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1}
		case "session/new":
			result = dshConfigResult{SessionID: "fixture", ConfigOptions: []dshConfigOption{{ID: "model", CurrentValue: "first", Options: []dshConfigChoice{{Value: "first", Name: "First"}, {Value: "second", Name: "Second"}}}}}
		case "session/set_config_option":
			model, _ := req.Params["value"].(string)
			options := []dshConfigOption{{ID: "model", CurrentValue: model}}
			if withKey {
				options = append(options, dshConfigOption{ID: "reasoning_effort", Category: "thought_level", CurrentValue: "high", Options: []dshConfigChoice{{Value: "low"}, {Value: "high"}}}) // 真机形状：id 与 category 不同名
			}
			result = dshConfigResult{ConfigOptions: options}
		default:
			continue
		}
		_ = encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	return true
}

func TestWorkspaceImageRuntimeReady(t *testing.T) {
	// KITE_DSH_BIN (set by the DSH container images) is checked by the executable's own version against the lock.
	lock, err := agents.DSH()
	if err != nil {
		t.Fatal(err)
	}
	for name, reported := range map[string]string{"override matches lock": lock.Version, "override differs from lock": "0.0.1-stale"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "bin", "dsh")
			if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(script, []byte("#!/bin/sh\necho \"dsh v"+reported+"\"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(dshBinEnv, script)
			manager := newManagedDSHManager(filepath.Join(dir, "agents", "dsh"), lock)
			dshManagerMu.Lock()
			previous := dshManagerInst
			dshManagerInst = manager
			dshManagerMu.Unlock()
			t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = previous; dshManagerMu.Unlock() })
			item, _, ready := dshRuntimeReadiness(t.Context(), manager)
			if reported == lock.Version {
				if !ready || item.State != wire.ReadinessOK || item.Detail == nil || item.Detail.Version != lock.Version {
					t.Fatalf("override at the lock version is not ready: state=%s code=%s detail=%+v", item.State, item.Code, item.Detail)
				}
			} else if ready || item.State != wire.ReadinessFailed || item.Code != wire.DSRErrorRuntimeUnsupported {
				t.Fatalf("override at another version was accepted: state=%s code=%s", item.State, item.Code)
			}
		})
	}
	if os.Getenv("KITE_WORKSPACE_IMAGE_SELFCHECK") != "1" {
		t.Skip("workspace image selfcheck runs in the team-bundle workflow")
	}
	manager := dshManaged()
	item, _, ready := dshRuntimeReadiness(t.Context(), manager)
	if !ready || item.State != wire.ReadinessOK || item.Detail == nil || item.Detail.Version != manager.lock.Version {
		t.Fatalf("workspace runtime is not ready: state=%s code=%s detail=%+v", item.State, item.Code, item.Detail)
	}

	pool, reason, _ := newRuntimeKeyPool(runtimeKeyPoolSize)
	if pool == nil {
		t.Fatalf("workspace runtime key pool unavailable: %s", reason)
	}
	defer func() { _ = pool.Close() }()
	guard, err := secretguard.New(secretguard.Options{Pool: pool, Key: bytes.Repeat([]byte{1}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	gateway, err := startPlatformGateway(t.Context(), pool, guard, "dc_selfcheck")
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.close()

	const ticket = "fixture-workspace-model-ticket"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+ticket {
			t.Error("upstream did not receive the completion route and model ticket")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	gateway.client = upstream.Client()
	if err := gateway.onModelTicket(wire.ContainerModelTicket{
		ContainerID: "dc_selfcheck", Ticket: ticket, BaseURL: upstream.URL,
		ExpiresAt: time.Now().Add(4 * time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	env, err := gateway.environment(nil)
	if err != nil {
		t.Fatal(err)
	}
	localKey := strings.TrimPrefix(env[0], "DEEPSEEK_API_KEY=")
	baseURL := strings.TrimPrefix(env[1], "DEEPSEEK_BASE_URL=")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/chat/completions", strings.NewReader(`{"model":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+localKey)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("workspace completion did not reach upstream: HTTP %d", resp.StatusCode)
	}
}
