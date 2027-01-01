package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

const scopeMachinesAdmin = "kite:machines.admin"

// machineIdentityCardTTL 是 mr_ / mg_ 卡等本人确认的期限：过了就不能再执行，要重新预览。
const machineIdentityCardTTL = 24 * time.Hour

// writeMachineIdentityError 把身份变更的内部错误翻成稳定的错误码；relay 只回码不回文案。
func writeMachineIdentityError(c *gin.Context, log *zap.Logger, err error) {
	status, code := machineIdentityStatus(err)
	if status == http.StatusServiceUnavailable && log != nil {
		log.Warn("machine identity change unavailable", zap.Error(err))
	}
	c.JSON(status, gin.H{"error": code})
}

func machineIdentityStatus(err error) (int, string) {
	switch {
	case errors.Is(err, errContainerMachineManaged):
		return http.StatusConflict, ContainerMachineManaged
	case errors.Is(err, errIdentityMachineOnline):
		return http.StatusConflict, MachineIdentityMachineOnline
	case errors.Is(err, errMachineTargetNotFound), errors.Is(err, errRetireMissing):
		return http.StatusNotFound, MachineIdentityTargetNotFound
	case errors.Is(err, errRetireForeignToken):
		return http.StatusConflict, MachineIdentityMergeForeignToken
	case errors.Is(err, errMachinePreviewStale):
		return http.StatusConflict, MachineIdentityPreviewStale
	case errors.Is(err, errMachineMergeInvalidInto):
		return http.StatusConflict, MachineIdentityMergeInvalidInto
	case errors.Is(err, errMachineAlreadyMerged):
		return http.StatusConflict, MachineIdentityAlreadyMerged
	case errors.Is(err, errMachineDecisionInvalid):
		return http.StatusConflict, MachineIdentityInvalidConfirmation
	default:
		return http.StatusServiceUnavailable, MachineIdentityRequestUnavailable
	}
}

// removalPresence 由路由固定：只有网页本人（含签名 App）能移除在线电脑，其余入口一律只认离线。
func (a *App) removalPresence(c *gin.Context) machinePresence {
	if a.decisionUser(c, scopeMachinesAdmin) {
		return presenceAllowOnline
	}
	return presenceOfflineOnly
}

// getMachineRemovalPreview 是 GET /v1/machines/:id/removal-preview。
func (a *App) getMachineRemovalPreview(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	preview, err := a.buildMachineRemovalPreview(c.Request.Context(), owner, c.Param("id"))
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

// deleteMachineIdentityContract 是 DELETE /v1/machines/:id。带预览指纹走新契约；
// 都不带（旧网页、没有库的开发形态）仍走原来的永久移除。
func (a *App) deleteMachineIdentityContract(c *gin.Context) {
	hash := strings.TrimSpace(c.Query("previewHash"))
	_, hasKey := c.GetQuery("idemKey")
	_, hasHash := c.GetQuery("previewHash")
	if !hasHash && !hasKey {
		a.deleteMachine(c)
		return
	}
	if hash == "" || !ids.ValidIdemKey(c.Query("idemKey")) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	// 高危不可逆动作：操作密码门在任何副作用之前，401 时可原样重放。
	if !a.requireOpPassword(c, owner) {
		return
	}
	out, err := a.removeOfflineMachine(c.Request.Context(), machineRemovalRequest{
		Owner: owner, MachineID: c.Param("id"), Presence: a.removalPresence(c), PreviewHash: hash,
	})
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"removed": out.Removed, "sessions": out.Sessions, "uninstallHint": "kite-daemon service uninstall"})
}

// openMachineRemovalCard 为一台离线电脑开一张 mr_ 移除确认卡（同一份预览已有等待中的卡就复用）。
// 智能体只能开卡，确认与不同意都只有用户本人能做。
func (a *App) openMachineRemovalCard(ctx context.Context, owner, askerCredential, askerName, machineID string) (AgentDecision, machineRemovalPreview, error) {
	preview, err := a.buildMachineRemovalPreview(ctx, owner, machineID)
	if err != nil {
		return AgentDecision{}, preview, err
	}
	if !a.machineAuthoritativelyOffline(preview.Machine.ID) {
		return AgentDecision{}, preview, errIdentityMachineOnline
	}
	raw, err := json.Marshal(preview)
	if err != nil {
		return AgentDecision{}, preview, errMachineUnavailable
	}
	pending, err := a.decisions.ListDecisions(ctx, owner, true, 200)
	if err != nil {
		return AgentDecision{}, preview, errMachineUnavailable
	}
	for _, d := range pending {
		if strings.HasPrefix(d.ID, "mr_") && d.MachineID == machineID && d.Context == string(raw) {
			return d, preview, nil
		}
	}
	now := time.Now().UTC()
	exp := now.Add(machineIdentityCardTTL)
	d := AgentDecision{
		ID:    "mr_" + digest.JSON([]string{owner, machineID, preview.PreviewHash, now.Format(time.RFC3339Nano)})[:24],
		Owner: owner, MachineID: machineID, AskerCredential: askerCredential, AskerName: textx.TruncRunes(askerName, 60),
		Question: "要移除「" + preview.Machine.Name + "」这台电脑吗？", Context: string(raw), Persistent: true,
		CreatedAt: now, ExpiresAt: &exp,
	}
	card, inserted, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return AgentDecision{}, preview, errMachineUnavailable
	}
	if inserted {
		a.announceDecision(card)
	}
	return card, preview, nil
}

