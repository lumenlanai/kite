package relay

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// ── 把截图交回对话──
//
// 用户在调试页上截了图、标了问题，下一步是把它交给那台机器上的 agent。这条路刻意**不发送**：
// 内容填进 PTY 的输入行，用户在终端里看一眼再自己按回车。理由很简单——那是他要说的话，
// 替他按下发送键这件事不该由工具替他做。
//
// 两个端点都挂在隧道子域上（同源），凭据是这条隧道自己的 cookie：能出示它就证明你是它的持有者，
// relay 据登记解出 owner，再按 owner 过滤会话。跨源、跨账号在这里都做不到。

const (
	// tunnelTargetsPath 列「能交给谁」：这个账号名下还活着的对话。
	tunnelTargetsPath = "/__kite/targets"
	// tunnelDeliverPath 把一条草稿（几张图 + 一段话）填进某个对话的输入行。
	tunnelDeliverPath = "/__kite/deliver"
	// tunnelDeliverMaxBytes 是一次投递的字节上限。截图是 PNG，几张加起来通常几百 KB；
	// 给一个明确上界，免得一次请求把 relay 的内存吃掉。
	tunnelDeliverMaxBytes = 12 << 20
	// tunnelDeliverMaxShots 是一次最多几张图。
	tunnelDeliverMaxShots = 8
)

// tunnelTarget 是一个可以交过去的对话。
type tunnelTarget struct {
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId"`
	// MachineLabel 是这台机器的名字（网页别名 → hostname）。工具条只显示它；
	// machineId 留着是因为「起一个新对话」那条路要按 id 派发，不进任何界面文本。
	MachineLabel string `json:"machineLabel,omitempty"`
	Agent        string `json:"agent"`
	Title        string `json:"title,omitempty"`
	Workspace    string `json:"workspace,omitempty"`
	// SameMachine 标记它是不是就在这条隧道的那台机器上——那多半是用户要找的那一个，界面排在前面。
	SameMachine bool `json:"sameMachine"`
}

// tunnelDeliverRequest 是工具条发来的一条草稿。
type tunnelDeliverRequest struct {
	// SessionID 非空 = 交给这个已经在跑的对话。
	SessionID string `json:"sessionId"`
	// 三者齐全 = 就地起一个新对话再交给它（sessionId 留空时才看这三个）。
	MachineID string   `json:"machineId"`
	Agent     string   `json:"agent"`
	Workspace string   `json:"workspace"`
	Text      string   `json:"text"`
	Images    []string `json:"images"` // data:image/png;base64,... 形式
}

// handleTargets 列出这个账号名下还能接收草稿的对话。
//
// 只列**真 TUI 会话**：自控 harness 与一次性调用那两条承载没有「输入行」这个东西，
// 把它们列出来只会让用户选中一个填不进去的目标。
func (e *tunnelEdge) handleTargets(w http.ResponseWriter, r *http.Request, tunnelID string) {
	rec, ok := e.authTunnel(w, r, tunnelID)
	if !ok {
		return
	}
	body := map[string]any{"targets": []tunnelTarget{}, "starters": []debugStartTarget{}}
	if e.listTargets != nil {
		body["targets"] = e.listTargets(rec.Owner, rec.MachineID)
	}
	if e.listStarters != nil {
		body["starters"] = e.listStarters(rec.Owner, rec.MachineID)
	}
	writeJSON(w, http.StatusOK, body)
}

