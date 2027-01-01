//go:build !windows

package daemon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// K13：云鸢对话在用户确认后用上密钥保管应用里的密钥（全部智能体）。
// 这一组用例走各出口的真实入口，覆盖 G1–G4 与 E1–E9 的核心侧断言。

func TestACPToolOutputAndEditsAreMaskedEverywhere(t *testing.T) {
	const id = "s-acp-masked-tools"
	secrets := []string{"fixture-private-old-text-value-7182", "fixture-private-new-text-value-7293", "fixture-private-path-value-7304", "fixture-private-command-output-7415"}
	g := installSecretTestGuard(t, id, secrets[0])
	for i, value := range secrets[1:] {
		_, err := g.Add(id, "acp-tool-"+string(rune('1'+i)), []byte(value))
		parityMust(t, err)
	}
	noSecrets := func(label string, data []byte) {
		t.Helper()
		for i, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Fatalf("%s leaked fixture marker %d", label, i)
			}
		}
	}
	sink := &frameSink{}
	uploaded := make(chan []byte, 1)
	opts := dshOptions{SessionID: id, Vendor: "antigravity", Agent: "agy", Workspace: t.TempDir(), LedgerDir: t.TempDir(), RecordsDir: t.TempDir(),
		Emit: sink.emit, MachineID: "m1", RecordUpload: func(_ string, data []byte) error { uploaded <- data; return nil }}
	s := newACPSession(opts)
	s.mu.Lock()
	err := s.openTurnLocked(&deliveryItem{id: "fixture-tool-prompt", repl: true})
	s.mu.Unlock()
	parityMust(t, err)
	p := &ProcSupervisor{sessions: map[string]adapter.Session{id: s}}
	tool := func(name, kind, status string, content ...map[string]any) {
		t.Helper()
		update := map[string]any{"sessionUpdate": "tool_call", "toolCallId": name, "kind": kind, "title": name, "status": status}
		if len(content) == 0 {
			update["sessionUpdate"] = "tool_call_update"
		} else {
			update["content"] = content
		}
		params, err := json.Marshal(map[string]any{"update": update})
		parityMust(t, err)
		s.handleNotification("session/update", params)
	}
	items := func(s *acpSession) map[string]wire.ConvItem {
		out := make(map[string]wire.ConvItem)
		snapshot := s.snapshotDSH(wire.ConvSnapshotRequest{})
		data, err := json.Marshal(snapshot)
		parityMust(t, err)
		noSecrets("snapshot", data)
		for _, item := range snapshot.Items {
			if item.Kind == wire.ConvKindAction {
				out[item.Tool] = item
			}
		}
		return out
	}
	diff := map[string]any{"type": "diff", "path": filepath.Join(opts.Workspace, secrets[2], "notes.md"),
		"oldText": "one\ntwo\nold " + secrets[0] + "\nfour\nfive\n", "newText": "one\ntwo\nnew " + secrets[1] + "\nfour\nfive\nextra\n"}
	output := map[string]any{"type": "content", "content": map[string]string{"type": "text", "text": "output " + secrets[3]}}
	tool("edit", "edit", "pending", diff)
	tool("exec", "execute", "pending", output)
	for name, item := range items(s) {
		if item.Result != nil || len(item.Changes) != 0 {
			t.Fatalf("%s published its outcome before completion", name)
		}
	}
	noSecrets("pending diff", []byte(s.toolOutcomes["edit"].patches[0]))
	noSecrets("pending preview", []byte(s.toolOutcomes["exec"].preview))
	tool("edit", "edit", "completed")
	tool("exec", "execute", "completed", output)
	tool("failed", "edit", "failed", diff, output)
	tool("bulk", "edit", "completed", slices.Repeat([]map[string]any{diff}, 17)...)
	tool("secret-only", "edit", "completed", map[string]any{"type": "diff", "path": diff["path"], "oldText": secrets[0], "newText": secrets[1]})
	s.patchBytes = 8<<20 - 1
	tool("budget", "edit", "completed", diff)
	got := items(s)
	for name, diffable := range map[string]bool{"edit": true, "budget": false} {
		changes := got[name].Changes
		if len(changes) != 1 || changes[0].Diffable != diffable || changes[0].Added == nil || *changes[0].Added != 2 ||
			changes[0].Removed == nil || *changes[0].Removed != 1 {
			t.Fatalf("%s changes = %+v", name, changes)
		}
	}
	if len(got["bulk"].Changes) != 16 {
		t.Fatal("more than 16 edits in one tool outcome")
	}
	if changes := got["secret-only"].Changes; len(changes) != 1 || changes[0].Op != wire.ConvChangeModify || changes[0].Diffable ||
		changes[0].Added != nil || changes[0].Removed != nil {
		t.Fatalf("secret-only change: %+v", changes)
	}
	if failed := got["failed"]; len(failed.Changes) != 0 || failed.Result == nil || !failed.Result.IsError {
		t.Fatalf("failed tool outcome = %+v", failed)
	}
	if result := got["exec"].Result; result == nil || !strings.Contains(result.Preview, "••••••") {
		t.Fatal("missing masked command preview")
	}
	edit := func(actionID, req string) string {
		t.Helper()
		p.EditConv(wire.ConvEditRequest{SessionID: id, ActionID: actionID, RequestID: req})
		frames := parityFrames(sink, id, wire.TypeConvEdit)
		var reply wire.ConvEdit
		if len(frames) == 0 || frames[len(frames)-1].Decode(&reply) != nil || reply.RequestID != req ||
			!reply.OK || !strings.Contains(reply.Patch, "••••••") {
			t.Fatal("missing masked edit reply")
		}
		return reply.Patch
	}
	before := edit(got["edit"].ID, "live")
	parityMust(t, s.Close())
	for _, path := range []string{s.rec.path, filepath.Join(opts.LedgerDir, dshStateFile+".json")} {
		data, err := os.ReadFile(path)
		parityMust(t, err)
		noSecrets(filepath.Base(path), data)
	}
	select {
	case payload := <-uploaded:
		z, err := gzip.NewReader(bytes.NewReader(payload))
		parityMust(t, err)
		data, err := io.ReadAll(z)
		parityMust(t, err)
		parityMust(t, z.Close())
		noSecrets("record upload", data)
	case <-time.After(5 * time.Second):
		t.Fatal("missing closed conversation upload")
	}
	restored := newACPSession(opts)
	restored.mu.Lock()
	restored.restoreHistoryLocked()
	restored.mu.Unlock()
	p.sessions[id] = restored
	again := items(restored)
	for name, item := range got {
		if restored := again[name]; restored.ID != item.ID || !reflect.DeepEqual(restored.Changes, item.Changes) || !reflect.DeepEqual(restored.Result, item.Result) {
			t.Fatalf("%s outcome changed during replay", name)
		}
	}
	if after := edit(got["edit"].ID, "replay"); after != before {
		t.Fatal("replayed patch differs")
	}
	maskedTarget := func(f wire.Frame) string {
		switch f.Type {
		case wire.TypeConvSnapshot:
			var v wire.ConvSnapshot
			parityMust(t, f.Decode(&v))
			return v.RequestID
		case wire.TypeConvEvent:
			var v wire.ConvDelta
			parityMust(t, f.Decode(&v))
			if v.Item != nil {
				return v.Item.Text
			}
		case wire.TypeConvEdit:
			var v wire.ConvEdit
			parityMust(t, f.Decode(&v))
			if v.Path != "" {
				return v.Path
			}
			return v.ActionID
		case wire.TypeConvShape:
			var v wire.ConvShape
			parityMust(t, f.Decode(&v))
			return v.Field
		case wire.TypeConvSubtaskProcess:
			var v wire.ConvSubtaskProcess
			parityMust(t, f.Decode(&v))
			return v.ActionID
		}
		return ""
	}
	link := &RelayLink{log: zap.NewNop(), send: make(chan linkItem, 8)}
	live := NewProcSupervisor(t.Context(), &Config{}, link.emit, nil, zap.NewNop())
	live.emitScanned = func(sf scannedFrame) emitTiming {
		if bytes.Contains(sf.frame.Payload, []byte(secrets[0])) {
			t.Fatal("fixture marker still present after the snapshot exit")
		}
		if !strings.Contains(maskedTarget(sf.frame), "••••••") {
			t.Fatal("fixture marker missing the mask after the snapshot exit")
		}
		return link.emitScanned(sf)
	}
	restored.rawEmit, restored.rawEmitTimed = live.emit, live.snapshotExit()
	drain := func() (text string, types []wire.Type) {
		for len(link.send) > 0 {
			item := <-link.send
			types = append(types, item.Type)
			var d wire.TurnDelta
			if item.Type == wire.TypeTurnDelta && item.Decode(&d) == nil {
				text += d.Text
			}
		}
		return text, types
	}
	answer := "answer " + secrets[0][:12]
	delta, err := wire.NewFrame(wire.TypeTurnDelta, wire.TurnDelta{SessionID: id, Text: answer})
	parityMust(t, err)
	live.emit(delta)
	head, _ := drain()
	if head == answer {
		t.Fatal("the possible value tail was not held")
	}
	(&ptySession{sup: live, sessionID: id}).emitConvSnapshot(wire.ConvSnapshotRequest{RequestID: secrets[0], Tail: true})
	if _, types := drain(); !slices.Equal(types, []wire.Type{"turn.delta", "conv.snapshot"}) {
		t.Fatalf("held text must leave before the snapshot: %v", types)
	}
	pty := &ptySession{sup: live, sessionID: "s-pty-mask"}
	calls := make(chan string, 16)
	secretEgressScanMu.Lock()
	secretEgressScanHook = func(exit string) { calls <- exit }
	secretEgressScanMu.Unlock()
	t.Cleanup(func() {
		secretEgressScanMu.Lock()
		secretEgressScanHook = nil
		secretEgressScanMu.Unlock()
	})
	for _, emit := range []func(wire.ConvSnapshotRequest){restored.emitConvSnapshot, pty.emitConvSnapshot} {
		emit(wire.ConvSnapshotRequest{RequestID: secrets[0], Tail: true, Index: true})
		if len(link.send) != 1 || len(calls) != 1 || <-calls != "rendered_screen" {
			t.Fatal("snapshot must enqueue once with one rendered_screen scan")
		}
		item := <-link.send
		if item.Type != "conv.snapshot" || !bytes.Contains(item.Payload, []byte("••••••")) {
			t.Fatalf("snapshot exit: %s", item.Type)
		}
		noSecrets("snapshot queue", item.Payload)
	}
	ordinary, err := wire.NewFrame("file.tree.response", wire.FileTreeResponse{Root: secrets[0]})
	parityMust(t, err)
	link.emit(ordinary)
	noSecrets("ordinary queue", (<-link.send).Payload)
	if len(calls) != 1 || <-calls != "enqueueOrdinaryJSON" {
		t.Fatal("ordinary frame lost its original exit tag")
	}

	live.mu.Lock()
	live.sessMeta["s-pty-mask"] = sessionMeta{}
	live.sessMeta[id] = sessionMeta{}
	live.sessions["s-fallback-edit"] = &fakeSession{id: "s-fallback-edit"}
	live.mu.Unlock()
	restored.noteConvShape = live.noteConvShape
	pty.convWatched.Store(true)
	secret := secrets[0]
	for _, tc := range []struct {
		name         string
		shapeSession string
		run          func()
	}{
		{"pty onConvDelta", "", func() {
			pty.onConvDelta(wire.ConvDelta{SessionID: "s-pty-mask", Op: "upsert", Item: &wire.ConvItem{ID: "p1", Kind: wire.ConvKindText, Text: secret}})
		}},
		{"acp onConvDelta", "", func() {
			restored.onConvDelta(wire.ConvDelta{SessionID: id, Op: "upsert", Item: &wire.ConvItem{ID: "a1", Kind: wire.ConvKindText, Text: secret}})
		}},
		{"acp emitConvFrame", "", func() {
			restored.emitConvFrame(wire.TypeConvEdit, wire.ConvEdit{SessionID: id, RequestID: "edit", ActionID: "act", OK: true, Path: secret})
		}},
		{"pty onConvShape", "s-pty-mask", func() {
			pty.onConvShape(wire.ConvShape{SessionID: "s-pty-mask", Vendor: "claude-code", RecordType: "event", Field: secret})
		}},
		{"acp reportShape", id, func() {
			restored.reportShape(wire.ConvShape{SessionID: id, Vendor: "antigravity", RecordType: "event", Field: secret})
		}},
		{"supervisor EditConv fallback", "", func() {
			live.EditConv(wire.ConvEditRequest{SessionID: "s-fallback-edit", RequestID: "edit-fallback", ActionID: secret})
		}},
		{"supervisor SubtaskConv ended", "", func() {
			live.SubtaskConv(wire.ConvSubtaskRequest{SessionID: "s-ended", RequestID: "sub-ended", ActionID: secret})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run()
			if len(link.send) != 1 {
				t.Fatalf("queued %d frames, want 1", len(link.send))
			}
			select {
			case exit := <-calls:
				if exit != "rendered_screen" {
					t.Fatalf("scan exit = %q, want rendered_screen", exit)
				}
			default:
				t.Fatal("conversation frame was not scanned")
			}
			select {
			case extra := <-calls:
				t.Fatalf("conversation frame scanned more than once: %q", extra)
			default:
			}
			item := <-link.send
			for i, value := range secrets {
				if bytes.Contains(item.Payload, []byte(value)) {
					t.Fatalf("%s queued payload leaked marker %d", tc.name, i)
				}
			}
			if got := maskedTarget(item.Frame); got != "••••••" {
				t.Fatalf("%s masked target = %q, want literal mask", tc.name, got)
			}
			if tc.shapeSession != "" {
				live.mu.Lock()
				saved, err := json.Marshal(live.sessMeta[tc.shapeSession].convShapes)
				count := len(live.sessMeta[tc.shapeSession].convShapes)
				live.mu.Unlock()
				if err != nil || count == 0 {
					t.Fatalf("%s reconnect copy missing", tc.name)
				}
				for i, value := range secrets {
					if bytes.Contains(saved, []byte(value)) {
						t.Fatalf("%s reconnect copy leaked marker %d", tc.name, i)
					}
				}
			}
		})
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, frame := range sink.frames {
		noSecrets(string(frame.Type), frame.Payload)
	}
}

