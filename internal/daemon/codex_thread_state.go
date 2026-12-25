package daemon

// codex_thread_state.go —— codex 对话的单一忙闲来源（规格 YN）。
//
// codexProtoSession 只由 app-server 的协议事件改写：不读屏、不读 rollout。relay 的 phase、网页的
// 「正在工作 / 等你确认」、daemon 的送达决策都从这里派生：
//   - turn/started   → 原生开轮（按 turnId 判重，不比时间）或吸收 relay 已开的那一轮；
//   - thread/status/changed.activeFlags → session.blocked（等你确认）；
//   - turn/completed → 与 notify 钩子同形的完成记录，进同一条仲裁管道发 turn.done；
//   - item/completed{userMessage.clientId} → 送达回执（clientId 就是送达编号）。
//
// 锁与协程：读协程只改内存状态、唤醒等待者，不碰账本与上行；结算、上报交给 effects 顺序执行。
// 送达入口持有 ptySession.deliveryMu 等协议回包，读协程若也去拿那把锁就会互相卡死。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

type codexPhase int

const (
	codexPhaseStarting codexPhase = iota
	codexPhaseIdle
	codexPhaseActive
	codexPhaseDisconnected
	codexPhaseClosed
)

func (p codexPhase) String() string {
	switch p {
	case codexPhaseStarting:
		return "starting"
	case codexPhaseIdle:
		return "idle"
	case codexPhaseActive:
		return "active"
	case codexPhaseDisconnected:
		return "disconnected"
	default:
		return "closed"
	}
}

const (
	codexSeenLimit          = 512
	codexBlockedDetailWait  = 400 * time.Millisecond
	codexRestartLimit       = 3
	codexRestartBaseBackoff = time.Second
)

// codexThreadParams 是建线程 / 续接线程时交给 codex 的权限与模型设置（线程级，终端 --remote 不接受这些参数）。
type codexThreadParams struct {
	Cwd               string
	ApprovalPolicy    string
	Sandbox           string
	ApprovalsReviewer string
	Model             string
	Config            map[string]any
}

func (t codexThreadParams) fields() map[string]any {
	out := map[string]any{}
	if t.Cwd != "" {
		out["cwd"] = t.Cwd
	}
	if t.ApprovalPolicy != "" {
		out["approvalPolicy"] = t.ApprovalPolicy
	}
	if t.Sandbox != "" {
		out["sandbox"] = t.Sandbox
	}
	if t.ApprovalsReviewer != "" {
		out["approvalsReviewer"] = t.ApprovalsReviewer
	}
	if t.Model != "" {
		out["model"] = t.Model
	}
	if len(t.Config) > 0 {
		out["config"] = t.Config
	}
	return out
}

// codexQueued 是一条进了 codex 自己排队（thread/queue/add）、还没被 codex 取走的云鸢送达。
type codexQueued struct {
	submissionID string
	generation   string
}

// codexPendingRequest 是一个还没被处理的服务端请求（授权、提问）。id 原样留着，网页作答时用它回包；
// serverRequest/resolved（不论是哪边答的）到了就删。
type codexPendingRequest struct {
	method string
	tool   string
	detail string
	conv   *convSignal
	id     json.RawMessage
	seq    uint64
	itemID string
	params json.RawMessage
	// answered：网页那份作答已经写出去了，等 resolved。期间不再接受第二份。
	answered bool
}

type codexProtoSession struct {
	sup       *ProcSupervisor
	sessionID string
	launch    codexAppServerLaunch
	params    codexThreadParams // 持 mu 读写：换模型成功后改成读回的设置
	log       *zap.Logger

	mu          sync.Mutex
	proc        *codexAppServerProc
	threadID    string
	phase       codexPhase
	turnID      string
	flags       []string
	blockedTool string
	// submitting：daemon 已发出 turn/start、还没收到对应的 turn/started。期间按忙处理（规格）。
	submitting int
	lastAgent  string
	title      codexTitleGen
	autoTitle  bool
	// lastNativeAt：最近一次不是云鸢发起的开轮（终端里打字、codex 排队自己开的）。
	lastNativeAt time.Time
	// lastTurnEnd：最近一次 turn/completed 的轮编号与结局（completed / interrupted / failed）。
	lastTurnEnd, lastTurnStatus string
	seen                        map[string]string // clientId → 出现在哪一轮
	seenOrder                   []string
	queued                      map[string]codexQueued
	requests                    map[string]codexPendingRequest
	requestSeq                  uint64
	// settings 是最近一次 thread/settings/updated 的模型与思考深度（切模型的读回）。
	settings      codexThreadSettings
	settingsCount uint64
	queueAPI      int8 // 0 未探测 / 1 可用 / -1 这台 codex 不支持
	changed       chan struct{}
	ps            *ptySession
	closed        bool
	restarts      int

	effects chan func()
	done    chan struct{}
	// forceStopContext 隔离等待截止时间；生产固定五秒，测试可在协议已确认打断后推进截止事件。
	forceStopContext func(context.Context) (context.Context, context.CancelFunc)
	// spawn 起 app-server 并完成握手；起会话与断线重起共用。测试换成回放用的 app-server。
	spawn func(ctx context.Context) (*codexAppServerProc, error)
}

