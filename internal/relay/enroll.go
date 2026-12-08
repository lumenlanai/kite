package relay

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/num"
	"github.com/lumenlanai/kite/kit/textx"
)

// 入册（onboard-by-identity）：daemon 走生态设备授权拿到 account JWT 后，凭它向 relay 换取
// **per-machine token + scope**（两层信任：account 认人、relay 发机器凭证）。
//
// 端点 POST /v1/machines/enroll 挂在 webAuth 中间件后——校验过的 account 身份（JWT sub）即 owner。
// 流程：验 account JWT(sub=user) → 建/复用 machine 记录绑该 user → authn.Issue 发 token + scope
//       → 审计 AuditMachineEnroll → 返回 {machineId, token, scope}。
//
// scope 默认 = daemon 自报的 agents、无工作区限制（按入册请求带的 scope 收紧）。token 是接入凭证、
// 绑机器 + scope，可按机器吊销（与既有 onboard API 同一 Authn）。

// enrollRequest 是 daemon 入册请求体。
type enrollRequest struct {
	Reset bool `json:"reset,omitempty"`
	// MachineID 机器标识；空 → relay 生成一个（daemon 收到后落本地）。
	MachineID string `json:"machineId"`
	// Hostname 便于人读的主机名（仅审计 / 展示用）。
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	// Fingerprint 本机稳定指纹：machineId 为空时，relay 据 hash(owner+指纹) 派生
	// **同机恒等** machine_id——同一台机同一账号无论重装 / 换 keyring 多少次都得同一 id，从源头消灭
	// 重复僵尸。空（旧 daemon 不上报）→ 回落随机 uuid，向后兼容。
	Fingerprint string `json:"fingerprint"`
	// Agents daemon 自报本机能驱动的 agent；默认即 token scope 的 agent 白名单。
	Agents []string `json:"agents"`
	// Workspaces 可选：把 scope 进一步收紧到这些工作区前缀（空=不限）。
	Workspaces []string `json:"workspaces"`
	// EnrollRequestID 只在「带接入凭证提交过申请」时出现：带它时 relay 另核
	// 「账号票本人 == 申请 owner」，不符就不签 token（I-E5）。
	EnrollRequestID string `json:"enrollRequestId,omitempty"`
}

// enrollResponse 返回 per-machine 凭证。
type enrollResponse struct {
	MachineID string       `json:"machineId"`
	Token     string       `json:"token"`
	Scope     MachineScope `json:"scope"`
}

// resolveEnrollMachineID 把 daemon 上报身份收敛为正式 machine_id。预检与实际入册必须共用此函数：
// 否则 account 页可能把同机重装误判成第四台，而正式 enroll 又按稳定指纹复用已有槽位。
func (a *App) resolveEnrollMachineID(owner string, req enrollRequest) string {
	if req.Reset {
		id := uuid.New()
		return "m_" + hex.EncodeToString(id[:])
	}
	machineID := strings.TrimSpace(req.MachineID)
	if machineID != "" {
		return machineID
	}
	machineID = deriveMachineID(owner, req.Fingerprint)
	// 无可用指纹时才按同 owner + 同 hostname 的离线条复用；与正式入册既有语义一致。
	if !fingerprintUsable(req.Fingerprint) {
		if reuse := a.reuseOfflineOwnedMachineByHostname(owner, req.Hostname); reuse != "" {
			a.log.Info("enroll 复用同机离线条（源头防重复僵尸）",
				zap.String("owner", owner), zap.String("hostname", strings.TrimSpace(req.Hostname)),
				zap.String("mintedRandom", machineID), zap.String("reused", reuse))
			machineID = reuse
		}
	}
	return machineID
}

// postEnrollPreflight 供 account 在批准 kite-daemon device code 前做产品准入检查。
// 它与正式 enroll 共用机器身份、所有权和 准入检查，但绝不签 token、绑定 owner 或改机群状态。
func (a *App) postEnrollPreflight(c *gin.Context) {
	var req enrollRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": agenttext.T(agenttext.ZH, "enroll.body_invalid", nil)})
			return
		}
	}
	owner := webActor(c)
	if strings.TrimSpace(owner) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	machineID := a.resolveEnrollMachineID(owner, req)
	if !a.guardMachineOwner(c, machineID, owner) {
		return
	}
	if denied, allowed := a.allowHTTPDenial(c, ext.GateMachineEnroll, owner, machineID); !allowed {
		if fingerprintUsable(req.Fingerprint) || strings.TrimSpace(req.MachineID) != "" {
			a.upsertMachineQuotaCard(c.Request.Context(), owner, machineID, req.Hostname, req.OS, denied)
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "machineId": machineID})
}