// handleDeliver 把一条草稿填进某个对话的输入行（不提交）。
func (e *tunnelEdge) handleDeliver(w http.ResponseWriter, r *http.Request, tunnelID string) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	rec, ok := e.authTunnel(w, r, tunnelID)
	if !ok {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, tunnelDeliverMaxBytes+1))
	if err != nil || len(raw) > tunnelDeliverMaxBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"code": "deliver.too_large"})
		return
	}
	var req tunnelDeliverRequest
	if json.Unmarshal(raw, &req) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "deliver.bad_request"})
		return
	}
	// 要么交给一个已有对话，要么给齐「机器 + agent + 工作区」就地起一个。两者都没有 = 说不清交给谁。
	newSession := req.SessionID == ""
	if newSession && (req.MachineID == "" || req.Agent == "" || req.Workspace == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "deliver.bad_request"})
		return
	}
	if len(req.Images) > tunnelDeliverMaxShots {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "deliver.too_many"})
		return
	}
	if strings.TrimSpace(req.Text) == "" && len(req.Images) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": "deliver.empty"})
		return
	}

	attachments := make([]wire.TermComposeAttachment, 0, len(req.Images))
	for i, dataURL := range req.Images {
		b64 := dataURL
		if idx := strings.Index(dataURL, ","); idx >= 0 && strings.HasPrefix(dataURL, "data:") {
			b64 = dataURL[idx+1:]
		}
		bytes, derr := base64.StdEncoding.DecodeString(b64)
		if derr != nil || len(bytes) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"code": "deliver.bad_image"})
			return
		}
		sum := sha256.Sum256(bytes)
		attachments = append(attachments, wire.TermComposeAttachment{
			Name:    shotName(i),
			Mime:    "image/png",
			DataB64: b64,
			Digest:  hex.EncodeToString(sum[:]),
		})
	}

	if e.deliverDraft == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "deliver.unavailable"})
		return
	}
	sessionID := req.SessionID
	if newSession {
		if e.startSession == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"code": "deliver.unavailable"})
			return
		}
		id, code, err := e.startSession(rec.Owner, req.MachineID, req.Agent, req.Workspace)
		if err != nil {
			e.log.Debug("调试页起新对话失败", zap.String("tunnel", tunnelID), zap.Error(err))
		}
		if code != "" {
			writeJSON(w, http.StatusConflict, map[string]any{"code": code})
			return
		}
		// 等它真的起来再填——不等就填，帧会落在一个还不存在的会话上被丢掉，
		// 用户看到「已填进输入行」却什么都没有。
		if e.waitReady != nil && !e.waitReady(id) {
			writeJSON(w, http.StatusConflict, map[string]any{"code": "session.start_timeout"})
			return
		}
		sessionID = id
	}
	code, err := e.deliverDraft(rec.Owner, sessionID, req.Text, attachments)
	if err != nil {
		e.log.Debug("调试页草稿投递失败", zap.String("tunnel", tunnelID), zap.Error(err))
	}
	if code != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"code": code})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"delivered": true})
}

// authTunnel 校验这条隧道的 cookie 并取回登记。失败时已写好响应。
func (e *tunnelEdge) authTunnel(w http.ResponseWriter, r *http.Request, tunnelID string) (*tunnelRecord, bool) {
	rec, ok := e.store.Get(tunnelID)
	name := tunnelCookieName
	if ok {
		name = tunnelCookieNameFor(rec)
	}
	cookie, err := r.Cookie(name)
	if err != nil || !e.store.VerifyCookie(tunnelID, cookie.Value) {
		e.deny(w, r, tunnelID, "unauthorized")
		return nil, false
	}
	if !ok {
		e.deny(w, r, tunnelID, "gone")
		return nil, false
	}
	return rec, true
}

