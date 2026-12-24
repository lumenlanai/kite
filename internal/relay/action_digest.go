package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
)

const actionDigestWakeBytes = 2 << 10
const actionDigestFullBytes = 6 << 10

type actionDigestState struct {
	PendingSubmissions []pendingSubmission `json:"-"`
	Submissions        []ActionWorkRecord  `json:"submissions"`
	Brief              string              `json:"brief"`
	Goal               string              `json:"goal"`
	Binding            actionBindingView   `json:"binding"`
	Criteria           []ActionCriterion   `json:"criteria"`
	Lanes              []resumeLaneView    `json:"lanes"`
	Intakes            []ActionWorkRecord  `json:"intakes"`
	// ModelNames 是成员承载里的模型取值 → 给人看的名字（键为「智能体 + 取值」），摘要文字用它，不露原值。
	ModelNames map[string]string `json:"-"`
}
type pendingSubmission struct {
	SubmissionID string    `json:"submissionId"`
	Version      int       `json:"version"`
	LaneKey      string    `json:"laneKey"`
	Kind         string    `json:"kind"`
	State        string    `json:"state"`
	SubmittedAt  time.Time `json:"submittedAt"`
}
type memberReview struct {
	SubmissionID string `json:"submissionId"`
	Verdict      string `json:"verdict"`
	Note         string `json:"note"`
}

type actionDigest struct {
	PendingSubmissions *[]pendingSubmission `json:"pendingSubmissions,omitempty"`
	LatestReview       *memberReview        `json:"latestReview,omitempty"`
	Changes            []string             `json:"changes,omitempty"`
	Text               string               `json:"text"`
	Cursor             string               `json:"cursor"`
	Unchanged          bool                 `json:"unchanged,omitempty"`
	Truncated          bool                 `json:"truncated,omitempty"`
	CriteriaStatus     string               `json:"criteriaStatus"`
}

func digestModelKey(c *LaneCarrier) string { return c.Agent + "\x00" + c.Model }

func (a *App) projectActionDigest(ctx context.Context, t AgentTask, lane string) (actionDigestState, error) {
	binding, err := a.projectActionBinding(ctx, t)
	if err != nil {
		return actionDigestState{}, err
	}
	return a.projectActionDigestWithBinding(ctx, t, lane, binding)
}

// A resume pack already read its binding. Reuse it for the digest so every
// section describes the same observation, without another network request.
func (a *App) projectActionDigestWithBinding(ctx context.Context, t AgentTask, lane string, binding actionBindingView) (actionDigestState, error) {
	p := actionDigestState{Brief: t.Brief, Binding: binding, Lanes: []resumeLaneView{}, Intakes: []ActionWorkRecord{}, Criteria: []ActionCriterion{}}
	var err error
	if t.GoalDocPath != "" {
		d, ok, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, t.GoalDocPath, 0)
		if err != nil {
			return p, err
		}
		if ok {
			p.Goal = clampUTF8(strings.Join(strings.Fields(string(d.Content)), " "), 600)
		}
	}
	p.Criteria, _, err = a.dossier.ListCriteria(ctx, t.Owner, t.ID)
	if err != nil {
		return p, err
	}

	rows, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
	if err != nil {
		return p, err
	}
	for _, v := range a.projectActionLanes(t, rows, time.Now()) {
		if lane == "" || v.LaneKey == lane {
			p.Lanes = append(p.Lanes, v)
		}
	}
	p.ModelNames = map[string]string{}
	for _, l := range p.Lanes {
		if l.Carrier == nil {
			continue
		}
		for _, c := range []*LaneCarrier{l.Carrier.Actual, l.Carrier.Planned} {
			if c != nil && c.Model != "" {
				if key := digestModelKey(c); p.ModelNames[key] == "" {
					p.ModelNames[key] = a.shownModelWithSnapshot(ctx, t.Owner, c.MachineID, c.Agent, c.Model, c.ModelLabel)
				}
			}
		}
	}
	records, err := a.dossier.ListActionRecords(ctx, t.Owner, t.ID, "intake")
	if err != nil {
		return p, err
	}
	for _, r := range records {
		var intake actionIntake
		if err = json.Unmarshal(r.Data, &intake); err != nil {
			return p, err
		}
		if lane == "" || intake.LaneKey == lane || intake.Triage.LaneKey == lane || mergedIntakeLane(intake.Triage) == lane {
			p.Intakes = append(p.Intakes, r)
		}
		// The relation is owned by the intake triage record. Expose it by an
		// exact join rather than persisting a second mutable list on the lane.
		target := ""
		if intake.Triage.State == "to_lane" {
			target = intake.Triage.LaneKey
		}
		if intake.Triage.State == "merged" {
			target = mergedIntakeLane(intake.Triage)
		}
		for i := range p.Lanes {
			if p.Lanes[i].LaneKey == target {
				p.Lanes[i].IntakeIDs = append(p.Lanes[i].IntakeIDs, r.ID)
			}
		}
	}
	if err = a.projectSubmissions(ctx, t, lane, &p); err != nil {
		return p, err
	}
	return p, nil
}

