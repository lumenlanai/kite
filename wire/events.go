// Package wire 定义 relay、daemon 和各适配器共用的事件与命令格式。
//
// 设计原则：
//   - 一条管子（daemon 出站 WSS）双向跑事件与命令，外层统一 Frame 信封。
//   - 上行（Up）= agent 事件，daemon→relay→web；下行（Down）= 控制命令，web→relay→daemon。
//   - 各家 agent 的原生接口由 daemon 侧 adapter 翻成这套 schema；web 只认这套。
//   - TypeScript 对应定义位于 web/src/wire/events.ts，两端需要同步更新。
package wire

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/lumenlanai/kite/journey"
)

// Type 是 Frame 的事件 / 命令判别字段。常量值即 wire 上的字符串，跨语言稳定。
type Type string

// DeviceKindTeamWorkspace is the deviceKind sent for team workspace containers.
const DeviceKindTeamWorkspace = "team_workspace"

const (
	DaemonSessionArchivePath = "/v1/sessions/archive"
	DaemonSessionRecordPath  = "/v1/sessions/record"
	DaemonActionResultsPath  = "/v1/action-results"
	DaemonBlobPathPrefix     = "/v1/blobs/"
	DaemonToolBlobsPath      = "/v1/tool-blobs"
)

// DaemonHTTPPaths lists the daemon's HTTP callbacks through the web ingress.
var DaemonHTTPPaths = [...]string{
	DaemonSessionArchivePath, DaemonSessionRecordPath, DaemonActionResultsPath, DaemonBlobPathPrefix, DaemonToolBlobsPath,
}

const (
	// —— 上行：agent 事件（daemon → relay → web）——
	TypeSessionStarted Type = "session.started"
	// TypeSessionUnapplied adds startup options whose outcome became known after session.started.
	TypeSessionUnapplied Type = "session.unapplied"
	// SessionReady follows the pre-spawn registration barrier after process registration.
	TypeSessionReady Type = "session.ready"
	// TypeSessionRuntimeOptions is an optional read-only observation; old relays ignore it.
	TypeSessionRuntimeOptions Type = "session.runtime_options"
	// TypeSessionEffortState reports the OpenCode 2.x plugin's confirmation of the requested
	// thinking depth (requested -> confirmed / rejected). Old relays ignore it.
	TypeSessionEffortState Type = "session.effort_state"
	// TypeSessionMCPState reports the plugin readback of injected MCP servers / tools attached.
	// Old relays ignore it.
	TypeSessionMCPState Type = "session.mcp_state"
	TypeSessionUsage    Type = "session.usage"
	// TypeSessionKillResult acknowledges whether daemon accepted a correlated kill request.
	// It is not proof that the process has exited; session.done / an authoritative snapshot is
	// still the only completion boundary.
	TypeSessionKillResult Type = "session.kill.result"
	TypeTurnDelta         Type = "turn.delta"
	TypeToolCall          Type = "tool.call"
	TypeToolResult        Type = "tool.result"
	TypePermissionReq     Type = "permission.request"
	// TypeTurnStarted —— relay 在已授权的 session.prompt / 真 TUI 提交 Enter 路由前合成，广播给所有
	// 可见 web 客户端并落 session history。它是跨标签页 / 重连一致的 turn generation 边界：不能只靠
	// 发起端本地状态，否则其它客户端会被上一轮 turn.done 的迟到帧屏障永久挡住。
	TypeTurnStarted Type = "turn.started"
	TypeTurnDone    Type = "turn.done" // 一个 turn（一问一答轮次）完成，会话仍存活、可接下一句
	TypeSessionDone Type = "session.done"
	// TypeSessionAITitle —— daemon 上报 Claude 生成的会话名、Codex 临时线程生成的标题或终端手动改名。
	// relay 对仍是自动名的标题采用最新值，手改及行动标题受保护。
	TypeSessionAITitle Type = "session.ai-title"

	// TypeSessionSuspended —— 会话「挂起·可重连」中间态（[修 #13]）：daemon 离线超 grace 但未超 suspend TTL 时，
	// relay 把其名下会话标 suspended（Running=false 但 EndedAt=nil、可恢复）而非 Done，web 据此显「离线·重连中」
	// 而非「已结束」。daemon 回来经 reconcile / 重挂 session.started 复活；超 suspend TTL 仍不回才真 Done。
	TypeSessionSuspended Type = "session.suspended"
	// relay 向 daemon 查询已结束会话是否仍可恢复。
	// daemon 声明 CapSessionResumeCheckV1；没声明的 daemon 由 relay 退回 Session.Resumable 旗标。
	TypeSessionResumeCheck       Type = "session.resume.check"
	TypeSessionResumeCheckResult Type = "session.resume.check.result"
	TypeError                    Type = "error"

	// TypeUsageDelta 报告当前轮的实时 token 用量。
	// 轮次结束时以 turn.done.usage 上报最终计数。
	// daemon 读取 Claude Code 流式消息中的 message_delta.usage。每条消息的
	// output_tokens 随生成增长，daemon 将各条消息的计数折算成当前轮的累计量。
	// web 在状态栏显示实时计数，轮次结束后显示最终计数。
	// daemon→relay→web。无此数据（codex/opencode / 旧 daemon）时不发，web 回落「运行中…」无 token 段。
	TypeUsageDelta Type = "usage.delta"

	// TypeTodoUpdate 报告智能体维护的结构化任务清单。
	// Claude Code 的 TodoWrite 工具在 tool_use.input 中附带完整 todos 数组，
	// 元素含 content、status 和 activeForm。CLAUDE_CODE_ENABLE_TASKS=0 可启用 TodoWrite。
	// daemon 转发该数组，web 用收到的清单整体替换当前清单。
	TypeTodoUpdate Type = "todo.update"

	// TypeSessionContext 由 daemon 向 relay 上报会话上下文用量。数据来自各 CLI：
	// （claude 状态栏输入里它自己算的那份、codex 会话记录里的 token_count），百分比整数位或窗口变了才上报。
	// relay 记在会话上随机群快照下发；**不进会话流、不直播**。读不到就不发，不估算。
	TypeSessionContext Type = "session.context"

	// TypeQuestionReq 是智能体通过 AskUserQuestion 发起的交互提问。
	// 与 permission.request 区分：它不是 allow/deny，而是给用户的多选题——web 渲染成可点选选项，
	// 用户选定后经 question.answer 回传、agent 据此续跑（不进审批 Inbox）。结构 = control_request
	// 的 input.questions[].options[] 原文（含 label/description）。daemon→relay→web。
	TypeQuestionReq Type = "question.request"

	// TypePermissionAuto 记录自动应用已记住的放行或拒绝决定。
	// daemon 在 handleControlRequest（Claude Code）或 handleApprovalRequest（Codex）
	// 开头查会话级 remembered 表命中已记住决定时，**不发 permission.request**、直接回应 agent，
	// 但**必须**发此事件 → relay 落 audit（AuditPermissionDecision，detail 标 auto-approved/auto-denied）
	// 并实时转发给 web，记录哪个会话自动放行或拒绝了哪项操作。
	// 该事件已经完成决策，不进入需要用户处理的审批列表。
	TypePermissionAuto Type = "permission.auto"

	// —— 下行：控制命令（web → relay → daemon）——
	TypeSessionStart  Type = "session.start" // 起一个新会话（路由键 = machineId，会话尚未诞生）
	TypeSessionPrompt Type = "session.prompt"
	TypeSessionStop   Type = "session.stop" // 中断当前 turn（会话存活、可续）
	TypeSessionKill   Type = "session.kill" // 终结会话进程（杀子进程）
	// TypeSessionResume 请求重新打开已结束且未删除的会话，按 sessionId 路由到
	// 原机 daemon：查本机 tui-sessions.json 记录 → vendor 原生 resume 原语（codex resume / claude --resume /
	// opencode --session）同 workspace 重挂 PTY、**沿用原 sessionID**，成功走既有 session.started 上报；记录不存在 /
	// 智能体不支持 / 上下文未落盘则回 session.error（三类原因码）。与 SessionStart 正交（旧 daemon 收未知帧按既有忽略）。
	TypeSessionResume Type = "session.resume"
	// TypeSessionForget 由 relay 通知 daemon 用户已删除一个会话。
	// 用户删除（已结束）会话卡后，daemon 应清 tui-sessions.json 中该 sid 的续接记录——被删会话不再可恢复、
	// 不再随 hello.ResumableSessions 上报、不再占 Ended LRU 配额（workspace/resumeKey 不无谓滞留本机 30 天）。
	// 旧 daemon 收到未知帧按既有 dispatch（无 default 分支）静默忽略（零回归）；机器**离线时 relay 不下发、
	// 不补投**——LRU/记录龄兜底（proc_resume.go pruneEndedRecords）如实作为该窗口的唯一清除路。
	TypeSessionForget Type = "session.forget"
	// TypeSessionRemoved —— relay→web：一个会话被物理删除了。网页收到的机群快照里只带没结束的会话和最近几条
	// 已结束的，较早已结束的按页取；快照里「没有它」不再等于「被删了」，删除要靠这一帧明说。
	TypeSessionRemoved Type = "session.removed"
	// TypeSessionViewers 由 relay 告知 daemon
	// 「这个会话现在有没有人在看」。无人看时 daemon 静默 term.output 上推（仍喂模拟器 + ring，状态自洽、
	// agent 照跑），观众回来时补发一次 snapshot 补屏。
	//
	// 关闭网页后会话仍在运行，终端也可能继续重绘。
	// 没有观众时，停止转发可减少网络流量，relay 也不会对这段输出计费。
	//
	// **边沿触发**（无→有 / 有→无 才发），非每帧——否则自己成了新的帧洪流。daemon 重连 hello 后 relay
	// 补发当前全量观众态（防重连丢信号 → 永久静默的致命态）。
	//
	// 🔴 默认必须是「发」：daemon 从未收到过本帧（旧 relay / 信号丢失）→ 视为**有观众**、照常上推。
	// 失效方向朝「多发」——少发 = 用户看到黑屏/花屏（致命），多发 = 浪费流量（可容忍）。
	// 旧 daemon 收到未知帧按既有 dispatch 静默忽略（零回归），其账单由 relay 侧 L1 兜住。
	TypeSessionViewers Type = "session.viewers"
	TypePermissionResp Type = "permission.response"
	// TypeQuestionAnswer 是 web 对 AskUserQuestion 的回答。
	// 携 reqId + 各问题选中项（label 数组，单选为单元素）；daemon 据此把答案经 control_response
	// 的 updatedInput.answers 喂回 claude，agent 续跑。web→relay→daemon。
	TypeQuestionAnswer Type = "question.answer"

	// TypeDirListRequest 请求列出目标机器上指定目录的子目录。
	// web→relay→daemon：relay 做 owner 守门 + scope.AllowsWorkspace 约束后路由；daemon ReadDir。
	TypeDirListRequest Type = "dir.list.request"
	// TypeDirListResponse —— daemon 回 web 的目录列表（含子目录项 + 父目录 + 当前路径）。daemon→relay→web。
	TypeDirListResponse Type = "dir.list.response"

	// TypeGitStatusRequest 请求会话工作区的 Git 状态，供会话侧栏展示。
	// web→relay→daemon：web 只带 sessionId；relay 反查会话所属机器与 workspace **权威覆写**
	//（客户端自报路径不被信任）+ owner/会话可见性/workspace scope 三重守门后路由；daemon 固定
	// 参数启动只读 Git 子进程，避免阻塞读循环。旧 daemon 会忽略此帧，
	// web 8s 超时诚实缺省。
	TypeGitStatusRequest Type = "git.status.request"
	// TypeGitStatusResponse —— daemon 回 web 的工作区 git 状态（分支/脏态/ahead-behind/最近提交）。
	// daemon→relay→web：relay 补 machineId，按 workspace 路径可见性收窄回投（同 dir.list.response）。
	TypeGitStatusResponse Type = "git.status.response"

	// TypeGitExecRequest 请求对会话工作区执行一条受控 Git 命令。
	// 仅允许 fetch、pull --ff-only、push 和 switch，参数独立传入，不经 shell，
	// 零用户输入拼接；分支名先经读侧回带的本地分支白名单精确校验、再作**单一 argv 参数**传入。
	// web→relay→daemon：web 只带 sessionId + op(+branch)；relay 反查会话 workspace **权威覆写** +
	// owner/会话可见性/workspace scope 三重守门 + **grantee 禁写**（写权限≥shell）+ 每条落 audit 后
	// 路由；daemon 执行前**再自查干净门**（脏树拒直执行、回包 refused=clean 让 web 回退注入路）。
	// 破坏性子命令（push --force* / reset --hard / branch -D / 强制切换工作树 / clean）**不在白名单**——
	// 只能经 agent 注入在其原生审批流执行。旧 daemon 不认本帧 → 静默忽略，web 超时诚实回落「动作不可用」。
	TypeGitExecRequest Type = "git.exec.request"
	// TypeGitExecResponse —— daemon 回 web 的受控 git 写命令执行结果（daemon→relay→web）。
	// relay 补 machineId，按 workspace 路径可见性 + 会话可达收窄回投（同 git.status.response）。
	TypeGitExecResponse Type = "git.exec.response"

	// TypeSessionHistoryRequest 在打开会话时向 relay 请求一页历史记录。
	// relay 据 sessionId + sinceSeq + limit 从持久层 LoadEvents 回灌整段（含重启前历史），
	// 取代「全量回放 200 环形缓存」——relay 重启 / 超长会话不再丢历史。web→relay，不下行到 daemon。
	TypeSessionHistoryRequest Type = "session.history.request"

	// TypeSessionHistoryPage 是 relay 返回的一页会话历史记录。
	// 一个信封裹本页全部历史帧 + 本页末 seq（nextSeq）+ 是否还有更多（hasMore）；
	// web 据 hasMore 以 sinceSeq=nextSeq 续拉下一页，直到取尽，拼成完整 transcript。
	// 用独立信封（而非给每帧塞 seq）保证回灌帧与 live 帧结构一致、续拉游标显式。relay→web。
	TypeSessionHistoryPage Type = "session.history.page"

	// TypeSessionHistoryWindowRequest / TypeSessionHistoryWindow —— web 只为当前打开 / PiP
	// 观看的会话按反向游标取最近历史窗口。与旧 session.history.request 的「从头向后拉尽」
	// 正交：beforeSeq=0 表示从最新尾部开始，后续以 oldestSeq 继续向旧页取。每页在一个
	// 信封里批量回传，一页只占可靠控制队列一个槽位；relay 以完整 JSON 信封字节数作
	// 硬上限，避免「帧数少但单帧巨大」卡住写泵。
	TypeSessionHistoryWindowRequest Type = "session.history.window.request"
	TypeSessionHistoryWindow        Type = "session.history.window"

	// TypeSessionError —— 子进程起会话失败 / 异常退出的上行错误事件（按 machineId 关联发起动作）。
	// 与 TypeError 区分：error 是会话内的一般错误，session.error 专指「会话压根没起来 / 进程崩了」，
	// 带 stderrTail 和退出码，供 web 在新建会话面板及会话区显示错误。
	TypeSessionError     Type = "session.error"
	TypeSessionSyncState Type = "session.sync_state"
	// TypeSessionLastCommand is transient daemon-to-relay shell metadata.
	TypeSessionLastCommand Type = "session.last_command"

	// ── 交互式终端镜像：智能体在 PTY 运行，裸字节双向转发到网页终端 ──
	// 复用现有 Frame 信封与按 sessionId 路由（owner 守门 / scope / 直播均复用），不另起二进制通道。
	// 字节走 base64（首版接受 ~33% 膨胀，M2 转 BinaryMessage 旁路）。
	//
	// TypeTermOutput —— PTY 渲染好的终端字节（daemon→relay→web）。**高频、只直播不落库**
	// （终端是有状态序列，半路回放=花屏；对标 usage.delta 的 broadcastSessionEvent 不 Append）。
	TypeTermOutput Type = "term.output"
	// TypeTermInput —— web 按键 / 粘贴字节写入 PTY stdin（web→relay→daemon）。裸字节流不逐字落 audit。
	TypeTermInput Type = "term.input"
	// TypeTermResize —— 终端尺寸变化 → daemon pty.Setsize（web→relay→daemon）。
	TypeTermResize Type = "term.resize"
	// TypeTermSize 由 relay 向 web 广播当前 PTY 尺寸。
	// relay 在转发 term.resize 给 daemon 的同时，把该尺寸抄送给同会话**除发送者外**的其他 web 连接。
	// 非交互端（follower）据此把 xterm 行列钉到 PTY 权威行列（CSS 缩放适配容器），不再各自 fit-上报
	// 打 SIGWINCH 乒乓——多端交替观看时的乒乓正是 claude 上游 resize 重绘漏擦残影（#58906 家族）的
	// 高频触发器。旧 web 收到未知帧安全忽略（零回归）；daemon 对本帧无感（零改动）。
	TypeTermSize Type = "term.size"
	// TypeTermAttach 转发网页粘贴或拖入的图像和文件。daemon 保存到工作区的
	// 临时文件、把路径注入 PTY stdin，让 claude 能读到图/文件（web→relay→daemon）。
	TypeTermAttach Type = "term.attach"
	// TypeTermSnapshotReq 在网页打开或重连时请求终端快照，走 web → relay → daemon。
	TypeTermSnapshotReq Type = "term.snapshot.request"
	// TypeTermSnapshotResp —— daemon 回当前终端回滚缓冲（scrollback ring），web 一次性重放补屏
	// （daemon→relay→web，只直播不落库）。
	TypeTermSnapshotResp Type = "term.snapshot.response"
	// TypeTermSnapshotPersist 是 daemon 在交互会话结束时向 relay 发送的最终屏幕快照。
	// relay 持久化到会话记录，供 web 之后点开 ended TUI 会话回看最终画面（取代空白），不透传实时流。
	TypeTermSnapshotPersist Type = "term.snapshot.persist"
	// TypeTermWatch 由 web 声明此连接当前观看的完整会话集合。
	// relay 据此只向该连接投递被观看会话的 term.output 字节（二进制/base64 两路同门控；快照与其余控制面
	// 不受影响）。**全集语义**：每帧携带完整集合、整体替换，幂等抗乱序。从未发过此帧的旧 web 维持全量
	// 转发（零回归）。动机：没人看的会话洪峰挤占该连接共享出站队列 → 挤丢可见会话帧 → 差分流分叉成残影。
	TypeTermWatch Type = "term.watch"
	// TypeTermAck 确认 web 已把某个会话的终端输出写入终端组件，直至给定 seq。
	// relay 按连接和会话计算在途字节。未确认字节超过上限时跳过
	// 入队（丢新帧→seq 缺口→web 既有 resync 自愈），从端到端上界住弱链路的内核缓冲膨胀（陈旧回显
	// 秒级卡死根因）。连接 query `termAck=1` 声明能力且收到该会话首个 ack 才启用；旧 web 不发 →
	// 维持全量转发（零回归）。
	TypeTermAck Type = "term.ack"

	// TypeTermMenu 转发 daemon 从交互终端探测到的选项菜单，仅实时转发。
	// 与 question.request 区分：question.request 是 headless stream-json 控制协议产物（真 TUI 路径不发）；
	// term.menu 是对**真 TUI 输出字节**的只读旁路识别，回选靠按键注入而非控制协议。Options 为空 = 菜单消失，web 清 chips。
	TypeTermMenu Type = "term.menu"
	// TypeTermQuestions reports native pending questions even while a PTY is still working.
	TypeTermQuestions Type = "term.questions"
	// TypeTermMenuSelect 是 web 发出的菜单选择，daemon 把选择转换为 PTY 输入字节。
	TypeTermMenuSelect Type = "term.menu.select"

	// ── 文件中转：浏览器通过对象存储上传材料或下载产物 ──
	// 控制面走 Frame（owner 守门 + scope.AllowsWorkspace(Root) + audit + 沙箱），文件字节走
	// web↔OSS / daemon↔OSS 预签名直连（OSS 未配时回退现有 blobs.go 内存中转，保本机自测可跑）。
	// 所有帧以 Root（workspace 绝对路径，relay scope 校验锚）+ RelPath（Root 内相对路径，daemon 沙箱解析）寻址。
	//
	// TypeFileTreeRequest/Response —— 列目录树（含文件：name/size/mtime/isDir）。web→relay→daemon→web。
	TypeFileTreeRequest  Type = "file.tree.request"
	TypeFileTreeResponse Type = "file.tree.response"
	// TypeFilePutInit/Response —— 上传第一步：web 申请预签名 PUT（relay 本地铸，不下行 daemon）。
	// relay 做 owner+scope+size 校验后回 {mode:presigned,putUrl} 或 {mode:relay}（回退）。web→relay→web。
	TypeFilePutInit         Type = "file.put.init"
	TypeFilePutInitResponse Type = "file.put.init.response"
	// TypeFilePutCommit/Result —— 上传第二步：web 已把字节传到 OSS（或 relay blob），通知落盘。
	// relay 为 daemon 铸预签名 GET 一并下发；daemon 拉字节→沙箱→原子写。web→relay→daemon→web。
	TypeFilePutCommit Type = "file.put.commit"
	TypeFilePutResult Type = "file.put.result"
	// TypeFileGetRequest/Response —— 下载（取走）：daemon 读文件 PUT 到 OSS（或 relay blob），
	// relay 铸预签名 GET 回 web。web→relay→daemon→relay→web。
	TypeFileGetRequest  Type = "file.get.request"
	TypeFileGetResponse Type = "file.get.response"
	// TypeFileOpRequest/Result —— 整理：mkdir / delete / rename / move（无字节，纯控制帧）。
	// web→relay→daemon→web，daemon 沙箱校验后执行。
	TypeFileOpRequest Type = "file.op.request"
	TypeFileOpResult  Type = "file.op.result"

	// ── 工作区文件在线读写：轻量文本在帧内传输，上限为 1MB ──
	// 预览 / 编辑用：daemon 直接 os.ReadFile / 原子写，内容内联进帧（base64 防 JSON 转义破坏 + 二进制安全检测）。
	// 复用同一 owner+scope+沙箱守门口径。超 1MB / 二进制 → 明确拒读（红线 G1，不静默回空）。
	//
	// TypeFileReadRequest/Response —— 读文件内容（≤1MB）。web→relay→daemon→web。
	TypeFileReadRequest  Type = "file.read.request"
	TypeFileReadResponse Type = "file.read.response"
	// TypeFileWriteRequest/Response —— 编辑保存（原子写，≤1MB）。web→relay→daemon→web。
	TypeFileWriteRequest  Type = "file.write.request"
	TypeFileWriteResponse Type = "file.write.response"

	// TypeTermAttachPath 将工作区内已有文件或目录的引用注入终端。
	// 与 term.attach（上传字节落临时文件再注入临时路径）区分：本帧**不带字节**，只带已有的 workspace 相对
	// 路径——daemon 用同款沙箱解析（防 ../ / 绝对路径 / symlink 逃逸）后调 ttySpec.formatFileRef 注入 PTY
	// 输入行（按 vendor 裸路径 / @）。引用格式 SSOT 在 daemon ttySpec，web 不自拼 @path。web→relay→daemon。
	TypeTermAttachPath Type = "term.attach-path"

	// —— 连接面：daemon ↔ relay 内务（不透传给 web）——
	TypeHello     Type = "hello"     // daemon 接入握手（上行，携带机器标识）
	TypeHelloAck  Type = "hello.ack" // relay 确认接入（下行）
	TypeHeartbeat Type = "heartbeat" // daemon 心跳（上行）
	// TypeDaemonEventAck 是 relay 对 daemon P0 生命周期事件的持久化确认。daemon 仅在
	// hello.ack.caps 声明 CapDaemonEventAck 后启用可靠 outbox；旧 relay 不声明时按
	// legacy 发送即完成语义退化，避免新 daemon 在旧 relay 上永久积压。
	TypeJourneyEvents Type = "journey.events"
	TypeJourneyAck    Type = "journey.ack"

	TypeDaemonEventAck Type = "daemon.event.ack"

	// 重新探测智能体，让安装新的 CLI 后无需重启 daemon。
	// relay 下发 rescan-agents（空 payload）→ daemon 运行中重跑 probeAgents → 上报 agents-updated
	// （新完整能力集）→ relay 按 scope 重过滤 + 刷新机群视图。daemon 只在启动时探一次的旧行为由此补全。
	TypeRescanAgents  Type = "daemon.rescan-agents"  // relay → daemon：触发运行中重探（下行）
	TypeAgentsUpdated Type = "daemon.agents-updated" // daemon → relay：重探后上报新能力集（上行）

	TypeCustomAgentSet    Type = "agent.custom.set"    // relay → daemon
	TypeCustomAgentResult Type = "agent.custom.result" // daemon → relay

	// 请求自管安装（P5）：relay → daemon，让 daemon 把锁定版本的智能体装进云鸢自己管的前缀。
	// 进度不另开上行帧：安装中 / 没装成都写在 AgentInfo.Install 上，随 agents-updated 上报。
	TypeInstallAgent Type = "daemon.install-agent"
	// TypeAgentInstallResult 是 daemon 上报的一次安装结局（旧 daemon 可缺失）。
	TypeAgentInstallResult Type = "daemon.agent-install-result"

	// 读取 CLI 支持的模型和思考深度。
	//
	// 🔴 与上面的整机重探是**两件事**，不能合并：整机重探跑的是 `<bin> --help`（几十毫秒、
	// 九家一起），而这条要**起一个真的 CLI 进程**（十几秒）——按整机来一次就得把这个代价乘以九家。
	// 所以粒度是「这台机器 × 这一家」，且只在用户在设置里点刷新时才走。
	//
	// 探法沿用额度探针那一套：起隔离 PTY → 等就绪 → 只发内置的只读斜杠命令（如 /model）→
	// 解析屏幕 → 退出。**不发 prompt、零推理、零计费。**
	TypeAgentRunOptionsRequest  Type = "daemon.agent-run-options.request"  // relay → daemon（下行）
	TypeAgentRunOptionsResponse Type = "daemon.agent-run-options.response" // daemon → relay（上行）

	// daemon 报告 macOS 需要授权的受保护目录，授权状态变化时重新上报。
	// 旧 relay 会忽略未知帧。
	TypeFsAuthUpdated Type = "daemon.fs-auth-updated" // daemon → relay：受保护目录授权状态变化（上行）

	// —— relay → web 视图态（relay 自产的聚合快照，非 agent 事件）——
	// payload 形状由 relay 侧 viewState 结构体定义、web 侧 TS interface 镜像；
	// 此处只共享 type 字符串，供双方识别。
	TypeContainerState              Type = "container.state"
	TypeContainerModelTicket        Type = "container.model_ticket"
	TypeContainerModelUsage         Type = "container.model_usage"
	TypeContainerBackup             Type = "container.backup"
	TypeContainerBackupResult       Type = "container.backup.result"
	TypeContainerRepoStatus         Type = "container.repo_status"
	TypeContainerRepoStatusResult   Type = "container.repo_status.result"
	TypeContainerHandoverPush       Type = "container.handover_push"
	TypeContainerHandoverPushResult Type = "container.handover_push.result"
	TypeContainerSnapshotRequest    Type = "container.snapshot.request"
	TypeContainerSnapshotResult     Type = "container.snapshot.result"
	TypeContainerRunIORequest       Type = "container.run_io.request"
	TypeContainerRunIOResult        Type = "container.run_io.result"
	TypeContainerGatewayEvent       Type = "container.gateway_event"
	TypeContainerRunStarted         Type = "container.run.started"
	TypeServerState                 Type = "server.state"
	TypeFleetSnapshot               Type = "fleet.snapshot"    // 全量机群 + 会话 + 长空状态统计
	TypeFleetDelta                  Type = "fleet.delta"       // 变化电脑的心跳字段
	TypeFleetAgents                 Type = "fleet.agents"      // 变化电脑的智能体静态字段
	TypeFleetSame                   Type = "fleet.same"        // 机群视图未变，保留刷新信号
	TypeApprovalSnapshot            Type = "approval.snapshot" // 审批 Inbox 快照（pending + resolved + count）

	// 跨机委派由 relay 校验授权，并将一台机器发出的请求路由到目标机器。
	// 目标 daemon 执行后经 relay 把结果回传给发起方。
	//
	// 公共字段：ReqID（发起方生成、回投相关键）、OriginMachineID（relay **以连接登记身份为准**、不信自报）、
	// TargetMachineID（路由目标）、OriginActor（daemon 自报的发起主体，**不可信**、仅审计留证，绝不用于授权）。
	//
	// TypeRemoteExecRequest/Response —— 跨机跑一条 shell 命令（写类，过授权门 + 目标机 ALLOW_SHELL 物理闸由目标 daemon 终判）。
	TypeRemoteExecRequest  Type = "remote.exec.request"
	TypeRemoteExecResponse Type = "remote.exec.response"
	// TypeRemoteAgentRequest/Response —— 跨机委派一个 agent 任务（写类，过授权门）：把 prompt 交给目标机某 agent 跑，回最终结果。
	TypeRemoteAgentRequest  Type = "remote.agent.request"
	TypeRemoteAgentResponse Type = "remote.agent.response"
	TypeRemoteAgentCancel   Type = "remote.agent.cancel"
	// TypeRemoteAgentProgress —— 一次性委派**在跑的过程中**，目标机主动上报的一句
	// 进度文本供观察委派状态。丢失进度帧不会改变任务状态。
	TypeRemoteAgentProgress Type = "remote.agent.progress"
	// TypeRemoteListRequest/Response —— 列自有机群（只读、**免授权门**）：供发起方 agent 发现可委派的目标机。relay 直接据
	// registry + owner 过滤应答，不路由到别的 daemon。
	TypeRemoteListRequest  Type = "remote.list.request"
	TypeRemoteListResponse Type = "remote.list.response"
)