func shotName(i int) string {
	return "kite-shot-" + string(rune('a'+i%26)) + ".png"
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// ── 起一个新对话再交给它──
//
// 用户在调试页上截了图，名下却没有一个正在跑的对话——这时该能就地起一个。
//
// 🔴 这条路**一道守门都不能少**：机器归属、额度与并发、agent 与工作区 scope、工作区 jail、
// 权限档、生态互联注入，全部走与行动派发同一套（relay 是唯一派发者，绕过它的入口会把这些闸
// 一并旁路）。唯一的差别是发起人是「隧道 cookie 证明的 owner」而不是 web JWT。

// debugStartTarget 是「可以在这台机器上起一个什么样的对话」。
type debugStartTarget struct {
	MachineID string   `json:"machineId"`
	Label     string   `json:"label,omitempty"`
	Online    bool     `json:"online"`
	Agents    []string `json:"agents"`
	Workspace string   `json:"workspace,omitempty"`
}

// startDebugSession 起一个新对话并返回它的 sessionId。
//
// sessionId 由 relay 生成（RequestedSessionID），所以不必等 daemon 回话再关联——
// 与行动派发同一手法。返回的 code 非空表示「做不到」，由工具条按码出话。
func (a *App) startDebugSession(owner, machineID, agent, workspace string) (string, string, error) {
	return a.startUserSession(owner, machineID, agent, workspace, "", uuid.NewString(), "debug_tunnel", "")
}

func initialDeliveryID(id, sid string) string {
	if id != "" {
		return id
	}
	return "initial:" + sid
}

type initialStartOptions struct {
	Purpose           string
	ToolProfile       string
	PermissionMode    wire.PermissionMode
	AppliedPermission *wire.PermissionMode
	PreloadTools      []string
	ContainerID       string
	DeliveryID        string
	Attachments       []wire.DeliverAttachment
	StagedAttachments []string
	Origin            *wire.DeliveryOrigin
	DSHAutoApproval   bool
	// ModelOrigin / ModelTier 是这次起会话的模型 / 深度来由（explicit / tier + 档位键）；
	// 随 session.started 首登记写进快照，之后不再随账号默认或档位改变。
	ModelOrigin string
	ModelTier   string
	// OwnerApproved：PermissionMode 是机主本人批准过的档，按机主权限校验（交接沿用）。
	OwnerApproved bool
}

// startPermissionMode：机主批准过的原生默认是服务端推出的、只会收紧的字面量，可选档里没列也照带。
func (o initialStartOptions) startPermissionMode(scope MachineScope, caps *wire.AgentCaps, agent string) (wire.PermissionMode, string) {
	authority := authorityAgent
	if o.OwnerApproved {
		if o.PermissionMode == permissionModeDefault {
			return permissionModeDefault, ""
		}
		authority = authorityOwnerWeb
	}
	return requestedPermissionMode(scope, caps, agent, o.PermissionMode, authority)
}

func (a *App) startUserToolSession(owner, machineID, agent, workspace, effort, model, prompt, key, auditExtra, promptClass string, initialOptions ...initialStartOptions) (string, string, error) {
	return a.startUserSessionClassed(owner, machineID, agent, workspace, effort, model, prompt, key, "session_mcp", auditExtra, promptClass, initialOptions...)
}

// sessionStartRejection 把起会话的拒绝码收成对外的稳定码（start_session / dispatch_lane 共用）。
// 起会话内部用的带点号的码（scope.denied、machine.offline…）不是码形态，原样抛出会在档案工具出口被收成
// request_unavailable，调用方看不出该改什么；这里换成稳定码，并说明是哪一项不在允许范围、允许的取值是什么。
// 其余码（额度、并发、冷却、电脑用途…）本来就是码形态，原样透出。
func (a *App) sessionStartRejection(owner, machineID, agent, workspace, code string) error {
	switch code {
	case "scope.denied":
		return a.scopeDeniedRejection(owner, machineID, agent, workspace)
	case "workspace.jail_required":
		return hintedError{code: "workspace_jail_unavailable", hint: agenttext.T(agenttext.ZH, "start.denied.jail", nil)}
	case "machine.offline":
		return hintedError{code: "machine_offline", hint: agenttext.T(agenttext.ZH, "start.denied.offline", nil)}
	case "machine.upgrading":
		return hintedError{code: "machine_upgrading", hint: agenttext.T(agenttext.ZH, "start.denied.upgrading", nil)}
	}
	return errors.New(code)
}

// scopeDeniedRejection 说清 scope.denied 是哪一项：电脑没授权、智能体不在允许范围，还是工作目录不在允许范围。
func (a *App) scopeDeniedRejection(owner, machineID, agent, workspace string) error {
	const code = "scope_denied"
	hint := func(key string, p agenttext.P) error {
		return hintedError{code: code, hint: agenttext.T(agenttext.ZH, key, p)}
	}
	scope, active, err := a.effectiveScope(owner, machineID)
	switch {
	case err != nil || !active:
		return hint("start.denied.machine", nil)
	case !scope.AllowsAgent(agent):
		return hint("start.denied.agent", agenttext.P{"agent": agent, "allowed": strings.Join(scope.Agents, ", ")})
	case !scope.AllowsWorkspace(workspace):
		if strings.TrimSpace(workspace) == "" {
			return hint("start.denied.workspace_missing", nil)
		}
		if len(scope.Workspaces) == 0 {
			return hint("start.denied.workspace_any", agenttext.P{"workspace": workspace})
		}
		return hint("start.denied.workspace", agenttext.P{"workspace": workspace, "allowed": strings.Join(scope.Workspaces, ", ")})
	}
	// 判定之后授权刚被改过：如实说被拒，不猜是哪一项。
	return hint("start.denied.scope_changed", nil)
}

// afterUserSessionRouted 是测试接缝：起会话帧刚交给 daemon、本函数还没往下走的那一刻。
// 生产为空；用例在这里同步回 session.started，确定性地复现「daemon 回帧比这里快」。
var afterUserSessionRouted = func(*App, string) {}

func (a *App) startUserSession(owner, machineID, agent, workspace, prompt, key, source, auditExtra string) (string, string, error) {
	return a.startUserSessionWithOptions(owner, machineID, agent, workspace, "", "", prompt, key, source, auditExtra)
}

// startUserSessionWithOptions 同 startUserSession，另带思考深度与模型，空 = 智能体默认。
// 深度 / 模型是否在可选清单内由调用方先判（陪同创建 / 交接沿用 / MCP 起会话）；这里只负责原样放进 session.start。
func (a *App) startUserSessionWithOptions(owner, machineID, agent, workspace, effort, model, prompt, key, source, auditExtra string, initialOptions ...initialStartOptions) (string, string, error) {
	return a.startUserSessionClassed(owner, machineID, agent, workspace, effort, model, prompt, key, source, auditExtra, "", initialOptions...)
}

// startUserSessionClassed 同 startUserSessionWithOptions，另标明首条 prompt 是云鸢替用户送入的哪一类话
// （wire.ConvClass*：行动续接 / 分路开工 / 任务交接），空 = 用户自己写的。类别随 session.start 交给 daemon，
// 对话页据此把那条输入画成「云鸢送的话」，不靠正文开头猜。
func (a *App) startUserSessionClassed(owner, machineID, agent, workspace, effort, model, prompt, key, source, auditExtra, promptClass string, initialOptions ...initialStartOptions) (string, string, error) {
	if code := a.checkAgentLaunch(owner, machineID, agent, promptClass == wire.ConvClassDispatch, false); code != "" {
		return "", code, nil
	}
	if !a.hub.DaemonOnline(machineID) {
		return "", "machine.offline", nil
	}
	if allowed, code, _ := a.evaluateAgentSessionStart(owner, machineID); !allowed {
		// 额度 / 并发 / 冷却的拒绝码原样透出，工具条按码出话。
		return "", code, nil
	}
	scope, active, err := a.effectiveScope(owner, machineID)
	if err != nil {
		return "", "scope.unavailable", err
	}
	if !active || !scope.AllowsAgent(agent) || !scope.AllowsWorkspace(workspace) {
		return "", "scope.denied", nil
	}
	policy, valid := workspacePolicyFromScope(scope)
	if !valid || !a.daemonCanEnforceWorkspacePolicy(machineID, policy) {
		return "", "workspace.jail_required", nil
	}
	options := initialStartOptions{}
	if len(initialOptions) > 0 {
		options = initialOptions[0]
	}
	mode, modeCode := options.startPermissionMode(scope, a.reportedDispatchCaps(machineID, agent), agent)
	if modeCode != "" {
		return "", modeCode, nil
	}
	if options.PermissionMode == "" {
		mode = dshDispatchPermissionMode(mode, agent, options.DSHAutoApproval)
	}
	if options.AppliedPermission != nil {
		*options.AppliedPermission = mode
	}
	var appMCP *wire.AppMCPAccess
	var appEnv wire.AppEnv
	var appsUnavailable bool
	if options.Purpose != wire.SessionPurposeAutomation {
		appMCP, appEnv, appsUnavailable = a.sessionAppProvider().SessionApps(context.Background(), owner, "")
	}
	sessionID := sessionCommandSessionID(owner, key)
	if len(initialOptions) > 0 && initialOptions[0].ModelOrigin != "" {
		// 先登记来由再派发：daemon 回 session.started 可能比这里往下走得还快（与来源登记同理）。
		a.sessions.NoteStartSelection(sessionID, initialOptions[0].ModelOrigin, initialOptions[0].ModelTier)
	}
	start := wire.SessionStart{
		RequestID: "mcp_" + sessionCommandID(owner, key), RequestedSessionID: sessionID, InitialPrompt: prompt, InitialPromptClass: promptClass,
		MachineID: machineID, Agent: agent, Workspace: workspace, Effort: effort, Model: model,
		PermissionMode: mode,
		Purpose:        options.Purpose,
		ToolProfile:    options.ToolProfile,
		StartedBy:      owner, Transport: wire.SessionTransportPTY,
		AppMCP: appMCP, AppEnv: appEnv, AppMCPUnavailable: appsUnavailable, WorkspacePolicy: policy,
	}
	if len(initialOptions) > 0 {
		start.ContainerID = initialOptions[0].ContainerID
		if start.AppMCP != nil && start.AppMCP.Hub != nil {
			start.AppMCP.Preload = append([]string(nil), initialOptions[0].PreloadTools...)
		}
	}
	f, err := wire.NewFrame(wire.TypeSessionStart, start)
	if err != nil {
		return "", "start.failed", err
	}
	// 先登记来源再派发：本机 daemon 回 session.started 可能比这里往下走得还快，
	// 后登记就会让 relay 登记会话时查不到来源、「谁起的」留空（实验场真机门实撞）。派发失败即撤回。
	a.sessionOrigins.Store(sessionID, startedViaForSource(source))
	// 账号级起会话频率限制：scope / 权益 / 在线都过了才占名额，路由没成功再退还。
	if ok, code, _ := a.takeSessionStartSlot(owner); !ok {
		a.sessionOrigins.Delete(sessionID)
		return "", code, nil
	}
	var initial *sessionDelivery
	var atts []wire.DeliverAttachment
	var stagedIDs []string
	var origin *wire.DeliveryOrigin
	initialID := "initial:" + sessionID
	if len(initialOptions) > 0 {
		atts = initialOptions[0].Attachments
		stagedIDs = initialOptions[0].StagedAttachments
		origin = initialOptions[0].Origin
		if initialOptions[0].DeliveryID != "" {
			initialID = initialOptions[0].DeliveryID
		}
	}
	if prompt != "" || len(atts) > 0 || len(stagedIDs) > 0 {
		legacy := !a.hub.DaemonSupportsInitialDelivery(machineID) && len(stagedIDs) == 0
		d, err := a.acceptInitialDelivery(context.Background(), owner, machineID, sessionID, initialID, prompt, "", source, start.RequestID, atts, origin, legacy, stagedIDs...)
		if err != nil {
			a.refundSessionStartSlot(owner)
			a.sessionOrigins.Delete(sessionID)
			return "", "start.failed", err
		}
		initial = &d
		claimed, claimErr := a.deliveries.claimInitialStart(context.Background(), d)
		if claimErr != nil {
			a.refundSessionStartSlot(owner)
			a.sessionOrigins.Delete(sessionID)
			return "", "start.failed", claimErr
		}
		if !claimed {
			a.refundSessionStartSlot(owner)
			return sessionID, "", nil
		}
		if !legacy {
			start.InitialAttachments = atts
		} else {
			start.InitialPrompt = legacyInitialPrompt(prompt, atts)
		}
		start.InitialDeliveryID = initialID
		if len(stagedIDs) > 0 {
			start.InitialPrompt = ""
			start.InitialAttachments = nil
			start.InitialDeliveryID = ""
		}
		{
			f, err = wire.NewFrame(wire.TypeSessionStart, start)
			if err != nil {
				a.refundSessionStartSlot(owner)
				a.sessionOrigins.Delete(sessionID)
				return "", "start.failed", err
			}
		}
	}
	route := a.routeSessionStart(machineID, f)
	afterUserSessionRouted(a, sessionID)
	if !route.Routed {
		if initial != nil {
			initial.State, initial.Outcome, initial.Reason = "failed", "failed", "session_ended"
			_ = a.deliveries.update(context.Background(), *initial)
		}
		a.refundSessionStartSlot(owner)
		a.sessionOrigins.Delete(sessionID)
		if route.KindCode != "" {
			return "", route.KindCode, nil // 最终准入时用途已被收紧：与预检的拒绝同一个码
		}
		if route.UpgradeDraining {
			return "", "machine.upgrading", nil
		}
		return "", "machine.offline", nil
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionStart, MachineID: machineID, Actor: owner, SessionID: sessionID,
		Result: "ok", Detail: "source=" + source + " agent=" + agent + effortAuditSuffix(effort) + modelAuditSuffix(model) + auditExtra,
	})
	return sessionID, "", nil
}

