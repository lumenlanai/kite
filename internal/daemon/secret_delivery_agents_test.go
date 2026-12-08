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
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// K13：云鸢对话在用户确认后用上密钥保管应用里的密钥（全部智能体）。
// 这一组用例走各出口的真实入口，覆盖 G1–G4 与 E1–E9 的核心侧断言。

func secretTestValue(t *testing.T) string {
	t.Helper()
	return "kt-k13-" + strings.Repeat("a1B2c3D4", 4) // 低熵以外的普通测试值，长度足够
}

func installSecretTestGuard(t *testing.T, sessionID string, value string) *secretguard.Guard {
	t.Helper()
	pool := secretmem.NewUnlocked(1 << 20)
	g, err := secretguard.New(secretguard.Options{Pool: pool, Key: bytes.Repeat([]byte{9}, 32), PersistLowEntropy: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Add(sessionID, "sr_k13", []byte(value)); err != nil {
		t.Fatal(err)
	}
	installSecretEgress(g, nil)
	t.Cleanup(func() { installSecretEgress(nil, nil) })
	return g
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
	// 当前 claude-code 行在 Linux 的出厂档可交付，未核对的计划档不可交付。
	claude, ok := rowFor("claude-code")
	if !ok {
		t.Fatal("缺少 claude-code 行")
	}
	for _, tc := range []struct{ mode, wantReason string }{
		{"auto", ""}, {"plan", "permission_mode"}, {"bypassPermissions", "permission_mode"}, {"", ""},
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
		{"s-host", "bypassPermissions", true, false, "permission_mode"},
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
		})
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
