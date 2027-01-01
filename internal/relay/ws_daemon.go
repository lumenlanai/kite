package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/num"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const teamCodeMemberDevicesDisabled = ext.TeamCodeMemberDevicesDisabled

func (a *App) helloAckUnavailableTools() []string {
	var unavailable []string
	for _, name := range append(slices.Clone(commonDescriptionNames()), pluginOnlyToolNames()...) {
		if a.pluginToolUnavailable(name) {
			unavailable = append(unavailable, name)
		}
	}
	slices.Sort(unavailable)
	return slices.Compact(unavailable)
}

// authUnavailableRetryAfterSecs 是校验后端不可用时给 daemon 的 Retry-After（秒）。取小值：故障多为
// 瞬时（DB 抖动），daemon 自身退避已有阶梯，这里只做提示、不喧宾夺主。
const authUnavailableRetryAfterSecs = 5

// daemonUpgrader：daemon 不是浏览器，无 Origin 校验需求（鉴权靠 per-machine token）。
// EnableCompression 在 main 启动时按 cfg.WSCompression 置：协商 permessage-deflate、
// 压 daemon↔relay 终端镜像双向流量（daemon 拨号器同开）。
var daemonUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin:     func(*http.Request) bool { return true },
}

type daemonAdmission struct {
	identity     MachineToken
	decision     belowMinAdmission
	offlineSince time.Time
	prev         *wsConn
	wasOffline   bool
}

func (a *App) admitDaemon(ctx context.Context, conn *wsConn, hello wire.Hello, mt MachineToken, token, machineID string, reported []AgentInfo) (daemonAdmission, bool) {
	gate := a.hub.daemonIngressLock(machineID)
	if hook := admissionGateWaitHook; hook != nil {
		hook(machineID)
	}
	if !gate.lockWithin(daemonAdmissionGateWait) {
		a.log.Warn("daemon 接入等待上一条连接的在途处理超时，拒绝本次接入", zap.String("machine", machineID))
		a.metrics.daemonConnClosed.WithLabelValues(daemonCloseAdmissionBusy).Inc()
		conn.close()
		return daemonAdmission{}, false
	}
	a.identityMu.Lock()
	release := func() {
		a.identityMu.Unlock()
		gate.Unlock()
	}
	current, verifyErr := a.authn.Verify(token)
	if verifyErr != nil || current.MachineID != mt.MachineID || current.Owner != mt.Owner {
		release()
		a.log.Warn("daemon admission authority changed or unavailable", zap.String("machine", machineID), zap.Error(verifyErr))
		conn.close()
		return daemonAdmission{}, false
	}
	if a.agentAuth != nil && a.agentAuth.db != nil {
		exists, retired, err := a.machineExistenceCA1(ctx, machineID)
		// Legacy ownerless bootstrap credentials can predate the machine row.
		if err != nil || retired || (!exists && current.Owner != "") {
			release()
			a.log.Warn("daemon admission machine unavailable or retired", zap.String("machine", machineID), zap.Error(err))
			conn.close()
			return daemonAdmission{}, false
		}
	}
	if a.hasTeamPolicy() && current.Owner != "" {
		computer, err := a.teamPolicy().TeamMemberComputerMachine(ctx, machineID)
		if err == nil && computer {
			allowed, checkErr := a.teamPolicy().TeamComputerEnrollEnabled(ctx, current.Owner)
			if checkErr != nil {
				err = checkErr
			} else if !allowed {
				err = errors.New(teamCodeMemberDevicesDisabled)
			}
		}
		if err != nil {
			release()
			a.log.Warn("team computer admission refused", zap.String("machine", machineID), zap.String("reason", redact.SafeRequestError(err)))
			conn.close()
			return daemonAdmission{}, false
		}
	}
	mt = current
	decision := a.belowMinDecision(machineID, hello)
	restricted, priorRestricted := a.replaceRestrictedDaemon(machineID, conn, decision.restricted)
	if decision.restricted {
		// I6: a restricted connection replaces this machine's normal connection
		// exactly like a normal admission would, so nothing is routed to it any more.
		priorLive := a.retireLiveDaemonLocked(machineID)
		release()
		if priorRestricted != nil {
			priorRestricted.close()
		}
		if priorLive != nil {
			priorLive.close()
		}
		a.serveRestrictedDaemon(machineID, restricted, hello, decision)
		return daemonAdmission{}, false
	}
	a.noteAgentInstallReport(machineID, reported)
	conn.botRunCap = wire.HasCap(hello.Caps, wire.CapBotRunV1)
	conn.watchCap = wire.HasCap(hello.Caps, wire.CapWatchV1)
	if conn.watchCap {
		conn.watchShells = append([]string(nil), hello.WatchShells...)
	}
	offlineSince, prev, wasOffline := a.publishDaemonAdmissionLocked(machineID, conn, hello.Hostname, hello.Workspace, reported, mt.Scope)
	a.registry.SetLegacyData(machineID, hello.LegacyData)
	a.registry.SetFileTreeWatch(machineID, wire.HasCap(hello.Caps, wire.CapFileTreeWatch))
	a.registry.ClearBelowMin(machineID)
	release()
	if priorRestricted != nil {
		priorRestricted.close()
	}
	return daemonAdmission{identity: mt, decision: decision, offlineSince: offlineSince, prev: prev, wasOffline: wasOffline}, true
}