// ── 跨机委派的动作类型，用于授权与审计 ──
const (
	RemoteActionExec  = "remote_exec"  // 跨机 shell（写类，过门）
	RemoteActionAgent = "remote_agent" // 跨机 agent 委派（写类，过门）
	RemoteActionList  = "remote_list"  // 列自有机群（只读，免门）
)

// ── 跨机委派的结果状态，用于回传与审计 ──
const (
	RemoteStatusTargetNotFound     = "target_not_found"
	RemoteStatusMachineOnline      = "machine_online"
	RemoteStatusOK                 = "ok"                   // 目标机执行完成
	RemoteStatusOpPasswordRequired = "op_password_required" // 未命中任一预授权 → 撞门；park 等审批超时/仍待批也回此（agent 可重试）
	RemoteStatusDenied             = "denied"               // owner 不一致跨机越权拒
	RemoteStatusError              = "error"                // 目标离线 / 超时 / 执行错误
	// RemoteStatusRejected 表示用户在等待审批时明确拒绝。它是终态，调用方不得重试。
	// daemon 将它映射为 MCP 错误。op_password_required 则表示审批仍待处理或已超时，可以重试。
	RemoteStatusRejected = "rejected"
)

// Frame 是管子上每条消息的统一信封。Payload 按 Type 解出对应结构体。
//
// MachineID 在 relay 侧由连接归属补全，daemon 上行可省（relay 已知是哪条连接）；
// 下行命令 relay 据 MachineID / SessionID 路由到对应 daemon。
type Frame struct {
	OutboxEpoch string `json:"outboxEpoch,omitempty"`
	Type        Type   `json:"type"`
	MachineID   string `json:"machineId,omitempty"`
	// DeliveryID / SessionSeq 仅用于 daemon 的 P0 生命周期事件（session.started / turn.done / session.done）。
	// daemon 在写入本机持久 outbox 时一次性分配，断线与进程重启重放保持不变；relay 以
	// DeliveryID 幂等去重并回 daemon.event.ack，以 SessionSeq 保证同会话终态顺序。
	DeliveryID string `json:"deliveryId,omitempty"`
	SessionSeq int64  `json:"sessionSeq,omitempty"`
	// Seq 仅由 relay 给已持久化的会话 live 事件补上，供 web 与反向历史窗口
	// 去重；daemon 上下行与非持久化事件保持 0/省略。历史页仍以外层 item.seq
	// 为权威，兼容库中没有该字段的旧帧。
	Seq     int64           `json:"seq,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// NewFrame 把任意 payload 结构体编码进一个 Frame。
func NewFrame(t Type, payload any) (Frame, error) {
	if payload == nil {
		return Frame{Type: t}, nil
	}
	// runtime/1 state is a complete snapshot: empty retired history is [],
	// including pointer payloads. Copy the caller's struct before normalizing.
	if t == TypeAgentKeyState {
		switch s := payload.(type) {
		case AgentKeyState:
			if s.Retired == nil {
				s.Retired = []string{}
			}
			payload = s
		case *AgentKeyState:
			if s != nil {
				snapshot := *s
				if snapshot.Retired == nil {
					snapshot.Retired = []string{}
				}
				payload = snapshot
			}
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Frame{}, err
	}
	return Frame{Type: t, Payload: raw}, nil
}

// Decode 把 Frame.Payload 解到给定指针。
func (f Frame) Decode(v any) error {
	if len(f.Payload) == 0 {
		return nil
	}
	return json.Unmarshal(f.Payload, v)
}

// ============================ 连接面 ============================

// AgentInfo 是 daemon 在本机探测到的智能体能力。
// 不是「静态白名单声明」而是「真探出来的实装事实」：installed=false 时 web 据此置灰。
// AgentFeatureOpencodeStandalone is the per-binary OpenCode capability value reported in
// AgentInfo.Features: yes / no / refuse.
const AgentFeatureOpencodeStandalone = "opencode.standalone"

// UpdateDownload records bytes received for a particular installation or update.
type UpdateDownload struct {
	Version string `json:"version"`
	Mode    string `json:"mode"`
	Bytes   int64  `json:"bytes"`
}

// AgentPhaseShape describes how an agent produces unattended output.
type AgentPhaseShape string

const (
	AgentPhaseShapeGeneric    AgentPhaseShape = "generic"
	AgentPhaseShapeNoLeadPlan AgentPhaseShape = "no_lead_plan"
)

const (
	SendNowJoin          = "join"
	SendNowTurnEnd       = "turn_end"
	SendNowTerminalQueue = "terminal_queue"
	SendNowNone          = "none"
)

func ValidSendNowMode(mode string) bool {
	switch mode {
	case SendNowJoin, SendNowTurnEnd, SendNowTerminalQueue, SendNowNone:
		return true
	default:
		return false
	}
}

type AgentCaps struct {
	Automation      *AgentAutomationCap `json:"automation,omitempty"`
	SendNowMode     string              `json:"sendNowMode,omitempty"`
	PhaseShape      AgentPhaseShape     `json:"phaseShape,omitempty"`
	ReadOnlyWork    bool                `json:"readOnlyWork"`
	PerModelEfforts bool                `json:"perModelEfforts,omitempty"`
	Dispatchable    bool                `json:"dispatchable"`
	Resume          bool                `json:"resume"`
	JoinRunningTurn bool                `json:"joinRunningTurn"`
	Status          string              `json:"status"` // full, basic, or quiet
	PermissionModes []string            `json:"permissionModes"`
	AutoApproval    string              `json:"autoApproval,omitempty"`
	NativeNoPrompt  bool                `json:"nativeNoPrompt,omitempty"`
	UnattendedWrite bool                `json:"unattendedWrite"`
	ImageGenerate   bool                `json:"imageGenerate"`
	SecretDelivery  bool                `json:"secretDelivery"`
	ACP             bool                `json:"acp"`
	SecretModes     []string            `json:"secretModes,omitempty"`

	ResumeKeepsContext  *bool                `json:"resumeKeepsContext,omitempty"`
	OpaqueBackground    *bool                `json:"opaqueBackground,omitempty"`
	NativeSelectionCopy *bool                `json:"nativeSelectionCopy,omitempty"`
	Login               *AgentLogin          `json:"login,omitempty"`
	PermissionModeInfo  []PermissionModeInfo `json:"permissionModeInfo,omitempty"`
	Quota               *AgentQuotaCap       `json:"quota,omitempty"`
	SayHi               *AgentSayHiCap       `json:"sayHi,omitempty"`
}

type AgentLogin struct {
	Where   string `json:"where"`
	Command string `json:"command"`
}

type PermissionModeInfo struct {
	Mode   string   `json:"mode"`
	Kind   string   `json:"kind,omitempty"`
	Native string   `json:"native,omitempty"`
	Limits []string `json:"limits,omitempty"`
}

type AgentQuotaCap struct {
	Read   string `json:"read"`
	Reason string `json:"reason,omitempty"`
}

type AgentSayHiCap struct {
	Offered bool   `json:"offered"`
	Reason  string `json:"reason,omitempty"`
}

const (
	CapConvPageV1         = "agent.conv.page.v1"
	CapTermInputPasteV1   = "term.input.paste.v1"
	CapCustomAgentsV1     = "agent.custom.v1"
	CapProgramStatusV1    = "agent.program-status.v1"
	CapUnappliedDetailsV1 = "session.unapplied.v1"
	CapAgentACPV1         = "agent.acp.v1"
	CapACPModelV1         = "agent.acp.model.v1"
)

type CustomAgent struct {
	ID      string   `json:"id"`
	Display string   `json:"display"`
	Argv    []string `json:"argv"`
}

type CustomAgentSet struct {
	RequestID    string      `json:"requestId"`
	Op           string      `json:"op"` // upsert or remove
	Agent        CustomAgent `json:"agent"`
	ExpectedRev  int64       `json:"expectedRev"`
	ValidateOnly bool        `json:"validateOnly,omitempty"`
}

type CustomAgentResult struct {
	RequestID string `json:"requestId"`
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
	Rev       int64  `json:"rev"`
	ID        string `json:"id,omitempty"`
}

const (
	UpdateDownloadDelta      = "delta"
	UpdateDownloadCompressed = "compressed"
	UpdateDownloadFull       = "full"
)

type AgentSandbox struct {
	State string `json:"state"`
}

type AgentInfo struct {
	AccountStatus   AgentAccountStatus `json:"accountStatus,omitempty"`
	InstallDownload *UpdateDownload    `json:"installDownload,omitempty"`
	RunIDEcho       bool               `json:"runIdEcho,omitempty"` // True only when lifecycle frames echo the relay's runId.
	Readiness       *bool              `json:"readiness,omitempty"`
	Terminal        *bool              `json:"terminal,omitempty"` // nil = not reported; false = no terminal.
	DeliveredOn     DeliveredOn        `json:"deliveredOn,omitempty"`
	// RuntimeKey is facts only, populated for deepseek-harness. Missing means inject_missing only for deepseek-harness.
	RuntimeKey   *AgentRuntimeKeyFacts `json:"runtimeKey,omitempty"`
	Conversation *ConvSupport          `json:"conversation,omitempty"`
	Diagnostic   *journey.AgentCheck   `json:"diagnostic,omitempty"`
	Name         string                `json:"name"`              // 实例名 / vendor 别名（如 claude / codex / opencode / kimi）
	Vendor       string                `json:"vendor"`            // 厂商（如 claude-code / codex / opencode / kimi）
	Installed    bool                  `json:"installed"`         // 本机是否真装了（可执行落点命中；能否运行及版本结果见 diagnostic）
	Path         string                `json:"path,omitempty"`    // 解析出的可执行绝对路径
	Version      string                `json:"version,omitempty"` // <bin> --version 输出（首行裁剪）

	Tier    string        `json:"tier,omitempty"` // Empty for a registered vendor, "custom" for a local entry.
	Custom  *CustomAgent  `json:"custom,omitempty"`
	Caps    *AgentCaps    `json:"caps,omitempty"`
	Sandbox *AgentSandbox `json:"sandbox,omitempty"`

	// ReportChannel 标记此机器上的该智能体是否具备回传工作报告的通道。
	//
	// 为什么这件事只能由 daemon 说：通道是「起会话时把云鸢的工具面装进去」，装得上装不上
	// 取决于该 CLI 有没有一条不污染用户全局配置的注入契约，而那是本机事实。
	// relay 此前用「它是不是一次性形态」代替这个判据——那条判据把几家装不上工具面的
	// CLI 一并放过了：工单派过去，agent 认真跑完，然后没有任何东西交回来。
	//
	// 取值 ReportChannelReady / ReportChannelUnavailable；**空 = 这台 daemon 没报**
	// （旧版本），relay 回落到原先的形态判据，不因为读不到就一律拒。
	ReportChannel string `json:"reportChannel,omitempty"`

	// 模型和思考深度清单供界面展示。
	// 任一清单为空表示 CLI 没有提供可列出的选项。
	//
	// 为什么由 daemon 报：各家的模型库互不通用，且随 CLI 升级变化——我们自己维护一张表，
	// 第二天就会过时。唯一不过时的来源是那台机器上那个 CLI 此刻自己打印的取值说明
	// （只跑 `--help`，不消耗任何订阅额度）。
	//
	// 🔴 空**不等于**「这家不支持指定模型」，只等于「它没有可列的清单」：
	// 界面据此如实说「请填它认的标识」，**绝不编一个下拉出来**——编出来的清单一旦与真 CLI
	// 不符，用户选了个看着合法的值，最后在派发时才失败，比没有清单更糟。
	Models      []string          `json:"models,omitempty"`
	Efforts     []string          `json:"efforts,omitempty"`
	ModelLabels map[string]string `json:"modelLabels,omitempty"`
	// ModelEfforts is the per-model thinking-depth matrix for agents whose efforts depend on the
	// selected model (currently OpenCode 2.x). Non-empty means "efforts belong to a model"; callers
	// must not fall back to the flat Efforts list for this vendor.
	ModelEfforts map[string][]string `json:"modelEfforts,omitempty"`
	// Only a concrete, locally resolved value is reported. Missing does not mean the first option.
	DefaultModel  string `json:"defaultModel,omitempty"`
	DefaultEffort string `json:"defaultEffort,omitempty"`

	// LeadCapable 报告该智能体是否能承担领队角色。
	//
	// 领队现在是一次性只读调用。能不能这么调，取决于这家 CLI 有没有一条**已核实的只读放行写法**
	// ——没有就只能拒，绝不能不给放行策略就跑（各家默认行为天差地别，有的自动拒绝、
	// 有的停在审批上）。这同样是本机事实，只有 daemon 知道。
	//
	// 取值 LeadCapableYes / LeadCapableNo；**空 = 这台 daemon 没报**（旧版本），
	// relay 回落到原先的形态判据。
	LeadCapable string `json:"leadCapable,omitempty"`

	// ModelsRead 是**这台机器上最近一次读可选模型**的结果（成败都报，空 = 这台 daemon 没报 / 从没读过）。
	//
	// 为什么要报：清单为空有两种完全不同的原因——「这家本来就列不出」和「读了、没读成」。
	// 此前后者只写本机日志，网页和智能体看到的都是同一个空下拉，用户无从知道该做什么。
	// 报上来之后，relay 才能如实说「这台电脑上暂时读不到可选模型」并给出重新读取的入口。
	ModelsRead *ModelsRead `json:"modelsRead,omitempty"`

	// SelfInstall 报告这一家由云鸢替用户安装（目前只有 DeepSeek Harness）：界面给「安装」按钮而不是安装命令。
	// Install / InstallReason 是自管安装的进度：Install 取 AgentInstallRequested / AgentInstalling / AgentInstallFailed，空 = 没在装也没失败；
	// InstallReason 是失败的稳定原因码（AgentInstallReason*），界面按码查文案，不显示码本身。
	SelfInstall   bool   `json:"selfInstall,omitempty"`
	Install       string `json:"install,omitempty"`
	InstallReason string `json:"installReason,omitempty"`
	// InstallState 及以下字段是安装事实的唯一来源。缺省表示旧 daemon 未上报。
	// InstallReason 始终保留原始原因；旧客户端兼容值仅在 relay 出站时按接收方能力推导。
	InstallState     string                `json:"installState,omitempty"`
	InstallProgress  *AgentInstallProgress `json:"installProgress,omitempty"`
	InstallPlan      *AgentInstallPlan     `json:"installPlan,omitempty"`
	InstallNeedBytes int64                 `json:"installNeedBytes,omitempty"` // 仅 disk_space
	InstallPlatform  string                `json:"installPlatform,omitempty"`  // 仅 platform_unsupported
	InstallRetryAt   int64                 `json:"installRetryAt,omitempty"`   // Unix 毫秒；0 表示不会自动重试
	// InstallVersion 是这台电脑上的接入程序会装的那个版本（锁定版本）。只给 relay 在安装预览里如实说明，不进界面。
	InstallVersion string `json:"installVersion,omitempty"`
	// InstallSource 是这一家现在用的那一份是谁装的：AgentInstallSourceManaged（云鸢装的，受管标记在且受管入口可用）
	// 或 AgentInstallSourceSelf（电脑上用户自己装的，PATH 探测到）。空 = 旧 daemon 没报，或两份都没有。
	// 由 daemon 明确上报，relay 不从 InstallState 推导：安装状态说的是云鸢那份装到哪一步，不说现在用的是哪一份。
	InstallSource string `json:"installSource,omitempty"`
	// Status 是这一家当前不能用的原因码（DSHKeyMissing / DSHUpdateRequired），空 = 没有已知障碍。
	// 由判定它的一方填：密钥缺失由 daemon 读回，旧 daemon 由 relay 按缺能力位推出。
	Status string `json:"status,omitempty"`

	// Features 是这台机器上这个二进制的**能力判定**（键值都是字符串，空 = 这台 daemon 没报）。
	// 目前只有 OpenCode 填：`opencode.standalone`（yes / no / refuse）与 `opencode.featureProbe`（判定依据）。
	// 为什么放 map：以后别家也有「按二进制才知道」的事实，不必每次改契约。
	Features map[string]string `json:"features,omitempty"`
}

// ModelsRead 是一次读可选模型的结局。Status 取 AgentRunOptions*；Code 是失败成因的语义码
// （picker_unrecognized / probe_not_ready / needs_login …），成功时为空。
type ModelsRead struct {
	CLIVer  string    `json:"cliVer,omitempty"`
	Reading bool      `json:"reading,omitempty"`
	Status  string    `json:"status"`
	Code    string    `json:"code,omitempty"`
	At      time.Time `json:"at,omitempty"`
}

const (
	// ReportChannelReady：起会话时能把提交报告的工具面装上，因此能承接行动工单。
	ReportChannelReady = "ready"
	// ReportChannelUnavailable：装不上。派过去的工单只会安静地跑完再安静地交不回结果，
	// 所以在占用任何资源之前就该拒。
	ReportChannelUnavailable = "unavailable"

	// LeadCapableYes：有已核实的只读一次性调用写法，能当领队。
	LeadCapableYes = "yes"
	// LeadCapableNo：没有。选它当领队，每一次唤起都会失败。
	LeadCapableNo = "no"
)

// Hello 是 daemon 接入握手的 payload（Token 在 WS 升级时走 header / query，不进 body）。
//
// Agents 报告本机探测到的智能体能力：
// 上报 = KITE_DAEMON_AGENTS 允许白名单 ∩ 本机实探。relay 据 installed/path/version 给 web 置灰。
// SessionLiveState 是 daemon 重连时随 hello 重报的单个存活会话事实。
// 只重报 daemon 已经知道的事实；不知道的字段省略，不拿默认值冒充。
type SessionLiveState struct {
	SessionID        string            `json:"sessionId"`
	SyncState        string            `json:"syncState,omitempty"`
	SyncObservedAtMs int64             `json:"syncObservedAtMs,omitempty"`
	EffortState      string            `json:"effortState,omitempty"`
	ToolsAttached    *bool             `json:"toolsAttached,omitempty"`
	MCPState         map[string]string `json:"mcpState,omitempty"`
	// 这个会话已上报的对话诊断（未认出的类型与次数）；relay 重启后靠 hello 收回。
	ConvShapes  []ConvShape  `json:"convShapes,omitempty"`
	LastCommand *LastCommand `json:"lastCommand,omitempty"`
}

const (
	SyncStateFollowing = "following"
	SyncStatePaused    = "paused"
)

type SessionSyncState struct {
	SessionID    string `json:"sessionId"`
	State        string `json:"state"`
	ObservedAtMs int64  `json:"observedAtMs"`
}

// LauncherRecovery is the last launcher recovery observation reported by a daemon.
type LauncherRecovery struct {
	Reason          string `json:"reason,omitempty"`
	VanishedVersion string `json:"vanishedVersion,omitempty"`
	Evidence        string `json:"evidence,omitempty"`
}

// RunningRun describes the run and ready state of a live session reported in Hello.
type RunningRun struct {
	SessionID string `json:"sessionId"`
	RunID     string `json:"runId"`
	Ready     bool   `json:"ready"` // this run has emitted session.ready
}

type Hello struct {
	LastUpdateDownload         *UpdateDownload `json:"lastUpdateDownload,omitempty"`
	EventOutboxEpoch           string          `json:"eventOutboxEpoch,omitempty"`
	EventOutboxPendingKnown    bool            `json:"eventOutboxPendingKnown,omitempty"`
	EventOutboxPendingSessions []string        `json:"eventOutboxPendingSessions,omitempty"`
	// UpgradeRunID and UpgradeInProgress describe a daemon-reported attempt.
	UpgradeRunID      string `json:"upgradeRunId,omitempty"`
	UpgradeInProgress bool   `json:"upgradeInProgress,omitempty"`
	// BootID is the same process identity used by agent.key.release/delivered, never derived from StartedAt.
	// Missing on legacy daemons. The key vault expires rows from earlier boots by TTL or its hard cap.
	BootID string `json:"bootId,omitempty"`
	// WatchShells 是本机托管观察可用的 shell 名单（配合 CapWatchV1）。
	WatchShells              []string               `json:"watchShells,omitempty"`
	AdminRun                 *AdminRunAvailability  `json:"adminRun,omitempty"`
	RestartOutboxKnown       bool                   `json:"restartOutboxKnown"`
	RestartOutboxPending     []RestartOutboxPending `json:"restartOutboxPending"`
	RestartAttemptKnown      bool                   `json:"restartAttemptKnown"`
	RestartAttempt           *DaemonRestartAttempt  `json:"restartAttempt"`
	ActiveRemoteCommands     []ActiveRemoteCommand  `json:"activeRemoteCommands"`
	RemoteWorkSequence       uint64                 `json:"remoteWorkSequence"`
	StartedAt                string                 `json:"startedAt,omitempty"` // RFC3339 UTC process birth; stable across reconnects.
	RestartResumableSessions []string               `json:"restartResumableSessions,omitempty"`
	MachineID                string                 `json:"machineId"`
	Hostname                 string                 `json:"hostname,omitempty"`
	OS                       string                 `json:"os,omitempty"`     // 本机操作系统。web 据此显示对应指引，未上报时使用跨平台文案。
	Agents                   []AgentInfo            `json:"agents,omitempty"` // 本机实探的 agent 能力（白名单 ∩ 探测）
	CustomAgentsRev          *int64                 `json:"customAgentsRev,omitempty"`
	Workspace                string                 `json:"workspace,omitempty"` // 默认工作区
	Version                  string                 `json:"version,omitempty"`   // 用于展示的基础 SemVer，省略预发行后缀。

	// BuildRef 是完整的 daemon 构建标识，可能包含预发行后缀或 Git 提交号。
	// 多个预发行构建可以共享同一 Version，自更新时优先比较 BuildRef，
	// 缺失时才回退到 Version。
	BuildRef string `json:"buildRef,omitempty"`

	// Caps 记录 daemon 声明的连接级能力。CapTermBinary 支持在连接上发送二进制 PTY 字节。
	// 未声明时，relay 仍使用带 Base64 内容的 JSON 帧。
	Caps []string `json:"caps,omitempty"`

	// RunningSessions 是 daemon 连接或重连时上报的本机存活会话。
	//
	// 转向后 daemon 重启会经持久化重挂部分 TUI 会话（块 B），但短暂断连重连时本机会话本就还活着。
	// 无论哪种，daemon 用本字段把「此刻还活着 / 已重挂的 sessionId」如实告诉 relay；relay 据此对账：
	// 库里仍标 Running 但**不在**本上报集里的会话 = daemon 重启后真没了的「僵尸 running」→ 落
	// Done(daemon_restart)，消灭删不掉的幽灵；在集里的保持 running。与 relay 重启侧 Hydrate reconcile
	// （relay_restart）/ grace 收尸（machine_offline）/ removed 标记三条收口语义一致、不打架。
	RunningSessions []string `json:"runningSessions,omitempty"`
	// RunningRuns lists live sessions with a non-empty lifecycle run ID.
	RunningRuns []RunningRun `json:"runningRuns,omitempty"`
	// StartingRuns lists dispatched runs still in startup before local registration.
	StartingRuns []RunningRun `json:"startingRuns,omitempty"`
	// SessionStates —— daemon 重连时对存活会话的插件读回事实做一次重报（effort 状态、工具面
	// 接没接上、各注入 server 状态）。relay 重启后内存态丢失时靠它收敛；旧 daemon 不报时省略。
	SessionStates []SessionLiveState `json:"sessionStates,omitempty"`
	// FailedVersions 是 launcher 已回滚且在本机记录为失败的版本，由 selfupdate.ReadFailedVersions 读取。
	//
	// launcher 回滚崩溃新版时把坏版本写进本机 failed-versions（daemon 升级器据此拒再装）。daemon 重连时
	// 把它如实上报——这是「该机发生过回滚」的权威信号（回滚由独立 launcher 进程执行、它不连 relay，故只能
	// 经 daemon 重连后捎带）。relay 据此：① 标该机升级状态=rolled-back；② 聚合多机同一坏版本 → halt rollout
	// 并且停止向该机器推送它已标为失败的版本。旧 daemon 可以省略此字段。
	FailedVersions []string `json:"failedVersions,omitempty"`

	// FailedVersionReasons 记录各失败版本的回滚原因，由 selfupdate.ReadRollbackReasons 读取。
	//
	// 只有版本号是不够的：所有回滚在界面上都长成同一句「已回滚」，读起来像「这版代码有问题」。
	// 2026-09-07 实撞的那次真实原因是杀软把刚落盘的二进制隔离了——新版根本没崩，还成功连上过 relay。
	// 取值见 selfupdate.Reason*（crash-loop / payload-vanished）。relay 据此给出说人话的详情，
	// 用户悬停徽标就能看见该去改什么。omitempty + map 缺键都按「不知道原因」处理，向后兼容。
	FailedVersionReasons map[string]string `json:"failedVersionReasons,omitempty"`
	LauncherRecovery     *LauncherRecovery `json:"launcherRecovery,omitempty"`

	// HasRunningSessions 显式标记「本 daemon 上报了会话集」（即便集为空）。
	//
	// 防误杀 + 向后兼容关键（三态语义）：RunningSessions 走 omitempty，会把「确实零会话」的空 slice
	// 抹成缺省、与「旧 daemon 根本没报」不可分。故新 daemon **永远置 true**，relay 据本 bool 而非
	// slice 是否 nil 判：
	//   - false（旧 daemon）：relay **跳过** reconcile（无信息、不敢杀，维持现状）；
	//   - true + 空集：relay 把该机所有 Running 落 Done（daemon 重启后真清零）；
	//   - true + 有元素：差集落 Done（不在集里的才杀）。
	HasRunningSessions bool `json:"hasRunningSessions,omitempty"`

	// EndedSessions —— daemon (重)连时上报的本机可恢复窗口内「已经结束、不在 RunningSessions」的会话集
	// 包括 RestoreTUISessions 判定无法重挂的记录，以及 daemon 退出时
	// 已经标 Ended 的记录（如子进程 OOM 后 systemd 停 unit）；否则快速重连会被 ghost guard 错保成 Suspended。
	//
	// relay reconcile 对差集只做「僵尸判死 / 幽灵嫌疑挂起」：秒级重连（<ghostFlapWindow）下 replacedLive=true →
	// 把它们当「可能还活的幽灵」保护成 Suspended、等真 daemon 重连 Resume，但 daemon 永不再报活 → 卡 SuspendTTL
	// (30min) 显「重连中」。本字段把「不在存活集**是因为已结束**」这一权威区分显式告知 relay：reconcile 据此对
	// 这些 sid 直接 Done(ended_no_resume)、**绕过 replacedLive 保守守门**（daemon 明说结束，非「可能还活」推断）。
	// omitempty 向后兼容（旧 daemon 不报、旧 relay 忽略）。与 RunningSessions 互斥（诚实结束的不在存活集）。
	EndedSessions []string `json:"endedSessions,omitempty"`

	// ResumableSessions —— daemon (重)连时上报的「本机**已终结但可经 vendor 原生 resume 恢复上下文**」的会话集
	// 它包含 tui-sessions.json 中已结束且可恢复的记录，即 CLI 支持续接、
	// 有 resumeKey + 上下文落盘）的记录 sid。relay 落内存态、进 fleet 快照标 Session.Resumable，让 web 重连/刷新
	// 后仍知哪些已结束会话可「恢复会话」。**是 EndedSessions 的子集视角补充**：EndedSessions 说「这些已死」，本字段
	// 进一步说「其中这些还能 resume」。omitempty 向后兼容（旧 daemon 不报=web 一律不可恢复，零回归）。
	ResumableSessions []string `json:"resumableSessions,omitempty"`

	// LastDisconnect 记录 daemon 上一次出站连接断开的诊断信息。
	//
	// 把「断连原因」从客户机本地 daemon.log 里那行 Warn 升级为**随重连 hello 上报 relay** 的结构化
	// 信号：daemon 重连成功后告诉 relay「上次连上多久、因什么断、原始 err 文本」，relay 落结构化日志 +
	// 机器态，云端不必登客户机抓 log 即可看断连模式（如某机反复断、每次仅存活 0.4s、reason=conn_reset）。
	// 首连无「上一次」→ nil → omitempty 省略（向后兼容：旧 daemon 不带、旧 relay 收到忽略）。
	LastDisconnect *DisconnectInfo `json:"lastDisconnect,omitempty"`

	// AllowShell 报告本机终端状态。新版 daemon 默认开，KITE_DAEMON_ALLOW_SHELL=0
	// 可在本机硬关闭，容器模式强制关闭。nil 表示旧 daemon 未上报。
	// 智能体的终端授权另由 ScopeAgentShell 表示。
	AllowShell *bool `json:"allowShell,omitempty"`

	// FsAuthPending 是 macOS TCC 预检查发现当前不可访问的常用目录名称，
	// 例如尚待授权或已被拒绝的 ~/Documents。
	// daemon 通过此字段和 daemon.fs-auth-updated 上报状态，供 web 展示待办和修复指引。
	// 空值或省略表示 web 无需显示待办。
	FsAuthPending []string `json:"fsAuthPending,omitempty"`

	// CredFileFallback 表示系统密钥环写入失败后，凭证已保存在权限为 0600 的 credentials.json。
	// web 据此在机器详情显示文件存储状态和修复指引。false 或缺省时不显示。
	CredFileFallback bool `json:"credFileFallback,omitempty"`

	// SecretUnavailable —— 本机没法安全保管交付值的原因码（牵线 KD-E：预锁内存池建不起来，
	// RLIMIT_MEMLOCK 不够或 mlock 失败）。非空时 daemon 不声明 CapSecretDelivery，request_secret 在
	// daemon 本地直接返回可读原因。取值 memlock_limit / mlock_failed；只上报原因码，不含路径或数值。
	SecretUnavailable string `json:"secretUnavailable,omitempty"`
}

// FsAuthUpdated 是 daemon 向 relay 报告受保护目录授权状态变化的载荷。
// Pending 与 hello.FsAuthPending 同口径（展示名，如 ~/Documents）；空 = 全部已通过（relay 清待办）。
type FsAuthUpdated struct {
	Pending []string `json:"pending,omitempty"`
}

// DisconnectInfo 记录 daemon 上一次出站连接断开的诊断信息。
//
// 由 daemon classifyDisconnect/sanitizeErrText 据断开 err 构造，搭重连 hello 上报 relay。
type DisconnectInfo struct {
	Reason   string `json:"reason"`            // 归类（见 daemon classifyDisconnect）：auth/read_timeout/conn_reset/abnormal_1006/...
	UptimeMs int64  `json:"uptimeMs"`          // 上条连接「已连上 relay」→ 断开存活毫秒；dial 阶段就失败（没连上）=0
	ErrText  string `json:"errText,omitempty"` // 原始 err 文本（去控制字符防日志注入 + 截断 ≤256B）
}

// HelloAck 是 relay 对接入的确认。
type HelloAck struct {
	MachineID string `json:"machineId"`
	OK        bool   `json:"ok"`
	Message   string `json:"message,omitempty"`
	// Caps 是 relay 确认支持的连接级能力。缺省表示旧 relay；daemon 必须按 legacy
	// 语义退化，不能等待一个旧 relay 永远不会发送的 ACK。
	Caps []string `json:"caps,omitempty"`
	// UnavailableTools lists core MCP tools this relay does not provide. Older relays omit it.
	UnavailableTools []string `json:"unavailableTools,omitempty"`
	// SkillSections lists the section IDs in the relay's kite_get_skill response, in order. Older relays omit it.
	SkillSections []string `json:"skillSections,omitempty"`
	// WorkspacePolicy 是 relay 从本机 token scope 权威投影的默认工作区 jail，供 daemon
	// 启动期自动恢复持久会话。仅双方协商 CapWorkspaceJailV1 时存在；缺失绝不能解释成不限。
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// CapDaemonEventAck 表示 relay 会按 DeliveryID 幂等接收 daemon P0 生命周期事件，并在事件
// 已进入其权威处理路径后回 TypeDaemonEventAck。daemon hello 与 relay hello.ack 双方均声明
// 才启用 ACK 驱动的磁盘 outbox。
const CapEnrollCodeFile = "enrollCodeFile"

const CapContainerMode = "containerMode"

const CapTeamChannelV1 = "team_channel_v1"
const CapTeamSurfaceV1 = "team.surface.v1"

const CapJourneyV1 = "journey.v1"

const CapDaemonEventAck = "daemon.event-ack.v1"

// CapRuntimeOptionsAck extends the durable per-session FIFO to runtime snapshot events.
const CapRuntimeOptionsAck = "session.runtime-options-ack.v1"

const CapSessionUsageAck = "session.usage-ack.v1"

// CapSessionPluginStateAck confirms reliable effort/MCP plugin readbacks are understood.
const CapSessionPluginStateAck = "session.plugin-state-ack.v1"

// CapWorkspaceJailV1 表示 daemon 会在真正起进程/访问文件前，把请求路径与 relay 权威下发的
// effective allowed roots 都做绝对路径 + EvalSymlinks 规范化并作目录边界 containment 终判。
// 该能力必须双向协商：新 relay 对受限 scope 不向未声明能力的旧 daemon 下发；新 daemon 收到
// 未协商/未携 WorkspacePolicy 的旧 relay 命令一律 fail-closed。
const CapWorkspaceJailV1 = "workspace-jail.v1"

// SmallAttachmentMaxBytes keeps the base64 control frame below the 4 MiB WS limit.
const SmallAttachmentMaxBytes = 1 << 20
const CapSmallAttachmentV1 = "small-attachment.v1"

// CapWorkspaceCloneV1 表示 daemon 支持获取仓库到本机。
//
// 🔴 必须协商：旧 daemon 收到不认识的帧只会**静默丢掉**，而 relay 那侧要等满一次 clone 的
// 上限（分钟级）才知道没人接。协商之后它是一句立刻的「这台机器还不会取仓库」，
// 用户能据此去升级那台机器，而不是盯着一个转了五分钟的圈。
const CapWorkspaceCloneV1 = "workspace.clone.v1"

// CapShellProfilesV1 表示 daemon 会校验并执行 SessionStart.ShellProfile。Relay 只会把非空选择
// 下发给声明该能力的新 daemon，防止旧 daemon 忽略字段后把用户选择的 PowerShell 静默开成 CMD。
const CapShellProfilesV1 = "shell.profiles.v1"

// CapShellDefaultOn identifies daemons with the default-on terminal policy.
const CapShellDefaultOn = "shell.default-on.v1"

// ScopeAgentShell is the explicit machine-scope grant for agent terminal use.
const ScopeAgentShell = "agent-shell"

// CapReleaseToolsV1 由 relay 单向下发：这台机器的账号接入了发布（总开关开着、且至少有一个可用的
// 发布档案）。daemon 只在收到它时，才在会话内本地 MCP 里列出发布工具；没接入的账号看不到八件
// 调不通的工具。不需要 daemon 声明——旧 relay 不发，新 daemon 就按「不列」退化。
const CapReleaseToolsV1 = "release.tools.v1"

// WorkspacePolicy 是 relay 对一次具体动作的 effective machine scope 投影。
// 指针本身非 nil 才表示「relay 已权威判定」；AllowedRoots 的三态语义：
//   - nil：真实 unrestricted；
//   - 非 nil 且非空：只允许这些根（daemon canonical containment 终判）；
//   - 非 nil 且空：deny-all（受限 scope 无合法根时 fail-closed）。
type WorkspacePolicy struct {
	AllowedRoots []string `json:"allowedRoots"`
}

// DaemonEventFrameMaxBytes 是 daemon durable outbox 与 relay durable inbox 共同接受的单条
// session.started/turn.done/session.done JSON 信封硬上限。双方必须共用同一常量，避免 daemon 持久化一条 relay
// 永远拒收、并永久阻塞同会话 FIFO 的 poison entry。
const DaemonEventFrameMaxBytes = 256 << 10

// DaemonEventAck 是 relay 对一条可靠 daemon 终态事件的确认载荷。
// Accepted 缺省表示 true，以兼容只携 deliveryId 的旧 relay。新 relay 对 session.started
// admission 拒绝必须显式发送 false；daemon 据此删除持久 reservation，但绝不放行子进程。
type DaemonEventAck struct {
	ReasonCode string `json:"reasonCode,omitempty"`
	DeliveryID string `json:"deliveryId"`
	Accepted   *bool  `json:"accepted,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

func (a DaemonEventAck) IsAccepted() bool { return a.Accepted == nil || *a.Accepted }

// ── daemon 接入失败的原因 ──
//
// daemon 出站接入被 relay 401 拒时，拒绝响应 body 携带 reason：
//   - ReasonRotate（默认）：token 失效 / 轮换 / 临时禁用——daemon 清凭证后**重走设备授权自愈**
//     （healAuth 重新注册设备），恢复连接。
//   - ReasonRemoved：用户从 web **永久移除**了这台机器——daemon **不再重 enroll**（不自己复活），
//     清本机凭证后停掉出站循环、打印「如不再用请 service uninstall」指引退出。web 卸不了本机服务，
//     所以这里只「停连 + 引导」，不假装能远程卸载。
//
// 信号走 401 响应 body 的 reason 字段（接入鉴权在 WS 升级**前**，无 WS 帧可用），daemon
// connectOnce 已在 401 分支读 resp.Body，据此分流。旧 relay 不带 reason → daemon 按 rotate 兜底
// （向后兼容：缺字段不会误当移除）。
const (
	// ReasonRotate 是默认拒绝原因（token 轮换 / 失效）——daemon 重新设备授权自愈。
	ReasonRotate = "rotate"
	// ReasonRemoved 表示机器已被用户永久移除——daemon 停服、不再自动 device flow。
	ReasonRemoved = "removed"
	// ReasonUnavailable 表示 relay **答不出**这枚 token 有没有效（校验后端故障），随 **503**（非 401）
	// 返回：daemon 须**原样保留凭证、退避重连**，绝不清凭证、绝不重走设备授权（[2026-07-17 事故]）。
	ReasonUnavailable = "unavailable"
)

// AuthReject 是 daemon 接入被拒绝时 relay 返回的响应体。
// Reason 取 ReasonRotate / ReasonRemoved（随 401）或 ReasonUnavailable（随 503）；daemon 据此区分
// 「重 enroll 自愈」「停服不复活」与「后端故障·保留凭证重试」。
const AuthRejectReasonRetired = "retired"

type AuthReject struct {
	Error  string `json:"error"`
	Reason string `json:"reason,omitempty"`
}

// Heartbeat 是 daemon 定期上报的心跳载荷。
//
// daemon 只通过出站连接上报指标。此帧携带进程内累计
// 计数：relay 侧据此汇总成 kite_relay_daemon_* gauge。字段全 omitempty，旧 daemon（payload=nil）
// 兼容——relay Decode 出零值不影响。计数为 daemon 进程启动以来的**累计值**（重连 / 心跳失败单增），
// relay 按机器存最新值（gauge），非每次增量。
type Heartbeat struct {
	NativeTelemetryFailuresTotal uint64 `json:"nativeTelemetryFailuresTotal,omitempty"`
	ReconnectsTotal              int64  `json:"reconnectsTotal,omitempty"`        // 出站重连累计次数
	HeartbeatFailuresTotal       int64  `json:"heartbeatFailuresTotal,omitempty"` // 心跳 / 写帧失败累计次数
	// 本机 host 资源指标（[#8]）：daemon 周期采集（gopsutil），随心跳上行，relay 存进 Machine、web 卡片定时展示。
	// omitempty 向后兼容——旧 daemon 不报时为 0，web 回落不显指标。
	CPUPercent     float64 `json:"cpuPercent,omitempty"`     // CPU 占用 %（0-100）
	MemUsedPercent float64 `json:"memUsedPercent,omitempty"` // 内存已用 %（0-100）
	// 磁盘已用 %（0-100）：本机各本地固定盘里占用最高的那块（旧口径是系统盘一块；旧 relay / 旧网页仍按这一项
	// 显示与告警，所以它始终等于 Disks 里最大的 UsedPercent，Disks 缺省时就是旧 daemon 的系统盘值）。
	DiskUsedPercent float64 `json:"diskUsedPercent,omitempty"`
	// 按盘明细：Windows 各盘符、Linux / macOS 各本地磁盘（已排除光驱、网络盘、可移动盘与伪文件系统，同一块盘只算一次）。
	// 旧 daemon 不报；旧 relay / 旧网页不认这个字段、忽略即可。
	Disks           []DiskUsage          `json:"disks,omitempty"`
	FileDescriptors *FileDescriptorUsage `json:"fileDescriptors,omitempty"`
	// UpgradeBlockers 是此刻拦住这台电脑自更新的全部事项（也是 daemon 避让门数的那一份清单）。
	// UpgradeBlockersKnown=true 才表示 daemon 报了：此时空清单 = 没有任何事项拦着；旧 daemon 不报（Known 为假），relay 当「不知道」。
	UpgradeBlockersKnown bool             `json:"upgradeBlockersKnown,omitempty"`
	UpgradeBlockers      []UpgradeBlocker `json:"upgradeBlockers,omitempty"`
	UpgradeInProgress    bool             `json:"upgradeInProgress,omitempty"`
	UpgradeRunID         string           `json:"upgradeRunId,omitempty"`
	UpgradeTarget        string           `json:"upgradeTarget,omitempty"`
}

// UpdateWaitReason describes the current condition delaying a machine update.
type UpdateWaitReason struct {
	Code         string    `json:"code,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	SessionID    string    `json:"sessionId,omitempty"`
	JobID        string    `json:"jobId,omitempty"`
	RunID        string    `json:"runId,omitempty"`
	Target       string    `json:"target,omitempty"`
	Count        int       `json:"count,omitempty"`
	Since        time.Time `json:"since,omitzero"`
	NextAt       time.Time `json:"nextAt,omitzero"`
	NextAtSource string    `json:"nextAtSource,omitempty"`
}

// 拦住自更新的原因。
const (
	UpgradeBlockerShell         = "shell"          // 终端（shell）会话：一律算
	UpgradeBlockerActive        = "active"         // 近一段时间有输出 / 输入的会话
	UpgradeBlockerAwaitingInput = "awaiting_input" // 停在等用户选择的会话
	UpgradeBlockerReleaseJob    = "release_job"    // 在跑的发布任务（带 JobID，没有会话）
)

// UpgradeBlocker 是拦住自更新的一项：会话（SessionID）或发布任务（JobID），二选一。
type UpgradeBlocker struct {
	SessionID string `json:"sessionId,omitempty"`
	JobID     string `json:"jobId,omitempty"`
	Reason    string `json:"reason"`
}

// FileDescriptorUsage reports this daemon's open descriptors and effective soft limit.
// Missing means unsupported or unavailable, never zero usage.
type FileDescriptorUsage struct {
	NearLimit bool   `json:"nearLimit"`
	Count     uint64 `json:"count"`
	SoftLimit uint64 `json:"softLimit"`
}

// DiskUsage 是一块本地磁盘的占用（Heartbeat.Disks 的元素）。
type DiskUsage struct {
	Mount       string  `json:"mount"`           // Windows 盘符如 "C:"；Linux / macOS 挂载点如 "/"、"/data"
	Label       string  `json:"label,omitempty"` // 卷标（Windows 的「数据盘」之类），没有就省略；旧 daemon 不报
	TotalBytes  uint64  `json:"totalBytes"`      // 总量
	UsedBytes   uint64  `json:"usedBytes"`       // 已用
	UsedPercent float64 `json:"usedPercent"`     // 已用占比 %（0-100）
}

// AgentRunOptionsRequest 向 daemon 请求指定 CLI 支持的模型和思考深度。
// Agent 使用 wire.SupportedVendors 中记录的厂商名称。
type AgentRunOptionsRequest struct {
	KeySource  AgentKeySource   `json:"keySource,omitempty"`
	KeyVersion *AgentKeyVersion `json:"keyVersion,omitempty"`
	ReqID      string           `json:"reqId"`
	Agent      string           `json:"agent"`
}

// AgentRunOptionsResponse 是那次探测的结果。
//
// 🔴 三种结局要分得开，**不能都回一个空清单**：
//
//	ok           问到了。Models / Efforts 仍可能为空 —— 那表示「这家给不出可列的清单」，
//	             不表示「这家不支持指定模型」：界面据此请用户填它认的标识。
//	unsupported  云鸢还没有已核实的读法能问这一家。同样请用户手填。
//	unavailable  这一次没问成（没装、起不来、超时）。**绝不能拿上一次的清单冒充此刻的事实**。
type AgentRunOptionsResponse struct {
	ReqID       string            `json:"reqId"`
	Agent       string            `json:"agent"`
	Status      string            `json:"status"`
	Models      []string          `json:"models,omitempty"`
	Efforts     []string          `json:"efforts,omitempty"`
	ModelLabels map[string]string `json:"modelLabels,omitempty"`
	// ModelEfforts carries per-model efforts for vendors whose depth depends on the model.
	ModelEfforts map[string][]string `json:"modelEfforts,omitempty"`
	// Code 是失败成因的语义码（内部判据，relay 只回码不回文案）。
	// models_unavailable_policy：账号策略拒绝列出/选择模型，Status=unavailable。
	Code string `json:"code,omitempty"`
}

const (
	AgentRunOptionsOK          = "ok"
	AgentRunOptionsUnsupported = "unsupported"
	AgentRunOptionsUnavailable = "unavailable"
)

// RescanAgents 是 relay 下发的重新探测智能体命令。
// 当前无字段（按机器路由即可，机器标识在 Frame.MachineID）；留结构体便于将来扩展（如指定 vendor 子集）。
type RescanAgents struct {
	ScanID string `json:"scanId,omitempty"`
}

type JourneyEvents struct {
	Events []journey.Event `json:"events"`
}
type JourneyAck struct {
	IDs         []string `json:"ids"`
	RejectedIDs []string `json:"rejectedIds,omitempty"`
}

// AgentsUpdated 是 daemon 回传的重新探测结果。
// Agents = 与 hello 同口径的完整能力集（KITE_DAEMON_AGENTS 白名单 ∩ 本机实探，scope 过滤前）；
// relay 按该机 token scope 重过滤可见 agents 并刷新机群视图，无需 daemon 重连。
type AgentsUpdated struct {
	Agents          []AgentInfo `json:"agents,omitempty"`
	CustomAgentsRev *int64      `json:"customAgentsRev,omitempty"`
}

// ============================ 上行事件 ============================

// 会话类别区分编码智能体和远端登录 shell。
//
// 空串按 agent 处理。电脑终端只供机主使用，受本机终端状态、操作密码和工作目录限制，并记录审计。
const (
	SessionKindAgent = "agent" // 编码 agent（claude/codex/opencode）会话——既有主路
	SessionKindSSH   = "ssh"
	SessionKindShell = "shell" // 远端机器的登录 shell 在 PTY 中运行，启动前须通过额外的权限检查。
)

// IsTerminalKind reports whether the session is reserved for terminal access.
func IsTerminalKind(kind string) bool {
	return kind == SessionKindShell || kind == SessionKindSSH
}

// TerminalTarget captures the display identity of a terminal when it opens.
type TerminalTarget struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	User    string `json:"user,omitempty"`
	Address string `json:"address,omitempty"`
}

// LastCommand holds redacted shell metadata. At is Unix milliseconds. Empty
// text and at=0 indicate that a prompt was seen before any known command.
type LastCommand struct {
	Text     string `json:"text"`
	Running  bool   `json:"running"`
	ExitCode *int   `json:"exitCode,omitempty"`
	At       int64  `json:"at"`
}

type SessionLastCommand struct {
	SessionID   string      `json:"sessionId"`
	LastCommand LastCommand `json:"lastCommand"`
}

// ShellProfile 是 shell 会话的窄白名单启动形态。空值保持各平台既有登录 shell；Windows 可由
// 用户显式选择 CMD 或 PowerShell。它不是任意可执行路径，避免把 session.start 扩成命令注入面。
type ShellProfile string

const (
	ShellProfileCMD        ShellProfile = "cmd"
	ShellProfilePowerShell ShellProfile = "powershell"
)

func (p ShellProfile) Valid() bool {
	return p == "" || p == ShellProfileCMD || p == ShellProfilePowerShell
}

// PermissionMode is a validated, vendor-scoped startup profile. Empty means the CLI's native
// default. "attended" is relay/daemon-internal and always maps to the most conservative usable
// interactive profile; machine defaults can never widen it.
type PermissionMode string

const (
	PermissionModeAttended PermissionMode = "attended"
)

// PermissionModeUniversal 是与 vendor 无关、任何一家都接受的档位串：空 = 未配置，
// "default" = 该 CLI 原生默认，"attended" 是 relay/daemon 内部档（恒落最保守的可交互形态）。
var PermissionModeUniversal = []string{"", "default", string(PermissionModeAttended)}

var PermissionModeNarrowing = []string{"attended", "manual", "plan", "readOnly", "ask", "restricted", "strict", "dontAsk", "dont_ask"}
var PermissionModeRelaxing = []string{"auto", "acceptEdits", "accept_edits", "accept-edits", "auto-edit", "auto_edit",
	"yolo", "allow", "allow-all-tools", "allow-all", "autopilot", "bypassPermissions", "bypass_permissions", "fullAccess",
	"smart-approve", "auto-approve", "smart_approve", "unrestricted", "never", "approve-for-me", "bypass", "auto-accept"}

// permissionModeVocabulary 是各 vendor 的跨端档位词表（**枚举形态**，不是一串 ||）。
//
// 词表按各家官方档位补齐（2026-07-24 核对官方文档 + 本机 CLI --help）：claude 的 dontAsk、
// codex 官方三档命名（Read Only / Auto / Full Access）、copilot 的 autopilot、qoder 的 dont_ask。
// 旧档位串一律保留，存量机器配置不会因为词表更新变成「未知档」而起不了会话。
//
// 写成可枚举的表而非判定函数，是为了让 daemon 侧能做**双向**跨层断言（ttySpec 的每个键必须在
// 本词表内 + 本词表的每个档必须能被 ttySpec 解析）。此前两侧各写各的、各自的测试各自绿，
// deepseek 就漂成了两套互不相容的档位串（wire 认 readOnly/auto/fullAccess，ttySpec 表键却是
// CLI 原始串），机器设置里选任何非默认档都会被 relay 拒。
var permissionModeVocabulary = map[string][]string{
	"claude-code": {"manual", "auto", "acceptEdits", "plan", "dontAsk", "bypassPermissions"},
	"codex":       {"manual", "auto", "plan", "yolo", "readOnly", "fullAccess"},
	"opencode":    {"ask", "allow"},
	"copilot":     {"allow-all-tools", "allow-all", "autopilot"},
	"qoder":       {"accept_edits", "auto", "dont_ask", "bypass_permissions"},
	"kimi":        {"yolo", "auto", "plan"},
	"codebuddy":   {"acceptEdits", "auto", "dontAsk", "plan", "bypassPermissions"},
	// dsh 的权限只有环境变量 DSH_PERMISSION_MODE 的三取值：read-only / workspace-write /
	// danger-full-access（默认 workspace-write，2026-08-13 真机核实 0.1.0-rc.6）。这三档与
	// codex 的沙箱三档一一同义，故沿用仓内既有档位命名 readOnly / auto / fullAccess
	// （auto = 可写工作区），不为一家新造第二套词。dsh 原始串不入词表：档位串是 kite 的跨端
	// 词汇，翻译成 CLI 形态是 daemon ttySpec 的事。
	"deepseek-harness": {"readOnly", "auto", "fullAccess"},
	"antigravity":      {"accept-edits", "plan", "auto", "bypassPermissions"},
	"grok":             {"auto", "yolo"},
	"kiro":             {"approve-for-me", "allow-all"},
	"hermes":           {"accept_edits", "yolo"},
	"minimax-code":     {"plan", "auto", "bypassPermissions"},
	"command-code":     {"bypass", "auto-accept"},
	"qwen-code":        {"plan", "auto-edit", "auto", "yolo"},
	"gemini-cli":       {"auto_edit", "yolo"},
	"openclaude":       {"plan", "acceptEdits", "auto", "bypassPermissions"},
	"aider":            {"yolo"},
	"goose":            {"auto", "smart_approve"},
	"ante":             {"strict", "auto", "yolo"},
	"kilo":             {"auto"},
	"rovo-dev":         {"yolo"},
	"muse":             {"never"},
	"mistral-vibe":     {"smart-approve", "auto-approve"},
	"mimo-code":        {"allow"},
	"autohand":         {"restricted", "unrestricted"},
	"crush":            {"yolo"},
	// trae 没有任何权限开关，只有通用档 → 不登记专属档位。
}

// PermissionModeVocabulary 返回某 vendor 的**专属**档位全集（不含 PermissionModeUniversal 的通用档）。
// 返回副本，调用方改不动词表本身。未知 vendor / 无权限开关的 vendor 返回空切片。
func PermissionModeVocabulary(vendor string) []string {
	modes := permissionModeVocabulary[VendorOf(vendor)]
	out := make([]string, len(modes))
	copy(out, modes)
	return out
}

// ArchiveNotePrefix 是 termstream 归档明文中「归档说明」标注行的前缀。
// daemon↔relay 跨端契约：daemon（renderEmuPlaintext）用它标注归档已知丢失（alt-screen 仅最终一屏 /
// scrollback 打满早段滚出）；relay 归一化派生标题（termstreamFirstLine）据它跳过标注行，不让说明
// 污染归档标题。两端共享此常量作单一真相源。
const ArchiveNotePrefix = "〔kite 归档说明〕"

// SessionStarted —— 某机某 agent 起了一个会话。
type MachineUpdateScheduled struct {
	Target string `json:"target"`
	Until  string `json:"until"`
}

const CapSessionReadyV1 = "session.ready.v1"

type SessionReady struct {
	SessionID string `json:"sessionId"`
	RunID     string `json:"runId,omitempty"`
	RequestID string `json:"requestId,omitempty"`
}

type TierFallback struct {
	Tier   string           `json:"tier"`
	Reason string           `json:"reason"`
	Used   TierFallbackUsed `json:"used"`
}

type TierFallbackUsed struct {
	Route  string `json:"route"`
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

// UnappliedDetail adds a reason to the corresponding code in unappliedOptions.
type UnappliedDetail struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

type SessionUnapplied struct {
	SessionID        string            `json:"sessionId"`
	UnappliedOptions []string          `json:"unappliedOptions,omitempty"`
	UnappliedDetails []UnappliedDetail `json:"unappliedDetails,omitempty"`
}

type SessionStarted struct {
	ServerID string          `json:"serverId,omitempty"`
	Target   *TerminalTarget `json:"target,omitempty"`
	Operator string          `json:"operator,omitempty"`

	TierFallback *TierFallback `json:"tierFallback,omitempty"`

	UnappliedOptions []string          `json:"unappliedOptions,omitempty"`
	UnappliedDetails []UnappliedDetail `json:"unappliedDetails,omitempty"`

	AwaitReady bool   `json:"awaitReady,omitempty"` // registration only; session.ready completes startup
	RunID      string `json:"runId,omitempty"`      // Echoes SessionStart.RunID; absent for legacy producers.

	InitialDeliveryID      string                  `json:"initialDeliveryId,omitempty"`
	MachineUpdateScheduled *MachineUpdateScheduled `json:"machineUpdateScheduled,omitempty"`
	Resumed                *bool                   `json:"resumed,omitempty"` // nil: old producer did not report; never infer from restart count.

	RequestID string `json:"requestId,omitempty"` // echoes SessionStart.RequestID for per-tab correlation
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId"`
	Agent     string `json:"agent"`     // 实例名（如 claude）
	Vendor    string `json:"vendor"`    // 厂商（claude-code / codex / opencode）
	Workspace string `json:"workspace"` // 工作区路径
	// Optional read-only runtime evidence. Model/Effort below remain the applied startup selection.
	RuntimeOptions *RuntimeOptions `json:"runtimeOptions,omitempty"`
	// daemon 确认真正传给 CLI 的启动 effort；空表示未确认启动覆盖值。
	// relay 统一结合 RuntimeOptions 与本机明确的选项默认值投影；仍未知时省略。
	Effort string `json:"effort,omitempty"`
	// daemon 确认真正传给 CLI 的启动模型。**只有真把它拼进了启动参数才报**
	// （PTY 承载 + 有已核实写法的厂商 + 取值形态合法），否则清空——回显必须是事实，不是请求。
	// 可保留 CLI 启动别名作证据；网页 / MCP 的具体名称由 relay 统一解析。
	Model string `json:"model,omitempty"`
	// TUI 由 daemon 上报，标记会话是否有可镜像的交互式终端。
	// 为真时，web 把 term.output 渲染到终端视图。
	// 为假或缺省时，web 使用普通对话流。
	TUI bool `json:"tui,omitempty"`
	// SecretEligible 是 daemon 对这个会话的「可以接受密钥交付」结论：当前系统、权限档、版本
	// 命中了该智能体的一条真机核对记录，且进程树核对就绪。只在 daemon 于 hello 里声明了
	// CapSecretEligible 时才可信；旧 daemon 不报这个字段，relay 沿用旧的厂商 + TUI 规则。
	// 由 daemon 起会话时定下，与会话凭据一样随会话生命周期生效。
	SecretEligible bool `json:"secretEligible,omitempty"`
	// Kind 标记会话类别：SessionKindShell 表示远端登录 shell，空值或 SessionKindAgent 表示智能体。
	// daemon 权威上报，web 据此把 shell 格与 agent 格视觉区分（格头标 shell·hostname·workspace）。
	// omitempty 向后兼容——旧 daemon 不报时为空、web 回落 agent。
	Kind string `json:"kind,omitempty"`
	// StartedBy 标记会话发起账号。relay 按发起身份在 session.start 中填入
	// SessionStart.StartedBy，daemon 原样回流——relay 据此落 Session.StartedBy 贯穿创建→归档（grantee 起的会话
	// 归 grantee 账号、owner 仍能看自己机器上 grantee 会话）。omitempty 向后兼容——旧 daemon 不报时为空、
	// relay 回落 OwnerOf。daemon 不解读此字段、仅透传。
	StartedBy string `json:"startedBy,omitempty"`
	// Transport 是 daemon 实际采用的承载；ACP 协商失败后回落 PTY 时据此如实回报。
	Transport SessionTransport `json:"transport,omitempty"`
	// Action* fields are an opaque relay-authored session identity. Daemon only echoes them;
	// relay revalidates owner/project/work-order/attempt before accepting the session.
	ActionProjectID   string     `json:"actionProjectId,omitempty"`
	ActionWorkOrderID string     `json:"actionWorkOrderId,omitempty"`
	ActionRole        ActionRole `json:"actionRole,omitempty"`
	ActionAttempt     uint32     `json:"actionAttempt,omitempty"`
	// Purpose 由 daemon 原样回传 SessionStart.Purpose。relay 据此关联会话，
	// 并在收到后重新校验。
	Purpose string `json:"purpose,omitempty"`
	// EffortState 是启动深度的确认进度：requested（已请求、等 OpenCode 插件读回）/
	// confirmed（实际生效档位=所选）/ rejected（该模型没有这一档，未切换）。空 = 这一家不报。
	EffortState string `json:"effortState,omitempty"`
	// ToolsAttached 是云鸢工具面（MCP 桥）的连接结果：true/false 都是插件读回的事实；
	// 缺省 = 尚未读回（旧 daemon 也缺省）。只在 daemon 确实注入了桥时才可能为 false。
	ToolsAttached *bool `json:"toolsAttached,omitempty"`
	// MCPState 是插件读回的各个注入 MCP server 状态（名字 → 状态词）。缺省 = 没有读回。
	MCPState map[string]string `json:"mcpState,omitempty"`
	// WorkspaceRemote 是 Workspace 这个目录的 git origin 原样地址，**daemon 在本机读到的事实**：
	// relay 据此把「这台电脑的这个目录」认成账号里的项目（按归一化 remote 认亲）。
	// 不是 git 仓、没有 origin、读超时、或地址里嵌着凭据时留空——留空表示「不知道」，
	// relay 不会因此新建项目，也不会按目录名或路径去猜。旧 daemon 不报，同样当作不知道。
	WorkspaceRemote string `json:"workspaceRemote,omitempty"`
	// StartedVia 是 relay 判定的发起渠道：web、action、mcp 或 delegate。
	// json:"-"：不上线、daemon 无从自报；relay 在登记前按自己派发时的记录填入。
	StartedVia     string `json:"-"`
	SecretReason   string `json:"secretReason,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
}

// TurnDelta —— agent 文本流式输出的一片。
type TurnDelta struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text"`
}

// ToolKind 是工具调用的归一化类别。
type ToolKind string

const (
	ToolRead  ToolKind = "read"
	ToolEdit  ToolKind = "edit"
	ToolExec  ToolKind = "exec"
	ToolWrite ToolKind = "write"
	ToolOther ToolKind = "other"
)

// ToolCall —— 工具调用。Summary 如 "+12 −3" 或读取的文件名。
type ToolCall struct {
	SessionID string   `json:"sessionId"`
	Kind      ToolKind `json:"kind"`
	Target    string   `json:"target"`            // 文件 / 命令 / URL
	Summary   string   `json:"summary,omitempty"` // 人读摘要
}

// ToolResult 携带工具执行结果。
//
// Claude Code 的流式 user.tool_result.content 包含命令输出、读取内容以及搜索结果。
//
// 工具结果是审批与审计依据。持久化和审计使用原文，
// 只有展示片段允许截断：
//   - Output / Diff 是**截断后的展示片段**（超 maxInlineToolOutput 截断，避免撞 4MB 帧上限 + 落库膨胀 +
//     慢连接 enqueue 断）。Truncated=true 时 web 显「已截断、共 FullBytes 字节」。
//   - DataRef 非空 = 全文已暂存到 relay blob（复用图片 dataRef 机制），web 按需经 owner 守门的端点拉全文，
//     完整结果可供审计。
type ToolResult struct {
	SessionID string   `json:"sessionId"`
	Kind      ToolKind `json:"kind"`
	Target    string   `json:"target"`            // tool_use_id（关联对应 ToolCall）
	Summary   string   `json:"summary,omitempty"` // 人读摘要（完成 / 出错）
	IsError   bool     `json:"isError,omitempty"` // tool_result.is_error（工具执行报错）

	// Output —— 工具结果内容的展示片段（命令 stdout / 读取内容 / grep 命中）。
	// 来源 = claude tool_result.content（字符串）/ content[].text（数组块拼接）。截断只对展示。
	Output string `json:"output,omitempty"`
	// Diff —— Edit/Write 类工具的统一 diff（来自 tool_result 兄弟字段 tool_use_result.structuredPatch，
	// 本机 claude 2.1.183 实测：content 仅确认串、真正的 diff 在 structuredPatch.lines；见 validation）。
	Diff string `json:"diff,omitempty"`
	// Truncated 为真表示 Output/Diff 是被截断的展示片段，全文见 DataRef（或超限但 blob 暂存失败时仅截断）。
	Truncated bool `json:"truncated,omitempty"`
	// FullBytes 全文字节数（截断前），web 显「共 N 字节」。0 = 未截断 / 无内容。
	FullBytes int `json:"fullBytes,omitempty"`
	// DataRef relay blob 引用（全文暂存）；web 经 owner 守门端点按需拉全文。空 = 无全文备份（短输出已全在 Output）。
	DataRef string `json:"dataRef,omitempty"`
}

// PermissionRequest —— agent 发起的权限请求（写文件 / 跑命令等），归一化成审批闸门事件。
//
// Command 保留命令原文，relay 和 web 不得截断或改写。
type PermissionRequest struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"` // relay 补全，便于跨会话聚合 Inbox
	Vendor    string `json:"vendor,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Action    string `json:"action"`         // 动作类别（exec / write / …）
	Command   string `json:"command"`        // **命令 / 动作原文，全量不截断**
	Danger    bool   `json:"danger"`         // 是否危险动作（删除 / 发布 / 改密钥）
	Hint      string `json:"hint,omitempty"` // 风险提示（如「删除目录，不可撤销」）
}

// PermissionAuto 记录自动应用已记住的放行或拒绝决定。
//
// daemon 在收到 can_use_tool（claude）/ 审批 server-request（codex）时，若会话级 remembered 表
// 命中已记住的同类决定，**不发 permission.request**、直接回应 agent，但发此事件供 relay 落 audit
// + 直播 web。Decision 取 allow-always / deny-always（记住态）；ClassKey 是命中所用的指纹键
// （工具名 / action+命令首词），便于审计看「按哪条记忆放的」。Command 是原文（不截断，审计依据）。
type PermissionAuto struct {
	ReqID     string   `json:"reqId"`
	SessionID string   `json:"sessionId"`
	MachineID string   `json:"machineId,omitempty"` // relay 补全
	Vendor    string   `json:"vendor,omitempty"`
	Action    string   `json:"action"`             // 动作类别（exec / write / …）
	Command   string   `json:"command"`            // **命令 / 动作原文，全量不截断**（审计依据）
	Decision  Decision `json:"decision"`           // allow-always / deny-always（命中的记住态决定）
	ClassKey  string   `json:"classKey,omitempty"` // 命中所用的类指纹（工具名 / action+命令首词）
}

// QuestionOption 是 AskUserQuestion 中的一个可选项。
type QuestionOption struct {
	Label       string `json:"label"`                 // 选项标签（回传答案即用此 label）
	Description string `json:"description,omitempty"` // 选项说明
	Preview     string `json:"preview,omitempty"`
}

// Question 是 AskUserQuestion 中的一道题。
// Text 是问题文本（回传 answers 的 key 用它原文）；MultiSelect 为真表示可多选。
type Question struct {
	Text        string `json:"text"`
	Header      string `json:"header,omitempty"`
	MultiSelect bool   `json:"multiSelect,omitempty"`
	// Free：这道题允许「自己填写」（answers[].text 才有意义）。提问卡的题带它；读屏得来的题不带。
	Free    bool             `json:"free,omitempty"`
	Options []QuestionOption `json:"options"`
}

// QuestionRequest 是智能体通过 AskUserQuestion 发起的交互提问。
//
// 与 PermissionRequest 区分：它不是 allow/deny 审批，而是给用户的多选题——web 渲染成可点选选项，
// 用户选定后经 QuestionAnswer 回传、agent 据此续跑。**不进审批 Inbox**（不是待批操作）。
type QuestionRequest struct {
	ReqID     string     `json:"reqId"`
	SessionID string     `json:"sessionId"`
	MachineID string     `json:"machineId,omitempty"` // relay 补全，便于 web 关联
	Vendor    string     `json:"vendor,omitempty"`
	Questions []Question `json:"questions"`
}

// Usage 是一轮对话的 token 用量。
//
// 字段来自 Claude Code 流式 result 消息的 usage：
//
//	input_tokens / output_tokens / cache_read_input_tokens / cache_creation_input_tokens
//
// daemon adapter 把 snake_case 原文映射成此处 camelCase（改字段名须同步真机核对）。
// 全 omitempty：旧 daemon / 无用量的 turn 解出零值不影响。
type Usage struct {
	InputTokens         int64 `json:"inputTokens,omitempty"`
	OutputTokens        int64 `json:"outputTokens,omitempty"`
	CacheReadTokens     int64 `json:"cacheReadTokens,omitempty"`
	CacheCreationTokens int64 `json:"cacheCreationTokens,omitempty"`
	// ReasoningTokens 是输出里的推理部分（已含在 OutputTokens 内），只作说明，不另计入合计。
	ReasoningTokens int64 `json:"reasoningTokens,omitempty"`
}

// TurnStarted —— 用户已提交下一轮输入的会话级边界。relay 只在输入通过 所有权、scope 和提供方准入
// 守门且目标 daemon 在线时合成；不携 prompt 内容，供所有客户端同步 turn generation。
type TurnStarted struct {
	RunID      string `json:"runId,omitempty"` // Echoes the accepted input's run; absent for legacy producers.
	SessionID  string `json:"sessionId"`
	Generation string `json:"generation,omitempty"` // relay 分配；空值兼容旧 relay / 历史帧
	OpenedBy   string `json:"openedBy,omitempty"`   // 开这一轮的送达在 daemon 账本里的编号；空表示不是由送达开的轮。
}

// TurnDone —— 一个 turn（一问一答轮次）完成。
//
// Claude Code 流式进程、Codex app-server 和 OpenCode serve 都支持在同一进程内执行多轮对话。
// CLI 报告一轮结束后，会话进程仍可接收下一轮输入，daemon 为该轮发送 TurnDone。
// 只有会话进程退出时才发送 SessionDone，网页在此之前仍可提交输入。
//
// Claude Code 的 result 消息提供轮次用量：
//   - Usage：本 turn 的 token 用量（缺省 nil = 无用量数据，如 codex/opencode 暂未透出）。
//   - TotalCostUsd：本 turn 累计成本（美元，claude `total_cost_usd`）。
//   - ContextWindow：该模型上下文窗口总量（claude `modelUsage.<model>.contextWindow`）。
//   - ContextUsed：本 turn 实际进模型上下文的 token 数（= input + cacheRead + cacheCreation，
//     claude 无直接字段、daemon 侧由 usage 三项求和；web 据此 / ContextWindow 算占用率）。
type TurnDone struct {
	RunID string `json:"runId,omitempty"` // Echoes the accepted input's run; absent for legacy producers.

	Failure    *TurnFailure `json:"failure,omitempty"` // ACP v2 error envelope; message is diagnostic only.
	SessionID  string       `json:"sessionId"`
	Generation string       `json:"generation,omitempty"` // relay 将 daemon 完成帧绑定到对应 turn.started
	Code       string       `json:"code,omitempty"`       // turn 子类型（success / 等）
	Message    string       `json:"message,omitempty"`    // 该 turn 的最终结果文本（如有）
	// Model 和 Detail 在账号无法使用所选模型时分别保存模型名和 CLI 原始诊断。
	// relay 只透传与脱敏，不拼文案；网页按 Code 取文案、把 Model 填进 {model}、把 Detail 放进「详情」折叠并截前 200 字。
	Model         string  `json:"model,omitempty"`
	Detail        string  `json:"detail,omitempty"`
	Usage         *Usage  `json:"usage,omitempty"`
	TotalCostUsd  float64 `json:"totalCostUsd,omitempty"`
	ContextWindow int64   `json:"contextWindow,omitempty"`
	ContextUsed   int64   `json:"contextUsed,omitempty"`
	// Background 记录本轮结束后仍在运行的后台工作（Claude Code Stop 钩子的 background_tasks，
	// 2.1.291 真机核实）。非空 = 「一轮结束但后台还在跑」，relay 记 session.background、不打扰派发者。
	// 成员用定时唤醒（ScheduleWakeup）暂停时，daemon 补一项 type=wakeup、status=pending：它到点会自己续上，同样不是停下了。
	Background []BackgroundTask `json:"background,omitempty"`
	// ModelStop 表示这一轮因模型侧错误而结束。nil 表示正常结束。
	// 非空时，relay 记录 session.stalled_by_model。
	ModelStop *ModelStop `json:"modelStop,omitempty"`
}

// ModelStop 是「这一轮因模型侧错误结束」的归一结果。只放归一码与原生结构化值，不放文案；
// 界面文案由前端按 Class / Code 查表。
type ModelStop struct {
	Vendor  string `json:"vendor"`            // codex | claude-code
	Class   string `json:"class"`             // ModelStopClass*
	Code    string `json:"code"`              // ModelStopCode*
	Native  string `json:"native,omitempty"`  // 结构化原值：codex_error_info / StopFailure.error
	TurnRef string `json:"turnRef,omitempty"` // 原生 turn id（续接幂等键用）
	Excerpt string `json:"excerpt,omitempty"` // 原文摘要 ≤200 rune，daemon 已摘要，relay 再脱敏
	At      string `json:"at"`                // RFC3339Nano，原生记录里的时刻
}

// ModelStopView is the relay's latest model stop and any observed recovery.
type ModelStopView struct {
	At           string                `json:"at,omitempty"`
	Vendor       string                `json:"vendor,omitempty"`
	Class        string                `json:"class,omitempty"`
	Code         string                `json:"code,omitempty"`
	AutoContinue ModelStopAutoContinue `json:"autoContinue"`
	Breaker      *ModelStopBreaker     `json:"breaker,omitempty"`
	Limit        string                `json:"limit,omitempty"`       // usage | rate
	ResumeAt     string                `json:"resumeAt,omitempty"`    // RFC3339, from quota resetsAt
	RecoveredAt  string                `json:"recoveredAt,omitempty"` // RFC3339, observed sign-in
}

type ModelStopAutoContinue struct {
	State      string     `json:"state"`
	Count      int        `json:"count"`
	Max        int        `json:"max"`
	NextAt     *time.Time `json:"nextAt,omitempty"`
	Suppressed string     `json:"suppressed,omitempty"`
}

type ModelStopBreaker struct {
	Open  bool       `json:"open"`
	Until *time.Time `json:"until,omitempty"`
}

// ModelStop.Class 取值。表里没有的错误一律归 unknown，永远不归 transient。
const (
	ModelStopClassGeneral     = "general"      // 容量、过载、限流、额度、账号受限：一律不自动续
	ModelStopClassTransient   = "transient"    // 单次流中断、连接断开：只有 codex 可按配置续
	ModelStopClassNeedsAction = "needs_action" // 上下文满、请求或模型不被接受：不续，要换做法
	ModelStopClassUnknown     = "unknown"
)

// ModelStop.Code 取值。
const (
	ModelStopCodeCapacity = "capacity"
	ModelStopCodeQuota    = "quota"
	ModelStopCodeAccount  = "account"
	ModelStopCodeLogin    = "login"
	ModelStopCodeStream   = "stream"
	ModelStopCodeContext  = "context"
	ModelStopCodeRequest  = "request"
	ModelStopCodeUnknown  = "unknown"
)

// BackgroundTask 是一项后台工作的类型 / 状态 / 简述（不含命令原文）。
type BackgroundTask struct {
	Type        string `json:"type,omitempty"`
	Status      string `json:"status,omitempty"`
	Description string `json:"description,omitempty"`
}

// UsageDelta 是当前轮进行中的实时用量。
//
// 与 TurnDone.Usage（收尾总量）区分：这是**过程实时值**，供 web 在「运行中」status bar 显 ↓N
// （对标 TUI live status 的流式 token）。
//
// Claude Code 的一轮对话可能包含
// 多条 assistant 消息（每条带一个 message_delta），每条 message_delta.usage.output_tokens 是**该条消息**
// 的累计输出 token（新消息从小重计，非全 turn 单调）。daemon 侧把各条 message_delta 的 output_tokens
// **跨消息累加**成「本 turn 至今累计输出 token」（TurnOutputTokens），保证 web 看到的是单调增长的过程值。
// InputTokens 取最近一条 message_delta 的 input_tokens（本 turn 输入规模，基本恒定）。
type UsageDelta struct {
	SessionID string `json:"sessionId"`
	// TurnOutputTokens 本 turn 至今累计输出 token（跨 message_delta 累加，单调增长）。web 实时显 ↓N。
	TurnOutputTokens int64 `json:"turnOutputTokens,omitempty"`
	// InputTokens 最近一条 message_delta 的输入 token（本 turn 输入规模）。
	InputTokens int64 `json:"inputTokens,omitempty"`
}

// TodoStatus 是一项任务的状态。
// 取值按 claude TodoWrite 实测 enum（本机 claude 2.1.183）：pending / in_progress / completed。
type TodoStatus string

const (
	TodoPending    TodoStatus = "pending"
	TodoInProgress TodoStatus = "in_progress"
	TodoCompleted  TodoStatus = "completed"
)

// TodoItem 是智能体任务清单中的一项。
// 字段来自 Claude Code 的 TodoWrite tool_use.input.todos：
// content 是任务说明，status 是状态，
// activeForm（进行时态文案，agent 执行该项时 TUI 显示用）。
type TodoItem struct {
	Content    string     `json:"content"`
	Status     TodoStatus `json:"status"`
	ActiveForm string     `json:"activeForm,omitempty"`
}

// TodoUpdate 是智能体任务清单的全量更新。
//
// 来自 claude TodoWrite 工具：每次调用都给**完整当前清单**（非增量补丁），故 web 收到即整张替换渲染。
// daemon 在 handleAssistant 特判 tool_use.name=="TodoWrite"、解 input.todos → 此结构透出
// （同时仍 emit 常规 tool.call 让工具行可见；二者互补）。daemon→relay→web。
// SessionContext 是一次上下文用量上报：Used / Window 都是 token 数。
type SessionContext struct {
	SessionID string `json:"sessionId"`
	Used      int64  `json:"used"`
	Window    int64  `json:"window"`
}

type TodoUpdate struct {
	SessionID string     `json:"sessionId"`
	Todos     []TodoItem `json:"todos"`
}

// SessionDone / ErrorEvent —— 会话正常结束 / 出错。
type SessionDone struct {
	ExitStatus *int   `json:"exitStatus,omitempty"`
	RunID      string `json:"runId,omitempty"` // Echoes SessionStart.RunID; absent for legacy producers.
	SessionID  string `json:"sessionId"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message,omitempty"`
	// Resumable 标记会话结束后能否使用原生续接恢复上下文，由 daemon 判定。
	// relay 在快照中填写 Session.Resumable，以控制网页的恢复入口。
	// 旧 daemon 省略此字段时，网页按不可恢复处理。
	Resumable bool `json:"resumable,omitempty"`
}