func digestProgress(p actionDigestState) string {
	if p.Binding.CriteriaStatus == "unavailable" {
		return "判据暂不可读，进度未知"
	}
	total, met, handoff := 0, 0, 0
	if len(p.Binding.Criteria) > 0 {
		for _, c := range p.Binding.Criteria {
			total++
			if c.Met {
				met++
			} else if referenceCriterionClosed(c) && criterionHandedOff(c.Handoff) {
				handoff++
			}
		}
	}
	{
		for _, c := range p.Criteria {
			total++
			if c.State == criterionMet {
				met++
			} else if c.State == criterionHandoff && validCriterionHandoff(c.Handoff) {
				handoff++
			}
		}
	}
	return fmt.Sprintf("判据 %d/%d 已达成、%d 转交、%d 未闭合", met, total, handoff, total-met-handoff)
}

func renderActionDigest(t AgentTask, p actionDigestState, cursor string, maxBytes int) actionDigest {
	goal := p.Goal
	if goal == "" {
		goal = p.Brief
	}
	if goal == "" {
		goal = "目标待补"
	}
	first := fmt.Sprintf("【%s】%s。%s\n", clampUTF8(t.Codename, 120), clampUTF8(goal, 600), digestProgress(p))
	latest := int64(0)
	mark := func(at time.Time) {
		if n := at.UnixNano(); n > latest {
			latest = n
		}
	}
	for _, l := range p.Lanes {
		mark(l.UpdatedAt)
		for _, v := range l.Deliverables {
			mark(v.At)
		}
		for _, v := range l.Reviews {
			mark(v.At)
		}
	}
	for _, r := range p.Intakes {
		mark(r.UpdatedAt)
	}
	for _, r := range p.Submissions {
		mark(r.UpdatedAt)
	}
	hash := kitdigest.JSON([]any{t.ID, p})
	nextCursor := "d1:" + strconv.FormatInt(latest, 10) + ":" + hash
	d := actionDigest{Cursor: nextCursor, CriteriaStatus: p.Binding.CriteriaStatus, Unchanged: cursor == nextCursor}
	parts := strings.Split(cursor, ":")
	if !d.Unchanged && len(parts) == 3 && parts[0] == "d1" {
		after, err := strconv.ParseInt(parts[1], 10, 64)
		if err == nil {
			for _, l := range p.Lanes {
				if l.UpdatedAt.UnixNano() > after {
					d.Changes = append(d.Changes, "成员 "+l.LaneKey+" → "+l.Derived.Status)
				}
				for _, v := range l.Deliverables {
					if v.At.UnixNano() > after {
						d.Changes = append(d.Changes, "新交付 "+l.LaneKey+"："+v.Type+" "+v.Value)
					}
				}
				for _, v := range l.Reviews {
					if v.At.UnixNano() > after {
						d.Changes = append(d.Changes, "新评审 "+l.LaneKey+"："+v.Verdict)
					}
				}
			}
			for _, r := range p.Intakes {
				if r.UpdatedAt.UnixNano() > after {
					var v actionIntake
					if json.Unmarshal(r.Data, &v) == nil {
						d.Changes = append(d.Changes, "插单 "+r.ID+" → "+v.Triage.State)
					}
				}
			}
		}
	}
	var b strings.Builder
	b.WriteString(first)
	if !d.Unchanged {
		for _, change := range d.Changes {
			fmt.Fprintf(&b, "变化：%s\n", change)
		}
		for _, r := range p.Submissions {
			var sub actionSubmission
			if json.Unmarshal(r.Data, &sub) == nil && (sub.State == "submitted" || (sub.State == "host_passed" && sub.Forward)) {
				fmt.Fprintf(&b, "待处理交审 %s v%d（成员 %s，%s）。\n", r.ID, r.Version, sub.LaneKey, sub.State)
			}
		}
		pending, conflicts, queued := 0, 0, 0
		for _, r := range p.Intakes {
			var v actionIntake
			if json.Unmarshal(r.Data, &v) == nil && v.Triage.State == "pending" {
				pending++
			}
		}
		for _, l := range p.Lanes {
			if l.Derived.Conflict != "" {
				conflicts++
			}
			if l.Status == laneStatusQueued || l.Status == laneStatusPlanned {
				queued++
			}
		}
		fmt.Fprintf(&b, "待处理：未分拣插单 %d；排队成员 %d；状态冲突 %d。\n", pending, queued, conflicts)
		for _, r := range p.Intakes {
			var v actionIntake
			if json.Unmarshal(r.Data, &v) == nil && v.Triage.State == "pending" {
				fmt.Fprintf(&b, "插单 %s v%d：「%s」\n", r.ID, r.Version, textx.TruncRunes(strings.Join(strings.Fields(v.Text), " "), 60))
			}
		}
		for _, l := range p.Lanes {
			if l.Status == laneStatusDone || l.Status == laneStatusDropped {
				continue
			}
			fmt.Fprintf(&b, "成员 %s · %s · %s", l.LaneKey, textx.TruncRunes(l.Title, 60), l.Derived.Status)
			if l.Derived.Conflict != "" {
				fmt.Fprintf(&b, "（声明 %s，%s）", l.DeclaredStatus, l.Derived.Conflict)
			}
			if l.Carrier != nil {
				c := l.Carrier.Actual
				if c == nil {
					c = l.Carrier.Planned
				}
				if c != nil {
					model := p.ModelNames[digestModelKey(c)]
					if model == "" {
						model = c.ModelLabel
					}
					if model == "" && c.Model != "" {
						model = agenttext.T(agenttext.ZH, "model.not_listed", nil)
					}
					fmt.Fprintf(&b, " · %s %s %s", c.Agent, model, c.Effort)
				}
			}
			for _, c := range l.Covers {
				fmt.Fprintf(&b, " · %s:%s%s%s", c.Kind, c.MilestoneID, c.Code, c.PlanItemID)
			}
			if l.DependencyOverrideReason != "" {
				fmt.Fprintf(&b, " · 主持先派理由：%s", l.DependencyOverrideReason)
			}
			b.WriteByte('\n')
		}
	}
	d.Text = b.String()
	// Structured changes share the text budget rather than duplicating an
	// unbounded history outside it.
	d.Changes = nil
	if len(d.Text) > maxBytes {
		note := "\n…其余内容已省略，请读取完整会话摘要。"
		d.Text = clampUTF8(d.Text, maxBytes-len(note)) + note
		d.Truncated = true
	}
	return d
}