// handleDaemonConnect 是 daemon **出站**接入的 WS 端点（[D5]：daemon 主动拨入，relay 不反连）。
//
//	GET /v1/daemon/connect   Authorization: Bearer <per-machine-token>（或 ?token=）
//
// 鉴权失败直接拒（KITE-AC-F5-01）；通过后等 hello 帧注册机器在线。
func (a *App) handleDaemonConnect(c *gin.Context) {
	// token 不落 URL：只认 Authorization: Bearer（daemon 非浏览器、能设 header），弃 ?token= query 兜底
	// （query token 会落 nginx access log）。AC-15：GET /v1/daemon/connect?token=xxx → token 空 → Verify 失败 → 401。
	ip := c.ClientIP()
	exempt := a.containerEgressIP(ip)
	// 失败锁定：防按 IP 暴力枚举 token。
	// 桶命名空间与 web 面隔离（daemonLockoutKey）：daemon 与浏览器几乎必然共用同一出口 IP
	// （用户在自己电脑上跑接入程序、同时用浏览器看控制台）。共用一个桶意味着 daemon 一次 token 轮换
	// 失效就能把用户的网页一起锁死 15 分钟，两件毫不相干的事互相拖累。
	if !exempt {
		if locked, retry := a.authLockout.Locked(daemonLockoutKey(ip)); locked {
			c.Header("Retry-After", strconv.Itoa(num.RetryAfterSecs(retry)))
			c.JSON(http.StatusLocked, wire.AuthReject{Error: "尝试过多，已临时锁定", Reason: wire.ReasonRotate})
			return
		}
	}
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		// 校验后端不可用（DB 抖 / 密文解不开）→ **503 可重试**，绝不回 401（2026-07-17 dev-pc-01
		// 事故：一次瞬时 DB 故障被当成「token 无效」回 401 → daemon 清凭证 → 无 refresh → 等人点
		// 授权 → 凌晨无人 → 机器永久搁浅；而其 token 在库里始终 revoked=0）。这里既不计失败锁定
		// （不是凭证错，计了等于拿故障惩罚无辜 IP），也不碰 daemon 凭证——它退避重连即可自愈。
		if errors.Is(err, ErrAuthUnavailable) {
			c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
			c.JSON(http.StatusServiceUnavailable, wire.AuthReject{
				Error:  "接入校验暂不可用，请稍后重试",
				Reason: wire.ReasonUnavailable,
			})
			return
		}
		// 升级前拒绝，返回 401（KITE-AC-F5-01：无效 token 无法注册）。
		// 区分原因：token 属**永久移除**的机器 → reason=removed，
		// daemon 据此停服不再自动 re-enroll；否则默认 rotate（轮换/失效），daemon 重走设备授权自愈。
		reason := wire.ReasonRotate
		if checked, ok := a.authn.(ext.IdentityRejectReasonProvider); ok {
			var reasonErr error
			reason, reasonErr = checked.IdentityRejectReason(token)
			if reasonErr != nil {
				c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
				c.JSON(http.StatusServiceUnavailable, wire.AuthReject{Error: "接入校验暂不可用，请稍后重试", Reason: wire.ReasonUnavailable})
				return
			}
		} else if a.authn.IsRemovedToken(token) {
			reason = wire.ReasonRemoved
		}
		// 非空 token 校验失败才计失败锁定（空 token = 误连/探活，不计，避免噪音放大锁定）。
		if !exempt && strings.TrimSpace(token) != "" {
			a.authLockout.Fail(daemonLockoutKey(ip))
		}
		c.JSON(http.StatusUnauthorized, wire.AuthReject{Error: "无效或已吊销的接入 token", Reason: reason})
		return
	}
	if !exempt {
		a.authLockout.Reset(daemonLockoutKey(ip))
	}

	ws, err := daemonUpgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		a.log.Debug("daemon ws 升级失败", zap.Error(err))
		return
	}
	conn := newWSConn(ws, a.log)
	a.attachInputDropNotice(conn) // 连接关闭时输入槽里没写出的部分作废，只告诉发起的那个网页
	if a.cfg.WSCompression {
		enableWSCompression(ws) // permessage-deflate 协商成才生效（daemon 拨号器同开）；压 daemon↔relay 双向
	}
	// hello 在 prepareRead 之前读（hello 是 JSON、不超 4MB）；读到后据 caps 决定是否启用二进制子流 + 放宽读上限。
	conn.prepareRead()

	// 读首帧 hello，确认机器标识与 scope。
	hello, ok := a.readHello(conn, mt)
	if !ok {
		conn.close()
		return
	}
	inboxHelloAt := time.Now()
	// Refuse reliable-capable daemons while a configured durable inbox is not ready.
	// Silently omitting the ACK capability would make the daemon enter legacy mode and
	// delete its disk event after a socket write.  Closing before hub/registry publication
	// and before any OK hello.ack keeps the outbox intact until hydration recovers.  Old
	// daemons that do not declare this capability retain the compatibility path below.
	if wire.HasCap(hello.Caps, wire.CapDaemonEventAck) &&
		a.terminalInbox != nil && a.terminalInbox.Durable() && !a.terminalInboxReady {
		a.log.Error("relay: durable terminal inbox 未就绪，拒绝 reliable daemon 接入且不发送 OK hello.ack",
			zap.String("machine", mt.MachineID))
		conn.close()
		return
	}
	// 二进制 PTY 子流协商：daemon 在 hello.Caps 声明 term.binary 即启用——该机的 PTY
	// 字节上行/下行走 websocket.BinaryMessage 子流（去 base64 / 绕 4MB 顶撞）。未声明（旧 daemon / 未开
	// KITE_DAEMON_TERM_BINARY）→ 维持 base64 over JSON（零回归）。启用后放宽读上限接二进制大块突发。
	if wire.HasCap(hello.Caps, wire.CapTermBinary) {
		conn.termBinary = true
		conn.prepareRead() // termBinary 已 true → 读上限放宽到 ptyBinaryReadLimit
		a.log.Info("daemon 启用二进制 PTY 子流", zap.String("machine", mt.MachineID))
	}
	// 调试隧道能力：旧 daemon 不声明 → 开隧道的请求得到结构化拒绝（界面说这台机器的
	// 云鸢版本还不支持），既有 PTY / 文件 / 行动链路一律不受影响。
	conn.debugTunnelCap = wire.HasCap(hello.Caps, wire.CapDebugTunnel)
	conn.debugPortsCap = wire.HasCap(hello.Caps, wire.CapDebugPorts)
	conn.mcpServicesCap = wire.HasCap(hello.Caps, wire.CapMCPServicesV1)
	conn.conversationToolsCap = wire.HasCap(hello.Caps, wire.CapConversationToolsV1)
	conn.mcpEgressCap = wire.HasCap(hello.Caps, wire.CapMCPEgress)
	conn.recordAddonHost(hello)
	conn.cachePutTaggingCap = wire.HasCap(hello.Caps, wire.CapCachePutTagging)
	conn.termComposeCap = wire.HasCap(hello.Caps, wire.CapTermCompose)
	conn.memberEventsCap = wire.HasCap(hello.Caps, wire.CapMemberEventsV1)
	conn.termDeliverCap = wire.HasCap(hello.Caps, wire.CapTermDeliverV2)
	conn.termDeliverGuardCap = wire.HasCap(hello.Caps, wire.CapTermDeliverGuardV1)
	conn.termDeliverJoinCap = wire.HasCap(hello.Caps, wire.CapTermDeliverJoinV1)
	conn.termDeliverNativeQueueCap = wire.HasCap(hello.Caps, wire.CapTermDeliverNativeQueueV1)
	conn.convTurnReplayCap = wire.HasCap(hello.Caps, wire.CapConvTurnReplayV1)
	conn.termQueueWithdrawCap = wire.HasCap(hello.Caps, wire.CapTermQueueWithdrawV1)
	conn.codexAppServerCap = wire.HasCap(hello.Caps, wire.CapCodexAppServerV1)
	conn.claudeForceEscCap = wire.HasCap(hello.Caps, wire.CapClaudeForceEscV1)
	conn.termDeliverCommandCap = wire.HasCap(hello.Caps, wire.CapTermDeliverCommandV1)
	conn.termDeliverShellCap = wire.HasCap(hello.Caps, wire.CapTermDeliverShellV1)
	conn.initialDeliveryCap = wire.HasCap(hello.Caps, wire.CapInitialDelivery)
	conn.termSubmitCap = wire.HasCap(hello.Caps, wire.CapTermSubmitV1)
	conn.convPageSelfCap = wire.HasCap(hello.Caps, wire.CapConvPageV1)
	conn.convStoreCap = a.convStoreEnabled() && wire.HasCap(hello.Caps, wire.CapConvStoreV1)
	conn.convStoreOwner = strings.TrimSpace(mt.Owner)
	conn.termPasteCap = wire.HasCap(hello.Caps, wire.CapTermInputPasteV1)
	conn.termInputReceiptCap = wire.HasCap(hello.Caps, wire.CapTermInputReceiptV1)
	conn.termMenuResultCap = wire.HasCap(hello.Caps, wire.CapTermMenuResultV1)
	conn.menuApprovalCap = wire.HasCap(hello.Caps, wire.CapMenuApprovalV1)
	conn.convAnswerCap = wire.HasCap(hello.Caps, wire.CapConvAnswerV1)
	conn.convAnswerForwardCap = wire.HasCap(hello.Caps, wire.CapConvAnswerForwardV1)
	conn.convSubtaskCap = wire.HasCap(hello.Caps, wire.CapConvSubtaskV1)
	conn.sessionShellsCap = wire.HasCap(hello.Caps, wire.CapSessionShellsV1)
	conn.convSubtaskProcessCap = wire.HasCap(hello.Caps, wire.CapConvSubtaskProcessV1)
	conn.sessionResumeCheckCap = wire.HasCap(hello.Caps, wire.CapSessionResumeCheckV1)
	conn.ttyEffortCap = wire.HasCap(hello.Caps, wire.CapTTYEffortV1)
	conn.ttyModelCap = wire.HasCap(hello.Caps, wire.CapTTYModelV1)
	conn.modelKeyCap = wire.HasCap(hello.Caps, wire.CapModelKeyV1)
	conn.agentACPCap = wire.HasCap(hello.Caps, wire.CapAgentACPV1)
	conn.acpModelCap = wire.HasCap(hello.Caps, wire.CapACPModelV1)
	conn.dshACPCap = wire.HasCap(hello.Caps, wire.CapAgentDSHACP)
	conn.daemonOwner = mt.Owner
	conn.containerMode = wire.HasCap(hello.Caps, wire.CapContainerMode)
	conn.teamChannelCap = wire.HasCap(hello.Caps, wire.CapTeamChannelV1)
	conn.agentKeySealed = wire.HasCap(hello.Caps, wire.CapAgentKeySealed)
	conn.agentKeyV2 = wire.HasCap(hello.Caps, wire.CapAgentKeyInjectV2)
	conn.agentKeyCap = conn.agentKeyV2 || wire.HasCap(hello.Caps, wire.CapAgentKeyInjectV1)
	conn.opencodeEffortCap = wire.HasCap(hello.Caps, wire.CapOpencodeEffortV1)
	conn.switchModelCap = wire.HasCap(hello.Caps, wire.CapSessionSwitchModel)
	conn.acpSwitchCap = wire.HasCap(hello.Caps, wire.CapACPSessionSwitch)
	conn.opencodeSwitchCap = wire.HasCap(hello.Caps, wire.CapOpenCodeSwitchModel)
	conn.endActionToolCap = wire.HasCap(hello.Caps, wire.CapEndActionTool)
	conn.restartReceiptsCap = wire.HasCap(hello.Caps, wire.CapDaemonRestartReceipts) && a.restartReceipts.Durable()
	conn.restartPlanCap = wire.HasCap(hello.Caps, wire.CapDaemonRestartPlan) && conn.restartReceiptsCap
	conn.releaseJobCap = wire.HasCap(hello.Caps, wire.CapReleaseJobV1)
	// 密钥交付（汇流 KY）：daemon 声明了、且本 relay 开着这项能力，才算协商成功并在 hello.ack 里回显。
	conn.secretDeliveryCap = a.secretDeliveryAvailable && wire.HasCap(hello.Caps, wire.CapSecretDelivery)
	conn.secretEligibleCap = wire.HasCap(hello.Caps, wire.CapSecretEligible)
	conn.sessionResumeModeCap = wire.HasCap(hello.Caps, wire.CapSessionResumeModeV1)
	conn.sessionResumeModeV2Cap = wire.HasCap(hello.Caps, wire.CapSessionResumeModeV2)
	conn.runCancelCap = wire.HasCap(hello.Caps, wire.CapSessionRunCancelV1)
	conn.secretFieldsCap = conn.secretDeliveryCap && wire.HasCap(hello.Caps, wire.CapSecretFields)
	conn.secretValueFormatCap = conn.secretDeliveryCap && wire.HasCap(hello.Caps, wire.CapSecretValueFormat)
	// 智能体额度能力：旧 daemon 不声明则 relay 不下发未知帧，直接回
	// upgrade_required；在线/离线/旧版本三态由此诚实可分。
	conn.quotaCap = wire.HasCap(hello.Caps, wire.CapAgentQuota)
	// 定时问候能力：该动作会消耗真实 provider 请求，只向明确声明支持、
	// 能执行固定安全 argv 的新 daemon 下发。旧 daemon 保持零行为变化。
	conn.sayHiCap = wire.HasCap(hello.Caps, wire.CapAgentSayHi)
	// canonical workspace jail is a security promise, not a best-effort feature flag. Relay records
	// it per live connection and gates every restricted command before enqueueing.
	conn.smallAttachmentCap = wire.HasCap(hello.Caps, wire.CapSmallAttachmentV1)
	conn.workspaceJailCap = wire.HasCap(hello.Caps, wire.CapWorkspaceJailV1)
	conn.actionWorkdirCap = wire.HasCap(hello.Caps, wire.CapActionWorkdirV1)
	conn.agentInstallCap = wire.HasCap(hello.Caps, wire.CapAgentSelfInstallV1)
	if wire.HasCap(hello.Caps, wire.CapCustomAgentsV1) {
		conn.customAgentsRev = hello.CustomAgentsRev
	}
	conn.agentRuntimeCap = wire.HasCap(hello.Caps, wire.CapAgentRuntimeV1)
	conn.agentInstallV2Cap = wire.HasCap(hello.Caps, wire.CapAgentInstallV2)
	// Windows shell 形态选择必须显式协商。旧 daemon 会忽略 shellProfile，若直接下发会把用户选择的
	// PowerShell 静默开成 CMD，因此 relay 记录能力并在 web 命令路由前诚实拒绝旧版本。
	conn.remoteShellV2Cap = wire.HasCap(hello.Caps, wire.CapRemoteShellV2)
	conn.shellProfilesCap = wire.HasCap(hello.Caps, wire.CapShellProfilesV1)
	// ACK 能力是数据安全承诺，不是普通功能探测：必须 daemon 主动声明且 relay 使用
	// durable(MySQL) inbox。无 DSN 的内存 fallback 绝不置位/宣告，避免 ACK 后重启丢事件。
	conn.eventAckCap = a.terminalInboxReady && terminalEventAckNegotiated(hello.Caps, a.terminalInbox)

	conn.heartbeatWake = make(chan struct{}, 1)
	conn.upgradeProgress.Store(&upgradeProgress{InProgress: hello.UpgradeInProgress, RunID: hello.UpgradeRunID})
	conn.upgradeStateInHeartbeatCap = wire.HasCap(hello.Caps, wire.CapUpgradeStateInHeartbeat)
	conn.upgradeVersion, conn.upgradeBuildID = hello.Version, daemonBuildID(hello)
	machineID := mt.MachineID
	// Audit recovery must never gate machine connectivity, including lock acquisition.
	conn.restartReconciling = conn.restartPlanCap
	conn.restartStartedAt = hello.StartedAt
	conn.replaceRestartProof(wire.DaemonRestartOutbox{RestartOutboxKnown: hello.RestartOutboxKnown, RestartOutboxPending: hello.RestartOutboxPending, RestartAttemptKnown: hello.RestartAttemptKnown, RestartAttempt: hello.RestartAttempt})
	if !conn.setRestartRemoteSnapshot(hello.ActiveRemoteCommands, hello.RemoteWorkSequence) {
		conn.close()
		return
	}
	// 先登记 hub 连接（含替换旧连接），再写注册表在线态——消除 reconnect 竞态窄窗：若先 Connect
	// 后 addDaemon，旧连接 readLoop 可能在两步之间返回、观测到「hub 仍是旧连接」而误把刚重连的机器
	// 标离线。先 addDaemon 则旧连接清理时 removeDaemon 命中 cur!=oldConn、DaemonOnline 已为 true，
	// 守门正确跳过 Disconnect。
	// 幽灵嫌疑判定：顶掉活连接（真重启旧 socket 必已断，新旧并存=嫌疑）‖ 闪断
	// 窄窗内连入（真 daemon 断开数秒内幽灵抢入， 收口③）。命中则下方 reconcile 对「未上报的在跑
	// 会话」降级挂起而非判死。OfflineSince 须在下方 registry.Connect **之前**读取（Connect 重连即清零）。
	reported := agentInfosFromHello(hello, conn)
	// The first Verify precedes the upgrade. Serialize the final authority
	// check and hub publication with all machine identity changes. The machine
	// ingress gate is taken outside identityMu, bounded by daemonAdmissionGateWait.
	admission, admitted := a.admitDaemon(c.Request.Context(), conn, hello, mt, token, machineID, reported)
	if !admitted {
		return
	}
	mt, decision, offlineSince, prev, wasOffline := admission.identity, admission.decision, admission.offlineSince, admission.prev, admission.wasOffline
	if decision.cause == "version_incomparable" {
		a.log.Warn("daemon version is incomparable", zap.String("machine", machineID), zap.String("version", hello.Version))
	}
	if conn.watchCap {
		// 握手时冻结这台电脑上未结的观察；快照到了再判定谁被中断（读循环照常启动，不等对账）。
		a.watchFreezeCandidates(machineID)
	}
	if a.afterDaemonAdmissionPublished != nil {
		a.afterDaemonAdmissionPublished(machineID)
	}
	replacedLive := false
	if prev != nil {
		a.failGenFlights(machineID, prev.admissionGen)
		a.headlessLeadReqs.failBotConn(prev.admissionGen)
		replacedLive = true
		a.mcpEgressMachineGone(machineID)
		conn.restartIdentityUncertain = true
		prev.close()
		// 疑似双实例探测：顶掉**活连接**才计数（正常重连 prev 已被断开清理、不计）。
		// 此前互踢上下线被审计守门静音（防刷屏），反而掩盖了双实例信号——转成显式告警 + 机群徽标。
		if suspect, alert := a.dualDetect.noteReplace(machineID, time.Now()); suspect {
			a.registry.SetDualInstanceSuspect(machineID, true)
			if alert {
				a.log.Warn("疑似同机双 daemon 实例互顶（短窗高频连接替换）", zap.String("machine", machineID))
				a.audit.Log(AuditEntry{Kind: AuditMachineDualInstance, MachineID: machineID, Actor: "relay",
					Detail: "同机活连接 90s 内被替换 ≥3 次——疑似双接入程序实例互顶，请检查该机是否重复安装服务/计划任务"})
			}
		}
	} else if !a.dualDetect.suspect(machineID, time.Now()) {
		// 平静后的干净接入（非替换 + 疑似窗口已过）：撤徽标，不让陈旧提示误导。
		a.registry.SetDualInstanceSuspect(machineID, false)
	}
	ghostSuspect := ghostSuspectOnConnect(replacedLive, offlineSince, time.Now())
	if ghostSuspect && !replacedLive {
		// 闪断窄窗命中的可观测：不动数据、只留诊断线索——幽灵事故不再无声。
		a.log.Warn("机器闪断窄窗内重连接入（幽灵嫌疑守门生效）：本次 hello 未上报的在跑会话将挂起等待重连、不判死",
			zap.String("machine", machineID), zap.Duration("offline", time.Since(offlineSince)))
	}

	// 上报的是**完整能力集**（scope 过滤前）：registry 落库它（10b 跨重启回填），
	// 并按当前 scope 实时过滤出可见 agents（可见 = 已装 ∩ scope）。
	if wasOffline {
		// 断线期间排队中的换模型请求等的「这一轮结束」可能丢了。排队条不在这里清：它只认会话阶段（I1）。
		go a.switchMachineReconnected(machineID)
	}
	a.queueMachineOfflineRecovery(mt.Owner, machineID, false)
	a.registry.SetDaemonStartedAt(machineID, hello.StartedAt, hello.RestartResumableSessions)
	a.registry.SetLastUpdateDownload(machineID, hello.LastUpdateDownload)
	a.registry.SetDaemonVersion(machineID, hello.Version, hello.BuildRef) // 基线版本展示 + 完整 buildRef 供自更新比对
	a.registry.SetMachineOS(machineID, hello.OS)                          // 落该机 OS，供命令文案 / 离线重拉引导按 OS 分流
	if a.notifyPlatformOwned() {
		if owner, owned, err := lookupMachineOwner(a.authn, machineID); err == nil && owned {
			a.notifyCenter.ScheduleMaterialization(owner, true)
		}
	}
	a.registry.SetShellEnabled(machineID, hello.AllowShell, wire.HasCap(hello.Caps, wire.CapShellDefaultOn))
	a.registry.SetAdminRun(machineID, hello.BootID, hello.AdminRun, wire.HasCap(hello.Caps, wire.CapAdminRun))
	a.adminRunsOnDaemonHello(machineID, hello.BootID)
	a.registry.SetFsAuthPending(machineID, hello.FsAuthPending)       // 受保护目录授权待办（macOS TCC 预检），web 新开终端/选目录面显示 + 指引
	a.registry.SetCredFileFallback(machineID, hello.CredFileFallback) // 凭证存储降级标注（headless 文件回退），web 机器详情显示
	// 断连可观测：daemon 重连 hello 携带「上次连接怎么断的」诊断 → 结构化
	// INFO 日志（云端首要可见路径，不必登客户机抓 daemon.log）+ 存机器态（供 fleet 快照 / web 卡片 AC-D8）。
	// 旧 daemon hello.LastDisconnect==nil → 跳过、不报错（向后兼容 AC-D7）。
	if d := hello.LastDisconnect; d != nil {
		a.log.Info("daemon 上报上次断连", zap.String("machine", machineID),
			zap.String("reason", d.Reason), zap.Int64("uptimeMs", d.UptimeMs), zap.String("errText", d.ErrText))
		a.registry.SetLastDisconnect(machineID, d)
	}
	// 新连接的 hello 是该机存活会话权威快照；旧 socket 上尚未回 started/error 的
	// session.start reservation 已不再可交付，先清掉，随后 reconcile 再决定是否排空升级。
	unlockUpgrade := a.lockMachineLifecycle(machineID)
	a.upgradeScheduler.observeReconnect(machineID, hello)
	a.noteMachineWork(machineID, a.sessions.now())
	a.registry.SetLauncherRecovery(machineID, recoveryFromHello(hello))
	a.noteUpgradeOnConnect(machineID, hello) // 据 hello 置升级状态 + 聚合回滚信号
	unlockUpgrade()
	// 关停名单还在、daemon 中途重启：Force 不在这里续发，等这条连接首个报出阻挡清单的心跳
	// （heartbeatSideWork），新版已连上则等 healthy / 兜底扫描。
	// 审计只记真实「离线→在线」跳变：reconnect 竞态 / 互踢替换（机器本就在线、只是换连接）不再刷「机器上线」，
	// 与 cleanupDaemonDisconnect 的守门对称，根治双 daemon 互踢每 ~20s 一对上下线污染审计（生产实测）。
	// 观测不丢：下方「daemon 接入」INFO 日志每条连接照打。
	if wasOffline {
		if owner, owned, err := lookupMachineOwner(a.authn, machineID); err == nil && owned {
			a.observeJourney("machine_online", owner, machineID, "", "", "completed", "")
		}
		a.audit.Log(AuditEntry{Kind: AuditMachineConnect, MachineID: machineID, Actor: "daemon", SourceIP: ip, Result: "ok", Detail: hello.Hostname})
	}

	a.noteInboxHello(machineID, hello, inboxHelloAt)
	// 回 hello.ack + 推机群视图刷新。
	ackPayload := wire.HelloAck{MachineID: machineID, OK: true, UnavailableTools: a.helloAckUnavailableTools(), SkillSections: a.skillSectionIDs()}
	if conn.mcpServicesCap && a.mcpEnabled() {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapMCPServicesV1)
	}
	if conn.conversationToolsCap && a.hasConversationTools() {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapConversationToolsV1)
	}
	if a.hasTeamPolicy() {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapTeamSurfaceV1)
	}
	if a.cfg.AgentStore {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapAgentStoreV1)
	}
	if conn.agentKeyV2 {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapAgentKeyInjectV2)
	}
	if a.journey != nil {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapJourneyV1)
	}
	if conn.restartReceiptsCap {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapDaemonRestartReceipts)
	}
	ackPayload.Caps = append(ackPayload.Caps, wire.CapGroupsV1, wire.CapMenuApprovalV1)
	// relay 认规范键：对所有 daemon 都声明；daemon 见到才输出规范键，旧 daemon 照旧输出原生写法。
	ackPayload.Caps = append(ackPayload.Caps, wire.CapModelKeyV1)
	if a.botsEnabled() {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapBotsV1)
	}
	if conn.eventAckCap {
		if a.usageCapabilityUS(conn.eventAckCap) {
			ackPayload.Caps = append(ackPayload.Caps, wire.CapSessionUsageSummary, wire.CapSessionUsageModels)
		}
		ackPayload.Caps = append(ackPayload.Caps, wire.CapSessionContextNotice)
		if a.cfg.Inf.InboxWatermarkOnly {
			ackPayload.Caps = append(ackPayload.Caps, wire.CapDaemonOutboxEpoch)
		}
		ackPayload.Caps = append(ackPayload.Caps, wire.CapDaemonEventAck, wire.CapRuntimeOptionsAck, wire.CapSessionUsageAck, wire.CapSessionPluginStateAck, wire.CapSessionReadyV1, wire.CapDeliverWaitToolV1, wire.CapTurnNoAgentV1)
	}
	if conn.sessionShellsCap {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapSessionShellsV1)
	}
	if conn.secretDeliveryCap {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapSecretDelivery)
		if conn.secretFieldsCap {
			ackPayload.Caps = append(ackPayload.Caps, wire.CapSecretFields)
		}
		if conn.secretValueFormatCap {
			ackPayload.Caps = append(ackPayload.Caps, wire.CapSecretValueFormat)
		}
	}
	if conn.watchCap && a.watch != nil {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapSessionWatchlistV1)
	}
	if conn.workspaceJailCap {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapWorkspaceJailV1)
		policy, valid := workspacePolicyFromScope(mt.Scope)
		if !valid {
			a.log.Error("relay: 机器受限 workspace scope 含非法根，自动恢复下发 deny-all policy",
				zap.String("machine", machineID))
		}
		ackPayload.WorkspacePolicy = policy
	}
	if owner, owned, err := lookupMachineOwner(a.authn, machineID); err == nil && owned && a.releaseHooks().ReleaseToolsOffered(c.Request.Context(), owner) {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapReleaseToolsV1)
	}
	if a.hasTeamPolicy() && conn.debugTunnelCap && !a.teamPolicy().TeamTunnelDisabled() {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapDebugTunnel)
	}
	if conn.convStoreCap {
		ackPayload.Caps = append(ackPayload.Caps, wire.CapConvStoreV1)
	} else if a.convStore != nil {
		go a.detachLegacyConvStreams(machineID, conn)
	}
	a.ackAddonHost(conn, &ackPayload)
	if ack, e := wire.NewFrame(wire.TypeHelloAck, ackPayload); e == nil {
		conn.enqueue(ack)
	}
	go conn.writePump()
	go a.heartbeatSideWork(machineID, conn)
	if wasOffline {
		go a.botsOnMachineOnline(a.backgroundParent(), mt.Owner, machineID)
	}
	go a.sessionObserver().NoteCloudMachineOnline(context.Background(), mt.Owner, machineID)
	go a.noteContainerDaemonOnline(a.backgroundParent(), mt.Owner, machineID)
	a.startAgentKeyPeer(machineID, mt.Owner, conn, hello)
	// Start recovery after hello.ack can leave the socket. Even recovery's checked
	// terminal append must not take the audit chain lock ahead of machine.connect.
	if conn.restartPlanCap {
		go a.recoverRestartConnection(machineID, conn, hello.StartedAt)
	}
	a.announceFleetChange(mt.Owner, machineID)
	a.broadcastFleet()
	if conn.addonLocalCap {
		go a.sendAddonLocalKeep(machineID, conn)
	}
	a.deliverPendingStartKills(machineID, conn, hello)

	// daemon 重启 reconcile：据 hello 上报的现存会话集对账，把库里仍 Running
	// 却没在上报集里的僵尸会话（daemon 重启后真没了、没人发 session.done）落 Done(daemon_restart)。
	// 在 addDaemon + 推 fleet 之后跑——确保对的是「刚回来的这台机」的最新视图。
	if !a.reconcileDaemonHello(machineID, conn, hello, ghostSuspect) {
		// Hello is the authoritative retry input for synthetic daemon_restart endings.
		// Force a reconnect when one durable transition failed so a stable socket cannot
		// leave a phantom running session indefinitely.
		a.log.Warn("relay: daemon hello 对账未完整持久化，主动断开等待重连重试",
			zap.String("machine", machineID))
		a.cleanupDaemonDisconnect(machineID, conn)
		return
	}
	if a.applyHelloSessionStatesFrom(machineID, conn, hello.SessionStates) {
		a.broadcastFleet()
	}
	a.pushMachineBusyStaged(machineID)

	a.log.Info("daemon 接入", zap.String("machine", machineID), zap.String("host", hello.Hostname))
	// 对账做完（上次的会话已收成已结束 / 可恢复）后再看这次更新落到了哪一步；恢复由关停名单驱动。
	a.reconcileMachineUpdateHello(machineID, hello)
	if !hello.UpgradeInProgress {
		// Freeze the reconnect candidates before the read loop can process later
		// session.done frames from this same connection.
		candidates := a.sessions.ListByMachine(machineID)
		go a.resumeUpgradeActionSessions(candidates)
	}
	// 这台电脑以带收消息能力的版本回来了：此前因它太旧而没送出的答复续送一次（对账之后跑，看到的是最新的会话视图）。
	go a.rearmUpdateRequiredDecisions(machineID)

	// 补发该机在跑会话的**全量**观众态（无视边沿）。
	// 🔴 防「永久静默」致命态：daemon 侧会话默认有观众，而 relay 的边沿记忆可能停在 false —— 若不补发，
	// 断连期间发生的观众态变化就永久丢失（用户点开会话却永远黑屏 / 或没人看却一直烧流量）。
	// 在 reconcile 之后跑：对的是「刚回来的这台机」的最新会话视图。goroutine 分发——不阻塞读循环启动。
	go a.viewers.refreshAllViewerStates(machineID)

	// 密钥交付（汇流 KY）：补发离线期间到了的「可以取件」与没送达的撤销。
	if conn.secretDeliveryCap {
		go a.sessionObserver().SecretOnDaemonConnected(machineID)
	}

	// fleet 自更新：daemon 版本落后目标且开关开 → 下发 daemon.upgrade（错峰）。
	// 在 hello.ack + 读循环前下发——daemon 异步处理 upgrade（go handleUpgrade），不阻塞本连接收发。
	a.wakeUpgrade(machineID)

	// 读循环：处理上行帧，直到连接断开。
	if conn.eventAckCap {
		conn.reliableQ = make(chan reliableIngressItem, a.reliableIngressQueueSize)
		go a.runReliableIngress(machineID, conn)
	}
	go a.sessionObserver().AppRunMachinePresence(machineID, true)
	a.daemonReadLoop(machineID, conn)

	a.cleanupDaemonDisconnect(machineID, conn)
}

