package relay

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/audithash"
)

type AuditKind = ext.AuditKind

// AuditNotifySubscriptionSet records notification channel subscription changes.
const AuditNotifySubscriptionSet AuditKind = "notify.subscription_set"

const (
	AuditAdminRunRequested           = ext.AuditAdminRunRequested
	AuditAdminRunStarted             = ext.AuditAdminRunStarted
	AuditAdminRunFinished            = ext.AuditAdminRunFinished
	AuditMachineConnect    AuditKind = "machine.connect"
	AuditMachineDisconnect AuditKind = "machine.disconnect"
	AuditMachineEnroll     AuditKind = "machine.enroll"    // daemon 凭 account 身份入册、签发 per-machine token
	AuditMachineRename     AuditKind = "machine.rename"    // 用户网页给机器改显示名
	AuditMachineWorkspace  AuditKind = "machine.workspace" // 用户改机器默认工作目录（设备页 / 智能体工具）
	AuditMachineScope      AuditKind = "machine.scope"     // 用户网页改机器可驱动 agent/工作区 scope
	AuditAgentsInstall     AuditKind = "agents.install"    // 用户（或代为办事的智能体）请求云鸢在一台电脑上安装自管安装的那一家智能体
	AuditAgentsRescan      AuditKind = "agents.rescan"     // 用户网页远程触发 daemon 重探 agent
	AuditAgentSayHiRun     AuditKind = "agent.say-hi.run"  // 系统调度固定 hi：派发 / 成功 / 失败（不落模型正文）
	AuditActionGrant       AuditKind = "task.grant"        // 行动内派任务对话的授权票：签发 / 收回 / 凭票起会话（牵线 H-3）
	AuditDispatchPolicy    AuditKind = "dispatch.policy"   // 用户（或经用户同意的智能体）改账号派活分档（牵线 H-2）
	AuditTokenRevoke       AuditKind = "token.revoke"
	AuditDemoDenied        AuditKind = "demo.denied" // 演示凭证受限操作被拒（R6，demo.go）
	// AuditDecisionConfirm：应用里的本人凭确认票办事（ok）或被拒（denied，Detail 带原因码）。
	AuditDecisionConfirm AuditKind = "decision.confirm"
	AuditMachineRemove   AuditKind = "machine.remove" // 用户网页永久移除机器（吊销+标 removed+删记录）

	// C13 接入新电脑的授权进「等你决定」：凭证签发 / 电脑端提交 / 同意 / 拒绝 / 过期 / 入册 /
	// 他人编号入册。Result 记具体动作，正文只写主机名，不出现凭证与机器码。
	AuditMachineEnrollRequest AuditKind = "machine.enroll_request"

	// 调试隧道：开 / 关 / 被拒各留一条——「谁、哪台机器、哪个端口、开了多久」
	// 是这条能力的问责底座。
	AuditDebugTunnelOpen   AuditKind = "debug.tunnel.open"
	AuditDebugTunnelClose  AuditKind = "debug.tunnel.close"
	AuditDebugTunnelDenied AuditKind = "debug.tunnel.denied"
	// 把调试页上截的图连同一段话填进某个对话的输入行（未提交）。
	AuditDebugTunnelDeliver AuditKind = "debug.tunnel.deliver"
	// agent 请用户看一眼某个端口的调试页——relay 只转告，开不开由用户点。
	AuditDebugTunnelAsk     AuditKind = "debug.tunnel.ask"
	AuditSessionStart       AuditKind = ext.AuditSessionStart
	AuditConvSnapshotDenied AuditKind = "conv.snapshot.denied"
	// 陪同行动：建任务（会话第一次派出任务对话 / 新建行动 · 陪同）与主对话交接。
	AuditTaskCreate  AuditKind = "task.create"
	AuditTaskHandoff AuditKind = "task.handoff"
	// 结束一条陪同行动（ok = 已结束；asked = 已请主对话写收尾记录）。
	AuditTaskEnd AuditKind = "task.end"
	// [牵线 J1] 代号行动的档案与生命周期：建草稿、写文件、定稿、改代号、没人主持 / 接着做。
	AuditTaskDossier AuditKind = ext.AuditTaskDossier
	// AuditActionStart 是行动启动。它不再等同于「起了一把领队终端」——
	// 领队改成按需一次性调用之后，一场行动的开始不再产生任何会话。
	AuditActionStart     AuditKind = "action.start"
	AuditActionLaunchApp AuditKind = "action.launch.app"
	// 改派会换掉一场行动的执行目标或工作区，是有后果的操作，
	// 此前既不进审计也不在界面留痕：用户改完看不出改动生效没有，事后也查不到做过什么。
	AuditActionRearrange AuditKind = "action.rearrange"
	// AuditActionCancel 是用户按下「到此为止」。
	//
	// 🔴 一场行动的开始有审计，结束却没有——而「到此为止」要杀领队会话、作废名下还在跑的
	// 工单、停掉在途的领队调用、把名额还回去，是这条链上后果最大的一次人工动作。
	// 2026-09-04 排查一张停在 queued 的遗留工单时，审计里查不到那场行动何时、被谁结束，
	// 只能靠工单的 updated_at 反推。开始查得到、结束查不到，这条链就是断的。
	AuditActionCancel AuditKind = "action.cancel"
	// 关键变更的授权链：问 → 批/拒 → 领队亲自做，四个时刻各留一条。
	// 🔴 审计要答得出「谁批的、批了什么、什么时候、随后实际做了什么」；
	// 凭据与内部字段一个都不进——只有动作面码与行动/步骤 id。
	AuditActionScopeRequest AuditKind = "action.scope.request"
	AuditActionScopeApprove AuditKind = "action.scope.approve"
	AuditActionScopeDeny    AuditKind = "action.scope.deny"
	AuditActionScopeExecute AuditKind = "action.scope.execute"
	// 工作区解析与取仓库：一件活落在哪个目录，此前只有结果没有来历。
	//
	// 🔴 「这个目录是调用方给的」和「这个目录是云鸢在目标机上找出来的」后果完全不同：
	// 前者错了是调用方的事，后者错了是云鸢挑错了工作树——事后要分得清是哪一种，
	// 就得在那一刻把「走到哪一步、怎么来的」记下来。取仓库更要记：它会在**用户自己的
	// 机器上**留下一个新目录，谁让它出现的必须查得到。
	// AuditWorkflow —— 受控工作流行动的起止：谁在哪台机器上起了 / 停了一场行动。
	AuditWorkflow      AuditKind = "workflow"
	AuditSessionPrompt AuditKind = "session.prompt"
	AuditSessionStop   AuditKind = "session.stop"
	AuditSessionKill   AuditKind = "session.kill"
	AuditSessionResume AuditKind = "session.resume"       // 用户主动恢复已终结未删除会话
	AuditSessionRename AuditKind = ext.AuditSessionRename // 用户改会话标题
	AuditSessionDelete AuditKind = "session.delete"       // 用户删已结束会话
	AuditArchiveClear  AuditKind = "archive.clear"        // 用户清空当前可见归档

	AuditSessionArchive AuditKind = "session.archive" // 收起已结束会话

	// 记忆的写入与撤销：记忆会影响后续决策，来历必须查得到。
	// 手工写的、某次会话经 MCP 写的、记忆整理写的，走的都是这一条，靠 Actor / SessionID 分得清是谁。
	AuditMemoryWrite  AuditKind = ext.AuditMemoryWrite
	AuditMemoryForget AuditKind = "memory.forget"
	// 归档读取与「读过了」：归档正文是这个账号
	// 最私密的一份东西，谁在什么时候读了哪一条、读了哪一段，必须查得到。
	// 🔴 **正文一个字节都不进审计**——只记元数据（哪条、第几段、多少字节）。
	AuditMemoryArchiveRead     AuditKind = "memory.archive.read"
	AuditMemoryArchiveDigested AuditKind = "memory.archive.digested"
	AuditSessionSwitchModel    AuditKind = "session.switch-model" // 对话中途换模型 / 思考深度（C33）：谁在哪个对话里提了什么目标
	AuditPermissionDecision    AuditKind = "permission.decision"
	AuditReviewRequest         AuditKind = "review.request"       // agent 主动发起评审（等真人答复）
	AuditReviewResolve         AuditKind = ext.AuditReviewResolve // 用户答复评审（答案回流 agent 续跑）
	// shell 终端审计：shell = 该机任意 RCE，open/close 必须可查可追责
	// （谁 / 哪台机 / 何时开关 shell）。裸按键流不逐字落（同 term.input 诚实降级），会话级足够追责。
	AuditShellOpen  AuditKind = ext.AuditShellOpen  // 用户开了一个远端原生 shell 终端会话
	AuditShellClose AuditKind = ext.AuditShellClose // shell 会话结束（进程退出 / kill / 机器离线收尸）

	// AuditDaemonUpgrade —— relay 下发 daemon 自更新：谁（relay）/ 哪台机 /
	// 从哪个版本到哪个版本，可查可追责（审计红线）。
	AuditDaemonUpgrade AuditKind = "daemon.upgrade"

	// AuditDaemonRestart —— 用户从 web 触发某机 daemon 远程重启：谁 / 哪台机可查可追责。
	// kind 是 varchar 列，新增常量值无需 DB 迁移。
	AuditDaemonRestart AuditKind = "daemon.restart"

	// AuditMachineDualInstance —— 疑似同机双 daemon 实例互顶：
	// 同机活连接短窗高频被替换。tracker 侧已按 10min 去重，可安全入 hot-kind 告警。
	AuditMachineDualInstance AuditKind = "machine.dual-instance"

	// 生态互联「连接云鸢」审计：一条连接会往用户此后的
	// 每个 agent 会话里注入工具与凭据，建立 / 轮换 / 撤销必须全程可查。
	AuditAppConnectAuthorize AuditKind = ext.AuditAppConnectAuthorize // 用户在授权页点「允许」
	AuditAppConnectEstablish AuditKind = ext.AuditAppConnectEstablish // 应用凭授权码换到连接
	AuditAppConnectRotate    AuditKind = ext.AuditAppConnectRotate    // 应用侧轮换连接凭据
	AuditAppConnectRevoke    AuditKind = ext.AuditAppConnectRevoke    // 用户 / 应用断开连接
	// 一方自动连接（牵线 A 路）：自动领取 / 续领 / 重新连接的结果，以及通知产品撤销凭据被放弃。凭据绝不入审计。
	AuditAppConnectFirstParty AuditKind = ext.AuditAppConnectFirstParty
	// 远程文件中转审计：文件进出工作目录是高敏操作，actor/机器/relPath/动作必须可查。
	AuditFilePut    AuditKind = "file.put"    // 投喂：上传文件到机器工作目录
	AuditFileGet    AuditKind = "file.get"    // 取走：从机器工作目录下载文件
	AuditFileDelete AuditKind = "file.delete" // 删除工作目录内文件
	AuditFileRename AuditKind = "file.rename" // 重命名
	AuditFileMove   AuditKind = "file.move"   // 移动
	AuditFileMkdir  AuditKind = "file.mkdir"  // 新建目录
	// workspace 文件在线读写审计：预览读 / 编辑写也是访问用户机器文件，须可查。
	AuditFileRead  AuditKind = "file.read"  // 在线预览读取工作目录内文件
	AuditFileWrite AuditKind = "file.write" // 在线编辑保存工作目录内文件

	// 机器分享审计（AC-18）：owner 自主授权交付使用权 = 高敏动作，谁 / 哪台机 / 给谁
	// 必须可查可追责。share/unshare/invite/accept/expire 全入审计（亦是 通知中心的消费 seam）。
	AuditMachineShare   AuditKind = "machine.share"      // 发起分享 / 改 scope / 会员恢复后 resume
	AuditMachineUnshare AuditKind = "machine.unshare"    // 撤销分享 / 会员 expired suspended
	AuditShareInvite    AuditKind = "share.invite"       // 生成 / 重发邀请链接
	AuditShareAccept    AuditKind = ext.AuditShareAccept // 被邀请者承接成功
	AuditShareExpire    AuditKind = "share.expire"       // 到期 sweeper 标记 expired

	// ── 三级等保审计补全：登录登出 / 二次鉴别 / 失败锁定 / 取证导出 / 清残留 / 加密回填 ──
	AuditWebConnect       AuditKind = "web.connect"
	AuditWebDisconnect    AuditKind = "web.disconnect"
	AuditAuthLogin        AuditKind = ext.AuditAuthLogin     // 身份验证尝试；连接事件使用 web.connect
	AuditAuthLogout       AuditKind = "auth.logout"          // 历史连接断开；新连接事件使用 web.disconnect
	AuditAuthStepUp       AuditKind = ext.AuditAuthStepUp    // 高危动作二次鉴别（result=ok/denied）
	AuditAuthLockout      AuditKind = ext.AuditAuthLockout   // 失败 N 次触发锁定（result=locked，异常登录可观测）
	AuditAuditExport      AuditKind = "audit.export"         // 审计取证导出（审计管理员，落自身一条）
	AuditSecurityPurge    AuditKind = ext.AuditSecurityPurge // E9 驱逐 / 注销级联清残留
	AuditSecurityBackfill AuditKind = "security.backfill"    // E4 敏感数据加密一次性回填
	AuditRoleDenied       AuditKind = ext.AuditRoleDenied    // E7 三权分立越权访问被拒

	// AuditScopeDenied 记录手机应用的委托短票因 scope 越界而被拒：aud=kite-delegated 的委托短票
	// 缺所需 scope 或打表外端点被门拦，target=所需 scope、detail=method+path，可查「哪张委托票在哪个端点被哪个
	// scope 门拒」。kind 是 varchar 列，新增常量值不需 DB 迁移。
	AuditScopeDenied AuditKind = ext.AuditScopeDenied

	// 跨机委派审计（「打破孤岛」）：一台机器的 daemon 请求操控另一台自有机器是高危面
	// （relay = RCE 级信任边界），发起机 / 发起主体 / 目标机 / 动作 / 命令或 prompt 摘要 / 结果状态必须可查可追责
	// （含被拒的跨机越权尝试，比照跨租开 shell 最严重级）。kind 是 varchar 列，新增常量值不需 DB 迁移。
	AuditRemoteExec  AuditKind = "remote.exec"  // 跨机 shell 命令（放行 / 撞门 / 拒 / 结果）
	AuditRemoteAgent AuditKind = "remote.agent" // 跨机 agent 委派（放行 / 撞门 / 拒 / 结果）
	AuditRemoteList  AuditKind = "remote.list"  // 列自有机群（只读，免门）
	// 跨机文件传输审计：与 exec/agent 同一套授权闸（dispatchRemoteWrite），
	// 审计口径对齐——放行 / 撞门 / 拒 / 结果全落；command 位记目标机侧路径。
	AuditRemoteFilePut  AuditKind = "remote.file.put"  // 跨机写文件（放行 / 撞门 / 拒 / 结果）
	AuditRemoteFileRead AuditKind = "remote.file.read" // 跨机读文件（放行 / 撞门 / 拒 / 结果）

	// 授权中心动作审计：谁在何时开 / 关了哪条跨机授权口，必须可查可追责
	// （免门 ≠ 隐形，全部入审计；设 ②③④ 过操作密码、撤销 / ①放行免门）。kind 是 varchar 列，新增值不需 DB 迁移。
	AuditAuthzAllowOnce   AuditKind = "authz.allow_once"        // ①单事件「允许这次」（装一次性 grant）
	AuditAuthzReject      AuditKind = "authz.reject"            // ①单事件「拒绝」
	AuditAuthzRule        AuditKind = "authz.rule"              // ②命令规则 设立（始终允许此类，过门）/ 撤销
	AuditAuthzDelegation  AuditKind = ext.AuditAuthzDelegation  // ③点对点委派 设立（过门）/ 撤销
	AuditAuthzFleetUnlock AuditKind = ext.AuditAuthzFleetUnlock // ④全机群解锁 设立（过门）/ 立即锁定

	// 接管其他机审计：接管 = 当前会话 agent 就地驱动另一台自有机的 shell/agent 做验证，
	// 是 RCE 级高危面。建立接入 / 接手-交还控制权 / 断开收回 / agent 主动请求接入 / 越权或 R3 被拒都必须可查可追责。
	// kind 是 varchar 列，新增常量值不需 DB 迁移。
	AuditAttachOpen    AuditKind = ext.AuditAttachOpen    // 建立接入（过操作密码门；含 mode/kind/授权目录 + 是否装 grant）
	AuditAttachControl AuditKind = ext.AuditAttachControl // 接手 / 交还（控制权转移）
	AuditAttachClose   AuditKind = ext.AuditAttachClose   // 断开收回 / TTL 到期 / 远端断开
	AuditAttachRequest AuditKind = ext.AuditAttachRequest // agent 主动请求接入（待审批 / 批准 / 拒绝）
	AuditAttachDenied  AuditKind = ext.AuditAttachDenied  // 接入被拒（分享机禁裸 shell R3 / 越权 / 目标离线）

	// AuditGitExec —— 会话 git 卡受控写命令直执行：daemon 侧新开的极窄
	// git 写命令面（fetch/pull/push/switch）是新增 RCE 邻接面（即便白名单），每条须可查可追责——
	// 谁 对哪个会话/workspace 执行了什么写命令、结果如何（ok / refused / error），含 relay 侧拒
	// （grantee 禁写 / 白名单外）。kind 是 varchar 列，新增常量值不需 DB 迁移。
	AuditGitExec AuditKind = "git.exec"

	// 通用调用审计：headless 一次性调用与第三方通用委托 HTTP 契约调用都要留痕。
	// Detail 只放结构化元数据，严禁提示词、任务正文、回复、caller skill、凭据或业务结果。
	AuditHeadlessCall     AuditKind = "call.headless"
	AuditDelegateContract AuditKind = "call.delegate"
	AuditAppContract      AuditKind = ext.AuditAppContract
)

