package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/daemon/daemontest/snapshot"
	"github.com/lumenlanai/kite/wire"
)

// TestTTYSpecForRegistered 核对已登记 CLI 的中断按键和文件路径格式。
func TestTTYSpecForRegistered(t *testing.T) {
	assertAgentRowsGolden(t)
	for vendor, row := range agentRows {
		transport, report, jsonFlagReport := false, false, false
		for _, note := range row.verified {
			if note.source == "" || note.form == "" || note.level < verifyDocumented || note.level > verifyViaRepresentative {
				t.Errorf("%s has incomplete verification for %s", vendor, note.capability)
			}
			real := note.level == verifyReal
			if note.level == verifyViaRepresentative {
				real = slices.ContainsFunc(agentRows[note.representative].verified, func(other verifyNote) bool {
					return other.capability == note.capability && other.form == note.form && other.level == verifyReal
				})
				if !real {
					t.Errorf("%s has no matching real verification for %s", vendor, note.capability)
				}
			}
			transport = transport || note.capability == "transport" && note.form == "acp-stdio"
			report = report || note.capability == "report" && real
			jsonFlagReport = jsonFlagReport || note.capability == "report" && note.form == "json-flag-mcp" && real
		}
		if row.acp != nil && row.acp.startManaged == nil && (!transport || row.acp.reportChannelVerified && !report) {
			t.Errorf("%s is missing ACP transport or report verification", vendor)
		}
		if row.tty.mcpInject == mcpInjectJSONFlag && row.tty.reportChannelVerified && !jsonFlagReport {
			t.Errorf("%s is missing per-process JSON tool verification", vendor)
		}
		if row.acp != nil && row.acp.sendNow.mode != "" && !slices.ContainsFunc(row.verified, func(note verifyNote) bool {
			return note.capability == "send-now" && note.level == verifyReal
		}) {
			t.Errorf("%s registers send-now without real verification", vendor)
		}
		// D3-4
		stashVerified := slices.ContainsFunc(row.verified, func(n verifyNote) bool { return n.capability == "draft-stash" && n.level == verifyReal })
		if row.tty.draftStashKey != "" && (row.carrierFor(agentFeatures{}) != carrierClaudeTx || !stashVerified) {
			t.Errorf("%s registers a draft stash key without a verified restore path", vendor)
		}
	}
	for _, tc := range []struct{ vendor, version, want string }{
		{"codex", "", "join"}, {"claude-code", "", "terminal_queue"}, {"kimi", "", "none"},
		{"antigravity", "1.5.26", "none"}, {"antigravity", "1.5.27", "join"}, {"antigravity", "v1.5.27", "join"},
		{"antigravity", "agy 1.5.27", "join"}, {"antigravity", "unknown", "none"}, {"deepseek-harness", "0.2.1-rc.2", "turn_end"},
	} {
		info := wire.AgentInfo{Version: tc.version}
		projectAgentCaps(tc.vendor, &info)
		if info.Caps == nil || info.Caps.SendNowMode != tc.want {
			t.Errorf("%s %q capabilities %v, want %q", tc.vendor, tc.version, info.Caps, tc.want)
		}
	}
	if ttySpecFor("claude-code").draftStashKey != keyCtrlS {
		t.Error("Claude Code must keep its verified Ctrl+S draft stash")
	}
	for _, vendor := range []string{"claude-code", "codex", "opencode"} {
		s := ttySpecFor(vendor)
		if !bytes.Equal(s.interrupt(), []byte{0x1b}) {
			t.Errorf("vendor %s 中断键应为 Esc(0x1b)，得 %v", vendor, s.interrupt())
		}
		if s.fileRef != fileRefBare {
			t.Errorf("vendor %s 文件引用应为裸路径(fileRefBare)，得 %d", vendor, s.fileRef)
		}
	}
	for _, tc := range []struct{ vendor, bin string }{
		{vendor: "qoder", bin: "qoderclicn"},
		{vendor: "trae", bin: "traex"},
	} {
		t.Run(tc.bin, func(t *testing.T) {
			dir := t.TempDir()
			name, body := tc.bin, "#!/bin/sh\nprintf '1.2.3\\n'\n"
			path := dir
			if runtime.GOOS == "windows" {
				name, body = tc.bin+".cmd", "@echo off\r\necho 1.2.3\r\n"
				path += string(os.PathListSeparator) + filepath.Join(os.Getenv("SystemRoot"), "System32")
			}
			t.Setenv("PATH", path)
			t.Setenv("HOME", dir)
			t.Setenv("USERPROFILE", dir)
			t.Setenv("LOCALAPPDATA", dir)
			t.Setenv("XDG_DATA_HOME", dir)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			got := ProbeAgents(t.Context(), []string{tc.bin}, probeOneAgent)
			if len(got) != 1 || got[0].Vendor != tc.vendor || !got[0].Installed ||
				filepath.Base(got[0].Path) != name || got[0].Version != "1.2.3" {
				t.Fatalf("%s discovery = %+v, want %s at 1.2.3", tc.bin, got, tc.vendor)
			}
		})
	}
}

