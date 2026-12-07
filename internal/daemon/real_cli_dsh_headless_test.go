package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/lumenlanai/kite/wire"
)

const (
	dshRealLaunchHelper  = "KITE_TEST_DSH_HEADLESS_LAUNCHER"
	dshRealNativeBin     = "KITE_TEST_DSH_NATIVE_BIN"
	dshRealRuntimeHome   = "KITE_TEST_DSH_RUNTIME_HOME"
	dshRealLaunchCapture = "KITE_TEST_DSH_LAUNCH_CAPTURE"
)

type dshRealHeadlessLaunch struct {
	Args    []string `json:"argv"`
	Patches []string `json:"patches"`
	// Present records existence at process start, not just after cleanup.
	Present []bool `json:"patch_present_at_start"`
	// Only canonical config hashes are retained, never YAML bodies.
	ConfigDigests []string `json:"selection_config_sha256"`
}

func dshRealSelectionDigest(config map[string]any) (string, error) {
	canonical, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

// Split launcher --patch forms without inspecting YAML or credentials. The
// second return value is the same argv with only these options omitted, used
// for the single-fault real-CLI proof.
func dshRealPatchArgs(args []string) (paths, without []string, err error) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--patch":
			if i+1 == len(args) || args[i+1] == "" {
				return nil, nil, fmt.Errorf("missing patch path")
			}
			i++
			paths = append(paths, args[i])
		case strings.HasPrefix(args[i], "--patch="):
			p := strings.TrimPrefix(args[i], "--patch=")
			if p == "" {
				return nil, nil, fmt.Errorf("empty patch path")
			}
			paths = append(paths, p)
		default:
			without = append(without, args[i])
		}
	}
	return paths, without, nil
}

// 🔴 下面这个观测 launcher 被 b07e32274（清旧用例）误删过：真机门照样编译、照样「ok」——
// launcher 匹配不到用例就打印 no tests to run 并以 0 退出，DeepSeek 无人值守门因此整片失效。
// 它与 TestRealCLIDSHHeadlessProbePreservesArgvAndIsolatesRuntime（launcher 自证）必须随 TestRealCLI_DSH_Headless 同进同出。
// Reads only this invocation's synthetic selection overlay. Config may contain
// an extension field; its hash proves preservation without retaining its body.
func dshRealOverlayDigest(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var entries []struct {
		ID     string         `yaml:"id"`
		Config map[string]any `yaml:"config"`
	}
	if err := yaml.Unmarshal(body, &entries); err != nil {
		return "", err
	}
	if len(entries) != 1 || entries[0].ID != "agent-default-model" || entries[0].Config == nil {
		return "", fmt.Errorf("expected one default-model selection config")
	}
	return dshRealSelectionDigest(entries[0].Config)
}

func dshRealShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func dshRealInstallHeadlessProbe(t *testing.T, root, bin, runtimeHome string) (string, string) {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launcher, capture := filepath.Join(root, "dsh-launch"), filepath.Join(root, "launch.json")
	script := "#!/bin/sh\nexec " + dshRealShellQuote(testBin) + " -test.run='^TestDSHRealHeadlessLauncher$' -- \"$@\"\n"
	if err := os.WriteFile(launcher, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{dshRealLaunchHelper: "1", dshRealNativeBin: bin, dshRealRuntimeHome: runtimeHome, dshRealLaunchCapture: capture} {
		t.Setenv(name, value)
	}
	return launcher, capture
}

type dshRealHomeEntry struct {
	Mode     os.FileMode
	Size     int64
	Modified int64
	Digest   [32]byte
}

// Only called on this test's freshly created synthetic user HOME, never the
// person's real HOME/DSH_HOME. Unexpected credential-shaped files are detected
// by metadata without opening them.
func dshRealHomeSnapshot(root string) (map[string]dshRealHomeEntry, error) {
	result := map[string]dshRealHomeEntry{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		state := dshRealHomeEntry{Mode: info.Mode(), Size: info.Size(), Modified: info.ModTime().UnixNano()}
		if info.Mode().IsRegular() && d.Name() != ".env" && !strings.Contains(strings.ToLower(d.Name()), "credential") {
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			state.Digest = sha256.Sum256(body)
		}
		result[relative] = state
		return nil
	})
	return result, err
}

