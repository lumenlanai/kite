package relay

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

// 一次性调用的可见与可停面。
//
// 🔴 云鸢此前有一整条**没有任何界面入口**的执行通道：领队评估、目标选择、无人值守执行都走
// 一次性调用，它们没有会话、不进机群树、不在行动中心的在跑列表里。用户唯一能看到的是跑完
// 之后的一条调用记录——那是账单，不是在跑的东西。
//
// 后果不是「少个页面」。一次卡住的一次性调用照样占着目标机的订阅并发、照样在烧额度，而用户
// 既不知道它存在，也没有任何手段停下它：**不可见就是不可管理**。这两个端点把这条通道摆到
// 台面上，并给出唯一一个真正有效的动作——停。
//
// 边界：只列自己名下的（owner 隔离在登记表那层做掉）；不外泄工作区路径、提示词正文与凭据；
// 停止是尽力而为的收割，不假装它一定成功——它同时叫醒等待者并向目标机发取消，两件都做。

func (a *App) getHeadlessCalls(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if a.headlessLeadReqs == nil {
		c.JSON(http.StatusOK, gin.H{"calls": []HeadlessCall{}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"calls": a.headlessLeadReqs.list(actor)})
}

func (a *App) postHeadlessCallStop(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	callID := strings.TrimSpace(c.Param("id"))
	if callID == "" || a.headlessLeadReqs == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	if a.stopRunningCall != nil && a.stopRunningCall(c.Request.Context(), actor, callID) {
		c.JSON(http.StatusOK, gin.H{"stopped": true, "id": callID})
		return
	}
	machineID, outcome := a.headlessLeadReqs.stopWithOutcome(actor, callID)
	if outcome != headlessStopAborted {
		// 已经自己跑完了，或者根本不是这个账号的。两种都回 404：不确认一个不属于调用者的
		// 标识是否存在，是这条面上最基本的隔离。
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}
	a.reapStoppedHeadlessCall(actor, callID, machineID)
	c.JSON(http.StatusOK, gin.H{"stopped": true, "id": callID})
}

// reapStoppedHeadlessCall 收割一次刚被停掉的调用。
//
// 🔴 叫醒等待者只解决了 relay 这一侧。目标机上那个进程还在跑——不发取消帧，它会一直
// 烧到自己的超时为止，而用户以为已经停了。daemon 侧按 reqID 组杀（先 TERM 后 KILL）。
func (a *App) reapStoppedHeadlessCall(actor, callID, machineID string) {
	if frame, frameErr := wire.NewFrame(
		wire.TypeRemoteAgentCancel, wire.RemoteAgentCancel{ReqID: callID},
	); frameErr == nil && a.hub != nil && machineID != "" {
		a.hub.SendToDaemon(machineID, frame)
	}
	if a.audit == nil {
		return
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSessionStop, MachineID: machineID, SessionID: callID,
		Actor: actor, Detail: "headless call stopped by user",
	})
}

// stopActionLeadCallsInFlight 停掉一场行动名下所有在途的领队调用，返回停掉了几次。
//
// 🔴 终止一场行动此前**停不干净**：取消路径会杀领队会话、回收执行会话，却完全不碰在途的
// 一次性领队调用——它会一直烧到自己的超时（180 秒），期间还占着目标机的订阅并发，
// 而用户已经在界面上看到这场行动进了历史。
//
// 执行体的语义一个字不改：它手上那一步跑完。
func (a *App) stopActionLeadCallsInFlight(actor, projectID string) int {
	if a.headlessLeadReqs == nil {
		return 0
	}
	stopped := a.headlessLeadReqs.stopProjectLeadCalls(actor, projectID)
	for _, call := range stopped {
		a.reapStoppedHeadlessCall(actor, call.ID, call.MachineID)
	}
	return len(stopped)
}

// 账号级的「有几件事在等你」（口径见）。
//
// 🔴 行动阻塞此前是**静默**的：领队问出一个问题、行动停在那里等人拍板，而用户只要不在行动
// 那一页，就完全不知道。站内的提醒面（通知铃铛）要等推送真的送达，而推送在没配出站通道时
// 什么也不做——于是一场行动可以停一整夜，用户以为它在干活。
//
// 导航上的红点不依赖任何外部通道：只要有事在等人，那个入口就亮着。它是最后一道、
// 也是最可靠的一道提醒。
//
// 承载从**项目状态**改成**事件计数**。
//
// 语义一个字没改（仍是「行动停下来、非人不能继续」才算；已交回报告等待复核不算，那是有结果
// 可看、不是被挡住），换的只是数什么：此前数「有几个项目停在等人拍板」，而那个状态只有一条
// 出口——状态清不掉，红点就永远清不掉。而且同一场行动连问两次时，界面按推送乐观加到 2、
// 权威值却是 1，从此永久偏移。现在数的是「还没答复的提问条数」：它与用户在页面上看到的
// 「有几条在等我答」逐条对齐，答掉一条就少一条。
//
// 提问所属的工单已经进终态时不计入——那条问题已经没有意义了，不该继续挡着红点。
// 这条口径与「还能不能答」是同一条（见 reconcileActionProjectWaitingDecision）。
func (a *App) getActionAttention(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	// 与 WS 推送共用同一个算法：回源拿到的数与推过来的数必须是同一个。
	snapshot, err := a.actionAttentionSnapshot(ctx, actor)
	if err != nil {
		a.respondActionRuntimeUnavailable(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"waiting": snapshot.Waiting, "projectIds": snapshot.ProjectIDs})
}
