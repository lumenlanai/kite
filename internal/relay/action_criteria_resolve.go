package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_criteria_resolve.go —— 结束行动时就地处理未闭合的达成条件（· C23）。
//
// 三件事只能由用户本人做，智能体凭据写不进来：
//   - 本人确认达成（不带依据也算闭合）：网页 POST /tasks/:id/criteria/:cid/resolve {resolution:"met"}；
//   - 放弃这一条（说明选填）：网页同一接口 {resolution:"dropped"}，或智能体发决策卡请用户答复（request_action_criterion_drop）；
//   - 把项目管理应用判据从本行动移出：网页 POST /tasks/:id/criterion-refs/remove。
// 记号落在条件自己的 closure 上（谁、经哪条路、何时），闭合判定只认带记号的状态。

const (
	overviewOpCriteriaResolve = "criteria.resolve"
	overviewOpCriterionDrop   = "criteria.drop-decision"

	resolveMet     = "met"
	resolveDropped = "dropped"
	resolveHandoff = "handoff"

	// 决策卡：id = av_drop_<行动摘要>_<条件编号>，条件编号可从 id 取回，答复后据此落成 dropped。
	criterionDropIDPrefix = "av_drop_"
)

// criterionDropReissueMax 是同一条件同一版本最多发几轮放弃卡：用户答过「继续保留」或卡被撤下 / 到期后可以再请，但不无限打扰。
const criterionDropReissueMax = 5

// criterionDropDecisionID：卡编号 = 行动摘要 + 条件编号 + 条件版本（+ 第几轮，第 1 轮不写）。
// 带版本是为了落定时能认出「用户看到的就是现在这一版」；条件被改过，旧卡作废，允许发新卡。
func criterionDropDecisionID(t AgentTask, criterionID string, version, round int) string {
	id := criterionDropIDPrefix + digest.JSON([]string{t.Owner, t.ID})[:16] + "_" + criterionID + "_v" + strconv.Itoa(version)
	if round > 1 {
		id += "_" + strconv.Itoa(round)
	}
	return id
}

var criterionDropIDTail = regexp.MustCompile(`^(.+?)_v(\d+)(?:_(\d+))?$`)

// criterionOfDropDecision 从决策卡 id 取回条件编号与发卡时的条件版本；摘要对不上（别的行动、被改过）返回 false。
func criterionOfDropDecision(d AgentDecision) (string, int, bool) {
	rest, ok := strings.CutPrefix(d.ID, criterionDropIDPrefix)
	if !ok || len(rest) < 18 || rest[16] != '_' {
		return "", 0, false
	}
	if rest[:16] != digest.JSON([]string{d.Owner, d.TaskID})[:16] {
		return "", 0, false
	}
	m := criterionDropIDTail.FindStringSubmatch(rest[17:])
	if m == nil {
		return "", 0, false
	}
	version, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], version, true
}

func localCriterionOf(list []ActionCriterion, id string) (ActionCriterion, bool) {
	at := slices.IndexFunc(list, func(c ActionCriterion) bool { return c.ID == id })
	if at < 0 {
		return ActionCriterion{}, false
	}
	return list[at], true
}

// resolveCriterionInput 是一次就地处理。
type resolveCriterionInput struct {
	CriterionID     string
	Resolution      string
	Handoff         *CriterionHandoff // resolution=handoff：去向（另一条行动，或项目管理应用里程碑）和原因
	Evidence        []CriterionEvidence
	Note            string
	ExpectedVersion int
	Key             string
}