// SessionApps exchanges ephemeral credentials only on the authenticated daemon connection.
const (
	TypeSessionAppsRequest  Type = "session.apps.request"
	TypeSessionAppsResponse Type = "session.apps.response"
)

type SessionAppsRequest struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
}
type SessionAppsResponse struct {
	ReqID       string        `json:"reqId"`
	SessionID   string        `json:"sessionId"`
	AppMCP      *AppMCPAccess `json:"appMcp,omitempty"`
	AppEnv      AppEnv        `json:"appEnv,omitempty"`
	Unavailable bool          `json:"unavailable,omitempty"`
}

// SessionResume 请求重新打开已结束且未删除的会话，按 sessionId 路由。
type SessionResume struct {
	Purpose           string           `json:"purpose,omitempty"`
	RunID             string           `json:"runId,omitempty"`
	AppMCP            *AppMCPAccess    `json:"appMcp,omitempty"`
	AppEnv            AppEnv           `json:"appEnv,omitempty"`
	AppMCPUnavailable bool             `json:"appMcpUnavailable,omitempty"`
	KeySource         AgentKeySource   `json:"keySource,omitempty"`
	KeyVersion        *AgentKeyVersion `json:"keyVersion,omitempty"`
	SessionID         string           `json:"sessionId"`
	WorkspacePolicy   *WorkspacePolicy `json:"workspacePolicy,omitempty"`
	// RequestID 由 relay 发起续接时生成；daemon 在 SessionStarted.RequestID 里原样回显，
	// relay 据此只认自己发出的那一次续接。老 relay 不填，老 daemon 不回显。
	RequestID      string         `json:"requestId,omitempty"`
	PermissionMode PermissionMode `json:"permissionMode,omitempty"`
	// PermissionResolve：按新建对话的规则解析 PermissionMode（空 = 默认）；解析结果是退回默认则算续接失败。
	// 只发给声明了 CapSessionResumeModeV2 的电脑端。
	PermissionResolve bool `json:"permissionResolve,omitempty"`
	// NativeTimers=off：关掉 Claude 自带的定时工具（ScheduleWakeup、CronCreate）。缺省表示不动。
	NativeTimers string `json:"nativeTimers,omitempty"`
}

