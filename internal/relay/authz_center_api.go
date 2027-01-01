package relay

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

// authz_center_api.go —— 授权中心 HTTP API：跨机四粒度授权的统一 CRUD + 红点推送。
//
// 授权模型 SSOT：。核心原则：
//
//	一个授权 = 授权对象 + 生效范围/期限。命令永远只是「触发」或「单事件的对象」，绝不进预授权门。
//
// 门控：**设立 ②③④ 走操作密码门**（requireOpPassword，复用）；
// **①单事件放行 / 拒绝 / 撤销 ②③④ 免门**（看清即批 / 撤销即断，不阻碍收回授权）。全部动作入审计（免门 ≠ 隐形）。
//
// owner scope（越权 403/404）：一律以已验签 webActor 为 owner；ListPending/List*/Get* 都按 owner 过滤，
// 待授权事件的 resolve 先校验归属（B 非 owner 无法批 / 拒 A 的事件）。
//
// 「允许这次」执行语义（我方定稿）：批准一个 PendingEvent → SettlePending(allow_once) 原子结清并装 grant（同元组、单次消费、
// 短 TTL 的一次性 grant）。agent 收到 op_password_required 后**重试**（工具描述提示）→ Decide 命中
// 一次性 grant → 放行一次 → 消费掉。「始终允许此类命令」= 过操作密码设 ②command_rule（覆盖今后同类，含这一次）。

// pushAuthzPending 撞门生成待授权事件时，定向推给发起 owner 的本人网页（旧版网页的授权中心红点乐观 +1；
// 网页改收不带原文的 decision.updated，这一帧只为还开着的旧页面保留）。
// 三段式红线：WS 仅加速，真计数以 REST GET /v1/authz/pending 为准（web 重连 refetch 纠偏）。
// owner 为空 / dev 逃生身份 → 不推（无真实归属，避免误投）。
func (a *App) pushAuthzPending(owner string, ev *PendingEvent) {
	if ev == nil || a.hub == nil || owner == "" || isDevEscapeActor(owner) {
		return
	}
	f, err := wire.NewFrame(wire.TypeAuthzPendingNew, wire.AuthzPendingEvent{
		ID:            ev.ID,
		OriginMachine: ev.OriginMachine,
		TargetMachine: ev.TargetMachine,
		Action:        ev.Action,
		Command:       ev.Command,
		CreatedAt:     ev.CreatedAt,
	})
	if err != nil {
		return
	}
	// 帧里带着匹配原文：只给本人网页连接（精确 owner + userWeb），委托票、daemon 不收（汇流 SR2-2）。
	a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return c.userWeb && c.actor == owner })
}

// ── 视图 DTO（camelCase 对前端契约）──

type authzPendingDTO struct {
	TargetAgent   string    `json:"targetAgent,omitempty"`
	AgentName     string    `json:"agentName,omitempty"`
	ID            string    `json:"id"`
	OriginMachine string    `json:"originMachine"`
	TargetMachine string    `json:"targetMachine"`
	Action        string    `json:"action"`
	Command       string    `json:"command"`
	CreatedAt     time.Time `json:"createdAt"`
}

type authzRuleDTO struct {
	OriginMachine string    `json:"originMachine"`
	TargetMachine string    `json:"targetMachine"`
	Action        string    `json:"action"`
	Command       string    `json:"command"`
	CreatedAt     time.Time `json:"createdAt"`
}

type authzDelegationDTO struct {
	ControllerMachine string     `json:"controllerMachine"`
	TargetMachine     string     `json:"targetMachine"`
	Expiry            *time.Time `json:"expiry,omitempty"` // nil = 长期
	CreatedAt         time.Time  `json:"createdAt"`
	// Provenance —— 来源形态：authz-center=手动设立/审批「始终允许」；attach-linked=接管联动。
	// web 据此标注每行从哪来（帮助用户理解「常设」区块的行）。缺省空按 authz-center 对待。
	Provenance string `json:"provenance,omitempty"`
}

type authzFleetUnlockDTO struct {
	Unlocked  bool       `json:"unlocked"`
	Expiry    *time.Time `json:"expiry,omitempty"` // nil = 长期（直到锁定）
	CreatedAt *time.Time `json:"createdAt,omitempty"`
}

// ── ① 单事件待授权 ──

// getAuthzPending 列 owner 当前未过期待授权事件（免门；红点权威纠偏源）。
// 授权中心列表分页：?q&limit&offset + total（对齐委派/归档范式）。
// 数据集为 owner-scoped 内存全集（规则/委派/待授权量级小、审计窗口有上限），handler 层过滤分页即可。
const authzPageMax = 100

// matchQ 报告若干字段拼接后是否命中关键字（大小写不敏感子串）。
func matchQ(q string, fields ...string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return true
	}
	return strings.Contains(strings.ToLower(strings.Join(fields, "\n")), q)
}

