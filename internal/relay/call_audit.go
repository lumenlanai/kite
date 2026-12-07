package relay

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	callAuditTypeHeadless = "headless"
	callAuditTypeApp      = "app"
	callAuditPageMax      = 100

	callAuditCurrentWindow  = 15 * time.Minute
	callAuditBaselineWindow = 60 * time.Minute
)

// callAuditDTO is deliberately metadata-only. Prompt, objective, reply, caller skill, request body,
// response body and credentials have no field here and are never encoded into AuditEntry.Detail.
type callAuditDTO struct {
	At          time.Time `json:"at"`
	Type        string    `json:"type"`
	SourceApp   string    `json:"sourceApp,omitempty"`
	SourceName  string    `json:"sourceName,omitempty"`
	Purpose     string    `json:"purpose,omitempty"`
	Method      string    `json:"method,omitempty"`
	Path        string    `json:"path,omitempty"`
	Status      int       `json:"status,omitempty"`
	MachineID   string    `json:"machineId,omitempty"`
	Agent       string    `json:"agent,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	DurationMs  int64     `json:"durationMs"`
	ProjectID   string    `json:"projectId,omitempty"`
	WorkOrderID string    `json:"workOrderId,omitempty"`
	TaskID      string    `json:"taskId,omitempty"`
	Result      string    `json:"result"`
	ErrorCode   string    `json:"errorCode,omitempty"`
}

type callAuditAnomaly struct {
	Type          string  `json:"type"`
	Reason        string  `json:"reason"`
	Current       int     `json:"current"`
	Failures      int     `json:"failures"`
	BaselinePer15 float64 `json:"baselinePer15"`
}

type callAuditSummary struct {
	WindowMinutes int               `json:"windowMinutes"`
	Total         int               `json:"total"`
	Headless      int               `json:"headless"`
	App           int               `json:"app"`
	Failures      int               `json:"failures"`
	BaselinePer15 float64           `json:"baselinePer15"`
	Anomaly       *callAuditAnomaly `json:"anomaly,omitempty"`
}

func decodeCallAuditEntry(entry AuditEntry) (callAuditDTO, bool) {
	values, err := url.ParseQuery(entry.Detail)
	if err != nil {
		return callAuditDTO{}, false
	}
	dto := callAuditDTO{
		At: entry.At, MachineID: entry.MachineID, Result: defaultAuditResult(entry.Result),
		SourceApp: values.Get("sourceApp"), SourceName: values.Get("sourceName"),
		Purpose: values.Get("purpose"), Method: values.Get("method"), Path: values.Get("path"),
		Agent: values.Get("agent"), ProjectID: values.Get("projectId"),
		WorkOrderID: values.Get("workOrderId"), TaskID: values.Get("taskId"),
		ErrorCode: values.Get("errorCode"),
	}
	dto.Status, _ = strconv.Atoi(values.Get("status"))
	dto.Attempts, _ = strconv.Atoi(values.Get("attempts"))
	dto.DurationMs, _ = strconv.ParseInt(values.Get("durationMs"), 10, 64)
	switch entry.Kind {
	case AuditHeadlessCall:
		dto.Type = callAuditTypeHeadless
	case AuditDelegateContract, AuditAppContract:
		dto.Type = callAuditTypeApp
	default:
		return callAuditDTO{}, false
	}
	return dto, true
}

type callAuditWindowCounts struct {
	total, failures int
}

func buildCallAuditSummary(entries []callAuditDTO, now time.Time) callAuditSummary {
	now = now.UTC()
	currentStart := now.Add(-callAuditCurrentWindow)
	baselineStart := currentStart.Add(-callAuditBaselineWindow)
	current := map[string]callAuditWindowCounts{}
	baseline := map[string]callAuditWindowCounts{}
	for _, entry := range entries {
		if entry.At.After(now) || entry.At.Before(baselineStart) {
			continue
		}
		target := baseline
		if !entry.At.Before(currentStart) {
			target = current
		}
		counts := target[entry.Type]
		counts.total++
		if entry.Result != "ok" {
			counts.failures++
		}
		target[entry.Type] = counts
	}
	summary := callAuditSummary{WindowMinutes: int(callAuditCurrentWindow / time.Minute)}
	for kind, counts := range current {
		summary.Total += counts.total
		summary.Failures += counts.failures
		if kind == callAuditTypeHeadless {
			summary.Headless = counts.total
		} else if kind == callAuditTypeApp {
			summary.App = counts.total
		}
	}
	baselineTotal := baseline[callAuditTypeHeadless].total + baseline[callAuditTypeApp].total
	summary.BaselinePer15 = float64(baselineTotal) / 4

	// Noise control: one page-local aggregate at most. Failures outrank volume spikes. No notification
	// center entry, no global red dot and no external push is produced by these audit kinds.
	for _, kind := range []string{callAuditTypeHeadless, callAuditTypeApp} {
		counts := current[kind]
		baseRate := float64(baseline[kind].total) / 4
		if counts.total >= 10 && counts.failures >= 5 && counts.failures*2 >= counts.total {
			summary.Anomaly = &callAuditAnomaly{
				Type: kind, Reason: "failure_rate", Current: counts.total,
				Failures: counts.failures, BaselinePer15: baseRate,
			}
			return summary
		}
	}
	for _, kind := range []string{callAuditTypeHeadless, callAuditTypeApp} {
		counts := current[kind]
		baseRate := float64(baseline[kind].total) / 4
		absolute, delta := 12, 8.0
		if counts.total >= absolute && float64(counts.total) >= baseRate*3 &&
			float64(counts.total) >= baseRate+delta {
			summary.Anomaly = &callAuditAnomaly{
				Type: kind, Reason: "volume_spike", Current: counts.total,
				Failures: counts.failures, BaselinePer15: baseRate,
			}
			return summary
		}
	}
	return summary
}

func (a *App) getCallAudit(c *gin.Context) {
	owner := webActor(c)
	p := parsePageParams(c, callAuditPageMax)
	typeFilter := strings.TrimSpace(c.Query("type"))
	resultFilter := strings.TrimSpace(c.Query("result"))
	if typeFilter != "" && typeFilter != callAuditTypeHeadless && typeFilter != callAuditTypeApp {
		c.JSON(http.StatusBadRequest, gin.H{"error": "type must be headless or delegate"})
		return
	}

	q := AuditQuery{Kinds: []AuditKind{AuditHeadlessCall, AuditDelegateContract, AuditAppContract}}
	if !isDevEscapeActor(owner) {
		q.Actor = owner
	}
	w, ok := auditRequestWindow(c)
	if !ok {
		return
	}
	q.Since, q.Until = w.Since, w.Until
	rows, err := readAuditEntries(a.audit, q)
	if err != nil {
		auditReadError(c, err)
		return
	}
	all := make([]callAuditDTO, 0, len(rows))
	filtered := make([]callAuditDTO, 0, len(rows))
	for _, row := range rows {
		if row.Kind != AuditHeadlessCall && row.Kind != AuditDelegateContract && row.Kind != AuditAppContract {
			continue
		}
		if !isDevEscapeActor(owner) && row.Actor != owner {
			continue
		}
		dto, ok := decodeCallAuditEntry(row)
		if !ok {
			continue
		}
		all = append(all, dto)
		if typeFilter != "" && dto.Type != typeFilter {
			continue
		}
		if resultFilter != "" && dto.Result != resultFilter {
			continue
		}
		if !matchQ(p.Q, dto.SourceName, dto.SourceApp, dto.Purpose, dto.Method, dto.Path,
			dto.MachineID, dto.Agent, dto.ProjectID, dto.WorkOrderID, dto.TaskID, dto.Result, dto.ErrorCode) {
			continue
		}
		filtered = append(filtered, dto)
	}
	page, total := pageSlice(filtered, p)
	c.JSON(http.StatusOK, gin.H{
		"entries": page, "total": total, "limit": p.Limit, "offset": p.Offset,
		"summary": buildCallAuditSummary(all, time.Now()),
	})
}