// SessionForget 在 relay 删除会话后发送给该会话所在机器。
// 在线时，daemon 清除 tui-sessions.json 中该会话的续接记录。按 machineId 路由。
type SessionForget struct {
	SessionID string `json:"sessionId"`
}

// SessionResumeCheck 由 relay 向 daemon 查询已结束会话是否仍可恢复。
// 结果不缓存：原生记录、工作目录、本机会话记录任一项都可能在对话结束后消失。
type SessionResumeCheck struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
}

// SessionResumeCheckResult —— daemon → relay 的现查结果。Available=false 时 Reason 是码：
// no_record / unsupported / workspace_missing / native_missing。
type SessionResumeCheckResult struct {
	SessionID string `json:"sessionId"`
	RequestID string `json:"requestId"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// SessionRemoved —— session.removed 帧载荷：被删掉的会话编号。
type SessionRemoved struct {
	SessionID string `json:"sessionId"`
}

// SessionViewers 是 relay 发给 daemon 的会话观众状态，见 TypeSessionViewers。
// HasViewer=false → daemon 静默该会话的 term.output 上推；true → 恢复上推并先补发一次 snapshot。
// 未收到过本帧的会话默认有观众（照常上推）——失效方向必须朝「多发」。
type SessionViewers struct {
	SessionID                 string `json:"sessionId"`
	HasViewer                 bool   `json:"hasViewer"`
	HasConversationViewer     bool   `json:"hasConversationViewer,omitempty"`
	HasConversationSubscriber bool   `json:"hasConversationSubscriber,omitempty"`
}

// SessionAITitle 是 daemon 向 relay 上报的智能体生成的会话名。
// Title 非空才有意义。relay 对仍是自动名的标题采用最新值，同名无需更新。
type SessionAITitle struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
	// Explicit 表示名称来自用户在 CLI 中的操作，例如 Codex 的 /rename。
	// 用户改名以最新一次为准，relay 不按「只认第一次」处理；旧 relay 不认这个字段时退回原语义（只认第一次）。
	Explicit bool `json:"explicit,omitempty"`
}

// SessionSuspended —— 会话挂起·可重连（[修 #13]）：daemon 离线但会话槽未真结束（EndedAt=nil），web 显
// 「离线·重连中、可恢复」而非「已结束」。daemon 回来即复活（reconcile 或重挂 session.started 重发）。
type SessionSuspended struct {
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"`
	Code      string `json:"code,omitempty"` // 挂起原因（machine_offline）
	Message   string `json:"message,omitempty"`
}

