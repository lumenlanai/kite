package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

// mcp_identity.go —— 本机 MCP 连接的**会话身份凭据**（牵线 SEC-MCPID）。
//
// 此前桥 hello 里的 sessionId 是自报的、不带任何密钥，daemon 直接信：同一台机器上任何能连上
// MCP unix socket 的进程（别的行动、被注入的成员……）发一行 hello 就能冒充本机任一会话，
// 绕过所有「只认某个会话」的判断。socket 是 0600 只防了别的系统用户，防不了同用户的其它进程。
//
// 现在 daemon 起每个会话时生成一次性会话密钥，只经该会话进程的环境（以及不进 argv 的配置）交给
// MCP 桥；桥 hello 时必须带上，daemon 常量时间比对通过才把连接绑到这个会话 id。在此之上：
//   - Linux / macOS 再核对 unix socket 对端 PID 属于该会话的进程树（SO_PEERCRED / LOCAL_PEERPID）。
//     密钥一旦被同机别的进程从 /proc/<pid>/environ 偷到，没有这一道仍能冒充；有了它，
//     冒充者还得先进到那个会话自己的进程树里。
//   - 不带密钥 / 密钥不符 / 会话已结束：一律拒绝绑定并断开，不回落成「信任自报」。
//
// 密钥只存在内存里：不落盘、不进日志（日志里只出现会话 id）、不进归档与会话记录；
// 会话进程退出（或同一会话 id 被重新拉起）即作废。

// mcpSessionKeyEnv 是把会话密钥交给 MCP 桥 / wait-events 命令的环境变量名（插件的子命令也读它）。
const mcpSessionKeyEnv = daemonext.SessionKeyEnv

// mcpIdentityBindWait 是 hello 比对时等「会话进程 PID 登记完」的上限：
// PTY 刚 fork 出来、bindPID 还没落地的那一瞬，桥不可能已经起来，但留一道有界等待比放行安全。
const mcpIdentityBindWait = 3 * time.Second

// mcpIdentityRejection 是对外统一的拒绝文案：不区分「没有这个会话」「密钥错」「不在进程树里」，
// 免得给冒充者当探测口。
const mcpIdentityRejection = "这个会话需要在云鸢里重新打开，才能继续使用云鸢的功能。"

// mcpAnonymousRejection 是匿名连接调工具时的统一回复。
const mcpAnonymousRejection = "云鸢的功能只能在云鸢里打开的会话中使用。"

var errMCPIdentityRejected = errors.New("mcp session identity rejected")

// mcpIdentity 是一个会话当前有效的身份凭据。只存密钥的哈希，原文只在 issue 时交给调用方一次。
type mcpIdentity struct {
	liveConns          atomic.Int32
	identityFailures   atomic.Int32  // failed identity reads, for the log
	registrations      atomic.Uint64 // times relay has registered the session
	toolsListedAt      atomic.Int64  // Unix nanoseconds at the first tools/list response flush.
	toolsListReady     chan struct{}
	firstPromptAt      atomic.Int64 // Unix milliseconds at the first UserPromptSubmit.
	firstPromptSettled atomic.Bool
	sessionID          string
	keyHash            [sha256.Size]byte
	expectTree         bool
	// profile 是 daemon 起这个会话 / 调用时就定下的工具档（"" = 既有会话工具面，lead / memory / worker 是收窄的档）。
	// 工具档以这里登记的为准，不信桥 hello 里自报的——否则拿着一次性调用身份的进程省掉 toolProfile，
	// 就能把收窄的工具面换成完整的（牵线 SEC-MCPID 审查）。
	profile string
	// secretEligible 由 daemon 按核对记录在起会话时设定，hello 的自报字段无法修改。
	// 投递还需要进程树核对能力，由 expectTree 表示。
	secretEligible bool
	// secretIneligible 只用于说明不能接收密钥的原因。
	secretIneligible string
	// dshAskEligible is issued by the DSH ACP spawn path before handshake.
	// It describes tool discovery, independent of the later session registration.
	dshAskEligible bool
	// actionRole 是 relay 签发给这个会话的行动角色（SessionStart.ActionRole），由 daemon 起会话时定下，
	// hello 自报的任何字段都改不了它。它只用来**收紧**：向 relay 查身份失败时，凭它把行动里的会话
	// 按最严格的执行体档处理；绝不据此放宽任何权限（授权的权威仍在 relay）。
	actionRole wire.ActionRole
	// agentLocale 是起会话时 relay 带下的智能体语言（SessionStart.AgentLocale）；空 = 旧 relay 没带。
	agentLocale string
	// spawned marks a PTY or ACP session identity (markActionRole ran), not a one-shot call.
	spawned  bool
	registry *mcpIdentityRegistry

	mu        sync.Mutex
	rootPID   int
	rootStart time.Time     // 根进程启动时间：核对时对不上就是 PID 被复用，拒绝
	bound     chan struct{} // bindPID 后关闭
}