// userResolveCriterion：用户本人把一条自有条件标为「本人确认达成」或「放弃」。
// 幂等键沿用档案写接口的 writeKey；同键同参回原结果。
func (a *App) userResolveCriterion(ctx context.Context, owner string, taskID string, in resolveCriterionInput) (criteriaChangeResult, error) {
	actor := codenameActor(false)
	t, err := a.requireWritableTask(ctx, owner, taskID)
	if err != nil {
		return criteriaChangeResult{}, err
	}
	if !ids.ValidIdemKey(in.Key) || in.CriterionID == "" || in.ExpectedVersion <= 0 || strings.HasPrefix(in.CriterionID, "robin:") {
		return criteriaChangeResult{}, errInvalidArguments
	}
	note := strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(note) > criterionNoteMaxRunes {
		return criteriaChangeResult{}, criterionRejected(rejNoteTooLong)
	}
	if err := scanDossierText(note); err != nil {
		return criteriaChangeResult{}, err
	}
	now := time.Now().UTC()
	op := CriteriaOp{Op: criteriaOpStatus, ID: in.CriterionID, ExpectedVersion: &in.ExpectedVersion, Note: &note}
	switch in.Resolution {
	case resolveMet:
		state := criterionMet
		op.State = &state
		op.Closure = &CriterionClosure{Kind: closureAttested, By: decisionByUser, Via: "web", At: now}
		if len(in.Evidence) > 0 {
			for _, e := range in.Evidence {
				if err := a.validateActionFileEvidence(ctx, owner, t.ID, e.URL); err != nil {
					return criteriaChangeResult{}, evidenceRejected(err)
				}
				if err := scanDossierText(e.Label, e.URL); err != nil {
					return criteriaChangeResult{}, err
				}
			}
			op.Evidence = &in.Evidence
		}
	case resolveDropped:
		// 用户本人放弃，说明选填：留空照样放弃，记录只写「你放弃了」，不替用户编理由。
		// （主持代请放弃走决策卡，那条路的理由仍然必填，见 requestActionCriterionDrop。）
		state := criterionDropped
		op.State = &state
		op.Closure = &CriterionClosure{Kind: closureDropped, By: decisionByUser, Via: "web", At: now}
	case resolveHandoff:
		if in.Handoff == nil {
			return criteriaChangeResult{}, errInvalidArguments
		}
		h := *in.Handoff
		h.Reason = strings.TrimSpace(h.Reason)
		if err := a.validateCriterionHandoff(ctx, owner, t.ID, &h); err != nil {
			return criteriaChangeResult{}, err
		}
		state := criterionHandoff
		op.State, op.Handoff, op.Note = &state, &h, nil
	default:
		return criteriaChangeResult{}, errInvalidArguments
	}
	res, err := a.dossier.ApplyCriteria(ctx, CriteriaApply{
		Owner: owner, TaskID: t.ID, Ops: []CriteriaOp{op}, ByKind: actor.Kind, ByID: actor.ID, Now: now,
		Idem:  &WriteKeyClaim{Key: in.Key, Op: overviewOpCriteriaResolve, ArgsSHA: digest.JSON(map[string]any{"id": in.CriterionID, "r": in.Resolution, "n": note, "e": in.Evidence, "h": in.Handoff, "v": in.ExpectedVersion})},
		Guard: TaskGuard{Writable: true},
	})
	if err != nil {
		a.auditOverview(ctx, owner, actor, t.ID, overviewOpCriteriaResolve, "denied", a.dossierErrorCode(err), "key="+in.Key)
		return criteriaChangeResult{}, err
	}
	out := criteriaChangeResult{CriteriaRev: res.CriteriaRev, Applied: len(res.Changes), Replayed: res.Replayed, Revision: t.DossierRev}
	for _, ch := range res.Changes {
		if ch.After != nil {
			out.Items = append(out.Items, *ch.After)
		}
	}
	if res.Replayed {
		return out, nil
	}
	out.Revision = a.refreshOverviewRevision(ctx, t)
	a.auditOverview(ctx, owner, actor, t.ID, overviewOpCriteriaResolve, "ok", "", "key="+in.Key+" "+criteriaChangesSummary(res.Changes))
	for _, ch := range res.Changes {
		if ch.After == nil {
			continue
		}
		line := fmt.Sprintf("你确认「%s」已达成", ch.After.Title)
		switch in.Resolution {
		case resolveDropped:
			line = fmt.Sprintf("你放弃了「%s」", ch.After.Title)
			if note != "" {
				line += "：" + note
			}
		case resolveHandoff:
			line = fmt.Sprintf("你把「%s」转交出去：%s", ch.After.Title, in.Handoff.Reason)
		}
		if _, err := a.appendDossierLog(ctx, t, logKindState, line, actor.writer(), nil); err != nil {
			a.log.Warn("relay: 就地处理条件的运行记录没写进去", zap.String("task", t.ID), zap.String("criterion", ch.After.ID), zap.Error(err))
		}
	}
	return out, nil
}

