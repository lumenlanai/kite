package relay

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// file_req_router.go ——文件**内容**响应的「reqId→发起 web 连接」定向投递。
//
// 背景：文件内容响应（FileReadResponse.ContentB64 / FileGetResponse.GetURL / FilePutResult / FileWriteResponse /
// FileOpResult）响应侧不带可判定的绝对工作区路径，无法像 DirList/FileTree 那样按 effectiveScope.AllowsWorkspace
// 过滤。原 broadcastToOwner 按机器级 ownsMachine 广播 → 收窄 grantee 会被动收到 owner 浏览的 scope 外文件内容。
//
// 修法：web 发起文件请求时记 reqId→（发起连接 + 发起 Root + actor）；响应回来时**只定向回发起连接** +
// effectiveScope 复核（撤分享竞态 fail-closed）。reqId 未登记（连接已断 / relay 重启）→ 诚实丢弃，绝不回退机器级
// 广播（那正是泄露口）。
//
// 有界性：① 终态响应（read/get/op/write result）到达即 consume 删项；② 连接断开（dropConn）
// 清该 conn 全部登记；③ TTL 兜底清 + 硬上界 maxFileReqEntries 逐出最旧——防 record 在 fileGuard/限频**之前**登记
// 被滥用堆积内存（每项 pin 一个 *wsConn 长达 TTL）。
// 防抢占：登记项绑 actor；同 reqId 若已被**另一未过期 actor** 占用则拒覆盖（UUIDv4 下无实际可
// 利用性，纵深防御一层）。同 actor 的 put.init→put.commit 覆盖刷新仍允许。

// fileReqTTL 来源记录存活窗口：文件 op 通常秒级完成；超此清理防内存堆积（大文件下载留足余量）。
const fileReqTTL = wire.FileTransferTimeout + 2*time.Minute

// maxFileReqEntries 在途文件请求登记硬上界：达上界再 record 逐出最旧一项，防 TTL 窗口内
// 被灌爆内存。单实例 relay 正常在途文件请求远小于此。
const maxFileReqEntries = 8192

// fileReqOrigin 记一次文件请求的发起来源。
type fileReqOrigin struct {
	writeViaPut bool // Preserve file.write reply/audit while using the established OSS commit frame.
	external    func(wire.Frame)
	transferRef string
	cacheScope  string // 这一趟 relay 签发的复用范围；预览响应回来按它核对（空 = 这一趟不复用）
	conn        *wsConn
	actor       string
	owner       string // 请求授权时确认的机器 owner；完成态计费复用，避免再查 DB 失败
	ownerSet    bool   // 区分「真正无主」与尚未绑定 owner 快照
	machineID   string
	root        string // 发起时的工作区 Root（响应回来复核 effectiveScope 用）
	at          time.Time
}

// fileReqRouter 是 reqId→发起来源 的有界映射（TTL + 连接断开 + 硬上界三重回收）。
type fileReqRouter struct {
	mu  sync.Mutex
	m   map[string]fileReqOrigin
	ttl time.Duration
	now func() time.Time
}

func newFileReqRouter() *fileReqRouter {
	return &fileReqRouter{m: map[string]fileReqOrigin{}, ttl: fileReqTTL, now: time.Now}
}

// record 登记一次文件请求来源（reqId / conn 任一空 → 不登记：内部调用 / 单测直呼 onFile*Request 无 conn，
// 其响应据此被诚实丢弃，不回退广播）。
//   - 同 reqId 已被另一未过期 actor 占用 → 拒覆盖（防抢占越权）；同 actor 覆盖刷新（put.init→put.commit）允许。
//   - [LOW-1③] 达硬上界再插入 → 先逐出最旧一项。
func (r *fileReqRouter) record(reqID string, conn *wsConn, actor, machineID, root string) {
	if reqID == "" || conn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	if existing, ok := r.m[reqID]; ok && existing.actor != actor && r.now().Sub(existing.at) <= r.ttl {
		return // 另一 actor 已占用该 reqId 且未过期：拒覆盖（纵深防御）
	}
	if _, dup := r.m[reqID]; !dup && len(r.m) >= maxFileReqEntries {
		r.evictOldestLocked() // [LOW-1③] 达上界且是新键 → 逐出最旧
	}
	r.m[reqID] = fileReqOrigin{conn: conn, actor: actor, machineID: machineID, root: root, at: r.now()}
}

// get 取来源（不删——非终态响应如 put.init.response 后还有 put.commit→put.result）。过期视作无。
func (r *fileReqRouter) get(reqID string) (fileReqOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookupLocked(reqID, false)
}

// bindOwner 把授权阶段确认的 owner 冻结进在途请求。owner 可为空（真正无主），故另记 ownerSet。
// 逐字段复核 machineID，避免调用方把同 reqId 的归属绑到另一台机器。
func (r *fileReqRouter) bindOwner(reqID, machineID, owner string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.lookupLocked(reqID, false)
	if !ok || o.machineID != machineID {
		return false
	}
	o.owner, o.ownerSet = owner, true
	r.m[reqID] = o
	return true
}

// consume 取并删（终态响应到达即回收登记）。过期视作无。
func (r *fileReqRouter) consume(reqID string) (fileReqOrigin, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lookupLocked(reqID, true)
}

// dropConn 清某 web 连接的全部在途登记（连接断开即回收，不等 TTL）。
func (r *fileReqRouter) dropConn(conn *wsConn) {
	if conn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, o := range r.m {
		if o.conn == conn {
			delete(r.m, k)
		}
	}
}

func (r *fileReqRouter) lookupLocked(reqID string, remove bool) (fileReqOrigin, bool) {
	o, ok := r.m[reqID]
	if !ok {
		return fileReqOrigin{}, false
	}
	if r.now().Sub(o.at) > r.ttl {
		delete(r.m, reqID)
		return fileReqOrigin{}, false
	}
	if remove {
		delete(r.m, reqID)
	}
	return o, true
}

func (r *fileReqRouter) pruneLocked() {
	now := r.now()
	for k, o := range r.m {
		if now.Sub(o.at) > r.ttl {
			delete(r.m, k)
		}
	}
}

// evictOldestLocked 逐出 at 最早的一项（达硬上界时调）。
func (r *fileReqRouter) evictOldestLocked() {
	var oldestKey string
	var oldestAt time.Time
	first := true
	for k, o := range r.m {
		if first || o.at.Before(oldestAt) {
			oldestKey, oldestAt, first = k, o.at, false
		}
	}
	if !first {
		delete(r.m, oldestKey)
	}
}

// bindTransfer 记下这一趟预铸的中转位与签发的复用范围：响应回来时凭前者判「是不是交回了上次那份」，凭后者核对范围。
func (r *fileReqRouter) bindTransfer(reqID, machineID, ref, scope string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if o, ok := r.lookupLocked(reqID, false); ok && o.machineID == machineID {
		o.transferRef, o.cacheScope = ref, scope
		r.m[reqID] = o
	}
}

func (r *fileReqRouter) recordAgent(id, actor, machine, root string, reply func(wire.Frame)) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked()
	if len(r.m) >= maxFileReqEntries {
		return false
	}
	r.m[id] = fileReqOrigin{actor: actor, machineID: machine, root: root, external: reply, at: r.now()}
	return true
}

func (r *fileReqRouter) bindWrite(reqID, machineID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if o, ok := r.m[reqID]; ok && o.machineID == machineID {
		o.writeViaPut = true
		r.m[reqID] = o
	}
}