func secretTestValue(t *testing.T) string {
	t.Helper()
	return "kt-k13-" + strings.Repeat("a1B2c3D4", 4) // 低熵以外的普通测试值，长度足够
}

func TestACPMessageChunksKeepWholeCharacters(t *testing.T) {
	const sid = "s-acp-cjk"
	guard := installSecretTestGuard(t, sid, secretTestValue(t))
	guard.DropValue("sr_k13")
	sink := &frameSink{}
	s := newACPSession(dshOptions{SessionID: sid, Vendor: "antigravity", RecordsDir: t.TempDir(), Emit: sink.emit})
	t.Cleanup(func() { _ = s.Close() })
	s.turn = &dshTurn{key: "turn-cjk"}
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryUser, TurnID: s.turn.key, Text: "请用中文回复"})
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTurnOpen, TurnID: s.turn.key})
	fixture, err := os.Open("testdata/acp_chunks/antigravity-1.5.25-cjk.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer fixture.Close()
	var want strings.Builder
	scanner := bufio.NewScanner(fixture)
	count := 0
	for scanner.Scan() {
		var chunk struct {
			Update struct {
				Content struct{ Text string }
			}
		}
		if err := json.Unmarshal(scanner.Bytes(), &chunk); err != nil || chunk.Update.Content.Text == "" {
			t.Fatalf("invalid recorded chunk: %v", err)
		}
		want.WriteString(chunk.Update.Content.Text)
		s.handleNotification("session/update", scanner.Bytes())
		count++
	}
	if err := scanner.Err(); err != nil || count != 11 {
		t.Fatalf("read %d recorded chunks, want 11: %v", count, err)
	}
	s.flushOutputPumps()
	s.mu.Lock()
	summary := string(s.turn.message)
	s.recordHistoryLocked(dshHistoryFact{Kind: dshHistoryTurnClose, TurnID: s.turn.key, TurnState: wire.ConvTurnDone})
	s.mu.Unlock()
	if strings.ContainsRune(summary, utf8.RuneError) || summary == "" {
		t.Errorf("invalid completion summary: %q", summary)
	}
	sink.mu.Lock()
	frames := append([]wire.Frame(nil), sink.frames...)
	sink.mu.Unlock()
	var streamed, recorded strings.Builder
	for _, f := range frames {
		if f.Type == wire.TypeTurnDelta {
			var delta wire.TurnDelta
			if err := f.Decode(&delta); err != nil || !utf8.ValidString(delta.Text) || strings.ContainsRune(delta.Text, utf8.RuneError) {
				t.Errorf("invalid turn.delta: %q, %v", delta.Text, err)
			}
			streamed.WriteString(delta.Text)
		}
	}
	_, projection, _, incomplete := s.rec.replayHistory()
	for _, event := range projection {
		if event.Kind == dshHistoryText {
			recorded.WriteString(event.Text)
		}
	}
	if streamed.String() != want.String() || incomplete || recorded.String() != want.String() {
		t.Fatalf("streamed %q, recorded %q, want %q (incomplete=%t)", streamed.String(), recorded.String(), want.String(), incomplete)
	}
}