// userRemoveCriterionRef：用户本人把一条项目管理应用判据从本行动移出。项目管理应用里的判据本身不受影响。
// 移出是纯收窄，不需要再确认范围；以此刻的治理快照为准，不让网页带修订号（读到旧页面也不会误删别的）。
func (a *App) userRemoveCriterionRef(ctx context.Context, owner, taskID string, ref ActionCriterionRef) error {
	t, err := a.requireWritableTask(ctx, owner, taskID)
	if err != nil {
		return err
	}
	g, err := governanceOf(t)
	if err != nil {
		return err
	}
	refs := slices.Clone(g.CriterionRefs)
	at := slices.Index(refs, ref)
	if at < 0 {
		return errors.New("criterion_ref_not_found")
	}
	refs = slices.Delete(refs, at, at+1)
	if refs == nil {
		refs = []ActionCriterionRef{}
	}
	if _, _, err = a.setActionCriterionRefs(ctx, owner, codenameActor(true), t.ID, t.DossierRev, refs); err != nil {
		return err
	}
	a.auditOverview(ctx, owner, codenameActor(true), t.ID, "criteria.ref-remove", "ok", "", "ref="+ref.ID())
	return nil
}

// ── 网页接口 ───────────────────────────────────────────────────────────────

func (a *App) installCriterionResolveRoutes(web *gin.RouterGroup) {
	web.POST("/tasks/:id/criteria/:cid/resolve", a.denyDemoCode("action.criteria.write"), a.postCriterionResolve)
	web.POST("/tasks/:id/criterion-refs/remove", a.denyDemoCode("action.criteria.write"), a.postCriterionRefRemove)
}

