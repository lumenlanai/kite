package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/wire"
)

// 真实 app-server 层（主持 Q2 定）：真起一把固定版本的 codex（app-server + --remote 终端），
// 模型换成本进程里的桩（只监听 127.0.0.1，不连任何真实模型、不带任何密钥），走 daemon 真实的起会话入口
// spawnPTYSession。CI 里由定向门 codex-appserver-live 装好 codex 后设 KITE_CODEX_LIVE_BIN 跑；
// 没设就跳过，所以常规分片不会跑到它。Windows 上同一组用例在 win-lab 原生跑过一遍（报告 YN §Windows）。

// requireCodexLive 返回要跑的 codex 可执行文件；没设 KITE_CODEX_LIVE_BIN 就跳过。
func requireCodexLive(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("KITE_CODEX_LIVE_BIN")
	if bin == "" {
		t.Skip("真实 app-server 层：设 KITE_CODEX_LIVE_BIN=<固定版本 codex> 才跑（CI 定向门 codex-appserver-live）")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("KITE_CODEX_LIVE_BIN=%s 不可用：%v", bin, err)
	}
	return bin
}

// codexLiveStub 是 OpenAI Responses 接口的最小桩：每个请求回一句固定格式的话，记下最后一条用户消息。
type codexLiveStub struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []string
	// slow 不为空时，带 KITE-LIVE-SLOW 的那一轮回到一半停住，直到 slow 关闭或 codex 断开这次请求（被打断）。
	slow chan struct{}
}

