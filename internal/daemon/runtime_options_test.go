package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 回放原生 PTY 输入/输出，走 relay 所调用的切换入口，并核对上行快照。
func TestClaudeSwitchOptions(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	sup, ps, b := termReplayRig(t, "claude_delivery", "2.1.322/effort-switch")
	sup.prepareRuntimeOptions(ps.sessionID, sessionMeta{vendor: "claude-code", effort: "high"}, false, true)
	var options []wire.SessionRuntimeOptions
	sup.emit = func(f wire.Frame) {
		if f.Type == wire.TypeSessionRuntimeOptions {
			var event wire.SessionRuntimeOptions
			if err := f.Decode(&event); err != nil {
				t.Fatal(err)
			}
			options = append(options, event)
		}
	}
	for i, cmd := range []wire.SessionSwitchModel{
		{RequestID: "effort", Effort: "medium"},
		{RequestID: "both", Model: "sonnet", Effort: "low"},
	} {
		cmd.SessionID = ps.sessionID
		res := sup.SwitchModel(cmd)
		if res.Outcome != wire.SwitchOutcomeApplied || res.Effort != cmd.Effort || len(options) != i+1 || options[i].Options.Effort != cmd.Effort {
			t.Fatalf("switch result=%+v options=%+v writes=%+v screen=%s", res, options, b.writes, ps.screenRaw())
		}
		if i == 1 && (res.Model == "" || options[i].Options.Model != res.Model) {
			t.Fatalf("model not read back: %+v", res)
		}
	}
	if len(writesOf(&b.promptWriteRecorder, "/effort medium")) != 1 || len(writesOf(&b.promptWriteRecorder, "/model")) != 1 || len(writesOf(&b.promptWriteRecorder, "\r")) != 2 || len(writesOf(&b.promptWriteRecorder, "s")) != 1 {
		t.Fatalf("unexpected native commands: %+v", b.writes)
	}
	t.Run("switch confirmation", func(t *testing.T) {
		sup, ps, b := termReplayRig(t, "claude_delivery", "2.1.331/switch-confirm")
		sup.prepareRuntimeOptions(ps.sessionID, sessionMeta{vendor: "claude-code", model: "claude-sonnet-5-5", effort: "medium"}, false, true)
		configPath := filepath.Join(configDir, "settings.json")
		if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var got wire.SessionRuntimeOptions
		sup.emit = func(f wire.Frame) {
			if f.Type == wire.TypeSessionRuntimeOptions {
				if err := f.Decode(&got); err != nil {
					t.Fatal(err)
				}
			}
		}
		confirmEnters := 0
		b.afterWrite = func(data []byte) {
			if string(data) == "\r" {
				screen := string(ps.screenRaw())
				if strings.Contains(screen, "Select model") {
					t.Fatal("Enter pressed inside the model picker")
				}
				if strings.Contains(screen, "Switch model?") {
					confirmEnters++
				}
			}
		}
		cmd := wire.SessionSwitchModel{SessionID: ps.sessionID, RequestID: "confirm", Model: "opus", Effort: "high"}
		res := sup.SwitchModel(cmd)
		if res.Outcome != wire.SwitchOutcomeApplied || res.Model != "claude-opus-5-5" || res.Effort != cmd.Effort {
			t.Fatalf("switch result=%+v writes=%+v screen=%s", res, b.writes, ps.screenRaw())
		}
		config, err := os.ReadFile(configPath)
		screen := ps.screenRaw()
		box, known := tuiInputBox("claude-code", screen)
		if err != nil || string(config) != "{}\n" || res.PersistedReverted || !known || box != squeezeSpaces("MSI draft") || !strings.Contains(stripANSI(screen), "MSI draft") {
			t.Fatalf("config=%q err=%v draft=%q known=%v result=%+v", config, err, box, known, res)
		}
		if b.next != len(b.segments) || confirmEnters != 1 || len(writesOf(&b.promptWriteRecorder, "\r")) != 2 || got.Options.Source != wire.RuntimeSourceUserSwitch || got.Options.Model != res.Model || got.Options.Effort != res.Effort {
			t.Fatalf("confirmation Enters=%d writes=%+v snapshot=%+v", confirmEnters, b.writes, got)
		}
	})
	// 已确认键入但没有切换回显，必须保留不确定状态并给出具体原因。
	originalStep := switchStepMax
	switchStepMax = time.Millisecond
	t.Cleanup(func() { switchStepMax = originalStep })
	sup2, ps2, b2 := termReplayRig(t, "claude_delivery", "2.1.322/effort-switch")
	b2.segments[2].data = nil
	configPath := filepath.Join(configDir, "settings.json")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b2.afterWrite = func(data []byte) {
		if string(data) == "\r" {
			if err := os.WriteFile(configPath, []byte("{\"effortLevel\":\"medium\"}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	res := sup2.SwitchModel(wire.SessionSwitchModel{SessionID: ps2.sessionID, RequestID: "no-echo", Effort: "medium"})
	config, err := os.ReadFile(configPath)
	if err != nil || string(config) != "{}\n" || !res.PersistedReverted || res.Outcome != wire.SwitchOutcomeUnconfirmed || res.Reason != wire.SwitchReasonSwitchEchoMissing {
		t.Fatalf("missing confirmation: %+v", res)
	}
	if b.next != len(b.segments) {
		t.Fatalf("unconsumed recording: %d/%d", b.next, len(b.segments))
	}
}

func TestClaudeNativeOptionsReadback(t *testing.T) {
	path := "testdata/claude_delivery/2.1.322/effort-switch/native-options.jsonl"
	for _, historical := range []bool{false, true} {
		sup := NewProcSupervisor(context.Background(), &Config{}, nil, nil, zap.NewNop())
		sup.prepareRuntimeOptions("native-options", sessionMeta{vendor: "claude-code", effort: "high"}, false, true)
		var got []wire.SessionRuntimeOptions
		sup.emit = func(f wire.Frame) {
			if f.Type == wire.TypeSessionRuntimeOptions {
				var event wire.SessionRuntimeOptions
				if err := f.Decode(&event); err != nil {
					t.Fatal(err)
				}
				got = append(got, event)
			}
		}
		tail := &claudeTodoTailer{sup: sup, sessionID: "native-options", state: newClaudeTodoState(), nativeTail: nativeTail{path: path}}
		if historical {
			tail.spawnedAt = time.Now().UTC()
		}
		// 故意切开 JSON 与中文，验证真实增量入口的跨 chunk 缓冲。
		for {
			chunk, ok, _ := tail.nativeTail.readChunk(nativeLimits{chunk: 17, timeout: time.Second})
			if !ok {
				t.Fatal("recorded transcript read failed")
			}
			if len(chunk) == 0 {
				break
			}
			tail.feed(chunk)
		}
		if historical {
			if len(got) != 0 {
				t.Fatalf("old transcript changed current run: %+v", got)
			}
			continue
		}
		if len(got) != 4 || got[0].Options.Effort != "medium" || got[1].Options.Effort != "low" || got[1].Options.Model == "" || got[2].Options.Effort != "high" || got[3].Options.Effort != "medium" {
			t.Fatalf("native /effort and menu must update runtime options: %+v", got)
		}
		f, err := sup.sessionStartedFrame("native-options", sessionMeta{vendor: "claude-code"}, true)
		if err != nil {
			t.Fatal(err)
		}
		var started wire.SessionStarted
		if err := f.Decode(&started); err != nil {
			t.Fatal(err)
		}
		if started.RuntimeOptions == nil || started.RuntimeOptions.Effort != "medium" || started.RuntimeOptions.Source != "user_switch" {
			t.Fatalf("stale reconnect readback: %+v", started)
		}
	}
}

// 在终端的确认框里换了权限档：记录里读到什么就上报什么，每次变化恰好一帧；续接挂上的旧记录不算数。
// 记录文件被换掉之后照样读得回，换之前报过的轮次不再报一遍。
func TestClaudePermissionReadback(t *testing.T) {
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
	const sid, vendor = "s-permission", "claude-code"
	var mu sync.Mutex
	var got, turns []string
	sup := NewProcSupervisor(t.Context(), &Config{}, func(f wire.Frame) {
		var ev wire.SessionRuntimeOptions
		var turn wire.ConvTurn
		if f.Type == wire.TypeConvTurn && f.Decode(&turn) == nil {
			mu.Lock()
			defer mu.Unlock()
			turns = append(turns, turn.TurnKey+" "+turn.State)
			return
		}
		if f.Type != wire.TypeSessionRuntimeOptions || f.Decode(&ev) != nil || ev.Options.PermissionTracked == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		got = append(got, fmt.Sprintf("%s %v", ev.Options.PermissionLive, *ev.Options.PermissionTracked))
	}, nil, zap.NewNop())
	ps := &ptySession{sessionID: sid, sup: sup}
	ps.configureConv(vendor)
	meta := sessionMeta{vendor: vendor, permissionMode: "manual"}
	sup.sessions[sid], sup.sessMeta[sid] = ps, meta
	if err := sup.bindArbiterRun(sid, vendor, "run-permission", ""); err != nil {
		t.Fatal(err)
	}
	sup.prepareRuntimeOptions(sid, meta, false, true)
	path := filepath.Join(t.TempDir(), "native.jsonl")
	tail := &claudeTodoTailer{sup: sup, sess: ps, sessionID: sid, state: newClaudeTodoState(), usageTail: &usageTranscriptTail{nativeTail: nativeTail{path: path}}}
	write := func(flag int, rows ...string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|flag, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(strings.Join(rows, "\n") + "\n")
		_ = f.Close()
		if tail.path == "" {
			tail.attach(path)
		}
		tail.drainAndEmit()
		ps.flushConvLines(true)
	}
	seen := func() (modes, reported []string) {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got), slices.Clone(turns)
	}
	prompt := func(uuid, parent, mode string, at time.Time) string {
		return fmt.Sprintf(`{"parentUuid":%s,"isSidechain":false,"promptId":"p-%s","type":"user","message":{"role":"user","content":"继续"},"uuid":%q,"timestamp":%q,"permissionMode":%q,"origin":{"kind":"human"},"userType":"external"}`,
			parent, uuid, uuid, at.UTC().Format(time.RFC3339Nano), mode)
	}
	line := func(mode string) string {
		return fmt.Sprintf(`{"type":"permission-mode","permissionMode":%q,"sessionId":"native-permission"}`, mode)
	}
	ended := func(uuid, parent string, at time.Time) string {
		return fmt.Sprintf(`{"parentUuid":%q,"isSidechain":false,"type":"system","subtype":"turn_duration","durationMs":1000,"uuid":%q,"timestamp":%q,"isMeta":false}`,
			parent, uuid, at.UTC().Format(time.RFC3339Nano))
	}
	old := prompt("u0", "null", "bypassPermissions", time.Now().Add(-time.Hour))
	oldEnd := ended("d0", "u0", time.Now().Add(-59*time.Minute))
	asked := prompt("u1", `"d0"`, "default", time.Now().Add(time.Second))
	for _, row := range []string{
		old, oldEnd, line("bypassPermissions"),
		asked, line("default"),
		line("auto"), line("auto"),
		line("default"),
		line("someFutureMode"),
	} {
		write(os.O_APPEND, row)
	}
	want, wantTurns := []string{"manual true", "auto true", "manual true", " false"}, []string{"u1 running"}
	if modes, reported := seen(); !slices.Equal(modes, want) || !slices.Equal(reported, wantTurns) {
		t.Fatalf("权限读回 = %q，应为 %q；上报的轮次 = %q，应为 %q", modes, want, reported, wantTurns)
	}
	write(os.O_TRUNC, old, oldEnd, asked, line("auto"))
	if modes, reported := seen(); !slices.Equal(modes, want) || !slices.Equal(reported, wantTurns) {
		t.Fatalf("重读旧记录不该再上报：权限 = %q，轮次 = %q", modes, reported)
	}
	write(os.O_APPEND, line("plan"))
	if modes, _ := seen(); !slices.Equal(modes, append(want, "plan true")) {
		t.Fatalf("记录换过之后的权限读回 = %q", modes)
	}
	write(os.O_APPEND, ended("d1", "u1", time.Now().Add(2*time.Second)), prompt("u2", `"d1"`, "plan", time.Now().Add(3*time.Second)))
	if _, reported := seen(); !slices.Equal(reported, append(wantTurns, "d1 done", "u2 running")) {
		t.Fatalf("记录换过之后新的轮次应照常各报一次：%q", reported)
	}

	// 一轮结束钩子带的权限档走真实入口：钩子子命令写事件文件，daemon 再消费。
	t.Setenv(waitEventsSocketEnv, "")
	events := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(events, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	offset := 0
	fire := func(field string) {
		t.Helper()
		time.Sleep(2 * time.Millisecond) // 钩子时刻按毫秒比先后
		runTUIEvent([]string{"--event-file", events, "--token", "tk", "--vendor", vendor,
			`{"hook_event_name":"Stop","session_id":"native-permission","background_tasks":[]` + field + `}`})
	}
	consume := func() {
		time.Sleep(2 * time.Millisecond)
		offset = sup.consumeTUICompletionFile(sid, vendor, events, "tk", offset)
	}
	want = append(want, "plan true", "acceptEdits true")
	for _, field := range []string{`,"permission_mode":"acceptEdits"`, ``, `,"permission_mode":"someFutureMode"`} {
		fire(field)
		consume()
		if modes, _ := seen(); !slices.Equal(modes, want) {
			t.Fatalf("钩子载荷 %q 之后的权限读回 = %q，应为 %q", field, modes, want)
		}
	}
	fire(`,"permission_mode":"default"`) // 钩子先触发，记录里更新的值先读到
	time.Sleep(2 * time.Millisecond)
	write(os.O_APPEND, line("auto"))
	consume()
	if modes, _ := seen(); !slices.Equal(modes, append(want, "auto true")) {
		t.Fatalf("晚到的钩子值不该改回更新的记录值：%q", modes)
	}
}

// 显式带上模型时快照是 startup（具体值），不是 unknown。
func TestPrepareRuntimeOptionsExplicitIsStartup(t *testing.T) {
	sup := NewProcSupervisor(context.Background(), &Config{}, nil, nil, zap.NewNop())
	sup.prepareRuntimeOptions("s_xkc_explicit", sessionMeta{agent: "claude", vendor: "claude-code", model: "claude-sonnet-4-5", effort: "high"}, false, true)
	sup.runtimeOptionsMu.Lock()
	state := sup.runtimeOptions["s_xkc_explicit"]
	sup.runtimeOptionsMu.Unlock()
	if state == nil || state.options.Source != wire.RuntimeSourceStartup || state.options.Model != "claude-sonnet-4-5" {
		t.Fatalf("显式模型应落 startup 快照，得 %+v", state)
	}
}

func TestStartWithOffListModelRecordsSnapshot(t *testing.T) {
	sup := NewProcSupervisor(context.Background(), &Config{}, nil, nil, zap.NewNop())
	meta := sessionMeta{agent: "codex", vendor: "codex", model: "gpt-6-astra", effort: "medium"}
	sup.prepareRuntimeOptions("s-off-list", meta, false, true)
	f, err := sup.sessionStartedFrame("s-off-list", meta, true)
	if err != nil {
		t.Fatal(err)
	}
	var started wire.SessionStarted
	if err := f.Decode(&started); err != nil {
		t.Fatal(err)
	}
	o := started.RuntimeOptions
	if o == nil || o.Source != wire.RuntimeSourceStartup || o.Model != "gpt-6-astra" || o.Effort != "medium" || started.Model != o.Model || started.Effort != o.Effort {
		t.Fatalf("off-list startup observation discarded: %+v", started)
	}
	// Origin is relay-authored; no daemon-supplied origin is trusted.
}

func TestAgentDefaultsNeverEnterSnapshot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model = \"gpt-6-astra\"\nmodel_reasoning_effort = \"medium\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	model, effort := readAgentDefaults("codex")
	if model != "gpt-6-astra" || effort != "medium" {
		t.Fatalf("default fixture not read: %q %q", model, effort)
	}
	sup := NewProcSupervisor(context.Background(), &Config{}, nil, nil, zap.NewNop())
	meta := sessionMeta{agent: "codex", vendor: "codex"}
	sup.prepareRuntimeOptions("s-no-default", meta, false, true)
	frame, err := sup.sessionStartedFrame("s-no-default", meta, true)
	if err != nil {
		t.Fatal(err)
	}
	var started wire.SessionStarted
	if err := frame.Decode(&started); err != nil {
		t.Fatal(err)
	}
	if started.RuntimeOptions == nil || started.RuntimeOptions.Source != wire.RuntimeSourceUnknown || started.RuntimeOptions.Model != "" || started.RuntimeOptions.Effort != "" || started.Model != "" || started.Effort != "" {
		t.Fatalf("machine config masqueraded as observation: %+v", started)
	}
}

func TestStartupEffortEnvironmentOverrideCarriesReason(t *testing.T) {
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "low")
	sup := NewProcSupervisor(context.Background(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	meta := sessionMeta{agent: "claude", vendor: "claude-code", effort: "high"}
	sup.prepareRuntimeOptions("s-env", meta, false, true)
	frame, err := sup.sessionStartedFrame("s-env", meta, true)
	if err != nil {
		t.Fatal(err)
	}
	var started wire.SessionStarted
	if err := frame.Decode(&started); err != nil {
		t.Fatal(err)
	}
	options := started.RuntimeOptions
	if options == nil || options.Effort != "low" || options.EffortReason != "env_override" {
		t.Fatalf("environment override hidden: %+v", options)
	}
}

// DK2 T5: exercise daemon preparation and its actual first registration frame.
// A known effort must not make an absent or unresolved model look known.
func TestDaemonSnapshotPerFieldUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, model, reason string
	}{
		{"effort_only", "", wire.RuntimeUnknownEvidencePending},
		{"unresolved_alias", "opus", wire.RuntimeUnknownAliasPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup := NewProcSupervisor(context.Background(), &Config{}, nil, nil, zap.NewNop())
			meta := sessionMeta{agent: "codex", vendor: "codex", model: tc.model, effort: "high"}
			sup.prepareRuntimeOptions("s-per-field", meta, false, true)
			frame, err := sup.sessionStartedFrame("s-per-field", meta, true)
			if err != nil {
				t.Fatal(err)
			}
			var started wire.SessionStarted
			if err := frame.Decode(&started); err != nil {
				t.Fatal(err)
			}
			o := started.RuntimeOptions
			if o == nil || o.Model != "" || o.ModelState != "unknown" || o.ModelReason != tc.reason || o.Effort != "high" || o.EffortState != "known" {
				t.Fatalf("first daemon frame conflated model and effort: %+v", o)
			}
			// Later observed concrete model resolves this field without losing effort.
			sup.observeInitialOptions("s-per-field", "gpt-6-astra", "", time.Now().UTC().Add(time.Second))
			frame, err = sup.sessionStartedFrame("s-per-field", meta, true)
			if err != nil {
				t.Fatal(err)
			}
			started = wire.SessionStarted{}
			if err := frame.Decode(&started); err != nil {
				t.Fatal(err)
			}
			o = started.RuntimeOptions
			if o == nil || o.Model != "gpt-6-astra" || o.ModelState != "known" || o.ModelReason != "" || o.Effort != "high" || o.EffortState != "known" {
				t.Fatalf("observed model did not resolve independently: %+v", o)
			}
		})
	}
}
