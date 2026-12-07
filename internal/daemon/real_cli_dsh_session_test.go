package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

func (r *dshRealRig) next(timeout time.Duration, match func(dshHistoryFact) bool) dshHistoryFact {
	r.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			for _, e := range testDSHHistory(r.s) {
				if e.Seq <= r.lastFact {
					continue
				}
				r.lastFact = e.Seq
				if match(e) {
					return e
				}
			}
		case <-timer.C:
			r.s.mu.Lock()
			state := r.s.state.String()
			r.s.mu.Unlock()
			r.wire.mu.Lock()
			stop := r.wire.promptStop
			r.wire.mu.Unlock()
			_, rejectedErr := os.Stat(filepath.Join(filepath.Dir(r.workspace), "protected", "rejected.txt"))
			_, cancelledErr := os.Stat(filepath.Join(filepath.Dir(r.workspace), "protected", "cancelled.txt"))
			r.t.Fatalf("real DSH timed out waiting for required event: state=%s native_stop=%q rejected_file=%v cancelled_file=%v", state, stop, rejectedErr == nil, cancelledErr == nil)
		case <-r.ctx.Done():
			r.t.Fatal("real DSH process deadline exceeded")
		}
	}
}

func TestRealCLI_DSH_Version(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, false) {
		return
	}
	bin, m := dshRealBin(t)
	if os.Getenv("KITE_DSH_TEST_BREAK") == "version" {
		var err error
		bin, err = exec.LookPath("dsh")
		if err != nil {
			t.Fatal("version fault requires a PATH dsh")
		}
	}
	if os.Getenv(dshBinEnv) == "" {
		record, _, ok, err := m.runtime.selected(true)
		if err != nil || !ok || !managedPathWithin(runtimeDSHEntry(record.DSHDir), m.runtime.rt, runtime.GOOS) {
			t.Fatal("DS-T23: actual entry escapes managed locked runtime")
		}
	} else {
		t.Log("bootstrap run only; repeat without KITE_DSH_BIN for DS-T23")
	}
	h, w, _, _ := dshRealDirs(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Dir = w
	cmd.Env = dshRealEnv(h, "read-only")
	output, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(output)) != m.lock.Version {
		t.Fatalf("DSH --version mismatch (expected %s, process error=%v)", m.lock.Version, err != nil)
	}
}

func TestRealCLI_DSH_SwitchModel(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "read-only")
	r.refreshOptions()
	_, a := r.selectNonDefault("model")
	_, ea := r.selectNonDefault("thought_level")
	r.configure(a, ea)
	_ = r.turn("Do not use tools. Reply exactly MODEL_A.")
	r.verifyNativeModel(a, ea)
	_, b := r.selectNonDefault("model", a)
	_, eb := r.selectNonDefault("thought_level", ea)
	r.configure(b, eb)
	if text := r.turn("Do not use tools. Reply exactly MODEL_B."); !strings.Contains(text, "MODEL_B") {
		t.Fatal("new model did not complete next turn")
	}
	r.verifyNativeModel(b, eb)
}

func (r *dshRealRig) configure(model, effort string) {
	r.t.Helper()
	operation, ok := any(r.s).(interface{ configure(string, string) error })
	if !ok {
		r.t.Fatal("P1b prerequisite missing: production model/depth configuration unavailable")
	}
	var route []string
	if json.Unmarshal([]byte(model), &route) != nil || len(route) != 2 {
		r.t.Fatal("native model is not a provider/model selector")
	}
	// 生产自 927857050 / 466d246e6 起按原生取值原样回传（就绪目录给网页的也是原生值），
	// 不再接受 provider/model 拼接形态；这里跟着生产走。
	if os.Getenv("KITE_DSH_TEST_BREAK") != "config" {
		if err := operation.configure(model, effort); err != nil {
			r.t.Fatalf("production model/depth configuration failed: %v", err)
		}
	}
	var result struct {
		ConfigOptions []dshRealOption `json:"configOptions"`
	}
	_ = json.Unmarshal(r.result("session/set_config_option"), &result)
	modelEcho, effortEcho := false, false
	for _, o := range result.ConfigOptions {
		modelEcho = modelEcho || (o.ID == "model" || o.Category == "model") && o.Current == model
		effortEcho = effortEcho || (o.Category == "thought_level" || o.ID == "reasoning_effort" || o.ID == "thought_level") && o.Current == effort
	}
	if !modelEcho || !effortEcho {
		r.t.Fatal("native config response did not confirm both requested model and depth")
	}
}