func newCodexProtoSession(sup *ProcSupervisor, sessionID string, launch codexAppServerLaunch, params codexThreadParams, autoTitle bool) *codexProtoSession {
	log := zap.NewNop()
	if sup != nil && sup.log != nil {
		log = sup.log.With(zap.String("session", sessionID))
	}
	s := &codexProtoSession{
		sup: sup, sessionID: sessionID, launch: launch, params: params, log: log, autoTitle: autoTitle,
		phase: codexPhaseStarting, seen: map[string]string{}, queued: map[string]codexQueued{},
		requests: map[string]codexPendingRequest{}, changed: make(chan struct{}),
		effects: make(chan func(), 256), done: make(chan struct{}),
		forceStopContext: func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, codexForceStopWait)
		},
	}
	s.spawn = func(ctx context.Context) (*codexAppServerProc, error) {
		return startCodexAppServer(ctx, s.launch, s.onNotify, s.onRequest)
	}
	return s
}

// broadcastLocked 唤醒所有在等状态变化的调用方。调用方持 s.mu。
func (s *codexProtoSession) broadcastLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// waitFor 等到 pred 成立（持锁判定）、ctx 到期或会话关闭。返回 pred 是否成立。
func (s *codexProtoSession) waitFor(ctx context.Context, pred func() bool) bool {
	for {
		s.mu.Lock()
		if pred() {
			s.mu.Unlock()
			return true
		}
		if s.closed {
			s.mu.Unlock()
			return false
		}
		ch := s.changed
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// idle：线程空闲、没有在途的开轮请求。
func (s *codexProtoSession) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase == codexPhaseIdle && s.submitting == 0
}

// busyLocked：在一轮里，或 daemon 刚发出 turn/start 还没开轮。调用方持 s.mu。
// waiting：线程此刻是否在等用户（批准或回答问题），只按协议的 activeFlags。
func (s *codexProtoSession) waiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blockedTool != ""
}

func (s *codexProtoSession) busyLocked() bool {
	return s.phase == codexPhaseActive || s.submitting > 0
}

func (s *codexProtoSession) rpcLocked() *codexRPC {
	if s.proc == nil {
		return nil
	}
	return s.proc.rpc
}

func (s *codexProtoSession) serverVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc == nil {
		return ""
	}
	return s.proc.version
}

func (s *codexProtoSession) call(ctx context.Context, method string, params, out any) error {
	s.mu.Lock()
	rpc := s.rpcLocked()
	s.mu.Unlock()
	if rpc == nil {
		return errCodexRequestNotSent
	}
	ctx, cancel := context.WithTimeout(ctx, codexAppServerCallTimeout)
	defer cancel()
	return rpc.call(ctx, method, params, out)
}

// start 起 app-server，建线程（resumeID 为空）或续接已有线程，返回线程编号。
func (s *codexProtoSession) start(ctx context.Context, resumeID, name string) (string, error) {
	proc, err := s.spawn(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.proc = proc
	s.mu.Unlock()
	if s.launch.VersionUnverified {
		if version := s.serverVersion(); version == "" {
			s.log.Warn("codex 握手版本也读不出，放行")
		} else if !codexVersionSupportsAppServer(version) {
			s.log.Warn("codex 握手版本过低", zap.String("version", version))
			proc.kill()
			return "", &codexUpgradeError{Version: version}
		}
	}
	threadID, status, err := s.openThread(ctx, resumeID, name)
	if err != nil {
		proc.kill()
		return "", err
	}
	s.mu.Lock()
	s.threadID = threadID
	s.applyStatusLocked(status)
	s.mu.Unlock()
	s.probeQueue(ctx)
	return threadID, nil
}

type codexThreadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags"`
}

type codexThreadInfo struct {
	ID     string            `json:"id"`
	Status codexThreadStatus `json:"status"`
}