func (a *App) postCriterionResolve(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	var req struct {
		Resolution      string            `json:"resolution"`
		EvidenceURL     string            `json:"evidenceUrl"`
		Handoff         *CriterionHandoff `json:"handoff"`
		Note            string            `json:"note"`
		ExpectedVersion int               `json:"expectedVersion"`
		Key             string            `json:"key"`
	}
	if decodeStrictJSONBody(c, 8<<10, &req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	in := resolveCriterionInput{CriterionID: c.Param("cid"), Resolution: req.Resolution, Handoff: req.Handoff, Note: req.Note, ExpectedVersion: req.ExpectedVersion, Key: req.Key}
	if u := strings.TrimSpace(req.EvidenceURL); u != "" {
		in.Evidence = []CriterionEvidence{{URL: u}}
	}
	res, err := a.userResolveCriterion(c.Request.Context(), owner, c.Param("id"), in)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.criteriaReply(c, res)
}

func (a *App) postCriterionRefRemove(c *gin.Context) {
	owner, ok := a.overviewWebOwner(c)
	if !ok {
		return
	}
	var req struct {
		ProjectID   string `json:"projectId"`
		MilestoneID string `json:"milestoneId"`
		Code        string `json:"code"`
		Key         string `json:"key"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil || req.ProjectID == "" || req.MilestoneID == "" || req.Code == "" || !ids.ValidIdemKey(req.Key) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	err := a.userRemoveCriterionRef(c.Request.Context(), owner, c.Param("id"), ActionCriterionRef{ProjectID: req.ProjectID, MilestoneID: req.MilestoneID, Code: req.Code})
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	a.broadcastFleet()
	c.JSON(http.StatusOK, gin.H{"status": "removed"})
}

// ── 智能体：请用户放弃一条条件 ──────────────────────────────────────────────

type criterionDropArgs struct {
	dossierTarget
	CriterionID string `json:"criterionId"`
	Reason      string `json:"reason"`
}

// requestActionCriterionDrop：主持请用户本人决定是否放弃一条条件。只创建本人决策卡，不代答、不放弃；
// 用户答「放弃这条」之后由 settleCriterionDropDecision 落成 dropped。
func (a *App) requestActionCriterionDrop(ctx context.Context, c agentCredential, raw []byte) (any, error) {
	var p criterionDropArgs
	if jsonx.DecodeStrict(raw, &p) != nil || p.CriterionID == "" || len(p.CriterionID) > 32 || strings.HasPrefix(p.CriterionID, "robin:") {
		return nil, errInvalidArguments
	}
	reason := strings.TrimSpace(p.Reason)
	if reason == "" || utf8.RuneCountInString(reason) > criterionNoteMaxRunes {
		return nil, errInvalidArguments
	}
	if err := scanDossierText(reason); err != nil {
		return nil, err
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if err = a.authorizeDossierWrite(t, a.dossierActorOf(c), ""); err != nil {
		return nil, err
	}
	if t.EndedAt != nil {
		return nil, errors.New("action_not_writable")
	}
	list, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	crit, found := localCriterionOf(list, p.CriterionID)
	if !found {
		return nil, errCriterionNotFound
	}
	if closed, _ := localCriterionClosed(crit); closed {
		return nil, errors.New("criterion_already_closed")
	}
	// 同一版条件已有一张还在等答复的卡就回它；用户答过「继续保留」、卡被撤下或到期之后允许再发一轮（有上限）。
	prefix := "主持的理由："
	if c.App != nil {
		loc := a.accountAgentLocaleCtx(ctx, c.Owner)
		name := strings.TrimSpace(c.App.Title)
		if name == "" {
			name = agenttext.T(loc, "action.criterion_drop.unnamed_app", nil)
		}
		prefix = agenttext.T(loc, "action.criterion_drop.reason_prefix", agenttext.P{"app": name})
		if loc == agenttext.EN {
			prefix += " "
		}
	}
	var card AgentDecision
	for round := 1; round <= criterionDropReissueMax; round++ {
		d := AgentDecision{ID: criterionDropDecisionID(t, crit.ID, crit.Version, round), Owner: t.Owner, TaskID: t.ID, SessionID: t.MainSessionID, AskerCredential: c.ID,
			Question: fmt.Sprintf("要放弃「%s」这条达成条件吗？", textx.TruncRunes(crit.Title, 60)), Context: prefix + reason + "\n选择「放弃这条」后，这条不再算这次会话的达成条件，结束会话时不再拦着；记录里会写明是你本人放弃的。",
			Options: relayChoiceLabels("criterion_drop"), Persistent: true, CreatedAt: time.Now().UTC()}
		if sess, ok := a.sessions.Get(t.MainSessionID); ok {
			d.MachineID = sess.MachineID
		}
		var created bool
		if card, created, err = a.decisions.CreateDecision(ctx, d); err != nil {
			return nil, err
		}
		if created {
			a.publishDecisionCard(t, card)
			break
		}
		if card.Status == decisionPending {
			break
		}
		if relayChoiceIs(card, "criterion_drop.drop") && card.ResolvedBy == decisionByUser {
			// 用户已经答了放弃：条件由答复落定，不再发卡。条件还没闭合说明答复当时没能落下（落库失败只记了日志），这里再落一次；
			// 落定以决策号为幂等键，重复调用不会写两遍。
			a.settleCriterionDropDecision(ctx, card)
			break
		}
		if round == criterionDropReissueMax {
			// 这一版条件的几轮卡都没有结果：如实告诉主持，不再打扰用户。
			return map[string]any{"status": card.Status, "answer": card.Answer, "decisionId": card.ID, "actionId": t.ID, "criterionId": crit.ID, "reissueLimit": criterionDropReissueMax}, nil
		}
	}
	if card.Status != decisionPending && relayChoiceIs(card, "criterion_drop.drop") {
		return map[string]any{"status": card.Status, "answer": card.Answer, "decisionId": card.ID, "actionId": t.ID, "criterionId": crit.ID}, nil
	}
	return map[string]any{"status": "needs_user_decision", "decisionId": card.ID, "actionId": t.ID, "criterionId": crit.ID}, nil
}

// settleCriterionDropDecision：决策卡结束时调用。只有用户本人答了「放弃这条」才落；其余（保留、撤下、到期）什么都不改。
// 条件在等答复期间被动过（版本和发卡时不同）或已闭合，就不落——用户当时看到的不是现在这一条。
func (a *App) settleCriterionDropDecision(ctx context.Context, d AgentDecision) {
	cid, askedVersion, ok := criterionOfDropDecision(d)
	if !ok || d.Status != decisionAnswered || d.ResolvedBy != decisionByUser || !relayChoiceIs(d, "criterion_drop.drop") {
		return
	}
	t, err := a.requireWritableTask(ctx, d.Owner, d.TaskID)
	if err != nil {
		a.log.Warn("relay: 放弃条件的决策卡答复后行动不可写", zap.String("decision", d.ID), zap.Error(err))
		return
	}
	list, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
	if err != nil {
		a.log.Warn("relay: 放弃条件的决策卡答复后读不到条件", zap.String("decision", d.ID), zap.Error(err))
		return
	}
	crit, found := localCriterionOf(list, cid)
	if !found {
		return
	}
	if closed, _ := localCriterionClosed(crit); closed {
		return
	}
	if crit.Version != askedVersion {
		a.log.Info("relay: 放弃条件的决策卡答复时条件已变，不落", zap.String("decision", d.ID), zap.Int("askedVersion", askedVersion), zap.Int("version", crit.Version))
		return
	}
	state := criterionDropped
	version := crit.Version
	note := "经决策卡由用户放弃"
	at := time.Now().UTC()
	if d.ResolvedAt != nil {
		at = d.ResolvedAt.UTC()
	}
	_, err = a.dossier.ApplyCriteria(ctx, CriteriaApply{
		Owner: t.Owner, TaskID: t.ID, ByKind: writerDecision, ByID: d.ID, Now: at,
		Ops: []CriteriaOp{{Op: criteriaOpStatus, ID: cid, ExpectedVersion: &version, State: &state, Note: &note,
			Closure: &CriterionClosure{Kind: closureDropped, By: decisionByUser, Via: "decision", At: at}}},
		Idem:  &WriteKeyClaim{Key: d.ID, Op: overviewOpCriterionDrop, ArgsSHA: digest.JSON([]any{cid, version})},
		Guard: TaskGuard{Writable: true},
	})
	if err != nil {
		a.log.Warn("relay: 放弃条件的决策卡答复没能落下", zap.String("decision", d.ID), zap.String("criterion", cid), zap.Error(err))
		return
	}
	a.refreshOverviewRevision(ctx, t)
	if _, err := a.appendDossierLog(ctx, t, logKindState, fmt.Sprintf("你放弃了「%s」", crit.Title), writerDecision+":"+d.ID, nil); err != nil {
		a.log.Warn("relay: 放弃条件的运行记录没写进去", zap.String("decision", d.ID), zap.String("criterion", cid), zap.Error(err))
	}
	a.broadcastFleet()
}

// publishDecisionCard 把一张新建的本人决策卡推给网页、记事件、提醒用户。
func (a *App) publishDecisionCard(t AgentTask, card AgentDecision) {
	a.broadcastDecision(t.Owner, card)
	a.emitDecisionEvent(t.Owner, card, sessiontools.EventDecisionRequested)
	a.emitAttention(attentionEmission{accountID: t.Owner, session: Session{ID: card.SessionID, MachineID: card.MachineID}, kind: AttentionReview, notifType: "review.request", eventID: card.ID})
}
