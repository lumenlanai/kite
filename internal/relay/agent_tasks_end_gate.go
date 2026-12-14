package relay

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// agent_tasks_end_gate.go —— 结束行动的唯一一道门（· C23 / C24）。
//
// 预览、准备确认票、确认三处跑同一个 taskEndGate，回同一种 blockers 结构：
//   - 全部算完再返回，不短路（条件没闭合 + 缺复盘一次列全）；顺序固定：先条件、后复盘；
//   - relay 只回码和结构化事实，不回给人看的话（服务端没有账号语言）；MCP 另带 hint 给智能体；
//   - 结束本身不依赖任何电脑在线或版本够新（mainReach 只影响「请主对话写」这两个可选项）。

// 结束门的码（blockers[].code）。
const (
	endBlockCriteriaOpen     = "action_criteria_open"
	endBlockRetroMissing     = "retro_missing"
	endBlockRetroRequired    = "retro_required"
	endBlockRetroTarget      = "retro_improvement_target_required"
	endBlockRetroMemNotFound = "retro_memory_not_found"
	endBlockRetroMemStale    = "retro_memory_not_updated"
	endBlockRetroDossierFull = "retro_dossier_full"
)

// 主对话够不够得着（mainReach.reason）与确认环节的码。
const (
	endMainNotRunning     = "main_not_running"
	endMainOffline        = "main_offline"
	endMainUpdateRequired = "main_update_required" // 与 UI-N（C27）共用「这台电脑需更新」；以先合入的那一路定义的码为准
	endMainUnreachable    = "main_unreachable"
	endMainWaitingAnswer  = "main_waiting_answer" // 主对话正停在等用户回答的问题上，此刻送不进话

	endConfirmationExpired = "confirmation_expired"
	endInvalidConfirmation = "invalid_confirmation"
	endActionConflict      = "action_end_conflict"
	endHumanIdentity       = "human_identity_required"
)

// 就地处理入口（blockers[].actions）。
const (
	endActionAskMainRetro = "ask_main_write_retro"
	endActionOpenRetro    = "open_retro"
)

// endBlocker 是一道没过的门。Items 只有条件门有；Missing / InvalidItems / ItemProblems 只有复盘门有。
type endBlocker struct {
	Code         string                    `json:"code"`
	Items        []unclosedActionCriterion `json:"items,omitempty"`
	Path         string                    `json:"path,omitempty"`
	Missing      []string                  `json:"missing,omitempty"`
	InvalidItems []int                     `json:"invalidItems,omitempty"`
	ItemProblems []retroItemProblem        `json:"itemProblems,omitempty"`
	Actions      []string                  `json:"actions"`
	Hint         string                    `json:"hint,omitempty"` // 只有 MCP 出口填（withHints）；网页按码查文案，不读它

	textOverlay    sessiontools.TextOverlay
	allowedTargets string
}

// mainReach 是主对话此刻能不能收到消息。CanAsk 同时要求「结束行动」工具能力与「收消息」能力，先判离线、再判版本。
type mainReach struct {
	CanAsk      bool   `json:"canAsk"`
	Reason      string `json:"reason,omitempty"`
	MachineID   string `json:"machineId,omitempty"`
	MachineName string `json:"machineName,omitempty"`
}

func (a *App) mainReachOf(t AgentTask) mainReach {
	main, ok := a.sessions.Get(t.MainSessionID)
	if !ok || !main.Running || main.TaskID != t.ID {
		return mainReach{Reason: endMainNotRunning}
	}
	r := mainReach{MachineID: main.MachineID, MachineName: a.machineNameOnly(main.MachineID)}
	switch {
	case !a.hub.DaemonOnline(main.MachineID):
		r.Reason = endMainOffline
	case !a.hub.DaemonSupportsEndActionTool(main.MachineID) || !a.hub.DaemonSupportsTermDeliver(main.MachineID):
		r.Reason = endMainUpdateRequired
	default:
		r.CanAsk = true
	}
	return r
}

// taskEndGateResult 是一次算门的结果。Digest 是预览依据的摘要（条件 + 治理快照 + 复盘凭据），确认时不一致就是 action_end_conflict。
type taskEndGateResult struct {
	Blockers []endBlocker
	Reach    mainReach
	Digest   string
	Closure  actionCriteriaClosure
	Retro    actionRetroCheck
}

func (g taskEndGateResult) CanEnd() bool { return len(g.Blockers) == 0 }

// firstCode 给旧客户端的兼容字段 error。
func (g taskEndGateResult) firstCode() string {
	if len(g.Blockers) == 0 {
		return ""
	}
	return g.Blockers[0].Code
}

