package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

type intakeSource struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}
type intakeTriage struct {
	RobinProjectID string `json:"robinProjectId,omitempty"`
	MilestoneID    string `json:"milestoneId,omitempty"`
	State          string `json:"state"`
	LaneKey        string `json:"laneKey,omitempty"`
	ExistingLane   bool   `json:"existingLane,omitempty"`
	PlanItemID     string `json:"planItemId,omitempty"`
	MergedInto     string `json:"mergedInto,omitempty"`
	MergedKind     string `json:"mergedKind,omitempty"`
	Reason         string `json:"reason,omitempty"`
	DecisionID     string `json:"decisionId,omitempty"`
}
type actionIntake struct {
	Text     string          `json:"text"`
	Source   intakeSource    `json:"source"`
	Recorder string          `json:"recorder"`
	LaneKey  string          `json:"recordedByLane,omitempty"`
	Triage   intakeTriage    `json:"triage"`
	History  []intakeHistory `json:"history,omitempty"`
}
type intakeHistory struct {
	Triage intakeTriage `json:"triage"`
	Reason string       `json:"reason"`
	By     string       `json:"by"`
	At     time.Time    `json:"at"`
}
type recordIntakeArgs struct {
	dossierTarget
	Text           string       `json:"text"`
	Source         intakeSource `json:"source"`
	IdempotencyKey string       `json:"idempotencyKey"`
}
type intakeLaneInput struct {
	Agent     string      `json:"agent,omitempty"`
	Model     string      `json:"model,omitempty"`
	Effort    string      `json:"effort,omitempty"`
	MachineID string      `json:"machineId,omitempty"`
	Workspace string      `json:"workspace,omitempty"`
	Tier      string      `json:"tier,omitempty"`
	LaneKey   string      `json:"laneKey"`
	Title     string      `json:"title"`
	BriefDoc  string      `json:"briefDoc"`
	Covers    []LaneCover `json:"covers"`
	DependsOn []string    `json:"dependsOn,omitempty"`
}
type triageIntakeArgs struct {
	dossierTarget
	IntakeID        string           `json:"intakeId"`
	ExpectedVersion int              `json:"expectedVersion"`
	Triage          intakeTriage     `json:"triage"`
	Lane            *intakeLaneInput `json:"lane,omitempty"`
	LaneActionID    string           `json:"laneActionId,omitempty"`
	IdempotencyKey  string           `json:"idempotencyKey"`
}

func actionRecordKey(actor dossierActor, op, key string, args any) *WriteKeyClaim {
	return &WriteKeyClaim{Key: "ar_" + digest.JSON([]string{actor.writer(), key}), Op: op, ArgsSHA: digest.JSON(args)}
}

func (a *App) recordIntake(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p recordIntakeArgs
	if jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || !ids.ValidIdemKey(p.IdempotencyKey) || strings.TrimSpace(p.Text) == "" || len(p.Text) > 16000 || strings.TrimSpace(p.Source.Ref) == "" || len(p.Source.Ref) > 1024 {
		return nil, errInvalidArguments
	}
	switch p.Source.Kind {
	case "user_message", "decision", "session", "external":
	default:
		return nil, errInvalidArguments
	}
	if err := scanDossierText(p.Text, p.Source.Ref); err != nil {
		return nil, err
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	lane := ""
	if s, ok := a.sessions.Get(callerSessionOf(c)); ok && s.TaskID == t.ID {
		lane = s.TaskLane
	}
	if err = a.authorizeDossierWrite(t, actor, lane); err != nil {
		return nil, err
	}
	data, err := json.Marshal(actionIntake{Text: p.Text, Source: p.Source, Recorder: actor.writer(), LaneKey: lane, Triage: intakeTriage{State: "pending"}})
	if err != nil {
		return nil, err
	}
	claim := actionRecordKey(actor, "record_intake", p.IdempotencyKey, p)
	r := ActionWorkRecord{Owner: c.Owner, TaskID: t.ID, Kind: "intake", ID: "in_" + digest.JSON([]string{actor.writer(), p.IdempotencyKey})[:24], Data: data}
	return a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: r, Idem: claim, Guard: TaskGuard{Writable: true}, Now: time.Now()})
}