// postMachineIdentityDecisionAnswer 处理 mr_ / mg_ 卡的「确认 / 不同意」。只有用户本人能答；
// 网页确认要过操作密码，应用确认带逐笔确认票。
func (a *App) postMachineIdentityDecisionAnswer(c *gin.Context) {
	id := c.Param("id")
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.decisionUser(c, scopeApprovalsWrite) {
		c.JSON(http.StatusForbidden, gin.H{"error": MachineIdentityDecisionRequiresUser})
		return
	}
	app := !a.isUserWebSession(c)
	var raw []byte
	if app {
		if a.denyDemoCard(c, owner, id) {
			return
		}
		var ok bool
		if raw, ok = readCardBody(c, cardBodyMax); !ok {
			return
		}
	}
	var req struct {
		Action      string `json:"action"`
		PreviewHash string `json:"previewHash"`
	}
	if c.ShouldBindJSON(&req) != nil || (req.Action != "confirm" && req.Action != "reject") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx := c.Request.Context()
	if a.machineIdentityDB() == nil || a.decisions == nil {
		writeMachineIdentityError(c, a.log, errMachineUnavailable)
		return
	}
	card, found, err := a.decisions.GetDecision(ctx, owner, id)
	if err != nil {
		writeMachineIdentityError(c, a.log, errMachineUnavailable)
		return
	}
	if !found {
		writeMachineIdentityError(c, a.log, errMachineDecisionInvalid)
		return
	}
	if req.Action == "reject" {
		a.rejectMachineIdentityCard(c, owner, card)
		return
	}
	var approval *appApproval
	if app {
		var ok bool
		if approval, ok = a.appCardApproval(c, owner, id, raw); !ok {
			return
		}
		var frozen struct {
			PreviewHash string `json:"previewHash"`
		}
		if json.Unmarshal([]byte(card.Context), &frozen) != nil || frozen.PreviewHash == "" {
			writeMachineIdentityError(c, a.log, errMachineDecisionInvalid)
			return
		}
		if req.PreviewHash != frozen.PreviewHash {
			a.replyPreview(c, approval, req.PreviewHash, a.decisionViewOf(card))
			return
		}
	} else if !a.requireOpPassword(c, owner) {
		return
	}
	// 已拒绝、撤下或过期的卡什么都不动：执行函数要到收掉对话和工单之后才认得出来。
	if !machineCardLive(card, time.Now()) {
		writeMachineIdentityError(c, a.log, errMachineDecisionInvalid)
		return
	}
	if approval != nil && !a.consumeConfirm(c, approval.proof) {
		return
	}
	switch {
	case strings.HasPrefix(id, "mr_"):
		err = a.confirmMachineRemovalCard(ctx, owner, card)
	case strings.HasPrefix(id, "mg_"):
		err = a.confirmMachineMergeCard(ctx, owner, card)
	default:
		err = errMachineDecisionInvalid
	}
	if approval != nil {
		outcome := ""
		if err != nil {
			_, outcome = machineIdentityStatus(err)
		}
		a.auditAppResult(c, approval, outcome)
	}
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	a.publishExecutedMachineCard(ctx, owner, id)
	updated, _, _ := a.decisions.GetDecision(ctx, owner, id)
	c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(updated)})
}

// rejectMachineIdentityCard 把卡结成「不同意」。不同意是一种答复，不会动任何电脑；已执行的卡不能再被否掉。
func (a *App) rejectMachineIdentityCard(c *gin.Context, owner string, card AgentDecision) {
	ctx := c.Request.Context()
	if card.Status == decisionAnswered && !machineCardRejected(card) {
		writeMachineIdentityError(c, a.log, errMachineDecisionInvalid)
		return
	}
	if card.Status == decisionPending {
		var err error
		card, _, err = a.finishDecision(ctx, owner, card.ID, decisionAnswered, `{"rejected":true}`, decisionByUser, "machine_identity")
		if err != nil {
			writeMachineIdentityError(c, a.log, errMachineUnavailable)
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(card)})
}

// machineCardLive：还在等本人且没过期，或已经执行过（重发要回原结果）。
func machineCardLive(d AgentDecision, now time.Time) bool {
	switch d.Status {
	case decisionPending:
		return d.ExpiresAt != nil && now.Before(*d.ExpiresAt)
	case decisionAnswered:
		return d.Answer != "" && !machineCardRejected(d)
	}
	return false
}

func machineCardRejected(d AgentDecision) bool {
	var receipt struct {
		Rejected bool `json:"rejected"`
	}
	return json.Unmarshal([]byte(d.Answer), &receipt) == nil && receipt.Rejected
}

// confirmMachineRemovalCard 用卡上冻结的预览指纹执行移除：电脑上的事实变了就回 preview_stale。
func (a *App) confirmMachineRemovalCard(ctx context.Context, owner string, card AgentDecision) error {
	var frozen machineRemovalPreview
	if json.Unmarshal([]byte(card.Context), &frozen) != nil || frozen.Machine.ID == "" || frozen.PreviewHash == "" {
		return errMachineDecisionInvalid
	}
	_, err := a.removeOfflineMachine(ctx, machineRemovalRequest{
		Owner: owner, MachineID: frozen.Machine.ID, Presence: presenceOfflineOnly,
		PreviewHash: frozen.PreviewHash, CardID: card.ID,
	})
	return err
}

// publishExecutedMachineCard 让网页与等事件的智能体看到这张卡已经办完。
func (a *App) publishExecutedMachineCard(ctx context.Context, owner, id string) {
	card, found, err := a.decisions.GetDecision(ctx, owner, id)
	if err != nil || !found {
		return
	}
	a.broadcastDecision(owner, card)
	a.emitDecisionEvent(owner, card, sessiontools.EventDecisionAnswered)
}