// codexPermissionFields 是启动 / 续接响应与 thread/settings/updated 里的审批与沙箱设置。
type codexPermissionFields struct {
	ApprovalPolicy    json.RawMessage `json:"approvalPolicy"`
	ApprovalsReviewer string          `json:"approvalsReviewer"`
	Sandbox           codexSandbox    `json:"sandbox"`       // thread/start、thread/resume 响应
	SandboxPolicy     codexSandbox    `json:"sandboxPolicy"` // thread/settings/updated
}

type codexSandbox struct {
	Type string `json:"type"`
}

// reading 按录制过的取值归档。没提到就是 ok=false（沿用旧值）；含没录过的值是 tracked=false；
// 值都录过但对不上任何一档是 custom。
func (f codexPermissionFields) reading() (live string, tracked, ok bool) {
	sandbox := f.Sandbox.Type
	if sandbox == "" {
		sandbox = f.SandboxPolicy.Type
	}
	if len(f.ApprovalPolicy) == 0 || f.ApprovalsReviewer == "" || sandbox == "" {
		return "", false, false
	}
	var approval string
	_ = json.Unmarshal(f.ApprovalPolicy, &approval)
	switch approval {
	case "on-request", "untrusted", "never":
	default:
		return "", false, true
	}
	if f.ApprovalsReviewer != "user" {
		return "", false, true
	}
	switch {
	case sandbox == "readOnly":
		return "readOnly", true, true
	case sandbox != "workspaceWrite":
		return "", false, true
	case approval == "on-request":
		return "manual", true, true
	default:
		return wire.RuntimePermissionCustom, true, true
	}
}

// notePermission 把读回的权限档交给顺序执行协程上报。调用方不持 s.mu。
func (s *codexProtoSession) notePermission(fields codexPermissionFields) {
	if live, tracked, ok := fields.reading(); ok && s.sup != nil {
		s.effect(func() { s.sup.observePermission(s.sessionID, live, tracked, 0) })
	}
}

func (s *codexProtoSession) openThread(ctx context.Context, resumeID, name string) (string, codexThreadStatus, error) {
	var resp struct {
		Thread codexThreadInfo `json:"thread"`
		codexPermissionFields
	}
	s.mu.Lock()
	params := s.params.fields() // 换模型后会改写（codex_proto_requests.go），读时持锁
	s.mu.Unlock()
	if resumeID != "" {
		params["threadId"] = resumeID
		// 历史由 rollout 投影负责；续接回执不带全部轮次，避免长对话一次回出几十 MB。
		params["excludeTurns"] = true
		if err := s.call(ctx, "thread/resume", params, &resp); err != nil {
			return "", codexThreadStatus{}, fmt.Errorf("codex thread/resume: %w", err)
		}
		if resp.Thread.ID == "" {
			resp.Thread.ID = resumeID
		}
		s.notePermission(resp.codexPermissionFields)
		return resp.Thread.ID, resp.Thread.Status, nil
	}
	if err := s.call(ctx, "thread/start", params, &resp); err != nil {
		return "", codexThreadStatus{}, fmt.Errorf("codex thread/start: %w", err)
	}
	if resp.Thread.ID == "" {
		return "", codexThreadStatus{}, errors.New("codex thread/start returned no thread id")
	}
	// 新线程要先有名字，rollout 才落盘；终端 --remote 与之后的续接都靠这份记录（规格 F12）。
	if err := s.call(ctx, "thread/name/set", map[string]any{"threadId": resp.Thread.ID, "name": name}, nil); err != nil {
		return "", codexThreadStatus{}, fmt.Errorf("codex thread/name/set: %w", err)
	}
	s.notePermission(resp.codexPermissionFields)
	return resp.Thread.ID, resp.Thread.Status, nil
}

// probeQueue 探测 thread/queue/*（实验接口）。不可用时「立即发送」在这台 codex 上如实回不支持，不退回读屏。
func (s *codexProtoSession) probeQueue(ctx context.Context) {
	s.mu.Lock()
	threadID := s.threadID
	s.mu.Unlock()
	err := s.call(ctx, "thread/queue/list", map[string]any{"threadId": threadID}, nil)
	state := int8(1)
	if code := codexRPCErrorCode(err); code == codexRPCMethodNotFound || code == codexRPCInvalidParams {
		state = -1
	} else if err != nil {
		state = 0 // 一时连不上：下次用到时再探
	}
	s.mu.Lock()
	s.queueAPI = state
	s.mu.Unlock()
	if state == -1 {
		s.log.Info("这台 codex 不支持协议排队，「立即发送」将如实回不支持")
	}
}

