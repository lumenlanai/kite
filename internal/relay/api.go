package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/num"
	"github.com/lumenlanai/kite/kit/ratelimit"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const (
	teamAuditGroupParam  = ext.TeamAuditGroupParam
	teamAuditRepeatGroup = ext.TeamAuditRepeatGroup
)

// readyz 就绪探针：校验 DB 可达性与 push-gateway durable v2 契约。
// push 探活只 GET 网关 /readyz，绝不调用 dispatch 或发送真实通知。healthz 仍静态 200。
func (a *App) readyz(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()

	ready := true
	dbState := "not_configured"
	if a.db != nil {
		dbState = "ok"
		if err := a.db.Ping(ctx); err != nil {
			ready = false
			dbState = "unreachable"
			if a.log != nil {
				a.log.Warn("kite-relay: readyz DB 探活失败", zap.Error(err))
			}
		}
	}

	pushState := pushReadinessDisabled
	if a.pushNotifier != nil {
		state, err := a.pushNotifier.Readiness(ctx)
		pushState = state
		if err != nil {
			ready = false
			if a.log != nil {
				a.log.Warn("kite-relay: readyz push-gateway 探活失败", zap.String("push", state), zap.Int("requiredContractVersion", pushDispatchContractVersion), zap.Error(err))
			}
		}
	}

	// 临时目录：scratch 镜像曾经没有 /tmp，结构化结果校验整条断掉而没有任何探针说出来。
	// 它不把 ready 拉成 false——结果暂存有内存兜底，relay 仍能正确服务；但必须在这里如实报出来，
	// 部署脚本与人都看得见「temp=unwritable」，而不是等某条委托卡住了再去翻日志。
	tempState := "ok"
	if err := probeTempDir(); err != nil {
		tempState = "unwritable"
		if a.log != nil {
			a.log.Warn("kite-relay: readyz 临时目录不可写，结构化结果走内存兜底",
				zap.String("tmpdir", os.TempDir()), zap.Error(err))
		}
	}

	body := gin.H{
		"db":                  dbState,
		"temp":                tempState,
		"objectStorage":       a.groupObjects.healthCode(),
		"push":                pushState,
		"pushContractVersion": pushDispatchContractVersion,
		"releaseMaintenance":  a.cfg != nil && a.cfg.ReleaseMaintenance,
	}
	if a.hasTeamPolicy() {
		body["docker"] = "unreachable"
		if a.Operations() != nil && a.containersAvailable() {
			body["docker"] = "ok"
		}
		body["gateway"], body["s3"] = a.teamPolicy().TeamStorageReadiness(ctx, c.Request.Context())
		ready = ready && body["docker"] == "ok" && body["s3"] == "ok" && body["gateway"] == "ok"
	}
	status := http.StatusOK
	if !ready {
		status = http.StatusServiceUnavailable
	}
	body["ok"] = ready
	c.JSON(status, body)
}

// maxBlobBytes 单张暂存附件上限（4MB，与 WS 帧上限一致）。
const maxBlobBytes = 4 << 20