func (a *App) actionDigestFor(ctx context.Context, c agentCredential, t AgentTask, cursor string, maxBytes int) (actionDigest, error) {
	// Like the resume pack, the caller has already resolved an account-owned
	// action. Current lane membership only scopes the digest and its review.
	sid := callerSessionOf(c)
	lane := ""
	if sid != "" && sid != t.MainSessionID {
		if s, ok := a.sessions.Get(sid); ok && s.TaskID == t.ID && s.TaskLane != "" && taskRoleOf(t, s) == taskRoleMember {
			lane = s.TaskLane
		}
	}
	p, err := a.projectActionDigest(ctx, t, lane)
	if err != nil {
		return actionDigest{}, err
	}
	if lane != "" {
		// Recheck the current roster after reading the projection, as a
		// replacement may have taken over while the digest was being built.
		current, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, lane)
		if err != nil {
			return actionDigest{}, err
		}
		if !found || current.SessionID != sid {
			lane = ""
			p, err = a.projectActionDigestWithBinding(ctx, t, lane, p.Binding)
			if err != nil {
				return actionDigest{}, err
			}
		}
	}
	d := renderActionDigest(t, p, cursor, maxBytes)
	d.PendingSubmissions = &p.PendingSubmissions
	if lane != "" {
		var latest time.Time
		for _, row := range p.Submissions {
			var sub actionSubmission
			if json.Unmarshal(row.Data, &sub) != nil || sub.TargetSession != sid || sub.HostSession == "" || row.UpdatedAt.Before(latest) {
				continue
			}
			verdict := "pass"
			if sub.State == "host_returned" {
				verdict = "must_fix"
			}
			d.LatestReview = &memberReview{SubmissionID: row.ID, Verdict: verdict, Note: sub.HostNote}
			latest = row.UpdatedAt
		}
	}
	return d, nil
}

