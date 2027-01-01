package relay

import (
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Hub 维护 daemon 出站连接（按机器）与 web 订阅连接的集合，负责：
//   - 把上行事件广播给所有 web 订阅者；
//   - 把下行命令路由到对应机器的 daemon 连接（[architecture Router]）。
//
// relay 永不反向连入 daemon（[D5]：零入站口）；这里只在已有的出站连接上回写。
type Hub struct {
	prepareDaemonFrame func(string, wire.Frame) (wire.Frame, error)
	// convertModelFrame 是向机器发 SessionStart / SessionSwitchModel / RemoteAgentRequest 的共同转换点：
	// 复制一份再把 model 换成那台机器认的写法（见 model_send.go）。所有经 SendToDaemon* 的下发都经过它。
	convertModelFrame func(string, *wsConn, wire.Frame) (wire.Frame, error)
	mu                sync.RWMutex
	daemonGen         uint64
	daemons           map[string]*wsConn // machineID -> daemon 连接
	webs              map[*wsConn]struct{}

	// daemonIngress 把同一机器的“替换/移除当前连接”与“处理一条上行帧”
	// 线性化。只做“是否当前连接”的瞬时检查会有 TOCTOU：检查后新连接可能
	// 已完成替换，旧 socket 缓冲帧却继续改生命周期/发通知。锁按 machine 分片，
	// 一台机器的慢存储不会阻塞其它机器的上行。门只能在 identityMu 之外获取；
	// 接入限时取门，替换完成仍是严格边界。
	daemonIngressMu sync.Mutex
	daemonIngress   map[string]*daemonGate
	reliableSlots   map[string]chan struct{}
}

// daemonGate 是一台机器的上行门：容量 1 的信号通道，可限时获取。
type daemonGate struct{ ch chan struct{} }

func newDaemonGate() *daemonGate { return &daemonGate{ch: make(chan struct{}, 1)} }

func (g *daemonGate) Lock()   { g.ch <- struct{}{} }
func (g *daemonGate) Unlock() { <-g.ch }
func (g *daemonGate) lockWithin(d time.Duration) bool {
	if d <= 0 {
		select {
		case g.ch <- struct{}{}:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case g.ch <- struct{}{}:
		return true
	case <-timer.C:
		return false
	}
}

var daemonAdmissionGateWait = 3 * time.Second
var admissionGateWaitHook func(machineID string)

// NewHub 构建空 Hub。
func NewHub() *Hub {
	return &Hub{
		daemons:       make(map[string]*wsConn),
		webs:          make(map[*wsConn]struct{}),
		daemonIngress: make(map[string]*daemonGate),
	}
}

func (h *Hub) daemonIngressLock(machineID string) *daemonGate {
	h.daemonIngressMu.Lock()
	defer h.daemonIngressMu.Unlock()
	if h.daemonIngress == nil {
		h.daemonIngress = make(map[string]*daemonGate)
	}
	gate := h.daemonIngress[machineID]
	if gate == nil {
		gate = newDaemonGate()
		h.daemonIngress[machineID] = gate
	}
	return gate
}

// daemonReliableSlots keeps the quota shared by overlapping connections.
func (h *Hub) daemonReliableSlots(machineID string) chan struct{} {
	h.daemonIngressMu.Lock()
	defer h.daemonIngressMu.Unlock()
	if h.reliableSlots == nil {
		h.reliableSlots = make(map[string]chan struct{})
	}
	slots := h.reliableSlots[machineID]
	if slots == nil {
		slots = make(chan struct{}, reliableIngressPerMachine)
		h.reliableSlots[machineID] = slots
	}
	return slots
}

// DaemonGen returns the currently registered connection generation, or zero when offline.
func (h *Hub) DaemonGen(machineID string) uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if c := h.daemons[machineID]; c != nil {
		return c.admissionGen
	}
	return 0
}

// addDaemonHeld 注册一台机器的 daemon 连接；若该机已有连接（重连），返回旧连接供调用方关闭。
// 调用方须已持该机器门，且必须在 identityMu 之外取得。
func (h *Hub) addDaemonHeld(machineID string, c *wsConn) (prev *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	prev = h.daemons[machineID]
	h.daemonGen++
	c.admissionGen = h.daemonGen
	c.convGen = nextConvConnGen()
	h.daemons[machineID] = c
	return prev
}

// removeDaemonHeld 仅当当前注册的就是 c 时移除（避免误删重连后的新连接）。
// 调用方须已持该机器门，且必须在 identityMu 之外取得。
func (h *Hub) removeDaemonHeld(machineID string, c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, ok := h.daemons[machineID]; ok && cur == c {
		delete(h.daemons, machineID)
	}
}

func (h *Hub) whileDaemonOffline(machineID string, fn func()) {
	gate := h.daemonIngressLock(machineID)
	gate.Lock()
	defer gate.Unlock()
	h.mu.RLock()
	_, online := h.daemons[machineID]
	h.mu.RUnlock()
	if !online {
		fn()
	}
}

// dispatchCurrentDaemon 仅在 c 仍是 machineID 的当前连接时执行 fn。当方法
// 返回后，同机器的 addDaemonHeld（接入持门）才能完成替换；反之替换完成后，旧
// 连接的 fn 绝不会再开始。因此替换完成是可观测的严格边界，而非一次易失效的预检。
func (h *Hub) dispatchCurrentDaemon(machineID string, c *wsConn, fn func()) bool {
	gate := h.daemonIngressLock(machineID)
	gate.Lock()
	defer gate.Unlock()

	h.mu.RLock()
	current, ok := h.daemons[machineID]
	h.mu.RUnlock()
	if !ok || current != c {
		return false
	}
	fn()
	return true
}

// isCurrentDaemon 是不持 ingress gate 的瞬时身份检查。可靠事件在通过此检查后只做
// machine-scoped 幂等 Put，即使连接随后被替换仍可安全完成；慢 DB 不应阻塞 addDaemon。
func (h *Hub) isCurrentDaemon(machineID string, c *wsConn) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	current, ok := h.daemons[machineID]
	return ok && current == c
}