// cleanupDaemonDisconnect 处置一条 daemon 连接断开的善后：移出 hub（仅当登记的就是本连接）、
// 清该机待决审批、按需标离线、刷新视图。抽成方法以便单测 reconnect 竞态守门。
//
// 这里**不**立即收尸在跑会话：干净断开未必是机器永久消失（网关重置 / relay 滚动重启旧实例断流 /
// 网络抖动后 daemon 会带同一会话重连续接）。立即落 Done 会误杀仍活着、稍后续接的会话（造成
// 「已结束却仍在吐流」的反向不一致）。收尸统一交给 runStaleSweeper 的 grace 收尸：离线且超心跳
// 超时仍未重连的机器才落 Done，宽限期内重连即不收。这既根治「僵死会话删不掉」（最终必被收尸 →
// Running=false → 409 解除），又给网络抖动留出重连窗口。
func (a *App) cleanupDaemonDisconnect(machineID string, conn *wsConn) {
	a.addonInvokes.drop(conn)
	a.addonLocal.drop(conn)
	// 摘下本连接、判断还有没有新连接接管、标离线，三步必须和新连接的「登记 + 标在线」互斥
	// （publishDaemonAdmissionLocked 同样在 identityMu 下）。否则新连接可能恰好插在「判断不在线」与
	// 「标离线」之间：连接活着、机器却一直显示离线，直到下一次重连（2026-11-03 生产实撞）。
	gate := a.hub.daemonIngressLock(machineID)
	gate.Lock()
	a.identityMu.Lock()
	a.hub.removeDaemonHeld(machineID, conn)
	offline := !a.hub.DaemonOnline(machineID)
	if a.afterDaemonOfflineCheck != nil {
		a.afterDaemonOfflineCheck() // 测试缝：竞态窗口就在这里
	}
	if offline {
		a.registry.Disconnect(machineID)
		a.noteMachineWork(machineID, a.sessions.now())
		go a.sessionObserver().AppRunMachinePresence(machineID, false)
	}
	a.identityMu.Unlock()
	gate.Unlock()
	a.failGenFlights(machineID, conn.admissionGen)
	a.headlessLeadReqs.failBotConn(conn.admissionGen)
	// Do not let a replaced connection tear down the new daemon's streams. Real
	// disconnects release streams but preserve pages for a later reconnect.
	a.hub.whileDaemonOffline(machineID, func() {
		a.headlessLeadReqs.failBotMachine(machineID)
		a.botACPMachineGone(machineID)
		a.mcpEgressMachineGone(machineID)
		a.closeMachineDebugTunnels(machineID, "machine_offline")
		a.tunnelStreams.CloseMachine(machineID)
		for _, rec := range a.tunnelStore.ListAll() {
			if rec.MachineID == machineID {
				a.tunnelStreams.Register(rec.ID, machineID, rec.Port)
			}
		}
		// A replaced socket cannot erase the surviving daemon's pending waits.
		if err := a.approvals.DropMachine(machineID); err != nil {
			a.log.Error("approval cleanup failed", zap.Error(err))
		}
	})
	// 跨机委派：清该连接作为**发起方**的全部在途 reqId 登记——发起 daemon 断了，
	// 其响应 / 超时无处回投，据 reqId 定向的 remoteReqRouter 项即刻回收（不等 TTL / 看门狗，防泄漏）。
	a.remoteReqs.dropConn(conn)
	if tickets := a.Tickets(); tickets != nil && conn.containerMode {
		tickets.onDaemonOffline(machineID, conn.admissionGen)
	}
	conn.close()
	// 仅当没有新连接接管该机时才标离线 + 记「机器离线」审计——避免 reconnect 竞态 / 互踢替换：新连接已
	// addDaemon 替换本连接，旧连接 readLoop 返回后若无条件 Disconnect / 记审计，会误标刚重连的机器离线、
	// 并刷一条假「机器离线」（生产实测双 daemon 互踢每 ~20s 一对上下线污染审计）。审计与 registry 离线态
	// 同守门、语义一致：只记真实「在线→离线」跳变，不记连接替换。观测不丢：下方「daemon 断开」INFO 照打。
	if offline {
		// poll-ok: daemon 上下线事件为主信号；此调用只安排两分钟离线宽限核对。
		a.adminRunsOnDaemonDisconnect(machineID)
		a.sessionObserver().ScheduleCloudMachineOffline(machineID)
		a.noteContainerDisconnected(machineID)
		a.audit.Log(AuditEntry{Kind: AuditMachineDisconnect, MachineID: machineID, Actor: "daemon"})
		a.switchMachineOffline(machineID) // 排队的换模型请求落 failed(machine_offline)，生效中的落 unconfirmed
		go a.permissionMachineOffline(machineID)
		// 只有机器真离线（无重连接管）才清额度 pending；旧连接被新连接替换时不能误删
		// 已投给新连接的请求。迟到 quota response 据此 fail-close，不等 TTL。
		a.agentQuotaReqs.dropMachine(machineID)
		// 清该机作为**发起方**的全部 park 挂起项——**仅当机器真离线（无新连接接管）
		// 才清**：daemon 重连是同进程、其 RemoteExec await 仍在等，park 本可经新连接兑现；放进离线守门内避免
		// reconnect 竞态误清新连接刚 park 的项（与 registry.Disconnect 同守门口径）。真离线才回收（Stop 定时器，防泄漏；
		// 此时 daemon 已走，其 await 也会按预算超时）。dropConn 是 conn 级精确清、无此竞态，故仍在守门外。
		a.parkedRemote.dropMachine(machineID)
		a.announceFleetChange(conn.daemonOwner, machineID)
	}
	a.broadcastFleet()
	a.broadcastApproval()
	a.log.Info("daemon 断开", zap.String("machine", machineID))
}