// bind 在会话登记之后挂上终端会话、开始上报，并接管 app-server 的崩溃重起。
func (s *codexProtoSession) bind(ps *ptySession) {
	s.mu.Lock()
	s.ps = ps
	blocked := s.blockedTool
	s.mu.Unlock()
	go s.runEffects()
	if blocked != "" {
		s.reportBlocked(blocked)
	}
	go s.supervise()
}

func (s *codexProtoSession) runEffects() {
	for {
		select {
		case fn := <-s.effects:
			fn()
		case <-s.done:
			// 关闭前已入队的结算照样做完（它们只碰本地账本与上行通道）。
			for {
				select {
				case fn := <-s.effects:
					fn()
				default:
					return
				}
			}
		}
	}
}

// effect 把一件要碰账本 / 上行的事交给顺序执行协程。队列满时同步等：宁可读协程慢一点，也不丢回执。
func (s *codexProtoSession) effect(fn func()) {
	select {
	case s.effects <- fn:
	case <-s.done:
	}
}

// close 结束 app-server（连同它起的 MCP 服务与命令）。终端退出 = 对话结束，与现在一致。
func (s *codexProtoSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.title.stopAttempt()
	s.phase = codexPhaseClosed
	proc := s.proc
	s.broadcastLocked()
	s.mu.Unlock()
	close(s.done)
	proc.kill()
	_ = os.Remove(s.launch.Sock)
}

// supervise：app-server 退出或连接断开时，在同一个套接字上重起并续接线程；终端自行重连（规格 F10）。
// 连续失败 codexRestartLimit 次就结束这个对话（现有的启动失败码），不静默。
func (s *codexProtoSession) supervise() {
	for {
		s.mu.Lock()
		proc := s.proc
		s.mu.Unlock()
		if proc == nil {
			return
		}
		select {
		case <-s.done:
			return
		case <-proc.exited:
		case <-proc.rpc.done():
		}
		proc.kill()
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return
		}
		s.phase = codexPhaseDisconnected
		if s.title.inflight {
			s.finishTitleLocked("", "title_thread_failed")
		}
		s.submitting = 0
		s.broadcastLocked()
		threadID := s.threadID
		s.mu.Unlock()
		s.log.Warn("codex app-server 断开，准备重起", proc.logFields()...)
		if !s.restart(threadID) {
			return
		}
	}
}

func (s *codexProtoSession) restart(threadID string) bool {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return false
		}
		attempt := s.restarts
		s.restarts++
		s.mu.Unlock()
		if attempt >= codexRestartLimit {
			s.log.Error("codex app-server 连续重起失败，结束这个对话")
			s.fail()
			return false
		}
		select {
		case <-s.done:
			return false
		case <-time.After(codexRestartBaseBackoff << attempt):
		}
		ctx, cancel := context.WithTimeout(context.Background(), codexAppServerStartTimeout+codexAppServerCallTimeout)
		proc, err := s.spawn(ctx)
		if err == nil {
			s.mu.Lock()
			s.proc = proc
			s.mu.Unlock()
			var status codexThreadStatus
			_, status, err = s.openThread(ctx, threadID, "")
			if err == nil {
				s.mu.Lock()
				// 旧连接上的服务端请求随它一起没了：卡收起，新连接上 codex 会重新发。
				s.requests = map[string]codexPendingRequest{}
				s.applyStatusLocked(status)
				s.restarts = 0
				s.effectLocked(s.syncCards)
				s.mu.Unlock()
				s.probeQueue(ctx)
				cancel()
				s.reconcile()
				s.log.Info("codex app-server 已重起并接回线程", proc.logFields()...)
				return true
			}
			proc.kill()
		}
		cancel()
		s.log.Warn("codex app-server 重起失败", zap.Int("attempt", attempt+1), zap.Error(err))
	}
}

// fail 在 app-server 起不来时结束整个对话：终端随之退出，收尾走现有的 session.done。
func (s *codexProtoSession) fail() {
	s.mu.Lock()
	ps := s.ps
	s.mu.Unlock()
	if s.sup != nil {
		s.sup.emitSessionErrorForRequest("", s.sessionID, "pty_spawn_failed", "codex app-server unavailable", "")
	}
	if ps != nil {
		_ = ps.Close()
	}
}