type AuditEntry = ext.AuditEntry

type AuditQuery = ext.AuditQuery

// AuditSink 落审计并支持检索（接口分层，便于换 RDS 落库）。
type AuditSink = ext.AuditSink

func queryAuditContext(ctx context.Context, sink AuditSink, q AuditQuery) ([]AuditEntry, error) {
	return ext.QueryAuditContext(ctx, sink, q)
}

func queryAuditChecked(sink AuditSink, q AuditQuery) ([]AuditEntry, error) {
	return ext.QueryAuditChecked(sink, q)
}

// auditFields 把一条审计的业务字段按**固定顺序**拍平，供 audithash.Canonical（seq、timeMicro 由公共库前置）。
// [任务8 兼容红线]：此字段序 = 迁移前 auditCanonical 的业务字段序（Kind,MachineID,SessionID,Actor,
// SourceIP,UA,Target,Result,Detail），且时间沿用 At.UnixMicro()——故迁移前落库的 audit_log 旧链
// canonical 逐字节一致、entry_hash 不变，VerifyChain 仍通过。**任何增删改此切片都会让现网旧链验不过，禁改。**
func auditFields(e AuditEntry) []string {
	return []string{
		string(e.Kind),
		e.MachineID,
		e.SessionID,
		e.Actor,
		e.SourceIP,
		e.UA,
		e.Target,
		e.Result,
		e.Detail,
	}
}

