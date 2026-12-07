//go:build !windows

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// These checks use the product argv and process entry point. A help-only probe
// catches parser failures without an account; the result check also runs a real
// call through the signed-in CLI and verifies the schema survives the complete assembly.
func TestRealCLIMinimalRemoteAgentArgv(t *testing.T) {
	requireRealCLI(t)
	bins := filepath.SplitList(os.Getenv("KITE_REAL_CLI_CODEX_COMPAT_BINS"))
	if len(bins) == 0 {
		bin, ok := resolveAgentBin("codex")
		if !ok {
			t.Skip("codex is not installed")
		}
		bins = []string{bin}
	}
	for _, bin := range bins {
		t.Run(filepath.Base(filepath.Dir(filepath.Dir(bin))), func(t *testing.T) {
			base, _ := remoteAgentArgv("codex", "reply RA_OK without tools")
			base, ok := minimalRemoteAgentArgv("codex", base)
			if !ok {
				t.Fatal("minimal argv unavailable")
			}
			permission, _, _ := headlessPermissionArgs("codex", headlessPermissionReadOnly)
			model, _ := headlessModelArgs("codex", "parser-probe")
			effort, _ := headlessEffortArgs("codex", "low")
			args, kind, ok := assembleHeadlessArgv("codex", base, headlessArgvParts{
				permission: permission, model: model, effort: effort,
				schema: []string{"--output-schema", filepath.Join(t.TempDir(), "schema.json")},
			})
			if !ok {
				t.Fatalf("failed to place %s", kind)
			}
			args, ok = headlessStreamArgs("codex", args)
			if !ok {
				t.Fatal("stream argv unavailable")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, bin, append(args, "--help")...).CombinedOutput()
			if err != nil {
				t.Fatalf("real Codex rejected product argv: %v\n%s", err, output)
			}
			if !strings.Contains(string(output), "Run Codex non-interactively") {
				t.Fatalf("did not reach exec help: %s", output)
			}
		})
	}
}