func (a *App) triageIntake(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p triageIntakeArgs
	if jsonx.DecodeStrictMax(raw, &p, 64<<10) != nil || !ids.ValidIdemKey(p.IdempotencyKey) || len(p.IntakeID) > 64 || p.ExpectedVersion < 1 {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	actor := a.dossierActorOf(c)
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return nil, err
	}
	guard := TaskGuard{Writable: true}
	if actor.Kind == dossierActorSession {
		guard.Host = actor.ID
	}
	claim := actionRecordKey(actor, "triage_intake", p.IdempotencyKey, p)
	rows, err := a.dossier.ListActionRecords(ctx, c.Owner, t.ID, "intake")
	if err != nil {
		return nil, err
	}
	var r ActionWorkRecord
	for _, v := range rows {
		if v.ID == p.IntakeID {
			r = v
			break
		}
	}
	if r.ID == "" {
		return nil, errors.New("intake_not_found")
	}
	if p.Triage.State == "to_lane" && r.Version != p.ExpectedVersion {
		// The store checks the original receipt before the version or lane state.
		return a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: r, ExpectedVersion: p.ExpectedVersion, Idem: claim, Guard: guard, PendingIntakeOnly: true, Now: time.Now()})
	}
	var intake actionIntake
	if err = json.Unmarshal(r.Data, &intake); err != nil {
		return nil, err
	}
	if p.Triage.State == "declined" {
		if intake.Triage.State == "declined" && isIntakeDeclineDecision(t.ID, r.ID, intake.Triage.DecisionID) {
			return intakeDeclineReceipt(r, intake.Triage.DecisionID, "intake.decline", "declined"), nil
		}
		if intake.Triage.State == "pending" && p.Triage.DecisionID == "" {
			return a.triageIntakeDecline(ctx, t, c, r, intake, p.ExpectedVersion)
		}
	}
	// The source triage is the durable outbox for a cross-action merge. Repair
	// an interrupted target write before replaying its already committed result.
	if intake.Triage.State == "merged" && intake.Triage.MergedKind == "action" {
		if target, _, ok := splitMergedActionIntake(intake.Triage.MergedInto); ok {
			if _, err := a.mergeIntakeIntoAction(ctx, t, actor, r.ID, intake, target, p.IdempotencyKey); err != nil {
				return nil, err
			}
			if p.Triage.State == "merged" {
				kind, ref, valid := parseIntakeMergeTarget(p.Triage.MergedInto)
				if kind == "action" && valid {
					if canonical, _, ok := splitMergedActionIntake(p.Triage.MergedInto); ok {
						ref = canonical
					}
					if wanted, err := a.resolveIntakeMergeAction(ctx, t, ref); err == nil && wanted.ID == target {
						return r, nil
					}
				}
			}
			return nil, errors.New("intake_already_triaged")
		}
	}
	if intake.Triage.State != "pending" && r.Version == p.ExpectedVersion {
		return nil, errors.New("intake_already_triaged")
	}
	if p.Triage.State == "declined" && p.Triage.DecisionID == "" {
		return nil, errDossierConflict
	}
	if p.LaneActionID != "" {
		if p.Triage.State != "to_lane" || p.Lane != nil {
			return nil, dossierArgError(sessiontools.TriageIntake, argcheck.Problem{
				Path: "laneActionId", Issue: "unexpected", Expected: "only for an existing member of this action",
			})
		}
		if p.LaneActionID != t.ID {
			return nil, hintedError{code: "intake_lane_wrong_action", hint: agenttext.T(agenttext.ZH, "intake_lane.wrong_action", nil)}
		}
	}
	var lane *ActionLane
	existingLaneKey := ""
	if p.Triage.State == "to_lane" {
		if !validLaneKey(p.Triage.LaneKey) || strings.TrimSpace(p.Triage.LaneKey) == "" {
			return nil, dossierArgError(sessiontools.TriageIntake, argcheck.Problem{
				Path: "triage.laneKey", Issue: "invalid", Expected: agenttext.T(agenttext.ZH, "intake_lane.key_required", nil),
			})
		}
		if p.Lane == nil {
			existingLaneKey = p.Triage.LaneKey
		} else if p.Lane.LaneKey != p.Triage.LaneKey {
			return nil, dossierArgError(sessiontools.TriageIntake, argcheck.Problem{
				Path: "lane.laneKey", Issue: "mismatch", Expected: agenttext.T(agenttext.ZH, "intake_lane.key_mismatch", nil),
			})
		}
	}
	if lane, err = a.validateIntakeTriage(ctx, t, p, rows, existingLaneKey != ""); err != nil {
		return nil, err
	}
	intake.Triage = p.Triage
	intake.Triage.ExistingLane = existingLaneKey != ""
	if intake.Triage.State == "to_next" && intake.Triage.RobinProjectID == "" {
		g, err := governanceOf(t)
		if err != nil {
			return nil, err
		}
		intake.Triage.RobinProjectID = g.Binding.soleProjectID()
	}
	r.Data, err = json.Marshal(intake)
	if err != nil {
		return nil, err
	}
	mergeAction := ""
	if intake.Triage.State == "merged" {
		kind, ref, ok := parseIntakeMergeTarget(intake.Triage.MergedInto)
		if ok {
			intake.Triage.MergedKind = kind
			if kind == "action" {
				target, mErr := a.resolveIntakeMergeAction(ctx, t, ref)
				if mErr != nil {
					return nil, mErr
				}
				mergeAction = target.ID
				intake.Triage.MergedInto = mergedActionIntakeRef(target.ID, r.ID)
			} else {
				intake.Triage.MergedInto = kind + ":" + ref
			}
			r.Data, err = json.Marshal(intake)
			if err != nil {
				return nil, err
			}
		}
	}
	rec, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: r, ExpectedVersion: p.ExpectedVersion, Idem: claim, Guard: guard, PendingIntakeOnly: true, NewLane: lane, ExistingLaneKey: existingLaneKey, Now: time.Now()})
	if err == nil && mergeAction != "" {
		if _, mergeErr := a.mergeIntakeIntoAction(ctx, t, actor, r.ID, intake, mergeAction, p.IdempotencyKey); mergeErr != nil {
			return nil, mergeErr
		}
	}
	if lane != nil {
		a.invalidateTaskCA2(lane.TaskID) // 新建了一路，档案修订号前进，分路名缓存随之作废
	}
	return rec, err
}