// auditEntryHashOf 将审计条目交给共享的 audithash 实现计算链哈希。
// = hex(HMAC-SHA256(key, Canonical(seq,timeMicro,fields) || prevHash))，与迁移前 auditEntryHash 逐字节一致。
// key 为 nil/空（dev）仍是确定性 HMAC（防改不防伪）。
func auditEntryHashOf(key []byte, seq int64, e AuditEntry, prevHash string) string {
	return audithash.EntryHash(key, audithash.Canonical(seq, e.At.UnixMicro(), auditFields(e)), prevHash)
}

// defaultAuditResult 把空 result 归一为 "ok"（迁移列 DEFAULT 'ok' 同口径）。
func defaultAuditResult(r string) string {
	if strings.TrimSpace(r) == "" {
		return "ok"
	}
	return r
}

func samePersistedAuditEntry(got, want AuditEntry) bool {
	return got.At.UTC().Truncate(time.Microsecond).Equal(want.At.UTC().Truncate(time.Microsecond)) &&
		got.Kind == want.Kind && got.MachineID == want.MachineID && got.SessionID == want.SessionID &&
		got.Actor == want.Actor && got.SourceIP == want.SourceIP && got.UA == want.UA &&
		got.Target == want.Target && defaultAuditResult(got.Result) == defaultAuditResult(want.Result) &&
		got.Detail == want.Detail
}