// mcpIdentityRegistry 保存本 daemon 所有在世会话的身份凭据。
type mcpIdentityRegistry struct {
	mu   sync.Mutex
	byID map[string]*mcpIdentity
	// onRelease 在一份**仍是当前的**凭据被作废时调用（会话进程退出 / spawn 失败）：交给这份凭据的密钥值随之作废。
	onRelease func(*mcpIdentity)
	// onCatalogRelease removes remote facts for this identity.
	onCatalogRelease func(*mcpIdentity)
	// onSpawn runs for a session identity before its process starts.
	// Set once by newMCPServer before any session is issued.
	onSpawn func(sessionID string)
	// onRegistered runs once relay has registered the session. Set once, with onSpawn.
	onRegistered func(sessionID string)
	// onListed 在一份凭据的连接第一次写出 tools/list 响应之后调用（云鸢工具已接上）。
	// 由会话主管在起任何会话之前设一次。
	onListed func(ident *mcpIdentity)
}

// catalogSessions lists the sessions whose remote catalogs a tools/list of theirs would read.
func (r *mcpIdentityRegistry) catalogSessions() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	idents := make([]*mcpIdentity, 0, len(r.byID))
	for _, ident := range r.byID {
		idents = append(idents, ident)
	}
	r.mu.Unlock()
	var ids []string
	for _, ident := range idents {
		ident.mu.Lock()
		if ident.spawned {
			ids = append(ids, ident.sessionID)
		}
		ident.mu.Unlock()
	}
	return ids
}

func newMCPIdentityRegistry() *mcpIdentityRegistry {
	return &mcpIdentityRegistry{byID: make(map[string]*mcpIdentity)}
}

// issue 为 sessionID 签发一把新密钥（旧的立即作废），返回凭据句柄与密钥原文。
// expectTree=true 表示这个会话的进程 PID 随后会经 bindPID 登记，hello 比对时要核对对端在其进程树内。
func (r *mcpIdentityRegistry) issue(sessionID string, expectTree bool) (*mcpIdentity, string, error) {
	return r.issueWithProfile(sessionID, expectTree, "")
}

// issueWithProfile 同 issue，另登记这个会话 / 调用应有的工具档。
func (r *mcpIdentityRegistry) issueWithProfile(sessionID string, expectTree bool, profile string) (*mcpIdentity, string, error) {
	if r == nil || sessionID == "" {
		return nil, "", errors.New("mcp identity: 缺少会话 id")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", fmt.Errorf("mcp identity: 生成会话密钥失败: %w", err)
	}
	key := base64.RawURLEncoding.EncodeToString(raw)
	ident := &mcpIdentity{
		sessionID:      sessionID,
		keyHash:        sha256.Sum256([]byte(key)),
		expectTree:     expectTree,
		profile:        profile,
		bound:          make(chan struct{}),
		toolsListReady: make(chan struct{}),
		registry:       r,
	}
	r.mu.Lock()
	r.byID[sessionID] = ident
	r.mu.Unlock()
	return ident, key, nil
}