func effortAuditSuffix(effort string) string {
	if effort == "" {
		return ""
	}
	return " effort=" + effort
}

// waitSessionReady 等这个会话真的起来（daemon 回了 session.started）。
//
// 不等就直接填草稿的话，daemon 那边会话还没建起来，帧会被丢掉——用户看到「已填进输入行」
// 却什么都没有。宁可多等几秒，也不报一个假的成功。
func (a *App) waitSessionReady(sessionID string, timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	ready := false
	_ = retryConditionSB(context.Background(), "sb.session.ready", timeout, 150*time.Millisecond, func(context.Context) bool {
		sess, ok := a.sessions.Get(sessionID)
		ready = ok && sess.Running
		return ready
	})
	return ready
}

// ── agent 的「请用户看一眼这个调试页」（→ 有回执、带路径、有兜底）──
//
// relay 在这里**只做转告**：把它变成一条通知放进用户的通知中心，并推给在线网页。开不开、什么时候开，
// 由用户点——agent 拿不到那个地址，也不能替他打开。
//
// 这一版把「转告」做成了一问一答：每一种拒绝都回码、每一次送达都说清是「到人眼前了」还是
// 「存下来了但人不在线」。此前这里有五处静默 return，而工具永远回「已经告诉用户了」——
// 2026-09-08 用户在生产上就撞在这句假话上。