func (a *App) getActionDigest(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		Cursor string `json:"cursor"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.Cursor) > 128 {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	return a.actionDigestFor(ctx, c, t, p.Cursor, actionDigestFullBytes)
}

func (a *App) wakeActionDigest(ctx context.Context, c agentCredential) (digest actionDigest, belongs bool, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s, ok := a.sessions.Get(callerSessionOf(c))
	if !ok || s.TaskID == "" {
		return actionDigest{}, false, nil
	}
	defer func() {
		if resultErr != nil || digest.CriteriaStatus == "unavailable" {
			a.log.Warn("action wake digest unavailable", zap.String("taskId", s.TaskID), zap.Error(resultErr))
		}
	}()
	t, err := a.loadCodenameTask(ctx, c.Owner, s.TaskID)
	if err != nil {
		return actionDigest{}, true, err
	}
	d, err := a.actionDigestFor(ctx, c, t, "", actionDigestWakeBytes)
	return d, true, err
}

func (a *App) generatedActionPlan(ctx context.Context, t AgentTask) (ActionDoc, error) {
	p, err := a.projectActionDigest(ctx, t, "")
	if err != nil {
		return ActionDoc{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s · 计划\n\n由成员名单、插单和判据即时生成，只读。\n\n%s\n", t.Codename, digestProgress(p))
	a.renderActionPlanCriteria(&b, p)
	remaining := map[string]resumeLaneView{}
	completed := map[string]bool{}
	for _, l := range p.Lanes {
		remaining[l.LaneKey] = l
	}
	for wave := 1; len(remaining) > 0; wave++ {
		ready := []resumeLaneView{}
		for _, l := range p.Lanes {
			if _, ok := remaining[l.LaneKey]; !ok {
				continue
			}
			open := false
			for _, dep := range l.DependsOn {
				if !completed[dep] {
					open = true
				}
			}
			if !open {
				ready = append(ready, l)
			}
		}
		if len(ready) == 0 {
			b.WriteString("\n## 依赖未解（缺失或循环）\n")
			for _, l := range p.Lanes {
				if _, ok := remaining[l.LaneKey]; ok {
					fmt.Fprintf(&b, "- %s · %s · %s；依赖 %s\n", l.LaneKey, l.Title, laneStatusLabel(l.Status), strings.Join(l.DependsOn, ", "))
				}
			}
			break
		}
		fmt.Fprintf(&b, "\n## 波次 %d\n", wave)
		for _, l := range ready {
			fmt.Fprintf(&b, "- %s · %s · %s · %s\n", l.LaneKey, l.Title, laneStatusLabel(l.Status), l.BriefDoc)
			delete(remaining, l.LaneKey)
		}
		for _, l := range ready {
			completed[l.LaneKey] = true
		}
	}
	b.WriteString("\n## 插单\n")
	for _, r := range p.Intakes {
		var v actionIntake
		if err = json.Unmarshal(r.Data, &v); err != nil {
			return ActionDoc{}, err
		}
		destination := ""
		switch v.Triage.State {
		case "to_lane":
			destination = " → 成员 " + v.Triage.LaneKey
		case "to_next":
			destination = " → " + a.actionPlanRobinLink("下一版计划", v.Triage.RobinProjectID, v.Triage.MilestoneID, v.Triage.PlanItemID)
		case "merged":
			destination = " → " + v.Triage.MergedInto
		case "declined":
			destination = " → 用户已决定这次不做"
		}
		fmt.Fprintf(&b, "- %s%s · %s\n  来源：%s %s\n", intakeStateLabel(v.Triage.State), destination, v.Text, intakeSourceLabel(v.Source.Kind), v.Source.Ref)
		if v.Triage.Reason != "" {
			fmt.Fprintf(&b, "  原因：%s\n", v.Triage.Reason)
		}
	}
	content := []byte(b.String())
	return ActionDoc{Owner: t.Owner, TaskID: t.ID, Path: generatedActionPlanPath, Kind: docKindOther, Version: 1, SHA256: kitdigest.Bytes(content), Size: len(content), Content: content, WriterKind: "generated"}, nil
}

func (a *App) renderActionPlanCriteria(b *strings.Builder, p actionDigestState) {
	b.WriteString("\n## 判据\n")
	if p.Binding.CriteriaStatus == "unavailable" {
		b.WriteString("判据暂不可读，进度未知。\n")
		return
	}
	if len(p.Binding.Criteria) > 0 {
		for _, c := range p.Binding.Criteria {
			state := "未达成"
			if c.Status == "missing" {
				state = "引用失效（criterion_ref_missing）"
			} else if c.Met {
				state = "已达成"
			} else if referenceCriterionClosed(c) && criterionHandedOff(c.Handoff) {
				state = "已转交"
			}
			fmt.Fprintf(b, "- [%s] %s · %s", state, a.actionPlanRobinLink(c.Code, c.ProjectID, c.MilestoneID, ""), c.Text)
			if c.EvidenceRef != "" {
				fmt.Fprintf(b, "；证据 %s", c.EvidenceRef)
			}
			for _, ref := range c.EvidenceRefs {
				fmt.Fprintf(b, "；证据 %s", ref)
			}
			if state == "已转交" {
				var handoff struct {
					ToMilestoneID string `json:"toMilestoneId"`
					Reason        string `json:"reason"`
				}
				if json.Unmarshal(c.Handoff, &handoff) == nil {
					fmt.Fprintf(b, "；转交%s", a.actionPlanRobinLink("后续里程碑", c.ProjectID, handoff.ToMilestoneID, ""))
					if handoff.Reason != "" {
						fmt.Fprintf(b, "（%s）", handoff.Reason)
					}
				}
			}
			b.WriteByte('\n')
		}
	}
	{
		for _, c := range p.Criteria {
			fmt.Fprintf(b, "- [%s] %s · %s\n", stateLabel(c.State), c.ID, c.Title)
		}
	}
}

func criterionHandedOff(raw json.RawMessage) bool {
	// project tracker's actual handoff object carries toMilestoneId, reason, evidenceRef.
	// An empty object or a note without a destination is not a transferred criterion.
	var ref struct {
		ToMilestoneID string `json:"toMilestoneId"`
	}
	return json.Unmarshal(raw, &ref) == nil && strings.TrimSpace(ref.ToMilestoneID) != ""
}

func intakeStateLabel(s string) string {
	return map[string]string{"pending": "待分拣", "to_lane": "已安排成员", "to_next": "已排到下一版", "merged": "已并入已有安排", "declined": "这次不做"}[s]
}
func intakeSourceLabel(s string) string {
	return map[string]string{"user_message": "用户消息", "decision": "用户决定", "session": "对话记录", "external": "外部来源"}[s]
}

// project tracker's existing project/milestone routes; origin comes from runtime app config.
func (a *App) actionPlanRobinLink(label, project, milestone, focus string) string {
	for _, prefix := range a.cfg.connectionRedirects("robin") {
		u, err := url.Parse(prefix)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			continue
		}
		u.Path = "/projects/" + project
		u.RawQuery = ""
		u.Fragment = ""
		if focus != "" {
			q := url.Values{}
			q.Set("focus", focus)
			u.RawQuery = q.Encode()
		} else if milestone != "" {
			u.Path += "/milestones/" + milestone
		}
		return "[" + label + "](" + u.String() + ")"
	}
	return label
}