func auditEntriesContainExact(rows []AuditEntry, want AuditEntry) bool {
	for _, row := range rows {
		if samePersistedAuditEntry(row, want) {
			return true
		}
	}
	return false
}

// memAudit 是 AuditSink 的内存环形实现， 加纯内存哈希链（单测可验，不落库）。
type memAudit struct {
	mu       sync.RWMutex
	entries  []AuditEntry
	cap      int
	now      func() time.Time
	hmacKey  []byte // 链 HMAC 密钥（nil = 确定性 SHA256-HMAC，dev 可用）
	chainSeq int64
	lastHash string
}

// NewMemAudit 构建内存审计；cap 是保留条数上限。
func NewMemAudit(capacity int) *memAudit {
	if capacity <= 0 {
		capacity = 5000
	}
	return &memAudit{cap: capacity, now: time.Now}
}

func (a *memAudit) Log(e AuditEntry) {
	e.Ctx = nil // do not retain the caller context in in-memory audit history
	if e.At.IsZero() {
		e.At = a.now()
	}
	e.At = e.At.Truncate(time.Microsecond) // 与 DATETIME(6) 同精度，保链跨落库稳定。
	e.Result = defaultAuditResult(e.Result)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.chainSeq++
	e.ChainSeq = a.chainSeq
	e.PrevHash = a.lastHash
	e.EntryHash = auditEntryHashOf(a.hmacKey, e.ChainSeq, e, e.PrevHash)
	a.lastHash = e.EntryHash
	a.entries = append(a.entries, e)
	if len(a.entries) > a.cap {
		a.entries = a.entries[len(a.entries)-a.cap:]
	}
}

