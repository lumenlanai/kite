package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

const machineQuotaPrefix = "qf_"

func (a *App) upsertMachineQuotaCard(ctx context.Context, owner, machineID, hostname, osName string, denial *ext.Denial) {
	if denial == nil || denial.Reason == "" || denial.Limit == nil {
		return
	}
	now := time.Now().UnixMilli()
	hash := sha256.Sum256([]byte(owner + "\x00" + machineID + "\x00" + strconv.FormatInt(now/600000, 10)))
	id := machineQuotaPrefix + hex.EncodeToString(hash[:12])
	options := []string{"machine_quota.manage"}
	if denial.Upgradable {
		options = append(options, "machine_quota.upgrade")
	}
	options = append(options, "machine_quota.dismiss")
	switch osName {
	case "macos", "linux", "windows":
	default:
		osName = ""
	}
	body, _ := json.Marshal(struct {
		Hostname        string `json:"hostname"`
		OS              string `json:"os"`
		Reason          string `json:"reason"`
		MaxMachines     int    `json:"maxMachines"`
		CurrentMachines int    `json:"currentMachines"`
		Upgradable      bool   `json:"upgradable"`
		AttemptAt       int64  `json:"attemptAt"`
	}{
		Hostname: textx.TruncRunes(strings.TrimSpace(hostname), 255), OS: osName, Reason: denial.Reason,
		MaxMachines: denial.Limit.Max, CurrentMachines: denial.Limit.Current, Upgradable: denial.Upgradable,
		AttemptAt: now,
	})
	row, inserted, err := a.recordReviewDecision(ctx, owner, wire.ReviewRequest{
		ReqID: id, MachineID: machineID, Question: "A computer couldn't connect",
		Context: string(body), Options: options, Persistent: true,
	}, "", "")
	if err == nil && !inserted && row.pending() {
		_, err = a.Decisions().UpdatePending(ctx, owner, id, string(body), options)
	}
	if err != nil {
		a.log.Warn("保存电脑名额提醒失败", zap.Error(err))
	}
}

func (a *App) settleMachineQuotaCard(ctx context.Context, owner, machineID string) {
	rows, err := a.Decisions().PendingOwnerDecisions(ctx, owner)
	if err != nil {
		a.log.Warn("读取电脑名额提醒失败", zap.Error(err))
		return
	}
	for _, row := range rows {
		if row.MachineID == machineID && strings.HasPrefix(row.ID, machineQuotaPrefix) {
			if _, _, err := a.finishDecision(ctx, owner, row.ID, decisionWithdrawn, "", "system", "enroll"); err != nil {
				a.log.Warn("撤回电脑名额提醒失败", zap.Error(err))
			}
		}
	}
}

func (a *App) dismissMachineQuotaCard(c *gin.Context, owner, id string) {
	ctx := c.Request.Context()
	decision, found, err := a.decisions.GetDecision(ctx, owner, id)
	switch {
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	case !found:
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	case !decision.pending():
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(decision)})
		return
	}
	decision, changed, err := a.finishDecision(ctx, owner, id, decisionAnswered, "machine_quota.dismiss", decisionByUser, a.decisionViaOfRequest(c))
	switch {
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
	case !changed:
		c.JSON(http.StatusConflict, gin.H{"error": "decision_not_pending", "decision": a.decisionViewOf(decision)})
	default:
		c.JSON(http.StatusOK, gin.H{"decision": a.decisionViewOf(decision)})
	}
}