// G1：行表的核对记录必须带真机出处、合法系统与权限档；没有记录的行不得打标；新加的行默认不开放。
func TestAgentSecretDeliveryRecordsAreVerifiable(t *testing.T) {
	for vendor, row := range agentRows {
		for _, rec := range row.secretDelivery {
			if rec.level != verifyReal {
				t.Errorf("%s: 核对记录必须是 verifyReal，得到 %v", vendor, rec.level)
			}
			if strings.TrimSpace(rec.evidence) == "" {
				t.Errorf("%s: 核对记录缺少真机用例出处", vendor)
			}
			if rec.os != "linux" && rec.os != "darwin" {
				t.Errorf("%s: 核对记录系统 %q 不在 Linux/macOS 内", vendor, rec.os)
			}
			declared := map[string]bool{}
			for _, mode := range agentPermissionModes(vendor) {
				declared[mode] = true
			}
			for _, mode := range rec.permissionModes {
				if !declared[mode] {
					t.Errorf("%s: 核对记录写了未声明的权限档 %q", vendor, mode)
				}
			}
		}
		if len(row.secretDelivery) != 0 {
			continue
		}
		for _, osName := range []string{"linux", "darwin"} {
			if row.secretDeliveryOpen(osName) {
				t.Errorf("%s: 没有核对记录却在 %s 上报了可交付能力", vendor, osName)
			}
			for _, mode := range agentPermissionModes(vendor) {
				if got := row.secretDeliveryVerdict(osName, mode, "999.0.0"); got != "permission_mode" {
					t.Errorf("%s: 没有核对记录，%s/%s 原因 = %q，期望 permission_mode", vendor, osName, mode, got)
				}
			}
		}
	}
	var fresh agentRow
	if fresh.secretDeliveryOpen("linux") {
		t.Error("新加的行默认不开放：零值行不应有可交付能力")
	}
}