// publishDaemonAdmissionLocked 把通过鉴权的 daemon 连接登记进 hub 并标在线。调用方必须持有 identityMu：
// 与 cleanupDaemonDisconnect 的「摘连接 → 判断 → 标离线」互斥，两边的结果才不会交错成「连着却离线」。
// 先 addDaemon 再 Connect：旧连接的清理一旦看到 hub 里是新连接，就不会再标离线。
// OfflineSince 要在 Connect 之前读（Connect 重连即清零），供幽灵嫌疑判定。
func (a *App) publishDaemonAdmissionLocked(machineID string, conn *wsConn, hostname, workspace string, reported []AgentInfo, scope MachineScope) (offlineSince time.Time, prev *wsConn, wasOffline bool) {
	offlineSince = a.registry.OfflineSinceOf(machineID)
	prev = a.hub.addDaemonHeld(machineID, conn)
	wasOffline = a.registry.Connect(machineID, hostname, workspace, reported, scope, conn.customAgentsRev)
	return offlineSince, prev, wasOffline
}

// readHello 读并校验首帧 hello。
func (a *App) readHello(conn *wsConn, mt MachineToken) (wire.Hello, bool) {
	var f wire.Frame
	if err := conn.ws.ReadJSON(&f); err != nil {
		return wire.Hello{}, false
	}
	if f.Type != wire.TypeHello {
		return wire.Hello{}, false
	}
	var hello wire.Hello
	if err := f.Decode(&hello); err != nil {
		return wire.Hello{}, false
	}
	// hello 自报的 machineId 必须与 token 绑定的机器一致（防越权）。
	if hello.MachineID != "" && hello.MachineID != mt.MachineID {
		a.log.Warn("daemon hello 机器标识与 token 不符",
			zap.String("hello", hello.MachineID), zap.String("token", mt.MachineID))
		return wire.Hello{}, false
	}
	return hello, true
}