func (a *App) validateIntakeTriage(ctx context.Context, t AgentTask, p triageIntakeArgs, rows []ActionWorkRecord, existingLane bool) (*ActionLane, error) {
	b, err := json.Marshal(p.Triage)
	if err != nil {
		return nil, err
	}
	if len(b) > 8000 {
		return nil, errInvalidArguments
	}
	if err = scanDossierBytes(b); err != nil {
		return nil, err
	}
	tr := p.Triage
	if tr.State != "to_lane" && p.Lane != nil {
		return nil, errInvalidArguments
	}
	switch tr.State {
	case "to_lane":
		if existingLane {
			return nil, nil // The write checks the lane under the same lock as the intake.
		}
		l := p.Lane
		if l == nil || !validLaneKey(l.LaneKey) || tr.LaneKey != l.LaneKey || strings.TrimSpace(l.Title) == "" || len(l.Title) > 400 || !validDocPath(l.BriefDoc) || len(l.Covers) == 0 || len(l.Covers) > 50 || len(l.DependsOn) > 100 {
			return nil, errInvalidArguments
		}
		raw, err := json.Marshal(l)
		if err != nil {
			return nil, err
		}
		if err = scanDossierBytes(raw); err != nil {
			return nil, err
		}
		g, err := governanceOf(t)
		if err != nil {
			return nil, err
		}
		lane := &ActionLane{Owner: t.Owner, TaskID: t.ID, LaneKey: l.LaneKey, Title: l.Title, BriefDoc: l.BriefDoc, ReportDoc: "报告/" + l.LaneKey + "/报告.md", Status: laneStatusQueued, Contract: &LaneContract{Covers: l.Covers, DependsOn: l.DependsOn}, UpdatedAt: time.Now()}
		if l.Agent != "" || l.Model != "" || l.Effort != "" || l.MachineID != "" || l.Workspace != "" || l.Tier != "" {
			launch := &actionLaunchSpec{Agent: l.Agent, Model: l.Model, Effort: l.Effort, MachineID: l.MachineID, Workspace: l.Workspace, Tier: l.Tier}
			if !launch.valid() {
				return nil, errInvalidArguments
			}
			launch, err = a.canonicalLaunchTier(ctx, t.Owner, launch)
			if err != nil {
				return nil, err
			}
			lane.Contract.Planned = &LaneCarrier{Agent: launch.Agent, Model: launch.Model, Effort: launch.Effort, MachineID: launch.MachineID, Workspace: launch.Workspace, Tier: launch.Tier}
			a.stampCarrier(ctx, t.Owner, lane.Contract.Planned)
		}
		if err = a.validateLaneCoverage(ctx, t, g.Binding, *lane); err != nil {
			return nil, err
		}
		return lane, nil
	case "to_next":
		if tr.PlanItemID == "" || tr.MilestoneID == "" {
			return nil, errors.New("intake_next_requires_robin_plan")
		}
		g, err := governanceOf(t)
		if err != nil {
			return nil, err
		}
		project := tr.RobinProjectID
		if project == "" {
			project = g.Binding.soleProjectID()
		}
		if project == "" {
			return nil, errors.New("intake_next_requires_robin_plan")
		}
		if g.Binding.hasProjects() && !bindingContainsProject(g.Binding, project) {
			return nil, scopeCoverageReceipt(t, g.Binding, ActionCriterionRef{ProjectID: project, MilestoneID: tr.MilestoneID}, "robin_plan_item", "robinProjectId")
		}
		plans, err := a.projectsSource().PlanItems(ctx, t.Owner, "intake_next", project, tr.MilestoneID)
		if err != nil {
			return nil, errRobinUnavailable
		}
		for _, plan := range plans {
			if plan.ID == tr.PlanItemID {
				return nil, nil
			}
		}
		return nil, errLaneCoverageUnresolved
	case "merged":
		if strings.TrimSpace(tr.Reason) == "" || tr.MergedInto == "" || tr.MergedInto == p.IntakeID {
			return nil, errInvalidArguments
		}
		return nil, a.validateIntakeMergeTarget(ctx, t, p.IntakeID, tr.MergedInto, rows)
	case "declined":
		if strings.TrimSpace(tr.Reason) == "" || tr.DecisionID == "" {
			return nil, errors.New("intake_decline_requires_decision")
		}
		d, found, err := a.decisions.GetDecision(ctx, t.Owner, tr.DecisionID)
		if err != nil {
			return nil, err
		}
		if !found || d.TaskID != t.ID || d.Status != decisionAnswered || d.ResolvedBy != decisionByUser || d.IntakeID != p.IntakeID || !relayChoiceIs(d, "intake.decline") {
			return nil, errors.New("intake_decline_requires_decision")
		}
		return nil, nil
	default:
		return nil, errInvalidArguments
	}
}