func assertAgentRowsGolden(t *testing.T) {
	t.Helper()
	if len(agentRows) != len(wire.SupportedVendors) {
		t.Fatalf("agent row count = %d, want %d", len(agentRows), len(wire.SupportedVendors))
	}
	for _, spec := range wire.SupportedVendors {
		row, ok := rowFor(spec.Vendor)
		if !ok || row.carrierFor(agentFeatures{}) == carrierUnset {
			t.Errorf("%s has no registered carrier", spec.Vendor)
		}
		if row.ttyOnly != spec.TTYOnly || row.oneShotTask != spec.OneShotTask {
			t.Errorf("%s has different legacy TTY / one-shot classifications", spec.Vendor)
		}
		args, supported := remoteAgentArgv(spec.Vendor, "test prompt")
		if supported != (row.headless != nil) || (supported && len(args) == 0) {
			t.Errorf("%s headless declaration disagrees with its one-shot argv", spec.Vendor)
		}
	}

	want, err := os.ReadFile("testdata/agent_rows_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var baseline map[string]map[string]json.RawMessage
	if err := json.Unmarshal(want, &baseline); err != nil {
		t.Fatal(err)
	}
	if len(baseline) == 0 {
		t.Fatal("empty agent baseline")
	}
	vendors := make([]string, 0, len(baseline))
	for vendor := range baseline {
		if _, ok := rowFor(vendor); !ok {
			t.Errorf("baseline vendor %s was removed", vendor)
		}
		legacy := append(wire.PermissionModeVocabulary(vendor), "default", string(wire.PermissionModeAttended))
		slices.Sort(legacy)
		if got := agentPermissionModes(vendor); !slices.Equal(got, legacy) {
			t.Errorf("%s permission modes = %v, want legacy vocabulary %v", vendor, got, legacy)
		}
		vendors = append(vendors, vendor)
	}
	slices.Sort(vendors)
	for _, info := range ProbeAgents(t.Context(), vendors, func(_ context.Context, vendor string, _ []string) wire.AgentInfo {
		return wire.AgentInfo{Name: vendor, Vendor: vendor}
	}) {
		if info.Caps == nil || info.Caps.PhaseShape == "" {
			t.Errorf("%s did not report dispatch eligibility", info.Name)
			continue
		}
		// Both legacy relay gates rejected exactly OpenCode.
		legacyEligible := info.Name != "opencode"
		if info.Caps.ReadOnlyWork != legacyEligible {
			t.Errorf("%s read-only work eligibility = %t, want %t", info.Name, info.Caps.ReadOnlyWork, legacyEligible)
		}
		if holdsLeadPlan := info.Caps.PhaseShape != wire.AgentPhaseShapeNoLeadPlan; holdsLeadPlan != legacyEligible {
			t.Errorf("%s lead plan eligibility = %t, want %t", info.Name, holdsLeadPlan, legacyEligible)
		}
		if info.Caps.PerModelEfforts != !legacyEligible {
			t.Errorf("%s reported a different model-specific effort rule", info.Name)
		}
	}

	got := snapshotAgentRows(t, vendors)
	if runtime.GOOS == "windows" {
		// The capture uses POSIX hooks. Compare the portable fields on Windows.
		expected := make(map[string]any, len(baseline))
		for vendor, snapshots := range baseline {
			for key := range snapshots {
				if strings.HasPrefix(key, "completion/") {
					delete(snapshots, key)
					delete(got[vendor].(map[string]any), key)
				}
			}
			expected[vendor] = snapshots
		}
		want, err = json.MarshalIndent(expected, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, '\n')
	}
	encoded, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(encoded, '\n'), want) {
		for _, vendor := range vendors {
			actual := got[vendor].(map[string]any)
			for key, expected := range baseline[vendor] {
				data, err := json.MarshalIndent(actual[key], "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				var compact bytes.Buffer
				if err := json.Compact(&compact, expected); err != nil {
					t.Fatal(err)
				}
				var actualCompact bytes.Buffer
				if err := json.Compact(&actualCompact, data); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(actualCompact.Bytes(), compact.Bytes()) {
					t.Errorf("%s %s differs from its pre-refactor wire and launch output", vendor, key)
				}
			}
		}
		t.Fatal("agent rows differ from the pre-refactor fixture")
	}
	declared := map[string]bool{}
	permissionConfig := Config{
		PermissionModeAgents:           permissionModeAgentsFromRows(),
		PermissionModeAgentsConfigured: true,
	}
	for vendor, row := range agentRows {
		hasPermissionMapping := len(row.tty.permissionModes) > 0 || len(row.acpPermissions) > 0 ||
			row.acp != nil && len(row.acp.permissions) > 0
		if hasPermissionMapping && !permissionConfig.PermissionModeEnabled(vendor) {
			t.Errorf("%s registers permission modes but is missing from defaultPermissionModeAgents", vendor)
		}
		genericACP := row.acp != nil && row.acp.startManaged == nil
		for _, mode := range agentPermissionModes(vendor) {
			if mode != "default" && (row.permissionDirection(mode) == 0 ||
				row.nativeApproval == nativeApprovalNoPrompt && row.direction[mode] == 0) {
				t.Errorf("%s mode %s has no approval direction", vendor, mode)
			}
		}
		for _, mode := range row.permissionChain(genericACP) {
			reach := row.tty.permissionModes[string(mode)].reach
			if genericACP {
				reach = row.acp.permissions[mode].reach
			}
			if reach == 0 || row.permissionDirection(string(mode)) != permissionRelaxing {
				t.Errorf("%s factory mode %s does not declare its reach", vendor, mode)
			}
			for _, record := range row.secretDelivery {
				if !slices.ContainsFunc(row.secretRecordsFor(record.os), func(check secretCheckRecord) bool {
					return secretRecordModeHit(check, string(mode))
				}) {
					t.Errorf("%s factory mode %s lacks a secret verification record on %s", vendor, mode, record.os)
				}
			}
		}
		for property, enabled := range map[string]bool{"self": row.self != nil, "plan.key": row.plan.key} {
			if enabled && declared[property] {
				t.Errorf("%s registers a second %s", vendor, property)
			}
			declared[property] = declared[property] || enabled
		}
		if row.conv != nil && (row.conv.subtaskPath != nil && row.conv.subtaskTail.limits == (nativeLimits{}) ||
			row.carrier == carrierACP && row.conv.projection != acpProjectionVendor) ||
			row.archive != nil && row.archive.locate == nil {
			t.Errorf("%s has an incomplete archive, subtask, or ACP declaration", vendor)
		}
		if (row.carrier == carrierClaudeTx) != (vendor == "claude-code") ||
			(row.carrier == carrierCodexProto) != (vendor == "codex") ||
			(row.carrier == carrierClaudeTx && row.carrierSelect != nil) {
			t.Errorf("%s violates the exact carrier mapping", vendor)
		}
	}
	for vendor, want := range map[string]string{"goose": "native", "pi": "native", "auggie": "ask",
		"jcode": "", "gemini-cli": "allow_all", "qwen-code": "auto"} {
		if got := agentAutoApproval(vendor, "", permissionStartFailures{}, true); got != want {
			t.Errorf("%s autoApproval = %q, want %q", vendor, got, want)
		}
	}
	var goose wire.AgentInfo
	projectAgentCaps("goose", &goose)
	if goose.Caps == nil || !goose.Caps.NativeNoPrompt {
		t.Fatal("Goose did not report its native approval behavior")
	}
	snapshot.Check(t, "testdata/agent_capabilities.json", "UPDATE_AGENT_CAPABILITIES", agentCapabilitySnapshot(t))
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws://127.0.0.1")
	t.Setenv("KITE_DAEMON_PERMISSION_MODE_AGENTS", "claude")
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_BUILD_CACHE_DIR", filepath.Join(dir, "fixture-build-cache"))
	cfg, err := loadConfig(false)
	if err != nil || !cfg.PermissionModeEnabled("claude") || cfg.PermissionModeEnabled("goose") {
		t.Fatalf("explicit permission agents filter = %+v, error %v", cfg, err)
	}
}

func TestNoVendorBranchGrowth(t *testing.T) {
	body, err := os.ReadFile("testdata/vendor_branch_baseline.json")
	if err != nil {
		t.Fatal(err)
	}
	var limit map[string]int
	if err := json.Unmarshal(body, &limit); err != nil {
		t.Fatal(err)
	}
	if len(limit) == 0 {
		t.Fatal("empty vendor branch baseline")
	}
	for file, count := range countVendorBranches(t) {
		if count > limit[file] {
			t.Errorf("%s: vendor branches grew from %d to %d", file, limit[file], count)
		}
	}
}

type agentLaunchSnapshot struct {
	Args  []string
	Env   []string
	OK    bool
	Files map[string]string
}

func snapshotAgentRows(t *testing.T, vendors []string) map[string]any {
	t.Helper()
	const (
		daemonCommand = "test-daemon"
		prompt        = "Read this file.\nReturn the result."
	)
	snapshots := make(map[string]any, len(vendors))
	for _, vendor := range vendors {
		tty := ttySpecFor(vendor)
		launch := map[string]any{}
		snapshots[vendor] = launch

		ptyPermissions := map[string]agentLaunchSnapshot{}
		for _, mode := range append([]string{"", "default", "attended", "unsupported"}, wire.PermissionModeVocabulary(vendor)...) {
			args, env, ok := tty.permissionArgs(mode)
			ptyPermissions[mode] = agentLaunchSnapshot{Args: args, Env: env, OK: ok}
		}
		launch["ptyPermissions"] = ptyPermissions

		headlessPermissions := map[string]agentLaunchSnapshot{}
		for _, mode := range []string{"", headlessPermissionReadOnly, headlessPermissionLead, headlessPermissionWorkspaceWrite, headlessPermissionFullAccess, "unsupported"} {
			args, env, ok := headlessPermissionArgs(vendor, mode)
			headlessPermissions[mode] = agentLaunchSnapshot{Args: args, Env: env, OK: ok}
		}
		launch["headlessPermissions"] = headlessPermissions
		launch["join"] = ttyJoinsRunningTurn(vendor)
		launch["interrupt"] = tty.interrupt()
		launch["interruptFlush"] = tty.interruptFlush
		launch["resumeRestoresContext"] = tty.resumeRestoresContext

		for _, firstPrompt := range []string{prompt, "doctor", "-leading-dash", ""} {
			_, viaArgv := tty.initialPromptArgv(firstPrompt, false)
			launch["initialPrompt/"+firstPrompt] = viaArgv
			args, ok := remoteAgentArgv(vendor, firstPrompt)
			launch["remote/"+firstPrompt] = agentLaunchSnapshot{Args: args, OK: ok}
			minimal, minimalOK := minimalRemoteAgentArgv(vendor, append([]string(nil), args...))
			launch["minimal/"+firstPrompt] = agentLaunchSnapshot{Args: minimal, OK: minimalOK}
		}
		for _, resumeKey := range []string{"", "fixture-resume-key"} {
			args, dictated, resumed := spawnArgvFor(tty, resumeKey, []string{"--extra"})
			launch["spawn/"+resumeKey] = agentLaunchSnapshot{
				Args: normalizeAgentSnapshot(args, dictated, "<generated-session>"), OK: resumed,
			}
		}

		for _, tools := range []bool{false, true} {
			var servers []mcpServerCommand
			if tools {
				servers = []mcpServerCommand{{name: "kite", command: daemonCommand, args: []string{"mcp-stdio"}}}
			}
			injected, err := tty.mcpInjectServers(servers)
			if err != nil {
				t.Fatalf("%s MCP snapshot: %v", vendor, err)
			}
			var files map[string]string
			if injected.cleanupPath != "" {
				data, err := os.ReadFile(injected.cleanupPath)
				_ = os.Remove(injected.cleanupPath)
				if err != nil {
					t.Fatal(err)
				}
				files = map[string]string{"config": string(data)}
			}
			launch["mcp/"+strconv.FormatBool(tools)] = agentLaunchSnapshot{
				Args: normalizeAgentSnapshot(injected.args, injected.cleanupPath, "<mcp-config>"),
				Env:  injected.env, Files: files,
			}
		}

		features := map[string]opencodeFeatures{"default": {}}
		if vendor == "opencode" {
			features["standalone"] = opencodeFeatures{Standalone: opencodeStandaloneYes, Major: 2}
		}
		for _, model := range []string{"", "openai/gpt-5"} {
			args, ok := headlessModelArgs(vendor, model)
			launch["headlessModel/"+model] = agentLaunchSnapshot{Args: args, OK: ok}
			for _, effort := range []string{"", "high"} {
				args, ok := headlessEffortArgs(vendor, effort)
				launch["headlessEffort/"+effort] = agentLaunchSnapshot{Args: args, OK: ok}
				for feature, oc := range features {
					key := feature + "/" + model + "/" + effort
					injection, ok := ttyModelInjection(vendor, model, oc)
					launch["ttyModel/"+key] = agentLaunchSnapshot{Args: injection.args, Env: injection.env, OK: ok}
					injection, ok = ttyEffortInjection(vendor, effort, oc)
					launch["ttyEffort/"+key] = agentLaunchSnapshot{Args: injection.args, Env: injection.env, OK: ok}
					for _, resumed := range []bool{false, true} {
						options := tuiCompletionEffort{Model: model, Effort: effort, Resumed: resumed, StopFailure: true}
						launch["completion/"+key+"/"+strconv.FormatBool(resumed)] = snapshotCompletion(t, vendor, daemonCommand, oc, options)
					}
				}
			}
		}
	}
	return snapshots
}

func normalizeAgentSnapshot(values []string, actual, placeholder string) []string {
	if actual == "" {
		return values
	}
	out := append([]string(nil), values...)
	for i, value := range out {
		out[i] = strings.ReplaceAll(value, actual, placeholder)
	}
	return out
}

func snapshotCompletion(t *testing.T, vendor, daemonCommand string, oc opencodeFeatures, options tuiCompletionEffort) agentLaunchSnapshot {
	t.Helper()
	result, err := completionInjectArgsWith(vendor, daemonCommand, "fixture-session", oc, options)
	if err != nil {
		t.Fatalf("%s completion snapshot: %v", vendor, err)
	}
	normalize := func(values []string) []string {
		pathReplaced := normalizeAgentSnapshot(values, result.cleanupPath, "<completion-dir>")
		return normalizeAgentSnapshot(pathReplaced, result.eventToken, "<event-token>")
	}
	snapshot := agentLaunchSnapshot{Args: normalize(result.args), Env: normalize(result.env)}
	if result.cleanupPath == "" {
		return snapshot
	}
	defer func() {
		releaseOwnerLock(result.cleanupPath)
		_ = os.RemoveAll(result.cleanupPath)
	}()
	snapshot.Files = map[string]string{}
	err = filepath.WalkDir(result.cleanupPath, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() == "owner.lock" {
			return nil
		}
		relative, err := filepath.Rel(result.cleanupPath, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		snapshot.Files[filepath.ToSlash(relative)] = normalize([]string{string(data)})[0]
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func countVendorBranches(t *testing.T) map[string]int {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	vendors := map[string]bool{}
	for _, info := range wire.SupportedVendors {
		vendors[info.Vendor] = true
		for _, alias := range info.Aliases {
			vendors[alias] = true
		}
	}
	counts := map[string]int{}
	for _, folder := range []string{"../relay"} {
		err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			count := 0
			isVendor := func(expr ast.Expr) bool {
				literal, ok := expr.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return false
				}
				name, err := strconv.Unquote(literal.Value)
				return err == nil && vendors[name]
			}
			ast.Inspect(file, func(node ast.Node) bool {
				switch current := node.(type) {
				case *ast.BinaryExpr:
					if (current.Op == token.EQL || current.Op == token.NEQ) && (isVendor(current.X) || isVendor(current.Y)) {
						count++
					}
				case *ast.CaseClause:
					for _, expr := range current.List {
						if isVendor(expr) {
							count++
						}
					}
				}
				return true
			})
			if count != 0 {
				absolute, err := filepath.Abs(path)
				if err != nil {
					return err
				}
				relative, err := filepath.Rel(root, absolute)
				if err != nil {
					return err
				}
				counts[filepath.ToSlash(relative)] = count
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return counts
}

// TestTTYSpecInterruptFlush opencode 需 interruptFlush（Bubbletea 孤立 Esc 挂起，须二次 Esc 冲出
// 才中断生效。Claude Code 双 Esc 会触发 rewind，Codex 单次 Esc 即可中断。
func TestTTYSpecInterruptFlush(t *testing.T) {
	if !ttySpecFor("opencode").interruptFlush {
		t.Error("opencode 应 interruptFlush=true（孤立 Esc 须二次冲出才中断）")
	}
	for _, vendor := range []string{"claude-code", "codex"} {
		if ttySpecFor(vendor).interruptFlush {
			t.Errorf("%s 不应 interruptFlush（单 Esc 即中断；claude 双 Esc 会进 rewind 误触）", vendor)
		}
	}
	// 未登记 vendor 回落默认（不 flush，单 Esc）。
	if ttySpecFor("some-future-vendor").interruptFlush {
		t.Error("未登记 vendor 应回落 interruptFlush=false")
	}
}

// TestTTYSpecCodexSuppressesUpdateCheck（[F 批]）：codex 真 TUI 启动参数含抑制更新弹窗的全局 `-c`
// 覆盖；claude/opencode/shell 不注（避免向不认此 key 的 vendor 传坏参数）。
func TestTTYSpecCodexSuppressesUpdateCheck(t *testing.T) {
	got := ttySpecFor("codex").startupArgs
	joined := ""
	for _, a := range got {
		joined += a + " "
	}
	if !bytes.Contains([]byte(joined), []byte("check_for_update_on_startup=false")) {
		t.Fatalf("codex startupArgs 应含抑制更新检查的 -c 覆盖，得 %v", got)
	}
	for _, vendor := range []string{"claude-code", "opencode", "shell"} {
		if len(ttySpecFor(vendor).startupArgs) != 0 {
			t.Errorf("%s 不应注入 startupArgs（仅 codex 需要），得 %v", vendor, ttySpecFor(vendor).startupArgs)
		}
	}
}

// TestTTYSpecForUnknownFallsBackSafe 未登记 vendor 回落安全默认（Esc + 裸路径），绝不返回空中断键
// （空会让 Stop 写 0 字节、中断失效——回落兜底防漏配把会话写死）。
func TestTTYSpecForUnknownFallsBackSafe(t *testing.T) {
	s := ttySpecFor("some-future-vendor")
	if !bytes.Equal(s.interrupt(), []byte{0x1b}) {
		t.Errorf("未知 vendor 应回落 Esc(0x1b)，得 %v", s.interrupt())
	}
	if s.fileRef != fileRefBare {
		t.Errorf("未知 vendor 应回落裸路径，得 %d", s.fileRef)
	}
}

// TestTTYSpecInterruptDefaultsEsc 即便登记项漏配 interruptBytes，interrupt() 也回落 Esc——
// 防止 Stop() 写空字节导致「中断键无效、会话卡死无法中断」。
func TestTTYSpecInterruptDefaultsEsc(t *testing.T) {
	s := ttySpec{} // 全零值，未配中断键
	if !bytes.Equal(s.interrupt(), []byte{0x1b}) {
		t.Errorf("漏配中断键应回落 Esc(0x1b)，得 %v", s.interrupt())
	}
}

// TestTTYSpecFormatFileRef 裸路径与 @ 两种引用格式都末尾留空格、不回车（与本地敲 TUI 同一交互）。
func TestTTYSpecFormatFileRef(t *testing.T) {
	const p = "/home/u/ws/.kite-uploads/shot-abc.png"
	if got := (ttySpec{fileRef: fileRefBare}).formatFileRef(p); got != p+" " {
		t.Errorf("裸路径格式错：%q", got)
	}
	if got := (ttySpec{fileRef: fileRefAt}).formatFileRef(p); got != "@"+p+" " {
		t.Errorf("@ 路径格式错：%q", got)
	}
}

// TestTTYSpecArgv baseArgs 前缀拼在用户 ExtraArgs 之前，且不改入参底层数组。
func TestTTYSpecArgv(t *testing.T) {
	// 三家当前 baseArgs 为空：argv 即用户 ExtraArgs 原样。
	if got := ttySpecFor("claude-code").argv([]string{"--foo"}); len(got) != 1 || got[0] != "--foo" {
		t.Errorf("空 baseArgs 应原样返回 ExtraArgs，得 %v", got)
	}
	// 带前缀时顺序 = baseArgs + extraArgs。
	s := ttySpec{baseArgs: []string{"tui"}}
	got := s.argv([]string{"--model", "x"})
	want := []string{"tui", "--model", "x"}
	if len(got) != len(want) {
		t.Fatalf("argv 长度错：%v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d]=%q 期望 %q", i, got[i], want[i])
		}
	}
	// 入参底层数组不被污染（argv 内部 make 新切片）。
	extra := []string{"a"}
	_ = ttySpec{baseArgs: []string{"b"}}.argv(extra)
	if len(extra) != 1 || extra[0] != "a" {
		t.Errorf("argv 污染了入参 extraArgs：%v", extra)
	}
}

// 授权钩子接不接确认框只看系统与版本；读不出版本按不支持。
func TestTTYSpecPermissionHookRegistration(t *testing.T) {
	for _, tc := range []struct{ goos, version, signal string }{
		{"linux", "2.1.357 (Claude Code)", "blocked"},
		{"linux", "2.1.358 (Claude Code)\n", "permission"},
		{"darwin", "2.2.0", "blocked"},
		{"linux", "2.1.358-beta.1", "blocked"},
		{"linux", "", "blocked"},
		{"windows", "2.1.358 (Claude Code)", "blocked"},
	} {
		injection, err := completionInjectArgsWith("claude-code", "/bin/kite-daemon", "version-table", opencodeFeatures{},
			tuiCompletionEffort{PermissionWait: permissionWaitEnabled(tc.goos, tc.version)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { releaseOwnerLock(injection.cleanupPath); _ = os.RemoveAll(injection.cleanupPath) })
		var settings struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Command string `json:"command"`
					Timeout int    `json:"timeout"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal([]byte(injection.args[slices.Index(injection.args, "--settings")+1]), &settings); err != nil {
			t.Fatal(err)
		}
		hook := settings.Hooks["PermissionRequest"][0].Hooks[0]
		if !strings.Contains(hook.Command, "--signal") || !strings.Contains(hook.Command, tc.signal) || (hook.Timeout == 43260) != (tc.signal == "permission") {
			t.Errorf("%s %q: %q timeout %d", tc.goos, tc.version, hook.Command, hook.Timeout)
		}
	}
}

// ── 机器级「各 agent 默认权限档」（permissionModes 表 + permissionArgs）─────────────────────

// TestTTYSpecPermissionModes 全档位表映射：档→启动参数 / 注入环境逐一钉死（daemon 侧权威映射，
// 档位值改动须显式改本表而非散落）。"default" 档显式注册成空形态（已知档位、不 warn、原生默认）。
func TestTTYSpecPermissionModes(t *testing.T) {
	cases := []struct {
		vendor string
		mode   string
		args   []string
		env    []string
	}{
		// kimi：`-y/--yolo`、`--auto`、`--plan`；default=manual 无 flag。
		{"kimi", "default", nil, nil},
		{"kimi", "yolo", []string{"--yolo"}, nil},
		{"kimi", "auto", []string{"--auto"}, nil},
		{"kimi", "plan", []string{"--plan"}, nil},
		// Claude native default is conservative; 2.1.217 calls the explicit profile manual.
		{"claude-code", "default", nil, nil},
		{"claude-code", "attended", []string{"--permission-mode", "manual"}, nil},
		{"claude-code", "manual", []string{"--permission-mode", "manual"}, nil},
		{"claude-code", "auto", []string{"--permission-mode", "auto"}, nil},
		{"claude-code", "acceptEdits", []string{"--permission-mode", "acceptEdits"}, nil},
		{"claude-code", "plan", []string{"--permission-mode", "plan"}, nil},
		{"claude-code", "bypassPermissions", []string{"--permission-mode", "bypassPermissions"}, nil},
		// codex：Approve for me = on-request + workspace-write + auto_review；default=无参数。
		{"codex", "default", nil, nil},
		{"codex", "attended", []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}, nil},
		{"codex", "manual", []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}, nil},
		{"codex", "auto", []string{"-a", "on-request", "-s", "workspace-write", "-c", "approvals_reviewer='auto_review'", "-c", "apps._default.approvals_reviewer='auto_review'"}, nil},
		{"codex", "plan", []string{"-s", "read-only", "-c", "approvals_reviewer='user'", "-c", "apps._default.approvals_reviewer='user'"}, nil},
		{"codex", "yolo", []string{"-a", "never", "-s", "danger-full-access"}, nil},
		// opencode：无 CLI flag，OPENCODE_CONFIG_CONTENT 内联 JSON env。
		{"opencode", "default", nil, nil},
		// ask 与 attended 是同一套启动配置：中继按 attended 判断 ask 能不能选。
		{"opencode", "attended", nil, []string{`OPENCODE_CONFIG_CONTENT={"permission":"ask"}`}},
		{"opencode", "ask", nil, []string{`OPENCODE_CONFIG_CONTENT={"permission":"ask"}`}},
		{"opencode", "allow", nil, []string{`OPENCODE_CONFIG_CONTENT={"permission":"allow"}`}},
		// copilot：`--allow-all-tools` / `--allow-all`。
		{"copilot", "default", nil, nil},
		{"copilot", "allow-all-tools", []string{"--allow-all-tools"}, nil},
		{"copilot", "allow-all", []string{"--allow-all"}, nil},
		// qoder：`--permission-mode <档>`（accept_edits/auto/bypass_permissions）。
		{"qoder", "default", nil, nil},
		{"qoder", "accept_edits", []string{"--permission-mode", "accept_edits"}, nil},
		{"qoder", "auto", []string{"--permission-mode", "auto"}, nil},
		{"qoder", "bypass_permissions", []string{"--permission-mode", "bypass_permissions"}, nil},
		// CodeBuddy：官网 camelCase 权限档。
		{"codebuddy", "default", nil, nil},
		{"codebuddy", "attended", []string{"--permission-mode", "default"}, nil},
		{"codebuddy", "acceptEdits", []string{"--permission-mode", "acceptEdits"}, nil},
		{"codebuddy", "auto", []string{"--permission-mode", "auto"}, nil},
		{"codebuddy", "dontAsk", []string{"--permission-mode", "dontAsk"}, nil},
		{"codebuddy", "plan", []string{"--permission-mode", "plan"}, nil},
		{"codebuddy", "bypassPermissions", []string{"--permission-mode", "bypassPermissions"}, nil},
		{"qwen-code", "attended", []string{"--approval-mode", "default"}, nil},
		{"qwen-code", "auto", []string{"--approval-mode", "auto"}, nil},
		{"qwen-code", "auto-edit", []string{"--approval-mode", "auto-edit"}, nil},
		{"qwen-code", "yolo", []string{"--approval-mode", "yolo"}, nil},
		{"gemini-cli", "attended", []string{"--approval-mode", "default"}, nil},
		{"gemini-cli", "auto_edit", []string{"--approval-mode", "auto_edit"}, nil},
		{"gemini-cli", "yolo", []string{"--approval-mode", "yolo"}, nil},
		{"openclaude", "attended", []string{"--permission-mode", "default"}, nil},
		{"openclaude", "auto", []string{"--permission-mode", "auto"}, nil},
		{"openclaude", "acceptEdits", []string{"--permission-mode", "acceptEdits"}, nil},
		{"openclaude", "bypassPermissions", []string{"--permission-mode", "bypassPermissions"}, nil},
		{"aider", "attended", nil, nil},
		{"aider", "yolo", []string{"--yes-always"}, nil},
		{"goose", "attended", nil, []string{"GOOSE_MODE=approve"}},
		{"goose", "auto", nil, []string{"GOOSE_MODE=auto"}},
		{"goose", "smart_approve", nil, []string{"GOOSE_MODE=smart_approve"}},
		{"ante", "attended", []string{"--permission-mode", "strict"}, nil},
		{"ante", "auto", []string{"--permission-mode", "auto"}, nil},
		{"ante", "yolo", []string{"--yolo"}, nil},
		{"kilo", "attended", nil, nil},
		{"kilo", "auto", []string{"--auto"}, nil},
		{"rovo-dev", "attended", nil, nil},
		{"rovo-dev", "yolo", []string{"--yolo"}, nil},
		{"muse", "never", []string{"--approval-mode", "never"}, nil},
		{"mistral-vibe", "smart-approve", []string{"--approval-policy", "smart-approve"}, nil},
		{"mistral-vibe", "auto-approve", []string{"--approval-policy", "auto-approve"}, nil},
		{"mimo-code", "attended", nil, nil},
		{"mimo-code", "allow", nil, []string{`MIMOCODE_PERMISSION={"*":"allow","external_directory":"ask"}`}},
		{"autohand", "unrestricted", []string{"--unrestricted"}, nil},
		{"oh-my-pi", "attended", []string{"--approval-mode", "always-ask"}, nil},
		{"crush", "attended", nil, nil},
		{"crush", "yolo", []string{"--yolo"}, nil},
	}
	for _, c := range cases {
		args, env, ok := ttySpecFor(c.vendor).permissionArgs(c.mode)
		if !ok {
			t.Errorf("%s 档位 %q 应是已登记档（ok=true）", c.vendor, c.mode)
			continue
		}
		if !equalStrs(args, c.args) {
			t.Errorf("%s 档位 %q args 错：得 %v 期望 %v", c.vendor, c.mode, args, c.args)
		}
		if !equalStrs(env, c.env) {
			t.Errorf("%s 档位 %q env 错：得 %v 期望 %v", c.vendor, c.mode, env, c.env)
		}
	}
	for vendor, chain := range map[string][]string{"qwen-code": {"auto", "auto-edit"}, "gemini-cli": {"yolo", "auto_edit"},
		"openclaude": {"auto", "acceptEdits"}, "aider": {"yolo"}, "goose": nil, "ante": {"auto"}, "kilo": {"auto"},
		"rovo-dev": {"yolo"}, "muse": nil, "mistral-vibe": {"smart-approve"}, "mimo-code": nil,
		"autohand": {"unrestricted"}, "oh-my-pi": nil, "crush": {"yolo"}} {
		if !slices.Equal(ttySpecFor(vendor).factoryPermissionChain, chain) {
			t.Errorf("%s factory chain = %q, want %q", vendor, ttySpecFor(vendor).factoryPermissionChain, chain)
		}
	}
	for _, expected := range []struct {
		vendor string
		mode   wire.PermissionMode
		form   acpPermissionForm
	}{
		{"antigravity", "attended", acpPermissionForm{setMode: "default"}},
		{"antigravity", "auto", acpPermissionForm{kind: wire.PermissionKindAuto, native: "auto", setMode: "auto", reach: permissionGuarded}},
		{"antigravity", "plan", acpPermissionForm{kind: wire.PermissionKindPlan, native: "plan", setMode: "plan"}},
		{"antigravity", "accept-edits", acpPermissionForm{kind: wire.PermissionKindAcceptEdits, native: "accept-edits", setMode: "accept-edits", reach: permissionEdits}},
		{"antigravity", "bypassPermissions", acpPermissionForm{kind: wire.PermissionKindAllowAll, args: []string{"--dangerously-skip-permissions"}, argsBefore: "acp", reach: permissionAll}},
		{"grok", "attended", acpPermissionForm{}},
		{"grok", "auto", acpPermissionForm{kind: wire.PermissionKindAuto, sessionMeta: map[string]any{"autoMode": true}, reach: permissionGuarded}},
		{"grok", "yolo", acpPermissionForm{kind: wire.PermissionKindAllowAll, sessionMeta: map[string]any{"yoloMode": true}, reach: permissionAll}},
		{"kiro", "attended", acpPermissionForm{}},
		{"kiro", "approve-for-me", acpPermissionForm{kind: wire.PermissionKindAuto, native: "Approve for me", sessionMeta: map[string]any{"kiro": map[string]any{"policyPreset": []string{"approve-for-me"}}}, reach: permissionGuarded}},
		{"kiro", "allow-all", acpPermissionForm{kind: wire.PermissionKindAllowAll, sessionMeta: map[string]any{"kiro": map[string]any{"policyPreset": []string{"allow-all"}}}, reach: permissionAll}},
		{"hermes", "attended", acpPermissionForm{setMode: "default"}},
		{"hermes", "accept_edits", acpPermissionForm{kind: wire.PermissionKindAcceptEdits, native: "accept_edits", setMode: "accept_edits", reach: permissionEdits}},
		{"hermes", "yolo", acpPermissionForm{kind: wire.PermissionKindAllowAll, env: []string{"HERMES_YOLO_MODE=1"}, reach: permissionAll}},
		{"minimax-code", "attended", acpPermissionForm{setMode: "default"}},
		{"minimax-code", "plan", acpPermissionForm{kind: wire.PermissionKindPlan, native: "plan", setMode: "plan"}},
		{"minimax-code", "auto", acpPermissionForm{kind: wire.PermissionKindAuto, native: "auto", configValue: "auto", reach: permissionGuarded}},
		{"minimax-code", "bypassPermissions", acpPermissionForm{kind: wire.PermissionKindAllowAll, native: "bypassPermissions", configValue: "bypassPermissions", reach: permissionAll}},
		{"command-code", "attended", acpPermissionForm{setMode: "default"}},
		{"command-code", "bypass", acpPermissionForm{kind: wire.PermissionKindAllowAll, native: "bypass", setMode: "bypass", reach: permissionAll}},
		{"command-code", "auto-accept", acpPermissionForm{kind: wire.PermissionKindAcceptEdits, native: "auto-accept", setMode: "auto-accept", reach: permissionEdits}},
	} {
		if actual, ok := agentRows[expected.vendor].acp.permissions[expected.mode]; !ok || !reflect.DeepEqual(actual, expected.form) {
			t.Errorf("%s ACP permission %s = %+v, want %+v", expected.vendor, expected.mode, actual, expected.form)
		}
	}
	if agentRows["minimax-code"].acp.permissionConfigID != "permissionMode" || !ttySpecFor("rovo-dev").permissionArgsAfterBase {
		t.Fatal("missing ACP config ID or terminal subcommand positioning")
	}
	// 别名归一（claude → claude-code）同表命中。
	if _, _, ok := ttySpecFor("claude").permissionArgs("plan"); !ok {
		t.Error("别名 claude 应归一到 claude-code 命中档位表")
	}
}

// Unknown profiles are unmappable; StartAgent rejects them. Empty/default and attended always
// have an explicit conservative mapping for supported TUI vendors.
func TestTTYSpecPermissionArgsFailClosed(t *testing.T) {
	for _, vendor := range []string{"kimi", "claude-code", "codex", "opencode", "copilot", "qoder", "codebuddy"} {
		if args, env, ok := ttySpecFor(vendor).permissionArgs("bogus-mode"); ok || args != nil || env != nil {
			t.Errorf("%s 未知档应 ok=false 且空结果，得 ok=%v args=%v env=%v", vendor, ok, args, env)
		}
	}
	for _, vendor := range []string{"kimi", "claude-code", "codex", "opencode", "copilot", "qoder", "trae", "codebuddy"} {
		if args, env, ok := ttySpecFor(vendor).permissionArgs(""); !ok || len(args) > 0 || len(env) > 0 {
			t.Errorf("%s 空档应命中空形态 default（ok=true 无注入），得 ok=%v args=%v env=%v", vendor, ok, args, env)
		}
	}
	for _, vendor := range []string{"kimi", "claude-code", "codex", "opencode", "copilot", "qoder", "trae", "codebuddy"} {
		if _, _, ok := ttySpecFor(vendor).permissionArgs("attended"); !ok {
			t.Errorf("%s attended 应有保守映射", vendor)
		}
	}
	if _, _, ok := ttySpecFor("shell").permissionArgs("yolo"); ok {
		t.Error("shell 不是 agent TUI，任何档应 ok=false")
	}
	// 未登记 vendor 回落安全默认 spec（表空）→ 同样不可映射、由入口 fail closed。
	if _, _, ok := ttySpecFor("no-such-vendor").permissionArgs("yolo"); ok {
		t.Error("未登记 vendor 应 ok=false")
	}
}

// equalStrs 比对两个字符串切片（nil 与空切片等价）。
func equalStrs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func agentCapabilitySnapshot(t *testing.T) []string {
	t.Helper()
	const fixture = "testdata/agent_capabilities.json"
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "local"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	for _, name := range strings.Fields("XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME XDG_STATE_HOME XDG_RUNTIME_DIR CLAUDE_CONFIG_DIR CODEX_HOME ANTHROPIC_MODEL ANTHROPIC_DEFAULT_MODEL CLAUDE_CODE_EFFORT_LEVEL CLAUDE_CODE_PROVIDER_MANAGED_BY_HOST KITE_DAEMON_AGENTS_DIR KITE_DAEMON_CLAUDE_BIN KITE_DAEMON_PERMISSION_MODE_AGENTS APPDATA ProgramData XDG_BIN_HOME GOBIN GOPATH UPDATE_AGENT_CAPABILITIES") {
		t.Setenv(name, "")
	}
	for name, body := range map[string]string{
		".claude/settings.json": `{"model":"opus","env":{"CLAUDE_CODE_EFFORT_LEVEL":"low"}}`,
		".codex/config.toml":    "model = \"gpt-test\"\nmodel_reasoning_effort = \"low\"\n",
	} {
		path := filepath.Join(root, name)
		err := os.MkdirAll(filepath.Dir(path), 0o700)
		if err == nil {
			err = os.WriteFile(path, []byte(body), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	inputs := []string{""}
	for _, spec := range wire.SupportedVendors {
		inputs = append(inputs, spec.Name, spec.Vendor, " "+strings.ToUpper(spec.Vendor)+" ")
		inputs = append(inputs, spec.Aliases...)
	}
	slices.Sort(inputs)
	inputs = slices.Compact(inputs)
	managedPaths := []string{"/etc/claude-code/managed-settings.json", "/etc/claude-code/managed-settings.d", filepath.Join(claudeConfigDir(root), "managed-settings.json")}
	omitClaudeDefaults := runtime.GOOS != "linux" || slices.ContainsFunc(managedPaths, func(path string) bool {
		_, err := os.Stat(path)
		return !os.IsNotExist(err)
	})
	_, err := os.Stat(fixture)
	missing := os.IsNotExist(err)
	if missing && omitClaudeDefaults {
		t.Fatal("capability baseline capture requires Linux without Claude managed settings")
	}
	var rows []string
	zeros := map[string]int{}
	add := func(input, key string, value any) {
		if s := reflect.ValueOf(value); !s.IsValid() || s.IsZero() {
			zeros[key]++
		} else {
			zeros[key] += 0
			rows = append(rows, input+"\t"+key+"\t"+strings.ReplaceAll(capValue(value), root, "<root>"))
		}
	}
	if omitClaudeDefaults {
		rows = slices.DeleteFunc(snapshot.Read(t, fixture), func(line string) bool {
			input, _, _ := strings.Cut(line, "\t")
			return !strings.Contains(line, "\tdefaults\t") || wire.VendorOf(input) != "claude-code"
		})
	}
	l := &RelayLink{runtimeKeys: &runtimeKeys{machineReason: "guard_unavailable"}}
	quota, hi := defaultAgentQuotaProviders(), newAgentSayHiService(&Config{}).providers
	openCodeScreen := openCodeNativeQuestionPane(t)
	claudeScreen := "Enter to select · Tab/Arrow keys to navigate · Esc\nto cancel"
	questions := []wire.ConvQuestion{{Header: "Preference", Text: "Which option do you prefer: alpha or beta?", Free: true, Options: []wire.ConvQuestionOption{{Index: 0, Label: "alpha", Hint: "Choose alpha."}, {Index: 1, Label: "beta", Hint: "Choose beta."}}}}
	add("_global", "agentsBaseDir", agentsBaseDir(func(string) string { return filepath.Join(root, "dsh") }, "linux", root))
	for key, value := range map[string]any{
		"candidateBinDirs/linux": candidateBinDirs(root, "linux"), "candidateBinDirs/darwin": candidateBinDirs(root, "darwin"), "candidateBinDirs/windows": candidateBinDirs(root, "windows"),
		"legacyDefaultAgent": legacyDefaultAgent, "legacyClaudeBin": legacyClaudeBin, "legacyAgentsSeeds": legacyAgentsSeeds,
		"defaultPermissionModeAgents": strings.Join(permissionModeAgentsFromRows(), ","), "planKeyAgent": planKeyAgent(),
	} {
		add("_global", key, value)
	}
	for _, v := range inputs {
		help, _ := helpPatternsFor(v)
		list, _ := listCommandFor(v)
		tty, _ := ttyContractFor(v)
		sw, _ := switchSpecFor(v)
		info := wire.AgentInfo{Name: v, Vendor: v}
		applyAgentLoginStatus(&info)
		imageArgs, imageOK := applyHeadlessImageArgs(v, []string{"exec", "prompt"}, []string{"image.png"})
		stop := classifyModelStop(v, modelStopRaw{Native: "server_overloaded"})
		record := tuiCompletionRecord{ModelStop: &wire.ModelStop{Vendor: v, Excerpt: "The 'test-model'" + codexModelNotAvailablePrefix + " a ChatGPT account."}}
		applyModelUnavailableCode(&record)
		_, archiveErr := locateTranscript(v, root, "")
		model, effort := readAgentDefaults(v)
		switch {
		case !omitClaudeDefaults || wire.VendorOf(v) != "claude-code":
			add(v, "defaults", [2]string{model, effort})
		case model != "" || effort != "":
			t.Errorf("defaults for %q under host policy = %q, %q", v, model, effort)
		}
		for key, value := range map[string]any{
			"isSelfRuntime": isSelfRuntime(v), "usesPlanKey": usesPlanKey(v), "planRunOptions": planRunOptions(v),
			"needsACPUpgradeNotice": needsACPUpgradeNotice(v), "startBudget": startBudget(v),
			"autoReadsModels": autoReadsModels(v), "modelCatalog": modelCatalog(v), "helpPatternsFor": help,
			"listCommandFor": list, "listArgvFor": listArgvFor(v), "ttyContractFor": tty,
			"ttyGuardsConfig": ttyGuardsConfig(v), "ttyDenied": ttyDenied(v),
			"modelEffortsOnProbe": modelEffortsOnProbe(v), "modelEffortsOnRefresh": modelEffortsOnRefresh(v),
			"accountProbeFor": accountProbeFor(v), "sayHi": hi[v], "usesHeadlessFeatures": usesHeadlessFeatures(v),
			"processOriginFor": processOriginFor(v), "rolloutScans": rolloutScans(v), "signedInByState": signedInByState(v),
			"hasConvProjection": hasConvProjection(v), "convConfigureFor": convConfigureFor(v),
			"convInterruptPrefix": convInterruptPrefix(v), "resumeHistoryGap": resumeHistoryGap(v),
			"compactScreenFor": compactScreenFor(v), "askProofFromDrive": askProofFromDrive(v), "askFallbackOf": askFallbackOf(v),
			"askScreenScrollback": askScreenScrollback(v), "nativePanelFor": nativePanelFor(v), "subtaskPathFor": subtaskPathFor(v),
			"subtaskOrdinal": subtaskOrdinal(v), "switchEffortCommand": switchEffortCommand(v),
			"switchStashesDraft": switchStashesDraft(v), "switchEffortPersists": switchEffortPersists(v),
			"switchEchoValue": switchEchoValue(v), "switchEchoAlias": switchEchoAlias(v), "switchSpecFor": sw,
			"carrierExact": carrierExact(v), "managed": isManagedAgentVendor(v), "managedVendorDirName": managedVendorDirName(v),
			"runtimeKeyFacts":     l.withRuntimeKeyFacts([]wire.AgentInfo{info})[0].RuntimeKey,
			"readiness":           markReadinessCapability([]wire.AgentInfo{info})[0].Readiness,
			"snapshotAgentConfig": snapshotAgentConfig(v), "loginHint": vendorLoginHint(v), "loginStatus": info.AccountStatus,
			"imageSuffix": headlessImagePromptSuffix(v, []string{"image.png"}), "imageArgs": imageArgs,
			"imageOK": imageOK, "imageRPC": headlessImageArgs(v), "modelStop": stop.Code, "unavailable": record.Code,
			"archivable": isArchivableFileVendor(v), "subtaskLimits": (&childProcess{vendor: v}).limits(),
			"flatEfforts":        len(applyFlatEfforts([]wire.AgentInfo{info}, map[string][]string{v: {"low"}})[0].Efforts) > 0,
			"projectedAgentCaps": info.Caps,
		} {
			add(v, key, value)
		}
		add(v, "locateTranscript", fmt.Sprint(archiveErr))
		switch provider := quota[v].(type) {
		case unsupportedAgentQuotaProvider:
			add(v, "quota", fmt.Sprintf("unsupported:%s:%x", provider.errorCode, sha256.Sum256([]byte(provider.message))))
		default:
			add(v, "quota", map[bool]any{true: "probe"}[provider != nil])
		}
		for key, screen := range map[string]string{"claude": claudeScreen, "opencode": openCodeScreen} {
			driver := askDriver{vendor: v}
			panel, parsed := askParse(v, screen)
			_, driveParsed := driver.parse(screen)
			_, _, menu := detectConvMenu(v, []byte(screen))
			add(v, "ask/"+key, [6]bool{parsed, panel.pageMatches(v, questions, 0), askPanelGone(v, screen), driveParsed, driver.gone(screen), menu})
		}
	}
	t.Run("effortOverride", func(t *testing.T) {
		t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "low")
		for _, v := range inputs {
			add(v, "effortOverride", effortAfterEnvOverride(v, "high"))
			add(v, "startupEffortReason", startupEffortReason(v, "high"))
		}
	})
	t.Run("quotaEnv", func(t *testing.T) {
		names := strings.Fields("CODEX_HOME OPENAI_API_KEY CODEX_ACCESS_TOKEN COPILOT_HOME COPILOT_GITHUB_TOKEN GH_TOKEN GITHUB_TOKEN GH_HOST COPILOT_GH_HOST CLAUDE_CONFIG_DIR CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_AUTH_TOKEN QODER_HOME QODER_CONFIG_DIR QODER_PERSONAL_ACCESS_TOKEN GROK_HOME XAI_API_KEY")
		for _, name := range names {
			t.Setenv(name, "fixture")
		}
		for _, v := range inputs {
			for key, env := range map[string][]string{"quotaProcessEnv": agentQuotaProcessEnvironment(v), "ttyProbeEnv": ttyProbeEnv(v)} {
				allowed := slices.DeleteFunc(append([]string(nil), env...), func(entry string) bool {
					name, _, _ := strings.Cut(entry, "=")
					return !slices.Contains(names, name)
				})
				slices.Sort(allowed)
				add(v, key, allowed)
			}
		}
	})
	for key, count := range zeros {
		rows = append(rows, "_zero\t"+key+"\t"+strconv.Itoa(count))
	}
	slices.Sort(rows)
	if missing {
		body, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		emitAgentCapabilityBaseline(t, append(body, '\n'))
	}
	return rows
}

func capValue(value any) string {
	var encode func(reflect.Value) string
	encode = func(v reflect.Value) string {
		if !v.IsValid() {
			return "nil"
		}
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			return encode(v.Elem())
		case reflect.Func:
			if v.IsNil() {
				return "nil"
			}
			return "func"
		case reflect.String:
			return strconv.Quote(v.String())
		case reflect.Array, reflect.Slice:
			var parts []string
			for i := 0; i < v.Len(); i++ {
				parts = append(parts, encode(v.Index(i)))
			}
			return "[" + strings.Join(parts, ",") + "]"
		case reflect.Map:
			parts := make([]string, 0, v.Len())
			for _, k := range v.MapKeys() {
				parts = append(parts, encode(k)+":"+encode(v.MapIndex(k)))
			}
			slices.Sort(parts)
			return "{" + strings.Join(parts, ",") + "}"
		case reflect.Struct:
			if v.Type() == reflect.TypeFor[regexp.Regexp]() {
				return encode(v.FieldByName("expr"))
			}
			var parts []string
			for i := 0; i < v.NumField(); i++ {
				name := v.Type().Field(i).Name
				switch v.Type().Name() + "." + name {
				case "switchSpec.vendor", "switchSpec.effortCommand", "switchSpec.stashDraft", "switchSpec.effortPersists", "switchSpec.echoValue", "switchSpec.echoAlias", "agentListCommand.argv", "runOptionsTTYContract.guardConfig", "runOptionsTTYContract.denied":
					continue
				}
				parts = append(parts, name+":"+encode(v.Field(i)))
			}
			return "{" + strings.Join(parts, ",") + "}"
		default:
			return fmt.Sprint(v)
		}
	}
	return encode(reflect.ValueOf(value))
}

func emitAgentCapabilityBaseline(t *testing.T, body []byte) {
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(compressed.Bytes())
	for i := 0; i < len(data); i += 1000 {
		t.Logf("AGENT_BASELINE agent_capabilities.json %d %s", i, data[i:min(i+1000, len(data))])
	}
	t.Fatal("recorded agent_capabilities.json; recover the fixture from CI logs")
}