// postEnroll 凭 account 身份入册一台机器并签发 per-machine token。
func (a *App) postEnroll(c *gin.Context) {
	var req enrollRequest
	// 允许空 body（最简入册）；只在 JSON 畸形时报错。
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": agenttext.T(agenttext.ZH, "enroll.body_invalid", nil)})
			return
		}
	}

	owner := webActor(c) // webAuth 中间件已校验 account JWT，actor = sub（用户 ID）。
	if strings.TrimSpace(owner) == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}

	a.enrollMachine(c, owner, req)
}

// enrollMachine applies the common identity, quota, issuance and audit gates.
func (a *App) enrollMachine(c *gin.Context, owner string, req enrollRequest, serverID ...string) string {
	// machineId 优先用 daemon 上报的（keyring 复用，同一安装内稳定）；为空则据**稳定指纹**派生
	// 同机恒等 id，彻底避免重装 / keyring 丢失时每次铸随机 uuid → 堆离线僵尸。
	machineID := a.resolveEnrollMachineID(owner, req)
	a.identityMu.Lock()
	defer a.identityMu.Unlock()
	unlockMachine := a.lockMachineLifecycle(machineID)
	defer unlockMachine()
	if c.GetBool("teamMemberComputerEnrollment") {
		if m, exists := a.registry.Get(machineID); exists && (m.ContainerID != "" || m.ServerID != "") {
			c.JSON(http.StatusForbidden, gin.H{"error": ext.EnrollCodeInvalid})
			return ""
		}
		if containers := a.Operations(); containers != nil {
			_, err := containers.store.forMachine(c.Request.Context(), machineID)
			if !errors.Is(err, sql.ErrNoRows) {
				if err == nil {
					c.JSON(http.StatusForbidden, gin.H{"error": ext.EnrollCodeInvalid})
				} else {
					c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
				}
				return ""
			}
		}
	}

	// A retired identity cannot be revived by a derived or explicitly supplied ID.
	if a.agentAuth != nil && a.agentAuth.db != nil {
		retired, err := a.machineRetiredCA1(c.Request.Context(), machineID)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": MachineIdentityRequestUnavailable})
			return ""
		}
		if retired {
			c.JSON(http.StatusConflict, gin.H{"error": MachineIdentityRetired})
			return ""
		}
	} else if machine, ok := a.registry.Get(machineID); ok && machine.Retired {
		c.JSON(http.StatusConflict, gin.H{"error": MachineIdentityRetired})
		return ""
	}

	// 接入申请先核本人（I-E5）：带申请号的入册必须由申请 owner 完成；不符时申请作废、
	// 这里不签 token。不带申请号的普通入册不受影响。
	enrollRequestID := strings.TrimSpace(req.EnrollRequestID)
	if enrollRequestID != "" {
		if a.enrolls == nil {
			c.JSON(http.StatusForbidden, gin.H{"error": errEnrollOwnerMismatch.Error()})
			return ""
		}
		if _, err := a.enrolls.bindEnroll(owner, enrollRequestID); err != nil {
			a.logAudit(c, AuditEntry{
				Kind: AuditMachineEnrollRequest, Actor: owner, Target: enrollRequestID,
				Result: "owner_mismatch", Detail: "machine=" + machineID,
			})
			c.JSON(http.StatusForbidden, gin.H{"error": errEnrollOwnerMismatch.Error()})
			return ""
		}
	}

	// 防夺取：machineID 已被他人拥有则拒（多租隔离，不给他人机器铸 token / 改绑 owner）。
	if !a.guardMachineOwner(c, machineID, owner) {
		return ""
	}
	//  原 E1 首接机 step-up 门已摘除：TOTP step-up 前端从未建，
	// prod 默认 required=true 时首次接机在网页端**无从满足**（卡过真实客户 2026-07-03）。定级三级确认「双因素只压
	// 运维层、不压 C 端消费者」，step-up 重构为「操作密码」门并**改挂删机器 / 发起分享**（高危且低频、可事后二次
	// 确认），首接机不再设二次鉴别门（owner 校验 + 配额闸已足）。见 与记忆 kite-stepup-totp-dengbao-deferred。
	// 接机准入由已安装的提供方判断；拒绝时在登记机器之前返回提供方给出的响应。
	if denied, allowed := a.allowHTTPDenial(c, ext.GateMachineEnroll, owner, machineID); !allowed {
		c.Set("enrollmentDenial", denied)
		a.upsertMachineQuotaCard(c.Request.Context(), owner, machineID, req.Hostname, req.OS, denied)
		return ""
	}

	scope := MachineScope{
		Agents:     normalizeList(req.Agents),
		Workspaces: normalizeList(req.Workspaces),
	}
	if c.GetString("containerEnrollment") != "" {
		var err error
		scope, err = a.containerEnrollmentScope(c.Request.Context(), owner, machineID, scope)
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"code": "store_unavailable"})
			return ""
		}
	}
	// 批准完成后不能等 daemon hello 才建机：设备码创建者可能在批准响应前后断线，机器仍须作为
	// offline 权威条保留。先持久化 pending 占位，再签 owner token；token 成功后确认占位，最后发布并广播。
	// Relay 若在前两步之间退出，pending 行不会被下一进程 Hydrate 成“无主机器”。
	placeholderInserted, placeholderErr := a.registry.PrepareEnrollment(machineID, req.Hostname)
	if placeholderErr != nil {
		a.log.Warn("机器离线占位落库失败，拒绝返回会在重启后丢失的入册结果",
			zap.String("machine", machineID), zap.String("owner", owner), zap.Error(placeholderErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": agenttext.T(agenttext.ZH, "enroll.store_prepare_failed", nil)})
		return ""
	}
	// 凭证与 owner 必须同一笔原子落库。旧 Issue→BindOwner 两步中任一步 DB 抖动，都会
	// 返回不可用 token 或留下「有凭证但无主」的跨租开放窗口。
	if a.agentKeys != nil {
		if err := a.agentKeys.registerMachine(c.Request.Context(), machineID, owner); err != nil {
			a.registry.RollbackPreparedEnrollment(machineID, placeholderInserted)
			c.JSON(http.StatusServiceUnavailable, gin.H{"code": "store_unavailable"})
			return ""
		}
		a.hub.CloseDaemon(machineID)
	}
	mt, issueErr := issueOwnedMachineToken(a.authn, machineID, owner, scope)
	if issueErr != nil {
		a.registry.RollbackPreparedEnrollment(machineID, placeholderInserted)
		a.log.Warn("机器 token 签发/绑主失败，拒绝返回不可验证凭证",
			zap.String("machine", machineID), zap.String("owner", owner), zap.Error(issueErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": agenttext.T(agenttext.ZH, "enroll.store_issue_failed", nil)})
		return ""
	}
	if confirmErr := a.registry.ConfirmEnrollment(machineID); confirmErr != nil {
		// owner/token 已落库，不能再删除占位或吊销整机历史 token；保留 pending 行供同 owner 重试确认。
		// pending 行跨重启不可见，不会走“无主机器”兼容放行。
		a.log.Warn("机器 owner/token 已落库但离线占位确认失败，等待同 owner 重试收敛",
			zap.String("machine", machineID), zap.String("owner", owner), zap.Error(confirmErr))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": agenttext.T(agenttext.ZH, "enroll.store_confirm_failed", nil)})
		return ""
	}
	a.registry.PublishEnrollment(machineID, req.Hostname)
	if c.GetBool("teamMemberComputerEnrollment") {
		a.registry.setCloudServerProjection(machineID, "", "")
	}
	if container := c.GetString("containerEnrollment"); container != "" {
		channel := c.GetString("containerEnrollmentChannel")
		a.registry.setContainerProjection(machineID, container, channel)
		a.registry.SetDisplayName(machineID, req.Hostname)
		a.registry.setContainerMachineState(machineID, container, req.Hostname, "starting", channel)
	}
	if len(serverID) > 0 && serverID[0] != "" {
		a.registry.setCloudServerProjection(machineID, serverID[0], "")
	}
	a.observeJourney("device_authorized", owner, machineID, "", "", "completed", "")
	if enrollRequestID != "" && a.enrolls != nil {
		// 入册成功：卡结清为「已接入」，并带上入册得到的 machineId（网页据此跳设备页）。
		a.enrolls.completeEnroll(enrollRequestID, machineID)
		a.logAudit(c, AuditEntry{
			Kind: AuditMachineEnrollRequest, Actor: owner, Target: enrollRequestID,
			Result: "enrolled", Detail: "machine=" + machineID,
		})
	}

	a.logAudit(c, AuditEntry{
		Kind:      AuditMachineEnroll,
		MachineID: machineID,
		Actor:     owner,
		Target:    machineID,
		Result:    "ok",
		Detail:    enrollDetail(req.Hostname, scope),
	})

	//  数据上报：机器接入运营事件（维度走 props，无 web 用户维度不带 anonId）。
	a.sessionObserver().EmitOps(opsEventMachineEnroll, map[string]any{
		"machine_id":  machineID,
		"agent_count": len(scope.Agents),
	})

	// 服务端收尸：入册后清掉与本机**同一物理机的历史遗留重复僵尸条**（早期随机 uuid /
	// 曾丢 keyring 留下的不同 id 离线无 token 条），从根上让用户看不到/编辑不到僵尸、不再存机器设置报 404。
	// 判据保守（离线 + 同 hostname + 无未吊销 token），绝不动有有效 token 的活机。
	_ = a.reapHostnameZombies(machineID, req.Hostname, owner)

	// 入册成功本身就是权威机群事件：daemon 可以晚于批准响应完成 hello，甚至在此之前离线；
	// App/Web 都应立即收敛到同一 offline 条，不靠手动刷新、固定 sleep 或轮询。
	a.broadcastFleet()

	// 首次接机授予 Pro 试用（best-effort）：token 已发、机器已入册，记账失败不回滚接机。
	a.firstEnrollHook(c.Request.Context(), owner)
	a.settleMachineQuotaCard(c.Request.Context(), owner, machineID)

	c.JSON(http.StatusOK, enrollResponse{
		MachineID: mt.MachineID,
		Token:     mt.Token,
		Scope:     mt.Scope,
	})
	return mt.MachineID
}

// enrollmentCapture buffers the existing enrollMachine response until the
// one-time claim commits; a credential is never sent before consumption.
type enrollmentCapture struct {
	gin.ResponseWriter
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *enrollmentCapture) Header() http.Header { return w.header }
func (w *enrollmentCapture) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *enrollmentCapture) WriteHeaderNow() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
}
func (w *enrollmentCapture) Write(p []byte) (int, error)       { w.WriteHeaderNow(); return w.body.Write(p) }
func (w *enrollmentCapture) WriteString(p string) (int, error) { return w.Write([]byte(p)) }
func (w *enrollmentCapture) Status() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}
func (w *enrollmentCapture) Size() int {
	if w.status == 0 {
		return -1
	}
	return w.body.Len()
}
func (w *enrollmentCapture) Written() bool { return w.status != 0 }