const intakeDeclineRounds = 8

func intakeDeclineDecisionID(taskID, intakeID string, round int) string {
	parts := []string{taskID, intakeID}
	if round > 0 {
		parts = append(parts, strconv.Itoa(round))
	}
	return "av_intake_" + digest.JSON(parts)[:32]
}

func isIntakeDeclineDecision(taskID, intakeID, decisionID string) bool {
	for round := 0; round < intakeDeclineRounds; round++ {
		if decisionID == intakeDeclineDecisionID(taskID, intakeID, round) {
			return true
		}
	}
	return false
}

func intakeDeclineReceipt(r ActionWorkRecord, decisionID, answer, state string) map[string]any {
	return map[string]any{
		"status": "already_settled", "decisionId": decisionID, "intakeId": r.ID,
		"answer": answer, "triage": map[string]any{"state": state}, "version": r.Version,
	}
}

func (a *App) triageIntakeDecline(ctx context.Context, t AgentTask, c agentCredential, r ActionWorkRecord, intake actionIntake, expectedVersion int) (any, error) {
	for round := 0; round < intakeDeclineRounds; round++ {
		id := intakeDeclineDecisionID(t.ID, r.ID, round)
		card, found, err := a.decisions.GetDecision(ctx, t.Owner, id)
		if err != nil {
			return nil, err
		}
		if !found {
			if r.Version != expectedVersion {
				return nil, errDossierConflict
			}
			card, err = a.requestIntakeDecline(ctx, t, c, r, intake, round)
			if err != nil {
				return nil, err
			}
		}
		if card.Status == decisionPending {
			return map[string]any{"status": "needs_user_decision", "decisionId": id, "intakeId": r.ID}, nil
		}
		if card.ResolvedBy != decisionByUser {
			continue
		}
		switch answer, _ := relayChoiceOf(card); answer {
		case "intake.continue":
			out := intakeDeclineReceipt(r, id, answer, "pending")
			out["hint"] = agenttext.T(a.agentLocaleOf(t.MainSessionID), "intake.kept_by_user", nil)
			return out, nil
		case "intake.decline":
			if err := a.settleIntakeDeclineDecision(ctx, card); err != nil {
				return nil, err
			}
			current, found, err := a.dossier.GetActionRecord(ctx, t.Owner, t.ID, "intake", r.ID)
			if err != nil {
				return nil, err
			}
			var settled actionIntake
			if !found || json.Unmarshal(current.Data, &settled) != nil || settled.Triage.State != "declined" || settled.Triage.DecisionID != id {
				return nil, errDossierConflict
			}
			return intakeDeclineReceipt(current, id, answer, "declined"), nil
		}
	}
	return nil, errors.New("intake_decline_rounds_exhausted")
}