// G1 / G4：命中记录要同时看系统、权限档与版本；没命中的档发起时就拒（不打标）。
func TestAgentSecretDeliveryMatching(t *testing.T) {
	row := agentRow{secretDelivery: []secretCheckRecord{
		{os: "linux", permissionModes: []string{"auto"}, minVersion: "2.0.0", evidence: "TestFixture", level: verifyReal},
		{os: "darwin", evidence: "TestFixture", level: verifyReal},
	}}
	cases := []struct {
		name, osName, mode, version, wantReason string
	}{
		{"命中权限档与版本", "linux", "auto", "2.1.0", ""},
		{"版本低于下限", "linux", "auto", "1.9.9", "agent_version"},
		{"版本未知但记录有下限", "linux", "auto", "", "agent_version"},
		{"权限档未记录", "linux", "fullAccess", "2.1.0", "permission_mode"},
		{"darwin 不限档位", "darwin", "anything", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := row.secretDeliveryVerdict(tc.osName, tc.mode, tc.version); got != tc.wantReason {
				t.Fatalf("secretDeliveryVerdict(%q,%q,%q)=%q，期望 %q", tc.osName, tc.mode, tc.version, got, tc.wantReason)
			}
		})
	}
	// 当前 claude-code 行在 Linux 的出厂档与全部放行档可交付，计划档与免询问档不可交付。
	claude, ok := rowFor("claude-code")
	if !ok {
		t.Fatal("缺少 claude-code 行")
	}
	for _, tc := range []struct{ mode, wantReason string }{
		{"auto", ""}, {"plan", "permission_mode"}, {"dontAsk", "permission_mode"}, {"bypassPermissions", ""}, {"", ""},
	} {
		if got := claude.secretDeliveryVerdict("linux", tc.mode, ""); got != tc.wantReason {
			t.Errorf("Linux %q 权限档的拒绝原因=%q，期望 %q", tc.mode, got, tc.wantReason)
		}
	}
	// Codex 只在真机核对过的 Linux / macOS fullAccess、auto 打标；其余档发起即拒。
	codex, _ := rowFor("codex")
	for _, tc := range []struct{ osName, mode, wantReason string }{
		{"linux", "fullAccess", ""}, {"linux", "auto", ""}, {"linux", "attended", "permission_mode"},
		{"linux", "readOnly", "permission_mode"}, {"darwin", "auto", ""}, {"darwin", "attended", "permission_mode"},
		{"windows", "fullAccess", "permission_mode"},
	} {
		if got := codex.secretDeliveryVerdict(tc.osName, tc.mode, ""); got != tc.wantReason {
			t.Errorf("%s/%s 的拒绝原因=%q，期望 %q", tc.osName, tc.mode, got, tc.wantReason)
		}
	}
	// 真机门的审批帧判定：Claude Code 的权限等待是 vendor-hook 的 session.blocked；解除等待与
	// turn.done 不清零，提问类工具不算审批，ACP 的 permission.request 仍照旧计入。
	frame := func(kind wire.Type, payload any) wire.Frame {
		t.Helper()
		f, err := wire.NewFrame(kind, payload)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	approvals := 0
	for _, f := range []wire.Frame{
		frame(wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-gate", Blocked: true, Tool: "Bash", Source: "vendor-hook"}),
		frame(wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-gate", Blocked: false, Source: "turn-ended"}),
		frame(wire.TypeTurnDone, wire.TurnDone{SessionID: "s-gate"}),
	} {
		if label, ok := secretGateApprovalLabel(f); ok {
			approvals++
			if label != "Bash" {
				t.Fatalf("审批帧标签 = %q，期望 Bash", label)
			}
		}
	}
	if approvals != 1 {
		t.Fatalf("Bash 等待后解除与结束仍应计 1 次审批，得到 %d", approvals)
	}
	for _, tool := range []string{"AskUserQuestion", "request_user_input"} {
		f := frame(wire.TypeSessionBlocked, wire.SessionBlocked{SessionID: "s-gate", Blocked: true, Tool: tool, Source: "vendor-hook"})
		if label, ok := secretGateApprovalLabel(f); ok {
			t.Fatalf("提问工具 %s 被误计为审批：%q", tool, label)
		}
	}
	if label, ok := secretGateApprovalLabel(frame(wire.TypePermissionReq, wire.PermissionRequest{ReqID: "req-1", SessionID: "s-gate", Action: "execute", Command: "echo"})); !ok || label != "execute" {
		t.Fatalf("ACP 权限请求未计入审批：label=%q ok=%t", label, ok)
	}
}

// G2：不带会话凭据时按进程树认对话——最近的已登记根必须是请求所属的对话。
func TestSecretFetchPeerByTreePrefersNearestSessionRoot(t *testing.T) {
	if !mcpPeerCredSupported {
		t.Skip("平台不支持对端凭据")
	}
	parent, ok := mcpParentPID(os.Getpid())
	if !ok || parent <= 1 {
		t.Skip("读不到父进程")
	}
	reg := newMCPIdentityRegistry()
	outer, _, err := reg.issueWithProfile("s-outer", true, "")
	if err != nil {
		t.Fatal(err)
	}
	outer.markSecretEligible()
	reg.bindPID("s-outer", parent)
	inner, innerKey, err := reg.issueWithProfile("s-inner", true, "")
	if err != nil {
		t.Fatal(err)
	}
	inner.markSecretEligible()
	reg.bindPID("s-inner", os.Getpid())

	srv := &mcpServer{identities: reg, log: zap.NewNop()}
	conn := unixConnToSelf(t)

	step, fp, ident := srv.VerifyFetchPeer(conn, "s-inner", "", time.Now())
	if step != 0 || fp == nil || ident == nil {
		t.Fatalf("本对话请求应通过进程树核对，step=%d", step)
	}
	if ident.SecretEligible() != true {
		t.Fatal("核对通过后应返回可交付凭据")
	}
	fp.Release()

	// 请求属于外层对话，但对端最近的已登记根是内层：拒绝（嵌套防串）。
	step, fp, _ = srv.VerifyFetchPeer(conn, "s-outer", "", time.Now())
	if step != 5 || fp != nil {
		t.Fatalf("外层对话的请求不能借内层进程树取到值，step=%d", step)
	}

	// 带会话凭据的旧路径仍然可用；错凭据拒绝。
	step, fp, _ = srv.VerifyFetchPeer(conn, "s-inner", innerKey, time.Now())
	if step != 0 || fp == nil {
		t.Fatalf("带凭据的路径应通过，step=%d", step)
	}
	fp.Release()
	step, _, _ = srv.VerifyFetchPeer(conn, "s-inner", "wrong-key", time.Now())
	if step != 5 {
		t.Fatalf("错凭据应拒绝，step=%d", step)
	}
}

func unixConnToSelf(t *testing.T) *net.UnixConn {
	t.Helper()
	// macOS 的 unix socket 路径上限约 104 字节；t.TempDir() 在 mac 上太长，用短目录。
	sockDir, err := os.MkdirTemp("/tmp", "k13sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	path := filepath.Join(sockDir, "fetch.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan *net.UnixConn, 1)
	go func() {
		c, err := ln.AcceptUnix()
		if err == nil {
			accepted <- c
		}
	}()
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	t.Cleanup(func() {
		_ = client.Close()
		if server != nil {
			_ = server.Close()
		}
	})
	return server
}

// G3：session.started 的 SecretEligible 来自凭据上定下的标记，旧会话 / 无凭据一律 false。
func TestSessionStartedReportsSecretEligible(t *testing.T) {
	reg := newMCPIdentityRegistry()
	srv := &ProcSupervisor{cfg: &Config{MachineID: "m1"}, log: zap.NewNop()}
	claude, _ := rowFor("claude-code")
	for _, tc := range []struct {
		id                  string
		mode                wire.PermissionMode
		profile, wantMarked bool
		wantReason          string
	}{
		{"s-unmarked", "", true, false, ""},
		{"s-allow-all", "bypassPermissions", true, true, ""},
		{"s-plan", "plan", true, false, "permission_mode"},
		{"s-no-prompt", "dontAsk", true, false, "permission_mode"},
		{"s-eligible", "auto", true, true, ""},
		{"s-unsupported", "auto", false, false, "agent"},
		{"s-plain", "", false, false, ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			meta := sessionMeta{agent: "shell", vendor: "shell"}
			if tc.id != "s-plain" {
				ident, _, err := reg.issueWithProfile(tc.id, true, "")
				if err != nil {
					t.Fatal(err)
				}
				if tc.mode != "" {
					markSecretDelivery(ident, tc.profile, claude, "linux", tc.mode, "")
				}
				meta = sessionMeta{agent: "claude", vendor: "claude-code", permissionMode: tc.mode, mcpIdentity: ident}
			}
			if got := meta.mcpIdentity.SecretIneligibleReason(); got != tc.wantReason {
				t.Errorf("密钥投递拒绝原因 = %q，期望 %q", got, tc.wantReason)
			}
			frame, err := srv.sessionStartedFrame(tc.id, meta, meta.mcpIdentity != nil)
			if err != nil {
				t.Fatal(err)
			}
			var started wire.SessionStarted
			if err := frame.Decode(&started); err != nil {
				t.Fatal(err)
			}
			if got := meta.mcpIdentity.SecretEligible(); got != tc.wantMarked || started.SecretEligible != tc.wantMarked {
				t.Errorf("凭据和 session.started 的密钥投递资格 = %t, %t，期望都为 %t", got, started.SecretEligible, tc.wantMarked)
			}
			if started.SecretReason != tc.wantReason || started.PermissionMode != string(tc.mode) {
				t.Errorf("session started mode=%q reason=%q", started.PermissionMode, started.SecretReason)
			}
			// 重连 hello 的补报与启动帧一致。
			live := &ProcSupervisor{sessions: map[string]adapter.Session{tc.id: &fakeSession{id: tc.id}}, sessMeta: map[string]sessionMeta{tc.id: meta}}
			states := live.liveSessionStates()
			if len(states) != 1 || states[0].SecretEligible == nil || *states[0].SecretEligible != started.SecretEligible ||
				states[0].SecretReason != started.SecretReason || states[0].PermissionMode != started.PermissionMode {
				t.Errorf("重连补报与启动帧不一致：%+v", states)
			}
		})
	}
	// 终端类对话不补报这三项。
	shell := &ProcSupervisor{sessions: map[string]adapter.Session{"s-shell": &fakeSession{id: "s-shell"}}, sessMeta: map[string]sessionMeta{"s-shell": {kind: wire.SessionKindShell}}}
	if states := shell.liveSessionStates(); len(states) != 0 {
		t.Errorf("终端对话不该补报：%+v", states)
	}
}

// G3 / I10：ACP 进程环境只补三项定位变量，不带会话凭据。
func TestACPSessionEnvironmentHasNoSessionKey(t *testing.T) {
	env := acpSessionEnvironment("s1", "/run/kite/mcp.sock", "/usr/local/bin/kite-daemon")
	if len(env) != 3 {
		t.Fatalf("应补三项，得到 %v", env)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		waitEventsSessionEnv + "=s1",
		waitEventsSocketEnv + "=/run/kite/mcp.sock",
		daemonBinEnv + "=/usr/local/bin/kite-daemon",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("进程环境缺少 %q：%v", want, env)
		}
	}
	if strings.Contains(joined, daemonext.SessionKeyEnv) {
		t.Fatalf("进程环境不得带会话凭据：%v", env)
	}
}

