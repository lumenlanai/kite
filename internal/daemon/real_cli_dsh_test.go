package daemon

// P5g: opt-in, paid integration gate. A disabled gate returns without Skip so
// ordinary package tests remain offline; only KITE_REAL_CLI_TEST=1 is evidence.
// Missing prerequisites in an enabled gate are failures. No credential files
// are read: every DSH process gets a fresh HOME/DSH_HOME and an explicit env.
import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

const dshRealTimeout = 2 * time.Minute

func dshRealEnabled(t *testing.T, key bool) bool {
	t.Helper()
	if os.Getenv("KITE_REAL_CLI_TEST") != "1" {
		t.Log("DSH real gate disabled; not acceptance evidence")
		return false
	}
	if runtime.GOOS != "linux" {
		t.Fatal("P5g real gate requires Ubuntu/Linux")
	}
	if key && strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")) == "" {
		t.Fatal("DEEPSEEK_API_KEY missing: inject with kite-daemon secret run; never read credential files")
	}
	return true
}

func dshRealBin(t *testing.T) (string, *dshManager) {
	t.Helper()
	lock, err := agents.DSH()
	if err != nil {
		t.Fatal(err)
	}
	root := strings.TrimSpace(os.Getenv(dshAgentsDirEnv))
	m := newManagedDSHManager(root, lock)
	if override := strings.TrimSpace(os.Getenv(dshBinEnv)); override != "" {
		r, ok := m.override(override)
		if !ok {
			t.Fatal("KITE_DSH_BIN must be an absolute usable executable")
		}
		t.Logf("DSH version=%s machine=%s source=override", lock.Version, dshRealMachine())
		return r.Path, m
	}
	if root == "" {
		t.Fatal("设置 KITE_DAEMON_AGENTS_DIR（任务目录）以安装锁定版本；或用 KITE_DSH_BIN 指定")
	}
	if !filepath.IsAbs(root) {
		t.Fatal("KITE_DAEMON_AGENTS_DIR must be an absolute task directory")
	}
	// 走产品唯一的安装路径（锁定的 Node + bundle 配对），再给配对写一个只在任务目录里的启动脚本：
	// 门里的用例要一个可直接执行的路径，产品启动则是「Node 绝对路径 + 入口」。
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	if err := m.runtime.install(ctx, "", "user", false); err != nil {
		t.Fatalf("locked DSH install failed: %v", err)
	}
	record, _, ok, err := m.runtime.selected(true)
	if err != nil || !ok {
		t.Fatal("locked DSH installation has no usable runtime pair")
	}
	bin := filepath.Join(filepath.Dir(root), "dsh-real-launcher")
	script := fmt.Sprintf("#!/bin/sh\nexec '%s' '%s' \"$@\"\n", runtimeNodeExe(record.NodeDir, runtime.GOOS), runtimeDSHEntry(record.DSHDir))
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Logf("DSH version=%s machine=%s source=locked", lock.Version, dshRealMachine())
	return bin, m
}

func dshRealMachine() string { h, _ := os.Hostname(); return h }