// RegisterRoutes 注册 relay 的全部 HTTP / WS 路由。
func (a *App) RegisterRoutes(r *gin.Engine) {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.EngineOptionsProvider); ok && provider.EngineOptions().UseRawPath {
			r.UseRawPath = true
		}
	}
	// 传输加密硬化：HSTS 中间件（HSTSMaxAge>0 时写 Strict-Transport-Security）。挂全路由最前，
	// 覆盖 healthz/install 等公开端点（curl -I 任意端点可验）。
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(schedule.WithSource(c.Request.Context(), "route:"+c.FullPath()))
		if a.hasTeamPolicy() {
			c.Set("teamRequestLogger", a.log)
		}
		c.Next()
	})
	r.Use(a.securityHeaders())
	// 跨仓 hard replace 的进程内准入闸。维护态只保留 daemon connect 与非 /v1
	// 探针/安装面；relay 重启已断开旧 Web socket，此门阻止其重连和所有 REST 写入。
	r.Use(releaseMaintenanceGate(a.cfg))

	// healthz = 存活探针（静态 200）；readyz = 就绪探针（探 DB + push-gateway v2 契约）。分层：
	// healthz 报「进程活着」，readyz 报「能干活」——RDS 运行期掉线时 readyz 转 503 让编排摘流量。
	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"ok": true}) })
	r.GET("/readyz", a.readyz)

	// /metrics（Prometheus 文本）：与 healthz/readyz 同级、置于 account JWT
	// 鉴权**之前**（公开聚合数字、无租户明细）。配了 INTERNAL_METRICS_TOKEN 则要求 bearer 命中。
	r.GET("/metrics", a.metricsGuard(), gin.WrapH(promhttp.HandlerFor(a.metrics.reg, promhttp.HandlerOpts{})))

	// Internal-only content-free session activity. Deployment routing must not expose
	// /internal/ops through the public gateway; relay still authenticates every request
	// with the shared HMAC and accepts only the fixed "ops" peer.
	a.mountInternalRoutes(r, ext.RoutesBeforeAuditDelivery)
	a.mountInternalRoutes(r, ext.RoutesAfterAuditDelivery)

	// 安装脚本（服务端模板渲染，域名自适应）。公开可读、无 CORS、无鉴权——脚本内无任何机器凭证
	// （token 走 daemon 设备授权存 keyring）。`curl …/install | sh`、`irm …/install.ps1 | iex`。
	if !a.hasTeamPolicy() {
		r.GET("/install", a.getInstallSH)
		r.GET("/install.ps1", a.getInstallPS1)
	}
	r.POST("/v1/machines/enroll-code", a.cors(), a.auditContext(), a.postEnrollCode)

	// WS 端点（daemon 出站接入 / web 订阅）。
	r.GET("/v1/daemon/connect", a.handleDaemonConnect)
	r.GET("/v1/daemon/identity", a.getDaemonIdentity)
	r.POST("/v1/daemon/identity/retire", a.postMachineRetire)
	r.GET("/v1/web/connect", a.handleWebConnect)

	// web REST（初始快照 / 审计 / 接入管理）；统一过 CORS + account JWT 校验。
	// 红线：这些接口暴露机群 / 会话 / 审计与接入管理，必须以已验签 account 身份访问。
	agentAuthChain := []gin.HandlerFunc{a.cors(), a.auditContext(), rateLimitByIP(ratelimit.NewKeyed(60, 20))}
	publicAgent := r.Group("/v1/agent-auth", agentAuthChain...)
	webChain := []gin.HandlerFunc{markRequestStart(), a.cors(), nosniff(), a.auditContext(), a.webAuth()}
	web := r.Group("/v1", webChain...)
	a.mountSSHServerRoutes(web)
	if a.webAuthn != nil {
		a.webAuthn.MountAuth(r)
	}
	web.GET("/features", a.getFeatures)
	a.registerGroupRoutes(web)
	if a.botsEnabled() {
		a.registerBotRoutes(web)
	}
	// Gin's file wildcard also serves the reserved content endpoint.
	r.GET("/v1/groups/:id/files/*path", a.cors(), nosniff(), a.auditContext(), a.agentMCPAuth(), a.getGroupFile)
	a.registerMCPRoutes(web)
	a.registerOpsRoutes(web)
	a.registerFlowRoutes(web)
	a.registerAddonRoutes(r, web)
	if !a.notifyChannelsDisabled() {
		a.registerNotifyChannelRoutes(web)
	}
	a.registerAppRoutes(r, web)
	if a.personalVault() != nil {
		vault := r.Group("/v1/agent-keys", personalVaultNoStore)
		vault.Use(webChain...)
		vault.GET("/deepseek/support", a.getAgentKeySupport)
		vault.POST("/deepseek:stop", a.postAgentKeyStop)
		vault.POST("/deepseek/fill", a.fillPersonalAgentKey)
	}
	agents := web.Group("/agent-auth", rateLimitByIP(ratelimit.NewKeyed(60, 20)), rateLimitByActor(ratelimit.NewKeyed(30, 10)))
	for _, plugin := range a.plugins {
		if mount, ok := plugin.(ext.AgentDeviceFlowProvider); ok {
			mount.MountAgentDeviceFlow(a, publicAgent, agents)
		}
	}
	agents.GET("/reviews", a.getAgentReviews)
	agents.POST("/reviews/:id/answer", a.postAgentReviewAnswer)
	agents.GET("/credentials", a.getAgentCredentials)
	agents.POST("/credentials", a.denyWebEntry(), a.denyDemo("agent-auth.create"), a.postAgentCredential)
	agents.PATCH("/credentials/:id", a.patchAgentCredential)
	agents.DELETE("/credentials/:id", a.deleteAgentCredential)

	a.registerATAttachmentRoutes(web)
	web.GET("/fleet", a.getFleet)
	web.GET("/agents/supported", a.getSupportedAgents)
	web.GET("/sessions", a.getSessions)
	web.GET("/sessions/drafts", a.listSessionDrafts)
	web.GET("/sessions/:id", a.getSession)
	web.GET("/sessions/:id/replay", a.getSessionReplay)
	web.GET("/sessions/:id/draft", a.getSessionDraft)
	web.PUT("/sessions/:id/draft", a.denyDemo("session.draft"), a.putSessionDraft)
	web.GET("/sessions/:id/messages", a.getSessionMessages)
	web.POST("/sessions/:id/queue/force", a.denyDemo("session.queue.force"), a.postSessionQueueForce)
	web.POST("/sessions/:id/messages", a.denyDemo("session.message"), a.postSessionMessage)
	web.DELETE("/sessions/:id/messages/:deliveryId", a.denyDemo("session.message.cancel"), a.cancelSessionMessage)
	web.POST("/sessions/:id/messages/:deliveryId/discard", a.denyDemo("session.message.discard"), a.discardSessionMessage)
	a.registerStagedRoutes(web) // 忙时暂存的列表与改动（session_staged_api.go）
	a.registerSwitchRoutes(web) // 对话中途换模型 / 思考深度（session_switch_tools.go）
	a.registerPermissionSwitchRoutes(web)
	// 会话临时文件预览地址：面板双击一条要能看见它本身，字节仍不过 relay。
	web.GET("/sessions/:id/files/preview", a.getSessionFilePreview)
	web.PATCH("/sessions/:id", a.denyDemo("session.rename"), a.patchSession)                             // 改会话标题（owner 守门）
	web.DELETE("/sessions/:id", a.denyDemo("session.delete"), a.deleteSession)                           // 删已结束会话（owner 守门 + 拒删 running）
	web.PUT("/sessions/:id/dispatch-notify", a.denyDemo("session.dispatch_notify"), a.putDispatchNotify) // 有动静时提醒派发者
	web.POST("/sessions/:id/reopen", a.denyDemo("session.resume"), a.reopenSession)                      // 恢复已终结未删除会话（owner 守门 + 可恢复判定）
	// 会话归档（owner 守门）。独立 /v1/archives 前缀——避开与 /sessions/:id 通配同级冲突。
	web.GET("/archives", a.getArchivedSessions)                                       // 归档会话列表
	web.DELETE("/archives", a.denyDemo("archive.clear"), a.deleteAllSessionArchives)  // 清空当前可见归档
	web.GET("/archives/groups", a.getArchiveGroups)                                   // 左栏分组计数（智能体 / 机器 / 时间段），不随翻页重算
	web.GET("/archives/:id", a.getSessionArchive)                                     // 归档只读回放（jsonl + md 内容）
	web.DELETE("/archives/:id", a.denyDemo("archive.delete"), a.deleteSessionArchive) // 删归档（级联 OSS 三对象 + 索引软删）
	// 旧归档链接跳到对应会话（没有会话的旧归档回记录编号）。
	web.GET("/archives/:id/locate", a.getArchiveLocate)
	// 历史会话的打开排序、检索，以及已结束对话「能不能接上」的现查。
	web.POST("/tasks/:id/opened", a.postTaskOpened)
	web.GET("/history/search", a.getHistorySearch)
	web.GET("/sessions/:id/continue", a.getSessionContinue)
	// 本批进度看板：协理与主持读同一份观测（GET /v1/actions/{id}/batch-board）。
	web.GET("/actions/:id/batch-board", a.getActionBatchBoard)
	r.POST("/v1/mcp", a.cors(), a.auditContext(), a.agentMCPAuth(), rateLimitByActor(a.blobActorLimiter), a.postSessionMCP)
	web.GET("/approvals", a.getApprovals)
	web.GET("/audit", a.getAudit)
	// 用户自己的通用调用留痕。故意不加入 delegated scope 矩阵：第三方可以制造记录，不能读取用户审计。
	web.GET("/call-audit", a.getCallAudit)
	// 审计两层投影：上层一行 = 一件事或一条独立记录，
	// 下层展开才取。三份记录的写入路径、留存期与导出/验签一律不动，这里只做读侧投影。
	web.GET("/audit/threads", a.getAuditThreads)
	web.GET("/audit/threads/:id/steps", a.getAuditThreadSteps)
	// 操作密码（二级密码）高危二次确认门：设置/改密 / 校验 / 状态。verify+改密内置失败锁定（E6）。
	// （原 TOTP step-up 端点 /auth/stepup/* 已退役——[增量 1b] 全部重构为操作密码门。）
	web.POST("/auth/op-password/set", a.denyDemo("op_password.set"), a.postOpPwSet)
	web.POST("/auth/op-password/verify", a.postOpPwVerify)
	web.GET("/auth/op-password/status", a.getOpPwStatus)
	// 忘记操作密码 → 短信重置：转发 account「敏感操作短信码」发/验 → ResetPIN。
	if a.webAuthn == nil || a.webAuthn.Caps().StepUp {
		web.POST("/auth/op-password/reset/send", a.denyWebEntry(), a.denyDemo("op_password.reset"), a.postOpPwResetSend)
		web.POST("/auth/op-password/reset/verify", a.denyWebEntry(), a.denyDemo("op_password.reset"), a.postOpPwResetVerify)
	}
	// 审计取证：导出 / 链校验限审计管理员（三权分立，与系统管理员分账户分权）。
	auditExportGate := a.requireRole(RoleAuditAdmin)
	if a.hasTeamPolicy() {
		auditExportGate = a.teamPolicy().AuditExportGate()
	}
	web.GET("/audit/export", auditExportGate, a.getAuditExport)
	web.GET("/audit/verify", auditExportGate, a.getAuditVerify)
	// 站内信 / 通知中心（owner 守门：account_id=actor，越权 404）。
	web.GET("/decisions", a.getDecisions) // 等你决定：持久待决项（?status=pending|all）
	web.POST("/admin-runs", a.denyDemo("admin.run.request"), a.postAdminRun)
	web.GET("/admin-runs/:runId", a.getAdminRun)
	web.POST("/admin-runs/:runId/cancel", a.postAdminRunCancel)
	web.GET("/decisions/:id", a.getDecision)                  // [汇流 DC-5b] 安全类卡（at_ / az_）的权威现态，只给本人网页
	web.POST("/decisions/:id/answer", a.postDecisionAnswer)   // 用户本人答复
	web.POST("/decisions/:id/dismiss", a.postDecisionDismiss) // 用户本人撤下（没有答复，不是拒绝）；vw_ = 「不用看了」
	web.POST("/decisions/:id/retry", a.postDecisionRetry)     // 已同意但执行失败的重试（只对可重试的失败）
	if !a.teamPolicy().TeamTunnelDisabled() {
		web.GET("/decisions/:id/review", a.getViewReview)
		web.PUT("/decisions/:id/review/draft", a.putViewReviewDraft)
		web.POST("/decisions/:id/review/uploads", a.postViewReviewUploads)
		web.POST("/decisions/:id/review/submit", a.postViewReviewSubmit)
		web.POST("/decisions/:id/review/capture", a.postViewReviewCapture)
		web.POST("/decisions/:id/open", a.denyDemo("debug.tunnel"), a.postDecisionOpen) // 待看记录的「打开」（vw_）：开隧道、签票、落定为已打开
		web.POST("/decisions/:id/probe", a.postDebugViewProbe)
	}
	a.installActionCodenameRoutes(web) // 行动代号、定稿与续接
	a.installWatchWebRoutes(web)       // 观察与定时器：网页的停止 / 取消

	web.GET("/model-options", a.getModelOptions)                // 各机器各智能体起会话可选的模型
	web.POST("/tasks", a.postTask)                              // 新建行动 · 陪同：建任务并起主对话
	web.GET("/tasks", a.getTasks)                               // 陪同行动列表（含对话全被移除的那些）
	web.GET("/tasks/:id", a.getTask)                            // 陪同行动的记录； 完整行动记录
	web.GET("/tasks/:id/end-preview", a.getTaskEndPreview)      // 结束预览：哪些对话在跑、默认关谁留谁
	web.POST("/tasks/:id/end/ask-retro", a.postTaskEndAskRetro) // 请主对话补写复盘
	web.POST("/tasks/:id/end", a.postTaskEnd)                   // 结束这条行动（幂等）
	// 结束后等机器上线才收起的成员：用户不等了，现在移除
	web.POST("/tasks/:id/members/:sid/remove-now", a.postTaskMemberRemoveNow)
	web.GET("/tasks/:id/member-events", a.getMemberEvents)
	web.PUT("/tasks/:id/member-events", a.putMemberEvents)
	web.GET("/tasks/:id/dispatch-grant", a.getActionGrant) // 行动内派任务对话只授权一次（牵线 H-3）
	web.PUT("/tasks/:id/dispatch-grant", a.putActionGrant)
	web.DELETE("/tasks/:id/dispatch-grant", a.deleteActionGrant)
	web.GET("/tasks/:id/concurrency", a.getActionConcurrency) // 行动「最多同时几路」：与审批方式是两个独立设置
	web.PUT("/tasks/:id/concurrency", a.putActionConcurrency)
	web.POST("/tasks/:id/handoff", a.postTaskHandoff)               // 交接主对话
	web.GET("/notifications", a.getNotifications)                   // 列通知（?category=&cursor= 游标分页）
	web.GET("/notifications/unread-count", a.getUnreadCount)        // 权威未读计数（个人 + 命中公告，DB 权威）
	web.GET("/notifications/stream", a.streamNotifications)         // 只读通知推送流（SSE，凭游标续传）
	web.POST("/notifications/read-all", a.postNotificationsReadAll) // 全部 / 本类已读（?category=）
	web.POST("/notifications/:id/read", a.postNotificationRead)     // 标某条已读
	web.POST("/notifications/:id/action", a.postNotificationAction) // 操作型 CTA（accept/dismiss）
	// 委派任务一等对象（owner 边界）：列表/详情（A1）+ console 主动创建（A2）。attended 属后续增量。
	// 默认领队：通用 profile 是唯一真相。
	// 受控工作流行动与行动模板。
	web.GET("/action-templates", a.getActionCreationOptions)
	web.GET("/dispatch-policy", a.getDispatchPolicy) // 账号派活分档（牵线 H-2）
	web.PUT("/dispatch-policy", a.putDispatchPolicy)
	web.GET("/action-defaults", a.getActionDefaults) // 账号的新行动默认（审批方式 + 同时路数）
	web.PUT("/action-defaults", a.putActionDefaults)
	web.GET("/me/ui-prefs", a.getUIPrefs) // 账号的使用方式偏好（极客 / 对话，S2-5）
	web.PUT("/me/ui-prefs", a.putUIPrefs)
	web.GET("/workflows", a.listWorkflows)
	web.POST("/workflows", a.managedActionUnavailable)
	web.GET("/workflows/:id", a.getWorkflow)
	web.GET("/workflows/:id/plans", a.getWorkflowPlans)
	web.POST("/workflows/:id/cancel", a.cancelWorkflow)
	web.POST("/workflows/:id/reply", a.replyWorkflow)
	// 记忆：事实层与上下文层分开取——两者的可信度不一样，界面形态也不一样
	// （事实用表格、推断用卡片），混成一个统一列表正是上一轮行动页崩掉的同一种崩法。
	web.GET("/memory/facts", a.getMemoryFacts)
	web.PATCH("/memory/projects/:id", a.patchMemoryProject)
	web.DELETE("/memory/projects/:id", a.deleteMemoryProject)
	web.DELETE("/memory/workspaces", a.deleteMemoryWorkspace)
	web.GET("/memory/context", a.getMemoryContext)
	web.PUT("/memory/settings", a.putMemorySettings)
	web.PUT("/memory/directories", a.putMemoryDirectory)
	web.DELETE("/memory/directories", a.deleteMemoryDirectory)
	web.POST("/memory/entries", a.postMemoryEntry)
	web.PATCH("/memory/entries/:id", a.patchMemoryEntry)
	web.DELETE("/memory/entries/:id", a.deleteMemoryEntry)
	web.DELETE("/memory/entries", a.deleteMemoryCategory)
	web.POST("/memory/digest", a.postMemoryDigest)
	// 起得来就要停得掉，而且要在用户看得见的那个地方停。
	web.POST("/memory/digest/stop", a.postMemoryDigestStop)
	web.GET("/memory/export", a.getMemoryExport)
	// 一次性调用的可见与可停面：它是唯一能看到 headless 在跑什么、并把它停下来的入口。
	// 导航红点的数据源：有几个行动在等人拍板。不依赖任何出站通道。
	web.GET("/action/attention", a.getActionAttention)
	web.GET("/action/headless", a.getHeadlessCalls)
	web.POST("/action/headless/:id/stop", a.postHeadlessCallStop)
	web.GET("/action/projects", a.getActionProjects)
	web.POST("/action/projects", a.managedActionUnavailable)
	web.POST("/action/intake", a.managedActionUnavailable)
	web.GET("/action/projects/:id", a.getActionProject)
	// 计划修订链：不带 revision 读最新，带了读那一版的历史快照。
	web.GET("/action/projects/:id/plan", a.getActionPlanRevisions)
	web.DELETE("/action/projects/:id", a.deleteActionProject)
	web.GET("/action/projects/:id/resources", a.getActionProjectResources)
	web.GET("/action/projects/:id/images/:imageId", a.getActionImage) // 新建行动时贴的图
	web.GET("/action/projects/:id/inbox", a.getActionProjectInbox)
	web.POST("/action/projects/:id/start", a.postActionProjectStart)
	web.POST("/action/projects/:id/state", a.postActionProjectState)
	// 「换个方式办」：改这场行动**怎么执行**——换机器与智能体、
	// 换工作目录、让领队重新拆一次。执行开始前改判无损，已派出的按既有暂停语义处理。
	web.POST("/action/projects/:id/arrangement", a.postActionProjectArrangement)
	web.POST("/action/projects/:id/decisions/:seq/answer", a.postActionDecisionAnswer)
	web.POST("/action/projects/:id/messages", a.postActionProjectMessage)
	// 排在本轮之后的那句话，在交给领队之前可改可撤。
	web.POST("/action/projects/:id/messages/:seq/withdraw", a.postActionProjectMessageWithdraw)
	web.POST("/action/projects/:id/messages/:seq/edit", a.postActionProjectMessageEdit)
	web.POST("/action/projects/:id/work-orders/:workOrderId/decision", a.postActionWorkOrderDecision)
	web.POST("/action/projects/:id/work-orders/:workOrderId/retry", a.postActionWorkOrderRetry)
	web.POST("/action/projects/:id/work-orders/:workOrderId/cancel", a.postActionWorkOrderCancel)
	// 「它当时在干什么」：按需拉，不塞进行动详情——
	// 过程可能有两百轮，为了列表里一眼看不到的东西每次多传几百 KB 不划算。
	web.GET("/action/projects/:id/work-orders/:workOrderId/turns", a.getActionWorkOrderTurns)
	// 领队走过的步子：与上面那条对称——执行体能回看，派活的也该能。
	web.GET("/action/projects/:id/calls/:reqId/turns", a.getActionCallTurns)
	// 首登激活引导（owner 守门：按已验签 actor 读写自己一行，跨设备一致）。
	// 授权中心（owner 守门）：跨机四粒度授权统一 CRUD + 审计。
	// 设立 ②③④ 走操作密码门（handler 内 requireOpPassword）；①放行/拒绝 + 撤销 ②③④ 免门。
	web.GET("/authz/pending", a.getAuthzPending)               // ①列待授权事件（红点权威纠偏源）
	web.POST("/authz/pending/:id/allow", a.postAuthzAllowOnce) // ①允许这次（免门，装一次性 grant）
	web.POST("/authz/pending/:id/reject", a.postAuthzReject)   // ①拒绝（免门）
	web.POST("/authz/pending/:id/always", a.postAuthzAlways)   // ②始终允许此类命令（过门，设命令规则）
	web.GET("/authz/rules", a.getAuthzRules)                   // ②列命令规则
	web.DELETE("/authz/rules", a.deleteAuthzRule)              // ②撤命令规则（免门）

	web.GET("/authz/audit", a.getAuthzAudit) // 授权相关审计（跨机调用 + 授权动作 + 越权尝试）

	web.GET("/onboarding", a.getOnboarding) // 取首登引导状态（无行→默认空态，G1 诚实出口）
	web.PUT("/onboarding", a.putOnboarding) // 写首登引导状态（整体覆盖式 Upsert）
	// 安装表（设备页「编码工具」区）：有哪几家、每家锁的是哪一版、怎么装。不含任何下载地址。
	web.GET("/agent-catalog", a.getAgentCatalog)
	// 设备用途标签（账号级用途 + 机器多对多）。
	web.GET("/machine-purposes", a.getMachinePurposes)
	web.POST("/machine-purposes", a.denyDemo("machine.purpose"), a.postMachinePurpose)
	web.PATCH("/machine-purposes/:id", a.denyDemo("machine.purpose"), a.patchMachinePurpose)
	web.GET("/machine-purposes/:id/delete-preview", a.getMachinePurposeDeletePreview)
	web.DELETE("/machine-purposes/:id", a.denyDemo("machine.purpose"), a.deleteMachinePurposeHTTP)
	web.PUT("/machines/:id/purposes", a.denyDemo("machine.purpose"), a.putMachinePurposes)
	web.GET("/machines/:id/unfinished", a.getMachineUnfinished)
	web.GET("/machines/:id/removal-preview", a.getMachineRemovalPreview)
	web.GET("/machines/:id/merge-preview", a.getMachineMergePreview)
	web.POST("/machines/:id/merge", a.denyDemo("machine.merge"), a.postMachineMerge)
	// 机器管理（owner 守门）——两侧共享，只注册一份。
	web.PATCH("/machines/:id", a.denyDemo("machine.patch"), a.patchMachine)                                  // 改机器显示名（owner 守门）
	web.POST("/machines/:id/revoke", a.denyDemo("machine.revoke"), a.postRevoke)                             // 吊销 token（轮换/临时禁，daemon 可重 enroll，owner 守门）
	web.POST("/machines/:id/agents/:agent/install", a.denyDemo("machine.install-agent"), a.postInstallAgent) // 请求云鸢在这台电脑上安装自管安装的那一家智能体（目前只有 DeepSeek）
	web.POST("/machines/:id/custom-agents", a.denyDemo("machine.custom-agent"), a.postCustomAgent)
	web.DELETE("/machines/:id/custom-agents/:agentId", a.denyDemo("machine.custom-agent"), a.deleteCustomAgent)
	web.POST("/machines/:id/rescan-agents", a.denyDemo("machine.rescan"), a.postRescanAgents) // 远程触发 daemon 重探 agent（owner 守门 + 在线检查）
	// 问这台机器上的某一家 CLI 要一份可选模型清单（owner 守门 + 在线检查 + 审计）。
	// 与整机重探分开：那一趟只跑 --help（九家、几十毫秒），这一趟要起一个真的 CLI 进程（十几秒）。
	web.POST("/machines/:id/agents/:agent/run-options", a.denyDemo("machine.rescan"), a.postAgentRunOptions)
	web.GET("/machines/:id/agents/:agent/readiness", a.getLatestAgentReadiness)
	// GET 只读最近一次结果；网页「重新检查」和没有结果时的首次检查发 POST，现场全查。
	web.POST("/machines/:id/agents/:agent/readiness", a.postAgentReadiness)
	web.GET("/machines/:id/update/preview", a.getMachineUpdatePreview)
	web.POST("/machines/:id/update", a.denyDemo("machine.upgrade"), a.postMachineUpdate)
	web.GET("/machines/:id/update/status", a.getMachineUpdateStatus)
	web.POST("/machines/:id/upgrade", a.denyDemo("machine.upgrade"), a.postForceUpgrade) // 立即升级 daemon（Force 跳过避让门，owner 守门 + 审计）
	web.GET("/machines/:id/restart-plan", a.getRestartPlan)
	web.GET("/machines/:id/restarts/:requestId", a.getRestartResult)
	web.GET("/actions/:id/devices", a.getActionDevices)
	web.POST("/machines/:id/restart", a.denyDemo("machine.restart"), a.postRestartDaemon) // 远程重启 daemon（owner 守门 + 能力预判 + 审计）
	// 接入新电脑的授权卡：卡上按钮直接调这三条；重活（账号服务 device approve）由
	// 用户本人的网页拿自己的登录票完成，relay 不代批。入册得到 machineId 之后卡片按它跳设备页。
	web.POST("/machines/enroll-requests/:id/approve", a.denyWebEntry(), a.postEnrollRequestApprove)
	web.POST("/machines/enroll-requests/:id/reject", a.denyWebEntry(), a.postEnrollRequestReject)
	web.POST("/machines/enroll-requests/:id/outcome", a.denyWebEntry(), a.postEnrollRequestOutcome)
	// 调试隧道：把这台机器上的一个本机调试端口开成公网可看的地址。
	// owner 守门 + 在线/能力预判 + 端口策略 + 审计；地址本身的门在 tunnelEdge（凭据不在这条路上）。
	if !a.teamPolicy().TeamTunnelDisabled() {
		web.GET("/machines/:id/listening-ports", a.getListeningPorts)
		web.POST("/machines/:id/debug-tunnels", a.denyDemo("debug.tunnel"), a.postDebugTunnel)
		web.GET("/debug-tunnels", a.listDebugTunnels)
		web.POST("/debug-tunnels/:tunnelId/probe", a.postDebugTunnelProbe)
		web.POST("/debug-tunnels/:tunnelId/ticket", a.denyDemo("debug.tunnel"), a.postDebugTunnelTicket) // 换设备再进：重新领一张一次性票
		web.DELETE("/debug-tunnels/:tunnelId", a.denyDemo("debug.tunnel"), a.deleteDebugTunnel)
		web.POST("/debug-tunnels/:tunnelId/renew", a.denyDemo("debug.tunnel"), a.postDebugTunnelRenew) // 用户自己续期
		// agent 请你看的、还没处理的调试页申请：「调试」页的「等你看的」从这里取。
		web.GET("/debug-asks", a.listDebugAsks)
		// 「调试」页「已结束」：处理过且已经没有页面的请求。
		web.GET("/debug-asks/ended", a.listDebugAsksEnded)
	}
	web.DELETE("/machines/:id", a.denyDemo("machine.remove"), a.deleteMachineIdentityContract) // 永久移除机器（daemon 停服不复活，owner 守门）
	// 工具结果全文：web 经 account 身份按需拉大工具结果全文（截断展示的全量备份）。
	// owner 守门——只放行「web actor == blob 上传机器的 owner」，堵跨租拉他人输出。
	web.GET("/tool-blobs/:ref", a.getToolBlob)
	web.GET("/sessions/:id/conv-blobs/:blobId", a.getConvBlob)

	// 机器分享（owner 守门 = sharer 必须 = OwnerOf）。读 / 删 / 改 / 承接在 web 组；
	// 发起分享 / 重发邀请是写端点叠 per-actor 限频（付费门控 + 去重 + 限频三防线之一，见下、不在 web 组）。
	web.GET("/shares/outgoing", a.getOutgoingShares) // 「我分享出去的」管理面（AC-25）
	web.GET("/shares/incoming", a.getIncomingShares) // 「分享给我的」+ 自动承接（首登 /v1/me phone 匹配）
	web.DELETE("/shares/:id", a.deleteShare)         // 撤销 / 撤回邀请（+ 立即断连 grantee 活跃会话，AC-10）
	web.PATCH("/shares/:id", a.patchShare)           // 改 scope（就地重过滤）

	// onboard / enroll / blob 三个写端点叠加 per-actor 限流（relay = RCE 边界，
	// 防批量铸 token / 灌 blob）。enroll/onboard 还在 webAuth **前**按 client IP 兜未认证暴力。
	// 限流中间件链：cors → rateLimitByIP（IP，pre-auth）→ webAuth → rateLimitByActor（actor）→ handler。
	// 注：onboard / enroll 不放在 web 组（web 组已是 cors+webAuth），单独拼链以插 IP 道。
	onboardChain := []gin.HandlerFunc{a.cors(), a.auditContext(), rateLimitByIP(a.enrollIPLimiter), a.webAuth(), rateLimitByActor(a.enrollActorLimiter)}
	// 演示凭证禁入册新机器（R6：共享演示租户防污染 + 防把私机挂进匿名共享账号）。演示机群种子由运维在
	// 启用 DEMO_ACTORS 前入册（demo.go 顶注）。
	r.POST("/v1/machines", append(append([]gin.HandlerFunc{}, onboardChain...), a.denyWebEntry(), a.denyDemo("machine.onboard"), a.postOnboard)...)
	// account 在批准 kite-daemon device code 前调用；只读复用正式 enroll 的 owner + quota 守门，
	// 让满额在浏览器里可操作地失败，正式 enroll 仍二次硬闸。
	// 预检路由额外接受设备码批准时签的预检短票（token_kind=device_preflight）；其余路由不收。
	preflightChain := []gin.HandlerFunc{a.cors(), a.auditContext(), rateLimitByIP(a.enrollIPLimiter), allowDevicePreflightToken(), allowLegacyDaemonTicket(), allowDaemonLogin(), a.webAuth(), rateLimitByActor(a.enrollActorLimiter)}
	r.POST("/v1/machines/enroll/preflight", append(append([]gin.HandlerFunc{}, preflightChain...), a.denyWebEntry(), a.denyDemo("machine.enroll"), a.postEnrollPreflight)...)
	// daemon 凭 account 身份入册换 per-machine token（设备授权后调，Bearer = account JWT）。
	// 非浏览器请求无 Origin 头，cors() 直接放行；webAuth() 校验 account JWT、owner=sub。
	enrollChain := []gin.HandlerFunc{a.cors(), a.auditContext(), rateLimitByIP(a.enrollIPLimiter), allowLegacyDaemonTicket(), allowDaemonLogin(), a.webAuth(), rateLimitByActor(a.enrollActorLimiter)}
	r.POST("/v1/machines/enroll", append(append([]gin.HandlerFunc{}, enrollChain...), a.denyWebEntry(), a.denyDemo("machine.enroll"), a.postEnroll)...)
	// 电脑端带接入凭证提交申请：凭证本身就是鉴权、不带登录票；
	// 与入册同一个按地址限频器。不带凭证 / 凭证无效的请求一律 401，不建卡（I-E1）。
	r.POST("/v1/machines/enroll-requests", a.cors(), a.auditContext(), rateLimitByIP(a.enrollIPLimiter), a.postEnrollRequest)

	// blob 暂存：postBlob 由 web 上传（过 CORS + 鉴权 + 按 actor 限流），getBlob 由 daemon 经出站
	// HTTPS 拉取（无 account 身份，不能套 web 鉴权 / 限流）。故二者分别注册。
	r.POST("/v1/blobs", a.cors(), a.auditContext(), a.webAuth(), rateLimitByActor(a.blobActorLimiter), a.postBlob)
	r.GET("/v1/blobs/:ref", a.getBlob)
	// Daemon fallback for local object storage. OSS deployments receive a short-lived signed PUT
	// coordinate instead; this endpoint never returns a storage URL.
	r.POST("/v1/action-results", a.putActionResult)

	// 机器分享发起 / 重发邀请：写端点叠 per-actor 限频（付费门控 + 限频 + 去重三防线，
	// 防垃圾农场批量发起 / 探测手机号注册状态放大）。参照 auto-renew 写端点拼链（cors→webAuth→限流→handler）。
	r.POST("/v1/machines/:id/shares", a.cors(), a.auditContext(), a.webAuth(), rateLimitByActor(a.shareActorLimiter), a.postCreateShare)

	// 工具结果全文暂存：daemon 经出站 HTTPS 把大工具结果全文 POST 上来
	// （无 account 身份，凭 per-machine token 鉴权 → owner = OwnerOf(machineID)），web 经
	// GET /v1/tool-blobs/:ref（web 组，owner 守门）按需拉全文。与图片 blob 复用同一 BlobStore。
	// 滥用防护走 handler 内**按机器维度**的滑动窗口字节配额（postToolBlob），不套 rateLimitByActor
	// （后者按 web actor 维度、无 account 身份时会把所有机器算一桶 → 误伤跨机互相限流）。
	r.POST("/v1/tool-blobs", a.postToolBlob)
	r.PUT("/v1/conv/blobs/:id", a.putConvBlob)

	// 会话归档收档：daemon 经出站 HTTPS POST 脱敏 gzip jsonl（无 account 身份，凭
	// per-machine token 鉴权 → owner = OwnerOf(machineID)）。relay 二次脱敏 + 转 md + 落 OSS + 写索引。
	// 与 tool-blobs 同列（daemon 端点，不套 web 鉴权）。
	r.POST("/v1/sessions/archive", a.postSessionArchive)
	// 会话记录（同样凭 per-machine token 鉴权）：daemon 在对话结束时交一份结构化记录，
	// 挂到刚上传的归档行上。旧 daemon 不交，由 relay 补算。
	r.POST("/v1/sessions/record", a.postSessionRecord)

	// 插件自己的路由（公网版 / 团队版各自那一份，见 legacy_mount_*.go）。交给插件的中间件链就是上面核心
	// 路由用的同一份切片；gin 按路径匹配，与注册先后无关，路径冲突在这里当场 panic。
	a.mountPluginRoutes(r, map[ext.ChainName][]gin.HandlerFunc{
		ext.ChainWeb:       webChain,
		ext.ChainPublic:    {a.cors(), a.auditContext()},
		ext.ChainAgentAuth: agentAuthChain,
	})

	// CORS 预检（OPTIONS）兜底——红线 bug 修复（2026-06-20 自测发现）：
	// gin 的 group 中间件只对**已注册的 (path, method)** 跑。浏览器对 DELETE / PATCH /
	// 带 Authorization 头的请求会先发 OPTIONS 预检，而 OPTIONS 方法没在任何路由注册 →
	// 落 gin 默认 NoRoute 返 404、**绕过 cors() 中间件** → 无 CORS 响应头 → 浏览器判预检
	// 失败、整个请求报 "Failed to fetch"（跨源访问 relay 时 DELETE 会话 / 改名 / 拉 traffic 全挂）。
	// 注册 /v1 下 OPTIONS 通配，让 cors() 兜住所有预检（cors() 内对 OPTIONS 自带 204 短路）。
	// 部署常态走同源 nginx /api 代理掩盖了此问题；直连跨源即暴露——此为 cors() 中间件的应有行为补全。
	r.OPTIONS("/v1/*any", a.cors())
}