var errEnrollServerState = ext.ErrEnrollServerState

var errEnrollCaptured = errors.New("enrollment did not succeed")

// postEnrollCode exchanges an owner-bound one-time code for a machine credential.
func (a *App) postEnrollCode(c *gin.Context) {
	if a.installCodes == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
		return
	}
	if retry := a.installCodes.limiter.retryAfter(c.ClientIP()); retry > 0 {
		c.Header("Retry-After", num.RetryAfterHeader(retry))
		c.Status(http.StatusTooManyRequests)
		return
	}
	var req struct {
		Code string `json:"code"`
		enrollRequest
	}
	if c.ShouldBindJSON(&req) != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": ext.EnrollCodeInvalid})
		return
	}
	// A retired code still identifies its server for lifecycle serialization;
	// it cannot authorize anything and is counted by the ordinary claim gate.
	hint, _, peekErr := a.installCodes.store.PeekActive(c.Request.Context(), req.Code)
	if peekErr != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
		return
	}
	serverUnavailable := false
	if a.hasTeamPolicy() && strings.HasPrefix(hint.TargetID, "pc:") {
		unlock, err := a.teamPolicy().LockMemberDeviceEnrollment(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		defer unlock()
	}
	if hint.Kind == "enroll" && strings.HasPrefix(hint.TargetID, "srv_") {
		if a.serverInventory == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		unlock, lockErr := a.serverInventory.LockServer(c.Request.Context(), hint.TargetID)
		if lockErr != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		defer unlock()
		if !a.serverInventory.Available() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		installing, err := a.serverInventory.ServerInstalling(c.Request.Context(), hint.Owner, hint.TargetID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		serverUnavailable = !installing
	}
	original := c.Writer
	capture := &enrollmentCapture{ResponseWriter: original, header: make(http.Header)}
	defer func() { clear(capture.body.Bytes()) }()
	var attemptedCode ext.DeviceCodeTarget
	_, err := a.installCodes.Claim(c.Request.Context(), c.ClientIP(), req.Code, "enroll", func(tx *sql.Tx, code claimedServerCode) (bool, error) {
		if strings.HasPrefix(code.TargetID, "pc:") {
			if code.TargetID != "pc:"+code.Owner {
				return false, nil
			}
			if a.hasTeamPolicy() {
				enabled, err := a.teamPolicy().TeamComputerEnrollEnabled(c.Request.Context(), code.Owner)
				if err != nil || !enabled {
					return false, err
				}
				c.Set("teamMemberComputerEnrollment", true)
			}
		} else if strings.HasPrefix(code.TargetID, "srv_") {
			if a.serverInventory == nil || !a.serverInventory.Available() {
				return false, errors.New("cloud server store unavailable")
			}
			machineID, err := a.serverInventory.ClaimMachine(c.Request.Context(), code.Owner, code.TargetID)
			if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errEnrollServerState) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			req.MachineID, req.Fingerprint, req.Reset = machineID, "", false
		} else if strings.HasPrefix(code.TargetID, "dc_") {
			accepted, err := a.prepareContainerEnrollment(c, code, &req.enrollRequest)
			if err != nil || !accepted {
				return accepted, err
			}
		} else {
			return false, nil
		}
		c.Writer = capture
		serverID := ""
		if strings.HasPrefix(code.TargetID, "srv_") {
			serverID = code.TargetID
		}
		machineID := a.enrollMachine(c, code.Owner, req.enrollRequest, serverID)
		c.Writer = original
		if capture.Status() < 200 || capture.Status() >= 300 {
			attemptedCode = code
			return false, errEnrollCaptured
		}
		if err := noteEnrollClaim(c.Request.Context(), tx, req.Code, machineID); err != nil {
			return false, err
		}
		return true, nil
	})
	if errors.Is(err, ext.ErrDeviceCodeRateLimited) {
		c.Header("Retry-After", num.RetryAfterHeader(a.installCodes.limiter.retryAfter(c.ClientIP())))
		c.Status(http.StatusTooManyRequests)
		return
	}
	if errors.Is(err, errEnrollCaptured) {
		if capture.Status() == http.StatusPaymentRequired {
			denial, _ := c.Get("enrollmentDenial")
			quota, _ := denial.(*ext.Denial)
			a.noteEnrollQuota(attemptedCode, quota)
		}
		for key, values := range capture.header {
			for _, value := range values {
				c.Writer.Header().Add(key, value)
			}
		}
		c.Status(capture.Status())
		_, _ = c.Writer.Write(capture.body.Bytes())
		return
	}
	if err != nil {
		var invalid *serverCodeFailure
		if errors.As(err, &invalid) {
			status := http.StatusForbidden
			if serverUnavailable {
				status = http.StatusNotFound
			} // ㊲: lifecycle refusal after deletion/rollback.
			c.JSON(status, gin.H{"error": ext.EnrollCodeInvalid})
			return
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": ext.EnrollCodeInvalid})
		return
	}
	for key, values := range capture.header {
		for _, value := range values {
			c.Writer.Header().Add(key, value)
		}
	}
	c.Status(capture.Status())
	_, _ = c.Writer.Write(capture.body.Bytes())
}

// guardMachineOwner 防夺取守门：若 machineID 已被他人（非 actor）拥有，写 403 + 记日志并返回 false；
// 无主（bootstrap / 未绑定）或本人拥有返回 true（放行）。挂在 enroll / onboard / revoke 前，
// 防一个已认证用户对他人机器铸 token / 改绑 owner / 吊销。
//
// dev 逃生模式（webAuth 未启用，actor 退回 header / "web"）无真实身份，不强制所有权（生产 webAuth 必有 sub）。
func (a *App) guardMachineOwner(c *gin.Context, machineID, actor string) bool {
	if code, msg := a.checkMachineOwner(machineID, actor); code != 0 {
		c.JSON(code, gin.H{"error": msg})
		return false
	}
	return true
}

// checkMachineOwner 是 guardMachineOwner 的内部形态（不依赖 HTTP 上下文，网页处理函数与智能体工具共用）：
// 放行返回 (0, "")；否则返回应回的状态码与文案。判定与日志与原守门完全一致。
func (a *App) checkMachineOwner(machineID, actor string) (int, string) {
	actor = strings.TrimSpace(actor)
	if actor == "" || actor == "web" {
		return 0, ""
	}
	owner, ok, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		a.log.Warn("机器 owner 查询失败，防夺取守门 fail-close",
			zap.String("machine", machineID), zap.String("actor", actor), zap.Error(err))
		return http.StatusServiceUnavailable, "机器归属校验暂不可用，请稍后重试"
	}
	if ok && owner != actor {
		a.log.Warn("拒绝越权操作他人机器",
			zap.String("machine", machineID), zap.String("actor", actor), zap.String("owner", owner))
		return http.StatusForbidden, "该机器已被其他用户接入"
	}
	return 0, ""
}