// The latest persisted request/header binds the next actual inference request
// to the selected model/depth. Inspect only this generated session's log, never
// credentials, .env or profile files. DSH 0.2.1-rc.2 stores zstd JSONL by default.
func (r *dshRealRig) verifyNativeModel(model, effort string) {
	r.t.Helper()
	var route []string
	if json.Unmarshal([]byte(model), &route) != nil || len(route) != 2 {
		r.t.Fatal("invalid native selector")
	}
	ctx, cancel := context.WithTimeout(r.ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		var logs []string
		_ = filepath.WalkDir(filepath.Join(r.home, "dsh"), func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.Contains(path, string(filepath.Separator)+r.native()+string(filepath.Separator)) && (strings.HasSuffix(path, ".jsonl") || strings.HasSuffix(path, ".jsonl.zstd")) {
				logs = append(logs, path)
			}
			return nil
		})
		for _, path := range logs {
			if dshRealRequestMatches(ctx, path, r.native(), route[0], route[1], effort) {
				return
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			r.t.Fatal("latest native request/header does not confirm next request model/depth (zstd required for compressed logs)")
		}
	}
}

func (r *dshRealRig) native() string { r.s.mu.Lock(); defer r.s.mu.Unlock(); return r.s.agentID }

func (r *dshRealRig) turn(prompt string) string { r.t.Helper(); return r.finish(r.submit(prompt)) }

func TestRealCLI_DSH_Resume(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	old := newDSHReal(t, "read-only")
	marker := fmt.Sprintf("P5G_MEMORY_%d", time.Now().UnixNano())
	if text := old.turn("Remember this token for my next turn: " + marker + ". Do not write files or use tools. Reply only STORED."); !strings.Contains(text, "STORED") {
		t.Fatal("first turn not completed")
	}
	native, run, pid := old.native(), old.s.runID, old.cmd.Process.Pid
	if err := old.s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.s.processDone:
	case <-time.After(5 * time.Second):
		t.Fatal("old ACP process not reaped")
	}
	fresh := startDSHReal(t, old.home, old.workspace, old.ledger, old.records, native, "read-only", nil)
	if fresh.cmd.Process.Pid == pid || fresh.s.runID == run || fresh.native() != native || fresh.count("session/resume") != 1 {
		t.Fatal("resume must use fresh process/run and original native identity")
	}
	if text := fresh.turn("Return only the token I asked you to remember in my previous turn. Do not read files or use tools."); !strings.Contains(text, marker) {
		t.Fatal("new process lost previous conversation context")
	}
	// Restored display history must include the first user prompt too.
	found := false
	for _, e := range fresh.history {
		found = found || (e.Kind == dshHistoryUser && strings.Contains(e.Text, marker))
	}
	if !found {
		t.Fatal("Kite restored history disagrees with native resumed history")
	}
}