// currentDaemon 返回某机器当前的 daemon 连接，不关闭、不删除；调用方需要自己持有串行化锁。
func (h *Hub) currentDaemon(machineID string) *wsConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.daemons[machineID]
}

// CloseDaemon 主动关闭某机器当前的 daemon 出站连接：吊销 / 移除后
// 不等 daemon 下次重连才生效，立即踢断当前连接。返回是否有连接被关。daemonReadLoop 会感知
// 连接断开自行做断开清理（标离线 / 移出 hub / broadcastFleet），故此处只 close、不删 map。
func (h *Hub) CloseDaemon(machineID string) bool {
	h.mu.RLock()
	c, ok := h.daemons[machineID]
	h.mu.RUnlock()
	if !ok {
		return false
	}
	c.close()
	return true
}

// SendToDaemon 把一帧命令路由给某机器的 daemon；机器不在线返回 false。
func (h *Hub) SendToDaemon(machineID string, f wire.Frame) bool {
	return h.SendToDaemonChecked(machineID, f) == nil
}
func (h *Hub) SendToDaemonChecked(machineID string, f wire.Frame) error {
	_, err := h.SendToDaemonCheckedGen(machineID, f)
	return err
}

// SendToDaemonCheckedGen returns the admission generation of the connection that accepted the frame.
func (h *Hub) SendToDaemonCheckedGen(machineID string, f wire.Frame) (uint64, error) {
	return h.sendToDaemonCheckedGen(machineID, f, 0)
}

func (h *Hub) sendToDaemonCheckedGen(machineID string, f wire.Frame, generation uint64) (uint64, error) {
	conn, err := h.sendToDaemonCheckedConn(machineID, f, generation)
	if err != nil {
		return 0, err
	}
	return conn.admissionGen, nil
}