// deriveMachineID 据 owner + 稳定指纹派生**确定性** machine_id：
//   - 同一台机同一账号 → 恒得同一 id（幂等），重装 / keyring 丢失都不换 → machines 表 upsert 同一行、
//     不再堆离线僵尸；
//   - 同一台机不同账号 → 得不同 id（owner 进哈希）→ 保多租隔离，不破 guardMachineOwner 语义；
//   - 无指纹（旧 daemon 不上报）/ 指纹畸形（超长 / 含控制符）→ 回落随机 uuid，向后兼容、不信任畸形输入。
//
// 派生结果 `m_` + sha256(owner\x00fingerprint) 前 32 hex（共 34 字符，过 validMachineID ≤64）。
func deriveMachineID(owner, fingerprint string) string {
	if !fingerprintUsable(fingerprint) {
		return "m_" + uuid.NewString()
	}
	sum := sha256.Sum256([]byte(owner + "\x00" + strings.TrimSpace(fingerprint)))
	return "m_" + hex.EncodeToString(sum[:])[:32]
}

// fingerprintUsable 报告指纹能否用于**确定性**派生：非空且非畸形（未超列宽 / 无控制符）。
// 空（旧 daemon 不上报）/ 畸形 → deriveMachineID 回落随机 uuid，此时 postEnroll 才尝试按 hostname 复用
// 同机离线条防僵尸累积。抽成单一判据供 deriveMachineID 与 postEnroll 共用、避免条件漂移。
func fingerprintUsable(fingerprint string) bool {
	fp := strings.TrimSpace(fingerprint)
	return fp != "" && textx.Bounded(fp, maxIDLen)
}

// normalizeList 去空白 / 空项。
func normalizeList(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// enrollDetail 拼审计摘要。
func enrollDetail(hostname string, scope MachineScope) string {
	parts := []string{}
	if hostname != "" {
		parts = append(parts, "host="+hostname)
	}
	if len(scope.Agents) > 0 {
		parts = append(parts, "agents="+strings.Join(scope.Agents, ","))
	}
	if len(scope.Workspaces) > 0 {
		parts = append(parts, "ws="+strings.Join(scope.Workspaces, ","))
	}
	return strings.Join(parts, " ")
}