type ErrorEvent struct {
	SessionID string `json:"sessionId,omitempty"`
	Code      string `json:"code,omitempty"`
	Message   string `json:"message"`
}

// SessionError 是 daemon 上报的会话启动或意外退出错误。
// 带 MachineID 让 web 把错误关联回「在哪台机起会话」的发起动作；StderrTail 是子进程
// stderr 末尾若干行（如 "claude: command not found" / 未登录提示），供真机自诊断。
type SessionError struct {
	RunID             string                   `json:"runId,omitempty"`
	RequestID         string                   `json:"requestId,omitempty"`         // echoes SessionStart.RequestID for startup failures
	SessionID         string                   `json:"sessionId,omitempty"`         // 起会话失败时可能还没分配 sessionId
	MachineID         string                   `json:"machineId,omitempty"`         // 关联发起动作（relay 补全/透传）
	Code              string                   `json:"code,omitempty"`              // 机器可读错因（not_found / workspace_invalid / exit_<n> …）
	Message           string                   `json:"message"`                     // 人读错误概述
	StderrTail        string                   `json:"stderrTail,omitempty"`        // 子进程 stderr 末尾 N 行
	RetryAfterSeconds *int                     `json:"retryAfterSeconds,omitempty"` // Optional positive integer seconds before retry.
	Detail            *LaunchFlagRefusalDetail `json:"detail,omitempty"`
	HostKey           *SSHHostKeyFacts         `json:"hostKey,omitempty"`
}

// SSHHostKeyFacts describes the presented SSH identity and any expected identity.
type SSHHostKeyFacts struct {
	Algorithm          string `json:"algorithm"`
	Fingerprint        string `json:"fingerprint"`
	TrustedAlgorithm   string `json:"trustedAlgorithm,omitempty"`
	TrustedFingerprint string `json:"trustedFingerprint,omitempty"`
}

// LaunchFlagRefusalDetail identifies the configured option that prevented startup.
type LaunchFlagRefusalDetail struct {
	Arg string `json:"arg"`
}

// ── 交互式终端镜像帧 ──

// TermOutput —— PTY 渲染好的终端字节，上行镜像到网页 xterm（daemon→relay→web）。
// DataB64 是 PTY 原始字节的 base64（含 ANSI 转义序列，web 端 term.write 原样喂回 xterm 渲染）。
// Seq 单调递增，供调试 / 未来重连补屏判 gap（M0 仅直播、不据此补屏）。
type TermOutput struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq,omitempty"`
	DataB64   string `json:"dataB64"`
}

// TermInput —— web 按键 / 粘贴字节，下行写入 PTY stdin（web→relay→daemon）。
// DataB64 是按键序列的 base64（xterm onData 已把方向键 / Ctrl / 粘贴归一为终端字节）。
// Generation 与触发新 turn 的 Enter 同帧下发，避免独立 turn.started 已入队而 term.input 因队列满
// 丢失的半提交。空值兼容旧 relay / 普通非提交按键。
type TermInput struct {
	RequestID  string `json:"requestId,omitempty"` // Content-free trace for paste/submit boundaries.
	SessionID  string `json:"sessionId"`
	DataB64    string `json:"dataB64"`
	Generation string `json:"generation,omitempty"`
	Paste      bool   `json:"paste,omitempty"`
	Submit     bool   `json:"submit,omitempty"`
	// Via / WaitID：智能体经工具对一张提问卡逐键作答时由 relay 填（Via=agent，WaitID 是卡编号），
	// daemon 据此记这张卡最后一次作答输入的来源；网页极客模式里敲的键盘两项都空，按在终端里答的算。
	Via    string `json:"via,omitempty"`
	WaitID string `json:"waitId,omitempty"`
	// Intent：只由 relay 填。force_queued 表示这次写的 ESC 是「强制送达」——codex 对话由 daemon 打断
	// 当前一轮，再把 codex 排队里的那条单独发出（只对声明了 CapCodexAppServerV1 的 daemon 填）。
	Intent string `json:"intent,omitempty"`
}

// TermInputIntentForceQueued identifies terminal input sent for force delivery.
const TermInputIntentForceQueued = "force_queued"

// ClaudeSendNowKeys is the default chat:sendNow chord, Ctrl+X Ctrl+S.
const ClaudeSendNowKeys = "\x18\x13"