// metricsGuard 守 /metrics 端点：未配 INTERNAL_METRICS_TOKEN 时直接放行
// （公开聚合数字、无租户明细）；配了则要求 `Authorization: Bearer <token>` 命中，否则 401。
// token 走 config.go env 注入（禁硬编码），与 account JWT 鉴权解耦——抓取器无需 account 身份。
func (a *App) metricsGuard() gin.HandlerFunc {
	want := a.cfg.MetricsToken
	return func(c *gin.Context) {
		if want == "" {
			c.Next()
			return
		}
		if bearerToken(c.Request) != want {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}

// webAuth 是 web REST 的 account JWT 校验中间件：校验通过把 actor（JWT sub）写入 gin 上下文，
// 失败 401 阻断。dev 逃生模式（未配 JWKS 且开 DevAllowNoWebAuth）退回 header actor。
func (a *App) webAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		// 失败锁定：同 IP 鉴权连续失败达阈值 → 423（防暴力枚举 / 撞 token）。
		//
		// 锁定在凭证校验失败之后判断。在中间件入口无条件返回
		// 423，等于**拿一枚坏票把整个出口 IP 连人带机器一起冻**——同 NAT 的另一个账号、另一台机器、
		// 手机和电脑一并失效，而受害者手里明明攥着有效凭证。锁定要挡的是「猜凭证的人」，不是「已经
		// 证明了身份的人」：先校验，验得过就放行（攻击者拿不出有效票，防爆破能力分毫未减）。
		ip := c.ClientIP()
		id, err := a.resolveWebIdentity(c)
		if err != nil {
			// [C1] 验过签的真票、只是不该打这条路由：回 403，不计失败锁定（同一出口 IP 下的网页用户不该被连坐）。
			if errors.Is(err, ErrNonWebLogin) {
				denyNonWebLogin(c)
				return
			}
			// 校验基础设施不可用（JWKS 断供）→ 503 可重试，且**不计失败锁定**：
			// 这不是凭证错，计入等于拿上游故障惩罚无辜 IP 直至 423（#622 daemon/DB 面同款红线）。
			// 顺带补可观测性：该路径原先一片静默，排查时无从知道 401 是谁造成的。
			if errors.Is(err, ErrAuthUnavailable) {
				a.log.Warn("relay: web 鉴权后端不可用（JWKS 断供，非 token 无效）", zap.Error(err))
				c.Header("Retry-After", "5")
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
				return
			}
			// 票**过期**同样不计失败锁定：access token 只活 15 分钟，每个用户每 15 分钟
			// 必然经历一次过期，页面上并发的十几个请求会同时带着旧票撞门——这是正常生命周期，不是
			// 撞库。原先把它计进去，用户只要让页面停留超过一刻钟，再一操作就把自己锁在门外 15 分钟。
			// 回 token_expired 让端上据此静默续期重发，而不是当作凭证错误。
			if errors.Is(err, ErrWebTokenExpired) {
				if a.hasTeamPolicy() {
					a.logAudit(c, AuditEntry{Kind: AuditAuthLogin, Result: "denied", Detail: a.teamPolicy().TeamTokenAuditDetail(err)})
				}
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "token_expired"})
				return
			}
			// 真无效凭证（伪造 / 畸形 / 验签不过 / aud 不符 / 缺失）才是撞门信号：计入锁定，
			// 达阈值后**只对同样拿不出有效凭证的请求**回 423。
			detail := ""
			if a.hasTeamPolicy() {
				detail = a.teamPolicy().TeamTokenAuditDetail(err)
			}
			a.recordAuthFailure(c, "", ip, AuditAuthLogin, detail)
			if locked, retry := a.authLockout.Locked("ip:" + ip); locked {
				c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
				c.AbortWithStatusJSON(http.StatusLocked, gin.H{"error": "尝试过多，已临时锁定，请稍后再试"})
				return
			}
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		a.authLockout.Reset("ip:" + ip)
		ctx, finish, err := a.webOpGate().Admit(c.Request.Context(), id.Actor)
		if err != nil {
			status, code := http.StatusUnauthorized, "unauthorized"
			if errors.Is(err, ErrAuthUnavailable) {
				status, code = http.StatusServiceUnavailable, "auth_unavailable"
			}
			c.AbortWithStatusJSON(status, gin.H{"error": code})
			return
		}
		defer finish()
		c.Request = c.Request.WithContext(ctx)
		if a.delegatedPolicy != nil {
			defer a.delegatedPolicy.LogAppContractCall(c, id, time.Now())
		}
		// 手机应用的委托短票按路由校验 scope。直接认证的请求不经过这层检查；
		// delegated 短票缺 scope / 打表外端点 → 403（enforceDelegatedScope 内部已写响应 + 落 scope.denied 审计）。
		if id.IsDelegated() && a.delegatedPolicy == nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden", "reason": "missing_scope"})
			return
		}
		if a.delegatedPolicy != nil && !a.delegatedPolicy.AuthorizeRequest(c, id) {
			return
		}
		activeAccounts.Observe(id.Actor)
		c.Set(ext.CtxActor, id.Actor)
		c.Set(ext.CtxIdentity, id)
		if a.delegatedPolicy != nil {
			a.delegatedPolicy.AddAuditSource(c, id)
		}
		c.Next()
	}
}