func (h *Hub) sendToDaemonCheckedConn(machineID string, f wire.Frame, generation uint64) (*wsConn, error) {
	h.mu.RLock()
	c, ok := h.daemons[machineID]
	h.mu.RUnlock()
	if !ok || generation != 0 && c.admissionGen != generation {
		return nil, errors.New("machine_offline")
	}
	var err error
	if h.convertModelFrame != nil {
		f, err = h.convertModelFrame(machineID, c, f)
		if err != nil {
			return nil, err
		}
	}
	if h.prepareDaemonFrame != nil {
		f, err = h.prepareDaemonFrame(machineID, f)
		if err != nil {
			return nil, err
		}
	}
	// Hold only the hub read lock for the nonblocking enqueue. Ingress handlers
	// can send replies while already owning the machine's ingress gate.
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.daemons[machineID] != c || !c.enqueue(f) {
		return nil, errors.New("machine_offline")
	}
	return c, nil
}

// SendTermInputToDaemon 把一段 PTY 输入并进某机器 daemon 连接的输入槽（鼠标送达修复 B）。
// 两条控制帧之间同一会话的输入拼进同一个槽、只占发送队列 1 格；写出时按 daemon 协商的格式选二进制子流
// 或回落 base64 over JSON term.input。放不下（队列满或超上限）只拒收这一段，不断连：inputFull；
// 机器不在线或连接已关：inputOffline。origin 是发起这段输入的网页连接，连接关闭时槽里没写出的部分据此告知。
func (h *Hub) SendTermInputToDaemon(machineID, sessionID string, data []byte, origin *wsConn) inputResult {
	h.mu.RLock()
	c, ok := h.daemons[machineID]
	h.mu.RUnlock()
	if !ok {
		return inputOffline
	}
	return c.enqueueTermInput(machineID, sessionID, data, origin)
}

// SendInputJSONToDaemon 把一条承载用户输入的 JSON 帧（带 requestId 的 term.input、带代际的回车）发给某机器。
// 队列用到 cap-8 时拒收（inputFull），给控制帧留格子，不因用户输入断连。
func (h *Hub) SendInputJSONToDaemon(machineID string, f wire.Frame) inputResult {
	return h.sendInputJSONToConnection(machineID, f, nil)
}

// A paste frame is encoded for the capabilities of the connection that receives it.
func (h *Hub) sendInputJSONToConnection(machineID string, f wire.Frame, expected *wsConn) inputResult {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	if !ok || expected != nil && c != expected {
		return inputOffline
	}
	return c.enqueueInputJSON(f)
}

// SendTunnelToDaemon 把一条已编码的调试隧道帧路由给某机器。
//
// 走隧道专属队列：既不像控制面那样满即断连（会连坐会话态与审批），也不像 PTY output 那样
// 满即丢帧（字节流丢一个字节就是内容损坏），而是满则等——见 conn.go 的 enqueueTunnel。
// 机器不在线、或这台机器的 daemon 没声明隧道能力，都返回 false，由调用方诚实告知，不静默丢。
func (h *Hub) SendTunnelToDaemon(machineID string, frame []byte) bool {
	h.mu.RLock()
	c, ok := h.daemons[machineID]
	h.mu.RUnlock()
	if !ok || !c.debugTunnelCap {
		return false
	}
	return c.enqueueTunnel(frame)
}

func (h *Hub) SendEgressToDaemon(machineID string, frame []byte) bool {
	conn, ok := h.DaemonConn(machineID)
	return ok && conn.mcpEgressCap && conn.enqueueTunnel(frame)
}

func (h *Hub) DaemonEgressState(machineID string) (online, capable bool) {
	conn, ok := h.DaemonConn(machineID)
	return ok, ok && conn.mcpEgressCap
}

// DaemonSupportsDebugTunnel 报告在线 daemon 是否声明了调试隧道能力。
// 机器不在线也返回 false——调用方对「离线」与「版本不支持」要给不同的话术。
func (h *Hub) DaemonSupportsDebugTunnel(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.debugTunnelCap
}

// DaemonSupportsCachePutTagging reads only the current authenticated connection.
// Old/replaced/offline daemons have no inherited capability.
func (h *Hub) DaemonSupportsCachePutTagging(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.cachePutTaggingCap
}

// DaemonSupportsDebugPorts 报告在线 daemon 是否认得「列一下在监听的端口」。
// 机器不在线也返回 false——调用方对「离线」与「版本过旧」要给不同的话术。
func (h *Hub) DaemonSupportsDebugPorts(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.debugPortsCap
}