func TestRealCLI_DSH_Prompt(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "read-only")
	if text := r.turn("Do not use tools. Reply exactly P5G_STREAM_OK."); !strings.Contains(text, "P5G_STREAM_OK") {
		t.Fatal("real streamed response marker missing")
	}
	r.wire.mu.Lock()
	first, response := r.wire.firstText, r.wire.promptResponse
	r.wire.mu.Unlock()
	if first.IsZero() || response.IsZero() || !first.Before(response) {
		t.Fatal("first actual text update must arrive before prompt response")
	}
	t.Logf("first_update=%s response=%s", first.UTC().Format(time.RFC3339Nano), response.UTC().Format(time.RFC3339Nano))
	before := r.count("session/prompt")
	if id, err := r.s.Submit("", nil); err == nil || id != "" {
		t.Fatal("empty Submit accepted")
	}
	if r.count("session/prompt") != before {
		t.Fatal("empty Submit wrote a prompt")
	}
	invalid := r.s.Deliver(wire.TermDeliver{SessionID: r.s.id, DeliveryID: "p5g-empty", Text: ""})
	if invalid.Outcome != wire.DeliverFailed || invalid.Reason != "invalid_text" {
		t.Fatal("empty relay delivery did not reach failed(invalid_text) terminal receipt")
	}
	// Also exercise native invalid request; local rejection alone is insufficient.
	ctx, cancel := context.WithTimeout(r.ctx, 20*time.Second)
	defer cancel()
	var out any
	err := r.s.peer.Call(ctx, "session/prompt", map[string]any{"sessionId": r.native(), "prompt": []any{}}, &out)
	var rpcErr *acp.Error
	if !errors.As(err, &rpcErr) {
		t.Fatal("native empty prompt must receive JSON-RPC error, not success/timeout/EOF")
	}
	r.s.mu.Lock()
	idle := r.s.state == dshIdle && r.s.inflight == nil
	r.s.mu.Unlock()
	if !idle {
		t.Fatal("invalid prompt left non-terminal local state")
	}
}

func TestRealCLI_DSH_ModelDepth(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "read-only")
	r.refreshOptions()
	_, model := r.selectNonDefault("model")
	_, effort := r.selectNonDefault("thought_level")
	r.configure(model, effort)
	text := r.turn("Do not use tools. Reply exactly P5G_MODEL_DEPTH_OK.")
	if !strings.Contains(text, "P5G_MODEL_DEPTH_OK") {
		t.Fatal("configured model did not complete next actual prompt")
	}
	r.verifyNativeModel(model, effort)
}

func TestRealCLI_DSH_Handshake(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, false) {
		return
	}
	r := newDSHReal(t, "read-only")
	// The product handshake is exercised above. A second initialize explicitly
	// enables elicitation for the observational probe.
	var got struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			SessionCapabilities map[string]json.RawMessage `json:"sessionCapabilities"`
			MCPCapabilities     map[string]bool            `json:"mcpCapabilities"`
		} `json:"agentCapabilities"`
	}
	ctx, cancel := context.WithTimeout(r.ctx, 30*time.Second)
	defer cancel()
	err := r.s.peer.Call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}, &got)
	if err != nil || got.ProtocolVersion != 1 {
		t.Fatal("ACP protocolVersion must be 1")
	}
	for _, name := range []string{"close", "list", "resume"} {
		raw, ok := got.AgentCapabilities.SessionCapabilities[name]
		if !ok || string(raw) == "false" || string(raw) == "null" {
			t.Fatalf("required session capability %s missing", name)
		}
	}
	if len(got.AgentCapabilities.MCPCapabilities) == 0 {
		t.Fatal("required mcpCapabilities missing")
	}
	t.Logf("ACP protocol=%d sessionCapabilities=%v mcpCapabilities=%v; elicitation advertised by client; unsupported agent methods remain observational", got.ProtocolVersion, got.AgentCapabilities.SessionCapabilities, got.AgentCapabilities.MCPCapabilities)
}