// daemonReadLoop 持续读 daemon 上行帧并分发，直到连接出错 / 关闭。
//
// 二进制子流：用 ReadMessage 区分 TextMessage（JSON 控制面，原样 unmarshal→handleDaemonFrame）
// 与 BinaryMessage（PTY 输出二进制帧，handleDaemonBinary 解头取 sessionId 后中转给 web）。旧 daemon 永不发
// BinaryMessage（未协商），本分支不影响其行为。
func (a *App) daemonReadLoop(machineID string, conn *wsConn) {
	conn.ingress = a.startDaemonIngress(machineID, conn)
	defer func() {
		conn.ingress.finish()
		conn.ingress = nil
	}()
	for {
		mt, data, err := conn.ws.ReadMessage()
		if err != nil {
			// 断开原因必须留下来： 一次「电脑突然离线」就是因为这里什么都不记，事后查不出是哪条路径断的。
			// 被新连接替换、或我们自己先关的连接属于正常收尾，只记 Debug。
			if a.hub.isCurrentDaemon(machineID, conn) && !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
				a.log.Warn("relay: daemon 连接读取结束", zap.String("machine", machineID), zap.Error(err))
			} else {
				a.log.Debug("relay: daemon 连接读取结束", zap.String("machine", machineID), zap.Error(err))
			}
			return
		}
		// addDaemon 会在重连时先把 hub 指针换成新连接、再关闭旧连接。旧 readLoop 仍可能从内核
		// 缓冲读出最后一帧；若只按 machineID 分发，它会绕过来源机器守门，以已被撤换的连接继续
		// 写 session.done/turn.done。逐帧确认连接身份，撤换后立即停止消费。
		if !a.hub.isCurrentDaemon(machineID, conn) {
			return
		}
		a.registry.Touch(machineID)
		_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
		message := daemonIngressMessage{size: len(data)}
		lane := conn.ingress.main
		if reply, ok := replyLaneFrame(mt, data); ok {
			lane = conn.ingress.reply
			message.reply = reply
		} else {
			message.messageType, message.data = mt, data
		}
		if !lane.enqueue(conn.closed, message) {
			return
		}
	}
}