// DaemonSupportsTermCompose 报告在线 daemon 是否认得「把一整条草稿填进输入行」。
// 旧 daemon 不声明 → relay 立即回「版本过旧」，不发一个会被静默忽略的帧让用户以为已经填进去了。
func (h *Hub) DaemonSupportsTermCompose(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termComposeCap
}

// DaemonSupportsEndActionTool 报告在线 daemon 的会话内工具里有没有 end_action。
// 「请主对话写收尾记录」要靠它：旧 daemon 上的主对话看不到这个工具，送过去的请求它答不了。
func (h *Hub) DaemonSupportsEndActionTool(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.endActionToolCap
}

// DaemonSupportsReleaseJob 报告某机器当前连接的 daemon 是否在线且声明了 release-job.v1（能执行发布任务）。
func (h *Hub) DaemonSupportsReleaseJob(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.releaseJobCap
}

// DaemonSupportsSecretDelivery 报告某机器当前连接是否协商了 secret.delivery.v1（汇流 KY）：daemon 能安全保管
// 交付值，且本 relay 开着密钥请求。没协商的机器一帧 secret.* 都不发。
func (h *Hub) DaemonSupportsSecretDelivery(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.secretDeliveryCap
}

// DaemonSupportsSecretEligible 报告在线 daemon 是否按会话上报可交付位（hello.Caps = secret.eligible.v1）。
// 旧 daemon 不声明：relay 回落「厂商 + TUI」的旧规则。
func (h *Hub) DaemonSupportsSecretEligible(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.secretEligibleCap
}

// DaemonSupportsAgentQuota 报告在线 daemon 是否声明额度协议。旧 daemon 会静默忽略未知帧，
// relay 必须在下发前据 capability 识别并立即回 unsupported，不能让 web 把超时误当 0%。
func (h *Hub) DaemonSupportsAgentQuota(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.quotaCap
}

// DaemonSupportsAgentSayHi 报告在线 daemon 是否声明了定时问候协议。Say Hi 会真实消耗一次
// provider 请求，旧 daemon 绝不能收到未知帧后被 relay 误记为已执行，故与额度读取一样显式协商。
func (h *Hub) DaemonSupportsAgentSayHi(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.sayHiCap
}

// DaemonSupportsAgentInstall 报告这台 daemon 会不会执行「请求安装智能体」（自管安装）。
// 不会的一帧都不发：旧 daemon 静默丢掉不认识的帧，用户点了安装却永远没有下文。
func (h *Hub) DaemonSupportsAgentInstall(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.agentInstallCap
}

// DaemonSupportsAgentInstallV2 报告这台 daemon 能不能装安装表里的每一家（旧 daemon 只能装 DSH）。
// 非 DSH 的安装帧只发给声明了它的 daemon；否则当场回 daemon_upgrade，不白等超时。
func (h *Hub) DaemonSupportsAgentInstallV2(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.agentInstallV2Cap
}

// DaemonSupportsActionWorkdir 报告这台 daemon 会不会做受控工作流行动的工作目录操作。
// 不会的一帧都不发，当场回「这台机器需要升级」。
func (h *Hub) DaemonSupportsActionWorkdir(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.actionWorkdirCap
}

// DaemonSupportsWorkspaceJail reports whether the daemon enforces effective workspace roots.
func (h *Hub) DaemonSupportsWorkspaceJail(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.workspaceJailCap
}

// DaemonSupportsShellProfiles 报告当前连接是否会消费并校验 shellProfile。非空 profile 只能发给
// 明确声明该能力的 daemon，避免旧版本忽略字段后产生“点 PowerShell、实际开 CMD”的假成功。
func (h *Hub) DaemonSupportsShellProfiles(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.shellProfilesCap
}

// DaemonOnline 报告某机器当前是否有活动 daemon 连接。
func (h *Hub) DaemonOnline(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.daemons[machineID]
	return ok
}

// OnlineDaemonSet 返回当前有活 daemon 连接的机器 ID 集合快照（一次 RLock）。
// [fix: live-WS 护栏] 供 sweepStaleAndReap 在 **registry 锁外**先取 hub 存活快照，据以门控离线/挂起
// 判定——避免在 registry.mu 内回调 hub.DaemonOnline 造成 registry.mu↔hub.mu 嵌套加锁（潜在死锁）。
func (h *Hub) OnlineDaemonSet() map[string]struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make(map[string]struct{}, len(h.daemons))
	for id := range h.daemons {
		out[id] = struct{}{}
	}
	return out
}