// webActor 从上下文取已校验的 actor（webAuth 中间件写入）。
func webActor(c *gin.Context) string {
	return ext.WebActor(c)
}

// 读接口一律按 webActor 的 owner 维度过滤：任一登录用户只能看到自己拥有 /
// 无主的机器、会话、审批，绝不返回他人机群。dev 逃生身份（actor==""/"web"）不过滤、返回全量。

func (a *App) getFleet(c *gin.Context) {
	c.JSON(http.StatusOK, a.buildFleetSnapshotForKeeping(nil, webActor(c), keepAllEnded, webWantsAgentRuntime(c)))
}

// sessionsForActor 返回 actor 可见（owner 匹配 / 无主机器）的会话列表。
func (a *App) sessionsForActor(actor string) []Session {
	all := a.sessions.List()
	owned, filter := a.machineIDsOwnedBy(actor)
	out := make([]Session, 0, len(all))
	for _, s := range all {
		// 机器级可见 + 会话级 scope 双过滤：grantee 看不到 grant 外会话（标题/workspace 泄露）。
		if _, ok := owned[s.MachineID]; (!filter || ok && a.sessionAccessibleTo(actor, s.ID)) && !(s.MachineID == "" && s.ServerID != "") {
			out = append(out, s)
		}
	}
	return out
}