// dispatchCurrentDaemonMessage 只消费 hub 当前登记连接的上行消息。返回 false 表示连接已被替换，
// 调用方应结束旧 readLoop。抽出此边界便于无真实 socket 的竞态回归测试。
func (a *App) dispatchCurrentDaemonMessage(machineID string, conn *wsConn, mt int, data []byte) bool {
	if mt == websocket.TextMessage && a.hasTeamPolicy() && conn.containerMode {
		var frame wire.Frame
		if json.Unmarshal(data, &frame) == nil && frame.Type == wire.TypeContainerModelUsage {
			if !a.hub.isCurrentDaemon(machineID, conn) {
				return false
			}
			a.registry.Touch(machineID)
			if conn.ws != nil {
				_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
			}
			a.sessionObserver().OnTeamModelUsage(machineID, conn.daemonOwner, frame)
			return true
		}
	}
	if mt == websocket.TextMessage {
		if handled, current := a.dispatchUsageDeltaUS(machineID, conn, data); handled {
			return current
		}
	}
	if mt == websocket.TextMessage {
		if handled, current := a.dispatchAgentKeyFrame(machineID, conn, data); handled {
			return current
		}
	}
	// Durable ingress queues frames without holding the Hub's replacement gate.
	// A full queue pauses socket reads until the dispatcher makes room.
	if mt == websocket.TextMessage && conn.eventAckCap {
		var reliable wire.Frame
		// Restart receipts have their own durable repository and checked-audit ACK
		// boundary. Outbox proof updates also belong to their dedicated handler.
		// Reliable terminal ingress deliberately rejects both non-terminal types.
		if json.Unmarshal(data, &reliable) == nil && (reliable.DeliveryID != "" || reliable.SessionSeq != 0) &&
			reliable.Type != wire.TypeDaemonRestartResult && reliable.Type != wire.TypeDaemonRestartOutbox {
			if !a.hub.isCurrentDaemon(machineID, conn) {
				return false
			}
			a.registry.Touch(machineID)
			if conn.ws != nil {
				_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
			}
			a.log.Debug("relay: 收到可靠事件", zap.String("machine", machineID), zap.String("delivery", reliable.DeliveryID))
			item := reliableIngressItem{frame: reliable}
			select {
			case <-conn.closed:
				return false
			case conn.reliableQ <- item:
				return true
			default:
			}
			if !conn.reliableQWarned {
				conn.reliableQWarned = true
				a.log.Warn("relay: 可靠事件入站排队已满，暂停读取", zap.String("machine", machineID))
			}
			return a.waitForReliableIngress(machineID, conn, item)
		}
	}
	return a.hub.dispatchCurrentDaemon(machineID, conn, func() {
		a.registry.Touch(machineID)
		// 收到任意上行帧即刷新读超时。daemon 的 writePump 每 Heartbeat(20s) 独立于
		// 读循环发一帧 heartbeat（进程活着的确证，设计意图即"更新 relay lastSeen"）；此前 ReadDeadline 仅被
		// PONG 刷新（conn.go:298-300），而 PONG 依赖 daemon 读循环处于 ReadMessage。一旦 daemon 读循环被内联
		// dispatch 拖住（codex 高频全屏重绘下 term.snapshot/resize 抢 emuMu，见 proc_pty_common.go 注释）不回
		// pong，即便 heartbeat 照常到达，relay 仍在 pongWait(60s) 误判死 → 1006 断连 → 全会话 resync 补屏风暴
		// →（补屏又灌满读循环）每 60s 自我循环（生产实测 dev-pc-01 跑 codex 60s 一掉、21 次全聚 60.0-60.5s、
		// heartbeat_failures=0）。改为任意帧刷新：进程真死→无帧到达→仍在 pongWait 内被读循环 err 摘出（判死不
		// 失效）；活着但读循环暂堵→heartbeat 维持连接，避免破坏性周期断连。与 registry.Touch 的存活语义一致。
		if conn.ws != nil { // nil 仅见无真实 socket 的单测替身。
			_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
		}
		switch mt {
		case websocket.BinaryMessage:
			// 二进制子流分两路：隧道帧按 tunnelId 路由给隧道流，其余是 PTY output。
			// 分流在解帧之前按类型字节做，两条子流的帧型不重叠（wire 层有回归钉住）。
			if wire.IsTunnelFrame(data) {
				a.handleDaemonTunnelFrame(machineID, data)
				return
			}
			a.handleDaemonBinary(machineID, data)
		default: // TextMessage：JSON 控制面帧
			var f wire.Frame
			if json.Unmarshal(data, &f) == nil {
				if f.Type == wire.TypeDaemonRemoteWork || f.Type == wire.TypeDaemonRemoteWorkSnapshot {
					a.handleRemoteWorkFrom(machineID, conn, f)
					return
				}
				if a.handleDaemonConnectionFrame(machineID, conn, f) {
					return
				}
				if f.Type == wire.TypeDaemonRestartOutbox {
					a.handleRestartOutboxFrom(machineID, conn, f)
					return
				}
				if f.Type == wire.TypeDaemonRestartResult {
					a.handleRestartResultFrom(machineID, conn, f)
					return
				}
				if f.DeliveryID != "" || f.SessionSeq != 0 {
					// 协商了 durable ACK 的连接，其可靠帧已在上方全部分流进 reliableQ。
					// 未协商 durable ACK 时按旧协议处理。新 daemon 正常会在 legacy
					// 模式发送前清掉 metadata；这里仍须兼容已经落盘的早期候选帧，
					// 不能因看见未知字段就进入每次重连必断的 poison loop。此路不 ACK，
					// daemon 的 legacy 模式负责本地提交；relay 只执行旧版 best-effort 语义。
					f.DeliveryID = ""
					f.SessionSeq = 0
				}
				a.noteInboxContext(machineID, f)
				switch f.Type {
				case wire.TypeConvEvent, wire.TypeConvSnapshot, wire.TypeSessionWaits, wire.TypeTermQuestions:
					var env struct {
						SessionID string `json:"sessionId"`
					}
					if f.Decode(&env) == nil {
						a.enqueueConvIngress(machineID, env.SessionID, f, conn.admissionGen)
					}
					return
				}
				a.handleDaemonFrame(machineID, f)
			}
		}
	})
}

func (a *App) waitForReliableIngress(machineID string, conn *wsConn, item reliableIngressItem) bool {
	started := time.Now()
	budget := time.NewTimer(pongWait)
	defer budget.Stop()
	refresh := make(chan struct{}, 1)
	stopRefresh, err := schedule.StartRenewer(context.Background(), "daemon.ingress.read_deadline", pongWait, min(10*time.Second, pongWait/3), func(context.Context) error {
		select {
		case refresh <- struct{}{}:
		default:
		}
		return nil
	})
	if err == nil {
		defer stopRefresh()
	}
	for {
		select {
		case <-conn.closed:
			return false
		case <-budget.C:
			a.log.Warn("relay: 可靠事件入站暂停过久，断开重连", zap.String("machine", machineID),
				zap.String("code", "ingress_stalled"), zap.Int64("pausedMs", time.Since(started).Milliseconds()))
			conn.close()
			return false
		case <-refresh:
			if conn.ws != nil {
				_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
			}
		case conn.reliableQ <- item:
			if conn.ws != nil {
				_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
			}
			return true
		}
	}
}

type upgradeProgress struct {
	InProgress    bool
	RunID, Target string
}

func (a *App) acceptDaemonHeartbeat(machineID string, conn *wsConn, frame wire.Frame) {
	var heartbeat wire.Heartbeat
	if frame.Decode(&heartbeat) != nil {
		return
	}
	if a.metrics != nil {
		a.metrics.observeDaemonStats(machineID, heartbeat.ReconnectsTotal, heartbeat.HeartbeatFailuresTotal)
		a.metrics.daemonTelemetryFailures.WithLabelValues(machineID).Set(float64(heartbeat.NativeTelemetryFailuresTotal))
	}
	conn.lastHeartbeat.Store(&heartbeat)
	select {
	case conn.heartbeatWake <- struct{}{}:
	default:
	}
}

func (conn *wsConn) applyHeartbeatUpgradeProgress(heartbeat *wire.Heartbeat) bool {
	next := upgradeProgress{InProgress: heartbeat.UpgradeInProgress, RunID: heartbeat.UpgradeRunID, Target: heartbeat.UpgradeTarget}
	previous := conn.upgradeProgress.Swap(&next)
	return previous == nil || *previous != next
}