// DaemonConn 返回某机器当前登记的 daemon 连接（跨机路由记发起连接用）：
// = daemonReadLoop 正在读的那条连接（发起 remote.* 请求的连接），供 remoteReqRouter 定向回投。
func (h *Hub) DaemonConn(machineID string) (*wsConn, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return c, ok
}

// sendToDaemonConn 把一帧只发给指定 daemon 连接（仿 sendToWebConn）：连接仍在册（未被
// 重连替换 / 未断开）才投递，返回是否成功。用于跨机响应「定向回发起 daemon 连接」——发起 daemon 已断 / 重连
// （旧连接不在册）→ 诚实丢弃（false），绝不回退广播 / 误投别的机器。
func (h *Hub) sendToDaemonConn(conn *wsConn, f wire.Frame) bool {
	if conn == nil {
		return false
	}
	h.mu.RLock()
	registered := false
	for _, c := range h.daemons {
		if c == conn {
			registered = true
			break
		}
	}
	h.mu.RUnlock()
	if !registered {
		return false
	}
	return conn.enqueue(f)
}

// addWeb / removeWeb 管理 web 订阅集合。c.actor 应在 addWeb 前已设好（多租定向广播按它过滤）。
func (h *Hub) addWeb(c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.webs[c] = struct{}{}
}

func (h *Hub) removeWeb(c *wsConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.webs, c)
}

// sendToWebConn 把一帧只发给指定 web 连接：连接仍在册才投递，返回是否成功
// （连接已断 / 已注销 → false）。用于文件内容响应的「定向回发起连接」，杜绝机器级广播泄露给收窄 grantee。
func (h *Hub) sendToWebConn(conn *wsConn, f wire.Frame) bool {
	if conn == nil {
		return false
	}
	h.mu.RLock()
	_, ok := h.webs[conn]
	h.mu.RUnlock()
	if !ok {
		return false
	}
	return conn.enqueue(f)
}

