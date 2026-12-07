package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// getMachineMergePreview 是 GET /v1/machines/:from/merge-preview?into=。
func (a *App) getMachineMergePreview(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	preview, err := a.buildMachineMergePreview(c.Request.Context(), owner, c.Param("id"), strings.TrimSpace(c.Query("into")))
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	c.JSON(http.StatusOK, preview)
}

// postMachineMerge 是 POST /v1/machines/:from/merge {into, previewHash, idemKey}。
// 旧电脑一律只认离线；网页本人与卡走同一个执行函数，重复提交按结果判断幂等。
func (a *App) postMachineMerge(c *gin.Context) {
	var req struct {
		Into        string `json:"into"`
		PreviewHash string `json:"previewHash"`
		IdemKey     string `json:"idemKey"`
	}
	if c.ShouldBindJSON(&req) != nil || strings.TrimSpace(req.Into) == "" || strings.TrimSpace(req.PreviewHash) == "" || !ids.ValidIdemKey(req.IdemKey) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireOpPassword(c, owner) {
		return
	}
	out, err := a.mergeOfflineMachine(c.Request.Context(), machineMergeRequest{
		Owner: owner, From: c.Param("id"), Into: req.Into, PreviewHash: req.PreviewHash,
	})
	if err != nil {
		writeMachineIdentityError(c, a.log, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"merged": out.Merged, "into": out.Into, "sessions": out.Sessions})
}

// openMachineMergeCard 为一次离线合并开一张 mg_ 确认卡（同一份预览已有等待中的卡就复用）。
func (a *App) openMachineMergeCard(ctx context.Context, owner, askerCredential, askerName, from, into string) (AgentDecision, machineMergePreview, error) {
	preview, err := a.buildMachineMergePreview(ctx, owner, from, into)
	if err != nil {
		return AgentDecision{}, preview, err
	}
	if !a.machineAuthoritativelyOffline(preview.From.ID) {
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
		if strings.HasPrefix(d.ID, "mg_") && d.MachineID == from && d.Context == string(raw) {
			return d, preview, nil
		}
	}
	now := time.Now().UTC()
	exp := now.Add(machineIdentityCardTTL)
	d := AgentDecision{
		ID:    "mg_" + digest.JSON([]string{owner, from, into, preview.PreviewHash, now.Format(time.RFC3339Nano)})[:24],
		Owner: owner, MachineID: from, AskerCredential: askerCredential, AskerName: textx.TruncRunes(askerName, 60),
		Question: "要把「" + preview.From.Name + "」合并到「" + preview.Into.Name + "」吗？", Context: string(raw), Persistent: true,
		CreatedAt: now, ExpiresAt: &exp,
	}
	card, inserted, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return AgentDecision{}, preview, errMachineUnavailable
	}
	if inserted {
		a.broadcastDecision(owner, card)
		a.emitDecisionEvent(owner, card, sessiontools.EventDecisionRequested)
	}
	return card, preview, nil
}

// confirmMachineMergeCard 用卡上冻结的预览指纹执行合并：事实变了就回 preview_stale。
func (a *App) confirmMachineMergeCard(ctx context.Context, owner string, card AgentDecision) error {
	var frozen machineMergePreview
	if json.Unmarshal([]byte(card.Context), &frozen) != nil || frozen.From.ID == "" || frozen.Into.ID == "" || frozen.PreviewHash == "" {
		return errMachineDecisionInvalid
	}
	_, err := a.mergeOfflineMachine(ctx, machineMergeRequest{
		Owner: owner, From: frozen.From.ID, Into: frozen.Into.ID, PreviewHash: frozen.PreviewHash, CardID: card.ID,
	})
	return err
}