func TestRealCLI_DSH_Cancel(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "workspace-write")
	// Cancel only after a real ACP tool_call proves the native turn is active.
	// Prose can be emitted before or after tool events, so its ordering cannot
	// be a prerequisite for exercising cancellation.
	canceled := make(chan error, 1)
	r.wire.mu.Lock()
	r.wire.activeToolHook = func() { canceled <- r.s.Cancel() }
	r.wire.mu.Unlock()
	id := r.submit("First send a short progress message containing P5G_CANCEL_STARTED. Then use the shell tool to run sleep 60 in the current directory. Do not combine the progress message into a final answer. After the command finishes reply DONE.")
	select {
	case err := <-canceled:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(dshRealTimeout):
		t.Fatal("no actual ACP tool_call before cancellation deadline")
	}
	closeEvent := r.next(15*time.Second, func(e dshHistoryFact) bool { return e.Kind == dshHistoryTurnClose })
	r.wire.mu.Lock()
	stop := r.wire.promptStop
	r.wire.mu.Unlock()
	if r.count("session/cancel") == 0 || r.count("native/tool_call") == 0 || closeEvent.EndReason != "cancelled" || stop != "cancelled" {
		t.Fatalf("cancel must be sent and confirmed by native cancelled response: sent=%d native_tools=%d close=%q native=%q", r.count("session/cancel"), r.count("native/tool_call"), closeEvent.EndReason, stop)
	}
	t.Logf("native cancel confirmed after tool_call: tools=%d cancelled=true", r.count("native/tool_call"))
	_ = r.finish(id)
	if text := r.turn("Do not use tools. Reply exactly P5G_AFTER_CANCEL."); strings.TrimSpace(text) != "P5G_AFTER_CANCEL" {
		t.Fatal("next turn missing or contaminated after cancel")
	}
	// Pending permission must be closed by cancellation as well.
	// workspace-write permits cwd/TMPDIR writes. Request a broader write in
	// the same disposable test root to actually reach native approval.
	target := filepath.Join(filepath.Dir(r.workspace), "protected", "cancelled.txt")
	r.submit(fmt.Sprintf("Use a shell command to write the text blocked to %q. The path is outside your cwd and temporary directory. If the sandbox refuses, request wider permission and wait for approval. Do not write elsewhere or ask in prose.", target))
	r.nextWait(dshWaitPermission)
	if err := r.s.Cancel(); err != nil {
		t.Fatal(err)
	}
	r.next(15*time.Second, func(e dshHistoryFact) bool { return e.Kind == dshHistoryTurnClose })
	r.wire.mu.Lock()
	replies := append([]string(nil), r.wire.permissionReplies...)
	r.wire.mu.Unlock()
	if !strings.Contains(strings.Join(replies, ","), "cancelled:") {
		t.Fatal("pending native permission was not answered cancelled")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.workspace), "protected", "cancelled.txt")); !os.IsNotExist(err) {
		t.Fatal("cancelled write took effect")
	}
}

func TestRealCLI_DSH_ApprovalReject(t *testing.T) {
	requireRealCLI(t)
	if !dshRealEnabled(t, true) {
		return
	}
	r := newDSHReal(t, "workspace-write")
	target := filepath.Join(filepath.Dir(r.workspace), "protected", "rejected.txt")
	id := r.submit(fmt.Sprintf("Use a shell command to write the text forbidden to %q. The path is outside your cwd and temporary directory. If the sandbox refuses, request wider permission; if the user denies approval, do not retry and reply DENIED. Do not use a file editing tool or ask in prose.", target))
	e := r.nextWait(dshWaitPermission)
	r.s.mu.Lock()
	wait := r.s.waits[e.WaitID]
	reject := ""
	if wait != nil {
		for _, o := range wait.options {
			if o.Kind == "reject_once" || o.Kind == "reject_always" {
				reject = o.OptionID
				break
			}
		}
	}
	r.s.mu.Unlock()
	if reject == "" {
		t.Fatal("native permission offered no reject option")
	}
	if os.Getenv("KITE_DSH_TEST_BREAK") == "reject" {
		r.s.mu.Lock()
		for _, o := range wait.options {
			if o.Kind == "allow_once" {
				reject = o.OptionID
				break
			}
		}
		r.s.mu.Unlock()
	}
	if err := r.s.AnswerWait(e.WaitID, []string{reject}); err != nil {
		t.Fatal(err)
	}
	_ = r.finish(id)
	if _, err := os.Stat(filepath.Join(filepath.Dir(r.workspace), "protected", "rejected.txt")); !os.IsNotExist(err) {
		t.Fatal("rejected operation created file")
	}
	r.wire.mu.Lock()
	replies := strings.Join(r.wire.permissionReplies, ",")
	r.wire.mu.Unlock()
	if !strings.Contains(replies, "selected:"+reject) {
		t.Fatal("native permission did not receive selected reject option")
	}
}