func (a *App) heartbeatSideWork(machineID string, conn *wsConn) {
	for {
		select {
		case <-conn.closed:
			return
		case <-conn.heartbeatWake:
		}
		heartbeat := conn.lastHeartbeat.Swap(nil)
		if heartbeat == nil {
			continue
		}
		var blockersChanged, metricsChanged, upgradeChanged, legacyChanged, newWork bool
		if !a.hub.dispatchCurrentDaemon(machineID, conn, func() {
			upgradeChanged = conn.applyHeartbeatUpgradeProgress(heartbeat)
			legacyChanged = a.registry.SetLegacyData(machineID, heartbeat.LegacyData)
			before, _ := a.registry.Get(machineID)
			blockersChanged = a.registry.replaceUpgradeBlockers(machineID, heartbeat.UpgradeBlockers, heartbeat.UpgradeBlockersKnown)
			if blockersChanged {
				newWork = !heartbeat.UpgradeBlockersKnown
				for _, blocker := range heartbeat.UpgradeBlockers {
					working := blocker.JobID != "" || blocker.Reason == wire.UpgradeBlockerActive || blocker.Reason == wire.UpgradeBlockerShell
					if working && !slices.Contains(before.UpgradeBlockers, blocker) {
						newWork = true
						break
					}
				}
			}
			if heartbeat.MemUsedPercent > 0 || heartbeat.DiskUsedPercent > 0 || heartbeat.FileDescriptors != nil {
				a.registry.SetMetrics(machineID, heartbeat.CPUPercent, heartbeat.MemUsedPercent,
					heartbeat.DiskUsedPercent, heartbeat.Disks, heartbeat.FileDescriptors)
				metricsChanged = true
			}
			conn.upgradeHeartbeatSeen.Store(true)
		}) {
			return
		}

		if blockersChanged || upgradeChanged {
			if newWork {
				a.noteMachineWork(machineID, a.sessions.now())
			}
			a.wakeUpgrade(machineID)
		}
		if heartbeat.UpgradeBlockersKnown && conn.shutdownContinued.CompareAndSwap(false, true) {
			a.wakeUpgrade(machineID)
		}
		if (metricsChanged || legacyChanged) && a.hub.isCurrentDaemon(machineID, conn) {
			a.broadcastFleet()
		}
	}
}

// upgradeStatusQueueLimit bounds one connection's unprocessed upgrade reports.
// The daemon emits a handful per install attempt; overflow means the worker is
// wedged and further reports are dropped with a warning instead of blocking reads.
const upgradeStatusQueueLimit = 256

type upgradeStatusQueue struct {
	mu      sync.Mutex
	pending []wire.DaemonUpgradeStatus
	running bool
}

// enqueueUpgradeStatus hands an upgrade report to the connection's side worker.
// The read loop never waits on the report's SQL, list recovery or broadcast.
func (a *App) enqueueUpgradeStatus(machineID string, conn *wsConn, status wire.DaemonUpgradeStatus) {
	q := &conn.upgradeStatus
	q.mu.Lock()
	if len(q.pending) >= upgradeStatusQueueLimit {
		// A full queue drops progress, never an install's end: without it a connection
		// lacking heartbeat install state keeps its install marker until it reconnects.
		// pending[0] is the report the worker is applying; eviction starts after it.
		if !upgradeStatusEndsInstall(status.Event) {
			q.mu.Unlock()
			a.log.Warn("relay: 升级回报排队已满，丢弃", zap.String("machine", machineID),
				zap.String("event", status.Event), zap.String("run", status.RunID))
			return
		}
		evict := slices.IndexFunc(q.pending[1:], func(queued wire.DaemonUpgradeStatus) bool {
			return !upgradeStatusEndsInstall(queued.Event)
		}) + 1
		if evict == 0 {
			evict = 1 // only ends are queued: the oldest after the one in progress goes
		}
		dropped := q.pending[evict]
		q.pending = slices.Delete(q.pending, evict, evict+1)
		a.log.Warn("relay: upgrade report queue full, oldest progress report dropped for an install end", zap.String("machine", machineID),
			zap.String("dropped", dropped.Event), zap.String("droppedRun", dropped.RunID),
			zap.String("event", status.Event), zap.String("run", status.RunID))
	}
	q.pending = append(q.pending, status)
	start := !q.running
	q.running = true
	q.mu.Unlock()
	if start {
		go a.upgradeStatusSideWork(machineID, conn)
	}
}

// upgradeStatusSideWork applies queued reports in arrival order. A report is
// applied only while its connection is still the machine's current one, and is
// removed from the queue after it has been applied.
func (a *App) upgradeStatusSideWork(machineID string, conn *wsConn) {
	q := &conn.upgradeStatus
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		status := q.pending[0]
		q.mu.Unlock()
		if a.hub.isCurrentDaemon(machineID, conn) {
			a.observeMachineUpdateStatus(machineID, status)
			// The report's state writes re-check the connection under the lifecycle lock.
			a.handleUpgradeStatus(machineID, status, conn)
		}
		q.mu.Lock()
		q.pending = q.pending[1:]
		q.mu.Unlock()
	}
}

// handleDaemonBinary 处理 daemon 上行的一条二进制 PTY 帧：解头取 sessionId + seq，
// 按会话 owner 定向直播给 web。安全闸**与 JSON term.output 路完全一致**——broadcastSessionEvent 同款
// sessionVisibleTo（owner/scope）守门。给协商了二进制的 web 直发二进制（去 base64），给未协商的 web
// 回落 base64 over JSON term.output（懒构建），两路终态字节一致。
//
// 与 JSON term.output 一样：**只直播、不落库**（终端是有状态序列，半路回放=花屏；重连补屏走 snapshot）。
func (a *App) handleDaemonBinary(machineID string, data []byte) {
	// 解头取 sessionId + seq（零拷贝，payload 仅懒构建 base64 回落时用）：seq 供端到端流控记账
	// （admitPTY 在途封顶 + web seq 缺口自愈）。
	sessionID, seq, _, err := wire.DecodeTermOutputBinary(data)
	if err != nil || sessionID == "" {
		a.log.Debug("relay: 丢弃非法/非 output 的 daemon 二进制帧", zap.String("machine", machineID))
		return
	}
	// 会话级 scope 守门闭包：**计费门与投递门共用同一个 allow**（两处各写一遍必漂移）。
	allow := func(actor string) bool { return a.sessionAccessibleTo(actor, sessionID) }
	sess, allowed := a.daemonSessionForLateFrame(machineID, sessionID, wire.TypeTermOutput)
	if !allowed {
		return
	}

	// 流量计量（计价底座）：二进制下行主路。用整帧长度（含几字节帧头）近似该会话下行数据量——避免在热路径
	// 再 decode 一次取 payload；与 base64 路口径有微小帧头差，对计价无意义。
	//
	// **无观众不计费**：关网页 ≠ 关会话（真 TUI 常驻是云鸢的设计），
	// codex 这类 alt-screen TUI 空闲也恒定重绘 → daemon 无条件上推 → 此处到达即计费，而下面的
	// BroadcastPTYOutput 在无 web 连接时是空循环、零字节发出 —— 即「为完全没送达的字节计费」。
	// 判据复用 hub.SessionHasViewer（与投递前两道门同源）。daemon 侧不上推（L2）随 autoupdate 生效，
	// 本门对**旧 daemon 立即生效**，是止血的那一层。
	if sess.Running && a.hub.SessionHasViewer(sessionID, allow) {
		a.traffic.AddDown(sessionID, machineID, len(data))
	}
	// 拷一份给 base64 回落路懒构建用（DecodeTermOutputBinary 返回的 data 是零拷贝切片，转发给二进制队列
	// 需稳定底层数组——data 本就是 ReadMessage 新分配的 buffer，整帧 enqueue 安全，不必额外拷）。
	a.hub.BroadcastPTYOutput(
		sessionID,
		seq,
		data,
		func() (wire.Frame, bool) {
			_, _, payload, derr := wire.DecodeTermOutputBinary(data)
			if derr != nil {
				return wire.Frame{}, false
			}
			f, ferr := wire.NewFrame(wire.TypeTermOutput, wire.TermOutput{
				SessionID: sessionID,
				Seq:       seq,
				DataB64:   base64.StdEncoding.EncodeToString(payload),
			})
			return f, ferr == nil
		},
		// 会话级 scope：二进制 PTY 直播是字节越权读主漏点——grantee 只收 grant 内会话字节，
		// per-frame 校验保证 owner 撤 grant 后当帧即断流（与 JSON 路 broadcastSessionEvent 一致收口）。
		allow,
	)
}

// handleDaemonConnectionFrame dispatches frames that need capabilities from the sending connection.
func (a *App) handleDaemonConnectionFrame(machineID string, conn *wsConn, f wire.Frame) bool {
	switch f.Type {
	case wire.TypeConvSnapshotDenied:
		a.acceptConvDenied(machineID, conn.admissionGen, f)
		return true
	case wire.TypeAddonResult:
		var result wire.AddonResult
		if conn.addonHost != nil && f.Decode(&result) == nil {
			a.addonInvokes.resolve(conn, result)
		}
		return true
	case wire.TypeAddonFailed:
		var failure wire.AddonFailed
		if conn.addonHost != nil && f.Decode(&failure) == nil && failure.PrepareID != "" {
			go a.recordAddonPrepareFailure(machineID, conn, failure)
		}
		return true
	case wire.TypeAddonReady:
		var ready wire.AddonReady
		if conn.addonHost != nil && f.Decode(&ready) == nil && ready.PrepareID != "" {
			go a.recordAddonPrepareReady(machineID, conn, ready)
		}
		return true
	case wire.TypeAddonInventory:
		var inv wire.AddonInventory
		if conn.addonHost != nil && f.Decode(&inv) == nil && a.hub.isCurrentDaemon(machineID, conn) {
			go a.reconcileMachineAddons(machineID, conn, inv)
		}
		return true
	case wire.TypeAddonPacked:
		var packed wire.AddonPacked
		if conn.addonHost != nil && f.Decode(&packed) == nil {
			a.addonLocal.resolvePacked(conn, packed)
		}
		return true
	case wire.TypeAddonView:
		var view wire.AddonView
		if conn.addonHost != nil && f.Decode(&view) == nil {
			a.addonLocal.resolveView(conn, view)
		}
		return true
	case wire.TypeHeartbeat:
		a.acceptDaemonHeartbeat(machineID, conn, f)
		return true
	case wire.TypeDaemonUpgradeStatus:
		var status wire.DaemonUpgradeStatus
		if f.Decode(&status) == nil {
			a.enqueueUpgradeStatus(machineID, conn, status)
		}
		return true
	case wire.TypeConvStreamOpen:
		var req wire.ConvStreamOpen
		if f.Decode(&req) != nil {
			refuseUndecodableConvFrame(conn, f)
			return true
		}
		a.admitConvIngest(convIngestWork{machine: machineID, session: req.SessionID, conn: conn, open: &req})
		return true
	case wire.TypeConvIngest:
		var req wire.ConvIngest
		if f.Decode(&req) != nil {
			refuseUndecodableConvFrame(conn, f)
			return true
		}
		a.admitConvIngest(convIngestWork{machine: machineID, session: req.SessionID, conn: conn, ingest: &req})
		return true
	case wire.TypeAgentsUpdated:
		a.handleAgentsUpdatedFrom(machineID, conn, f)
		return true
	default:
		return false
	}
}