// bindPID 登记 sessionID 当前凭据对应的会话进程 PID（进程树的根）。只认第一次登记：
// codex 对话先起 app-server 并登记它，随后起的 --remote 终端再来登记时不改根。
func (r *mcpIdentityRegistry) bindPID(sessionID string, pid int) {
	r.bindRoot(sessionID, pid, false)
}

// rebindPID 把 sessionID 当前凭据的进程树根换成 pid。只给 daemon 自己起的、承载 MCP 服务的进程用：
// codex 对话的 app-server 断线重起后换了进程，旧的那把连同它起的桥已整组收掉，根要跟到新进程上。
// 核对口径不变：对端仍须在根进程树内，根进程仍做启动时间核对。
func (r *mcpIdentityRegistry) rebindPID(sessionID string, pid int) {
	r.bindRoot(sessionID, pid, true)
}

func (r *mcpIdentityRegistry) bindRoot(sessionID string, pid int, replace bool) {
	if r == nil || pid <= 0 {
		return
	}
	r.mu.Lock()
	ident := r.byID[sessionID]
	r.mu.Unlock()
	if ident == nil {
		return
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	if ident.rootPID != 0 && !replace {
		return
	}
	first := ident.rootPID == 0
	ident.rootPID = pid
	ident.rootStart = time.Time{}
	if start, ok := mcpProcStartTime(pid); ok {
		ident.rootStart = start
	}
	if first {
		close(ident.bound)
	}
}

// release 作废一份凭据。只在登记表里仍是这一份时才删——同一会话 id 被重新拉起后，
// 旧进程迟到的收尾不能把新进程的凭据一并作废。幂等。
func (r *mcpIdentityRegistry) release(ident *mcpIdentity) {
	if r == nil || ident == nil {
		return
	}
	r.mu.Lock()
	current := r.byID[ident.sessionID] == ident
	if current {
		delete(r.byID, ident.sessionID)
	}
	hook := r.onRelease
	r.mu.Unlock()
	if r.onCatalogRelease != nil {
		r.onCatalogRelease(ident)
	}
	if hook != nil {
		// 不论是不是当前那份都通知：密钥请求只认签发时那一份凭据，非当前的那份名下也可能还挂着请求。
		hook(ident)
	}
}

// setOnRelease 登记凭据作废回调（daemon 装配密钥交付时设一次）。
func (r *mcpIdentityRegistry) setOnRelease(fn func(*mcpIdentity)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.onRelease = fn
	r.mu.Unlock()
}

// lookup 取会话当前的凭据（没有返回 nil）。只供 daemon 内部判断用，不做任何身份核对。
func (r *mcpIdentityRegistry) lookup(sessionID string) *mcpIdentity {
	if r == nil || sessionID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byID[sessionID]
}

// strictKeyLookup 常量时间核对会话密钥，返回这份凭据（不做任何对端核对）。
func (r *mcpIdentityRegistry) strictKeyLookup(sessionID, key string) *mcpIdentity {
	var ident *mcpIdentity
	if r != nil {
		r.mu.Lock()
		ident = r.byID[sessionID]
		r.mu.Unlock()
	}
	presented := sha256.Sum256([]byte(key))
	var want [sha256.Size]byte
	if ident != nil {
		want = ident.keyHash
	}
	if subtle.ConstantTimeCompare(presented[:], want[:]) != 1 || ident == nil || key == "" {
		return nil
	}
	return ident
}

// markSecretEligible 把一份凭据标成「可以交付密钥」。只在签发之后、会话进程起来之前由 daemon 调用。
func (ident *mcpIdentity) markSecretEligible() {
	if ident != nil {
		ident.mu.Lock()
		ident.secretEligible = true
		ident.mu.Unlock()
	}
}

// markSecretIneligible 在签发后、进程启动前记录不能接收密钥的原因。
func (ident *mcpIdentity) markSecretIneligible(reason string) {
	ident.mu.Lock()
	ident.secretIneligible = reason
	ident.mu.Unlock()
}

func resetSecretDelivery(ident *mcpIdentity) {
	if ident == nil {
		return
	}
	ident.mu.Lock()
	ident.secretEligible = false
	ident.secretIneligible = ""
	ident.mu.Unlock()
}

// markDSHAskEligible is only set by daemon-owned DSH ACP spawn, before Start.
func (ident *mcpIdentity) markDSHAskEligible() {
	if ident != nil {
		ident.mu.Lock()
		ident.dshAskEligible = true
		ident.mu.Unlock()
	}
}

func (ident *mcpIdentity) isDSHAskEligible() bool {
	if ident == nil {
		return false
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	return ident.dshAskEligible
}

// markActionRole 记下这个会话在行动里的角色。只在签发之后、会话进程起来之前由 daemon 调用。
func (ident *mcpIdentity) markActionRole(role wire.ActionRole) {
	if ident != nil {
		ident.mu.Lock()
		ident.actionRole = role
		ident.spawned = true
		ident.mu.Unlock()
		if r := ident.registry; r != nil && r.onSpawn != nil {
			go r.onSpawn(ident.sessionID)
		}
	}
}

// markAgentLocale 记下起会话时 relay 带下的语言。与 markActionRole 同时机调用。
func (ident *mcpIdentity) markAgentLocale(locale string) {
	if ident != nil {
		ident.mu.Lock()
		ident.agentLocale = locale
		ident.mu.Unlock()
	}
}

func (ident *mcpIdentity) localAgentLocale() string {
	if ident == nil {
		return ""
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	return ident.agentLocale
}

// localActionRole 读 markActionRole 记下的角色；空 = 这个会话不属于任何行动（或凭据已作废）。
func (ident *mcpIdentity) localActionRole() wire.ActionRole {
	if ident == nil {
		return ""
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	return ident.actionRole
}

// isSecretEligible 读这个标记。
func (ident *mcpIdentity) isSecretEligible() bool {
	if ident == nil {
		return false
	}
	ident.mu.Lock()
	defer ident.mu.Unlock()
	return ident.secretEligible && ident.expectTree
}

// verifyHello 核对一条 hello：身份属实，且 hello 里的工具档与 daemon 登记的一致；
// 返回核对通过的那份凭据（工具档取它登记的那个，不是自报的）。
func (r *mcpIdentityRegistry) verifyHello(h mcpHello, conn net.Conn, acceptedAt time.Time) (*mcpIdentity, error) {
	ident, err := r.verifyAt(h.sessionID, h.sessionKey, conn, acceptedAt)
	if err != nil {
		return nil, err
	}
	if h.toolProfile != ident.profile {
		return nil, errMCPIdentityRejected
	}
	return ident, nil
}

func (r *mcpIdentityRegistry) verifyAt(sessionID, key string, conn net.Conn, acceptedAt time.Time) (*mcpIdentity, error) {
	var ident *mcpIdentity
	if r != nil {
		r.mu.Lock()
		ident = r.byID[sessionID]
		r.mu.Unlock()
	}
	// 无论会话存在与否都做一次哈希比对，免得耗时差异泄露「这个会话 id 在不在」。
	presented := sha256.Sum256([]byte(key))
	var want [sha256.Size]byte
	if ident != nil {
		want = ident.keyHash
	}
	keyOK := subtle.ConstantTimeCompare(presented[:], want[:]) == 1
	if ident == nil || key == "" || !keyOK {
		return nil, errMCPIdentityRejected
	}
	if err := ident.verifyPeer(conn, acceptedAt); err != nil {
		return nil, err
	}
	return ident, nil
}

// verifyPeer 在平台支持时核对对端 PID 属于会话进程树。不支持（Windows、非 unix 连接）时只靠密钥。
//
// 防 PID 复用：Linux 优先用 SO_PEERPIDFD 拿到连接建立时那个确切进程的句柄，核对前后各确认一次它还活着
// 且仍是这个 PID；内核不支持时退回「对端进程启动时间不得晚于连接被接受时间」。会话进程树的根在登记时记下启动时间，
// 核对时对不上（PID 被别的进程复用）一律拒绝。
func (ident *mcpIdentity) verifyPeer(conn net.Conn, acceptedAt time.Time) error {
	uc, isUnix := conn.(*net.UnixConn)
	if !isUnix || !mcpPeerCredSupported {
		return nil
	}
	peer, err := mcpPeerCred(uc)
	if err != nil || peer.pid <= 0 {
		return errMCPIdentityRejected
	}
	defer peer.release()
	if !mcpPeerUIDAllowed(peer.uid) {
		return errMCPIdentityRejected
	}
	if peer.alive != nil {
		if !peer.alive() {
			return errMCPIdentityRejected
		}
	} else if mcpPeerStartedAfter(peer.startTime, acceptedAt) {
		return errMCPIdentityRejected
	}
	if !ident.expectTree {
		return nil
	}
	select {
	case <-ident.bound:
	case <-time.After(mcpIdentityBindWait):
		return errMCPIdentityRejected
	}
	ident.mu.Lock()
	root, rootStart := ident.rootPID, ident.rootStart
	ident.mu.Unlock()
	if !rootStart.IsZero() {
		if cur, ok := mcpProcStartTime(root); !ok || !cur.Equal(rootStart) {
			return errMCPIdentityRejected
		}
	}
	if !mcpPIDWithinTree(peer.pid, root) {
		return errMCPIdentityRejected
	}
	if peer.alive != nil && !peer.alive() {
		return errMCPIdentityRejected // 遍历进程树期间对端退出了：PID 可能已被复用，结论作废
	}
	return nil
}

// mcpPeerStartedAfter：对端进程启动时间晚于连接被接受时间（留 2 秒时钟余量）= 它不可能是发起这条连接的那个进程。
func mcpPeerStartedAfter(start, acceptedAt time.Time) bool {
	return !start.IsZero() && start.After(acceptedAt.Add(2*time.Second))
}

// nearestSessionRoot 沿 pid 的父链向上找离它最近的已登记会话根。只认最近，是为了防嵌套：
// 一个对话里手工又起了另一个云鸢对话时，内层会话根更近，外层对话的请求不能取到值。
// 返回凭据、根 PID 与登记时的根启动时间；没有已登记根时返回 false。
func (r *mcpIdentityRegistry) nearestSessionRoot(pid int) (*mcpIdentity, int, time.Time, bool) {
	if r == nil || pid <= 1 {
		return nil, 0, time.Time{}, false
	}
	type rootRef struct {
		ident *mcpIdentity
		pid   int
		start time.Time
	}
	r.mu.Lock()
	roots := make([]rootRef, 0, len(r.byID))
	for _, ident := range r.byID {
		ident.mu.Lock()
		rootPID, rootStart := ident.rootPID, ident.rootStart
		ident.mu.Unlock()
		if rootPID > 1 && !rootStart.IsZero() {
			roots = append(roots, rootRef{ident: ident, pid: rootPID, start: rootStart})
		}
	}
	r.mu.Unlock()
	for depth := 0; depth < 64 && pid > 1; depth++ {
		for _, ref := range roots {
			if ref.pid == pid {
				return ref.ident, ref.pid, ref.start, true
			}
		}
		parent, ok := mcpParentPID(pid)
		if !ok || parent == pid {
			return nil, 0, time.Time{}, false
		}
		pid = parent
	}
	return nil, 0, time.Time{}, false
}

// mcpPIDWithinTree 判 pid 是否 root 本身或其后代（沿父进程链向上找，深度有界）。
func mcpPIDWithinTree(pid, root int) bool {
	if root <= 1 {
		return false
	}
	for depth := 0; depth < 64 && pid > 1; depth++ {
		if pid == root {
			return true
		}
		parent, ok := mcpParentPID(pid)
		if !ok || parent == pid {
			return false
		}
		pid = parent
	}
	return pid == root
}

type mcpPeer struct {
	pid int
	uid int
	// alive 非 nil 时（Linux SO_PEERPIDFD）：确认「连接建立时那个确切进程」是否还活着；nil = 内核不支持。
	alive func() bool
	// startTime 是对端进程的启动时间（取得到才有，零值 = 未知）。
	startTime time.Time
	closeFn   func()
}

func (p mcpPeer) release() {
	if p.closeFn != nil {
		p.closeFn()
	}
}