func TestRealCLIMinimalRemoteAgentResult(t *testing.T) {
	requireRealCLI(t)
	for _, tc := range []struct{ agent, policy string }{{"codex", "minimal"}, {"claude", "minimal"}, {"opencode", ""}} {
		t.Run(tc.agent, func(t *testing.T) {
			bin, ok := resolveAgentBin(tc.agent)
			if !ok {
				t.Skipf("%s is not installed", tc.agent)
			}
			if tc.agent == "opencode" {
				useRealOpencodeProbe(t) // 包内默认把探测答成 1.x（桩）；真机要按这台机器上真装的版本判定
			}
			if tc.agent == "codex" && os.Getenv("KITE_REAL_CLI_CODEX_BIN") != "" {
				bin = os.Getenv("KITE_REAL_CLI_CODEX_BIN")
			}
			vendor := wire.VendorOf(tc.agent)
			req := wire.RemoteAgentRequest{
				ReqID: "real-minimal-" + tc.agent, Agent: tc.agent, ContextPolicy: tc.policy,
				Workdir: t.TempDir(), Prompt: "Reply exactly RA_OK. Do not use tools or read/write any files.",
				PermissionMode: wire.PermissionMode(headlessPermissionReadOnly), MaxRuntimeSeconds: 120,
				// 设了 KITE_REAL_CLI_MODEL_<VENDOR> 就按生产的「指定模型」字段走（OpenCode 免费额度用尽时改用本机配好的那家）。
				Model: realCLILeadModel(vendor),
			}
			if tc.agent == "codex" {
				req.OutputSchema = `{"type":"object","properties":{"marker":{"type":"string","enum":["RA_OK"]}},"required":["marker"],"additionalProperties":false}`
				req.Prompt = `Return {"marker":"RA_OK"}. Do not use tools or read/write any files.`
			}
			link := newRemoteTestLink(&Config{MachineID: "m-real-minimal", Workspace: req.Workdir, AgentBins: map[string]AgentSpec{vendor: {Bin: bin}}})
			resp := runRemoteAgentWatched(t, link, req)
			if resp.Status != wire.RemoteStatusOK {
				t.Fatalf("real CLI failed: %+v", resp)
			}
			if len(resp.UnappliedOptions) != 0 && tc.agent == "codex" {
				t.Fatalf("requested options were not applied: %+v", resp)
			}
			if tc.agent == "codex" {
				var result struct {
					Marker string `json:"marker"`
				}
				if json.Unmarshal([]byte(resp.Result), &result) != nil || result.Marker != "RA_OK" {
					t.Fatalf("schema result missing: %q", resp.Result)
				}
			} else if strings.TrimSpace(resp.Result) != "RA_OK" {
				t.Fatalf("unexpected result: %q", resp.Result)
			}
			t.Logf("%s %s returned %s", tc.agent, tc.policy, resp.Result)
		})
	}
	t.Run("stdinPrompt", func(t *testing.T) {
		candidate := os.Getenv("KITE_REAL_CLI_PROMPT_STDIN")
		for _, entry := range wire.SupportedVendors {
			registered := agentRows[entry.Vendor]
			if registered.headless == nil || registered.headless.oneShot == nil {
				continue
			}
			if registered.headless.oneShot.promptVia != headlessPromptStdin || (candidate != "" && entry.Vendor != candidate) {
				continue
			}
			t.Run(entry.Name, func(t *testing.T) {
				bin, ok := resolveAgentBin(preferredRunnableAgentBin(entry.Vendor, entry.Bins[0]))
				if !ok {
					t.Fatalf("%s is not installed", entry.Name)
				}
				var extraArgs []string
				if entry.Vendor == "qwen-code" {
					realQwenProvider(t)
					extraArgs = []string{"--auth-type", "openai"}
				}
				work := t.TempDir()
				wrapper := filepath.Join(work, "agent")
				sizeFile := filepath.Join(work, "argv-size")
				t.Setenv("KITE_TEST_STDIN_AGENT_BIN", bin)
				t.Setenv("KITE_TEST_STDIN_ARGV_SIZE_FILE", sizeFile)
				script := "#!/bin/sh\nprintf '%s\\000' \"$KITE_TEST_STDIN_AGENT_BIN\" \"$@\" | wc -c > \"$KITE_TEST_STDIN_ARGV_SIZE_FILE\"\nexec \"$KITE_TEST_STDIN_AGENT_BIN\" \"$@\"\n"
				if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				link := newRemoteTestLink(&Config{
					MachineID: "real-stdin", Workspace: work,
					AgentBins: map[string]AgentSpec{entry.Vendor: {Bin: wrapper, ExtraArgs: extraArgs}},
				})
				marker := rand.Text()
				req := wire.RemoteAgentRequest{
					ReqID: "real-stdin-prompt", Agent: entry.Name, Workdir: work,
					Prompt: "Reply with the final line of this input, exactly. Do not use tools.\n" +
						strings.Repeat("padding\n", 25_600) + marker,
					PermissionMode: wire.PermissionMode(headlessPermissionReadOnly), MaxRuntimeSeconds: 120,
					Model: realCLILeadModel(entry.Vendor),
				}
				resp := runRemoteAgentWatched(t, link, req)
				if resp.Status != wire.RemoteStatusOK || !strings.Contains(resp.Result, marker) {
					t.Fatalf("stdin result did not contain the final marker: status %s, code %s", resp.Status, resp.ErrorCode)
				}
				size, err := os.ReadFile(sizeFile)
				if err != nil {
					t.Fatal(err)
				}
				count, err := strconv.Atoi(strings.TrimSpace(string(size)))
				if err != nil || count >= 4096 {
					t.Fatalf("agent argv size=%s, want less than 4096 bytes", size)
				}
				t.Logf("%s returned the final marker from %d prompt bytes with %d argv bytes", entry.Name, len(req.Prompt), count)
			})
		}
	})
}