// Association is written with the card, independently of wording and host swaps.
func (a *App) requestIntakeDecline(ctx context.Context, t AgentTask, c agentCredential, r ActionWorkRecord, intake actionIntake, round int) (AgentDecision, error) {
	d := AgentDecision{
		ID: intakeDeclineDecisionID(t.ID, r.ID, round), Owner: t.Owner,
		TaskID: t.ID, IntakeID: r.ID, SessionID: t.MainSessionID,
		AskerCredential: decisionAskerOf(c), Question: "这项新增要求，这次还要做吗？",
		Context: intake.Text, Options: relayChoiceLabels("intake"), Persistent: true, CreatedAt: time.Now().UTC(),
	}
	if s, ok := a.sessions.Get(t.MainSessionID); ok {
		d.MachineID = s.MachineID
	}
	card, created, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return AgentDecision{}, err
	}
	if created {
		a.broadcastDecision(t.Owner, card)
		a.emitDecisionEvent(t.Owner, card, sessiontools.EventDecisionRequested)
		a.emitAttention(attentionEmission{accountID: t.Owner, session: Session{ID: card.SessionID, MachineID: card.MachineID}, kind: AttentionReview, notifType: "review.request", eventID: card.ID})
	}
	return card, nil
}

func (a *App) settleIntakeDeclineDecision(ctx context.Context, d AgentDecision) error {
	if d.IntakeID == "" || d.Status != decisionAnswered || d.ResolvedBy != decisionByUser || !isIntakeDeclineDecision(d.TaskID, d.IntakeID, d.ID) {
		return nil
	}
	answer, _ := relayChoiceOf(d)
	if answer != "intake.decline" && answer != "intake.continue" {
		return nil
	}
	t, found, err := a.TaskEntity().Get(ctx, d.TaskID)
	if err != nil {
		return err
	}
	if !found || t.Owner != d.Owner || t.EndedAt != nil || t.DeletedAt != nil || t.State == actionStateEnded {
		return nil
	}
	rows, err := a.dossier.ListActionRecords(ctx, d.Owner, d.TaskID, "intake")
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.ID != d.IntakeID {
			continue
		}
		var intake actionIntake
		if err := json.Unmarshal(r.Data, &intake); err != nil {
			return err
		}
		if intake.Triage.State != "pending" {
			return nil
		}
		preview := agenttext.P{"intake": textx.TruncRunes(intake.Text, 40)}
		claim := &WriteKeyClaim{Key: d.ID, Op: "intake_decline_settle", ArgsSHA: digest.JSON([]string{r.ID, d.ID})}
		if answer == "intake.continue" {
			entry := newDossierLogEntry(t, logKindDecision, agenttext.T(agenttext.ZH, "intake.continued_log", preview), decisionByUser, []string{d.ID})
			entry.Idem = claim
			_, err := a.dossier.AppendLog(ctx, entry)
			return err
		}
		intake.Triage = intakeTriage{State: "declined", DecisionID: d.ID, Reason: agenttext.T(agenttext.ZH, "intake.declined_by_user", nil)}
		r.Data, err = json.Marshal(intake)
		if err != nil {
			return err
		}
		entry := newDossierLogEntry(t, logKindDecision, agenttext.T(agenttext.ZH, "intake.declined_log", preview), decisionByUser, []string{d.ID})
		_, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: r, ExpectedVersion: r.Version, PendingIntakeOnly: true, Idem: claim, Guard: TaskGuard{Writable: true}, Log: &entry, Now: time.Now()})
		if err != nil && (errors.Is(err, errDossierConflict) || err.Error() == "intake_already_triaged") {
			a.log.Warn("插单拒收结算时插单已变更", zap.String("intake", r.ID), zap.String("decision", d.ID), zap.Error(err))
			return nil
		}
		return err
	}
	return nil
}