func (a *memAudit) LogConfirmed(e AuditEntry) error {
	a.Log(e)
	return nil
}

func (a *memAudit) LogChecked(e AuditEntry) error {
	if e.Kind == AuditDaemonRestart && strings.HasPrefix(e.Target, "kite:restart:") {
		// Model migration 0196's scoped unique key for isolated tests/dev.
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, old := range a.entries {
			if old.Kind == e.Kind && old.Target == e.Target {
				if samePersistedAuditEntry(old, e) {
					return nil
				}
				return fmt.Errorf("restart audit target conflict")
			}
		}
		if e.At.IsZero() {
			e.At = a.now()
		}
		e.At = e.At.Truncate(time.Microsecond)
		e.Result = defaultAuditResult(e.Result)
		a.chainSeq++
		e.ChainSeq = a.chainSeq
		e.PrevHash = a.lastHash
		e.EntryHash = auditEntryHashOf(a.hmacKey, e.ChainSeq, e, e.PrevHash)
		a.lastHash = e.EntryHash
		a.entries = append(a.entries, e)
		if len(a.entries) > a.cap {
			a.entries = a.entries[len(a.entries)-a.cap:]
		}
		return nil
	}
	a.Log(e)
	return nil
}

// VerifyChain 从最早保留条目起逐条重算 entry_hash 比对。返回首个断裂处的 chain_seq；
// 无断裂返回 (true, 0, nil)。环形裁掉的早期条目从其 prev_hash 接续验（链不从 genesis 也能验相对完整性）。
func (a *memAudit) VerifyChain() (bool, int64, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	prev := ""
	for i, e := range a.entries {
		if i == 0 {
			prev = e.PrevHash // 环形：以保留段首条的 prev 为锚点。
		}
		want := auditEntryHashOf(a.hmacKey, e.ChainSeq, e, prev)
		if want != e.EntryHash {
			return false, e.ChainSeq, nil
		}
		prev = e.EntryHash
	}
	return true, 0, nil
}

func (a *memAudit) Query(q AuditQuery) []AuditEntry {
	rows, _ := a.QueryChecked(q)
	return rows
}

func (a *memAudit) QueryChecked(q AuditQuery) ([]AuditEntry, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	var out []AuditEntry
	for _, e := range a.entries {
		if !auditMatchesScope(e, q) {
			continue
		}
		if q.MachineID != "" && e.MachineID != q.MachineID {
			continue
		}
		if q.SessionID != "" && e.SessionID != q.SessionID {
			continue
		}
		if q.Kind != "" && e.Kind != q.Kind {
			continue
		}
		if q.Target != "" && e.Target != q.Target {
			continue
		}
		if !q.Since.IsZero() && e.At.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && e.At.After(q.Until) {
			continue
		}
		out = append(out, e)
	}
	// 按时间倒序
	sort.Slice(out, func(i, j int) bool {
		if out[i].At.Equal(out[j].At) {
			return out[i].ChainSeq > out[j].ChainSeq
		}
		return out[i].At.After(out[j].At)
	})
	if q.Offset > 0 {
		out = out[min(q.Offset, len(out)):]
	}
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}