func (a *App) getAuthzPending(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, authzPageMax)
	events := a.crossAuthz.ListPending(owner)
	out := make([]authzPendingDTO, 0, len(events))
	for _, ev := range events {
		if !matchQ(p.Q, ev.OriginMachine, ev.TargetMachine, ev.Action, ev.Command) {
			continue
		}
		displayCommand, targetAgent := ev.Command, ""
		agentName := a.agentRequesterName(c.Request.Context(), owner, ev.OriginMachine)
		if agentName != "" {
			var args map[string]string
			if json.Unmarshal([]byte(ev.Command), &args) == nil {
				for _, key := range []string{"command", "prompt", "path"} {
					if args[key] != "" {
						displayCommand = args[key]
						break
					}
				}
				targetAgent = args["agent"]
			}
		}
		out = append(out, authzPendingDTO{
			AgentName: agentName, TargetAgent: targetAgent, ID: ev.ID, OriginMachine: ev.OriginMachine, TargetMachine: ev.TargetMachine,
			Action: ev.Action, Command: displayCommand, CreatedAt: ev.CreatedAt,
		})
	}
	page, total := pageSlice(out, p)
	c.JSON(http.StatusOK, gin.H{"pending": page, "total": total, "limit": p.Limit, "offset": p.Offset})
}

// authzPendingOwned 取 owner 名下某待授权事件（越权归属校验：非本人事件视作不存在）。
func (a *App) authzPendingOwned(owner, id string) (PendingEvent, bool) {
	for _, ev := range a.crossAuthz.ListPending(owner) {
		if ev.ID == id {
			return ev, true
		}
	}
	return PendingEvent{}, false
}

// authzPendingLost 回结清输家（[汇流 DC-5a · SR-1]）：事件在本次核对之后被另一端先一步处理，或刚好过期。
// 输家零授权副作用、不唤醒、不记成功审计；前端按码给人话并重新拉列表。
func authzPendingLost(c *gin.Context) {
	c.JSON(http.StatusConflict, gin.H{"error": "authz_not_pending"})
}

// postAuthzAllowOnce ①「允许这次」（免门）：原子结清 + 装一次性精确 grant（agent 重试即放行一次并消费）。
func (a *App) postAuthzAllowOnce(c *gin.Context) {
	owner := webActor(c)
	id := c.Param("id")
	if _, ok := a.authzPendingOwned(owner, id); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "待授权事件不存在或已过期"})
		return
	}
	// 结清与装 grant 在 store 的同一个临界区里：并发的拒绝 / 再次允许 / 过期只有一个赢家。
	ev, ok := a.crossAuthz.SettlePending(owner, id, PendingSettleAllowOnce, a.authzOnceTTL)
	if !ok {
		authzPendingLost(c)
		return
	}
	// 唤醒同元组的 park 挂起项：重跑 dispatchRemoteWrite 授权闸（此刻命中上面装的 onceGrant
	// → 放行路由下发目标机回真结果）。装 grant 在前、唤醒在后——保证重跑 Decide 一定看得到 grant。
	a.wakeParkedApprove(ev.Req())
	a.logAudit(c, AuditEntry{
		Kind: AuditAuthzAllowOnce, Actor: owner, MachineID: ev.TargetMachine,
		Target: textx.TruncForAudit(ev.Command), Result: "ok",
		Detail: authzRouteDetail(ev.OriginMachine, ev.TargetMachine, ev.Action) + " · 允许这次（一次性）",
	})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// postAuthzReject ①「拒绝」（免门）：原子结清作废该事件 + 审计 denied。agent 侧诚实收到拒绝（重试仍撞门）。
func (a *App) postAuthzReject(c *gin.Context) {
	owner := webActor(c)
	id := c.Param("id")
	if _, ok := a.authzPendingOwned(owner, id); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "待授权事件不存在或已过期"})
		return
	}
	ev, ok := a.crossAuthz.SettlePending(owner, id, PendingSettleReject, 0)
	if !ok {
		authzPendingLost(c)
		return
	}
	// 唤醒挂在这个事件下的 park 挂起项 → 回终态 RemoteStatusRejected（agent 明确「已拒绝勿重试」，
	// 区别于超时/仍待批的 op_password_required 可重试）。只取 pendingID 相符的实例（[汇流 DC-5b · V2-2]）。
	a.wakeParkedReject(ev)
	a.logAudit(c, AuditEntry{
		Kind: AuditAuthzReject, Actor: owner, MachineID: ev.TargetMachine,
		Target: textx.TruncForAudit(ev.Command), Result: "denied",
		Detail: authzRouteDetail(ev.OriginMachine, ev.TargetMachine, ev.Action) + " · 拒绝",
	})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// postAuthzAlways ②「始终允许此类命令」（**过操作密码门**）：原子结清 + 设 command_rule（今后同路由同命令原文