// reconcile：重连后按 clientId 核对 codex 排队里还剩哪些云鸢送达；已经被取走的那些
// 在 thread/read 里能找到对应的 userMessage，补成已送达（规格，不丢不重）。
func (s *codexProtoSession) reconcile() {
	s.mu.Lock()
	threadID := s.threadID
	pending := len(s.queued)
	s.mu.Unlock()
	if pending == 0 {
		return
	}
	var list struct {
		Data []struct {
			ID                  string `json:"id"`
			ClientUserMessageID string `json:"clientUserMessageId"`
		} `json:"data"`
	}
	if err := s.call(context.Background(), "thread/queue/list", map[string]any{"threadId": threadID}, &list); err != nil {
		return
	}
	still := map[string]struct{}{}
	for _, it := range list.Data {
		still[it.ClientUserMessageID] = struct{}{}
	}
	var read struct {
		Thread struct {
			Turns []struct {
				ID    string            `json:"id"`
				Items []json.RawMessage `json:"items"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err := s.call(context.Background(), "thread/read", map[string]any{"threadId": threadID, "includeTurns": true}, &read); err != nil {
		return
	}
	for _, turn := range read.Thread.Turns {
		for _, raw := range turn.Items {
			var item codexItem
			if json.Unmarshal(raw, &item) == nil && item.Type == "userMessage" && item.ClientID != "" {
				if _, queued := still[item.ClientID]; !queued {
					s.noteUserMessage(item.ClientID, turn.ID)
				}
			}
		}
	}
}

type codexItem struct {
	Type     string `json:"type"`
	ID       string `json:"id"`
	ClientID string `json:"clientId"`
	Text     string `json:"text"`
	Command  string `json:"command"`
	Content  []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

type codexNotifyHead struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId"`
	Status   json.RawMessage `json:"status"`
	Turn     struct {
		ID     string          `json:"id"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	} `json:"turn"`
	Item      codexItem       `json:"item"`
	RequestID json.RawMessage `json:"requestId"`
}

// onNotify 运行在读协程里：只改内存、唤醒等待者，其余交给 effects。
func (s *codexProtoSession) onNotify(method string, params json.RawMessage) {
	var head codexNotifyHead
	if json.Unmarshal(params, &head) != nil {
		return
	}
	s.mu.Lock()
	if s.title.threadID != "" && head.ThreadID == s.title.threadID {
		title := s.onTitleNotifyLocked(method, head)
		ps := s.ps
		s.mu.Unlock()
		if title != "" {
			s.effect(func() { ps.emitCodexTitle(title, false) })
		}
		return
	}
	// 状态事件会广播到所有线程，包括 codex 自己取标题用的临时线程：一律按线程编号过滤（规格 F14）。
	if s.threadID == "" || head.ThreadID != s.threadID {
		s.mu.Unlock()
		return
	}
	switch method {
	case "thread/status/changed":
		var st codexThreadStatus
		if json.Unmarshal(head.Status, &st) == nil {
			s.applyStatusLocked(st)
		}
	case "turn/started":
		s.phase = codexPhaseActive
		s.turnID = head.Turn.ID
		s.lastAgent = ""
		own := s.submitting > 0
		if own {
			s.submitting--
		} else {
			s.lastNativeAt = time.Now()
		}
		s.broadcastLocked()
		turnID := head.Turn.ID
		s.mu.Unlock()
		if !own {
			// 终端里打字、codex 排队自己开的下一轮：原生开轮，按 turnId 判重。
			s.effect(func() { s.sup.openNativeCodexTurn(s.sessionID, turnID) })
		}
		return
	case "item/started":
		if head.Item.Type == "contextCompaction" {
			s.effectLocked(func() { s.sup.observeCodexCompaction(s.sessionID, true) })
		}
	case "item/completed":
		switch head.Item.Type {
		case "contextCompaction":
			s.effectLocked(func() { s.sup.observeCodexCompaction(s.sessionID, false) })
		case "agentMessage":
			if head.TurnID == s.turnID || head.TurnID == "" {
				s.lastAgent = head.Item.Text
			}
		case "userMessage":
			if s.autoTitle && !s.title.named && !s.title.disabled {
				var parts []string
				for _, content := range head.Item.Content {
					if content.Type == "text" && content.Text != "" {
						parts = append(parts, content.Text)
					}
				}
				if text := strings.TrimSpace(strings.Join(parts, "\n")); text != "" {
					s.title.lastUser = text
					if s.title.firstUser == "" {
						s.title.firstUser = text
						if start := s.prepareTitleLocked(codexTitleEarly, ""); start != nil {
							s.effectLocked(start)
						}
					}
				}
			}
			if head.Item.ClientID != "" {
				s.mu.Unlock()
				s.noteUserMessage(head.Item.ClientID, head.TurnID)
				return
			}
		}
	case "turn/completed":
		s.lastTurnEnd, s.lastTurnStatus = head.Turn.ID, head.Turn.Status
		if s.turnID == head.Turn.ID {
			s.turnID = ""
		}
		last := s.lastAgent
		threadID := s.threadID
		turn := head.Turn
		var startTitle func()
		if turn.Status == "completed" {
			startTitle = s.prepareTitleLocked(codexTitleFinal, last)
		}
		s.broadcastLocked()
		s.mu.Unlock()
		s.effect(func() { s.reportTurnEnd(threadID, turn.ID, turn.Status, turn.Error, last) })
		if startTitle != nil {
			s.effect(startTitle)
		}
		return
	case "thread/queue/changed":
		s.broadcastLocked()
	case "serverRequest/resolved":
		delete(s.requests, codexRPCIDKey(head.RequestID))
		s.broadcastLocked()
		s.effectLocked(s.syncCards)
	case "thread/settings/updated":
		var st struct {
			Settings codexThreadSettings `json:"threadSettings"`
		}
		if json.Unmarshal(params, &st) == nil {
			s.settings = st.Settings
			s.settingsCount++
			s.broadcastLocked()
		}
		var permission struct {
			Settings codexPermissionFields `json:"threadSettings"`
		}
		if json.Unmarshal(params, &permission) == nil {
			s.mu.Unlock()
			s.notePermission(permission.Settings)
			return
		}
	}
	s.mu.Unlock()
}

// prepareTitleLocked 先登记本次起名，再把 RPC 交给独立协程。
func (s *codexProtoSession) prepareTitleLocked(kind codexTitleAttemptKind, lastAgent string) func() {
	rpc := s.rpcLocked()
	if !s.autoTitle || s.closed || s.title.named || s.title.disabled || rpc == nil {
		return nil
	}
	if s.title.inflight {
		if kind != codexTitleFinal || s.title.attemptKind != codexTitleEarly {
			return nil
		}
		s.title.stopAttempt()
	}
	lastUser := s.title.lastUser
	if kind == codexTitleEarly {
		if s.title.provisional {
			return nil
		}
		lastUser = s.title.firstUser
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.title.inflight, s.title.attemptKind, s.title.attempt, s.title.cancel = true, kind, ctx, cancel
	params := codexThreadParams{
		Cwd: s.params.Cwd, Model: s.params.Model, ApprovalPolicy: "never", Sandbox: "read-only",
		Config: map[string]any{"model_reasoning_effort": "low"},
	}.fields()
	params["ephemeral"] = true
	prompt := codexTitlePrompt(s.title.firstUser, lastUser, lastAgent)
	return func() { go s.startTitleThread(ctx, rpc, params, prompt) }
}

// startTitleThread 在独立协程调用 app-server，使起名等待与主对话的结算各自推进。
func (s *codexProtoSession) startTitleThread(attempt context.Context, rpc *codexRPC, params map[string]any, prompt string) {
	if attempt.Err() != nil {
		return
	}
	var started struct {
		Thread struct {
			ID        string `json:"id"`
			Ephemeral bool   `json:"ephemeral"`
		} `json:"thread"`
	}
	ctx, cancel := context.WithTimeout(attempt, codexAppServerCallTimeout)
	err := rpc.call(ctx, "thread/start", params, &started)
	cancel()
	s.mu.Lock()
	if s.title.attempt != attempt {
		s.mu.Unlock()
		return
	}
	if err != nil || started.Thread.ID == "" || started.Thread.ID == s.threadID {
		reason := "title_thread_failed"
		if code := codexRPCErrorCode(err); code == codexRPCMethodNotFound || code == codexRPCInvalidParams {
			reason = "title_thread_unsupported"
		}
		s.finishTitleLocked("", reason)
		s.mu.Unlock()
		return
	}
	if !started.Thread.Ephemeral {
		s.finishTitleLocked("", "title_thread_unsupported")
		s.mu.Unlock()
		return
	}
	threadID := started.Thread.ID
	s.title.threadID = threadID
	s.mu.Unlock()

	ctx, cancel = context.WithTimeout(attempt, codexTitleTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return
	}
	input := []map[string]any{{"type": "text", "text": prompt, "text_elements": []any{}}}
	err = rpc.call(ctx, "turn/start", map[string]any{"threadId": threadID, "input": input}, nil)
	if err == nil {
		<-ctx.Done()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.title.attempt == attempt {
		reason := "title_thread_failed"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "title_timeout"
		}
		s.finishTitleLocked("", reason)
	}
}

func (s *codexProtoSession) onTitleNotifyLocked(method string, head codexNotifyHead) string {
	switch method {
	case "item/completed":
		if head.Item.Type == "agentMessage" {
			s.title.agentText = head.Item.Text
		}
	case "turn/completed":
		title := cleanCodexTitle(s.title.agentText)
		if head.Turn.Status != "completed" || title == "" {
			s.finishTitleLocked("", "title_thread_failed")
			return ""
		}
		s.finishTitleLocked(title, "")
		return title
	}
	return ""
}

func (s *codexProtoSession) finishTitleLocked(title, reason string) {
	kind := s.title.attemptKind
	s.title.stopAttempt()
	if title != "" {
		if kind == codexTitleEarly {
			s.title.provisional = true
		} else {
			s.title.named = true
		}
	} else {
		s.title.failures++
		s.title.disabled = s.title.failures >= 2 || reason == "title_thread_unsupported"
		s.log.Debug(reason)
	}
	if s.title.named || s.title.disabled {
		s.title.firstUser, s.title.lastUser = "", ""
	}
	s.broadcastLocked()
}

// applyStatusLocked 把 thread/status 落进状态机；等待态的进出交给 effects 上报。调用方持 s.mu。
func (s *codexProtoSession) applyStatusLocked(st codexThreadStatus) {
	switch st.Type {
	case "active":
		s.phase = codexPhaseActive
		s.flags = append(s.flags[:0], st.ActiveFlags...)
	case "idle", "systemError", "notLoaded", "":
		s.phase = codexPhaseIdle
		s.flags = s.flags[:0]
	}
	s.broadcastLocked()
	want := ""
	for _, f := range s.flags {
		switch f {
		case "waitingOnApproval":
			want = "approval"
		case "waitingOnUserInput":
			if want == "" {
				want = "request_user_input"
			}
		}
	}
	if want == s.blockedTool {
		return
	}
	s.blockedTool = want
	if s.ps == nil {
		return // 还没登记：bind 时补报当前等待态
	}
	if want == "" {
		s.effectLocked(func() {
			s.sup.reportTUIOutcome(s.sessionID, "codex", tuiCompletionRecord{Outcome: "active", Source: codexAppServerSource})
		})
		return
	}
	// 授权请求紧跟在状态之后到：等一小会儿拿到命令原文再报，等不到也照报。
	tool := want
	go func() {
		timer := time.NewTimer(codexBlockedDetailWait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.done:
			return
		}
		s.mu.Lock()
		still := s.blockedTool == tool
		s.mu.Unlock()
		if still {
			s.effect(func() { s.reportBlocked(tool) })
		}
	}()
}

// effectLocked 在持锁时入队：不能同步等队列（读协程持锁会卡住 effects 里要锁的结算），满了就另起协程等。
func (s *codexProtoSession) effectLocked(fn func()) {
	select {
	case s.effects <- fn:
	default:
		go s.effect(fn)
	}
}

const codexAppServerSource = "codex-appserver"

func (s *codexProtoSession) reportBlocked(tool string) {
	s.mu.Lock()
	if s.blockedTool != tool {
		s.mu.Unlock()
		return
	}
	detail := ""
	var conv *convSignal
	for _, r := range s.requests {
		if r.tool == tool {
			detail, conv = r.detail, r.conv
		}
	}
	s.mu.Unlock()
	if conv == nil {
		kind := "approval"
		if tool == "request_user_input" {
			kind = "question"
		}
		conv = &convSignal{Kind: kind}
	}
	s.sup.reportTUIOutcome(s.sessionID, "codex", tuiCompletionRecord{
		Outcome: "blocked", EventID: fmt.Sprintf("%s:%s:%d", codexAppServerSource, tool, time.Now().UnixNano()),
		Tool: tool, Source: codexAppServerSource, Message: detail, ConvSignal: conv, Ask: conv.ask,
	})
}

// onRequest：记下服务端请求（终端同时显示它）。网页的授权卡与提问卡由它开出，用户在网页上作答时
// 用这里留着的 id 回包（codex_proto_requests.go）；daemon 自己从不作答。
func (s *codexProtoSession) onRequest(method string, id, params json.RawMessage) {
	var p struct {
		ThreadID  string `json:"threadId"`
		ItemID    string `json:"itemId"`
		Command   string `json:"command"`
		Reason    string `json:"reason"`
		Questions []struct {
			Question string `json:"question"`
		} `json:"questions"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(params, &p)
	req := codexPendingRequest{method: method, id: append(json.RawMessage(nil), id...), itemID: p.ItemID, params: append(json.RawMessage(nil), params...)}
	switch method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval":
		req.tool, req.detail = "approval", firstNonEmpty(p.Command, p.Reason, p.Message)
		req.conv = &convSignal{Kind: "approval"}
	case "item/tool/requestUserInput":
		req.tool = "request_user_input"
		if len(p.Questions) > 0 {
			req.detail = p.Questions[0].Question
		}
		req.conv = &convSignal{Kind: "question", ToolUseID: convBoundID(p.ItemID), ask: codexRequestAsk(p.ItemID, params)}
	default:
		// 其余请求（MCP 征询、旧式授权…）网页不出卡：终端照常显示，等待态照报。
		req.tool, req.detail = "approval", firstNonEmpty(p.Reason, p.Message)
		if method != "execCommandApproval" && method != "applyPatchApproval" && method != "mcpServer/elicitation/request" {
			return
		}
	}
	s.mu.Lock()
	if p.ThreadID != "" && p.ThreadID != s.threadID {
		s.mu.Unlock()
		return
	}
	s.requestSeq++
	req.seq = s.requestSeq
	s.requests[codexRPCIDKey(id)] = req
	tool := s.blockedTool
	bound := s.ps != nil
	s.broadcastLocked()
	s.mu.Unlock()
	if bound && tool == req.tool {
		s.effect(func() { s.reportBlocked(tool) })
	}
	if bound {
		s.effect(s.syncCards)
	}
}

// noteUserMessage 记下 clientId 已出现在 codex 的记录里，并把还在 codex 排队里的那条结算为已送达。
func (s *codexProtoSession) noteUserMessage(clientID, turnID string) {
	s.mu.Lock()
	if _, dup := s.seen[clientID]; !dup {
		s.seen[clientID] = turnID
		s.seenOrder = append(s.seenOrder, clientID)
		if len(s.seenOrder) > codexSeenLimit {
			delete(s.seen, s.seenOrder[0])
			s.seenOrder = s.seenOrder[1:]
		}
	}
	q, wasQueued := s.queued[clientID]
	delete(s.queued, clientID)
	ps := s.ps
	s.broadcastLocked()
	s.mu.Unlock()
	if !wasQueued || ps == nil {
		return
	}
	s.effect(func() {
		if s.sup.settleDelivery(ps, clientID, wire.DeliverDelivered, "") {
			s.sup.emitDeliveryResult(wire.TermDelivered{SessionID: s.sessionID, DeliveryID: clientID, Generation: q.generation, Outcome: wire.DeliverDelivered, Via: codexDeliveryVia})
		}
	})
}

// reportTurnEnd 把 turn/completed 合成为与 notify 钩子同形的完成记录，走现有仲裁与 turn.done 管道。
func (s *codexProtoSession) reportTurnEnd(threadID, turnID, status string, rawErr json.RawMessage, lastAgent string) {
	code := "completed"
	if status == "interrupted" {
		code = "cancelled"
	}
	record := tuiCompletionRecord{
		Outcome: "completed", EventID: "codex:" + turnID, StableID: true, Code: code,
		PromptID: turnID, ThreadID: threadID, ObservedAtMs: time.Now().UnixMilli(),
		Message: tuiSummaryText(lastAgent, tuiSummaryMaxRunes),
	}
	if status == "failed" || len(rawErr) > 0 && string(rawErr) != "null" {
		var e struct {
			Message string          `json:"message"`
			Info    json.RawMessage `json:"codexErrorInfo"`
		}
		if json.Unmarshal(rawErr, &e) == nil && (e.Message != "" || len(e.Info) > 0) {
			stop := classifyModelStop("codex", modelStopRaw{Native: codexErrorInfoNative(e.Info), Message: e.Message, TurnRef: turnID, At: time.Now().UTC().Format(time.RFC3339Nano)})
			record.ModelStop = &stop
		}
	}
	s.sup.reportTUIOutcome(s.sessionID, "codex", record)
}

// codexErrorInfoNative 把协议的错误枚举（驼峰：contextWindowExceeded）换成 rollout 里的写法
// （下划线：context_window_exceeded），复用同一张归类表。对象形态（httpConnectionFailed…）原样保留。
func codexErrorInfoNative(raw json.RawMessage) string {
	var name string
	if json.Unmarshal(raw, &name) != nil {
		if len(raw) == 0 || string(raw) == "null" {
			return ""
		}
		return string(raw)
	}
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// observeCodexCompaction projects the app-server's contextCompaction notifications.
func (p *ProcSupervisor) observeCodexCompaction(sessionID string, started bool) {
	p.mu.Lock()
	session, _ := p.sessions[sessionID].(*ptySession)
	p.mu.Unlock()
	if session == nil || session.convVendor != convproj.VendorCodex || session.convProj == nil {
		return
	}
	if started {
		session.convProj.ObserveCompacting("record", time.Now().UnixMilli())
	} else {
		session.convProj.ObserveCompactionEnded()
	}
}