// debugAskPayload 是通知 payload 里登记的那份事实：列表、提示卡、从申请点开都读它。
type debugAskPayload struct {
	Shots        *wire.ReviewShotsSpec `json:"shots,omitempty"`
	MachineID    string                `json:"machineId"`
	MachineLabel string                `json:"machineLabel,omitempty"`
	Agent        string                `json:"agent,omitempty"`
	Port         int                   `json:"port"`
	Path         string                `json:"path,omitempty"`
	Title        string                `json:"title,omitempty"`
	Note         string                `json:"note,omitempty"`
	// ReviewFocus 是结构化评审重点，与 Note 同源于这次申请。
	ReviewFocus *wire.ReviewFocus `json:"reviewFocus,omitempty"`
	SessionID   string            `json:"sessionId,omitempty"`
	ReqID       string            `json:"reqId,omitempty"`
	// DelegateTaskID / DelegateAppID 记这条申请是替哪条委托任务、哪个产品提的。
	// 空 = 用户自己的会话里提的，只进用户的通知中心。换票时据此判「这个产品能不能拿它换」。
	DelegateTaskID string `json:"delegateTaskId,omitempty"`
	DelegateAppID  string `json:"delegateAppId,omitempty"`
}

// handleDebugTunnelRequest 收帧后交给 goroutine 处理：里面要等网页回执，不能占着 daemon 的读循环。
func (a *App) handleDebugTunnelRequest(machineID string, f wire.Frame) {
	var req wire.DebugTunnelRequest
	if f.Decode(&req) != nil {
		return
	}
	go a.serveDebugTunnelRequest(machineID, req)
}