// parseIntakeMergeTarget 把 mergedInto 的六种写法拆成 (kind, ref)：
// lane:<路> / intake:<in_…> / todo:<编号> / criterion:<编号> / robin:<项目>:<里程碑>:<判据> / action:<tk_… 或代号>。
// 裸 laneKey 与裸 in_… 仍按 lane / intake 认（旧调用方），其余裸值一律当 lane。
func parseIntakeMergeTarget(raw string) (string, string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	trim := func(prefix string) (string, bool) {
		if strings.HasPrefix(raw, prefix) {
			v := strings.TrimSpace(strings.TrimPrefix(raw, prefix))
			return v, v != ""
		}
		return "", false
	}
	if v, ok := trim("lane:"); ok {
		return "lane", v, true
	}
	if v, ok := trim("intake:"); ok {
		return "intake", v, true
	}
	if v, ok := trim("todo:"); ok {
		return "todo", v, true
	}
	if v, ok := trim("criterion:"); ok {
		return "criterion", v, true
	}
	if v, ok := trim("robin:"); ok {
		if len(strings.Split(v, ":")) == 3 {
			return "robin", v, true
		}
		return "", "", false
	}
	if v, ok := trim("action:"); ok {
		return "action", v, true
	}
	if strings.HasPrefix(raw, "in_") {
		return "intake", raw, true
	}
	return "lane", raw, true
}