// Keep only public executable lookup settings and the inference value explicitly
// delivered to this process. Inherited application/agent credentials are excluded.
func dshRealEnv(home, permission string) []string {
	env := []string{"HOME=" + home, "DSH_HOME=" + filepath.Join(home, "dsh"), "XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "XDG_DATA_HOME=" + filepath.Join(home, "data"), "DSH_PERMISSION_MODE=" + permission, "TMPDIR=" + filepath.Join(home, "tmp")}
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "SYSTEMROOT", "DEEPSEEK_API_KEY"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// dshRealWire observes real traffic in memory without storing raw frames. It
// retains only RPC method names, config/capability results, and timing. In
// particular session/new parameters (which can contain MCP env) are never kept.
type dshRealWire struct {
	mu                        sync.Mutex
	methods                   map[string]string
	calls                     map[string]int
	results                   map[string]json.RawMessage
	firstText, promptResponse time.Time
	promptStop                string
	permissionReplies         []string
	activeToolHook            func()
	// trail 只给失败诊断用：工具调用标题、状态与结果开头、模型回复开头（合成用例内容，不含凭据）。
	trail []string
}

func newDSHRealWire() *dshRealWire {
	return &dshRealWire{methods: map[string]string{}, calls: map[string]int{}, results: map[string]json.RawMessage{}}
}
func (w *dshRealWire) observe(line []byte, outbound bool) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result json.RawMessage `json:"result"`
		Error  *acp.Error      `json:"error"`
	}
	if json.Unmarshal(line, &m) != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if outbound {
		if m.Method != "" {
			w.calls[m.Method]++
			w.methods[string(m.ID)] = m.Method
			if m.Method == "session/prompt" {
				w.firstText = time.Time{}
				w.promptResponse = time.Time{}
				w.promptStop = ""
			}
		} else if len(m.Result) > 0 {
			var r struct {
				Outcome struct {
					Outcome  string `json:"outcome"`
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(m.Result, &r)
			if r.Outcome.Outcome != "" {
				w.permissionReplies = append(w.permissionReplies, r.Outcome.Outcome+":"+r.Outcome.OptionID)
			}
		}
	} else if m.Method != "" && m.Method != "session/update" {
		// DSH 主动发来的请求（权限、文件…）：只记方法名，看这一轮是不是在等我们答复。
		w.addTrail("request", m.Method)
	} else if m.Method == "session/update" {
		var p struct {
			Update struct {
				SessionUpdate string          `json:"sessionUpdate"`
				Title         string          `json:"title"`
				Content       json.RawMessage `json:"content"`
			} `json:"update"`
		}
		_ = json.Unmarshal(m.Params, &p)
		if p.Update.SessionUpdate == "agent_message_chunk" {
			var content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(p.Update.Content, &content) == nil && content.Type == "text" && content.Text != "" {
				if w.firstText.IsZero() {
					w.firstText = time.Now()
				}
				w.addTrail("text", content.Text)
			}
		}
		if p.Update.SessionUpdate == "tool_call_update" {
			var u struct {
				Update struct {
					Status  string          `json:"status"`
					Content json.RawMessage `json:"content"`
				} `json:"update"`
			}
			_ = json.Unmarshal(m.Params, &u)
			w.addTrail("update:"+u.Update.Status, string(u.Update.Content))
		}
		if p.Update.SessionUpdate == "tool_call" {
			w.calls["native/tool_call"]++
			w.addTrail("call", p.Update.Title)
			if p.Update.Title == "list_mcp_resources" || p.Update.Title == "list_mcp_resource_templates" {
				w.calls["native/"+p.Update.Title]++
			}
			if w.activeToolHook != nil {
				w.activeToolHook()
				w.activeToolHook = nil
			}
		}
	} else if m.Method == "" {
		method := w.methods[string(m.ID)]
		switch method {
		case "initialize", "session/new", "session/resume", "session/set_config_option":
			w.results[method] = append(json.RawMessage(nil), m.Result...)
		case "session/prompt":
			w.promptResponse = time.Now()
			var r struct {
				StopReason string `json:"stopReason"`
			}
			_ = json.Unmarshal(m.Result, &r)
			w.promptStop = r.StopReason
		}
	}
}

type dshRealWriter struct {
	io.WriteCloser
	wire *dshRealWire
}

func (w *dshRealWriter) Write(b []byte) (int, error) {
	w.wire.observe(b, true)
	return w.WriteCloser.Write(b)
}

// Tee at line boundaries, before ACP consumes each line. This lets a response
// timestamp be compared with the first actual update (not a test's poll time).
type dshRealReader struct {
	r       *bufio.Reader
	pending []byte
	wire    *dshRealWire
}

func (r *dshRealReader) Read(b []byte) (int, error) {
	if len(r.pending) == 0 {
		line, err := r.r.ReadBytes('\n')
		if len(line) == 0 {
			return 0, err
		}
		if os.Getenv("KITE_DSH_TEST_BREAK") == "handshake" {
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				if result, ok := msg["result"].(map[string]any); ok {
					if caps, ok := result["agentCapabilities"].(map[string]any); ok {
						if sessions, ok := caps["sessionCapabilities"].(map[string]any); ok {
							delete(sessions, "resume")
							line, _ = json.Marshal(msg)
							line = append(line, '\n')
						}
					}
				}
			}
		}
		if os.Getenv("KITE_DSH_TEST_BREAK") == "cancel" {
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				if result, ok := msg["result"].(map[string]any); ok && result["stopReason"] == "cancelled" {
					result["stopReason"] = "end_turn"
					line, _ = json.Marshal(msg)
					line = append(line, '\n')
				}
			}
		}
		r.wire.observe(line, false)
		r.pending = line
	}
	n := copy(b, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

type dshRealRig struct {
	t                                *testing.T
	ctx                              context.Context
	cancel                           context.CancelFunc
	s                                *acpSession
	wire                             *dshRealWire
	cmd                              *exec.Cmd
	home, workspace, ledger, records string
	lastFact                         int64
	history                          []dshHistoryFact
	permissions                      <-chan wire.PermissionRequest
	answerPermission                 func(wire.PermissionRequest)
}

func dshRealDirs(t *testing.T) (string, string, string, string) {
	t.Helper()
	root := t.TempDir()
	home, work, ledger, records := filepath.Join(root, "home"), filepath.Join(root, "work"), filepath.Join(root, "ledger"), filepath.Join(root, "records")
	for _, dir := range []string{home, filepath.Join(home, "tmp"), work, ledger, records, filepath.Join(root, "protected")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return home, work, ledger, records
}

func startDSHReal(t *testing.T, home, workspace, ledger, records, resumeID, permission string, servers any, setup ...func(*dshRealRig)) *dshRealRig {
	t.Helper()
	bin, _ := dshRealBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	args := []string{"--profile", "acp"}
	if observer := os.Getenv("KITE_DSH_TEST_MCP_OBSERVER"); servers != nil && observer != "" {
		output := os.Getenv("KITE_DSH_TEST_MCP_OBSERVER_OUTPUT")
		if !filepath.IsAbs(observer) || !filepath.IsAbs(output) {
			t.Fatal("MCP observer and counter output must be absolute task paths")
		}
		args = append([]string{bin, output}, args...)
		bin = observer
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = workspace
	cmd.Env = dshRealEnv(home, permission)
	setProcGroup(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	// Do not dump third-party stderr: it may contain secrets or configuration.
	cmd.Stderr = io.Discard
	w := newDSHRealWire()
	s := newACPSession(dshOptions{SessionID: "s_p5g", Workspace: workspace, Agent: "deepseek", Cmd: cmd, LedgerDir: ledger, RecordsDir: records, MCPServers: servers, HandshakeTimeout: 30 * time.Second})
	s.peer = acp.NewPeer(&dshRealWriter{in, w}, &dshRealReader{r: bufio.NewReader(out), wire: w}, s.handleRequest, s.handleNotification)
	r := &dshRealRig{t: t, ctx: ctx, cancel: cancel, s: s, wire: w, cmd: cmd, home: home, workspace: workspace, ledger: ledger, records: records}
	t.Cleanup(func() {
		_ = s.Close()
		cancel()
	})
	if resumeID != "" {
		_, native, err := s.restore()
		if err != nil || native != resumeID {
			t.Fatalf("restore native identity: match=%v err=%v", native == resumeID, err)
		}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, prepare := range setup {
		prepare(r)
	}
	go func() { _ = cmd.Wait(); s.markProcessDone(); s.onProcessExit(nil) }()
	go func() { _ = s.peer.Serve(ctx) }()
	if os.Getenv("KITE_DSH_TEST_BREAK") == "resume" {
		resumeID = ""
	}
	if err := s.handshake(ctx, resumeID); err != nil {
		t.Fatalf("real ACP handshake failed (%T); inspect isolated runtime, no raw output logged", err)
	}
	model := os.Getenv("KITE_REAL_CLI_DSH_MODEL")
	if model == "" {
		model = `["deepseek-official","deepseek-flash"]`
	}
	effort := os.Getenv("KITE_REAL_CLI_DSH_EFFORT")
	if effort == "" {
		effort = "off"
	}
	r.configure(model, effort)
	r.history = testDSHHistory(s)
	if len(r.history) > 0 {
		r.lastFact = r.history[len(r.history)-1].Seq
	}
	return r
}

func newDSHReal(t *testing.T, permission string) *dshRealRig {
	t.Helper()
	h, w, l, r := dshRealDirs(t)
	return startDSHReal(t, h, w, l, r, "", permission, nil)
}
func (r *dshRealRig) result(method string) json.RawMessage {
	r.wire.mu.Lock()
	defer r.wire.mu.Unlock()
	return append(json.RawMessage(nil), r.wire.results[method]...)
}

// Config choices come from the real native reply; grouped options and default
// placeholders must not be mistaken for selectable non-default values.
type dshRealChoice struct {
	Value   string          `json:"value"`
	Options []dshRealChoice `json:"options"`
}
type dshRealOption struct {
	ID       string          `json:"id"`
	Category string          `json:"category"`
	Current  string          `json:"currentValue"`
	Options  []dshRealChoice `json:"options"`
}

func dshRealValues(choices []dshRealChoice) []string {
	var out []string
	for _, c := range choices {
		if c.Value != "" {
			out = append(out, c.Value)
		}
		out = append(out, dshRealValues(c.Options)...)
	}
	return out
}
func (r *dshRealRig) options() []dshRealOption {
	r.t.Helper()
	var v struct {
		ConfigOptions []dshRealOption `json:"configOptions"`
	}
	raw := r.result("session/set_config_option")
	if len(raw) == 0 {
		raw = r.result("session/new")
	}
	if json.Unmarshal(raw, &v) != nil || len(v.ConfigOptions) == 0 {
		r.t.Fatal("real session/new returned no config options (P1b prerequisite)")
	}
	return v.ConfigOptions
}
func (r *dshRealRig) refreshOptions() {
	r.t.Helper()
	if err := r.s.Clear(); err != nil {
		r.t.Fatalf("second session/new for native model catalog failed: %T", err)
	}
}
func (r *dshRealRig) selectNonDefault(category string, excluded ...string) (string, string) {
	r.t.Helper()
	for _, o := range r.options() {
		if o.Category != category && o.ID != category {
			continue
		}
		for _, value := range dshRealValues(o.Options) {
			reject := value == o.Current || strings.Contains(strings.ToLower(value), "default")
			for _, x := range excluded {
				reject = reject || x == value
			}
			if !reject {
				return o.ID, value
			}
		}
	}
	r.t.Fatalf("no real non-default %s choice; P1b/model availability prerequisite missing", category)
	return "", ""
}
func dshRealRequestMatches(ctx context.Context, path, native, provider, model, effort string) bool {
	var b []byte
	if strings.HasSuffix(path, ".zstd") {
		cmd := exec.CommandContext(ctx, "zstd", "-dc", "--", path)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		cmd.Stderr = io.Discard
		b, _ = cmd.Output()
	} else {
		b, _ = os.ReadFile(path)
	}
	scan := bufio.NewScanner(strings.NewReader(string(b)))
	scan.Buffer(make([]byte, 64*1024), 8<<20)
	if !scan.Scan() {
		return false
	}
	var header struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(scan.Bytes(), &header) != nil || header.ID != native {
		return false
	}
	var latest struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
		Effort   any    `json:"reasoningEffort"`
	}
	found := false
	for scan.Scan() {
		var event struct {
			Type string `json:"type"`
			Data struct {
				Header struct {
					Config json.RawMessage `json:"config"`
				} `json:"header"`
			} `json:"data"`
		}
		if json.Unmarshal(scan.Bytes(), &event) == nil && event.Type == "request/header" {
			latest.Provider = ""
			latest.Model = ""
			latest.Effort = nil
			found = json.Unmarshal(event.Data.Header.Config, &latest) == nil
		}
	}
	return found && latest.Provider == provider && latest.Model == model && fmt.Sprint(latest.Effort) == effort
}

func (r *dshRealRig) finish(id string) string {
	r.t.Helper()
	timer := time.NewTimer(dshRealTimeout)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		r.s.mu.Lock()
		_, entry := r.s.led.entry(id)
		terminal := entry != nil && entry.Outcome != ""
		good := entry != nil && entry.Outcome == wire.DeliverDelivered
		outcome, reason := "", ""
		if entry != nil {
			outcome, reason = entry.Outcome, entry.Reason
		}
		r.s.mu.Unlock()
		if terminal {
			if !good {
				// 带上结局与原因：只说「没送达」分不清是受理、组块还是 DSH 拒的。
				r.t.Fatalf("real prompt did not reach confirmed delivered terminal state: outcome=%s reason=%s", outcome, reason)
			}
			var text strings.Builder
			turn := ""
			for _, fact := range testDSHHistory(r.s) {
				if fact.Seq > r.lastFact {
					r.lastFact = fact.Seq
				}
				if fact.Kind == dshHistoryUser && fact.ProjectionID == "user:"+id {
					turn = fact.TurnID
				}
				if turn != "" && fact.TurnID == turn && fact.Kind == dshHistoryText {
					text.WriteString(fact.Text)
				}
			}
			return text.String()
		}
		select {
		case request := <-r.permissions:
			r.answerPermission(request)
		case <-tick.C:
		case <-timer.C:
			r.t.Fatal("real DSH timed out waiting for delivered terminal state")
		case <-r.ctx.Done():
			r.t.Fatal("real DSH process deadline exceeded")
		}
	}
}

func (r *dshRealRig) count(method string) int {
	r.wire.mu.Lock()
	defer r.wire.mu.Unlock()
	return r.wire.calls[method]
}

func (r *dshRealRig) nextWait(kind string) dshWaitView {
	r.t.Helper()
	timer := time.NewTimer(dshRealTimeout)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, w := range testDSHWaitViews(r.s) {
			if w.Kind == kind {
				return w
			}
		}
		select {
		case <-tick.C:
		case <-timer.C:
			// 带上这一程的调用计数（只有方法名与次数，不含内容），以及此刻还开着的等待项：
			// 分得清是 MCP 没接上、工具没被调，还是调了却没变成等待项。
			r.wire.mu.Lock()
			calls := fmt.Sprint(r.wire.calls)
			trail := strings.Join(r.wire.trail, "\n  ")
			stop := r.wire.promptStop
			r.wire.mu.Unlock()
			var open []string
			for _, w := range testDSHWaitViews(r.s) {
				open = append(open, w.Kind)
			}
			r.t.Fatalf("native waiting item %q timed out; calls=%s open=%v stop=%q\n  %s", kind, calls, open, stop, trail)
		case <-r.ctx.Done():
			r.t.Fatal("real DSH process deadline exceeded")
		}
	}
}

func (r *dshRealRig) submit(text string) string {
	r.t.Helper()
	if os.Getenv("KITE_DSH_TEST_BREAK") == "prompt" {
		text = "Do not use tools. Reply exactly P5G_FAULTED."
	}
	id, err := r.s.Submit(text, nil)
	if err != nil {
		r.t.Fatalf("Submit failed: %T", err)
	}
	return id
}

// addTrail 记一条失败诊断：相邻的回复片段并成一条，每条截到 240 字节，总数封顶。
func (w *dshRealWire) addTrail(kind, text string) {
	if n := len(w.trail); n > 0 && kind == "text" && strings.HasPrefix(w.trail[n-1], "text: ") {
		if len(w.trail[n-1]) < 240 {
			w.trail[n-1] += text
		}
		return
	}
	if len(text) > 240 {
		text = text[:240]
	}
	if len(w.trail) < 40 {
		w.trail = append(w.trail, kind+": "+text)
	}
}