// serveDebugTunnelRequest 处理一次申请并回一帧 result（reqId 为空的旧 daemon 不回）。
func (a *App) serveDebugTunnelRequest(machineID string, req wire.DebugTunnelRequest) wire.DebugTunnelRequestResult {
	target := fmt.Sprintf("port=%d", req.Port)
	reply := func(res wire.DebugTunnelRequestResult) wire.DebugTunnelRequestResult {
		res.ReqID = req.ReqID
		if res.Outcome != wire.DebugAskOutcomeRejected && res.Status != wire.DebugAskRejected && req.ReviewFocus != nil {
			res.ReviewFocusItems = len(req.ReviewFocus.Items)
		}
		if req.ReqID != "" {
			a.sendRemoteToOrigin(machineID, wire.TypeDebugTunnelRequestResult, res)
		}
		return res
	}
	reject := func(owner, code string) wire.DebugTunnelRequestResult {
		a.audit.Log(AuditEntry{
			Kind: AuditDebugTunnelDenied, MachineID: machineID, Actor: owner,
			SessionID: req.SessionID, Result: "denied", Target: target,
			Detail: "ask:" + code + " req=" + req.ReqID,
		})
		return reply(wire.DebugTunnelRequestResult{Status: wire.DebugAskRejected, Outcome: wire.DebugAskOutcomeRejected, Code: code})
	}
	if a.teamPolicy().TeamTunnelDisabled() {
		return reject("", "tunnel.unconfigured")
	}

	// 一、该告诉谁。会话在册就按会话（发起人可能是被分享的人）；不在册——本机直接跑的 CLI、
	// 一次性调用、relay 重启后没对上的会话——回落到机器 owner，不再静默丢。
	owner, agent, workspace := "", "", ""
	sessionKnown := false // 会话在册才算有可信的身份（可凭它撤回）；本机直接跑的 CLI 没有
	if req.SessionID != "" {
		if sess, ok := a.sessions.Get(req.SessionID); ok {
			if sess.MachineID != machineID {
				return reject("", wire.DebugAskCodeSessionMismatch)
			}
			sessionKnown = true
			owner, agent = sess.StartedBy, sess.Agent
			workspace = a.sessionDisplayTitle(sess)
			if workspace == "" {
				workspace = sess.Workspace
			}
		}
	}
	if owner == "" {
		owner, _, _ = lookupMachineOwner(a.authn, machineID)
	}
	if owner == "" {
		return reject("", wire.DebugAskCodeNoOwner)
	}

	// 二、端口与路径的形态。开不了的端口不该在通知里挂着，用户点进去才发现白高兴。
	if code, allowed := portAllowedForTunnel(req.Port, a.cfg.TunnelBlockedPorts); !allowed {
		return reject(owner, code)
	}
	path, ok := wire.SafeDebugPath(req.Path)
	if !ok {
		return reject(owner, wire.DebugAskCodePathInvalid)
	}
	title := wire.CleanDebugText(req.Title, wire.DebugTunnelRequestMaxTitle)
	if title == "" {
		title = workspaceBaseName(workspace)
	}
	note := wire.CleanDebugText(req.Note, wire.DebugTunnelRequestMaxNote)
	focus, _, focusOK := wire.CleanReviewFocus(req.ReviewFocus)
	if !focusOK {
		return reject(owner, wire.DebugAskCodeFocusInvalid)
	}
	shots, _, shotsOK := wire.CleanReviewShots(req.Shots)
	if !shotsOK {
		return reject(owner, wire.DebugAskCodeShotsInvalid)
	}
	req.Shots = shots
	req.ReviewFocus = focus // 之后（含交主持评审那一路）只用清洗过的这一份
	payload := debugAskPayload{
		MachineID: machineID, MachineLabel: a.machineLabelFor(machineID), Agent: agent,
		Port: req.Port, Path: path, Title: title, Note: note, ReviewFocus: focus, Shots: shots, SessionID: req.SessionID, ReqID: req.ReqID,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if sess, known := a.sessions.Get(req.SessionID); known {
		if res, routed := a.routeMemberPage(ctx, owner, sess, req); routed {
			return reply(res)
		}
	}

	// 用户正开着这一页时，就地更新并续期。
	if shots == nil {
		if res, merged := a.mergeIntoLiveTunnel(owner, machineID, agent, payload, req.ReqID); merged {
			return reply(res)
		}
	}

	// 四、落成待看记录（第二步数据合并起不再产生通知）：业务键 =（机器, 端口）；委托请求再加任务与路径。
	// 同业务键已有 pending 的并入那一条（内容更新、期限不顺延）；已过期的就地了结后新建。
	asker := ViewParticipant{}
	if sessionKnown {
		asker.SessionID = req.SessionID
	}
	return reply(a.createViewFromAsk(ctx, owner, machineID, agent, payload, req.ReqID, asker, reject))
}

// debugAskView 是旧网页「等你看的」列表里的一条（GET /v1/debug-asks， 且 14 天调用为 0 后删除）。
type debugAskView struct {
	ID           string    `json:"id"`
	MachineID    string    `json:"machineId"`
	MachineLabel string    `json:"machineLabel"`
	Agent        string    `json:"agent,omitempty"`
	Port         int       `json:"port"`
	Path         string    `json:"path,omitempty"`
	Title        string    `json:"title,omitempty"`
	Note         string    `json:"note,omitempty"`
	SessionID    string    `json:"sessionId,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
}

// listDebugAsks 是 GET /v1/debug-asks：旧网页垫片，待看表里仍在等的那些的只读投影（id 是 vw_…）。
// 新网页走 GET /v1/decisions?kind=all，不读这里。机器显示名按此刻的登记重取——用户改过名，列表里就该是新名字。
func (a *App) listDebugAsks(c *gin.Context) {
	Metrics().debugCompatCalls.WithLabelValues("pending_get", notifyCompatHTTPClient(c)).Inc()
	actor := webActor(c)
	out := []debugAskView{}
	items, err := a.views.List(c.Request.Context(), actor, viewFilterPending, 100)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"code": "ask.list_failed"})
		return
	}
	for _, v := range items {
		out = append(out, debugAskView{
			ID: v.ID, MachineID: v.MachineID, MachineLabel: a.machineLabelFor(v.MachineID),
			Agent: v.Agent, Port: v.Port, Path: v.Path, Title: v.Title, Note: v.Note,
			SessionID: v.SessionID, CreatedAt: v.CreatedAt,
		})
	}
	c.JSON(http.StatusOK, gin.H{"asks": out})
}

// workspaceBaseName 取工作区路径最后一段当名字（`/Users/x/sample-app` → `sample-app`）。
func workspaceBaseName(ws string) string {
	ws = strings.TrimRight(strings.TrimSpace(ws), "/\\")
	if ws == "" {
		return ""
	}
	if i := strings.LastIndexAny(ws, "/\\"); i >= 0 {
		return ws[i+1:]
	}
	return ws
}

// tunnelViewingWindow 内有过真实访问，才算「用户此刻正开着这一页」。
var tunnelViewingWindow = 2 * time.Minute

func tunnelRecentlyViewed(rec *tunnelRecord, now time.Time) bool {
	return rec != nil && !rec.LastSeen.IsZero() && now.Sub(rec.LastSeen) < tunnelViewingWindow
}