func (a *App) intakeMergeFormatsHint(t AgentTask, rows []ActionWorkRecord) string {
	lanes := []string{}
	remaining := 0
	if ls, err := a.dossier.ListLanes(context.Background(), t.Owner, t.ID); err == nil {
		for _, l := range ls {
			if l.Status == "done" || l.Status == "dropped" {
				continue
			}
			if len(lanes) >= 10 {
				remaining++
				continue
			}
			lanes = append(lanes, l.LaneKey)
		}
	}
	if remaining > 0 {
		lanes = append(lanes, agenttext.T(a.agentLocaleOf(t.MainSessionID), "intake.more_lanes", agenttext.P{"count": remaining}))
	}
	_ = rows
	todos := []string{}
	if items, err := a.dossier.ListTodos(context.Background(), t.Owner, t.ID, true); err == nil {
		for _, item := range items {
			if len(todos) >= 10 {
				break
			}
			todos = append(todos, "todo:"+strconv.FormatInt(item.ID, 10))
		}
	}
	return "mergedInto 可写：lane:<路编号>、intake:<in_…>、todo:<编号>、criterion:<编号>、robin:<项目编号>:<里程碑编号>:<判据编号>、action:<tk_… 或代号>；裸 laneKey 与裸 in_… 仍可用。本行动现有路：" + strings.Join(lanes, "、") + "；未完成待办：" + strings.Join(todos, "、")
}

func (a *App) validateIntakeMergeTarget(ctx context.Context, t AgentTask, selfID, raw string, rows []ActionWorkRecord) error {
	kind, ref, ok := parseIntakeMergeTarget(raw)
	if !ok {
		return a.intakeMergeNotFound(t, rows)
	}
	notFound := a.intakeMergeNotFound(t, rows)
	switch kind {
	case "lane":
		if _, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, ref); err != nil {
			return err
		} else if found {
			return nil
		}
		return notFound
	case "intake":
		if ref == selfID {
			return hintedError{code: "intake_merge_into_self", hint: agenttext.T(a.agentLocaleOf(t.MainSessionID), "intake.merge_self", nil)}
		}
		for _, r := range rows {
			if r.ID == ref {
				return nil
			}
		}
		return notFound
	case "todo":
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || id <= 0 {
			return notFound
		}
		todo, found, err := a.dossier.GetTodo(ctx, t.Owner, t.ID, id)
		if err != nil {
			return err
		}
		if !found {
			return notFound
		}
		if todo.State != "open" {
			return errors.New("intake_merge_target_closed")
		}
		return nil
	case "criterion":
		items, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
		if err != nil {
			return err
		}
		for _, item := range items {
			if item.ID == ref {
				return nil
			}
		}
		return notFound
	case "robin":
		parts := strings.Split(ref, ":")
		if len(parts) != 3 {
			return notFound
		}
		milestones, err := a.projectsSource().Milestones(ctx, t.Owner, "intake_merge", parts[0])
		if err != nil {
			return errRobinUnavailable
		}
		for _, m := range milestones {
			if m.ID != parts[1] {
				continue
			}
			for _, c := range m.Criteria {
				if c.Code == parts[2] {
					return nil
				}
			}
		}
		return notFound
	case "action":
		_, err := a.resolveIntakeMergeAction(ctx, t, ref)
		return err
	}
	return notFound
}

// mergeIntakeIntoAction 把源插单并进另一条行动的插单箱：在目标行动新建一条同文插单（幂等键 merge:<源插单号>），
// 源插单记 merged 并指向目标里新插单的编号。重放同一个分拣键不会重复建。
func (a *App) mergeIntakeIntoAction(ctx context.Context, src AgentTask, actor dossierActor, sourceIntakeID string, srcIntake actionIntake, targetRef, idemKey string) (string, error) {
	target, err := a.resolveIntakeMergeAction(ctx, src, targetRef)
	if err != nil {
		return "", err
	}
	key := target.ID
	merged := actionIntake{
		Text:     srcIntake.Text,
		Source:   intakeSource{Kind: "external", Ref: "action:" + src.ID + "/intake:" + sourceIntakeID},
		Recorder: actor.writer(),
		Triage:   intakeTriage{State: "pending"},
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return "", err
	}
	rec := ActionWorkRecord{Owner: target.Owner, TaskID: target.ID, Kind: "intake", ID: "in_" + digest.JSON([]string{"merge", sourceIntakeID})[:24], Data: data}
	existing, readErr := a.dossier.ListActionRecords(ctx, target.Owner, target.ID, "intake")
	if readErr != nil {
		return "", readErr
	}
	for _, old := range existing {
		if old.ID == rec.ID {
			var prior actionIntake
			if json.Unmarshal(old.Data, &prior) != nil || prior.Source.Ref != merged.Source.Ref || prior.Text != merged.Text {
				return "", errDossierConflict
			}
			if prior.Triage.State == "withdrawn" {
				old.Data = data
				if _, err := a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: old, ExpectedVersion: old.Version, Idem: actionRecordKey(actor, "restore_merged_intake", sourceIntakeID+":"+idemKey, []string{src.ID, sourceIntakeID, target.ID}), Guard: TaskGuard{Writable: true, GovernanceJSON: &target.GovernanceJSON}, Now: time.Now()}); err != nil {
					return "", err
				}
			}
			return "action:" + key + "/intake:" + old.ID, nil
		}
	}
	rec, err = a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: rec, Idem: actionRecordKey(actor, "merge_intake", sourceIntakeID, []string{src.ID, sourceIntakeID, target.ID}), Guard: TaskGuard{Writable: true, GovernanceJSON: &target.GovernanceJSON}, Now: time.Now()})
	if err != nil {
		return "", err
	}
	return "action:" + key + "/intake:" + rec.ID, nil
}