// 自动放行，含这一次）。这是把一次放行升级为常设（高权），故须操作密码。
func (a *App) postAuthzAlways(c *gin.Context) {
	owner := webActor(c)
	id := c.Param("id")
	if _, ok := a.authzPendingOwned(owner, id); !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "待授权事件不存在或已过期"})
		return
	}
	// 操作密码门：未在放行窗口内 → 401 op_password_required（前端弹设置/校验、通过后重发）。**在设规则副作用前**，401 零副作用可安全重放。
	if !a.requireOpPassword(c, owner) {
		return
	}
	// 过门后才结清：门前核对到的事件可能在验密码期间被拒绝或过期——那时这里是输家，规则一条不设（含不写库）。
	ev, ok := a.crossAuthz.SettlePending(owner, id, PendingSettleAlways, 0)
	if !ok {
		authzPendingLost(c)
		return
	}
	// 规则装好、结清成功后按精确元组唤醒（[汇流 DC-5b · Q2]）：挂起的调用重跑当前全部授权门，不必空等等待窗。
	a.wakeParkedApprove(ev.Req())
	a.logAudit(c, AuditEntry{
		Kind: AuditAuthzRule, Actor: owner, MachineID: ev.TargetMachine,
		Target: textx.TruncForAudit(ev.Command), Result: "ok",
		Detail: authzRouteDetail(ev.OriginMachine, ev.TargetMachine, ev.Action) + " · 设命令规则（始终允许）",
	})
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// ── ② 命令规则 ──

func (a *App) getAuthzRules(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, authzPageMax)
	rules := a.crossAuthz.ListCommandRules(owner)
	out := make([]authzRuleDTO, 0, len(rules))
	for _, r := range rules {
		if !matchQ(p.Q, r.OriginMachine, r.TargetMachine, r.Action, r.Command) {
			continue
		}
		out = append(out, authzRuleDTO{
			OriginMachine: r.OriginMachine, TargetMachine: r.TargetMachine,
			Action: r.Action, Command: r.Command, CreatedAt: r.CreatedAt,
		})
	}
	page, total := pageSlice(out, p)
	c.JSON(http.StatusOK, gin.H{"rules": page, "total": total, "limit": p.Limit, "offset": p.Offset})
}