// TermResize —— 终端尺寸变化（web→relay→daemon）：daemon 据此 pty.Setsize，agent 收 SIGWINCH 重排。
// Transient 标记为触发重绘而临时改变行数及随后恢复的帧。
// relay 不为这些帧发送 term.size，以免其他观看端同步这一临时尺寸。
// daemon 仍调用 Setsize。
type TermResize struct {
	SessionID string `json:"sessionId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	Transient bool   `json:"transient,omitempty"`
}

// TermSize 是 relay 向 web 发送的 PTY 尺寸通告。
// 载荷与 TermResize 同构但方向相反、独立成型（web 按帧型分发，语义不混）。
type TermSize struct {
	SessionID string `json:"sessionId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// TermWatch 声明当前网页连接观看的完整会话集合。
// 全集整体替换（幂等抗乱序）；空集合法 = 本连接暂不看任何 PTY 流。见 TypeTermWatch。
type TermWatch struct {
	SessionIDs []string `json:"sessionIds"`
}

// TermAck 由 web 向 relay 确认该会话的终端组件已消费直到 Seq 的 term.output。
// relay 据此更新此连接上该会话的在途字节数。
type TermAck struct {
	SessionID string `json:"sessionId"`
	Seq       int64  `json:"seq"`
}

// TermAttach 将网页粘贴或拖入的图片和文件通过 relay 交给 daemon。
//
// 附件从以下两种通道之一传输：
//   - 小文件（≤2.5MB）走 DataB64 内联——base64 膨胀 4/3 后仍稳过 relay 4MB 单帧上限。
//   - 大文件（>2.5MB）走 DataRef 引用：web 先 POST /v1/blobs 暂存拿 dataRef，本帧只带 dataRef
//     （帧极小），daemon 收到经出站 HTTPS fetchBlob(dataRef) 取回——绕开 inline base64 撞 4MB 帧
//     上限，复用图像和工具结果的对象引用通道。
//
// daemon 落到 <workspace>/.kite-uploads/<name>、把绝对路径注入 PTY stdin，agent 经 Read 读到图/文件。
type TermAttach struct {
	SessionID       string           `json:"sessionId"`
	Mime            string           `json:"mime,omitempty"`
	Name            string           `json:"name"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
	// DataB64 内联文件字节（小文件路）；与 DataRef 二选一。
	DataB64 string `json:"dataB64,omitempty"`
	// DataRef 是 relay 暂存的附件引用，daemon 用 fetchBlob 取回。与 DataB64 二选一。
	DataRef string `json:"dataRef,omitempty"`
	// Digest 是 web 投递前计算的附件 SHA-256 十六进制摘要。daemon 校验失败时拒绝注入。
	// 空 = 旧 web → daemon 跳过（向后兼容）。
	Digest string `json:"digest,omitempty"`
}

// TermSnapshotRequest 在网页打开或重连时请求终端快照。
type TermSnapshotRequest struct {
	SessionID string `json:"sessionId"`
}

// TermSnapshotResponse —— daemon 回当前终端回滚缓冲（daemon→relay→web，只直播不落库）。
// DataB64=ring 原始字节 base64（最近 N KB），web 一次性 term.write 重放补屏；LastSeq=ring 截止时
// 的 term.output 序号，web 据此对后续 live 帧去重（只应用 seq>LastSeq，避免重连重叠重复）。
// Cols 和 Rows 是渲染快照时 VT 模拟器的列数和行数，与快照字节在 emuMu
// 下原子取得——web 先把 xterm resize 到该行列再写快照（字节落进渲染时的原生网格、零 reflow），
// 写完再统一收敛到容器尺寸。0 = 旧 daemon 无此字段，web 回落「fit 后直写」现行为（向后兼容）。
type TermSnapshotResponse struct {
	SessionID string `json:"sessionId"`
	DataB64   string `json:"dataB64"`
	LastSeq   int64  `json:"lastSeq"`
	Cols      uint16 `json:"cols,omitempty"`
	Rows      uint16 `json:"rows,omitempty"`
}

// TermSnapshotPersist 由 daemon 在交互会话结束时上报最终屏幕快照。
//
// 与 term.snapshot.response（重连补屏、只直播不落库）区分：这是**会话结束那一刻**的回滚缓冲，
// daemon 在 emitDone 前发一帧、relay **持久化到会话记录**（Session.TermSnapshot 列）。会话已亡、
// daemon 已退，web 之后点开这条 ended TUI 会话无人可再请求 snapshot——relay 把持久化的这帧随
// session.history 回灌成 term.snapshot.response 给 web 渲染，取代当前空白（红线：终端有状态序列，
// 只存最终屏一帧、有界=ring 256KB 上限）。不透传给 web 实时流（它结束态才有意义）。
type TermSnapshotPersist struct {
	SessionID string `json:"sessionId"`
	DataB64   string `json:"dataB64"`
	LastSeq   int64  `json:"lastSeq"`
}

// 菜单样式：numbered 按数字选择，arrow 按方向键移动高亮。
const (
	TermMenuStyleNumbered = "numbered"
	TermMenuStyleArrow    = "arrow"
)

// TermMenuOption 是探测到的菜单项。Index 从 0 开始，按渲染顺序排列。
// Key=可直接按下跳选的字符（编号菜单为 "1".."9"，箭头菜单为 ""）；Label=去 ANSI 后的可读文案。
type TermMenuOption struct {
	Index int    `json:"index"`
	Key   string `json:"key,omitempty"`
	Label string `json:"label"`
	// Kind：free_text=自由输入行（点它要带 text）；chat=「聊聊这个问题」（作废提问、回到输入框）；
	// submit=多选的提交行（不单独点选，由 picks 一次答完）；普通选项为空。旧网页不认就当没有这几行。
	Kind string `json:"kind,omitempty"`
	// Checked：多选里此刻是否已勾上。
	Checked bool `json:"checked,omitempty"`
}

// TermMenu 描述 daemon 从交互式终端探测到的菜单，实时转发且不持久化。
// 借用与 QuestionOption 同形态便于 web 复用 chips 渲染。
type TermMenu struct {
	SessionID string `json:"sessionId"`
	// MenuID 是 style + prompt + 各 option.Label 的稳定短哈希（fnv64a hex）：web 回选时带回，daemon 注入前
	// 重探校验，防对已变更/消失的菜单误注入（stale guard）。
	MenuID string `json:"menuId"`
	// Style: "numbered"=编号菜单（按数字跳选）；"arrow"=箭头高亮菜单（按方向键移动高亮）。
	Style   string           `json:"style"`
	Prompt  string           `json:"prompt,omitempty"`
	Options []TermMenuOption `json:"options"`
	// HighlightIndex 当前高亮项（arrow 风格用于算方向键步数）；未知/编号风格为 -1。
	HighlightIndex int `json:"highlightIndex"`
	// Multi：多选题。答的时候带 picks（勾选的选项编号），不逐项点选。
	Multi bool `json:"multi,omitempty"`
}

// TermQuestions is current-screen question state, not a legacy question.request.
// Empty BatchID / Count=0 clears it. A stable BatchID spans opening and answering
// individual questions; Complete is false when some question text is off screen.
type TermQuestions struct {
	SessionID string     `json:"sessionId"`
	BatchID   string     `json:"batchId"`
	Count     int        `json:"count"`
	Questions []Question `json:"questions"`
	Complete  bool       `json:"complete"`
	Mode      string     `json:"mode,omitempty"`
	OpenKeys  []string   `json:"openKeys"`
	// Card 是这一问对应的对话卡（提问卡）。relay 据此判断「卡能在这里答时，智能体只走 answer_session_menu」。
	Card *TermQuestionCard `json:"card,omitempty"`
}

// TermQuestionCard 是 term.questions 附带的对话卡状态：卡的编号、能不能在这里作答、卡处在哪一步（ConvPhase*）。
// 卡状态一变（进驱动、停手、已离开、收卡）daemon 重发一次。
type TermQuestionCard struct {
	WaitID      string `json:"waitId"`
	Answerable  bool   `json:"answerable"`
	Dismissible bool   `json:"dismissible,omitempty"`
	Queued      bool   `json:"queued,omitempty"`
	Phase       string `json:"phase,omitempty"`
}

// TermMenuSelect 表示网页选中的菜单项。OptionIndex 对应 TermMenuOption.Index。
// RequestID 非空时 daemon 按 CapTermMenuResultV1 回 term.menu.result；为空（旧网页）照旧不回。
type TermMenuSelect struct {
	SessionID   string `json:"sessionId"`
	MenuID      string `json:"menuId"`
	OptionIndex int    `json:"optionIndex"`
	RequestID   string `json:"requestId,omitempty"`
	// Text 是自由输入项要填的内容（点的是 kind=free_text 的选项时必带，其它项带了会被拒）。
	Text string `json:"text,omitempty"`
	// Picks 是多选要勾上的选项编号（TermMenuOption / ConvOption 的 Index）；多选必带，单选带了会被拒。
	Picks []int `json:"picks,omitempty"`
}

// DirEntry 是目录列表中的一项。列表只包含目录。
type DirEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
}

// DirListModeGit 指定 dir.list 扫描常用路径下的 Git 仓库。
// 旧 daemon 忽略 Mode 并返回目录列表，web 据此回退到普通浏览。
const DirListModeGit = "git"

// DirListRequest —— web 请求列某机器某目录的子目录（web→relay→daemon）。
// Path 空 = 该机家目录起点；ReqID 由 web 生成，供响应按 reqId 关联回正确的浏览面板。
// Mode 为 git 时忽略 Path，扫描结果通过 Repos 返回。
// Prefixes 由 **relay 权威覆写**（受限 scope 的安全工作区前缀，daemon 只在其内扫描）——
// 客户端自报值不被信任（relay 一律重写），与 AllowsWorkspace 同口径。
type DirListRequest struct {
	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Path            string           `json:"path,omitempty"`
	Mode            string           `json:"mode,omitempty"`
	Prefixes        []string         `json:"prefixes,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// GitRepoEntry 是 Git 仓库扫描结果的一项。Name 是仓库目录名，Path 是绝对路径。
// 按活跃度（.git 修改时间）倒序，常用仓靠前。
//
// Remote 是 origin 的地址，用于识别不同机器上的同一项目。
// 缺少 origin 的仓库仍可选择，Remote 留空。
type GitRepoEntry struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Remote string `json:"remote,omitempty"`
}

// DirListResponse —— daemon 回的目录列表（daemon→relay→web）。
// Path 是已解析的绝对路径（~ 展开后）；Parent 是上级目录（已在根则为空）；Error 非空表示列失败。
// Volumes 是该机的盘符/卷根列表（仅 Windows 非空，如 ["C:\\","D:\\"]）——Windows 多盘符之间
// 无公共父目录，无法靠「上级」横向切换，故每次响应都附带全部盘符供 web 渲染切换条；Unix 单根，恒空。
type DirListResponse struct {
	ReqID     string     `json:"reqId"`
	MachineID string     `json:"machineId,omitempty"` // relay 补全
	Path      string     `json:"path"`
	Parent    string     `json:"parent,omitempty"`
	Entries   []DirEntry `json:"entries"`
	Volumes   []string   `json:"volumes,omitempty"`
	Error     string     `json:"error,omitempty"`
	// ErrorCode 是 Error 的稳定语义码，例如 dir_timeout、bad_path 或
	// `not_authorized`。
	//
	// 🔴 Error 一直是**中文文案**，而它会原样显示给用户——英文界面下就是一句中文。
	// web 那边更糟：它用 `error.includes('超时')` 来判断是不是超时，措辞一改判断就失效。
	// 码是给程序看的、文案是给人看的，两者从此分开：界面按码查自己语言的文案，
	// 认不出的码回落显示 Error 原文（旧 daemon 不带码，仍照旧可用）。
	ErrorCode string `json:"errorCode,omitempty"`
	// Repos 保存 Git 扫描结果，普通目录浏览时为 nil。此字段必须保留：
	// git 扫描合法的空结果必须编码为 []，否则 web 会把字段缺失误判成“不支持 git 模式的旧 daemon”，
	// 瞬间回落到浏览视图并把空 Path/Entries 伪装成空目录。旧 daemon 仍因字段缺失而诚实回落。
	Repos []GitRepoEntry `json:"repos"`
	// Truncated —— git 扫描命中预算上限（时长/目录数/仓数），列表可能不全（诚实标注，web 提示）。
	Truncated bool `json:"truncated,omitempty"`
}

// DirListMaxServeMillis 是 daemon 对一次目录 / git 扫描请求的**响应硬顶**，也是三层等待的公共锚。
//
// 🔴 这条链上有三个各自独立的等待，谁都不知道另外两个是多少：
//   - daemon：git 扫描的「预算 + 宽限」，超窗必回已积累的部分结果（apps/kite-daemon/gitrepos.go）
//   - web：DIR_LIST_TIMEOUT_MS，超窗把转圈换成诚实降级（apps/kite-web/src/stores/dir.ts）
//   - relay：internalDirListTimeout，list_workspaces 这类内部调用方的等待
//     （apps/kite-relay/code_project_scan.go）
//
// 不变量：**daemon 硬顶 ≤ 本值 < web 超时 < relay 内部超时**。任何一层比 daemon 先放弃，
// 用户拿到的就是一句「超时」，而不是那份本来会到的部分结果——而且三个常量分散在两种语言里，
// 单独改小任何一个都不会有人变红。
//
// 多根目录扫描会增加开销，因此各端的超时须为部分结果的返回预留时间。
const DirListMaxServeMillis = 6000

// GitStatusRequest 请求会话工作区的 Git 状态。
// web 只带 ReqID + SessionID；MachineID / Workspace 由 **relay 权威覆写**（sessionId 反查会话
// 登记的机器与 workspace，客户端自报不被信任——与 DirListRequest.Prefixes 同一信任口径），
// daemon 只在该 Workspace 下采集、不解析任何客户端路径。
type GitStatusRequest struct {
	ReqID           string           `json:"reqId"`
	SessionID       string           `json:"sessionId"`
	MachineID       string           `json:"machineId,omitempty"`
	Workspace       string           `json:"workspace,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// GitStatusResponse 由 daemon 返回工作区 Git 状态，经 relay 传给 web。
// IsRepo=false 是诚实态（workspace 不是 git 仓）而非错误；Error 非空表示采集失败
// （git 未装 / 子进程超时等），此时其余字段尽力而为（超时兜底仍可能带回 Branch）。
// HasUpstream 区分「无上游分支」与「ahead/behind 恰为 0」——前者 web 不显示同步计数。
type GitStatusResponse struct {
	ReqID       string `json:"reqId"`
	SessionID   string `json:"sessionId,omitempty"`
	MachineID   string `json:"machineId,omitempty"` // relay 补全
	Workspace   string `json:"workspace,omitempty"`
	IsRepo      bool   `json:"isRepo"`
	Branch      string `json:"branch,omitempty"`
	Detached    bool   `json:"detached,omitempty"`
	HasUpstream bool   `json:"hasUpstream,omitempty"`
	Ahead       int    `json:"ahead,omitempty"`
	Behind      int    `json:"behind,omitempty"`
	Staged      int    `json:"staged,omitempty"`
	Unstaged    int    `json:"unstaged,omitempty"`
	Untracked   int    `json:"untracked,omitempty"`
	// 最近一次提交（git log -1）：短 SHA + 主题行。空仓（无提交）两者皆空、不算错误。
	LastCommitShortSHA string `json:"lastCommitShortSha,omitempty"`
	LastCommitSubject  string `json:"lastCommitSubject,omitempty"`
	// LocalBranches 来自 git branch --format='%(refname:short)'，供 web 显示分支选择器，
	// 也供 daemon 验证分支是否存在。列表为空时 web 仅显示当前分支。
	LocalBranches []string `json:"localBranches,omitempty"`
	// RemoteBranches 是远端跟踪分支列表：
	// 形如 `origin/main`、`origin/release/v0.6.3`（固定 argv `git branch -r --format='%(refname:short)'`
	// 只读、白名单），已剔除 `origin/HEAD`（符号引用、非可切分支）。
	//
	// 为何必须与 LocalBranches 并存而非合并：消费方需据此区分「本地已有」与「仅远端有」——
	// 前者 switch 直切，后者须 `switch --track` 建跟踪分支。此前只有 LocalBranches，web
	// 把「不在本地列表里的名字」判为新建分支 → `switch -c` 从当前 HEAD 派生同名空壳分支
	// （R4 数据正确性缺陷）。
	//
	// 空 = 无远端 / 采集失败 / 旧 daemon 不采。消费方须诚实降级（不得把空判为「远端无分支」→
	// 又退回误判新建）；旧 web / 旧 App（Swift 侧全走 decodeIfPresent）忽略未知字段，本仓可先行发版。
	RemoteBranches []string `json:"remoteBranches,omitempty"`
	Error          string   `json:"error,omitempty"`
}

// ── 受控 Git 操作的稳定协议值，不包含破坏性子命令 ──
// 强推、硬重置、删除分支、强制切换和清理工作树等操作，通过智能体的原生审批流程执行。
const (
	GitOpFetch  = "fetch"  // git fetch（更新 remote-tracking，不动工作区）
	GitOpPull   = "pull"   // git pull --ff-only（仅快进；diverged 即拒、交 agent）
	GitOpPush   = "push"   // git push（当前分支 → 其 upstream）
	GitOpSwitch = "switch" // git switch <existing-local-branch>（仅切已存在本地分支）
	// GitOpSwitchCreate 用 git switch -c <new-branch> 从当前 HEAD 新建并切换分支。
	// 已有同名分支时命令失败。daemon 执行此操作，避免依赖智能体沙箱对 .git 的写权限。
	GitOpSwitchCreate = "switch-create"
	// GitOpSync 先运行 git pull --ff-only，成功后再运行 git push。
	// 它在推送前以快进方式纳入上游提交。
	// 分叉（pull 非 ff）/ push race 非快进 → 结构化 refused=diverged 交终端 rebase，绝不透传 git hint。
	GitOpSync = "sync"
)

// IsAllowedGitOp 报告操作是否属于受控 Git 命令。
// **单一来源**：relay 下行守门（防御纵深）与 daemon 执行前终判**共用**此判定，白名单只此一处，
// 不在两端各写一份漂移。白名单外一律拒（daemon 回 refused=whitelist / relay 拒路由）。
// sync 是复合 op，daemon 内部只跑白名单内的 pull --ff-only + push（无破坏性旗标），RCE 面不扩。
func IsAllowedGitOp(op string) bool {
	switch op {
	case GitOpFetch, GitOpPull, GitOpPush, GitOpSwitch, GitOpSwitchCreate, GitOpSync:
		return true
	default:
		return false
	}
}

// ── git.exec 拒绝原因，用于回传和审计 ──
const (
	GitExecRefusedClean     = "clean"     // 干净门自查：工作区有改动，拒直执行、回退注入（TOCTOU 兜底）
	GitExecRefusedWhitelist = "whitelist" // 子命令不在白名单 / 目标分支非已存在本地分支
	GitExecRefusedScope     = "scope"     // relay 侧守门拒（grantee 禁写 / 越权）——daemon 侧不产此值
	GitExecRefusedTimeout   = "timeout"   // 执行超时（大仓 / 目录等待系统授权）
	// GitExecRefusedDiverged 仅在 sync 中使用，表示本地与上游分叉，无法快进
	// 或 pull→push 间远端又动的 push race 非快进——ff 不可、需在终端 rebase 整合。web 转注入 rebase 指令，
	// **绝不把 git `hint:` 原文塞 Error 甩屏**（治本次「操作失败：…fetch first…」裸报错）。
	GitExecRefusedDiverged = "diverged"
)

// GitExecRequest 是 web 经 relay 发往 daemon 的受控 Git 操作请求。
// web 只带 ReqID + SessionID + Op(+Branch)；MachineID / Workspace 由 **relay 权威覆写**
// （与 GitStatusRequest 同信任口径，客户端自报不被信任）。Branch 仅 Op=switch 时有意义，daemon
// 先据读侧回带的本地分支白名单**精确校验存在**、再作**单一 argv 参数**传入（绝不进命令字符串拼接）。
type GitExecRequest struct {
	ReqID           string           `json:"reqId"`
	SessionID       string           `json:"sessionId"`
	MachineID       string           `json:"machineId,omitempty"`
	Workspace       string           `json:"workspace,omitempty"`
	Op              string           `json:"op"`               // fetch / pull / push / switch / switch-create / sync（白名单外 daemon 拒 whitelist）
	Branch          string           `json:"branch,omitempty"` // switch：目标本地分支名（须已存在）；switch-create：新分支名（须不存在 + 过 check-ref-format）
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// GitExecResponse 是 daemon 经 relay 返回给 web 的 Git 操作结果。
// Ok=true 表示已执行；Refused 非空表示未执行（clean/whitelist/scope/timeout，见常量）；
// Ahead/Behind 是执行后重采的同步数（成功时 web 直接反映归零）；Error 是人读错因（执行失败时）。
type GitExecResponse struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId,omitempty"`
	MachineID string `json:"machineId,omitempty"` // relay 补全
	Workspace string `json:"workspace,omitempty"`
	Op        string `json:"op,omitempty"`
	Ok        bool   `json:"ok,omitempty"`
	Refused   string `json:"refused,omitempty"`
	Ahead     int    `json:"ahead,omitempty"`
	Behind    int    `json:"behind,omitempty"`
	Error     string `json:"error,omitempty"`
}

// ── 跨机委派路由帧 ──
//
// 安全红线：relay **以连接登记身份为准**——OriginMachineID / OriginActor 是 daemon 自报，relay 一律以
// 认证连接的 machineID + authn.OwnerOf 为准，OriginActor 绝不用于授权判定（仅审计留证）。Command / Prompt
// 是原文（审批 / 审计依据），relay 不截断 / 改写。

// RemoteExecRequest —— 发起机请求在目标机跑一条 shell 命令（写类，过授权门）。
type RemoteExecRequest struct {
	SessionID       string `json:"sessionId,omitempty"` // Initiating authenticated MCP session; omitted by legacy daemons.
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"` // daemon 自报，relay 不信（以连接登记为准）
	TargetMachineID string `json:"targetMachineId"`
	OriginActor     string `json:"originActor,omitempty"` // 不可信，仅审计留证
	Command         string `json:"command"`               // **命令原文，不截断**
	// Argv is the shell-free execution form used by delegated applications. Ordinary interactive
	// remote execution continues to use Command; senders must set exactly one of the two.
	Argv            []string         `json:"argv,omitempty"`
	Workdir         string           `json:"workdir,omitempty"`   // 可选：目标机侧工作目录（[F 批]，空=目标机默认工作区）
	TimeoutMs       int64            `json:"timeoutMs,omitempty"` // 发起方请求的执行超时，由目标 daemon 执行。
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// RemoteExecResponse —— 目标机执行结果 / relay 侧诚实错误，回投发起机。
// Status 取 wire.RemoteStatus*（ok / op_password_required / denied / error）；Error 是人读错因。
type RemoteExecResponse struct {
	ResolvedMachineID  string `json:"resolvedMachineId,omitempty"`
	ReqID              string `json:"reqId"`
	OriginMachineID    string `json:"originMachineId,omitempty"`
	TargetMachineID    string `json:"targetMachineId,omitempty"`
	Status             string `json:"status"`
	Stdout             string `json:"stdout,omitempty"`
	Stderr             string `json:"stderr,omitempty"`
	ExitCode           int    `json:"exitCode,omitempty"`
	EffectiveTimeoutMs int64  `json:"effectiveTimeoutMs,omitempty"`
	OutputIncomplete   bool   `json:"outputIncomplete,omitempty"`
	Error              string `json:"error,omitempty"`
}

// RemoteAgentRequest —— 发起机委派一个 agent 任务给目标机某 agent（写类，过授权门）。
type RemoteAgentRequest struct {
	// The relay supplies key selection for DSH. The relay and daemon validate it at their boundaries.
	KeySource         AgentKeySource    `json:"keySource,omitempty"`
	KeyVersion        *AgentKeyVersion  `json:"keyVersion,omitempty"`
	SessionID         string            `json:"sessionId,omitempty"` // Initiating authenticated MCP session; omitted by legacy daemons.
	ReqID             string            `json:"reqId"`
	OriginMachineID   string            `json:"originMachineId,omitempty"` // daemon 自报，relay 不信
	TargetMachineID   string            `json:"targetMachineId"`
	OriginActor       string            `json:"originActor,omitempty"` // 不可信，仅审计留证
	Agent             string            `json:"agent,omitempty"`       // 指定 agent（如 claude/codex/opencode/kimi）；空 = 目标机默认
	Workdir           string            `json:"workdir,omitempty"`     // 可选：目标机侧工作目录（[F 批]，空=目标机默认工作区）
	Prompt            string            `json:"prompt"`                // **prompt 原文，不截断**
	WorkspacePolicy   *WorkspacePolicy  `json:"workspacePolicy,omitempty"`
	MaxRuntimeSeconds int64             `json:"maxRuntimeSeconds,omitempty"` // 0=daemon default; ordinary machines max 3600, containerMode max 7200
	EphemeralEnv      map[string]string `json:"ephemeralEnv,omitempty"`      // relay-authored per-process secret channel
	// OutputSchema 是约束最终响应的 JSON Schema 原文，空值表示不指定格式。
	//
	// 支持 schema 参数的 CLI（Claude Code、Codex、CodeBuddy 和 TRAE）可以把该约束交给 CLI。
	// 其余 CLI 仍可执行请求，由 relay 校验响应形状并按需重试。
	OutputSchema string `json:"outputSchema,omitempty"`
	// PermissionMode 是这次一次性调用的放行策略档。
	//
	// 🔴 每一家非交互跑起来都必须**显式**给放行策略，这不是某家的缺陷、是接入必配项：
	// 不给的后果各不相同（opencode 会自动拒绝所有权限请求，codex/trae 会停在审批上）。
	// 空 = 各家原生默认。
	PermissionMode PermissionMode `json:"permissionMode,omitempty"`
	// ContextPolicy=minimal：本次只做轻量分类，不加载用户级规则、skill、插件或项目 AGENTS/CLAUDE 指令。
	// 空值保留普通委派行为。daemon 对未知值 fail closed。
	ContextPolicy string  `json:"contextPolicy,omitempty"`
	MaxBudgetUSD  float64 `json:"maxBudgetUsd,omitempty"`
	// ToolProfile 选择本次调用要挂载的 Kite 工具。空值表示不挂载。
	//
	// 🔴 它存在的理由是**渐进式披露**：领队要知道的东西（机群里有哪些机器、那台机器是什么平台、
	// 某个目录在不在它上面、某个项目记在哪儿）都是**按需**才需要的事实。把它们预先摊进提示词，
	// 领队每拟一次计划都要为并不需要的信息付上下文，而真正要核实的那一台反而是过时快照。
	// 给它一套查询工具，它要用的时候问一句，答案还是最新的。
	//
	// 领队工具只允许查询，relay 负责派发会话和工单。
	// relay 以方法白名单限制调用权限。daemon 的工具清单仅控制展示入口。
	//
	// 没有已核实注入写法的一家：不挂，调用照常跑（headlessToolsSupported）。
	ToolProfile string `json:"toolProfile,omitempty"`
	// AppMCP 描述本次一次性调用可用的生态应用工具。空值表示不挂载。
	//
	// 只给**领队**：调研属于规划，领队读完把事实写进工单，执行体照着做就行。
	// 每个执行体各自再去读一遍，既多烧一次调用，也把 owner 的凭据面摊得更宽。
	//
	// token 不在这里——它走 AppEnv，桥自己按名从进程环境读取，不进 argv、不进配置文件。
	AppMCP *AppMCPAccess `json:"appMcp,omitempty"`
	// AppEnv 按环境变量名向 AppMCP 中获准的连接提供访问令牌。
	//
	// EphemeralEnv 单独承载文档应用的上下文令牌，
	// daemon 侧对它是**两个键的严格白名单**（DEERLIGHT_CONTEXT_TOKEN / DEERLIGHT_WRITE_TOKEN）。
	// 应用连接令牌应使用 AppEnv，避免被 EphemeralEnv 的白名单拒绝。
	AppEnv map[string]string `json:"appEnv,omitempty"`
	// Model 和 Effort 分别指定本次调用的模型与思考深度，均可省略。
	//
	// 取值是**目标 CLI 自己那套**——claude 收别名或全名（`opus` / `claude-fable-5`），
	// codebuddy 收它的白名单模型 ID（`glm-5.3` …），两者毫无交集。relay 与 wire 都不认识
	// 它们，只负责原样传递；翻成 argv 是 daemon 侧那张按家分派表的事
	// （`headlessModelArgs` / `headlessEffortArgs`）。
	//
	// 🔴 这一家没有已核实的写法时**不拒绝整次调用**，而是照常跑并把这一项写进
	// RemoteAgentResponse.UnappliedOptions——模型指定不了是一次降级，不该让一件本来能做完的
	// 活直接失败；但也绝不静默丢，那会让用户以为一直在按他的要求跑。
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Images 是本次调用附带的图像引用。
	//
	// 只带引用不带字节：一张截图动辄几 MB，内联进控制面帧会把 4 MB 的帧上限撑爆，
	// 而 daemon 本来就有一条按 per-machine token 鉴权的出站取图通道。
	//
	// 🔴 与 Model / Effort 同一条纪律：这一家没有已核实的读图写法时**不拒绝整次调用**，
	// 照常跑完并把这一项写进 UnappliedOptions——用户贴了图，我们做不到就说做不到，
	// 但不能因此让一件本来能做完的活直接失败。
	Images []RemoteAgentImage `json:"images,omitempty"`
}

// RemoteAgentImage 是一张要随本次调用下发的图。
type RemoteAgentImage struct {
	GetURL string `json:"getUrl,omitempty"` // OSS signed URL; relay blob references are retired.
	// Ref 是 relay 暂存里的引用，daemon 经出站 HTTPS 按 per-machine token 取回。
	Ref string `json:"ref"`
	// Name 只用于落盘时的文件名；空则由 daemon 兜一个。
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
}

// AppMCPHub 描述会话可用的 MCP 连接汇聚端点。
// 连接描述与访问令牌分开传输，令牌由 AppEnv 提供。
type AppMCPHub struct {
	ConnectionID string `json:"connectionId"`
	Endpoint     string `json:"endpoint"`
}

type AppMCPAccess struct {
	Hub     *AppMCPHub     `json:"hub,omitempty"`
	Preload []string       `json:"preload,omitempty"`
	Servers []AppMCPServer `json:"servers"`
}

type AppMCPServer struct {
	// ConnectionID 供 daemon 回报注入结果、供 relay 记「最近注入时间」；不含凭据。
	ConnectionID string `json:"connectionId"`
	// Name 是写进各家 agent 临时 MCP 配置的 server 名（^[a-z][a-z0-9_-]{1,31}$，不得为 kite）。
	Name string `json:"name"`
	// DisplayName 面向用户（会话内提示 / 云鸢设置页），不参与任何鉴权判断。
	DisplayName string `json:"displayName,omitempty"`
	// Endpoint 必须是 https 的 MCP JSON-RPC 端点；daemon 二次校验 host 命中可信后缀。
	Endpoint string `json:"endpoint"`
	// TokenEnv 指向 AppEnv 里的键名（^[A-Z][A-Z0-9_]{2,63}$，不得撞保留名）。
	TokenEnv string `json:"tokenEnv"`
	// Tools 是应用自报的工具清单，仅用于展示与用户知情，不作为放行依据。
	Tools []string `json:"tools,omitempty"`
}

// AppEnv 是 relay 权威填入的每进程凭据通道（与 EphemeralEnv 分开：那条是 relay 内部链路的
// 一次性密钥位，这条收连接自声明的 TokenEnv）。daemon 用完即从会话元数据清除，绝不落盘、不进 argv、不进归档。
type AppEnv = map[string]string

// RemoteAgentResponse —— 目标机 agent 任务最终结果 / relay 侧诚实错误，回投发起机。
type RemoteAgentResponse struct {
	CostUSD *float64 `json:"costUsd,omitempty"`
	// DSHStarted is only set for deepseek-harness. false with dsh_key_unavailable permits one automatic redispatch.
	DSHStarted      *bool  `json:"dshStarted,omitempty"`
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"`
	TargetMachineID string `json:"targetMachineId,omitempty"`
	Status          string `json:"status"`
	Result          string `json:"result,omitempty"` // 最终结果文本
	Error           string `json:"error,omitempty"`
	// ErrorCode 是 daemon 判定的稳定失败类别；Error 只供诊断，不参与 relay 状态机判断。
	ErrorCode string                   `json:"errorCode,omitempty"`
	Detail    *LaunchFlagRefusalDetail `json:"detail,omitempty"`
	// UnappliedOptions 列出请求中未能应用的可选项，例如 "model" 和 "effort"。
	//
	// 它不是错误：调用照常跑完了，只是这台机器上的这一家没有已核实的写法。界面据此如实告诉
	// 用户「这一步没能按你要的模型跑」，而不是让他以为一直生效着。
	UnappliedOptions []string          `json:"unappliedOptions,omitempty"`
	UnappliedDetails []UnappliedDetail `json:"unappliedDetails,omitempty"`
}

const (
	RemoteAgentErrorDSHKeyUnavailable = "dsh_key_unavailable"
	RemoteAgentErrorPromptTransport   = "prompt_transport_unsupported"
	RemoteAgentErrorPromptShortRead   = "prompt_stdin_short_read"
	RemoteAgentErrorStartFailed       = "agent_start_failed"
	RemoteAgentErrorTimeout           = "timeout"
	RemoteAgentErrorProcessFailed     = "process_failed"
	RemoteAgentErrorResultMissing     = "result_missing"
)

// RemoteAgentProgress 是一次性委派过程中的一条进度更新。
//
// 🔴 领队是一次请求-响应，最长跑三分钟；这三分钟里发起方手上只有「它还没回来」。
// 用户那边看到的就是一行不动的「正在安排」——行动发出去之后什么都没有，
// 连「它到底有没有在动」都判断不出来。这条帧把那段时间填上。
//
// 它**不是结果通道**：Note 是给人看的一句话，最终结果仍然只从 RemoteAgentResponse 出。
// 丢帧不影响正确性——进度少一行，不改变任何状态。
type RemoteAgentProgress struct {
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"`
	TargetMachineID string `json:"targetMachineId,omitempty"`
	// Code 是一个**语义码**（reading / searching / inspecting …），不是一句现成的话。
	// 它由控制台翻译成用户当前语言，认不出的码一律不显示（见 headlessProgressCode）。
	// 码是**阶段性**的：它回答「现在处于哪一档」，不回答「这一刻在做什么」。
	Code string `json:"code"`
	// Action 是这一刻正在执行的动作原文（命令行），Text 是 agent 自己产出的文本片段。
	//
	// Action 和 Text 保留智能体产生的内容，由客户端原样展示。
	// 长度限制见 progressActionMaxRunes 和 progressTextMaxRunes。
	Action string `json:"action,omitempty"`
	Text   string `json:"text,omitempty"`
	// At 是目标机上的发生时刻（Unix 秒）。用于丢弃乱序到达的旧进度。
	//
	// 🔴 它也是**活性**的唯一依据：同一个码持续很久时，界面要说得出「已持续 4 分钟」，
	// 而不是捧着一个越来越旧的死时间戳。因此相同内容也会按心跳重发一次（见 progressHeartbeat）。
	At int64 `json:"at,omitempty"`
}

// RemoteAgentCancel best-effort cancels an in-flight one-shot delegated agent by its request id.
type RemoteAgentCancel struct {
	ReqID string `json:"reqId"`
}

// RemoteListRequest —— 发起机请求列出自有机群（只读，免授权门）。relay 直接据 registry + owner 应答。
type RemoteListRequest struct {
	ReqID           string `json:"reqId"`
	OriginMachineID string `json:"originMachineId,omitempty"` // daemon 自报，relay 不信
	OriginActor     string `json:"originActor,omitempty"`     // 不可信，仅审计留证
}

// RemoteMachinePurpose 是机群列表里一条电脑用途（daemon MCP 的机器清单据此写「用途=…」）。
type RemoteMachinePurpose struct {
	Name       string `json:"name"`
	NoDispatch bool   `json:"noDispatch,omitempty"`
}

// RemoteMachineInfo —— 自有机群里的一台机器（供发起方 agent 发现可委派目标）。
type RemoteMachineInfo struct {
	CustomAgentsRev *int64               `json:"customAgentsRev,omitempty"`
	AgentDetails    []AgentInfo          `json:"agentDetails,omitempty"`
	FileDescriptors *FileDescriptorUsage `json:"fileDescriptors,omitempty"`
	MachineID       string               `json:"machineId"`
	Hostname        string               `json:"hostname,omitempty"`
	DisplayName     string               `json:"displayName,omitempty"` // 用户设置的机器别名，供 daemon 将 @别名解析为 machineId。
	// Purposes 是用户给这台电脑标的用途（可多个）；Dispatchable 是此刻能不能派活（任一用途打开了「不派活」即否）。
	// 旧 relay 不下发（空）；旧 daemon 忽略这两项。
	Purposes     []RemoteMachinePurpose `json:"purposes,omitempty"`
	Dispatchable *bool                  `json:"dispatchable,omitempty"`
	Online       bool                   `json:"online"`
	Agents       []string               `json:"agents,omitempty"` // 可见 agent 名（本机已装 ∩ scope）
	// 待更新的机器报告目标版本及仍在等待结束的会话数。
	// UpgradeWaitingKnown=true 才表示 UpgradeWaitingSessions 是这台电脑自己报的清单长度（0 = 确实没有事项拦着）；
	// 缺省 / false = 这台电脑还没报（旧版本或刚接入），个数是「不知道」，读的一方不得把缺省的 0 当成 0 个。
	UpgradePendingTarget   string `json:"upgradePendingTarget,omitempty"`
	UpgradeWaitingSessions int    `json:"upgradeWaitingSessions,omitempty"`
	UpgradeWaitingKnown    bool   `json:"upgradeWaitingKnown,omitempty"`
}

// RemoteListResponse —— relay 回发起机的自有机群列表。
type RemoteListResponse struct {
	ReqID    string              `json:"reqId"`
	Machines []RemoteMachineInfo `json:"machines,omitempty"`
	Error    string              `json:"error,omitempty"`
}

// ============================ 下行命令 ============================

// AttachmentType 目前仅图片。
type AttachmentType string

const (
	AttachImage AttachmentType = "image"
)

// Attachment —— composer 截图 / 拖入的附件。大图走引用（DataRef，relay 暂存），避免 WS 帧过大。
type Attachment struct {
	GetURL  string         `json:"getUrl,omitempty"`
	Digest  string         `json:"digest,omitempty"`
	Type    AttachmentType `json:"type"`
	Mime    string         `json:"mime"`
	DataRef string         `json:"dataRef,omitempty"` // relay 暂存的引用 ID
	Name    string         `json:"name,omitempty"`
	// Inline 仅小图内联（base64，不含 data: 前缀）；大图置空、用 DataRef。
	Inline string `json:"inline,omitempty"`
}

// SessionStart —— 在某机起一个新会话。会话尚未诞生，故按 MachineID 路由；
// 会话登记延后到 daemon 起好进程后回 session.started（relay 侧 SessionStore.Start）。
type SessionStart struct {
	// NativeTimers=off：关掉 Claude 自带的定时工具（ScheduleWakeup、CronCreate）。缺省表示不动。
	NativeTimers string `json:"nativeTimers,omitempty"`
	ContainerID  string `json:"containerId,omitempty"`
	ServerID     string `json:"serverId,omitempty"`
	RunID        string `json:"runId,omitempty"` // Relay-generated lifecycle identity, renewed on explicit resume.

	Attachments []string `json:"attachments,omitempty"` // Account-owned staged IDs; relay resolves before the first input.
	// The relay supplies key selection for DSH. The relay and daemon validate it at their boundaries.
	KeySource  AgentKeySource   `json:"keySource,omitempty"`
	KeyVersion *AgentKeyVersion `json:"keyVersion,omitempty"`
	// RequestID correlates this attempt with its started/error response. It is independent from the
	// eventual session id so retries after an operation-password challenge keep the same identity.
	RequestID string `json:"requestId,omitempty"`
	// RequestedSessionID lets an authorized relay pre-allocate a session id for immediate deep links.
	// Daemon accepts only the canonical s_<uuid> form and still owns the durable started barrier.
	RequestedSessionID string `json:"requestedSessionId,omitempty"`
	MachineID          string `json:"machineId"`
	Agent              string `json:"agent"`           // 要起的 agent（如 claude / codex / opencode / kimi）
	Workspace          string `json:"workspace"`       // 工作区路径（参数化，不写死 daemon 默认）
	Model              string `json:"model,omitempty"` // 可选：指定模型
	// Kind 选择会话类型。SessionKindShell 启动远端登录 shell，此时忽略 Agent、Model 和 Effort；
	// 空/SessionKindAgent=agent 会话。Relay 检查机主、操作密码和工作目录并审计；daemon 检查
	// 本机 AllowShell 后在 PTY 内启动登录 shell。omitempty 向后兼容。
	Kind string `json:"kind,omitempty"`
	// ShellProfile 只在 Kind=shell 时生效。空=平台既有默认；Windows 支持 cmd / powershell。
	// Relay 与 daemon 都按 ShellProfile.Valid 白名单校验，绝不接受任意 bin/path。
	ShellProfile ShellProfile `json:"shellProfile,omitempty"`
	// Effort 是 CLI 的思考深度档位，例如 low、medium、high、xhigh 或 max。
	// Claude Code 通过 --effort <level> 接收该值。
	// 空值时不传参数，使用 cfg.Effort。
	Effort string `json:"effort,omitempty"`
	// PermissionMode —— 机器级「各 agent 默认权限档」的档位串（vendor 专属，如 kimi 的 yolo /
	// claude 的 acceptEdits / codex 的 auto）：web 从该机 scope.agentPermissions 取选中 agent 的档下发，
	// daemon 按 vendor 档位表（ttySpec.permissionModes，唯一权威）翻成该 vendor 的启动参数 / 注入环境。
	// 未知档或目标 CLI 版本不接受映射时 daemon 明确拒绝；attended 委派会话
	// 不继承用户默认档（保持原生默认）；headless 远程委派绝不带绕过 flag（TUI 主路才消费本字段）。
	// 空 = 原生默认（无配置）。
	PermissionMode PermissionMode `json:"permissionMode,omitempty"`
	// StartedBy 是会话发起账号。relay 根据已认证的发起身份设置该字段，
	// daemon 不解读、仅原样回流到 SessionStarted.StartedBy，使 relay 落 Session.StartedBy 贯穿创建→归档。
	// 空（旧 relay / dev）→ relay 回落 OwnerOf。
	StartedBy string `json:"startedBy,omitempty"`
	// Cols/Rows —— web 起会话时的终端真实列/行（[残影修·出生即对宽度]）。daemon 据此让 PTY **出生即** web
	// 真实尺寸，消除「80×24 兜底 → 挂载后 term.resize 校正真实宽度」这一必然发生的初始宽度跳变——正是它在输入行
	// 有长文本时触发 claude readline 重排残影、经快照累积（真机「输入栏标题重复累计」根因）。
	// 空/0（旧 web / 首个会话尚无缓存尺寸）→ daemon 回落 80×24（与旧行为一致，向后兼容），随后 term.resize 仍会校正。
	Cols int `json:"cols,omitempty"`
	Rows int `json:"rows,omitempty"`
	// InitialPrompt 是 attended 委派的首条输入，由 daemon 在启动终端后代为提交。
	// 空值表示不预填输入。
	InitialPrompt      string              `json:"initialPrompt,omitempty"`
	InitialAttachments []DeliverAttachment `json:"initialAttachments,omitempty"`
	InitialDeliveryID  string              `json:"initialDeliveryId,omitempty"`
	// InitialPromptClass —— 首条 prompt 是云鸢替用户送入的话时它属于哪一类（wire.ConvClass*：行动续接 / 分路开工 / 任务交接）。
	// daemon 据此在对话页把那条输入配成「云鸢送的话」并落配对账本；空 = 用户自己写的（不标记）。
	InitialPromptClass string `json:"initialPromptClass,omitempty"`
	// Transport 选择会话承载；空/pty 为原生交互终端，acp 当前只支持 Kimi。
	Transport SessionTransport `json:"transport,omitempty"`
	// EphemeralEnv is a relay-authored, per-process secret channel. Daemon accepts a tiny key allowlist,
	// never persists it, and clears the map before retaining session metadata.
	EphemeralEnv map[string]string `json:"ephemeralEnv,omitempty"`
	// AppMCP 是本 owner 已「连接云鸢」的生态应用工具面（见 AppMCPAccess）。relay 每次起会话现查现填，
	// 断开连接后新会话即不再带；凭据走 AppEnv，不在此结构里。agent 会话装工具+环境，shell 会话只装环境。
	AppMCP *AppMCPAccess `json:"appMcp,omitempty"`
	// AppEnv 承载 AppMCP 各 server 的 token 本体（键名 = 对应 TokenEnv）。daemon 只放行 AppMCP 声明过的键。
	AppEnv            AppEnv `json:"appEnv,omitempty"`
	AppMCPUnavailable bool   `json:"appMcpUnavailable,omitempty"`
	// relay 从本次 actor 的 effective scope 权威覆写；新 daemon 仅在 workspace-jail.v1
	// 双向协商且字段存在时接受远端 start。AllowedRoots=nil 才表示真实不限。
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
	// Action* fields are relay-authored. Normal web clients are stripped before routing; only the
	// action coordinator may bind a project role and attempt to a new session.
	ActionProjectID   string     `json:"actionProjectId,omitempty"`
	ActionWorkOrderID string     `json:"actionWorkOrderId,omitempty"`
	ActionRole        ActionRole `json:"actionRole,omitempty"`
	ActionAttempt     uint32     `json:"actionAttempt,omitempty"`
	// Purpose 由 relay 写入并关联相应任务。daemon 只对 automation 切换代答与工具身份，
	// 并在 SessionStarted.Purpose 原样回传。
	Purpose string `json:"purpose,omitempty"`
	// ToolProfile 由 relay 写入，只在 Purpose 为 automation 时生效。
	ToolProfile string `json:"toolProfile,omitempty"`
	// AgentLocale 是发起账号此刻的智能体语言，relay 起会话时填。daemon 据此回答 MCP 握手，
	// 不必在握手时再问 relay。空 = 旧 relay，按 daemon 的缺省语言。
	AgentLocale string `json:"agentLocale,omitempty"`
}

// SessionPurposeMemoryGovern —— 这个会话是一次「记忆治理」（用户在场、PTY）。
//
// 它与 headless 的那轮**提炼**不是一回事：提炼是 relay 自己跑的一次性调用，
// 治理是用户自己跟智能体聊。界面上「上次整理」那一行要分得出是哪一件
// （见 relay 侧 MemorySettings.LastRunTrigger 的 govern 档）。
const SessionPurposeMemoryGovern = "memory-govern"
const SessionPurposeAutomation = "automation"

// UnattendedExecPrefix 是无人值守执行标识的前缀（工单 SessionID 位上那种 `ux_…`）。
//
// 🔴 它**不是一个会话**：没有 PTY、没有可镜像的字节、结束后也没有可回放的录像。
// 它落在 SessionID 那个字段上只是为了把工作报告绑回这一次执行。
//
// 客户端据此前缀隐藏终端和回放入口。
// 前缀须与 web/src/wire/events.ts 同步。
const UnattendedExecPrefix = "ux_"

// UnattendedExecID 报告这个标识是不是一次无人值守执行（而不是一个真会话）。
func UnattendedExecID(id string) bool {
	return strings.HasPrefix(id, UnattendedExecPrefix)
}

// ValidSessionPurpose 报告这是不是一个认得出的会话用途。空 = 普通会话（既有主路）。
func ValidSessionPurpose(purpose string) bool {
	return purpose == "" || purpose == SessionPurposeMemoryGovern || purpose == SessionPurposeAutomation
}

type ActionRole string

const (
	ActionRoleOrchestrator ActionRole = "orchestrator"
	ActionRoleWorker       ActionRole = "worker"
)

// SessionTransport 是会话承载的稳定 wire 词表。
type SessionTransport string

const (
	SessionTransportPTY SessionTransport = "pty"
	SessionTransportACP SessionTransport = "acp"
)

func (t SessionTransport) Valid() bool {
	return t == "" || t == SessionTransportPTY || t == SessionTransportACP
}

// SessionPrompt —— 向某会话发一句 prompt（可带截图附件）。Generation 与 prompt 同帧提交，避免
// 独立 turn.started 与 prompt 在有界队列处发生半提交；空值保持旧协议兼容。
type SessionPrompt struct {
	SessionID   string       `json:"sessionId"`
	Text        string       `json:"text"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Generation  string       `json:"generation,omitempty"`
}

// SessionStop —— 中断一个运行中会话的当前 turn（会话存活、可接下一句 prompt）。
type SessionStop struct {
	SessionID string `json:"sessionId"`
}

// SessionKill —— 终结一个会话进程（interrupt + 杀子进程；不可续）。
type SessionKill struct {
	RunID         string         `json:"runId,omitempty"`
	RequestID     string         `json:"requestId,omitempty"`
	SessionID     string         `json:"sessionId"`
	Reason        string         `json:"reason,omitempty"`
	PreflightMode PermissionMode `json:"preflightMode,omitempty"`
	// PermissionResolve：停之前按新建对话的规则预检 PreflightMode 与 FallbackMode 两档（空 = 默认）。
	// 只发给声明了 CapSessionResumeModeV2 的电脑端。
	PermissionResolve bool `json:"permissionResolve,omitempty"`
	// FallbackMode 是新档起不来时回到的档（批准过的档），只在 PermissionResolve 时读。
	FallbackMode PermissionMode `json:"fallbackMode,omitempty"`
}

const (
	SessionKillAccepted = "accepted"
	SessionKillFailed   = "failed"
	// SessionKillCodeNotFound：daemon 的会话登记表里没有这个会话（还没起来 / 已经结束并移除）。
	// 与普通的 kill_failed（有这个会话、关闭失败，进程可能还在）可区分；旧 daemon 一律回 kill_failed。
	SessionKillCodeNotFound = "session_not_found"
	// SessionKillCodeAlreadyEnded —— 会话早已结束，这次结束请求当作已受理（幂等）。
	SessionKillCodeAlreadyEnded = "session_already_ended"
)

// SessionEndCloseForced：关闭请求发出后 daemon 没在时限内确认结束（或登记表里已经没有它），
// relay 自己把对话记成结束时用的结束码。记录照常保留。
const SessionEndCloseForced = "close_forced"

// SessionKillResult only acknowledges command acceptance. Clients must wait for session.done or
// an authoritative fleet snapshot before presenting the session as closed.
type SessionKillResult struct {
	RequestID string `json:"requestId,omitempty"`
	SessionID string `json:"sessionId"`
	Status    string `json:"status"` // accepted / failed
	Code      string `json:"code,omitempty"`
	Message   string `json:"message,omitempty"`
}

// TypeSessionPermissionSwitch —— 换模式的进度与结论（relay→对话主人的网页，不进对话历史）。
const TypeSessionPermissionSwitch Type = "session.permission_switch"

// SessionPermissionSwitch 是一次换模式的进度或结论。SwitchID 即这次切换的停止请求编号；
// 每次受理的切换先有一帧 switching，再有且只有一帧 switched 或 failed（failed 时 Code 必填）。
type SessionPermissionSwitch struct {
	SessionID string         `json:"sessionId"`
	SwitchID  string         `json:"switchId"`
	Mode      PermissionMode `json:"mode"`
	From      PermissionMode `json:"from"`
	State     string         `json:"state"`
	Code      string         `json:"code,omitempty"`
	At        int64          `json:"at"`
}

const (
	PermissionSwitchSwitching = "switching"
	PermissionSwitchSwitched  = "switched"
	PermissionSwitchFailed    = "failed"
)

// SessionPermissionControl 是会话视图里的 permissionControl：对话中换权限的现状。
type SessionPermissionControl struct {
	// Approved 是批准过的档；"default" = 默认。
	Approved string `json:"approved"`
	// Available：这个对话能不能换权限。
	Available bool `json:"available"`
	// Blocked：Available 但此刻换不了的原因码。
	Blocked string `json:"blocked,omitempty"`
	// OwnTimers：智能体自己设的定时换档后可能不再触发。
	OwnTimers bool                      `json:"ownTimers,omitempty"`
	Pending   *SessionPermissionRequest `json:"pending,omitempty"`
	Last      *SessionPermissionRequest `json:"last,omitempty"`
}

// SessionPermissionRequest 是一次换权限请求（pending 或最近一次结束的 last）。
type SessionPermissionRequest struct {
	RequestID string         `json:"requestId"`
	Mode      PermissionMode `json:"mode"`
	From      PermissionMode `json:"from"`
	When      string         `json:"when"`
	State     string         `json:"state"`
	Reason    string         `json:"reason,omitempty"`
	At        time.Time      `json:"at"`
}

const (
	PermissionWhenAfterTurn = "after_turn"
	PermissionWhenNow       = "now"

	PermissionRequestQueued      = "queued"
	PermissionRequestApplying    = "applying"
	PermissionRequestApplied     = "applied"
	PermissionRequestFailed      = "failed"
	PermissionRequestCancelled   = "cancelled"
	PermissionRequestUnconfirmed = "unconfirmed"
)

// SessionHistoryRequest 请求一页会话历史。
// SinceSeq=0 取最早一段；relay 从持久层 LoadEvents(sessionId, sinceSeq, limit) 回灌。
// Limit<=0 时 relay 用内置默认上限。
type SessionHistoryRequest struct {
	SessionID string `json:"sessionId"`
	SinceSeq  int64  `json:"sinceSeq,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// SessionHistoryPage 是 relay 向 web 返回的一页会话历史。
// Frames 是本页历史帧（按 seq 升序），NextSeq 是本页末事件的 seq（续拉游标），
// HasMore 为真表示后面还有（web 以 sinceSeq=NextSeq 续拉下一页，取尽即停）。
// 空页（无更多历史）时 Frames 为空、HasMore 为 false、NextSeq 沿用请求的 sinceSeq。
type SessionHistoryPage struct {
	SessionID string  `json:"sessionId"`
	Frames    []Frame `json:"frames"`
	NextSeq   int64   `json:"nextSeq"`
	HasMore   bool    `json:"hasMore"`
}

// SessionHistoryWindowRequest 请求一页反向历史窗口。
// BeforeSeq=0 取最新页；非 0 只取 seq < BeforeSeq。MaxFrames/MaxBytes 都是上限，
// relay 还会再施加自身硬上限，不信任客户端报值。
type SessionHistoryWindowRequest struct {
	RequestID string `json:"requestId,omitempty"`
	SessionID string `json:"sessionId"`
	BeforeSeq int64  `json:"beforeSeq,omitempty"`
	MaxFrames int    `json:"maxFrames,omitempty"`
	MaxBytes  int    `json:"maxBytes,omitempty"`
}

// SessionHistoryWindowFrame 为历史内帧补上持久化 seq。原 Frame 不携 seq，若只回
// []Frame，浏览器在反向分页 / 重连 / 页面重叠时无法可靠去重。
type SessionHistoryWindowFrame struct {
	Seq   int64 `json:"seq"`
	Frame Frame `json:"frame"`
}

// SessionHistory*State 是不依赖“恰好落在最近两页”的最新状态投影。各分量带
// 自身源事件 seq；todo 是全量替换，files 是按 direction+name 折叠后的
// 当前集合，usage 是所有 turn.done 的精确累计而非“最新一轮冒充累计”。
type SessionHistoryTodoState struct {
	Seq   int64      `json:"seq"`
	Value TodoUpdate `json:"value"`
}

type SessionHistoryFilesState struct {
	Seq   int64              `json:"seq"`
	Files []SessionFileEvent `json:"files"`
}

type SessionUsageSnapshot struct {
	Seq                    int64   `json:"seq"`
	Reported               bool    `json:"reported"`
	InputTokens            int64   `json:"inputTokens"`
	OutputTokens           int64   `json:"outputTokens"`
	CacheReadTokens        int64   `json:"cacheReadTokens"`
	CacheCreationTokens    int64   `json:"cacheCreationTokens"`
	TotalCostUsd           float64 `json:"totalCostUsd"`
	ContextWindow          int64   `json:"contextWindow"`
	ContextUsed            int64   `json:"contextUsed"`
	CumulativeInputTokens  int64   `json:"cumulativeInputTokens"`
	CumulativeOutputTokens int64   `json:"cumulativeOutputTokens"`
	Turns                  int     `json:"turns"`
}

type SessionHistoryState struct {
	Todo  *SessionHistoryTodoState  `json:"todo,omitempty"`
	Files *SessionHistoryFilesState `json:"files,omitempty"`
	Usage *SessionUsageSnapshot     `json:"usage,omitempty"`
}

// SessionHistoryWindow 是一个有界批量信封。Frames 按 seq 升序，便于 web 直接回放；
// OldestSeq/NewestSeq 表示本次已消费的 seq 边界（含因单帧超限而跳过的帧）。
// OmittedOversize>0 是诚实降级信号：这些单帧无法在请求的字节顶内装入，但游标
// 仍前进，不会对同一巨帧死循环。
type SessionHistoryWindow struct {
	RequestID       string                      `json:"requestId,omitempty"`
	SessionID       string                      `json:"sessionId"`
	Frames          []SessionHistoryWindowFrame `json:"frames"`
	OldestSeq       int64                       `json:"oldestSeq"`
	NewestSeq       int64                       `json:"newestSeq"`
	HasOlder        bool                        `json:"hasOlder"`
	OmittedOversize int                         `json:"omittedOversize,omitempty"`
	State           *SessionHistoryState        `json:"state,omitempty"`
	// StateOmitted 列出因完整信封字节顶、状态投影资源顶或持久层失败而
	// 无法证明的分量。客户端必须撤掉陈旧显示或明示未知，不能把旧值继续冒充当前真值。
	StateOmitted []string `json:"stateOmitted,omitempty"`
	// SnapshotOmittedOversize 只可能出现于 ended TUI 的最新窗口：持久化最终屏
	// 单帧超过控制面安全字节顶，relay 没有冒险塞进写泵。
	SnapshotOmittedOversize bool `json:"snapshotOmittedOversize,omitempty"`
}

// Decision 是审批决定，包含放行或拒绝、仅本次或记住两组取值。
type Decision string

const (
	DecisionAllowOnce   Decision = "allow-once"
	DecisionAllowAlways Decision = "allow-always"
	DecisionDenyOnce    Decision = "deny-once"
	DecisionDenyAlways  Decision = "deny-always"
)

// Allowed 报告该决定是否放行。
func (d Decision) Allowed() bool {
	return d == DecisionAllowOnce || d == DecisionAllowAlways
}

// Remember 报告该决定是否「同类不再问」。
func (d Decision) Remember() bool {
	return d == DecisionAllowAlways || d == DecisionDenyAlways
}

// Valid 校验决定取值是否合法。
func (d Decision) Valid() bool {
	switch d {
	case DecisionAllowOnce, DecisionAllowAlways, DecisionDenyOnce, DecisionDenyAlways:
		return true
	}
	return false
}

// PermissionResponse —— 审批决定，沿管子回到对应 daemon → adapter → agent。
type PermissionResponse struct {
	ReqID    string   `json:"reqId"`
	Decision Decision `json:"decision"`
}

// QuestionAnswer 把网页对 AskUserQuestion 的回答送回智能体。
// Answers 以 QuestionRequest.Questions 中的原始问题文本为键，
// value = 该题选中的 option.label 列表（单选 1 个、多选多个）。daemon 据此拼 control_response 的
// updatedInput.answers（单选题取首个 label 作标量，多选题给数组）喂回 claude，agent 续跑。
//
// Claude Code 使用此格式处理 control_response：
// behavior=allow + updatedInput{questions:<原始>, answers:{<text>:<label|labels>}}，
// 缺 answers 时 claude 合成 tool_result "The user did not answer the questions." 不前进。
type QuestionAnswer struct {
	ReqID     string              `json:"reqId"`
	SessionID string              `json:"sessionId,omitempty"`
	Answers   map[string][]string `json:"answers"`
}

// ── 远程文件中转 ──
//
// 寻址不变量：所有帧以 Root（workspace 绝对路径，relay 据此做 scope.AllowsWorkspace 校验）+ RelPath
// （Root 内相对路径，daemon 侧 filepath.Join+Clean+EvalSymlinks 解析并校验仍在 Root 下）寻址。
// daemon 一律不信任 RelPath、不接受绝对路径 / .. 穿越 / symlink 逃逸（沙箱 S1）。

// FileMode 是文件字节中转模式：presigned=走 OSS 预签名直连（省 relay 带宽）；relay=回退现有 blob 内存中转。
const (
	FileModePresigned = "presigned"
	FileModeRelay     = "relay"
)

// FileXferStatus 是文件操作结果状态。
const (
	FileStatusOK     = "ok"
	FileStatusExists = "exists" // 上传目标已存在且未 overwrite
	FileStatusError  = "error"
)

// FileEntry 是文件树一项（扩展 DirEntry：带 size/mtime，且文件也列）。
type FileEntry struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix 秒
	IsDir bool   `json:"isDir"`
}

// FileTreeRequest —— 列 Root/RelPath 下的目录与文件。web→relay→daemon。
type FileTreeRequest struct {
	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Root            string           `json:"root"`
	RelPath         string           `json:"relPath,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// FileTreeResponse —— daemon 回的目录树。daemon→relay→web。
type FileTreeResponse struct {
	ReqID     string      `json:"reqId"`
	MachineID string      `json:"machineId,omitempty"`
	Root      string      `json:"root"`
	RelPath   string      `json:"relPath"`
	Entries   []FileEntry `json:"entries"`
	Error     string      `json:"error,omitempty"`
	ErrorCode string      `json:"errorCode,omitempty"`
}

// FilePutInit —— 上传申请：web 报目标路径与大小，向 relay 要预签名 PUT。web→relay（不下行 daemon）。
type FilePutInit struct {
	// CacheTagging is the web uploader's explicit support for signed x-oss-tagging headers.
	// Missing/false keeps old tabs on ordinary signatures with durable cleanup.
	CacheTagging        bool   `json:"cacheTagging,omitempty"`
	AttachmentSessionID string `json:"attachmentSessionId,omitempty"`
	ReqID               string `json:"reqId"`
	MachineID           string `json:"machineId"`
	Root                string `json:"root"`
	RelPath             string `json:"relPath"` // 目标相对路径（含文件名）
	Name                string `json:"name"`
	Size                int64  `json:"size"`
	// Digest 是 web 在上传前计算的 SHA-256 十六进制摘要，daemon 校验失败时拒绝写入。
	// 空 = 旧 web / 降级 → daemon 跳过校验（向后兼容，非「校验通过」）。
	Digest string `json:"digest,omitempty"`
}

// FilePutInitResponse —— relay 回的预签名信息。relay→web。
type FilePutInitResponse struct {
	ReqID  string `json:"reqId"`
	Mode   string `json:"mode"`             // FileModePresigned | FileModeRelay
	Ref    string `json:"ref"`              // presigned: 暂存 nonce；relay: 空（web 传 blob 后用 dataRef 作 commit.ref）
	PutURL string `json:"putUrl,omitempty"` // presigned PUT URL（OSS）
	Error  string `json:"error,omitempty"`
}

// FilePutCommit —— 字节已到 OSS/relay，通知落盘。web→relay→daemon。
// relay 在路由前据 Mode+Ref 为 daemon 铸预签名 GET（GetURL）一并下发。
type FilePutCommit struct {
	AttachmentSessionID string `json:"attachmentSessionId,omitempty"`
	ContentB64          string `json:"contentB64,omitempty"`
	ReqID               string `json:"reqId"`
	MachineID           string `json:"machineId"`
	Root                string `json:"root"`
	RelPath             string `json:"relPath"`
	Name                string `json:"name"`
	Mode                string `json:"mode"` // presigned | relay
	Ref                 string `json:"ref"`  // presigned: nonce；relay: blob dataRef
	Overwrite           bool   `json:"overwrite,omitempty"`
	GetURL              string `json:"getUrl,omitempty"` // relay→daemon 补全：预签名 GET（presigned 模式）
	// Digest 是 FilePutInit 传入的 SHA-256 十六进制摘要，daemon 下载后校验，
	// 不符拒落盘。空 = 旧 web → daemon 跳过（向后兼容）。
	Digest          string           `json:"digest,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// FilePutResult —— 落盘结果。daemon→relay→web。
type FilePutResult struct {
	ReqID     string `json:"reqId"`
	MachineID string `json:"machineId,omitempty"`
	Status    string `json:"status"` // ok | exists | error
	RelPath   string `json:"relPath"`
	Error     string `json:"error,omitempty"`
}

// FileGetRequest —— 下载请求。web→relay→daemon。
// relay 路由前为 daemon 铸预签名 PUT（PutURL）+ 暂存 Ref（presigned 模式）一并下发。
type FileGetRequest struct {
	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Root            string           `json:"root"`
	RelPath         string           `json:"relPath"`
	Mode            string           `json:"mode,omitempty"`   // relay→daemon 补全
	Ref             string           `json:"ref,omitempty"`    // presigned: nonce
	PutURL          string           `json:"putUrl,omitempty"` // presigned PUT（daemon 上传到 OSS）
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
	// CacheScope and TTL are relay-authored. Empty scope preserves old-relay behavior.
	CacheScope      string `json:"cacheScope,omitempty"`
	CacheTTLSeconds int    `json:"cacheTTLSeconds,omitempty"`
	ForceUpload     bool   `json:"forceUpload,omitempty"`
}

// FileGetResponse —— 下载就绪。daemon→relay→web；relay 据 daemon 上报为 web 铸预签名 GET（GetURL）。
type FileGetResponse struct {
	ReqID     string `json:"reqId"`
	MachineID string `json:"machineId,omitempty"`
	Status    string `json:"status"` // ok | error
	Name      string `json:"name,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Mode      string `json:"mode,omitempty"`   // daemon→relay 回显
	Ref       string `json:"ref,omitempty"`    // presigned: nonce；relay: blob dataRef
	GetURL    string `json:"getUrl,omitempty"` // relay→web: 预签名 GET（presigned 模式）
	// Digest 是 daemon 计算的 SHA-256 十六进制摘要，供 web 校验下载内容。旧 daemon 可省略。
	Digest      string `json:"digest,omitempty"`
	Error       string `json:"error,omitempty"`
	CacheHit    bool   `json:"cacheHit,omitempty"`
	RetryUpload bool   `json:"retryUpload,omitempty"`
}

// FileOpRequest —— 整理操作（mkdir/delete/rename/move）。web→relay→daemon。
type FileOpRequest struct {
	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Root            string           `json:"root"`
	Op              string           `json:"op"`                 // mkdir | delete | rename | move
	RelPath         string           `json:"relPath"`            // 目标（mkdir/delete）或源（rename/move）
	DestPath        string           `json:"destPath,omitempty"` // rename/move 的目标相对路径
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// FileOpResult —— 整理结果。daemon→relay→web。
type FileOpResult struct {
	ReqID     string `json:"reqId"`
	MachineID string `json:"machineId,omitempty"`
	Op        string `json:"op"`
	Status    string `json:"status"` // ok | error
	Error     string `json:"error,omitempty"`
}

// maxFileReadBytes 内联文本读写上限（1MB）：预览/编辑用，超此走 file.get 下载（OSS 旁路）。
// 定在 wire 层供 daemon 读写两端、relay 写校验共用同一阈值。
const MaxFileReadBytes = 1 << 20

// FileReadRequest 请求读取工作区内的文件供预览，由 web 经 relay 发往 daemon。
//
// relay 可在 Mode、Ref 和 PutURL 中提供一次性对象存储上传地址。
// daemon 根据文件大小和 MIME 类型决定是否使用。字段缺省时经 relay 中转。
//
// PutContentType 是预签名请求的 Content-Type。daemon 须原样发送该值，否则上传会返回 HTTP 403。
// 媒体文件使用按后缀确定的 MIME 类型，见 media_preview.go。其余类型和缺省值使用 application/octet-stream。
type FileReadRequest struct {
	// SessionID opts into exact, locally recorded conversation images; relay authorizes the conversation.
	SessionID       string           `json:"sessionId,omitempty"`
	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Root            string           `json:"root"`
	RelPath         string           `json:"relPath"`
	Mode            string           `json:"mode,omitempty"`
	Ref             string           `json:"ref,omitempty"`
	PutURL          string           `json:"putUrl,omitempty"`
	PutContentType  string           `json:"putContentType,omitempty"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
	// CacheScope / CacheTTLSeconds 由 relay 签发（网页带来的一律丢弃），与 FileGetRequest 同义：daemon 在这个
	// 时限内复用同一范围、同内容、同对象头的旁路对象，不再整份重传。空 = 旧 relay，不复用。
	// ForceUpload 由网页在对象过期被 relay 拒收后重试时带上，跳过复用。
	CacheScope      string `json:"cacheScope,omitempty"`
	CacheTTLSeconds int    `json:"cacheTTLSeconds,omitempty"`
	ForceUpload     bool   `json:"forceUpload,omitempty"`
	// MaxBytes lowers the normal type limit; zero keeps that limit. Oversize files are never uploaded.
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// OfficeKinds opts into docx/xlsx/pptx; absent keeps the legacy binary response.
	OfficeKinds bool `json:"officeKinds,omitempty"`
	// Extract stages Office text on the machine instead of the original bytes.
	Extract bool `json:"extract,omitempty"`
}

// FilePreviewKind 标识富预览类型。空值表示按文本、代码或二进制路径处理。
//
// 视频和音频使用对象存储的预签名地址直接播放，支持浏览器按范围请求。
// 判定表与 MIME 见 media_preview.go；旁路是它们的唯一路径，不走内联 base64。
const (
	FilePreviewKindImage = "image"
	FilePreviewKindPDF   = "pdf"
	FilePreviewKindHTML  = "html"
	FilePreviewKindVideo = "video"
	FilePreviewKindAudio = "audio"
	FilePreviewKindDocx  = "docx"
	FilePreviewKindXlsx  = "xlsx"
	FilePreviewKindPptx  = "pptx"
)

const (
	FileReadErrorNotFound           = "file_not_found"
	FileReadErrorFailed             = "file_read_failed"
	FileReadErrorMachineUnavailable = "machine_unavailable"
)

// FileReadResponse —— daemon 回的文件内容。daemon→relay→web。
//
// ContentB64 是文件原始字节的 base64（避免非 UTF-8 / 含转义字符在 JSON 里被破坏），用于文本 / 富预览小文件
// （≤MaxFileReadBytes）内联。Lang 是按后缀猜的高亮语言（web hljs 用，仅非富预览文本）。Binary=true 表示
// 检测到二进制内容（非富预览类型）、daemon 拒读（web 提示不可预览，红线 G1）。
//
// Kind 和 MimeType 帮助 web 选择渲染方式。超过 MaxFileReadBytes 的富预览
// 走旁路——Mode/Ref/GetURL 非空（镜像 FileGetResponse），web 凭 GetURL/Ref 直取字节，不占 JSON 帧。
//
// 媒体（video/audio）**恒走旁路**，不论大小：网页要的是可拖进度条的边下边播，那需要一个浏览器能自己发
// Range 请求的地址，而不是一坨内联 base64。所以这类响应的 ContentB64 恒空、GetURL 才是正主。
type FileReadResponse struct {
	Extracted     bool   `json:"extracted,omitempty"`
	TextSize      int64  `json:"textSize,omitempty"`
	TextTruncated bool   `json:"textTruncated,omitempty"`
	ReqID         string `json:"reqId"`
	MachineID     string `json:"machineId,omitempty"`
	Status        string `json:"status"` // ok | error
	Name          string `json:"name,omitempty"`
	Size          int64  `json:"size,omitempty"`
	Lang          string `json:"lang,omitempty"`
	ContentB64    string `json:"contentB64,omitempty"`
	Binary        bool   `json:"binary,omitempty"`   // 检测到二进制（非富预览类型）→ 拒读（web 提示「二进制不可预览」）
	Kind          string `json:"kind,omitempty"`     // 富预览类型。空值表示按常规文本、代码或二进制路径处理。
	MimeType      string `json:"mimeType,omitempty"` // 富预览 MIME（web 内联 data/blob 用）
	Mode          string `json:"mode,omitempty"`     // 旁路模式（>1MB 富预览），presigned | relay
	Ref           string `json:"ref,omitempty"`      // presigned: nonce；relay: blob dataRef
	GetURL        string `json:"getUrl,omitempty"`   // relay→web: 预签名 GET（presigned 模式）
	Error         string `json:"error,omitempty"`
	// Digest 旁路对象的内容 SHA-256（daemon 算）。CacheHit = 复用了上次传过的同内容对象，这一趟没有重传。
	// RetryUpload = relay 拒收了回报的对象（过期 / 不在本请求范围 / 剩下的时间不够看），网页可带 ForceUpload 重试一次。
	Digest      string `json:"digest,omitempty"`
	CacheHit    bool   `json:"cacheHit,omitempty"`
	RetryUpload bool   `json:"retryUpload,omitempty"`
}

// FileWriteRequest 请求在工作区内原子保存文件，由 web 经 relay 发往 daemon。
// ContentB64 是新内容字节的 base64。仅写已在 scope/沙箱内的相对路径；复用 handleFilePut 同款沙箱 + 原子写。
type FileWriteRequest struct {
	Mode   string `json:"mode,omitempty"`
	Ref    string `json:"ref,omitempty"`
	GetURL string `json:"getUrl,omitempty"`
	Digest string `json:"digest,omitempty"`

	ReqID           string           `json:"reqId"`
	MachineID       string           `json:"machineId"`
	Root            string           `json:"root"`
	RelPath         string           `json:"relPath"`
	ContentB64      string           `json:"contentB64"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// FileWriteResponse —— 保存结果。daemon→relay→web。
type FileWriteResponse struct {
	ReqID     string `json:"reqId"`
	MachineID string `json:"machineId,omitempty"`
	Status    string `json:"status"` // ok | error
	RelPath   string `json:"relPath"`
	Error     string `json:"error,omitempty"`
}

// TermAttachPath 将工作区内已有文件或目录的引用注入终端输入。
// 不带字节：daemon 用沙箱解析 RelPath（防穿越/逃逸）后调 ttySpec.formatFileRef 注入 PTY 输入行。
// Root 供 relay scope 校验；daemon 侧引用注入用会话自身 workspace（与 Root 同口径）解析 RelPath。
type TermAttachPath struct {
	SessionID       string           `json:"sessionId"`
	Root            string           `json:"root"`
	RelPath         string           `json:"relPath"`
	WorkspacePolicy *WorkspacePolicy `json:"workspacePolicy,omitempty"`
}

// SessionUsage is read-only native telemetry, never a caller-supplied bill.
// Message counters replace the same native message; cumulative counters replace
// the same native session. Context usage is separate from spent tokens.
type SessionUsage struct {
	SessionID       string    `json:"sessionId"`
	NativeSessionID string    `json:"nativeSessionId"`
	EventID         string    `json:"eventId"`
	Kind            string    `json:"kind"` // message / cumulative / context / cost
	Source          string    `json:"source"`
	Model           string    `json:"model,omitempty"`
	Effort          string    `json:"effort,omitempty"`
	Usage           *Usage    `json:"usage,omitempty"`
	EstimatedUSD    *float64  `json:"estimatedUsd,omitempty"`
	ContextUsed     int64     `json:"contextUsed,omitempty"`
	ContextWindow   int64     `json:"contextWindow,omitempty"`
	At              time.Time `json:"at"`
}

// Frame types and capabilities for agent key delivery.
const (
	CapAgentKeyInjectV1           = "agent.key.inject.v1"
	CapAgentKeySealed             = "agent.key.sealed.v1"
	CapAgentKeyInjectV2           = "agent.key.inject.v2"
	TypeAgentKeyConfirmed    Type = "agent.key.confirmed"
	TypeAgentKeyRelease      Type = "agent.key.release"
	TypeAgentKeyReady        Type = "agent.key.ready"
	TypeAgentKeyFailed       Type = "agent.key.failed"
	TypeAgentKeyDelivered    Type = "agent.key.delivered"
	TypeAgentKeyLease        Type = "agent.key.lease"
	TypeAgentKeyClose        Type = "agent.key.close"
	TypeAgentKeyReleaseEnded Type = "agent.key.release.ended"
	TypeAgentKeyState        Type = "agent.key.state"
)

// AgentKeyFrameTypes is the closed runtime/1 catalog. Authority changes use State only.
var AgentKeyFrameTypes = []Type{TypeAgentKeyRelease, TypeAgentKeyReady, TypeAgentKeyFailed, TypeAgentKeyDelivered, TypeAgentKeyConfirmed, TypeAgentKeyLease, TypeAgentKeyClose, TypeAgentKeyReleaseEnded, TypeAgentKeyState}

type AgentKeyStateCause string

const (
	AgentKeyStateCauseHello     AgentKeyStateCause = "hello"
	AgentKeyStateCauseChanged   AgentKeyStateCause = "changed"
	AgentKeyStateCauseRetired   AgentKeyStateCause = "retired"
	AgentKeyStateCauseStopped   AgentKeyStateCause = "stopped"
	AgentKeyStateCauseReconcile AgentKeyStateCause = "reconcile"
)

type KeySupportAccountState string

const (
	KeySupportAccountStateReady       KeySupportAccountState = "ready"
	KeySupportAccountStateUnavailable KeySupportAccountState = "unavailable"
	KeySupportAccountStateUnknown     KeySupportAccountState = "unknown"
)

type KeySupportAccountReason string

const (
	KeySupportAccountReasonKeytailNotConfigured   KeySupportAccountReason = "keytail_not_configured"
	KeySupportAccountReasonKeytailUnreachable     KeySupportAccountReason = "keytail_unreachable"
	KeySupportAccountReasonKeytailContractMissing KeySupportAccountReason = "keytail_contract_missing"
	KeySupportAccountReasonScopeMissing           KeySupportAccountReason = "scope_missing"
	KeySupportAccountReasonNotConnected           KeySupportAccountReason = "not_connected"
	KeySupportAccountReasonPrivateTier            KeySupportAccountReason = "private_tier"
)

type KeySupportInjectState string

const (
	KeySupportInjectStateReady       KeySupportInjectState = "ready"
	KeySupportInjectStateUnavailable KeySupportInjectState = "unavailable"
)

type KeySupportMachineReason string

const (
	KeySupportMachineReasonDaemonUpdateRequired KeySupportMachineReason = "daemon_update_required"
	KeySupportMachineReasonOffline              KeySupportMachineReason = "offline"
	KeySupportMachineReasonGuardUnavailable     KeySupportMachineReason = "guard_unavailable"
	KeySupportMachineReasonClockUnavailable     KeySupportMachineReason = "clock_unavailable"
)

type AgentKeyRelease struct {
	// KeyVersion is the relay-authored expected saved-key version for this acquisition.
	KeyVersion  *AgentKeyVersion `json:"keyVersion,omitempty"`
	ReqID       string           `json:"reqId"`
	Agent       string           `json:"agent"`
	RecipientPK string           `json:"recipientPk"`
	Verifier    string           `json:"verifier"`
	Locator     string           `json:"locator"`
	BootID      string           `json:"bootId"`
}

// AgentKeySealed is a runtime release encrypted for a single daemon request.
type AgentKeySealed struct {
	Suite string `json:"suite"`
	Enc   string `json:"enc"`
	Ct    string `json:"ct"`
}

type AgentKeyReady struct {
	Sealed *AgentKeySealed `json:"sealed,omitempty"`
	// KeyVersion identifies the saved key actually released; daemon checks its plan.
	KeyVersion     *AgentKeyVersion `json:"keyVersion,omitempty"`
	ReqID          string           `json:"reqId"`
	ReleaseID      string           `json:"releaseId"`
	BindingID      string           `json:"bindingId"`
	AuthSeq        uint64           `json:"authSeq"`
	ItemGeneration uint64           `json:"itemGeneration"`
	MachineEpoch   uint64           `json:"machineEpoch"`
}

type AgentKeyFailed struct {
	ReqID             string              `json:"reqId"`
	Code              AgentKeyFailureCode `json:"code"`
	RetryAfterSeconds *int                `json:"retryAfterSeconds,omitempty"`
}

type AgentKeyDelivered struct {
	ReqID     string `json:"reqId"`
	ReleaseID string `json:"releaseId"`
	BootID    string `json:"bootId"`
}

// AgentKeyLease reports the remaining lease and the hard lifetime limit for a release.
type AgentKeyLease struct {
	ReleaseID            string `json:"releaseId"`
	LeaseSeconds         int    `json:"leaseSeconds"`
	HardRemainingSeconds int    `json:"hardRemainingSeconds"`
}

type AgentKeyClose struct {
	ReleaseID string `json:"releaseId"`
	Reason    string `json:"reason"`
}

// AgentKeyReleaseEnded identifies a completed key release and its end reason.
type AgentKeyReleaseEnded struct {
	ReleaseID string `json:"releaseId"`
	Reason    string `json:"reason"`
}

// AgentKeyCurrent identifies the active binding and its authorization sequence.
type AgentKeyCurrent struct {
	BindingID string `json:"bindingId"`
	AuthSeq   uint64 `json:"authSeq"`
}

// AgentKeyState reports the active binding, retired bindings, and the cause of the update.
type AgentKeyState struct {
	OwnerKeySeq    uint64             `json:"ownerKeySeq"`
	Current        *AgentKeyCurrent   `json:"current"`
	Retired        []string           `json:"retired"`
	Cause          AgentKeyStateCause `json:"cause"`
	CauseBindingID string             `json:"causeBindingId,omitempty"`
}

type KeySupport struct {
	AgentKey *AgentKeySupport    `json:"agentKey,omitempty"`
	Account  KeySupportAccount   `json:"account"`
	Binding  KeySupportBinding   `json:"binding"`
	Actions  KeySupportActions   `json:"actions"`
	Machines []KeySupportMachine `json:"machines"`
}

type KeySupportAccount struct {
	State  KeySupportAccountState  `json:"state"`
	Reason KeySupportAccountReason `json:"reason,omitempty"`
}

type KeySupportBinding struct {
	Active         bool    `json:"active"`
	BindingID      string  `json:"bindingId,omitempty"`
	AuthSeq        *uint64 `json:"authSeq,omitempty"`
	StoppedLocally *bool   `json:"stoppedLocally,omitempty"`
}

type KeySupportActions struct {
	CanSetup   bool `json:"canSetup"`
	CanReplace bool `json:"canReplace"`
	CanStop    bool `json:"canStop"`
}

type KeySupportMachine struct {
	MachineID string                  `json:"machineId"`
	Inject    KeySupportInjectState   `json:"inject"`
	Reason    KeySupportMachineReason `json:"reason,omitempty"`
}

// AgentKeyFailureCode is the closed set of failure codes for key delivery.
type AgentKeyFailureCode string

const (
	AgentKeyFailureNoBinding            AgentKeyFailureCode = "no_binding"
	AgentKeyFailureManagedTierRequired  AgentKeyFailureCode = "managed_tier_required"
	AgentKeyFailureAiAccessNone         AgentKeyFailureCode = "ai_access_none"
	AgentKeyFailureNotPermitted         AgentKeyFailureCode = "not_permitted"
	AgentKeyFailureKeytailUnreachable   AgentKeyFailureCode = "keytail_unreachable"
	AgentKeyFailureRateLimited          AgentKeyFailureCode = "rate_limited"
	AgentKeyFailureMachineNotOwned      AgentKeyFailureCode = "machine_not_owned"
	AgentKeyFailureSuperseded           AgentKeyFailureCode = "superseded"
	AgentKeyFailureContractError        AgentKeyFailureCode = "contract_error"
	AgentKeyFailureMachineLoginRequired AgentKeyFailureCode = "machine_login_required"
)

// S1c facts travel in existing Hello.Agents / AgentsUpdated.Agents, not new frames.
// K is carried as acquire.key/probe.key; it identifies a value, never contains it.
type AgentRuntimeKeyIdentity struct {
	OwnerSub       string `json:"ownerSub"`
	BindingID      string `json:"bindingId"`
	AuthSeq        uint64 `json:"authSeq"`
	ItemGeneration uint64 `json:"itemGeneration"`
	MachineID      string `json:"machineId"`
	MachineEpoch   uint64 `json:"machineEpoch"`
	BootID         string `json:"bootId"`
}

type AgentRuntimeKeyAcquireState string

const (
	AgentRuntimeKeyIdle       AgentRuntimeKeyAcquireState = "idle"
	AgentRuntimeKeyInProgress AgentRuntimeKeyAcquireState = "in_progress"
	AgentRuntimeKeyUsable     AgentRuntimeKeyAcquireState = "usable"
	AgentRuntimeKeyFailed     AgentRuntimeKeyAcquireState = "failed"
)

type AgentRuntimeKeyAcquire struct {
	State AgentRuntimeKeyAcquireState `json:"state"`
	Code  AgentKeyFailureCode         `json:"code,omitempty"` // failed only; existing closed daemon-side vocabulary
	Key   *AgentRuntimeKeyIdentity    `json:"key,omitempty"`  // usable K
}

type AgentRuntimeKeyProbeSource string

const (
	AgentRuntimeKeyProbeKey   AgentRuntimeKeyProbeSource = "key"
	AgentRuntimeKeyProbeLocal AgentRuntimeKeyProbeSource = "local"
)

type AgentRuntimeKeyProbe struct {
	Source AgentRuntimeKeyProbeSource `json:"source"`
	Key    *AgentRuntimeKeyIdentity   `json:"key,omitempty"` // required for source=key; absent for local
	At     time.Time                  `json:"at"`
}

type AgentRuntimeKeyMachineReason string

const (
	AgentRuntimeKeyClockUnavailable AgentRuntimeKeyMachineReason = "clock_unavailable"
	AgentRuntimeKeyGuardUnavailable AgentRuntimeKeyMachineReason = "guard_unavailable"
)

// B0: only freezes facts and vocabulary; producers are implemented separately.
const (
	DeliverReasonKeyMissing = "key_missing" // failed: no usable DeepSeek key
	DeliverReasonAgentError = "agent_error" // failed: another agent protocol error
	AgentInstallRequested   = "requested"   // relay dispatched; daemon has not reported progress
)

type AgentRuntimeKeyLocalState string

const (
	AgentRuntimeKeyLocalUnverified AgentRuntimeKeyLocalState = "unverified"
	AgentRuntimeKeyLocalVerified   AgentRuntimeKeyLocalState = "verified"
	AgentRuntimeKeyLocalMissing    AgentRuntimeKeyLocalState = "missing"
)

type AgentRuntimeKeyFacts struct {
	// Omitted by older daemons: unknown, never evidence of a usable local key.
	Local         AgentRuntimeKeyLocalState    `json:"local,omitempty"`
	Inject        bool                         `json:"inject"` // agent.key.inject.v2 admission; legacy Acquire is omitted when zero
	Acquire       AgentRuntimeKeyAcquire       `json:"acquire,omitzero"`
	Probe         *AgentRuntimeKeyProbe        `json:"probe,omitempty"` // absent until a probe has completed
	MachineReason AgentRuntimeKeyMachineReason `json:"machineReason,omitempty"`
}

// INF: daemon-only event delivery epoch and usage contracts.
const (
	CapDaemonOutboxEpoch         = "daemon.outbox-epoch.v1"
	CapSessionContextNotice      = "session.context-notice.v1"
	CapSessionResumeModeV1       = "session.resume-mode.v1"
	CapSessionResumeModeV2       = "session.resume-mode.v2"
	CapSessionRunCancelV1        = "session.run-cancel.v1"
	CapSessionUsageSummary       = "session.usage-summary.v1"
	TypeSessionUsageDelta   Type = "session.usage_delta"
	TypeSessionUsageSummary Type = "session.usage_summary"
	TypeSessionUsageResync  Type = "session.usage_resync"
)

type UsageTokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
}
type SessionUsageReport struct {
	SessionID       string      `json:"sessionId"`
	NativeSessionID string      `json:"nativeSessionId"`
	Source          string      `json:"source"`
	LedgerEpoch     string      `json:"ledgerEpoch"`
	PrevRevision    uint64      `json:"prevRevision,omitempty"`
	Revision        uint64      `json:"revision"`
	Mode            string      `json:"mode"`
	Final           bool        `json:"final"`
	Coverage        string      `json:"coverage"`
	Tokens          UsageTokens `json:"tokens"`
	Messages        int64       `json:"messages"`
	EstimatedUSD    *float64    `json:"estimatedUsd,omitempty"`
	// Models 是按模型分开的累计（绝对值，delta 模式下也是绝对值）；只发给声明了 CapSessionUsageModels 的 relay。
	Models  []UsageModelTotal `json:"models,omitempty"`
	FirstAt time.Time         `json:"firstAt"`
	LastAt  time.Time         `json:"lastAt"`
	At      time.Time         `json:"at"`
}
type SessionUsageResync struct {
	SessionID       string `json:"sessionId"`
	NativeSessionID string `json:"nativeSessionId"`
	LedgerEpoch     string `json:"ledgerEpoch"`
	HaveRevision    uint64 `json:"haveRevision"`
}

// AgentKeyVersion identifies the saved key without an authorization sequence.
type AgentKeyVersion struct {
	BindingID    string `json:"bindingId"`
	VaultVersion uint64 `json:"vaultVersion"`
}
type AgentKeySource string

const (
	AgentKeySourceSaved AgentKeySource = "saved"
	AgentKeySourceLocal AgentKeySource = "local"
)

type AgentKeyConfirmed struct {
	ReqID     string `json:"reqId"`
	ReleaseID string `json:"releaseId"`
}

// AgentKeySupport reports account and machine state independently. Model reads are separate.
type AgentKeySupport struct {
	Account  AgentKeyAccount   `json:"account"`
	Machines []AgentKeyMachine `json:"machines"`
	Actions  AgentKeyActions   `json:"actions"`
}
type AgentKeyAccount struct {
	State      string           `json:"state"` // A0 / A1 / A2 / A3
	Code       string           `json:"code,omitempty"`
	CheckedAt  time.Time        `json:"checkedAt"`
	KeyVersion *AgentKeyVersion `json:"keyVersion,omitempty"`
}
type AgentKeyMachine struct {
	MachineID string                    `json:"machineId"`
	State     string                    `json:"state"` // M0 / M1 / M2 / M3
	Code      string                    `json:"code,omitempty"`
	Local     AgentRuntimeKeyLocalState `json:"local,omitempty"`
}
type AgentKeyActions struct {
	CanSetup   bool `json:"canSetup"`
	CanReplace bool `json:"canReplace"`
	CanStop    bool `json:"canStop"`
	CanManage  bool `json:"canManage"`
	CanRetry   bool `json:"canRetry"`
}

// ServerState is an owner-scoped cloud server update.
type ServerState struct {
	ServerID              string `json:"serverId"`
	Name                  string `json:"name"`
	State                 string `json:"state"`
	Code                  string `json:"code,omitempty"`
	AccessMode            string `json:"accessMode"`
	Provider              string `json:"provider"`
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	Username              string `json:"username"`
	HostKeyFP             string `json:"hostKeyFp,omitempty"`
	KeyMode               string `json:"keyMode"`
	PasswordLoginDisabled bool   `json:"passwordLoginDisabled"`
	MachineID             string `json:"machineId,omitempty"`
	Purpose               string `json:"purpose,omitempty"`
	UpdatedAt             int64  `json:"updatedAt"`
	KiteManaged           bool   `json:"kiteManaged,omitempty"`
}

// ContainerState is published only to the container owner.
type ContainerState struct {
	NameCustom      bool           `json:"nameCustom"`
	Restarting      bool           `json:"restarting,omitempty"`
	ContainerID     string         `json:"containerId"`
	Name            string         `json:"name"`
	Agent           string         `json:"agent"`
	Channel         string         `json:"channel"`
	Purpose         string         `json:"purpose"`
	State           string         `json:"state"`
	Code            string         `json:"code,omitempty"`
	MachineID       string         `json:"machineId,omitempty"`
	IdleDeadline    int64          `json:"idleDeadline,omitempty"`
	ArchiveDeadline int64          `json:"archiveDeadline,omitempty"`
	SavedAt         int64          `json:"savedAt,omitempty"`
	SavedBytes      int64          `json:"savedBytes,omitempty"`
	BlocksCharged   int            `json:"blocksCharged"`
	Disk            *ContainerDisk `json:"disk,omitempty"`
}

type ContainerDisk struct {
	LimitGB   int     `json:"limitGB"`
	UsedGB    float64 `json:"usedGB"`
	SampledAt int64   `json:"sampledAt,omitempty"`
	NearFull  bool    `json:"nearFull"`
}

// ContainerModelTicket is delivered to the managed daemon, never to the web.
type ContainerModelTicket struct {
	ContainerID      string            `json:"containerId"`
	Ticket           string            `json:"ticket"`
	BaseURL          string            `json:"baseUrl"`
	ExpiresAt        int64             `json:"expiresAt"`
	Channel          string            `json:"channel,omitempty"`
	UnattendedTicket string            `json:"unattendedTicket,omitempty"`
	Catalog          *TeamModelCatalog `json:"catalog,omitempty"`
	GitServices      []TeamGitService  `json:"gitServices,omitempty"`
	GitIdentity      *TeamGitIdentity  `json:"gitIdentity,omitempty"`
}

type TeamModelCatalog struct {
	DefaultSelections map[string]string `json:"defaultSelections,omitempty"`
	DefaultRoute      string            `json:"defaultRoute,omitempty"`
	Revision          string            `json:"revision"`
	Routes            []TeamModelRoute  `json:"routes"`
	WebSearch         bool              `json:"webSearch"`
	WebAPI            bool              `json:"webAPI"`
}

const (
	TypeSessionCommandRequest  Type = "session.command.request"
	TypeSessionCommandResponse Type = "session.command.response"
)

type SessionCommandRequest struct {
	ReqID     string `json:"reqId"`
	SessionID string `json:"sessionId"`
	MachineID string `json:"machineId,omitempty"`
	Text      string `json:"text"`
}

type SessionCommandResponse struct {
	ReqID     string             `json:"reqId"`
	SessionID string             `json:"sessionId"`
	State     string             `json:"state"` // ok | unknown_command | unavailable
	Reason    string             `json:"reason,omitempty"`
	Command   string             `json:"command,omitempty"`
	Args      string             `json:"args"`
	Commands  []ConvCommand      `json:"commands,omitempty"`
	MCP       *SessionMCPListing `json:"mcp,omitempty"`
}

// SessionMCPListing is the result of a single /mcp command.
type SessionMCPListing struct {
	Filter  string                    `json:"filter,omitempty"`
	Servers []SessionMCPListingServer `json:"servers"`
}

type SessionMCPListingServer struct {
	Name      string `json:"name"`
	Transport string `json:"transport"` // stdio | http
	Source    string `json:"source"`    // kite | app
	State     string `json:"state"`     // connected | connected_at_start | not_connected
	Reason    string `json:"reason,omitempty"`
}

type TeamModelRoute struct {
	Source        string      `json:"source,omitempty"`
	DefaultModel  string      `json:"defaultModel,omitempty"`
	DefaultEffort string      `json:"defaultEffort,omitempty"`
	Route         string      `json:"route"`
	Vendor        string      `json:"vendor"`
	DisplayName   string      `json:"displayName"`
	API           string      `json:"api"`
	Models        []TeamModel `json:"models"`
}

type TeamModel struct {
	Family        string   `json:"family,omitempty"`
	FamilyName    string   `json:"familyName,omitempty"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
	AliasOf       string   `json:"aliasOf,omitempty"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
	Efforts       []string `json:"efforts"`
	Scenes        []string `json:"scenes,omitempty"` // interactive | unattended
}

type TeamGitService struct {
	ID      string `json:"id"`
	BaseURL string `json:"baseURL"`
}

type TeamGitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type ContainerModelUsage struct {
	ContainerID string               `json:"containerId"`
	Seq         int64                `json:"seq"`
	From        int64                `json:"from"` // Unix milliseconds.
	To          int64                `json:"to"`   // Unix milliseconds.
	Counts      []TeamUsageCount     `json:"counts"`
	Rejections  []TeamUsageRejection `json:"rejections"`
}

type TeamUsageCount struct {
	Kind     string `json:"kind"`  // chat | search | webapi
	Scene    string `json:"scene"` // interactive | unattended
	Route    string `json:"route"`
	Model    string `json:"model"`
	ModelKey string `json:"modelKey"`
	Requests int64  `json:"requests"`
}

type TeamUsageRejection struct {
	Code     string `json:"code"`
	Kind     string `json:"kind"`
	Scene    string `json:"scene"`
	Route    string `json:"route"`
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
}

type ContainerBackup struct {
	ReqID       string `json:"reqId"`
	ContainerID string `json:"containerId"`
	UploadPath  string `json:"uploadPath"`
	Token       string `json:"token"`
	ExpiresAt   int64  `json:"expiresAt"`
}

type ContainerBackupResult struct {
	ReqID       string `json:"reqId"`
	ContainerID string `json:"containerId"`
	OK          bool   `json:"ok"`
	Code        string `json:"code"`
	Bytes       int64  `json:"bytes"`
	SHA256      string `json:"sha256"`
}

type ContainerRepoStatus struct {
	ReqID       string `json:"reqId"`
	ContainerID string `json:"containerId"`
}

type ContainerRepoStatusResult struct {
	ReqID string                `json:"reqId"`
	Repos []ContainerRepoCounts `json:"repos"`
}

type ContainerRepoCounts struct {
	Path        string `json:"path"`
	Unpushed    int    `json:"unpushed"`
	Uncommitted int    `json:"uncommitted"`
}

type ContainerHandoverPush struct {
	ReqID       string `json:"reqId"`
	ContainerID string `json:"containerId"`
	Branch      string `json:"branch"`
}

type ContainerHandoverPushResult struct {
	ReqID string                  `json:"reqId"`
	Repos []ContainerHandoverRepo `json:"repos"`
}

type ContainerHandoverRepo struct {
	Path   string `json:"path"`
	Code   string `json:"code"`
	Pushed bool   `json:"pushed"`
}

// relay → 托管 daemon：工作区快照
type ContainerSnapshotRequest struct {
	ReqID       string            `json:"reqId"`
	ContainerID string            `json:"containerId"`
	Op          string            `json:"op"` // pack | upload | restore | discard
	Seq         int64             `json:"seq"`
	URL         string            `json:"url,omitempty"`     // upload：签好的内网 PUT；restore：签好的内网 GET
	Headers     map[string]string `json:"headers,omitempty"` // upload 时必须原样带上的请求头
	Bytes       int64             `json:"bytes,omitempty"`   // restore：期望大小
	SHA256      string            `json:"sha256,omitempty"`  // restore：期望摘要（小写十六进制）
	ExpiresAt   int64             `json:"expiresAt,omitempty"`
}

// 托管 daemon → relay
type ContainerSnapshotResult struct {
	ReqID       string `json:"reqId"`
	ContainerID string `json:"containerId"`
	Op          string `json:"op"`
	Seq         int64  `json:"seq"`
	Status      string `json:"status"`         // ok | error
	Code        string `json:"code,omitempty"` // snapshot_pack_failed | snapshot_upload_failed | snapshot_restore_mismatch | snapshot_restore_unsafe
	Bytes       int64  `json:"bytes,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	Skipped     int    `json:"skipped,omitempty"` // pack：跳过的链接与特殊文件个数
}

// relay → 托管 daemon：托管运行的收发（只用于 purpose=run）
type ContainerRunIORequest struct {
	ReqID       string            `json:"reqId"`
	ContainerID string            `json:"containerId"`
	RunID       string            `json:"runId"`
	Op          string            `json:"op"`                // fetch_inputs | list_outputs | upload_outputs
	Inputs      []HostedRunInput  `json:"inputs,omitempty"`  // fetch_inputs
	Uploads     []HostedRunUpload `json:"uploads,omitempty"` // upload_outputs
}

type HostedRunInput struct {
	URL    string `json:"url"`
	Path   string `json:"path"` // 相对 /workspace/in
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type HostedRunUpload struct {
	Path    string            `json:"path"` // 相对 /workspace/out
	URL     string            `json:"url"`  // relay 签好的内网 PUT
	Headers map[string]string `json:"headers,omitempty"`
}

// 托管 daemon → relay
type ContainerRunIOResult struct {
	ReqID       string            `json:"reqId"`
	ContainerID string            `json:"containerId"`
	RunID       string            `json:"runId"`
	Op          string            `json:"op"`
	Status      string            `json:"status"`         // ok | error
	Code        string            `json:"code,omitempty"` // input_blocked | input_failed | output_too_large | output_upload_failed
	Outputs     []HostedRunOutput `json:"outputs,omitempty"`
}

type HostedRunOutput struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	SHA256   string `json:"sha256"`
	Uploaded bool   `json:"uploaded,omitempty"` // 只在 upload_outputs 的结果里有
}

// 托管 daemon → relay：本机转发口看到平台拒绝时上报
type ContainerGatewayEvent struct {
	ContainerID string `json:"containerId"`
	Event       string `json:"event"` // ContainerGatewayUsageLimitReached | ContainerGatewayBudgetExhausted | ticket_rejected:<reason> | gateway_missing
	At          int64  `json:"at"`    // 毫秒
}

const (
	ContainerGatewayUsageLimitReached = "usage_limit_reached"
	ContainerGatewayBudgetExhausted   = "budget_exhausted"
)

// ContainerRunStarted is emitted after the hosted agent process starts. At is
// diagnostic only; usage accounting uses the relay receipt time (v28).
type ContainerRunStarted struct {
	RunID string `json:"runId"`
	ReqID string `json:"reqId"`
	At    int64  `json:"at"`
}