func TestRealCLI_DSH_Headless(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	bin, manager := dshRealBin(t)
	catalog := newDSHReal(t, "read-only")
	catalog.refreshOptions()
	_, selector := catalog.selectNonDefault("model")
	_, effort := catalog.selectNonDefault("thought_level", "off")
	var route []string
	if json.Unmarshal([]byte(selector), &route) != nil || len(route) != 2 || route[0] != "deepseek-official" {
		t.Fatal("headless gate requires a real official provider/model selection")
	}

	mode := os.Getenv("KITE_DSH_TEST_HEADLESS_CASE")
	if mode == "" {
		mode = "model-depth"
	}
	if mode != "model-depth" && mode != "effort-only" && mode != "model-only" {
		t.Fatal("unknown headless test case")
	}
	effortOnly, modelOnly := mode == "effort-only", mode == "model-only"
	requestedModel := route[1]
	_, baselineSelector := catalog.selectNonDefault("model", selector)
	var baselineRoute []string
	if json.Unmarshal([]byte(baselineSelector), &baselineRoute) != nil || len(baselineRoute) != 2 || baselineRoute[0] != route[0] {
		t.Fatal("headless baseline requires another real model on the same official provider")
	}
	baseModel := baselineRoute[1]
	if effortOnly {
		baseModel, requestedModel = route[1], ""
	}
	baseEffort := "off"
	requestedEffort, expectedEffort := effort, effort
	if modelOnly {
		requestedEffort, expectedEffort = "", baseEffort
	}
	userHome, workspace, _, _ := dshRealDirs(t)
	runtimeHome, _, _, _ := dshRealDirs(t)
	// Initialize a real shipped profile without inference or any credential,
	// then put a deliberate, public model/depth choice in its user patch.
	ctxInit, cancelInit := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelInit()
	init := exec.CommandContext(ctxInit, bin, "--profile", "headless", "--dump-config")
	for _, entry := range dshRealEnv(runtimeHome, "read-only") {
		if !strings.HasPrefix(entry, "DEEPSEEK_API_KEY=") {
			init.Env = append(init.Env, entry)
		}
	}
	init.Stdout, init.Stderr = io.Discard, io.Discard
	if err := init.Run(); err != nil {
		t.Fatalf("initialize isolated native headless profile: %T", err)
	}
	baseConfig := map[string]any{
		"provider": route[0], "model": baseModel, "reasoningEffort": baseEffort,
		"p5gRetention": map[string]any{"enabled": true, "marker": "P5G_PUBLIC_PROFILE_SENTINEL"},
	}
	profilePatch, err := yaml.Marshal([]map[string]any{{"id": "agent-default-model", "name": "@deepseek-ai/dsh-agent-default-model", "config": baseConfig}})
	if err != nil {
		t.Fatal(err)
	}
	expectedConfig := make(map[string]any, len(baseConfig))
	for key, value := range baseConfig {
		expectedConfig[key] = value
	}
	if requestedModel != "" {
		expectedConfig["model"] = requestedModel
	}
	if requestedEffort != "" {
		expectedConfig["reasoningEffort"] = requestedEffort
	}
	expectedDigest, err := dshRealSelectionDigest(expectedConfig)
	if err != nil {
		t.Fatal(err)
	}
	for _, home := range []string{userHome, runtimeHome} {
		dir := filepath.Join(home, "dsh", "profiles", "headless")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cordis.patch.yml"), profilePatch, 0600); err != nil {
			t.Fatal(err)
		}
	}
	runtimeProfiles := filepath.Join(runtimeHome, "dsh", "profiles")
	profilesBefore, err := dshRealHomeSnapshot(runtimeProfiles)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(userHome)
	selectionTemp := filepath.Join(root, "selection-tmp")
	if err := os.MkdirAll(selectionTemp, 0700); err != nil {
		t.Fatal(err)
	}
	// Deliberately existing user profiles, not an empty directory that could hide
	// an overwrite. The real CLI uses runtimeHome, not these synthetic sentinels.
	profile := filepath.Join(userHome, "dsh", "profiles", "headless", "sentinel.txt")
	if err := os.MkdirAll(filepath.Dir(profile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("existing user profile must stay unchanged\n"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := dshRealHomeSnapshot(filepath.Join(userHome, "dsh"))
	if err != nil {
		t.Fatal(err)
	}
	launcher, capturePath := dshRealInstallHeadlessProbe(t, root, bin, runtimeHome)
	t.Setenv("HOME", userHome)
	t.Setenv("DSH_HOME", filepath.Join(userHome, "dsh"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(userHome, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(userHome, "data"))
	t.Setenv("TMPDIR", selectionTemp)
	t.Setenv(dshBinEnv, launcher)
	// Preserve the manager's actual locked root, even though the test HOME has
	// changed. AgentSpecFor still goes through the product managed resolver.
	dshManagerMu.Lock()
	oldManager := dshManagerInst
	dshManagerInst = manager
	dshManagerMu.Unlock()
	t.Cleanup(func() {
		dshManagerMu.Lock()
		dshManagerInst = oldManager
		dshManagerMu.Unlock()
	})

	prompt := "Your entire task is to return a successful test receipt. No tools, repository inspection, or changes are needed. Set completion_state=done, review_decision=accept, evidence_refs=[], changes=[], decision_requests=[], follow_ups=[].\n" + wire.ActionReportEnvelopeContract()
	if os.Getenv("KITE_DSH_TEST_BREAK") == "headless" {
		prompt = "Do not use tools. Reply exactly P5G_NO_REPORT."
	}
	link := &RelayLink{
		cfg: &Config{MachineID: "m_p5g_headless", Workspace: workspace, AgentBins: map[string]AgentSpec{"deepseek-harness": {Bin: launcher}}},
		log: zap.NewNop(), ctx: context.Background(), remote: newRemoteInitiator(),
	}
	// Parameter generation and paired cleanup have the same lifetime as the
	// production unattended invocation, including any later setup/process error.
	response := link.runRemoteAgent(wire.RemoteAgentRequest{
		KeySource: wire.AgentKeySourceLocal,
		ReqID:     "p5g_headless", Agent: "deepseek-harness", Workdir: workspace,
		Prompt: prompt, Model: requestedModel, Effort: requestedEffort,
		PermissionMode:    wire.PermissionMode(headlessPermissionReadOnly),
		MaxRuntimeSeconds: int64(dshRealTimeout / time.Second),
	})

	after, err := dshRealHomeSnapshot(filepath.Join(userHome, "dsh"))
	if err != nil {
		t.Fatal(err)
	}
	profilesAfter, err := dshRealHomeSnapshot(runtimeProfiles)
	if err != nil {
		t.Fatal(err)
	}
	// Native DSH rewrites its generated empty root on every boot. Its content,
	// size and permissions still must match; all user-owned profile files keep
	// exact metadata too. The separate user DSH_HOME snapshot is never relaxed.
	generatedRoot := filepath.Join("headless", "cordis.yml")
	if generated, ok := profilesAfter[generatedRoot]; ok {
		generated.Modified = profilesBefore[generatedRoot].Modified
		profilesAfter[generatedRoot] = generated
	}
	if !reflect.DeepEqual(profilesBefore, profilesAfter) {
		t.Error("native headless invocation changed existing runtime profile content or user configuration")
	}
	if !reflect.DeepEqual(before, after) {
		t.Error("production headless selection wrote user DSH_HOME/profiles")
	}
	body, err := os.ReadFile(capturePath)
	if err != nil {
		// 带上调用自己回报的结局：只看「没到 launcher」分不清是就绪、凭据还是选择那一步拦下的。
		t.Fatalf("production headless path did not reach observing launcher: %T; status=%s code=%s reason=%q",
			err, response.Status, response.ErrorCode, response.Error)
	}
	var observed dshRealHeadlessLaunch
	if json.Unmarshal(body, &observed) != nil {
		t.Fatal("invalid launcher observation")
	}
	if len(observed.Patches) == 0 {
		t.Error("production headless argv had no selection overlay")
	}
	for i, path := range observed.Patches {
		if i >= len(observed.ConfigDigests) || observed.ConfigDigests[i] != expectedDigest {
			t.Error("headless selection did not preserve provider and all unselected base config fields")
		}
		if i >= len(observed.Present) || !observed.Present[i] {
			t.Errorf("selection overlay %d was not present when CLI started", i)
		}
		relative, err := filepath.Rel(selectionTemp, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			t.Errorf("selection overlay %d escaped this invocation's private temporary directory", i)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("selection overlay %d was not deleted after runRemoteAgent returned", i)
		}
		if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
			t.Errorf("selection overlay directory %d was not deleted after runRemoteAgent returned", i)
		}
	}
	if response.Status != wire.RemoteStatusOK {
		t.Fatalf("production headless call failed: code=%s status=%s (raw output omitted)", response.ErrorCode, response.Status)
	}
	for _, option := range response.UnappliedOptions {
		if option == "model" || option == "effort" {
			t.Errorf("production headless did not apply %s", option)
		}
	}
	state, found := reportEnvelopeCompletionState(response.Result)
	if !found || state != "done" {
		t.Errorf("real headless output missing successful structured report: found=%t state=%q", found, state)
	}
	verified := false
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = filepath.WalkDir(filepath.Join(runtimeHome, "dsh"), func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && (strings.HasSuffix(path, ".jsonl") || strings.HasSuffix(path, ".jsonl.zstd")) {
			native := filepath.Base(filepath.Dir(path))
			verified = verified || dshRealRequestMatches(ctx, path, native, route[0], route[1], expectedEffort)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("native request evidence unavailable: %T", err)
	}
	if !verified {
		t.Fatal("headless native request did not use requested model/depth")
	}
	if effortOnly {
		t.Logf("effort-only: request model empty; native request retained existing profile model=%s", baseModel)
	}
	if modelOnly {
		t.Logf("model-only: request effort empty; native request retained provider=%s and profile effort=%s; remaining config digest matches", route[0], baseEffort)
	}
	t.Logf("case=%s native request confirmed provider=%s model=%s effort=%s; config fields preserved; %d overlays removed; user DSH_HOME/profiles unchanged", mode, route[0], route[1], expectedEffort, len(observed.Patches))
}

func TestRealCLIDSHHeadlessProbePreservesArgvAndIsolatesRuntime(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, false) {
		return
	}
	root := t.TempDir()
	runtimeHome := filepath.Join(root, "runtime")
	if err := os.MkdirAll(filepath.Join(runtimeHome, "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(root, "native-cli")
	// A benign native stand-in records only public directory settings and argv.
	settings := filepath.Join(root, "settings.txt")
	script := "#!/bin/sh\nprintf '%s\\n' \"$HOME\" \"$DSH_HOME\" \"$TMPDIR\" > " + dshRealShellQuote(settings) + "\n"
	forwarded := filepath.Join(root, "forwarded.args")
	script += "printf '%s\\000' \"$@\" > " + dshRealShellQuote(forwarded) + "\n"
	if err := os.WriteFile(fake, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	launcher, capture := dshRealInstallHeadlessProbe(t, root, fake, runtimeHome)
	overlay := filepath.Join(root, "selection.yaml")
	if err := os.WriteFile(overlay, []byte("- id: agent-default-model\n  config:\n    provider: public-fixture\n    model: public-model\n    reasoningEffort: high\n    extension:\n      retained: true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	forbidden := filepath.Join(root, "forbidden")
	args := []string{"--profile", "headless", "--patch", overlay, fmt.Sprintf("literal $(touch %s) ' quotes", dshRealShellQuote(forbidden))}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, launcher, args...)
	cmd.Env = envWithout(os.Environ(), "DEEPSEEK_API_KEY")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		t.Fatalf("observing launcher failed: %T", err)
	}
	b, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var observed dshRealHeadlessLaunch
	if json.Unmarshal(b, &observed) != nil || !reflect.DeepEqual(observed.Args, args) || len(observed.Present) != 1 || !observed.Present[0] {
		t.Fatal("observing launcher changed argv or failed to observe existing overlay")
	}
	expectedDigest, err := dshRealSelectionDigest(map[string]any{"provider": "public-fixture", "model": "public-model", "reasoningEffort": "high", "extension": map[string]any{"retained": true}})
	if err != nil || len(observed.ConfigDigests) != 1 || observed.ConfigDigests[0] != expectedDigest {
		t.Fatal("selection digest lost provider, depth, or extension config")
	}
	b, err = os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	want := runtimeHome + "\n" + filepath.Join(runtimeHome, "dsh") + "\n" + filepath.Join(runtimeHome, "tmp") + "\n"
	if string(b) != want {
		t.Fatal("native process used user directories instead of isolated runtime directories")
	}
	forward, err := os.ReadFile(forwarded)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(forward), "\x00"), "\x00"); !reflect.DeepEqual(got, args) {
		t.Fatal("native stand-in received changed arguments")
	}
	t.Setenv("KITE_DSH_TEST_BREAK", "headless-selection")
	fault := exec.CommandContext(ctx, launcher, args...)
	fault.Env = envWithout(os.Environ(), "DEEPSEEK_API_KEY")
	fault.Stdout = io.Discard
	fault.Stderr = io.Discard
	if err := fault.Run(); err != nil {
		t.Fatalf("fault forwarding failed: %T", err)
	}
	forward, err = os.ReadFile(forwarded)
	if err != nil {
		t.Fatal(err)
	}
	expected := []string{"--profile", "headless", args[len(args)-1]}
	if got := strings.Split(strings.TrimSuffix(string(forward), "\x00"), "\x00"); !reflect.DeepEqual(got, expected) {
		t.Fatal("selection fault did not omit exactly the actual --patch forwarding edge")
	}
	if _, err := os.Stat(overlay); err != nil {
		t.Fatal("observing launcher removed overlay; cleanup must belong to production")
	}
	sentinel := filepath.Join(root, "user-profiles")
	if err := os.MkdirAll(sentinel, 0700); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(sentinel, "profile.txt")
	if err := os.WriteFile(profile, []byte("existing user settings"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := dshRealHomeSnapshot(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte("unexpected configuration change"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := dshRealHomeSnapshot(sentinel)
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(before, after) {
		t.Fatal("user configuration guard missed changed profile contents")
	}
	for _, bad := range []string{forbidden} {
		if _, err := os.Stat(bad); !os.IsNotExist(err) {
			t.Fatal("launcher interpreted literal prompt as shell syntax")
		}
	}
}