// deleteAuthzRule 撤 ②命令规则（免门，撤销即断）+ 审计。
func (a *App) deleteAuthzRule(c *gin.Context) {
	owner := webActor(c)
	var req struct {
		OriginMachine string `json:"originMachine"`
		TargetMachine string `json:"targetMachine"`
		Action        string `json:"action"`
		Command       string `json:"command"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求体无效"})
		return
	}
	removed := a.crossAuthz.RevokeCommandRule(owner, req.OriginMachine, req.TargetMachine, req.Action, req.Command)
	if removed {
		a.logAudit(c, AuditEntry{
			Kind: AuditAuthzRule, Actor: owner, MachineID: req.TargetMachine,
			Target: textx.TruncForAudit(req.Command), Result: "revoked",
			Detail: authzRouteDetail(req.OriginMachine, req.TargetMachine, req.Action) + " · 撤销命令规则",
		})
	}
	c.JSON(http.StatusOK, gin.H{"revoked": removed})
}

// ── ③ 点对点委派 ──

func (a *App) getAuthzDelegations(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, authzPageMax)
	ds := a.crossAuthz.ListDelegations(owner)
	out := make([]authzDelegationDTO, 0, len(ds))
	for _, d := range ds {
		if !matchQ(p.Q, d.ControllerMachine, d.TargetMachine) {
			continue
		}
		// 临时接管放行（attach-linked）不进「常设」区块——它随会话/接入终结收回，属 attach 侧临时态，
		// 不是用户设立的常设授权。只列持久形态（手动设立 authz-center / 接入审批「始终允许」attach-approved）。
		if d.Provenance == DelegationAttachLinked {
			continue
		}
		dto := authzDelegationDTO{ControllerMachine: d.ControllerMachine, TargetMachine: d.TargetMachine, CreatedAt: d.CreatedAt, Provenance: d.Provenance}
		if !d.Expiry.IsZero() {
			e := d.Expiry
			dto.Expiry = &e
		}
		out = append(out, dto)
	}
	page, total := pageSlice(out, p)
	c.JSON(http.StatusOK, gin.H{"delegations": page, "total": total, "limit": p.Limit, "offset": p.Offset})
}

// getAuthzAttachLinks 列本 owner 当前的**会话级临时接入**（`attach-linked` 委派）。
//
// 与 getAuthzDelegations（只列持久 authz-center/attach-approved）**互补**：一个列常设、一个列临时。
// 临时接入随会话/接入终结被回收、不落库、不进「常设」列表——但用户此前**完全看不到**它们的存在，
// 更无从得知去哪转常设。本端点把它们列出来（web 单独区块标「临时·随会话回收」+「转为常设」入口）。
// owner 严格过滤（同 getAuthzDelegations，绝不列他人的）。
func (a *App) getAuthzAttachLinks(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, authzPageMax)
	ds := a.crossAuthz.ListDelegations(owner)
	out := make([]authzDelegationDTO, 0)
	for _, d := range ds {
		if d.Provenance != DelegationAttachLinked { // 只列临时接管联动（与「常设」端点镜像互补）
			continue
		}
		if !matchQ(p.Q, d.ControllerMachine, d.TargetMachine) {
			continue
		}
		dto := authzDelegationDTO{ControllerMachine: d.ControllerMachine, TargetMachine: d.TargetMachine, CreatedAt: d.CreatedAt, Provenance: d.Provenance}
		if !d.Expiry.IsZero() {
			e := d.Expiry
			dto.Expiry = &e
		}
		out = append(out, dto)
	}
	page, total := pageSlice(out, p)
	c.JSON(http.StatusOK, gin.H{"attachLinks": page, "total": total, "limit": p.Limit, "offset": p.Offset})
}

// ── ④ 全机群解锁 ──

func (a *App) getAuthzFleetUnlock(c *gin.Context) {
	owner := webActor(c)
	u, ok := a.crossAuthz.GetFleetUnlock(owner)
	dto := authzFleetUnlockDTO{Unlocked: ok}
	if ok {
		created := u.CreatedAt
		dto.CreatedAt = &created
		if !u.Expiry.IsZero() {
			e := u.Expiry
			dto.Expiry = &e
		}
	}
	c.JSON(http.StatusOK, dto)
}

// ── 审计（授权中心·审计页签）──

// authzAuditKinds 是授权中心审计页签关心的 kind 集：跨机调用 + 授权动作 + 被拒/被闸拦（越权走 remote.* kind）。
var authzAuditKinds = map[AuditKind]struct{}{
	AuditRemoteExec:       {},
	AuditRemoteAgent:      {},
	AuditRemoteList:       {},
	AuditAuthzAllowOnce:   {},
	AuditAuthzReject:      {},
	AuditAuthzRule:        {},
	AuditAuthzDelegation:  {},
	AuditAuthzFleetUnlock: {},
	AuditAttachOpen:       {}, // 接管其他机：建立接入
	AuditAttachControl:    {}, // 接手 / 交还
	AuditAttachClose:      {}, // 断开收回 / 到期
	AuditAttachRequest:    {}, // agent 主动请求接入
	AuditAttachDenied:     {}, // 接入被拒（R3 / 越权 / 离线）
	AuditDecisionConfirm:  {}, // 本人在手机上的确认：同意、被拒、验票没过
}

// getAuthzAudit 读授权相关审计条目（时间序全量，owner 过滤）：包含本 owner 的授权动作 / 跨机调用，
// **以及针对本 owner 机器的越权尝试**（Actor≠owner 但 MachineID 属本 owner，设计 「他人·已拒·越权」）。
// 口径：kind ∈ authzAuditKinds 且（Actor==owner ∪ MachineID ∈ owner 机群）。dev 逃生不过滤。
func (a *App) getAuthzAudit(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, authzPageMax)
	q, err := a.auditOwnerQuery(owner, true)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "audit_unavailable"})
		return
	}
	for kind := range authzAuditKinds {
		q.Kinds = append(q.Kinds, kind)
	}
	w, ok := auditRequestWindow(c)
	if !ok {
		return
	}
	q.Since, q.Until = w.Since, w.Until
	q.Search, q.Limit, q.Offset = p.Q, p.Limit, p.Offset
	page, total, err := queryAuditPage(a.audit, q)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "audit_unavailable"})
		return
	}
	if page == nil {
		page = []AuditEntry{}
	}
	c.JSON(http.StatusOK, gin.H{"entries": page, "total": total, "limit": p.Limit, "offset": p.Offset})
}

// ── 辅助 ──

// authzRouteDetail 拼审计路由摘要（origin ▶ target · 动作中文）。
func authzRouteDetail(origin, target, action string) string {
	return origin + " ▶ " + target + " · " + authzActionLabel(action)
}

// authzActionLabel 把动作码映射到审计可读中文。
func authzActionLabel(action string) string {
	switch action {
	case wire.RemoteActionExec:
		return "远程 Shell"
	case wire.RemoteActionAgent:
		return "委派任务"
	case wire.RemoteActionFilePut:
		return "跨机写文件"
	case wire.RemoteActionFileRead:
		return "跨机读文件"
	case wire.RemoteActionDebugPage:
		return agenttext.T(agenttext.ZH, "notify.event.authz.action.debug_page", nil)
	default:
		return action
	}
}