// taskEndGate 算「这条行动现在能不能结束、为什么不能」。轻量行动（没有代号）没有条件和复盘，blockers 永远为空。
// force：用户本人在网页上选了「强制结束」（只来自网页本人身份，调用方负责核对）。用户在决策卡上选过
// 「强制结束」也算。强制结束一次跳过所有没过的门（条件、复盘），不再一道一道放行；跳过了哪些写进结束记录。
func (a *App) taskEndGate(ctx context.Context, t AgentTask, force bool) (taskEndGateResult, error) {
	out := taskEndGateResult{Reach: a.mainReachOf(t), Closure: actionCriteriaClosure{CanEnd: true, Unclosed: []unclosedActionCriterion{}}}
	if !t.hasCodename() || a.dossier == nil {
		return out, nil
	}
	var forced *forcedEndFact
	if force {
		forced = &forcedEndFact{By: decisionByUser, Via: "web", At: time.Now().UTC()}
	} else {
		card, err := a.forceEndDecision(ctx, t)
		if err != nil {
			return out, err
		}
		forced = card
	}
	closure, err := a.checkActionCriteriaClosure(ctx, t)
	switch {
	case err != nil && forced == nil:
		return out, err
	case err != nil:
		// 强制结束不等项目管理应用：读不到判据也照样结束，只是结束记录里没有判据快照。
		closure = actionCriteriaClosure{CanEnd: false, Unclosed: []unclosedActionCriterion{}}
	}
	out.Closure = closure
	if !closure.CanEnd {
		out.Blockers = append(out.Blockers, endBlocker{
			Code: endBlockCriteriaOpen, Items: closure.Unclosed, Actions: []string{}, textOverlay: a.textOverlay,
		})
	}
	if out.Retro, err = a.checkActionRetro(ctx, t); err != nil && forced == nil {
		return out, err
	}
	if out.Retro.Code != "" && forced == nil {
		b, err := a.retroBlocker(ctx, t, out.Retro, out.Reach)
		if err != nil {
			return out, err
		}
		out.Blockers = append(out.Blockers, b)
	}
	if forced != nil {
		if out.Retro.Code != "" {
			forced.Skipped = append(forced.Skipped, out.Retro.Code)
		}
		for _, b := range out.Blockers {
			forced.Skipped = append(forced.Skipped, b.Code)
		}
		if len(forced.Skipped) > 0 {
			out.Blockers = nil
			out.Retro = actionRetroCheck{Doc: out.Retro.Doc, Forced: forced}
			// 强制结束的依据只有「本人选了强制」：预览到确认之间条件变了也不让用户再核对一遍。
			out.Digest = digest.JSON([]string{"force", forced.DecisionID, t.ID})
			return out, nil
		}
	}
	out.Digest = endGateDigest(t, closure, out.Retro)
	return out, nil
}

// retroBlocker 判断档案系统上限是否还留有足够空间写复盘。
func (a *App) retroBlocker(ctx context.Context, t AgentTask, retro actionRetroCheck, reach mainReach) (endBlocker, error) {
	total, err := a.dossier.DossierBytes(ctx, t.Owner, t.ID)
	if err != nil {
		return endBlocker{}, err
	}
	b := endBlocker{
		Code: retro.Code, Path: actionRetroPath, Missing: retro.Missing, InvalidItems: retro.InvalidItems,
		ItemProblems: retro.ItemProblems, allowedTargets: retro.allowedTargets,
	}
	if total.Active+actionRetroMinBytes > dossierLimits().Ceiling {
		return endBlocker{Code: endBlockRetroDossierFull, Path: actionRetroPath, Actions: []string{}}, nil
	}
	b.Actions = []string{}
	if retro.Code != endBlockRetroMissing {
		b.Actions = append(b.Actions, endActionOpenRetro)
	}
	if reach.CanAsk {
		b.Actions = append(b.Actions, endActionAskMainRetro)
	}
	return b, nil
}

// hintText 是给智能体读的下一步。网页按码查文案、不读它；relay 的网页接口也不带它，只有 MCP 出口用 withHints 补上。
func (b endBlocker) hintText(loc agenttext.Locale) string {
	switch b.Code {
	case endBlockCriteriaOpen:
		return criteriaOpenHint(b.Items, b.textOverlay)
	case endBlockRetroDossierFull:
		return agenttext.T(loc, "runtime.dossier.retro_ceiling", nil)
	}
	return actionRetroCheck{
		Code: b.Code, Missing: b.Missing, InvalidItems: b.InvalidItems, ItemProblems: b.ItemProblems,
		allowedTargets: b.allowedTargets,
	}.Hint(loc)
}

func withHints(bs []endBlocker, loc agenttext.Locale) []endBlocker {
	out := make([]endBlocker, len(bs))
	for i, b := range bs {
		b.Hint = b.hintText(loc)
		out[i] = b
	}
	return out
}

func criteriaOpenHint(items []unclosedActionCriterion, o sessiontools.TextOverlay) string {
	var parts []string
	for _, it := range items {
		title := it.Title
		if title == "" {
			title = it.ID
		}
		reason := "还没有完成"
		switch it.Reason {
		case criterionReasonSourceUnavailable:
			reason = "项目进度暂时读不到，稍后再试"
		case criterionReasonRefMissing:
			reason = "引用的判据已找不到"
		case criterionReasonEvidenceRequired:
			reason = "还缺完成依据"
		case criterionReasonHandoffRequired:
			reason = "还缺转交去向或原因"
		}
		parts = append(parts, "「"+title+"」（"+reason+"）")
	}
	return "还有 " + strconv.Itoa(len(items)) + " 条达成条件没闭合：" + strings.Join(parts, "、") +
		"。自有条件：kite_update_action_criteria_status 标已达成（附依据）或转交，要放弃就用 kite_request_action_criterion_drop 请用户本人决定；" +
		agenttext.T(agenttext.ZH, "runtime.end_gate.referenced_criteria", agenttext.P{
			"criteria": o.Unit("eco.rt.end_gate.robin_criteria", nil),
		})
}