// WebClientCount 数某个账号此刻有几条在线的 web 连接：agent 的申请「存下来了」
// 与「推给了在线网页」由它区分开——0 条时说「人不在线」，而不是假装推送过。
// DecisionKindsClientCount 数这个账号在线、且声明了 caps=decision-kinds 的网页连接——只有它们收得到待看记录的帧，
// 也只有它们能回报真实展示（inbox.surfaced）。
func (h *Hub) DecisionKindsClientCount(actor string) int {
	if actor == "" {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for c := range h.webs {
		if c.actor == actor && c.decisionKinds {
			n++
		}
	}
	return n
}

func (h *Hub) WebClientCount(actor string) int {
	if actor == "" {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for c := range h.webs {
		if c.actor == actor {
			n++
		}
	}
	return n
}

// snapshotWebs 取当前 web 连接快照（持锁拷出，回调期间不持锁，避免 enqueue 阻塞拖住 hub）。
func (h *Hub) snapshotWebs() []*wsConn {
	h.mu.RLock()
	defer h.mu.RUnlock()
	conns := make([]*wsConn, 0, len(h.webs))
	for c := range h.webs {
		conns = append(conns, c)
	}
	return conns
}

// BroadcastFiltered 把同一帧推给「allow(actor) 为真」的 web 连接（多租定向）。
// 会话事件 / 机器级事件用它按 owner 过滤，他人连接收不到。
func (h *Hub) BroadcastFiltered(f wire.Frame, allow func(actor string) bool) {
	h.BroadcastFilteredExcept(f, nil, allow)
}

// BroadcastFilteredConn 同 BroadcastFiltered，但判定能看到整条连接（用于按连接声明的能力过滤，
// 如只给声明了 caps=decision-kinds 的网页发待看记录的帧）。
func (h *Hub) BroadcastFilteredConn(f wire.Frame, allow func(c *wsConn) bool) {
	for _, c := range h.snapshotWebs() {
		if allow(c) {
			c.enqueue(f)
		}
	}
}

// BroadcastFilteredExcept 同 BroadcastFiltered，但跳过 except 指定的连接（nil=不跳过）。
// term.size 尺寸通告用它排除发送者——发送者是尺寸的来源（controller），回声只会浪费带宽，
// 且让「收到 term.size = 他端在控制」的客户端语义保持干净（无需自比对去回声）。
func (h *Hub) BroadcastFilteredExcept(f wire.Frame, except *wsConn, allow func(actor string) bool) {
	for _, c := range h.snapshotWebs() {
		if c == except {
			continue
		}
		if allow(c.actor) {
			c.enqueue(f)
		}
	}
}

// BroadcastPerWebConn 同 BroadcastPerWeb，但 build 能看到连接本身（按连接声明的能力选内容）。
func (h *Hub) BroadcastPerWebConn(build func(c *wsConn) (wire.Frame, bool)) {
	for _, c := range h.snapshotWebs() {
		if f, ok := build(c); ok {
			c.enqueue(f)
		}
	}
}

// BroadcastWebConns 把同一帧推给 allow 放行的 web 连接。
func (h *Hub) BroadcastWebConns(f wire.Frame, allow func(c *wsConn) bool) {
	for _, c := range h.snapshotWebs() {
		if allow(c) {
			c.enqueue(f)
		}
	}
}

// BroadcastPerWeb 给每条 web 连接按其 actor **单独构建**一帧再推（快照类，每人内容不同）。
// build 返回 (frame, ok)，ok=false（构建失败）则跳过该连接。
func (h *Hub) BroadcastPerWeb(build func(actor string) (wire.Frame, bool)) {
	for _, c := range h.snapshotWebs() {
		if f, ok := build(c.actor); ok {
			c.enqueue(f)
		}
	}
}

// BroadcastPTYOutput 把一段 PTY 输出按会话 owner 定向直播给 web：
//   - 协商了二进制子流（c.termBinary）的 web 连接 → 走 PTY 二进制队列（去 base64、满则丢中间保最新、不断连）；
//   - 未协商的 web 连接 → 回落 base64 over JSON（buildJSON 懒构建，复用既有 broadcastSessionEvent 队列语义）。
//
// allow 做 owner/会话可见性守门（与 JSON 路完全一致）。binEnc 是已编码好的二进制帧（含 sessionId 头 + seq），
// buildJSON 仅在有 base64-only 连接时调一次（避免给全二进制连接白编码 base64）。
// sessionID 供 watch 门控：声明过 term.watch 的连接只收观看中会话的字节（二进制/
// base64 两路同门），未声明的旧 web 恒全量——安全守门在 allow，watch 只做**收窄**，不放大可见性。
// seq 供端到端流控记账：admitPTY 对「在途已超上限」的 (conn,session) 跳过入队
// （丢新帧→seq 缺口→web resync 自愈），从端到端上界住弱链路内核缓冲膨胀；未启用 ack 的连接恒放行。
// SessionHasViewer 报告该会话当前有没有「真能收到字节的 web 观众」。
//
// 判据与 BroadcastPTYOutput 的前两道门**同源**（allow 可见性 + termWatchAllows 观看声明）——两处若各写
// 一遍必然漂移（计了费却没投递 / 反之）。故计费门与投递门共用本函数，改判据只改这一处。
//
// **不含 admitPTY**：那是逐帧流控（在途超上限丢新帧、web 靠 seq 缺口 resync 自愈），丢的是弱链路上的
// 个别帧，人还在看——不该因流控丢包就不计费。本函数只答「有没有人在看」，不答「这一帧送没送到」。
//
// 未声明过 term.watch 的旧 web 恒真（见 termWatchAllows）→ 有旧 web 连着即视为有观众、照常计费。
// **宁可多计不可少计**：对我们不利的方向才是安全方向。
func (h *Hub) SessionHasViewer(sessionID string, allow func(actor string) bool) bool {
	for _, c := range h.snapshotWebs() {
		if allow(c.actor) && c.termWatchAllows(sessionID) {
			return true
		}
	}
	return false
}

func (h *Hub) BroadcastPTYOutput(sessionID string, seq int64, binEnc []byte, buildJSON func() (wire.Frame, bool), allow func(actor string) bool) {
	h.broadcastPTYOutputTo(sessionID, seq, binEnc, buildJSON, func(c *wsConn) bool { return allow(c.actor) })
}

func (h *Hub) broadcastPTYOutputTo(sessionID string, seq int64, binEnc []byte, buildJSON func() (wire.Frame, bool), allow func(*wsConn) bool) {
	var jsonFrame wire.Frame
	jsonBuilt, jsonOK := false, false
	for _, c := range h.snapshotWebs() {
		if !allow(c) {
			continue
		}
		if !c.termWatchAllows(sessionID) {
			continue
		}
		if !c.admitPTY(sessionID, seq, len(binEnc)) {
			continue
		}
		if c.termBinary {
			c.enqueuePTYBinary(binEnc)
			continue
		}
		// base64-only 连接：懒构建 JSON term.output 一次。
		if !jsonBuilt {
			jsonFrame, jsonOK = buildJSON()
			jsonBuilt = true
		}
		if jsonOK {
			c.enqueue(jsonFrame)
		}
	}
}

// WebActors 返回当前在线 web 连接的去重 actor 集（公告广播后给在线角标逐 actor 纠偏）。
func (h *Hub) WebActors() []string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[string]struct{}, len(h.webs))
	out := make([]string, 0, len(h.webs))
	for c := range h.webs {
		if c.actor == "" {
			continue
		}
		if _, ok := seen[c.actor]; ok {
			continue
		}
		seen[c.actor] = struct{}{}
		out = append(out, c.actor)
	}
	return out
}

