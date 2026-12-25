package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/lib/filetransport"
	"github.com/lumenlanai/kite/wire"
)

// 宿主上与本机智能体打交道的那部分（daemonext.DaemonHost）：一次性非交互调用、Codex 账号 / 额度、
// 生图 app-server、文件传输与智能体事实。一律复用核心现成的按家分派表与探针，不另起写法。

func (h daemonPluginHost) AgentAllowedLocally(vendor string) bool {
	return h.l.cfg != nil && h.l.cfg.AgentAllowedLocally(vendor)
}

func (h daemonPluginHost) WithAgents(fn func(agents []wire.AgentInfo)) {
	h.l.mu.Lock()
	defer h.l.mu.Unlock()
	// Readers can retain the previous snapshot while the extension updates this copy.
	agents := append([]wire.AgentInfo(nil), h.l.agents...)
	fn(agents)
	h.l.agents = agents
}

func (h daemonPluginHost) BeginRemoteWork(summary string) (string, context.Context) {
	return h.l.beginRemoteWork(summary)
}

func (h daemonPluginHost) EndRemoteWork(id string) { h.l.endRemoteWork(id) }

func (h daemonPluginHost) CancelRemoteAgent(id string) { h.l.cancelRemoteAgent(id) }

func (h daemonPluginHost) Transfer(req *http.Request) (*http.Response, error) {
	client := *h.l.xferClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := h.l.fileContext(req.Context())
	resp, e := filetransport.Do(&client, req.WithContext(ctx), wire.FileTransferIdleTimeout)
	if e != nil {
		cancel()
		return nil, e
	}
	resp.Body = &fileResponseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func (h daemonPluginHost) AuthorizeRelay(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+h.l.cfg.Token)
}

func (h daemonPluginHost) SaveJSON(path string, v any) error { return runtimeAtomicJSON(path, v) }

// RunHeadless 是创作者运行的一次性调用：workspace-write 放行档，argv / 放行 / 工作目录 / 流式输出
// 都取自按家分派表，OpenCode 另按判定走 --standalone 与启动闸。
func (h daemonPluginHost) RunHeadless(ctx context.Context, call daemonext.HeadlessCall) bool {
	vendor := call.Vendor
	base, ok := remoteAgentArgv(vendor, call.Prompt)
	if !ok {
		return false
	}
	permission, extraEnv, ok := headlessPermissionArgs(vendor, headlessPermissionWorkspaceWrite)
	if !ok {
		return false
	}
	// 准备失败不挡运行：受管标记随之不成立，照旧用电脑上自己装的那份。
	_ = prepareManagedLaunch(ctx, vendor)
	spec := h.l.cfg.AgentSpecFor(vendor)
	// 受管的那份在这里解析一次：版本判定和下面的启动用同一个程序路径。
	var managed *managedCmd
	programBin := spec.Bin
	if isManagedAgentVendor(vendor) {
		m, err := managedRuntimeCommand(ctx, vendor)
		if err != nil {
			return false
		}
		defer func() { _ = m.closeResolutionLock() }()
		managed, programBin = m, m.launch.Exe
	}
	var features headlessFeatures = noHeadlessFeatures{}
	if usesHeadlessFeatures(vendor) {
		f, found := agentRows[vendor].headless.features(ctx, programBin)
		if !found || f.refused() {
			return false
		}
		features = f
	}
	workdir, _ := headlessWorkdirArgs(vendor, call.Dir)
	if features.ownWorkdir() {
		workdir = nil // OpenCode 2.x uses cmd.Dir; it has no --dir flag.
	}
	args, _, ok := assembleHeadlessArgv(vendor, base, headlessArgvParts{permission: permission, workdir: workdir})
	if !ok {
		return false
	}
	if streamed, ok := headlessStreamArgs(vendor, args); ok {
		args = streamed
	}
	if usesHeadlessFeatures(vendor) {
		args, ok = features.wrapArgv(args)
		if !ok {
			return false
		}
	}
	if features.waitStart(ctx) != nil {
		return false
	}
	args = append(args, spec.ExtraArgs...)
	var cmd *exec.Cmd
	if managed != nil {
		cmd = managed.Cmd
		cmd.Args = append(cmd.Args, args...)
	} else {
		cmd = agentExecCmd(ctx, spec.Bin, args)
	}
	cmd.Dir = call.Dir
	cmd.Env = envWithPWD(append(withoutDeerlightTaskEnv(os.Environ()), extraEnv...), call.Dir)
	onLine := call.OnLine
	if row, known := rowFor(vendor); call.OnPhase != nil && known && row.headless != nil && row.headless.phaseShape != "" {
		tracker := headlessPhaseTracker{shape: row.headless.phaseShape, report: call.OnPhase}
		onLine = func(line string) {
			if call.OnLine != nil {
				call.OnLine(line)
			}
			tracker.read(line)
		}
	}
	done := runCappedProcessStreaming(ctx, cmd, call.Timeout, onLine, managed)
	return done.startErr == nil && done.exitCode == 0
}

const (
	headlessPhaseClaude wire.AgentPhaseShape = "claude_stream"
	headlessPhaseCodex  wire.AgentPhaseShape = "codex_events"
)

type headlessPhaseTracker struct {
	shape    wire.AgentPhaseShape
	report   func(string)
	thinking bool
	writing  bool
}

func (t *headlessPhaseTracker) read(line string) {
	phase := headlessPhaseOfLine(t.shape, line)
	if phase == "" {
		return
	}
	if !t.thinking {
		t.thinking = true
		t.report("thinking")
	}
	if phase == "writing" && !t.writing {
		t.writing = true
		t.report("writing")
	}
}

func headlessPhaseOfLine(shape wire.AgentPhaseShape, line string) string {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
		Message struct {
			Content []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal([]byte(line), &event) != nil {
		return ""
	}
	switch shape {
	case headlessPhaseClaude:
		if event.Type != "assistant" {
			return ""
		}
		for _, item := range event.Message.Content {
			if item.Type == "tool_use" && (item.Name == "Write" || item.Name == "Edit") {
				return "writing"
			}
		}
		return "thinking"
	case headlessPhaseCodex:
		if event.Type == "turn.started" {
			return "thinking"
		}
		if event.Type == "item.started" && event.Item.Type == "file_change" {
			return "writing"
		}
	}
	return ""
}

func (h daemonPluginHost) CodexHome() string { return codexHomeDir(userHome()) }

// agentRPC 把 app-server 的 stdio 面包成按行 JSON-RPC 会话，收发写法与额度探针同一份。
type agentRPC struct{ quotaTransport }

func (r agentRPC) Request(id int64, method string, params any) error {
	return sendQuotaRPC(r.quotaTransport, id, method, params)
}

func (r agentRPC) Notify(method string, params any) error {
	return sendQuotaRPCNotification(r.quotaTransport, method, params)
}