func mergedActionIntakeRef(targetID, sourceIntakeID string) string {
	return "action:" + targetID + "/intake:in_" + digest.JSON([]string{"merge", sourceIntakeID})[:24]
}
func splitMergedActionIntake(ref string) (string, string, bool) {
	if !strings.HasPrefix(ref, "action:") {
		return "", "", false
	}
	target, intake, ok := strings.Cut(strings.TrimPrefix(ref, "action:"), "/intake:")
	return target, intake, ok && target != "" && strings.HasPrefix(intake, "in_")
}
func (a *App) resolveIntakeMergeAction(ctx context.Context, src AgentTask, ref string) (AgentTask, error) {
	target, ok := a.taskOf(ref)
	if !ok {
		_, key, err := normalizeCodename(ref)
		if err != nil {
			return AgentTask{}, errors.New("intake_merge_target_not_found")
		}
		var found bool
		target, _, found, err = a.tasks.FindTaskByCodename(ctx, src.Owner, key, time.Now())
		if err != nil || !found {
			return AgentTask{}, errors.New("intake_merge_target_not_found")
		}
	}
	if target.ID == src.ID {
		return AgentTask{}, hintedError{code: "intake_merge_into_self", hint: agenttext.T(a.agentLocaleOf(src.MainSessionID), "intake.merge_self", nil)}
	}
	if target.Owner != src.Owner || target.DeletedAt != nil || target.codenameState() == actionStateEnded {
		return AgentTask{}, errors.New("intake_merge_target_closed")
	}
	return target, nil
}
func mergedIntakeLane(tr intakeTriage) string {
	if tr.State != "merged" || tr.MergedKind != "" && tr.MergedKind != "lane" {
		return ""
	}
	kind, ref, ok := parseIntakeMergeTarget(tr.MergedInto)
	if ok && kind == "lane" {
		return ref
	}
	return ""
}

var intakeMergeValidFormats = []string{"lane:<laneKey>", "intake:<in_id>", "todo:<id>", "criterion:<id>", "robin:<project>:<milestone>:<criterion>", "action:<id-or-codename>"}

type intakeMergeTargetError struct {
	hintedError
	OpenTodos []string
}

func (e intakeMergeTargetError) Unwrap() error { return e.hintedError }
func (a *App) intakeMergeNotFound(t AgentTask, rows []ActionWorkRecord) error {
	refs := []string{}
	if todos, err := a.dossier.ListTodos(context.Background(), t.Owner, t.ID, true); err == nil {
		for _, todo := range todos {
			if len(refs) >= 10 {
				break
			}
			refs = append(refs, "todo:"+strconv.FormatInt(todo.ID, 10))
		}
	}
	return intakeMergeTargetError{hintedError: hintedError{code: "intake_merge_target_not_found", hint: a.intakeMergeFormatsHint(t, rows)}, OpenTodos: refs}
}