// HasWebActor 报告该 actor 此刻是否有在线的 web / App 连接。用作「用户在场」判据：在场时产生的
// 会话知会类通知落库即已读（见 notify.EmitInput.Read），不给正在看屏幕的人再堆未读角标。
func (h *Hub) HasWebActor(actor string) bool {
	if actor == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.webs {
		if c.actor == actor {
			return true
		}
	}
	return false
}

// WebCount 返回当前 web 订阅者数（运维 / 测试用）。
func (h *Hub) WebCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.webs)
}

// DaemonCount 返回当前活动 daemon 连接数（metrics ws_connections{kind=daemon}）。
func (h *Hub) DaemonCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.daemons)
}

func (h *Hub) DaemonSupportsSmallAttachment(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.smallAttachmentCap
}

// DaemonSupportsTTYEffort 报告这台机器的 daemon 会不会把交互会话的深度真实拼进启动参数。
func (h *Hub) DaemonSupportsTTYEffort(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.ttyEffortCap
}

// DaemonSupportsTTYModel 报告这台机器的 daemon 会不会把交互会话所选模型真实拼进启动参数。
func (h *Hub) DaemonSupportsTTYModel(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.ttyModelCap
}

// DaemonSupportsModelKey 报告这台机器的 daemon 是否声明了 model.key.v1（输出规范键）。
// 没声明（或不在线）的当旧 daemon：收入口换算、发送边界按目录查回原生值。
func (h *Hub) DaemonSupportsModelKey(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.modelKeyCap
}

func (h *Hub) DaemonSupportsACPModel(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.acpModelCap
}

func (h *Hub) DaemonSupportsACP(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.agentACPCap
}

// DaemonSupportsDSHACP：这台机器的 daemon 声明了 agent.dsh.acp.v1。relay 只在它为真时对 DSH 填 Transport=acp。
func (h *Hub) DaemonSupportsDSHACP(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.dshACPCap
}

// DaemonSupportsOpencodeEffort 报告这台机器的 daemon 支持 OpenCode 2.x 的按模型深度
// （opencode.effort.v1）：旧版本即使声明了 tty.effort.v1，也不会切档 / 读回 OpenCode 的深度。
func (h *Hub) DaemonSupportsOpencodeEffort(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.opencodeEffortCap
}

// DaemonSupportsTermSubmit：这台机器的 daemon 认得 term.submit（自己计停顿、读屏确认提交）。
func (h *Hub) DaemonSupportsTermSubmit(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termSubmitCap
}

// DaemonSupportsTermMenuResult：这台机器的 daemon 会对带 requestId 的 term.menu.select 回 term.menu.result。
func (h *Hub) DaemonSupportsTermMenuResult(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termMenuResultCap
}