// holdSlow 让下一轮 KITE-LIVE-SLOW 停在半路，返回放行函数（可重复调用）。
func (s *codexLiveStub) holdSlow() func() {
	ch := make(chan struct{})
	s.mu.Lock()
	s.slow = ch
	s.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func newCodexLiveStub(t *testing.T) *codexLiveStub {
	t.Helper()
	s := &codexLiveStub{}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *codexLiveStub) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.SplitN(r.URL.Path, "?", 2)[0]
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/models"):
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"stub-model","object":"model","owned_by":"stub"}]}`))
		return
	case r.Method != http.MethodPost || !strings.HasSuffix(path, "/responses"):
		http.NotFound(w, r)
		return
	}
	var req struct {
		Input []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	last := ""
	for _, it := range req.Input {
		if it.Type != "message" || it.Role != "user" {
			continue
		}
		for _, c := range it.Content {
			if c.Type == "input_text" && !strings.HasPrefix(c.Text, "<") {
				last = c.Text
			}
		}
	}
	s.mu.Lock()
	s.seen = append(s.seen, last)
	n := len(s.seen)
	slow := s.slow
	s.mu.Unlock()
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	flusher, _ := w.(http.Flusher)
	send := func(ev string, data map[string]any) {
		data["type"] = ev
		raw, _ := json.Marshal(data)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, raw)
		if flusher != nil {
			flusher.Flush()
		}
	}
	rid := fmt.Sprintf("resp_live_%d", n)
	mid := "msg_" + rid
	text := "kite live stub got: " + last
	resp := map[string]any{"id": rid, "object": "response", "status": "in_progress", "model": "stub-model", "output": []any{}}
	send("response.created", map[string]any{"response": resp})
	item := map[string]any{"id": mid, "type": "message", "role": "assistant", "status": "in_progress", "content": []any{}}
	send("response.output_item.added", map[string]any{"output_index": 0, "item": item})
	if slow != nil && strings.Contains(last, "KITE-LIVE-SLOW") {
		select {
		case <-slow:
		case <-r.Context().Done():
			return // codex 打断了这一轮
		}
	}
	send("response.content_part.added", map[string]any{"item_id": mid, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}})
	send("response.output_text.delta", map[string]any{"item_id": mid, "output_index": 0, "content_index": 0, "delta": text})
	send("response.output_text.done", map[string]any{"item_id": mid, "output_index": 0, "content_index": 0, "text": text})
	done := map[string]any{"id": mid, "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}}
	send("response.output_item.done", map[string]any{"output_index": 0, "item": done})
	usage := map[string]any{"input_tokens": 10, "input_tokens_details": map[string]any{"cached_tokens": 0}, "output_tokens": 5, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": 15}
	resp["status"], resp["output"], resp["usage"] = "completed", []any{done}, usage
	send("response.completed", map[string]any{"response": resp})
}

func (s *codexLiveStub) got(text string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, seen := range s.seen {
		if strings.Contains(seen, text) {
			return true
		}
	}
	return false
}

// codexLiveEnv 给这条用例一个隔离的家目录：codex 配置只指向桩，代理指向一个不存在的端口兜住外连。
// 返回一个新建的工作目录（名字里带点，顺带验证信任参数对带点路径有效）。
func codexLiveEnv(t *testing.T, stub *codexLiveStub) string {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	codexHome := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := strings.Join([]string{
		`model = "gpt-6.1-sol"`,
		`model_provider = "kitestub"`,
		`check_for_update_on_startup = false`,
		`approval_policy = "on-request"`,
		`sandbox_mode = "workspace-write"`,
		fmt.Sprintf(`log_dir = '%s'`, filepath.Join(codexHome, "log")),
		`[analytics]`, `enabled = false`,
		`[features]`, `plugins = false`, `remote_plugin = false`, `in_app_updates = false`, `api_key_model_discovery = false`,
		`[model_providers.kitestub]`,
		`name = "Kite live stub"`,
		fmt.Sprintf(`base_url = "%s/v1"`, stub.srv.URL),
		`env_key = "KITE_CODEX_LIVE_STUB_KEY"`,
		`wire_api = "responses"`,
		`requires_openai_auth = false`, "",
	}, "\n")
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"HOME": home, "USERPROFILE": home, "CODEX_HOME": codexHome,
		"CODEX_TUI_RECORD_SESSION":   "1",
		"CODEX_TUI_SESSION_LOG_PATH": filepath.Join(root, "tui-session.jsonl"),
		"KITE_CODEX_LIVE_STUB_KEY":   "kite-live-not-a-secret",
		"HTTPS_PROXY":                "http://127.0.0.1:9", "HTTP_PROXY": "http://127.0.0.1:9", "ALL_PROXY": "http://127.0.0.1:9",
		"NO_PROXY": "127.0.0.1,localhost",
	} {
		t.Setenv(k, v)
	}
	ws := filepath.Join(root, "work.v0.30")
	if err := os.MkdirAll(filepath.Join(ws, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 项目级配置：只有被信任的目录才加载；没被信任时 codex 会报一条「项目目录未信任」的警告。
	if err := os.WriteFile(filepath.Join(ws, ".codex", "config.toml"), []byte("# kite live project layer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return ws
}

// codexLiveSession 用 daemon 真实的起会话入口起一个 codex 对话，等协议会话与终端都就绪。
func codexLiveSession(t *testing.T, sup *ProcSupervisor, sid, bin, ws, resumeKey string) (*ptySession, *codexProtoSession) {
	t.Helper()
	if err := sup.spawnPTYSession(sid, AgentSpec{Bin: bin}, sessionMeta{vendor: "codex", agent: "codex", workspace: ws, permissionMode: "auto"}, false, resumeKey, 120, 36); err != nil {
		t.Fatalf("起 codex 对话失败：%v", err)
	}
	sup.mu.Lock()
	ps, _ := sup.sessions[sid].(*ptySession)
	sup.mu.Unlock()
	if ps == nil {
		t.Fatal("没有登记终端会话")
	}
	codexLiveViewer(ps)
	cs := ps.codexProto.Load()
	if cs == nil {
		t.Fatal("codex 对话没有挂上协议会话")
	}
	codexLiveWaitScreen(t, ps, "终端挂上 app-server", func(screen string) bool { return strings.Contains(screen, "OpenAI Codex") })
	return ps, cs
}

// codexLiveViewer 在用例里扮演打开着的网页终端：codex 发出的终端查询（光标位置、设备属性、前景/背景色）
// 由网页 xterm 应答，daemon 自己不代答（见 newPTYSession 的说明）。没人应答时 codex 会在等回答期间把键盘输入
// 当成应答吞掉，所以用例要像有人开着网页那样应答。光标位置取终端模型里喂完这批输出后的位置。
func codexLiveViewer(ps *ptySession) {
	var cpr, da, fg, bg atomic.Int32
	count := func(data []byte, q string, n *atomic.Int32) { n.Add(int32(bytes.Count(data, []byte(q)))) }
	ps.diagnostic.Store(&ptyDiagnosticObserver{
		Output: func(_ time.Time, _ int64, data []byte) {
			count(data, "\x1b[6n", &cpr)
			count(data, "\x1b[c", &da)
			count(data, "\x1b]10;?", &fg)
			count(data, "\x1b]11;?", &bg)
		},
		Fed: func(time.Time, int64) {
			var reply []byte
			for ; cpr.Load() > 0; cpr.Add(-1) {
				ps.emuMu.Lock()
				cur := ps.emu.CursorPosition()
				ps.emuMu.Unlock()
				reply = fmt.Appendf(reply, "\x1b[%d;%dR", cur.Y+1, cur.X+1)
			}
			for ; da.Load() > 0; da.Add(-1) {
				reply = append(reply, "\x1b[?1;2c"...)
			}
			for ; fg.Load() > 0; fg.Add(-1) {
				reply = append(reply, "\x1b]10;rgb:d4d4/d4d4/d4d4\x1b\\"...)
			}
			for ; bg.Load() > 0; bg.Add(-1) {
				reply = append(reply, "\x1b]11;rgb:1e1e/1e1e/1e1e\x1b\\"...)
			}
			if len(reply) > 0 {
				go func() { _ = ps.WriteInput(reply) }()
			}
		},
	})
}

// codexLiveEmptyComposer 是固定版本 codex（0.167.0）空输入框里的占位提示。
const codexLiveEmptyComposer = "Ask Codex to do anything"

func codexLiveScreen(ps *ptySession) string {
	b, _, _, _ := ps.Snapshot()
	return string(stripCSIAndCR(b))
}

func codexLiveWaitScreen(t *testing.T, ps *ptySession, what string, ok func(string) bool, diagnostics ...func() string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if ok(codexLiveScreen(ps)) {
			return
		}
		time.Sleep(200 * time.Millisecond) // poll-ok: 等真实终端画面，没有可订阅的事件
	}
	screen := codexLiveScreen(ps)
	for _, diag := range diagnostics {
		screen += "\n" + diag()
	}
	t.Fatalf("等不到：%s\n%s", what, screen)
}

func codexLiveWaitTUIStarted(t *testing.T) time.Duration {
	t.Helper()
	// 启动标记来自固定版本 codex 0.167.0；升级时和空输入框提示一起核对。
	const marker = "tui startup initial frame scheduled"
	path := filepath.Join(os.Getenv("CODEX_HOME"), "log", "codex-tui.log")
	start := time.Now()
	for deadline := start.Add(60 * time.Second); time.Now().Before(deadline); {
		log, _ := os.ReadFile(path)
		entries := string(log)
		if strings.Count(entries, marker) == 1 {
			elapsed := time.Since(start)
			prefix, _, _ := strings.Cut(entries, marker)
			line, _, _ := strings.Cut(entries[strings.LastIndexByte(prefix, '\n')+1:], "\n")
			fields := make(map[string]string)
			for _, field := range strings.Fields(line) {
				if key, value, ok := strings.Cut(field, "="); ok {
					fields[key] = value
				}
			}
			t.Logf("codex TUI 启动：wait=%s duration_ms=%s thread_and_widget_ms=%s initial_session_ms=%s",
				elapsed, fields["duration_ms"], fields["thread_and_widget_ms"], fields["initial_session_ms"])
			return elapsed
		}
		time.Sleep(200 * time.Millisecond) // poll-ok: codex 终端日志没有可订阅的事件
	}
	t.Fatalf("等不到唯一的 codex TUI 启动标记：\n%s", codexLiveTUIDiag())
	return 0
}

func codexLiveTUIDiag() string {
	log, logErr := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), "log", "codex-tui.log"))
	session, sessionErr := os.ReadFile(os.Getenv("CODEX_TUI_SESSION_LOG_PATH"))
	var fromTUI []string
	for _, line := range strings.Split(string(session), "\n") {
		if strings.Contains(line, `"dir":"from_tui"`) {
			fromTUI = append(fromTUI, line)
		}
	}
	lines := strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
	return fmt.Sprintf("codex-tui.log（读错误：%v）：\n%s\ntui-session.jsonl from_tui（读错误：%v）：\n%s",
		logErr, strings.Join(lines[max(0, len(lines)-40):], "\n"), sessionErr, strings.Join(fromTUI, "\n"))
}

func codexLiveWaitIdle(t *testing.T, cs *codexProtoSession, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if !cs.waitFor(ctx, func() bool { return cs.phase == codexPhaseIdle && cs.submitting == 0 }) {
		t.Fatalf("等不到：%s", what)
	}
}

// codexLiveSend 走 daemon 真实的送达入口：先握手、再带轮次标记送出，要求 delivered。
func codexLiveSend(t *testing.T, sup *ProcSupervisor, sid, id, text string) {
	t.Helper()
	cmd := wire.TermDeliver{SessionID: sid, DeliveryID: id, Text: text, Source: "web"}
	if res := sup.deliverOnce(cmd); res.Outcome != wire.DeliverReady {
		t.Fatalf("握手应回 ready：%+v", res)
	}
	cmd.Generation = "g-" + id
	if res := sup.deliverOnce(cmd); res.Outcome != wire.DeliverDelivered {
		t.Fatalf("应送达：%+v", res)
	}
}

// codexLiveWarnings 另开一个协议客户端连到这个对话的 app-server，收它启动时报的配置警告。
func codexLiveWarnings(t *testing.T, cs *codexProtoSession) []string {
	t.Helper()
	var mu sync.Mutex
	var warnings []string
	proc := &codexAppServerProc{exited: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := connectCodexAppServer(ctx, proc, cs.launch.Sock, func(method string, params json.RawMessage) {
		if method == "configWarning" {
			var w struct {
				Summary string `json:"summary"`
			}
			_ = json.Unmarshal(params, &w)
			mu.Lock()
			warnings = append(warnings, w.Summary)
			mu.Unlock()
		}
	}, func(string, json.RawMessage, json.RawMessage) {})
	if err != nil {
		t.Fatalf("另开协议客户端失败：%v", err)
	}
	defer proc.rpc.shutdown(nil)
	time.Sleep(2 * time.Second) // poll-ok: 警告在握手后推送，没有「推完了」的信号，固定收 2 秒
	mu.Lock()
	defer mu.Unlock()
	return append([]string(nil), warnings...)
}

// 默认信任（用户 11-04 定；主持返工第 2 条）：在一个从没开过的目录里开 codex 对话，不卡在信任提示上，
// 协议侧照常开轮；codex 认这个目录已被信任——app-server 与终端都不再报「项目目录未信任」。
func TestCodexAppServerLiveNewFolderIsTrusted(t *testing.T) {
	bin := requireCodexLive(t)
	stub := newCodexLiveStub(t)
	ws := codexLiveEnv(t, stub)
	sup, _ := hardeningSup(t)
	ps, cs := codexLiveSession(t, sup, "s-live-trust", bin, ws, "")
	for _, w := range codexLiveWarnings(t, cs) {
		if strings.Contains(w, "trusted") {
			t.Fatalf("app-server 仍报目录未信任：%s", w)
		}
	}
	if screen := codexLiveScreen(ps); strings.Contains(screen, "warning") || strings.Contains(strings.ToLower(screen), "do you trust") {
		t.Fatalf("终端不该出现信任提示或警告：\n%s", screen)
	}
	codexLiveWaitIdle(t, cs, "新对话空闲")
	codexLiveSend(t, sup, "s-live-trust", "dlv-live-trust", "KITE-LIVE first turn")
	codexLiveWaitIdle(t, cs, "这一轮结束")
	if !stub.got("KITE-LIVE first turn") {
		t.Fatal("模型桩没收到这条消息")
	}
}

// T14：极客模式与对话模式是同一条线程——终端里打的字由协议看到（codex 自己开的一轮），
// 协议送的消息终端画面上也看得到。
func TestCodexAppServerLiveTerminalSharesThread(t *testing.T) {
	bin := requireCodexLive(t)
	stub := newCodexLiveStub(t)
	ws := codexLiveEnv(t, stub)
	sup, _ := hardeningSup(t)
	ps, cs := codexLiveSession(t, sup, "s-live-share", bin, ws, "")
	codexLiveWaitIdle(t, cs, "新对话空闲")
	// codex 输入框先于终端接上线程画出（启动草稿），只认终端日志里的启动完成标记。
	codexLiveWaitTUIStarted(t)
	codexLiveWaitScreen(t, ps, "终端出现空输入框", func(screen string) bool { return strings.Contains(screen, codexLiveEmptyComposer) })
	before := time.Now()
	if err := ps.WriteInput([]byte("\x1b[200~KITE-LIVE typed in terminal\x1b[201~")); err != nil {
		t.Fatalf("粘贴失败：%v\n%s", err, codexLiveTUIDiag())
	}
	codexLiveWaitScreen(t, ps, "终端输入框里出现刚粘贴的字", func(screen string) bool { return strings.Contains(screen, "KITE-LIVE typed in terminal") }, codexLiveTUIDiag)
	if err := ps.WriteInput([]byte("\r")); err != nil {
		t.Fatalf("回车失败：%v\n%s", err, codexLiveTUIDiag())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !cs.waitFor(ctx, func() bool { return cs.lastNativeAt.After(before) }) {
		t.Fatalf("协议没看到终端里开的那一轮（模型桩收到：%v）：\n%s\n%s", stub.got("KITE-LIVE typed in terminal"), codexLiveScreen(ps), codexLiveTUIDiag())
	}
	codexLiveWaitIdle(t, cs, "终端里开的那一轮结束")
	if !stub.got("KITE-LIVE typed in terminal") {
		t.Fatal("终端里打的字没送到模型")
	}
	codexLiveSend(t, sup, "s-live-share", "dlv-live-share", "KITE-LIVE sent over protocol")
	codexLiveWaitScreen(t, ps, "终端画面出现协议送的那条", func(screen string) bool { return strings.Contains(screen, "KITE-LIVE sent over protocol") })
	codexLiveWaitIdle(t, cs, "这一轮结束")
}

// T17（迁移）：旧方式（独立起 codex 终端、不经 app-server）建的对话，由云鸢续接：thread/resume 接回同一条
// 线程，终端看得到历史，之后照常送达。
func TestCodexAppServerLiveResumesStandaloneConversation(t *testing.T) {
	bin := requireCodexLive(t)
	stub := newCodexLiveStub(t)
	ws := codexLiveEnv(t, stub)
	sup, _ := hardeningSup(t)
	// 旧方式：直接起 codex 终端（--no-daemon，与旧版云鸢起的形态一致），首条消息走启动参数；
	// 新目录不带信任参数会停在「信任此目录？」上，旧方式同样带着。
	oldArgs := append(codexWorkspaceTrustArgs(ws, false), "--no-daemon", "KITE-LIVE old conversation")
	old, err := newTermSession(sup, "s-live-old", ttySpecFor("codex"), bin, oldArgs, ws, nil, 120, 36)
	if err != nil {
		t.Fatal(err)
	}
	oldPS := old.(*ptySession)
	codexLiveViewer(oldPS)
	// 起会话的真实入口在这之后泵输出（sess.Run）；这里直接起终端，要自己泵，否则 codex 写满终端缓冲就停住。
	oldDone := make(chan struct{})
	go func() { defer close(oldDone); old.Run() }()
	deadline := time.Now().Add(60 * time.Second)
	for !stub.got("KITE-LIVE old conversation") && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond) // poll-ok: 等独立终端把首条消息发给模型桩
	}
	if !stub.got("KITE-LIVE old conversation") {
		t.Fatalf("旧方式的对话没起来：\n%s", codexLiveScreen(oldPS))
	}
	threadID := codexLiveRolloutThread(t, os.Getenv("CODEX_HOME"), "KITE-LIVE old conversation")
	time.Sleep(2 * time.Second) // poll-ok: 让独立终端把这一轮写完再关
	_ = old.Close()
	select {
	case <-oldDone:
	case <-time.After(10 * time.Second):
		t.Fatal("旧方式的终端关不掉")
	}
	ps, cs := codexLiveSession(t, sup, "s-live-resume", bin, ws, threadID)
	cs.mu.Lock()
	got := cs.threadID
	cs.mu.Unlock()
	if got != threadID {
		t.Fatalf("续接到了别的线程：%s，应为 %s", got, threadID)
	}
	codexLiveWaitScreen(t, ps, "终端看到旧对话的历史", func(screen string) bool { return strings.Contains(screen, "KITE-LIVE old conversation") })
	codexLiveWaitIdle(t, cs, "续接后空闲")
	codexLiveSend(t, sup, "s-live-resume", "dlv-live-resume", "KITE-LIVE after resume")
	codexLiveWaitIdle(t, cs, "续接后的这一轮结束")
	if !stub.got("KITE-LIVE after resume") {
		t.Fatal("续接后的消息没送到模型")
	}
}

// codexLiveRolloutThread 在 codex 的会话记录里找含这句话的那条线程编号（rollout 首行 session_meta 的 id）。
func codexLiveRolloutThread(t *testing.T, codexHome, text string) string {
	t.Helper()
	var found string
	deadline := time.Now().Add(30 * time.Second)
	for found == "" && time.Now().Before(deadline) {
		_ = filepath.Walk(filepath.Join(codexHome, "sessions"), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".jsonl") || found != "" {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return nil
			}
			defer f.Close()
			scan := bufio.NewScanner(f)
			scan.Buffer(make([]byte, 1<<20), 8<<20)
			id, hit := "", false
			for scan.Scan() {
				line := scan.Text()
				if id == "" {
					var meta struct {
						Type    string `json:"type"`
						Payload struct {
							ID string `json:"id"`
						} `json:"payload"`
					}
					if json.Unmarshal([]byte(line), &meta) == nil && meta.Type == "session_meta" {
						id = meta.Payload.ID
					}
				}
				hit = hit || strings.Contains(line, text)
			}
			if hit && id != "" {
				found = id
			}
			return nil
		})
		if found == "" {
			time.Sleep(200 * time.Millisecond) // poll-ok: 等 codex 把会话记录落盘
		}
	}
	if found == "" {
		t.Fatal("会话记录里找不到旧对话")
	}
	return found
}

// C3：锁定的四种发送方式在真实 codex app-server 上各走一遍，
// 入口都是 daemon 真实的送达（deliverOnce）与终端输入（WriteTermInput）：
//   - 不忙：直接发，这一条单独成一轮；
//   - 忙：握手回 waiting_turn（网页留在对话排队条里），codex 一个字都收不到；轮末再握手放行、送出；
//   - 立即发送：进 codex 自己的排队，这一轮结束后由 codex 发出，补 delivered；
//   - 强制送达：打断当前这一轮，排队里那条随即单独送出。
func TestCodexAppServerLiveSendModes(t *testing.T) {
	bin := requireCodexLive(t)
	stub := newCodexLiveStub(t)
	ws := codexLiveEnv(t, stub)
	sup, sink := hardeningSup(t)
	const sid = "s-live-modes"
	_, cs := codexLiveSession(t, sup, sid, bin, ws, "")
	codexLiveWaitIdle(t, cs, "新对话空闲")
	busy := func(name string) func() {
		t.Helper()
		release := stub.holdSlow()
		t.Cleanup(release)
		codexLiveSend(t, sup, sid, "dlv-slow-"+name, "KITE-LIVE-SLOW "+name)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if !cs.waitFor(ctx, func() bool { return cs.phase == codexPhaseActive && cs.turnID != "" }) {
			t.Fatalf("%s：等不到这一轮开始", name)
		}
		return release
	}
	delivered := func(id string) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			sink.mu.Lock()
			frames := append([]wire.Frame(nil), sink.frames...)
			sink.mu.Unlock()
			for _, f := range frames {
				var d wire.TermDelivered
				if f.Type == wire.TypeTermDelivered && f.Decode(&d) == nil && d.DeliveryID == id && d.Outcome == wire.DeliverDelivered {
					return
				}
			}
			time.Sleep(100 * time.Millisecond) // poll-ok: 回执由真实 codex 的事件触发
		}
		t.Fatalf("%s 没有补 delivered", id)
	}

	// 不忙：直接发。
	codexLiveSend(t, sup, sid, "dlv-idle", "KITE-LIVE idle direct")
	codexLiveWaitIdle(t, cs, "直发那一轮结束")
	if !stub.got("KITE-LIVE idle direct") {
		t.Fatal("直发的消息没到模型")
	}

	// 忙：留在对话排队条，轮末送出。
	release := busy("bar")
	if res := sup.deliverOnce(wire.TermDeliver{SessionID: sid, DeliveryID: "dlv-bar", Text: "KITE-LIVE after turn", Source: "web"}); res.Outcome != wire.DeliverWaiting || res.Reason != wire.WaitTurn {
		t.Fatalf("忙时握手应回 waiting/%s：%+v", wire.WaitTurn, res)
	}
	release()
	codexLiveWaitIdle(t, cs, "慢的那一轮结束")
	if stub.got("KITE-LIVE after turn") {
		t.Fatal("忙时那条不该在轮末前到模型")
	}
	codexLiveSend(t, sup, sid, "dlv-bar", "KITE-LIVE after turn")
	codexLiveWaitIdle(t, cs, "轮末送出的那一轮结束")
	if !stub.got("KITE-LIVE after turn") {
		t.Fatal("轮末送出的消息没到模型")
	}

	// 立即发送：当前轮内收下，以 clientId 回执确认。
	release = busy("now")
	now := wire.TermDeliver{SessionID: sid, DeliveryID: "dlv-now", Text: "KITE-LIVE send now", Source: "web", Generation: "g-now", Join: true, NativeQueue: true, WhenBusy: "interject"}
	if res := sup.deliverOnce(now); res.Outcome != wire.DeliverDelivered {
		t.Fatalf("立即发送应并进当前轮并确认送达：%+v", res)
	}
	release()
	codexLiveWaitIdle(t, cs, "插话这一轮结束")
	if !stub.got("KITE-LIVE send now") {
		t.Fatal("当前轮没有收到立即发送的消息")
	}

	// 强制送达：打断当前这一轮，排队里那条单独送出。
	busy("force")
	force := wire.TermDeliver{SessionID: sid, DeliveryID: "dlv-force", Text: "KITE-LIVE forced", Source: "web", Generation: "g-force"}
	if res := sup.deliverOnce(force); res.Reason != "native_queued" {
		t.Fatalf("先进 codex 排队：%+v", res)
	}
	sup.WriteTermInput(wire.TermInput{SessionID: sid, Intent: wire.TermInputIntentForceQueued}, []byte{0x1b})
	delivered("dlv-force")
	codexLiveWaitIdle(t, cs, "强制送达那一轮结束")
	if !stub.got("KITE-LIVE forced") {
		t.Fatal("强制送达的消息没到模型")
	}
}

// codexLiveBridgeMain：测试二进制被 codex app-server 当作 MCP 桥拉起时，只跑生产的 mcp-stdio 桥。
// 由 codexLiveBridgeScript 写出的包装脚本设标记再 exec 进来（exec 不换 PID，进程树与生产一致）。
func codexLiveBridgeMain() bool {
	if os.Getenv("KITE_CODEX_LIVE_BRIDGE") != "1" || len(os.Args) < 2 || os.Args[1] != "mcp-stdio" {
		return false
	}
	os.Exit(runMCPStdio(os.Args[2:]))
	return true
}

// codexLiveBridgeScript 写一个包装脚本当 daemon 可执行文件交给注入器：codex 按生产注入的配置拉起它，
// 它 exec 回测试二进制里的生产桥。
func codexLiveBridgeScript(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "kite-daemon")
	body := fmt.Sprintf("#!/bin/sh\nKITE_CODEX_LIVE_BRIDGE=1 exec '%s' \"$@\"\n", strings.ReplaceAll(self, "'", `'\''`))
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return script
}

// codex 对话的 MCP 桥由 app-server 拉起：带这个对话密钥的桥要能绑定会话身份（拿到云鸢工具），
// 而同一把密钥从对话进程树外出示、或出示错密钥，仍一律拒绝。
func TestCodexAppServerLiveBridgeBindsSessionIdentity(t *testing.T) {
	bin := requireCodexLive(t)
	if !mcpPeerCredSupported {
		t.Skip("这个平台不核对 MCP 对端进程树")
	}
	stub := newCodexLiveStub(t)
	ws := codexLiveEnv(t, stub)
	sup, _ := hardeningSup(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	core, logs := observer.New(zap.DebugLevel)
	ep, err := startMCPEndpoint(ctx, &mockDelegate{}, zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	sup.SetMCPEndpoint(ep.socketPath, codexLiveBridgeScript(t))
	sup.SetMCPIdentities(ep.identities)
	const sid = "s-live-mcp-identity"
	_, cs := codexLiveSession(t, sup, sid, bin, ws, "")
	codexLiveWaitIdle(t, cs, "新对话空闲")

	bound := func() bool {
		for _, e := range logs.FilterMessage("MCP 连接已绑定会话").All() {
			if e.ContextMap()["session"] == sid {
				return true
			}
		}
		return false
	}
	deadline := time.Now().Add(60 * time.Second)
	for !bound() && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond) // poll-ok: 桥由 codex 自己拉起，绑定结果只有日志可观察
	}
	if !bound() {
		t.Fatalf("app-server 拉起的桥没能绑定会话身份；拒绝记录 %d 条", logs.FilterMessage("拒绝绑定 MCP 连接的会话身份").Len())
	}

	// 测试进程本身在对话进程树外：拿着对的密钥也不行；错密钥更不行。
	key := ""
	for _, kv := range cs.launch.Env {
		if v, ok := strings.CutPrefix(kv, mcpSessionKeyEnv+"="); ok {
			key = v
		}
	}
	if key == "" {
		t.Fatal("app-server 环境里没有会话密钥")
	}
	for name, k := range map[string]string{"树外进程出示正确密钥": key, "错密钥": key + "x"} {
		c, err := net.Dial("unix", ep.socketPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte(helloLine(sid, k))); err != nil {
			t.Fatal(err)
		}
		reply, _ := readMCPReply(t, c)
		_ = c.Close()
		if !strings.Contains(reply, mcpIdentityRejection) {
			t.Fatalf("%s：应被拒绝，实际回复 %q", name, reply)
		}
	}
}