func endGateDigest(t AgentTask, closure actionCriteriaClosure, retro actionRetroCheck) string {
	retroKey := retro.Code
	switch {
	case retro.Doc != nil:
		retroKey = retro.Doc.Path + "@" + strconv.Itoa(retro.Doc.Version) + ":" + retro.Doc.SHA256
	case retro.Forced != nil:
		retroKey = "force:" + retro.Forced.DecisionID
	}
	hash := ""
	if closure.Snapshot != nil {
		hash = closure.Snapshot.CriteriaHash
	}
	return digest.JSON([]string{hash, digest.JSON(t.GovernanceJSON), retroKey})
}

// ── 拒绝出口 ───────────────────────────────────────────────────────────────

// endGateError 是「门没过」：带上全部 blockers，调用方原样回给网页 / MCP。
type endGateError struct{ Gate taskEndGateResult }

func (e *endGateError) Error() string { return e.Gate.firstCode() }

// endMainUnreachableError：用户选了「请主对话写」，可它此刻收不到消息（Reason 是 mainReach.reason）。
type endMainUnreachableError struct{ Reach mainReach }

func (e *endMainUnreachableError) Error() string { return endMainUnreachable }

// endConflictError：确认时门的依据和预览时不一致，带上新的 blockers（可能为空，表示现在能结束了，重新核对即可）。
type endConflictError struct{ Gate taskEndGateResult }

func (e *endConflictError) Error() string { return endActionConflict }

// endStage：被拒发生在哪一步（日志与审计用）。
const (
	endStagePreview = "preview"
	endStagePrepare = "prepare"
	endStageConfirm = "confirm"
)

// endErrorBody 把结束路径上的错误翻成 HTTP 状态与回包。回包永远带 error（第一个码，旧客户端读它）。
func endErrorBody(err error) (int, gin.H, []string) {
	var gate *endGateError
	var reach *endMainUnreachableError
	var conflict *endConflictError
	switch {
	case errors.As(err, &gate):
		return http.StatusConflict, gin.H{"error": gate.Error(), "blockers": gate.Gate.Blockers, "mainReach": gate.Gate.Reach}, blockerCodes(gate.Gate.Blockers)
	case errors.As(err, &reach):
		return http.StatusConflict, gin.H{"error": endMainUnreachable, "reason": reach.Reach.Reason, "mainReach": reach.Reach}, []string{reach.Reach.Reason}
	case errors.As(err, &conflict):
		return http.StatusConflict, gin.H{"error": endActionConflict, "blockers": conflict.Gate.Blockers, "mainReach": conflict.Gate.Reach}, blockerCodes(conflict.Gate.Blockers)
	}
	code := err.Error()
	status := http.StatusConflict
	switch code {
	case "task_not_found":
		status = http.StatusNotFound
	case "request_unavailable":
		status = http.StatusServiceUnavailable
	case "invalid_arguments":
		status = http.StatusBadRequest
	case endHumanIdentity:
		status = http.StatusForbidden
	case errDossierConflict.Error():
		return http.StatusConflict, gin.H{"error": endActionConflict}, nil
	}
	return status, gin.H{"error": code}, nil
}

func blockerCodes(bs []endBlocker) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Code)
	}
	return out
}

// writeTaskEndError 回结束路径上的拒绝，并留痕：每一次被拒（含预览）一条 relay 日志，准备与确认被拒另写一条审计（预览只读，不写审计）。
// 日志只记码和阶段，不记条件标题和正文。
func (a *App) writeTaskEndError(c *gin.Context, actor, taskID, by, stage string, err error) {
	status, body, blockers := endErrorBody(err)
	code, _ := body["error"].(string)
	a.logTaskEndRefusal(actor, taskID, by, stage, code, blockers, err)
	c.JSON(status, body)
}

// logTaskEndRefusal：日志 + 审计，网页和 MCP 两条出口共用。
func (a *App) logTaskEndRefusal(owner, taskID, by, stage, code string, blockers []string, cause error) {
	if a.log != nil {
		a.log.Info("relay: 结束行动被拦下", zap.String("task", taskID), zap.String("code", code), zap.String("by", by), zap.String("stage", stage), zap.Strings("blockers", blockers), zap.NamedError("cause", cause))
	}
	if stage == endStagePreview || a.audit == nil {
		return
	}
	detail := "code=" + code + " stage=" + stage
	if len(blockers) > 0 {
		detail += " blockers=" + strings.Join(blockers, ",")
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskEnd, Actor: owner, Result: "blocked", Detail: "task=" + taskID + " by=" + by + " " + detail})
}