// handleAgentsUpdatedFrom runs with the ingress lock for the connection that sent f.
func (a *App) handleAgentsUpdatedFrom(machineID string, conn *wsConn, f wire.Frame) {
	var update wire.AgentsUpdated
	if f.Decode(&update) != nil {
		return
	}
	reported := agentInfosFromWire(update.Agents, !conn.convPageSelfCap)
	go a.observeAgentFacts(machineID, update.Agents)
	scope, _, err := lookupMachineScope(a.authn, machineID)
	if err != nil {
		a.log.Warn("relay: 机器重探结果暂不应用——scope 校验不可用", zap.String("machine", machineID), zap.Error(err))
		return
	}
	a.readModelsAfterInstall(machineID, reported)
	a.noteAgentInstallReport(machineID, reported)
	if a.registry.ApplyReportedAgents(machineID, reported, scope, update.CustomAgentsRev) {
		a.announceFleetChange(conn.daemonOwner, machineID)
		a.broadcastFleet()
		a.log.Info("relay: 机器远程重探 agent 完成", zap.String("machine", machineID), zap.Int("agents", len(reported)))
	}
	a.pushMachineBusyStaged(machineID)
}

// agentInfosFromHello 把 hello 自报的 agent **能力探测**结果转成注册表 AgentInfo。
//
// hello.Agents 从静态字符串列表升级为富结构（{name,vendor,installed,path,version}）。
// 这里把「实装事实」落进注册表 AgentInfo 的 Detail（registry.AgentInfo 结构归他人所有，不扩字段）：
// 已装 → Detail 带版本；未装 → Detail 标「未安装」让 web 据此置灰（诚实可见，不静默吞）。
//
// 注意：这里**不再做 scope 过滤**——返回完整能力集（reported），由 registry 落库 + 按当前 scope
// 实时过滤可见 agents。把「本机已装」与「token scope」两件事分开，让 scope 改动
// （10a · PATCH agents）能就地重算、不必等 daemon 重连。
func agentInfosFromHello(h wire.Hello, conn *wsConn) []AgentInfo {
	return agentInfosFromWire(h.Agents, !conn.convPageSelfCap)
}

// agentInfosFromWire 把 wire 能力集转 relay 内部 AgentInfo。
// 抽出供 hello 与远程重探上报（agents-updated）共用，保证两路口径一致。
func agentInfosFromWire(agents []wire.AgentInfo, legacy bool) []AgentInfo {
	var out []AgentInfo
	for _, a := range agents {
		vendor := a.Vendor
		if vendor == "" {
			vendor = wire.VendorOf(a.Name)
		}
		conversation := a.Conversation
		// Remove this fallback when every supported daemon reports CapConvPageV1.
		if spec, _ := wire.VendorSpecByName(a.Name); legacy && conversation != nil && spec.ConvPageVerified &&
			!slices.Contains(conversation.Features, wire.ConvFeaturePageV1) {
			copy := *conversation
			copy.Features = append(slices.Clone(conversation.Features), wire.ConvFeaturePageV1)
			conversation = &copy
		}
		// 收入口统一换算：目录帧自描述为规范键（ModelOptions 非空）直接采用；原生写法的在这里一次性换成键，
		// 并为每项建 ModelOption{Native: 原值}。之后 relay 内部一律用键。
		facts := canonAgentModelFacts(a.Name, a.Models, a.ModelLabels, a.ModelEfforts, a.DefaultModel, a.ModelOptions)
		out = append(out, AgentInfo{
			RunIDEcho:     a.RunIDEcho,
			Terminal:      copyBoolPtr(a.Terminal),
			DeliveredOn:   a.DeliveredOn,
			Readiness:     a.Readiness,
			Name:          a.Name,
			Vendor:        vendor,
			Installed:     a.Installed,
			Version:       a.Version,
			Conversation:  conversation,
			Caps:          a.Caps,
			Sandbox:       a.Sandbox,
			Tier:          a.Tier,
			Custom:        a.Custom,
			RuntimeKey:    copyRuntimeKey(a.RuntimeKey),
			State:         AgentIdle,
			Detail:        agentDetail(a),
			ReportChannel: a.ReportChannel,
			LeadCapable:   a.LeadCapable,
			// 这台机器上这个 CLI 自己说的可选模型与思考深度；空 = 给不出清单。
			Models:           facts.Models,
			Efforts:          append([]string(nil), a.Efforts...),
			ModelEfforts:     copyModelEfforts(facts.Efforts),
			ModelLabels:      facts.Labels,
			ModelOptions:     facts.Options,
			Features:         copyFeatureMap(a.Features),
			AccountStatus:    a.AccountStatus,
			DefaultModel:     safeDefaultModel(facts.Default),
			DefaultEffort:    safeDefaultEffort(a.DefaultEffort),
			ModelsRead:       copyModelsRead(a.ModelsRead),
			SelfInstall:      a.SelfInstall,
			Install:          a.Install,
			InstallReason:    a.InstallReason,
			InstallState:     a.InstallState,
			InstallDownload:  copyUpdateDownload(a.InstallDownload),
			InstallProgress:  copyInstallProgress(a.InstallProgress),
			InstallPlan:      copyInstallPlan(a.InstallPlan),
			InstallNeedBytes: a.InstallNeedBytes,
			InstallPlatform:  a.InstallPlatform,
			InstallRetryAt:   a.InstallRetryAt,
			InstallVersion:   a.InstallVersion,
			InstallSource:    a.InstallSource,
			Status:           a.Status,
		})
		sanitizeDSHReportedOptions(&out[len(out)-1])
	}
	return out
}

func copyUpdateDownload(in *wire.UpdateDownload) *wire.UpdateDownload {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func copyModelEfforts(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for model, list := range in {
		out[model] = append([]string(nil), list...)
	}
	return out
}

func copyFeatureMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// filterAgentsByScope 把完整能力集过滤成**可见 agents = 允许(A) ∩ 已装(I)**：
// 机群树 / 起会话选择器只呈现「用户允许且本机真装」的 agent。
//   - A：scope.Agents（空 scope=不限、全允许）。
//   - I：a.Installed—— 补上这一交集（此前只按 A 过滤、未装 agent 也漏进机群树显示「未安装」noise）。
//
// 「支持全集(S)+每机已装状态」另经 Machine.SupportedAgents 下发，仅「可驱动智能体」弹窗用（编辑 A）；
// 两条链路分离——树看能用的（A∩I），弹窗看能允许的（S 全集带 I 标注）。
func filterAgentsByScope(reported []AgentInfo, scope MachineScope) []AgentInfo {
	out := make([]AgentInfo, 0, len(reported))
	for _, a := range reported {
		if (a.Tier != "custom" && !agentRuntimeUsable(a)) || !scope.AllowsAgent(a.Name) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// agentDetail 把能力探测结果渲染成人读的 Detail 串（已装带版本、未装明示「未安装」）。
func agentDetail(a wire.AgentInfo) string {
	if !a.Installed {
		return "未安装"
	}
	if a.Version != "" {
		return a.Version
	}
	return "空闲"
}

// bearerToken 从 Authorization: Bearer <token> 头取 token。
func bearerToken(r *http.Request) string {
	return ext.BearerToken(r)
}

// handleDaemonTunnelFrame 处理一条来自 daemon 的调试隧道帧。
//
// 没有归属的帧（隧道已关、流已收、或来源机器与登记的机器对不上）要回一条 close 让 daemon
// 也收掉自己那一侧——否则本机那条 TCP 会半开着，直到系统超时。
func (a *App) handleDaemonTunnelFrame(machineID string, data []byte) {
	if a.tunnelStreams.OnDaemonFrame(machineID, data) {
		return
	}
	typ, tunnelID, streamID, err := wire.TunnelRoute(data)
	if err != nil || tunnelID == "" || typ == wire.BinTunnelClose {
		return // 帧头都读不出来，或对端本来就在关流：无处可回，也不必回
	}
	closeFrame := wire.EncodeTunnelClose(tunnelID, streamID, wire.TunnelCloseGone)
	if strings.HasPrefix(tunnelID, wire.MCPEgressTunnelPrefix) {
		go a.hub.SendEgressToDaemon(machineID, closeFrame)
		return
	}
	go a.hub.SendTunnelToDaemon(machineID, closeFrame)
}

// Registry reports own their nested fact metadata; incoming hello/update buffers
// must not share mutable pointers with the stored machine view.
func copyRuntimeKey(in *wire.AgentRuntimeKeyFacts) *wire.AgentRuntimeKeyFacts {
	if in == nil {
		return nil
	}
	raw, _ := json.Marshal(in)
	var out wire.AgentRuntimeKeyFacts
	_ = json.Unmarshal(raw, &out)
	return &out
}