func (a *App) getSessionReplay(c *gin.Context) {
	sid := c.Param("id")
	// 反查会话所属机器校 owner + 会话级 scope（grantee 越 grant 读 transcript）：
	// 非 owner / scope 外取他人会话历史 → 404（不暴露存在性）。
	if !a.sessionAccessibleTo(webActor(c), sid) {
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": a.sessions.Replay(sid)})
}

// patchSession 改会话标题。owner 守门：非 owner 改他人会话 → 404（不暴露存在性，
// 与 getSessionReplay 同口径，正面对齐多租隔离红线）。
func (a *App) patchSession(c *gin.Context) {
	var req struct {
		Title string `json:"title"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		if !a.webSessionVisible(webActor(c), c.Param("id")) {
			c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	title := strings.TrimSpace(req.Title)
	switch _, err := a.renameSession(webActor(c), c.Param("id"), title, true); {
	case errors.Is(err, errSessionNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "session_metadata_save_failed"})
	default:
		c.JSON(http.StatusOK, gin.H{"title": truncateRunes(title, 512)})
	}
}

func (a *App) renameSession(actor, sid, title string, web ...bool) (bool, error) {
	if !a.sessionMetadataWritable(actor, sid, len(web) != 0 && web[0]) {
		return false, errSessionNotFound
	}
	title = truncateRunes(strings.TrimSpace(title), 512)
	changed, err := a.sessions.SetTitle(sid, title)
	if err != nil || !changed {
		return changed, err
	}
	a.noteUserTouchedSession(sid)
	a.audit.Log(AuditEntry{Kind: AuditSessionRename, SessionID: sid, Actor: actor, Detail: textx.TruncForAudit(title),
		ContentLength: len([]rune(title))})
	a.broadcastFleet()
	return true, nil
}

// deleteSession 删一个已结束会话。守门：① 非 owner → 404（不暴露存在性）；
// ② 在跑会话 → 409（先 kill 再删，贴合「删已结束会话」语义）。审计记 session.delete，审计流水保留。
// 判定收在 deleteSessionAs，与 MCP 的 remove_session 同一处；这里只把码翻成 HTTP。
func (a *App) deleteSession(c *gin.Context) {
	switch a.deleteSessionAs(c.Request.Context(), webActor(c), c.Param("id"), "", true) {
	case "":
		c.JSON(http.StatusOK, gin.H{"deleted": true})
	case "session_running":
		c.JSON(http.StatusConflict, gin.H{"error": "会话仍在运行，请先结束（kill）再删除"})
	case "session_resuming":
		c.JSON(http.StatusConflict, gin.H{"error": "会话正在恢复，请等待恢复完成或失败后再删除"})
	case "lifecycle_converging":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "会话结束信息仍在安全收敛，请稍后重试删除"})
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
	}
}

// deleteSessionAs 以 actor 身份删一个已结束会话；返回空串表示已删，否则是稳定码。
// auditExtra 追加在审计明细后（MCP 标明来源与凭据；网页为空，保持既有审计形状）。
func (a *App) deleteSessionAs(ctx context.Context, actor, sid, auditExtra string, web ...bool) string {
	unlockLifecycle := a.lockSessionLifecycle(sid)
	defer unlockLifecycle()
	fromWeb := len(web) != 0 && web[0]
	sess, found, code := a.prepareEndedSessionRemoval(ctx, actor, sid, fromWeb)
	if !found && fromWeb {
		if _, ok := a.visibleArchivedSession(ctx, actor, sid); !ok {
			return "not_found"
		}
		if err := a.sessions.repo.DeleteSession(sid); err != nil {
			return "lifecycle_converging"
		}
		a.audit.Log(AuditEntry{Kind: AuditSessionDelete, SessionID: sid, Actor: actor, Detail: strings.TrimSpace(auditExtra)})
		return ""
	}
	if code != "" {
		return code
	}
	deleted, deleteErr := a.sessions.DeleteEndedDurable(sid)
	if deleteErr != nil {
		return "lifecycle_converging"
	}
	if !deleted {
		return "not_found"
	}
	a.finishSessionRemoval(actor, sess, auditExtra, AuditSessionDelete)
	return ""
}

func (a *App) archiveSessionAs(ctx context.Context, actor, sid, auditExtra string) string {
	unlockLifecycle := a.lockSessionLifecycle(sid)
	defer unlockLifecycle()
	sess, _, code := a.prepareEndedSessionRemoval(ctx, actor, sid, false)
	if code != "" {
		return code
	}
	if sess.EndedAt == nil {
		return "session_running"
	}
	archived, err := a.sessions.ArchiveEndedDurable(sid)
	if err != nil {
		return "lifecycle_converging"
	}
	if !archived {
		return "not_found"
	}
	a.finishSessionRemoval(actor, sess, auditExtra, AuditSessionArchive)
	return ""
}

// prepareEndedSessionRemoval requires the caller to hold the session lifecycle lock.
// found indicates a hot session exists even when the caller cannot access it.
func (a *App) prepareEndedSessionRemoval(ctx context.Context, actor, sid string, web bool) (Session, bool, string) {
	sess, found := a.sessions.Get(sid)
	// 收窄到会话级 scope：grantee 只能删自己 grant 内会话（收窄更严，更安全）。
	if !found || !a.sessionMetadataWritable(actor, sid, web) {
		return Session{}, found, "not_found"
	}
	if sess.Running && sess.SuspendedAt == nil {
		return Session{}, true, "session_running"
	}
	// A resume command has already been accepted by the daemon path but its reliable
	// session.started decision has not returned yet. Deleting now would erase the row,
	// clear the marker and send session.forget while a native resume may still be about
	// to cross the admission barrier. Keep the lifecycle/tombstone intact for retry.
	if a.resumeInflight != nil && a.resumeInflight.active(sid) || a.permissionHeld(sid) {
		return Session{}, true, "session_resuming"
	}
	if sess.EndedAt != nil {
		fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := a.finalizeAndConvergeEndedSessionLocked(fctx, sid, sess.Code, "", notifySessionOwner)
		cancel()
		if err != nil {
			a.log.Warn("relay: 删除会话前旧 lifecycle 尚未完整收敛，拒绝删除",
				zap.String("session", sid), zap.Error(err))
			return Session{}, true, "lifecycle_converging"
		}
	}
	return sess, true, ""
}

func (a *App) finishSessionRemoval(actor string, sess Session, auditExtra string, kind AuditKind) {
	sid := sess.ID
	a.deliveries.forgetMemorySession(sid)
	a.noticeRefs.forgetMemorySession(sid)
	a.resumeInflight.clear(sid)
	a.forgetSessionTurnGenerations(sid)
	a.sessionMenus.Delete(sid)
	a.audit.Log(AuditEntry{Kind: kind, SessionID: sid, Actor: actor, Detail: strings.TrimSpace(auditExtra)})
	// 删除通知 daemon 清本机 tui-sessions.json 续接记录（A① 承诺、#558 漏实现）：
	// 被删会话不再可恢复、不再随 hello 上报、workspace/resumeKey 不滞留本机。仅目标机**在线**时下发（旧 daemon
	// 收未知帧按 dispatch 无 default 分支静默忽略，零回归）；离线时**不下发、不补投**——LRU/记录龄兜底
	// （daemon pruneEndedRecords）如实作为该窗口的唯一清除路（文档已同步更正措辞）。
	if sess.MachineID != "" {
		if m, ok := a.registry.Get(sess.MachineID); ok && m.Online {
			if ff, err := wire.NewFrame(wire.TypeSessionForget, wire.SessionForget{SessionID: sid}); err == nil {
				a.routeToDaemon(sess.MachineID, ff)
			}
		}
	}
	a.broadcastFleet()
}

func (a *App) getApprovals(c *gin.Context) {
	c.JSON(http.StatusOK, a.buildApprovalSnapshotFor(nil, webActor(c)))
}

// reopenSession 用户主动重开一个**已终结、未删除**会话。守门：① 非 owner/scope 外 →
// 404（不暴露存在性，同 deleteSession）；② 会话未结束（仍在跑 / 挂起）→ 409（无需恢复）；③ daemon 判定
// 不可恢复（Resumable=false：上下文未落盘 / 智能体不支持 / 记录超窗）→ 422；④ 目标机离线 → 409。通过则路由
// session.resume 帧到原机 daemon（daemon 重挂后回 session.started 复活 / 或 session.error 诚实报因）。审计记
// session.resume（成功路 requested、拒绝路 denied+因），可查可追责。
// 判定收在 reopenSessionAs，与 MCP 的 resume_session 同一处；这里只把码翻成 HTTP。
func (a *App) reopenSession(c *gin.Context) {
	ctx, actor, sid := c.Request.Context(), webActor(c), c.Param("id")
	if a.containerPowerAvailable() {
		owner, channel, pending, err := a.containerSessions.QueueContainerReopen(ctx, actor, sid)
		if err != nil {
			a.containerSessions.RespondToContainerReopenError(c, owner, channel, err)
			return
		}
		if pending {
			c.JSON(http.StatusAccepted, gin.H{"resuming": true, "containerStarting": true})
			return
		}
	}
	switch a.reopenSessionAs(ctx, actor, sid, "", "") {
	case "", "resuming":
		c.JSON(http.StatusAccepted, gin.H{"resuming": true})
	case "execution_denied":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "机器权限状态暂不可用或已失效，请稍后重试"})
	case "session_not_ended":
		c.JSON(http.StatusConflict, gin.H{"error": "会话未结束，无需恢复"})
	case "not_resumable":
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": "该会话不可恢复（上下文未落盘 / 智能体不支持 / 记录已超窗）"})
	case "lifecycle_converging":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "旧会话结束信息仍在安全收敛，请稍后重试恢复"})
	case "machine_offline":
		c.JSON(http.StatusConflict, gin.H{"error": "目标机器离线，无法恢复"})
	case "machine_upgrading":
		c.JSON(http.StatusConflict, gin.H{"error": "目标机器正在更新，请稍后重试"})
	case "workspace_jail_unavailable":
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "目标接入程序或工作区权限状态无法安全恢复该会话，请升级后重试"})
	case "internal":
		c.JSON(http.StatusInternalServerError, gin.H{"error": "构造命令失败"})
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "会话不存在"})
	}
}

// reopenSessionAs 以 actor 身份恢复一个已结束会话。返回空串 = 已下发恢复；"resuming" = 已有一次在途
// （幂等、不二次下发、不重复落审计）；其余为稳定拒绝码。auditExtra 追加在审计明细后。
func (a *App) reopenSessionAs(ctx context.Context, actor, sid, auditExtra string, mode wire.PermissionMode, checkedGeneration ...uint64) string {
	return a.reopenSessionAsWithDispatch(ctx, actor, sid, auditExtra, mode, nil, checkedGeneration...)
}

type resumeDispatch struct {
	runID        string
	runCancelCap bool
}

func (a *App) reopenSessionAsWithDispatch(ctx context.Context, actor, sid, auditExtra string, mode wire.PermissionMode, dispatched *resumeDispatch, checkedGeneration ...uint64) string {
	unlockLifecycle := a.lockSessionLifecycle(sid)
	defer unlockLifecycle()
	if !a.sessionAccessibleTo(actor, sid) {
		return "not_found"
	}
	a.noteUserTouchedSession(sid) // 恢复：用户接手了，结束行动后的收起不再碰它
	sess, ok := a.sessions.Get(sid)
	if !ok {
		return "not_found"
	}
	if code := a.permissionReopenBlock(sid, auditExtra); code != "" {
		return code
	}
	if sess.Purpose == wire.SessionPurposeAutomation && auditExtra != "bot_follow_up" {
		return "not_resumable"
	}
	if strings.HasPrefix(sess.Agent, "custom:") {
		if code := a.checkAgentLaunch(actor, sess.MachineID, sess.Agent, false, false); code == "shell_owner_only" || code == "shell_disabled" {
			return code
		}
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: sess.MachineID, SessionID: sid, Actor: actor, Result: "denied", Detail: "not-resumable"})
		return "not_resumable"
	}
	if !a.activeSessionExecutionAllowed(actor, sid, "session.resume") {
		return "execution_denied"
	}
	if sess.EndedAt == nil {
		if sess.Phase == wire.PhasePreparing && a.resumeInflight.active(sid) {
			return "resuming"
		}
		return "session_not_ended"
	}
	withExtra := func(detail string) string { return strings.TrimSpace(detail + " " + auditExtra) }
	var expected uint64
	if len(checkedGeneration) > 0 {
		expected = checkedGeneration[0]
	}
	if !sess.Resumable && expected == 0 {
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: sess.MachineID, SessionID: sid, Actor: actor, Result: "denied", Detail: withExtra("not-resumable")})
		return "not_resumable"
	}
	fctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	finalizeErr := a.finalizeAndConvergeEndedSessionLocked(fctx, sid, sess.Code, "", notifySessionOwner)
	cancel()
	if finalizeErr != nil {
		a.log.Warn("relay: 恢复会话前旧 lifecycle 尚未完整收敛，拒绝恢复",
			zap.String("session", sid), zap.Error(finalizeErr))
		return "lifecycle_converging"
	}
	if m, ok := a.registry.Get(sess.MachineID); !ok || !m.Online {
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: sess.MachineID, SessionID: sid, Actor: actor, Result: "denied", Detail: withExtra("machine-offline")})
		return "machine_offline"
	}
	policy, policyOK, policyErr := a.sessionWorkspacePolicy(actor, sess)
	if policyErr != nil || !policyOK {
		a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: sess.MachineID, SessionID: sid, Actor: actor,
			Result: "denied", Detail: withExtra("workspace-jail-unavailable")})
		return "workspace_jail_unavailable"
	}
	// 同 sid resume 在途去重：双击窗口内的重复请求幂等 202、**不二次下发** session.resume
	// （两把 `codex resume <同一 uuid>` 并发会孤儿泵字节；daemon 侧另有 p.mu 原子占位、web 侧按钮保持 disabled
	// 至 started/错误帧——三层互补）。不重复落审计（未产生新的下发动作）。标记由 session.started / session.error
	// 回流清，或超 resumeInflightTTL 惰性过期。
	if !a.resumeInflight.begin(sid) {
		return "resuming"
	}
	if !a.upgradeScheduler.reservePhaseDelivery(sess.MachineID) {
		a.resumeInflight.clear(sid)
		return "machine_upgrading"
	}
	defer a.releasePhaseDelivery(sess.MachineID)
	// 走 ACP 的 DSH：续接请求编号随会话记录持久化（relay 重启也认得），确认它的 session.started 才让会话回到运行。
	resumeRequestID, pendingOK, pendingErr := a.beginDSHResume(sess)
	if pendingErr != nil || !pendingOK {
		a.resumeInflight.clear(sid)
		if pendingErr != nil {
			return "internal"
		}
		return "resuming"
	}
	purpose := sess.Purpose
	if auditExtra == "bot_follow_up" {
		purpose = ""
	}
	prepared, reopened := a.sessions.Reopen(sid, !a.resumeEchoesRunID(sess.MachineID), purpose)
	if !reopened {
		a.resumeInflight.clear(sid)
		if resumeRequestID != "" {
			_, _ = a.sessions.ClearPendingResume(sid, resumeRequestID)
		}
		return "internal"
	}
	_ = a.publishCurrentPhase(sid)
	a.broadcastFleet()
	resumeRunID := prepared.RunID
	if prepared.PhaseLegacy {
		resumeRunID = "" // a legacy lifecycle never carries a runId (R1)
	}
	mode, resolve, chosen := a.resumePermission(sess, auditExtra, mode)
	resume := wire.SessionResume{SessionID: sid, RunID: resumeRunID, WorkspacePolicy: policy, RequestID: resumeRequestID, PermissionMode: mode, PermissionResolve: resolve, Purpose: purpose}
	if sess.DispatchedBySession != "" || sess.DispatchedByCredential != "" {
		resume.NativeTimers = a.nativeTimersFor(sess.MachineID)
	}
	if p, ok := installedOperation[ext.SessionAppProvider](a.plugins); ok {
		resume.AppMCP, resume.AppEnv, resume.AppMCPUnavailable = p.SessionApps(ctx, actor, sess.Kind)
	}
	f, err := wire.NewFrame(wire.TypeSessionResume, resume)
	if err == nil && auditExtra == "permission_switch" {
		f, err = a.prepareDSHFrame(ctx, actor, sess.MachineID, f)
	}
	if err != nil {
		_, _, _ = a.sessions.DoneDurable(sid, wire.DSRErrorStartFailed, sess.Resumable)
		_ = a.publishCurrentPhase(sid)
		a.resumeInflight.clear(sid) // 未下发成功：回滚标记，别压制后续对账/重试
		if resumeRequestID != "" {
			_, _ = a.sessions.ClearPendingResume(sid, resumeRequestID)
		}
		return "internal"
	}
	conn, err := a.hub.sendToDaemonCheckedConn(sess.MachineID, f, expected)
	if err != nil {
		_, _, _ = a.sessions.DoneDurable(sid, wire.DSRErrorStartFailed, sess.Resumable)
		_ = a.publishCurrentPhase(sid)
		a.resumeInflight.clear(sid)
		if resumeRequestID != "" {
			_, _ = a.sessions.ClearPendingResume(sid, resumeRequestID)
		}
		return sanitizeReasonCode(err.Error())
	}
	a.sessions.MarkLifecycleDispatched(sid, prepared.RunID, conn.admissionGen)
	a.notePermissionResume(sid, prepared.RunID, chosen)
	if dispatched != nil {
		*dispatched = resumeDispatch{runID: prepared.RunID, runCancelCap: conn.runCancelCap}
	}
	if conn.eventAckCap && resumeRunID != "" && (!isACPSession(sess) || auditExtra == "permission_switch") {
		a.resumeRuns.dispatch(prepared, conn, a.sessions.now())
	}
	a.reconcileContinuedTask(ctx, sess)
	a.broadcastFleet()
	switch auditExtra {
	case "upgrade-shutdown":
		a.stagedSessionUpgradeResumed(sid)
	case "permission_switch":
	default:
		a.stagedSessionResumed(sid) // 暂存里留着的不自动送，等用户定
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionResume, MachineID: sess.MachineID, SessionID: sid, Actor: actor, Result: "ok", Detail: withExtra("requested")})
	return ""
}

func (a *App) getAudit(c *gin.Context) {
	q, err := a.auditOwnerQuery(webActor(c), false)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "audit_unavailable"})
		return
	}
	q.MachineID, q.SessionID, q.Kind = c.Query("machineId"), c.Query("sessionId"), AuditKind(c.Query("kind"))
	if a.hasTeamPolicy() {
		q.ExactActor = c.Query("memberId")
	}
	q.Limit = min(max(num.AtoiDefault(c.Query("limit"), 200), 1), 1000)
	q.Offset = max(num.AtoiDefault(c.Query("offset"), 0), 0)
	w, ok := auditRequestWindow(c)
	if !ok {
		return
	}
	q.Since, q.Until = w.Since, w.Until
	if a.hasTeamPolicy() && c.Query(teamAuditGroupParam) == teamAuditRepeatGroup {
		a.teamPolicy().ListGroupedTeamAudit(c, q)
		return
	}
	entries, err := queryAuditChecked(a.audit, q)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "audit_unavailable"})
		return
	}
	if entries == nil {
		entries = []AuditEntry{} // 空集是 []，不是 null：网页按数组读
	}
	c.JSON(http.StatusOK, gin.H{"entries": entries})
}

// onboardRequest / onboardResponse：接入新机（签发 token + 给一键安装命令）。
// MachineID 可空：device flow 下机器身份由 daemon 设备授权入册时确认，前端不预先指定，
// relay 生成一个占位 ID（与 postEnroll 一致）。
type onboardRequest struct {
	MachineID  string   `json:"machineId"`
	Agents     []string `json:"agents"`
	Workspaces []string `json:"workspaces"`
}

type onboardResponse struct {
	MachineID  string `json:"machineId"`
	Token      string `json:"token"`
	Install    string `json:"install"`    // Linux/macOS 一键安装命令（基址来自 env，禁硬编码）
	InstallPS1 string `json:"installPs1"` // Windows 一键安装命令
	BaseURL    string `json:"baseUrl"`    // relay 对外基址（前端据此自行拼 OS 命令）
}

func (a *App) postOnboard(c *gin.Context) {
	var req onboardRequest
	// 允许空 body / 空 machineId（device flow 自分配）；只在 JSON 畸形时报错。
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求体格式错误"})
			return
		}
	}
	machineID := strings.TrimSpace(req.MachineID)
	if machineID == "" {
		machineID = "m_" + uuid.NewString()
	}
	actor := webActor(c)
	// 防夺取：不给他人已拥有的机器铸 token。
	if !a.guardMachineOwner(c, machineID, actor) {
		return
	}
	//  原 E1 首接机 step-up 门已摘除（同 enroll.go）：不可满足的
	// TOTP step-up 卡真实客户；step-up 重构为「操作密码」门改挂删机器 / 发起分享，首接机不再设二次鉴别门。
	// 但**委托短票（App）接入新机**属高敏（签发机器接入 token）→ 仅对 delegated 路径叠 step-up
	// 手机首次接入使用 stepUpTicketHeader 携带有效票据，允许用生物识别替代操作密码。网页首次接入沿用原授权入口。
	// 置于任何副作用（Issue token / 记账）之前，401 时零副作用可安全重放。
	if isDelegatedRequest(c) && !a.requireOpPassword(c, actor) {
		return
	}
	// 在签发机器令牌前检查新机接入策略。
	if !a.allowHTTP(c, ext.GateMachineEnroll, actor, machineID) {
		return
	}
	mt, issueErr := issueOwnedMachineToken(a.authn, machineID, actor,
		MachineScope{Agents: req.Agents, Workspaces: req.Workspaces})
	if issueErr != nil {
		a.log.Warn("kite-relay: onboard 原子签发接入凭证失败",
			zap.String("account", actor), zap.String("machine", machineID), zap.Error(issueErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "接入凭证暂时无法安全签发，请稍后重试"})
		return
	}
	a.logAudit(c, AuditEntry{Kind: AuditMachineEnroll, MachineID: mt.MachineID, Actor: actor, Target: mt.MachineID, Result: "ok"})
	a.observeJourney("device_authorized", actor, mt.MachineID, "", "", "completed", "")
	a.observeJourney("install_command", actor, mt.MachineID, "", "", "completed", "")
	// 首次接机授予 Pro 试用（best-effort）：token 已发、机器已入册，记账失败不回滚接机。
	a.firstEnrollHook(c.Request.Context(), actor)
	base := a.installBaseURL(c)
	c.JSON(http.StatusOK, onboardResponse{
		MachineID:  mt.MachineID,
		Token:      mt.Token,
		Install:    installSHCommand(base),
		InstallPS1: installPS1Command(base),
		BaseURL:    base,
	})
}

// installBaseURL 取 relay 对外基址：优先 env 配的 InstallBaseURL，回落请求 Host（同源代理可用）。
func (a *App) installBaseURL(c *gin.Context) string {
	if a.cfg.InstallBaseURL != "" {
		return a.cfg.InstallBaseURL
	}
	if b := requestBaseURL(c); b != "" {
		return b
	}
	return "<设置 KITE_RELAY_INSTALL_BASE_URL>"
}

// installSHCommand / installPS1Command 拼接接入新机的一键命令。
// 设备授权下命令**不带 token**（装好走设备授权弹浏览器 / 机器码），故不再 `-- --token`。
func installSHCommand(base string) string {
	return fmt.Sprintf("curl -fsSL %s/install | sh", base)
}

func installPS1Command(base string) string {
	// 用 powershell -Command 包裹：irm/iex 是 PowerShell cmdlet，直接粘到 cmd 会报
	// 「'irm' 不是内部或外部命令」。本形式从 cmd 或 PowerShell 粘贴都能跑；
	// 脚本内部检测非管理员会自动 UAC 提权（注册服务需管理员）。
	return fmt.Sprintf(`powershell -NoProfile -ExecutionPolicy Bypass -Command "irm %s/install.ps1 | iex"`, base)
}

// postRevoke 吊销机器接入 token（**轮换 / 临时禁用**语义）。
// 与 deleteMachine（永久移除）区分：revoke 后 daemon 下次重连被 401 → healAuth 清凭证 +
// 重走设备授权 **re-enroll 自愈**（恢复在线）。用于换 token、临时踢线，而非彻底删机器。
func (a *App) postRevoke(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	// 防越权：只有机器 owner（或无主机器）可吊销，不能吊销他人机器。
	if !a.guardMachineOwner(c, id, actor) {
		return
	}
	// 委托短票（App）吊销机器 token 叠 step-up 票据门（machines.admin destructive 面）。web 面
	// revoke 保持免门——它是自愈型轮换 / 临时禁（daemon 可重 enroll 回连），非删机器，二次门只挂删机 + 发起分享。
	// 仅对 delegated 路径叠门；置于 Revoke 副作用之前，401 时零副作用可安全重放。
	if isDelegatedRequest(c) && !a.requireOpPassword(c, actor) {
		return
	}
	// Serialize the credential commit with reliable session.started admission.  Once
	// revoke wins this lock, no already-received start can pass the active-scope check
	// and persist a running session after the durable revoke commit.
	unlockMachine := a.lockMachineLifecycle(id)
	defer unlockMachine()
	revoked, revokeErr := revokeMachineTokens(a.authn, id)
	if revokeErr != nil {
		a.log.Warn("kite-relay: 吊销机器凭证失败，保留连接与注册态",
			zap.String("machine", id), zap.Error(revokeErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "接入凭证暂时无法安全吊销，请稍后重试"})
		return
	}
	if revoked {
		// logAudit 自动补 source_ip/ua + delegated 来源标注（authMode/scopes， 判据4）；
		// 非委托（web）路径 authMode 空 → 不加标注，语义与原 a.audit.Log 一致（零回归）。
		a.logAudit(c, AuditEntry{Kind: AuditTokenRevoke, MachineID: id, Actor: actor})
		// 已在线的该机连接也踢下线（token 吊销立即生效）。
		a.registry.Disconnect(id)
		// 主动关闭当前 daemon WS：不等下次重连才 401，立即断开。
		a.hub.CloseDaemon(id)
		// 推机群视图（web 实时看到该机转离线）。
		a.broadcastFleet()
	}
	c.JSON(http.StatusOK, gin.H{"revoked": revoked})
}

// postRescanAgents 远程触发指定机器 daemon 重新探测本机 agent（
// POST /v1/machines/:id/rescan-agents）。背景：daemon 只在启动时 probeAgents 一次、之后永不更新——
// 用户装完新 agent 不必去客户机重启 daemon，从 web 触发即可：relay 下发 daemon.rescan-agents →
// daemon 重探 + 上报 agents-updated → relay 按 scope 重过滤 + 刷新机群视图。
//
//   - owner 守门（复用 guardMachineOwner）：跨租触发他人机器 = 越权，硬拦（AC-2）。
//   - 离线机：命令无处下发，明确回「机器离线」而非静默吞（AC-2）。
//   - 审计：谁 / 对哪台机 / 何时触发重探，可查可追责（AC-3）。
func (a *App) postRescanAgents(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, id, actor) {
		return // guard 内部已写 403（跨租触发在此被拒）
	}
	f, err := wire.NewFrame(wire.TypeRescanAgents, wire.RescanAgents{ScanID: uuid.NewString()})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "构建重探命令失败"})
		return
	}
	f.MachineID = id
	// 在线才下发；离线机 SendToDaemon 返 false → 明确告知，不假装已触发。
	if !a.hub.SendToDaemon(id, f) {
		c.JSON(http.StatusConflict, gin.H{"error": "机器离线，无法重新探测；请先在该机拉起接入程序"})
		return
	}
	a.audit.Log(AuditEntry{Kind: AuditAgentsRescan, MachineID: id, Actor: actor, Result: "dispatched"})
	c.JSON(http.StatusOK, gin.H{"dispatched": true})
}

// postAgentRunOptions 问某台机器上的某一家 CLI「你能选哪些模型 / 哪些思考深度」
// （POST /v1/machines/:id/agents/:agent/run-options）。
//
// 用户在束策略里点「刷新」时走这里：装了新版 CLI、换了模型之后当场重读，不必重启接入程序。
//
//   - owner 守门（复用 guardMachineOwner）：跨租探他人机器 = 越权。
//   - 离线机明确回「机器离线」，**绝不拿上一次的清单冒充此刻的事实**——那正是这个按钮要推翻的东西。
//   - 只回码不回文案：界面按码查自己的话（服务端没有账号语言这个概念）。
//   - 审计：这一趟会在用户机器上起一个真进程，落审计可查可追责。
func (a *App) postAgentRunOptions(c *gin.Context) {
	id := c.Param("id")
	agent := strings.TrimSpace(c.Param("agent"))
	actor := webActor(c)
	if !a.guardMachineOwner(c, id, actor) {
		return
	}
	if agent == "" {
		c.JSON(http.StatusBadRequest, gin.H{"code": "agent_required"})
		return
	}
	response, code, status := a.refreshAgentRunOptions(c.Request.Context(), id, agent, actor)
	if code != "" {
		c.JSON(status, gin.H{"code": code})
		return
	}
	body := gin.H{
		"status": response.Status, "code": response.Code,
		"models": response.Models, "efforts": response.Efforts,
	}
	if len(response.ModelEfforts) > 0 {
		body["modelEfforts"] = response.ModelEfforts
	}
	if len(response.ModelLabels) > 0 {
		body["modelLabels"] = response.ModelLabels
	}
	if options := publicModelOptions(response.ModelOptions); len(options) > 0 {
		body["modelOptions"] = options
	}
	c.JSON(http.StatusOK, body)
}

// refreshAgentRunOptions 是「重新读取可选项」的唯一实现：网页的 POST /v1/machines/:id/agents/:agent/run-options
// 与 MCP 工具 refresh_model_options 共用，守门、审计、落参数矩阵缓存都在这一处。
// 成功返回 (响应, "", 0)；失败返回 (零值, 稳定码, HTTP 状态)。
func (a *App) refreshAgentRunOptions(ctx context.Context, machineID, agent, actor string) (wire.AgentRunOptionsResponse, string, int) {
	if isDSHVendor(agent) {
		return a.refreshReadinessRunOptions(ctx, machineID, agent, actor)
	}
	response, err := a.requestAgentRunOptions(ctx, machineID, agent)
	switch {
	case errors.Is(err, errAgentRunOptionsOffline):
		return wire.AgentRunOptionsResponse{}, "machine_offline", http.StatusConflict
	case errors.Is(err, errAgentRunOptionsBusy):
		return wire.AgentRunOptionsResponse{}, "prober_busy", http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		// 超时不是「这家没有清单」，是「这一次没问成」。说清区别，界面才不会把它渲染成空下拉。
		return wire.AgentRunOptionsResponse{}, "probe_timeout", http.StatusGatewayTimeout
	case err != nil:
		if isDSHVendor(agent) {
			return wire.AgentRunOptionsResponse{}, sanitizeReasonCode(err.Error()), http.StatusBadGateway
		}
		return wire.AgentRunOptionsResponse{}, "probe_failed", http.StatusBadGateway
	}
	a.audit.Log(AuditEntry{Kind: AuditAgentsRescan, MachineID: machineID, Actor: actor})
	// 顺手把这一份留下来：领队拟计划时要知道这台机器上这一家
	// 还有哪些模型可换，而它没有任何工具能问。用户点的本来就是「去问一遍」，
	// 落一份是零新增成本。存不下只记一行 warn——这次刷新对用户仍然是成功的。
	if a.agentOptions != nil {
		if putErr := a.agentOptions.PutAgentRunOptions(ctx, agentRunOptionsSnapshot{
			MachineID: machineID, Agent: agent,
			Status: response.Status, Code: response.Code,
			Models: response.Models, Efforts: response.Efforts, ModelEfforts: response.ModelEfforts,
			ProbedAt: time.Now().UTC(),
		}); putErr != nil {
			a.log.Warn("relay: agent 参数矩阵落库失败，本次只回给界面")
		}
	}
	return labelAgentRunOptions(agent, response), "", 0
}

// postForceUpgrade 用户从 web 触发「立即升级」某机 daemon（POST /v1/machines/:id/upgrade）。
//
//   - owner 守门（复用 guardMachineOwner）：跨租触发他人机器 = 越权，硬拦（决策 #5）。
//   - 授权口径（决策 #5）：owner-scoped + 一次确认（web 侧弹窗）+ 落审计；TOTP step-up 已推迟，不上二次鉴别。
//   - 下发 DaemonUpgrade{Force:true} → daemon **跳过升级避让门**直落地 + 设计 B 同步强制清理会话（闭合孤儿）。
//   - 目标版本 = 该机自更新目标（targetVersionFor，当前全局 cfg.DaemonVersion）。未配 → 409、离线 → 409，
//     诚实拒绝不假装已触发。
//
// 诚实红线（G1）：强制升级会**结束该机活跃会话**（claude 不可 resume、上下文丢失）——web 侧须二次确认告知，
// daemon 侧走 C.5 短宽限预告 + D.3 诚实终态 done，不冒充「稍后恢复」。
func (a *App) postForceUpgrade(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, id, actor) {
		return // guard 内部已写 403（跨租触发在此被拒）
	}
	// {"resumeSessions": true}：更新完、机器重新连上后，把此刻在跑的交互会话按原会话恢复。
	// 不带 body 的旧调用照旧（只更新、不恢复）。
	var opts struct {
		ResumeSessions bool `json:"resumeSessions"`
	}
	if c.Request.ContentLength > 0 {
		if err := c.ShouldBindJSON(&opts); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
			return
		}
	}
	res := a.startMachineUpgrade(actor, id, opts.ResumeSessions, originFromGin(c), nil)
	if res.Code != 0 {
		if res.Err == "backoff" {
			c.JSON(res.Code, gin.H{"error": res.Err, "nextAt": res.NextAt})
			return
		}
		c.JSON(res.Code, gin.H{"error": res.Err})
		return
	}
	if res.Unknown {
		c.JSON(http.StatusOK, gin.H{"status": "result_unknown", "runId": res.RunID, "target": res.Target})
		return
	}
	c.JSON(http.StatusOK, gin.H{"dispatched": true, "target": res.Target, "resumeSessions": res.Planned})
}

// deleteMachine 永久移除一台机器（DELETE /v1/machines/:id）。
// 与 revoke（轮换）的核心区别：除吊销 token 外还打 removed 标记 + 删机器记录——daemon 下次重连
// 被 401 时 relay 据 IsRemovedToken 回 reason=removed，daemon 收到后**清凭证 + 停服不再自动 device
// flow**（不自己复活，根治「删了又自己 re-enroll 加回来」）。owner 守门同 revoke（跨租移除 = 越权，拒）。
//
// 注意：relay **卸不了本机 daemon 服务**（无下行卸载链路；零入站口 + 用户态服务只能本机命令卸）。
// 故响应带 uninstallHint，引导用户本机 `kite-daemon service uninstall`——诚实不假装能远程卸载。
func (a *App) deleteMachine(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, id, actor) {
		return // guard 内部已写 403（跨租移除在此被拒）
	}
	//  操作密码门：删机器是高危且不可逆动作 → 未在放行窗口内 → 401 op_password_required（前端
	// 弹设置/校验、通过后重发）。**在任何副作用之前**（吊销/删注册表/断连/清会话都在此后），401 时零副作用可安全重放。
	if !a.requireOpPassword(c, actor) {
		return
	}
	unlockMachine := a.lockMachineLifecycle(id)
	defer unlockMachine()
	if err := a.guardContainerMachineIdentity(c.Request.Context(), actor, id); err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	merged, err := a.machineMergedAway(c.Request.Context(), id)
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	if merged {
		writeMachineIdentityError(c, a.log, errMachineTargetNotFound)
		return
	}
	purgeArchives := strings.EqualFold(strings.TrimSpace(c.Query("purgeArchives")), "true")
	credentialRevoked := false
	_, archives, purgeGroups, purgeErr := a.purgeMachineDataWithCredentialLocked(c.Request.Context(), id, actor, purgeArchives,
		func() error {
			var removeErr error
			credentialRevoked, removeErr = removeMachineTokens(a.authn, id)
			return removeErr
		})
	if purgeErr != nil {
		a.log.Warn("kite-relay: 永久移机前安全收口失败，拒绝不可逆删除",
			zap.String("account", actor), zap.String("machine", id), zap.Error(purgeErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "会话结束信息或机器设置仍在安全落库，请稍后重试"})
		return
	}
	// 1) 凭证已由 purge 的 credential mutation 门 durable 吊销并打 removed；只有
	// 成功后才会走到这里。2) 删机群注册表记录（web 据 broadcastFleet 看到该机消失）。
	registryRemoved := a.registry.Remove(id)
	a.dropRemovedMachineTargets(id)
	a.upgradeScheduler.forget(id)
	// 「没有凭证可吊销」不等于「没有移除」。
	//
	// 历史遗留的僵尸机可能一行 token 都没有（凭证早被轮换清掉、或注册表行来自更早的实现），
	// 此时 removeMachineTokens 返回 false。原先直接拿它当「是否移除」：机器记录明明被删了，
	// 审计流水里却查不到这台机被谁移除过（不可追责），回执还说 removed=false，用户看到的是
	// 「移除成功但 removed=false」这种自相矛盾的回执。移除与否由**机器记录**说了算。
	removed := registryRemoved || credentialRevoked
	if removed {
		a.queueMachineOfflineRecovery(actor, id, true)
		a.observeJourney("machine_removed", actor, id, "", "", "completed", "user_removed")
		detail := ""
		if !credentialRevoked {
			detail = "no machine credential to revoke"
		}
		a.logAudit(c, AuditEntry{
			Kind: AuditMachineRemove, MachineID: id, Actor: actor, Target: id, Result: "ok", Detail: detail,
		})
	}
	// 3) 主动关闭当前 daemon WS（不等重连）。该连接随后重连会被 401(removed) 拒、daemon 停服。
	a.hub.CloseDaemon(id)
	// 剩余信息清除：级联删该机**活会话**（含事件）。token 已 Remove 吊销；
	a.closeMachineDebugTunnels(id, "machine_removed")
	a.announceFleetChange(actor, id)
	// 审计流水不删（append-only ≥180 天，与清残留正交）。**归档默认保留**（用户资产）——仅当显式
	// ?purgeArchives=true（前端确认框勾选「同时清除历史归档」）才连带删归档。
	// 4) 推机群视图（web 实时感知机器消失）。
	a.broadcastFleet()
	resp := gin.H{
		"removed": removed,
		// 归档处置回执（web 据此提示「已保留历史归档」/「已清除 N 条归档」）。
		"archivesPurged":           false,
		"archiveDeletionPreviewed": purgeArchives,
		"archivesAffected":         archives,
		// web 据此提示「本机服务仍在跑，如不再用请本机执行卸载」——relay 卸不了本机服务。
		"uninstallHint": "kite-daemon service uninstall",
	}
	// 清除卡：发起人自己那组给卡号，别的账号只给条数（各自在「等你决定」里确认）。
	others := 0
	for _, g := range purgeGroups {
		if g.Owner == actor {
			resp["archivePurge"] = gin.H{"decisionId": g.DecisionID, "archives": g.Archives, "expiresAt": g.ExpiresAt.UTC().Format(time.RFC3339)}
		} else {
			others += g.Archives
		}
	}
	if others > 0 {
		resp["archivesOtherAccounts"] = others
	}
	c.JSON(http.StatusOK, resp)
}

// patchMachine 改机器显示名+ 改可驱动 agent / 工作区 scope。
// owner 守门复用 guardMachineOwner（与 revoke 同款，非 owner 403）——**跨租改 scope 是严重越权，硬拦**。
// 请求体三字段都可选：present 才改（用指针区分「不传」与「传空数组=不限」）。
//   - displayName：改别名（独立于 hostname，daemon 重连不覆盖）。
//   - agents/workspaces：改 token scope（免重装放开 codex/opencode）——更新该机有效 token 的 scope，
//     原 token 不变（daemon 无需重 enroll），并就地按新 scope 重过滤可见 agents（不必等 daemon 重连）。
func (a *App) patchMachine(c *gin.Context) {
	id := c.Param("id")
	actor := webActor(c)
	if !a.guardMachineOwner(c, id, actor) {
		return // guard 内部已写 403（跨租 PATCH 在此被拒，含改 scope）
	}
	var req machineSettingsReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	res := a.applyMachineSettings(actor, id, req, originFromGin(c), nil)
	if res.Code != 0 {
		c.JSON(res.Code, gin.H{"error": res.Err})
		return
	}
	c.JSON(http.StatusOK, res.Resp)
}

// scopeDetail 拼 scope 改动审计摘要（agent / workspace 白名单，空=不限）。
func scopeDetail(s MachineScope) string {
	parts := []string{}
	if len(s.Agents) > 0 {
		parts = append(parts, "agents="+strings.Join(s.Agents, ","))
	} else {
		parts = append(parts, "agents=*")
	}
	if len(s.Workspaces) > 0 {
		parts = append(parts, "ws="+strings.Join(s.Workspaces, ","))
	}
	// defaultAgent 改动也记进审计（可观测性缺口修复： 排查时发现 defaultAgent
	// 改动无审计可回溯）；空=未设默认，不记，避免噪声。
	if da := strings.TrimSpace(s.DefaultAgent); da != "" {
		parts = append(parts, "defaultAgent="+da)
	}
	if len(s.AgentOrder) > 0 {
		parts = append(parts, "agentOrder="+strings.Join(s.AgentOrder, ","))
	}
	// agentPermissions 改动同记审计（可回溯「谁给该机配了默认权限档」）；空=未配，不记避免噪声。
	// 键序排序保审计串确定（map 遍历无序）。
	if len(s.AgentPermissions) > 0 {
		keys := make([]string, 0, len(s.AgentPermissions))
		for k := range s.AgentPermissions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, k := range keys {
			pairs = append(pairs, k+":"+s.AgentPermissions[k])
		}
		parts = append(parts, "agentPerms="+strings.Join(pairs, ","))
	}
	return strings.Join(parts, " ")
}

// agentPermissionValueMax 是单条权限档值的长度上限（档位本是短枚举串，限长防 scope JSON 膨胀）。
const agentPermissionValueMax = 64

// sanitizeAgentOrder 只接受产品支持全集中的 agent，并归一到实例名；重复项保留首个位置。
// 展示排序虽不授予权限，仍限制输入，避免把任意大数组塞进 token scope JSON。
func sanitizeAgentOrder(in []string) ([]string, error) {
	if len(in) > len(wire.SupportedVendors)+wire.CustomAgentLimit {
		return nil, errors.New(agenttext.T(agenttext.ZH, "custom_agent.order_limit", nil))
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	customCount, registeredCount := 0, 0
	for _, raw := range in {
		if id, custom := strings.CutPrefix(raw, "custom:"); custom {
			customCount++
			if customCount > wire.CustomAgentLimit || !wire.ValidCustomAgentID(id) {
				return nil, errors.New(agenttext.T(agenttext.ZH, "custom_agent.order_invalid", nil))
			}
			if !seen[raw] {
				seen[raw] = true
				out = append(out, raw)
			}
			continue
		}
		registeredCount++
		if registeredCount > len(wire.SupportedVendors) {
			return nil, errors.New(agenttext.T(agenttext.ZH, "custom_agent.order_limit", nil))
		}
		spec, ok := wire.VendorSpecByName(raw)
		if !ok {
			return nil, fmt.Errorf("agentOrder 含未知 agent %q", strings.TrimSpace(raw))
		}
		if !seen[spec.Name] {
			seen[spec.Name] = true
			out = append(out, spec.Name)
		}
	}
	return out, nil
}

// sanitizeAgentPermissions 是「各 agent 默认权限档」入库前卫生：键限 wire.SupportedVendors 登记的
// vendor（别名归一到实例名），值去空白 + 限长；未知 vendor/mode 明确拒绝，防未来枚举或拼写错误
// 静默折叠到更宽权限。default/空值不入库（表示原生默认）。
func sanitizeAgentPermissions(in map[string]string, reported []AgentInfo) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for k, v := range in {
		spec, ok := wire.VendorSpecByName(strings.ToLower(strings.TrimSpace(k)))
		if !ok {
			return nil, fmt.Errorf("未知 agent %q", k)
		}
		v = strings.TrimSpace(v)
		if v == "" || v == "default" {
			continue
		}
		if len(v) > agentPermissionValueMax || !agentPermissionModeAllowed(spec.Vendor, v, reported) {
			return nil, fmt.Errorf("agent %s 不支持权限档 %q", spec.Name, v)
		}
		out[spec.Name] = v
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func agentPermissionModeAllowed(vendor, mode string, reported []AgentInfo) bool {
	if slices.Contains(wire.PermissionModeUniversal, mode) {
		return true
	}
	for _, info := range reported {
		if info.Vendor == vendor && info.Caps != nil && info.Caps.PermissionModes != nil {
			return slices.Contains(info.Caps.PermissionModes, mode)
		}
	}
	return slices.Contains(wire.PermissionModeVocabulary(vendor), mode)
}

// postBlob 暂存一张 composer 截图 / 大文件附件，返回 dataRef（大图 / 大文件走引用，避免 WS 帧过大）。
//
// 类型白名单 + digest 证据：?kind 区分上传类型——kind=image（默认，composer 截图）走 image/*
// 白名单，非图片 415；kind=file（web 大文件附件 / 文件中转回退）按设计不限类型（沙箱在 daemon、靠大小 + digest +
// 审计组合）。server 端算 sha256 随 ref 回（完整性证据；term.attach 的权威 digest 由 web 在帧里另带，daemon 校）。
func (a *App) postBlob(c *gin.Context) {
	c.JSON(http.StatusGone, gin.H{"error": "file_transfer_unavailable"})
}

// getBlob 取回暂存附件（daemon 经出站 HTTPS 拉取喂给 agent）。
//
// 此端点无 account JWT（daemon 非浏览器），故 owner 校验走 daemon 出站携带的 **per-machine
// token**：Authorization: Bearer <machine-token> → Verify
// → OwnerOf(machineID) 解出取回方 owner，与 blob 上传者 owner 比对，非本人 → 404（不暴露存在性）。
//
// dev 逃生：上传者 owner=="" / "web"（未配 account JWT 本地态）不绑、放行任意取回，避免本地拉不起来。
func (a *App) getBlob(c *gin.Context) {
	mime, data, uploader, ok := a.blobs.Get(c.Param("ref"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "附件不存在或已过期"})
		return
	}
	allowed, ownerErr := a.blobFetchAllowed(c, uploader)
	if ownerErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "附件归属校验暂不可用，请稍后重试"})
		return
	}
	if !allowed {
		// 非上传者 owner 取回 → 404（与跨租 replay 同口径，不暴露 ref 存在性）。
		a.log.Warn("relay: 拒绝跨租取回他人附件", zap.String("ref", c.Param("ref")), zap.String("uploader", uploader))
		c.JSON(http.StatusNotFound, gin.H{"error": "附件不存在或已过期"})
		return
	}
	c.Data(http.StatusOK, mime, data)
}

// blobFetchAllowed 判断本次 getBlob 取回方是否有权取该 blob（owner == 上传者 owner）。
//   - 上传者 owner 为空（dev 逃生上传）→ 放行（保留本地逃生）；
//   - 取回方带有效 machine token 且其 OwnerOf == 上传者 → 放行；
//   - 其余（无 token / token 机器无主 / owner 不符）→ 拒。
func (a *App) blobFetchAllowed(c *gin.Context, uploader string) (bool, error) {
	if isDevEscapeActor(uploader) {
		return true, nil // dev 逃生上传的 blob 不做归属校验
	}
	// token 不落 URL：daemon 取 blob 只认 Authorization: Bearer（非浏览器、能设 header），弃 ?token= query。
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		// 含 ErrAuthUnavailable（后端故障）：此处返 bool、无法表达「稍后重试」，保守不放行即可——
		// 调用方只是拒绝一次 blob 取回（daemon 会重试），**不会**触发 daemon 清凭证，无事故风险。
		if errors.Is(err, ErrAuthUnavailable) {
			return false, err
		}
		return false, nil
	}
	fetcher, ok, err := lookupMachineOwner(a.authn, mt.MachineID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil // 取回机器无主：解不出 owner，不放行有主 blob
	}
	return fetcher == uploader, nil
}

// postToolBlob 暂存一段大工具结果全文，返回 dataRef。
//
// 由 daemon 经出站 HTTPS POST（无 account 身份，凭 per-machine token 鉴权）：Verify token → 解出
// 该机 owner（OwnerOf）→ blob owner 绑定到该 owner。web 经 GET /v1/tool-blobs/:ref 拉时校
// 「web actor == blob owner」（同图片 blob 的跨租守门）。token 无效 / 无主 → 401（不暂存无主 blob）。
//
// dev 逃生：未配 account（OwnerOf 解不出但 token 有效）时 owner="" → blob 不绑、web dev 逃生可任意拉。
func (a *App) postToolBlob(c *gin.Context) {
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		// 校验后端故障 → 503 可重试，不冒充「token 无效」（同 ws_daemon，见 ErrAuthUnavailable）。
		if errors.Is(err, ErrAuthUnavailable) {
			c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "接入校验暂不可用，请稍后重试"})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	mime := c.GetHeader("Content-Type")
	if mime == "" {
		mime = "text/plain; charset=utf-8"
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxBlobBytes)
	data, err := io.ReadAll(body)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "工具结果过大"})
		return
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, mt.MachineID)
	if ownerErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "机器归属校验暂不可用，请稍后重试"})
		return
	}
	// 滑动窗口字节配额（与图片 blob 同闸）：防大输出 4MB×N 打满 relay 内存。
	// 按机器维度计（无主用 machineID 兜底，避免空 actor 把所有机器算一桶）。
	actor := owner
	if actor == "" {
		actor = "machine:" + mt.MachineID
	}
	if a.blobByteWindow != nil {
		if ok, retry := a.blobByteWindow.add(actor, int64(len(data))); !ok {
			writeTooMany(c, retry)
			return
		}
	}
	ref := a.blobs.Put(mime, data, owner)
	c.JSON(http.StatusOK, gin.H{"dataRef": ref, "mime": mime})
}

// getToolBlob 取回大工具结果全文：web 经 account 身份按需拉。
// owner 守门——只放行「web actor == blob 上传机器的 owner」，非本人 → 404（不暴露 ref 存在性，
// 与跨租 replay 同口径）。dev 逃生上传（owner=""）放行任意取。
func (a *App) getToolBlob(c *gin.Context) {
	mime, data, owner, ok := a.blobs.Get(c.Param("ref"))
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "工具结果不存在或已过期"})
		return
	}
	actor := webActor(c)
	if !isDevEscapeActor(owner) && !isDevEscapeActor(actor) && actor != owner {
		a.log.Warn("relay: 拒绝跨租取回他人工具结果", zap.String("ref", c.Param("ref")),
			zap.String("owner", owner), zap.String("actor", actor))
		c.JSON(http.StatusNotFound, gin.H{"error": "工具结果不存在或已过期"})
		return
	}
	c.Data(http.StatusOK, mime, data)
}

// cors 是 web 跨域中间件：仅放行配置白名单（红线：不反射任意 Origin）。
func (a *App) cors() gin.HandlerFunc {
	allowed := make(map[string]bool, len(a.cfg.WebOrigins))
	for _, o := range a.cfg.WebOrigins {
		allowed[o] = true
	}
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		permit := origin != "" && (allowed[origin] || a.cfg.DevAllowAnyOrigin)
		if permit {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Vary", "Origin")
			c.Header("Access-Control-Allow-Credentials", "true")
			c.Header("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Kite-User, X-Kite-Voice-Lease")
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