// I9：ACP 客户端不声明终端能力（一旦声明，命令就成了 daemon 的子进程，进程树核对失效）。
func TestACPTerminalCapabilityStaysFalse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	capsCh := make(chan map[string]any, 1)
	peer := acp.NewPeer(server, server, func(_ context.Context, req acp.Request) (any, *acp.Error) {
		switch req.Method {
		case "initialize":
			var params struct {
				ClientCapabilities map[string]any `json:"clientCapabilities"`
			}
			_ = json.Unmarshal(req.Params, &params)
			capsCh <- params.ClientCapabilities
			return map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}, nil
		case "session/new":
			return dshConfigResult{SessionID: "native"}, nil
		default:
			return nil, &acp.Error{Code: -32601}
		}
	}, nil)
	s := newACPSession(dshOptions{SessionID: "s-i9", Vendor: "deepseek"})
	s.peer = acp.NewPeer(client, client, nil, nil)
	go func() { _ = peer.Serve(ctx) }()
	go func() { _ = s.peer.Serve(ctx) }()
	_ = s.handshake(ctx, "")
	select {
	case caps := <-capsCh:
		if caps["terminal"] != false {
			t.Fatalf("ACP 客户端不得声明终端能力：%v", caps["terminal"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("没有收到 ACP initialize")
	}
}

// E1：会话记录序列化之后、压缩之前遮；值作废后另起的会话上传也照样遮。
func TestSessionRecordPayloadIsMasked(t *testing.T) {
	value := secretTestValue(t)
	g := installSecretTestGuard(t, "s-author", value)
	_ = g

	proj := convproj.New(convproj.Options{SessionID: "s-author", Vendor: convproj.VendorClaude, Version: "2.1.318"})
	line, _ := json.Marshal(map[string]any{
		"type": "assistant", "uuid": "u1", "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"id": "m1", "type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "工具输出 " + value + " 结束"}}},
	})
	proj.FeedBatchNoDefer([]convproj.Line{{Data: line, Off: 0, End: int64(len(line)) + 1}}, time.Now().UnixMilli())
	payload := buildRecordPayload(proj, convproj.RecordOptions{Vendor: convproj.VendorClaude}, true)
	if len(payload) == 0 {
		t.Fatal("没有生成会话记录载荷")
	}
	zr, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(value)) {
		t.Fatal("会话记录里出现了明文值")
	}
}