// DaemonSupportsMenuApproval：这台机器的 daemon 给命令审批菜单打 approval 标记。
func (h *Hub) DaemonSupportsMenuApproval(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.menuApprovalCap
}

// DaemonSupportsConvAnswer：这台机器的 daemon 认 conv.answer，并对每一条都回 conv.answer.result。
func (h *Hub) DaemonSupportsConvAnswer(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.convAnswerCap
}

func (h *Hub) DaemonSupportsConvAnswerForward(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.convAnswerCap && c.convAnswerForwardCap
}

// DaemonSupportsSwitchModel：这台机器的 daemon 会处理 session.switch-model（中途换模型 / 思考深度）。
func (h *Hub) DaemonSupportsSwitchModel(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.switchModelCap
}

func (h *Hub) DaemonSupportsACPSwitch(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.acpSwitchCap
}

// DaemonSupportsOpenCodeSwitch：这台机器的 daemon 能在 OpenCode 2.x 对话中换模型。
func (h *Hub) DaemonSupportsOpenCodeSwitch(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.opencodeSwitchCap
}

// DaemonSupportsTermPaste reports whether the current connection accepts paste intent.
func (h *Hub) DaemonSupportsTermPaste(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termPasteCap
}

// DaemonSupportsTermInputReceipt：这台机器的 daemon 会对带 requestId 的 term.input 回 term.input.result。
func (h *Hub) DaemonSupportsTermInputReceipt(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termInputReceiptCap
}

func (h *Hub) DaemonSupportsMemberEvents(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.memberEventsCap
}

func (h *Hub) DaemonSupportsInitialDelivery(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.initialDeliveryCap
}

func (h *Hub) DaemonSupportsTermDeliver(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap
}

// DaemonSupportsTermDeliverGuard 只相信当前连接在 hello 中声明的守卫能力。
func (h *Hub) DaemonSupportsTermDeliverGuard(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap && c.termDeliverGuardCap
}

// DaemonSupportsTermDeliverJoin 只相信当前连接声明的「忙时并入本轮」能力。
// 旧 daemon 不声明 → relay 一律按「不能插话」处理，给出明确的等待原因，不静默。
func (h *Hub) DaemonSupportsTermDeliverJoin(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap && c.termDeliverJoinCap
}

// Native queue admission must never silently fall back to an older daemon.
func (h *Hub) DaemonSupportsTermDeliverNativeQueue(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap && c.termDeliverNativeQueueCap
}

// DaemonSupportsQueueWithdraw：这台机器的 daemon 能把 Claude 排队里的话整体撤回（term.queue.withdraw）。
func (h *Hub) DaemonSupportsQueueWithdraw(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termQueueWithdrawCap
}

// DaemonSupportsCodexAppServer：这台机器的 daemon 的 codex 对话走官方接口：强制送达带
// TermInput.Intent=force_queued，由 daemon 打断当前一轮后把 codex 排队里的那条单独发出。
func (h *Hub) DaemonSupportsCodexAppServer(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.codexAppServerCap
}

// DaemonSupportsClaudeForceEsc：这台机器的 daemon 能先把钩子待取的消息放进 Claude 的排队，再按一次立即发送键（Ctrl+X Ctrl+S）。
func (h *Hub) DaemonSupportsClaudeForceEsc(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.claudeForceEscCap
}

// DaemonSupportsTermDeliverCommand 只相信当前连接声明的「斜杠命令不开轮」能力。
func (h *Hub) DaemonSupportsTermDeliverCommand(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap && c.termDeliverCommandCap
}

// DaemonSupportsTermDeliverShell 只相信当前连接声明的「用户命令（Kind=shell）」能力；没声明的 daemon 按普通消息发。
func (h *Hub) DaemonSupportsTermDeliverShell(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.termDeliverCap && c.termDeliverShellCap
}

// DaemonSupportsAgentRuntime 只认当前在线连接的 runtime.v1 能力。
func (h *Hub) DaemonSupportsAgentRuntime(machineID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	c, ok := h.daemons[machineID]
	return ok && c.agentRuntimeCap
}