// E2：云鸢工具返回值整段过守卫（不需要该会话自己申请过）。
func TestMCPResponseIsMasked(t *testing.T) {
	value := secretTestValue(t)
	installSecretTestGuard(t, "s-author", value)
	srv := newMCPServer(nil, zap.NewNop())
	raw, ok := srv.encode(json.RawMessage("1"), map[string]any{"content": []any{map[string]any{"type": "text", "text": value}}}, nil)
	if !ok {
		t.Fatal("encode 失败")
	}
	if bytes.Contains(raw, []byte(value)) {
		t.Fatal("工具返回值里出现了明文值")
	}
	if !bytes.Contains(raw, []byte(secretguard.Mask)) {
		t.Fatalf("返回值没有被遮罩：%s", raw)
	}
}

// E3：文本先遮后传；二进制命中直接拒收。走文件预览的 staging 真实入口与共用判断。
func TestSecretUploadMasksTextAndBlocksBinary(t *testing.T) {
	value := secretTestValue(t)
	installSecretTestGuard(t, "s-author", value)

	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	link := &RelayLink{http: srv.Client(), log: zap.NewNop()}
	dir := t.TempDir()

	// 文本预览/读取：读完、遮完再上传，大小按遮后的字节。
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("开头 "+value+" 结尾"), 0o600); err != nil {
		t.Fatal(err)
	}
	staged, err := link.stageLocalFile(path, 1<<20, true, presignedUpload{putURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte(value)) || !bytes.Contains(got, []byte(secretguard.Mask)) {
		t.Fatalf("文本预览没有被遮：%q", got)
	}
	if staged.size != int64(len(got)) {
		t.Fatalf("遮后大小应随内容更新：staged=%d body=%d", staged.size, len(got))
	}

	// 二进制：命中就拒，请求不发出。
	binary := filepath.Join(dir, "blob.bin")
	if err := os.WriteFile(binary, append([]byte{0, 1, 2}, []byte(value)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := link.stageLocalFile(binary, 1<<20, true, presignedUpload{putURL: srv.URL}); !errors.Is(err, errSecretUploadBlocked) {
		t.Fatalf("二进制文件含值应拒收，得到 %v", err)
	}

	// 共用判断：文本 Content-Type 遮，二进制 Content-Type 拒。
	masked, err := secretUploadBytes([]byte("a "+value+" b"), "text/plain", "x.txt", secretExitUpload)
	if err != nil || bytes.Contains(masked, []byte(value)) || !bytes.Contains(masked, []byte(secretguard.Mask)) {
		t.Fatalf("文本字节没有被遮：%v %q", err, masked)
	}
	if _, err := secretUploadBytes([]byte{0, 1, 2}, "application/octet-stream", "x.bin", secretExitUpload); err != nil {
		t.Fatalf("不带值的二进制不应被拒：%v", err)
	}
	if _, err := secretUploadBytes(append([]byte{0, 1}, []byte(value)...), "application/octet-stream", "x.bin", secretExitUpload); !errors.Is(err, errSecretUploadBlocked) {
		t.Fatalf("二进制命中应拒收，得到 %v", err)
	}
}

// E4 / E5：截断点上的值必须先遮再截；Codex 自动起标题同样先遮。
func TestSecretMaskedBeforeTruncationAndTitle(t *testing.T) {
	value := secretTestValue(t)
	installSecretTestGuard(t, "s-author", value)

	// 截断点落在值中间：先遮再截才认得出，截下来的半截不能原样出去。
	nearCut := "开头五个字" + value + strings.Repeat("结尾", 20)
	for name, got := range map[string]string{
		"truncateACPRunes": truncateACPRunes(nearCut, 12),
		"tuiSummaryText":   tuiSummaryText(nearCut, 12),
	} {
		if strings.Contains(got, value) {
			t.Errorf("%s 的结果里出现了明文值：%q", name, got)
		}
		if !strings.Contains(got, secretguard.Mask) {
			t.Errorf("%s 的结果里没有遮罩：%q", name, got)
		}
	}
	full := "说明" + value + "结尾"
	for name, got := range map[string]string{
		"clampTodoText":      clampTodoText(full),
		"headlessStdoutHead": headlessStdoutHead(full),
		"codexTitlePrompt":   codexTitlePrompt("", "", full),
	} {
		if strings.Contains(got, value) {
			t.Errorf("%s 的结果里出现了明文值：%q", name, got)
		}
		if !strings.Contains(got, secretguard.Mask) {
			t.Errorf("%s 的结果里没有遮罩：%q", name, got)
		}
	}
}

// E7 / X16：DeepSeek 本机账本整行过守卫。
func TestDSHRecordIsMasked(t *testing.T) {
	value := secretTestValue(t)
	installSecretTestGuard(t, "s-author", value)
	dir := t.TempDir()
	rec := newDSHRecorder(dir, "s-dsh")
	rec.add(time.Now(), "tool", map[string]any{"title": "shell", "summary": "输出 " + value})
	data, err := os.ReadFile(filepath.Join(dir, safeRecordName("s-dsh")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(value)) {
		t.Fatalf("DSH 账本里出现了明文值：%s", data)
	}
}

// E7：同一工具调用的多块输出接成一条流再遮，块边界不漏。
func TestACPToolPumpMasksAcrossBlocks(t *testing.T) {
	value := secretTestValue(t)
	installSecretTestGuard(t, "s-author", value)
	s := &acpSession{id: "s-acp", toolPumps: map[string]*acpToolPump{}}
	p := s.toolPumpLocked("tool-1")
	half := len(value) / 2
	p.pump.Write([]byte("前缀 " + value[:half]))
	p.pump.Write([]byte(value[half:] + " 后缀"))
	got := s.closeToolPumpLocked("tool-1")
	if strings.Contains(got, value) {
		t.Fatalf("跨块输出没有被遮：%q", got)
	}
	if !strings.Contains(got, secretguard.Mask) {
		t.Fatalf("跨块输出没有出现遮罩：%q", got)
	}
}

// G2 / T4：会话根被换过之后，旧根下的取值失败、新根下的取值成功。
func TestSecretFetchPeerFollowsReboundRoot(t *testing.T) {
	if !mcpPeerCredSupported {
		t.Skip("平台不支持对端凭据")
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Skipf("起子进程失败：%v", err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _, _ = child.Process.Wait() })

	reg := newMCPIdentityRegistry()
	ident, key, err := reg.issueWithProfile("s-root", true, "")
	if err != nil {
		t.Fatal(err)
	}
	ident.markSecretEligible()
	reg.bindPID("s-root", child.Process.Pid) // 旧根：取值进程不在它下面

	srv := &mcpServer{identities: reg, log: zap.NewNop()}
	conn := unixConnToSelf(t)
	if step, _, _ := srv.VerifyFetchPeer(conn, "s-root", key, time.Now()); step == 0 {
		t.Fatal("旧根下的取值不应通过")
	}
	reg.rebindPID("s-root", os.Getpid()) // 换根：新根就是当前测试进程
	step, fp, _ := srv.VerifyFetchPeer(conn, "s-root", key, time.Now())
	if step != 0 || fp == nil {
		t.Fatalf("换根后的新取值应通过，step=%d", step)
	}
	fp.Release()
}

func TestSupervisorLockNeverWaitsOnGuardWriters(t *testing.T) {
	const id = "fixture-retained"
	g := installSecretTestGuard(t, id, "fixture-guard-value-8147")
	entered, resume := make(chan struct{}), make(chan struct{})
	var persisting atomic.Int64
	var released sync.Once
	release := func() { released.Do(func() { close(resume) }) }
	defer release()
	installSecretEgress(g, &daemonext.GuardSink{
		PersistSoon: func() {
			if persisting.Add(1) == 1 {
				close(entered)
			}
			<-resume
		},
		NoteGuardHit: func(string, string) {},
	})
	pool := secretmem.NewUnlocked(16 << 10)
	t.Cleanup(func() { _ = pool.Close() })
	keys := newRuntimeKeys(runtimeKeyDeps{}, pool, g, "")
	st := keys.service
	runtimeValue := []byte("fixture-guard-value-8259")
	value, err := pool.Copy(runtimeValue)
	parityMust(t, err)
	f := &runtimeFlight{reqID: "fixture-flight", waiters: 1, complete: true}
	f.release = &runtimeRelease{id: "fixture-cleanup", value: value, flight: f}
	st.flights[f.reqID] = f
	st.releases[f.release.id] = f.release
	_, err = g.Add(id, f.release.id, runtimeValue)
	parityMust(t, err)

	// The second flight still has a waiter after releasePin. Releasing this pin
	// needs the service mutex, but does not independently request persistence.
	second := &runtimeFlight{reqID: "fixture-second-flight", waiters: 2, complete: true}
	second.release = &runtimeRelease{id: "fixture-still-waiting", refs: 1, flight: second}
	st.flights[second.reqID] = second
	st.releases[second.release.id] = second.release
	pin := &runtimePin{flight: second, release: second.release}

	abandoned := make(chan struct{})
	go func() {
		st.abandon(f)
		close(abandoned)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("runtime key cleanup did not reach persistence")
	}
	before, err := json.Marshal(g.Export())
	parityMust(t, err)

	wait := func(ch <-chan struct{}, deadline time.Time, description string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Until(deadline)):
			t.Fatal(description)
		}
	}
	p := &ProcSupervisor{
		sessions:     make(map[string]adapter.Session),
		sessMeta:     make(map[string]sessionMeta),
		sessActivity: make(map[string]*atomic.Int64),
	}
	registered, unpinned := make(chan struct{}), make(chan struct{})
	deadline := time.Now().Add(200 * time.Millisecond)
	go func() {
		p.mu.Lock()
		p.registerSessionLocked("fixture-new", &fakeSession{id: "fixture-new"}, sessionMeta{})
		p.mu.Unlock()
		_ = p.ActiveBlockers(time.Minute)
		close(registered)
	}()
	go func() {
		st.releasePin(pin)
		close(unpinned)
	}()
	wait(registered, deadline, "registerSessionLocked and ActiveBlockers waited for guard persistence")
	wait(unpinned, deadline, "releasePin waited for guard persistence")
	after, err := json.Marshal(g.Export())
	parityMust(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("registering a session changed the guard export")
	}
	if n := persisting.Load(); n != 1 {
		t.Fatalf("guard persistence was called %d times, want 1", n)
	}
	release()
	wait(abandoned, time.Now().Add(200*time.Millisecond), "runtime key cleanup did not finish")

	t.Run("heartbeat and ping continue with a stale blocker snapshot", func(t *testing.T) {
		heartbeats := make(chan wire.Heartbeat, 32)
		pings := make(chan struct{}, 32)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer c.Close()
			c.SetPingHandler(func(string) error {
				select {
				case pings <- struct{}{}:
				default:
				}
				return nil
			})
			for {
				var frame wire.Frame
				if err := c.ReadJSON(&frame); err != nil {
					return
				}
				var hb wire.Heartbeat
				if frame.Type == wire.TypeHeartbeat && frame.Decode(&hb) == nil {
					select {
					case heartbeats <- hb:
					default:
					}
				}
			}
		}))
		defer srv.Close()
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		parityMust(t, err)
		defer c.Close()

		cfg := &Config{Heartbeat: 50 * time.Millisecond}
		link := &RelayLink{cfg: cfg, sup: p, log: zap.NewNop(), metrics: &hostMetrics{}}
		state := &linkDiagState{epoch: 1, since: time.Now()}
		link.diagLink.Store(state)
		state.blockers.Store(&blockerSnap{at: time.Now().Add(-time.Second), list: []wire.UpgradeBlocker{{SessionID: "old"}}})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p.mu.Lock()
		done := make(chan struct{})
		defer func() { p.mu.Unlock(); close(done) }()
		go link.runBlockersRefresher(ctx, done)
		go link.writePump(c, nil, nil, nil, done, func() { _ = c.Close() }, 1)

		timeout := time.After(time.Second)
		hbCount, pingCount := 0, 0
		for hbCount < 3 || pingCount < 3 {
			select {
			case hb := <-heartbeats:
				if hb.UpgradeBlockersKnown || len(hb.UpgradeBlockers) != 0 {
					t.Fatal("stale heartbeat cache was reported as known")
				}
				hbCount++
			case <-pings:
				pingCount++
			case <-timeout:
				t.Fatalf("blocked supervisor stalled the writer: heartbeats=%d pings=%d", hbCount, pingCount)
			}
		}
	})
}
