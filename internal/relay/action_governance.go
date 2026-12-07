package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
)

// ActionBinding is one persisted project set, shared by Web, MCP and resume.
type ActionBinding ext.ActionBinding
type ActionProjectBinding = ext.ActionProjectBinding

type ActionFlickerLink = ext.ActionFlickerLink

func (b ActionBinding) hasProjects() bool { return len(b.Projects) > 0 }
func (b ActionBinding) project(id string) (ActionProjectBinding, bool) {
	if id == "" && len(b.Projects) == 1 {
		return b.Projects[0], true
	}
	for _, p := range b.Projects {
		if p.RobinProjectID == id {
			return p, true
		}
	}
	return ActionProjectBinding{}, false
}
func (b ActionBinding) soleProjectID() string {
	if len(b.Projects) == 1 {
		return b.Projects[0].RobinProjectID
	}
	return ""
}

type actionReviewPolicy = ext.ActionReviewPolicy

type ActionCriterionRef = ext.ActionCriterionRef

type ActionRepoCandidate = ext.ActionRepoCandidate

type ActionRepoLinkHint = ext.ActionRepoLinkHint

type ActionGovernance struct {
	RepoLinkHints []ActionRepoLinkHint `json:"repoLinkHints,omitempty"`
	CriterionRefs []ActionCriterionRef `json:"criterionRefs"`
	Policy        actionReviewPolicy   `json:"policy"`
	Mode          string               `json:"mode"`
	Binding       ActionBinding        `json:"binding"`
	// UnlinkedProjects 记录已解除关联的项目。自动关联不会重新添加这些项目，用户可手动恢复关联。
	UnlinkedProjects []string `json:"unlinkedProjects,omitempty"`
}

const defaultActionGovernanceJSON = `{"mode":"enforce","binding":{"projects":[]},"criterionRefs":[],"policy":{"reviewMode":"host_first"}}`

var (
	errRobinUnavailable       = errors.New("robin_unavailable")
	errActionBindingInvalid   = errors.New("action_binding_invalid")
	errBindingProjectNotFound = errors.New("binding_project_not_found")
	errLaneCoverageUnresolved = errors.New("lane_coverage_unresolved")
)

func governanceOf(t AgentTask) (ActionGovernance, error) {
	g := ActionGovernance{CriterionRefs: []ActionCriterionRef{}, Mode: "warn", Binding: ActionBinding{Projects: []ActionProjectBinding{}}}
	if t.GovernanceJSON != "" {
		var raw struct {
			Binding map[string]json.RawMessage `json:"binding"`
		}
		if err := json.Unmarshal([]byte(t.GovernanceJSON), &raw); err != nil {
			return g, err
		}
		for key := range raw.Binding {
			switch strings.ToLower(key) {
			case "mode", "robinprojectid", "milestoneids", "deerlightprojectid", "flickerproject":
				return g, errActionBindingInvalid
			}
		}
		if err := json.Unmarshal([]byte(t.GovernanceJSON), &g); err != nil {
			return g, err
		}
	}
	if g.Policy.ReviewMode == "" {
		g.Policy.ReviewMode = "host_first"
	}
	if !validReviewMode(g.Policy.ReviewMode) {
		return g, errors.New("action_policy_invalid")
	}
	if err := validateActionBinding(g.Binding); err != nil {
		return g, errActionBindingInvalid
	}
	if g.Mode != "enforce" && g.Mode != "warn" && g.Mode != "observe" {
		return g, errors.New("action_policy_invalid")
	}
	return g, nil
}

func validateActionBinding(b ActionBinding) error {
	if b.Projects == nil || len(b.Projects) > 30 {
		return errInvalidArguments
	}
	seen := map[string]bool{}
	for _, p := range b.Projects {
		if p.RobinProjectID == "" || len(p.RobinProjectID) > 160 || len(p.DeerlightProjectID) > 160 || len(p.FlickerProject) > 160 || seen[p.RobinProjectID] || len(p.MilestoneIDs) == 0 || len(p.MilestoneIDs) > 30 {
			return errInvalidArguments
		}
		if err := scanDossierText(p.RobinProjectID, p.DeerlightProjectID, p.FlickerProject); err != nil {
			return err
		}
		if err := validateProjectBasis(p.Basis); err != nil {
			return err
		}
		seen[p.RobinProjectID] = true
		ids := map[string]bool{}
		for _, id := range p.MilestoneIDs {
			if id == "" || len(id) > 160 || ids[id] {
				return errInvalidArguments
			}
			ids[id] = true
		}
	}
	return nil
}
func (a *App) bindingProjection(ctx context.Context, t AgentTask, b ActionBinding) ([]ext.ProjectMilestone, error) {
	if err := validateActionBinding(b); err != nil {
		return nil, err
	}
	return a.readBindingMilestones(ctx, t, b, false)
}

func (a *App) readBindingMilestones(ctx context.Context, t AgentTask, b ActionBinding, allowMissing bool) ([]ext.ProjectMilestone, error) {
	// Bounded parallel reads share the caller's deadline. The result order stays
	// the binding order, independent of network completion order.
	type read struct {
		project, id string
		milestone   ext.ProjectMilestone
		err         error
	}
	var reads []read
	for _, p := range b.Projects {
		for _, id := range p.MilestoneIDs {
			reads = append(reads, read{project: p.RobinProjectID, id: id})
		}
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, actionBindingReadParallelism)
	for i := range reads {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				reads[i].err = ctx.Err()
				return
			}
			r := &reads[i]
			r.milestone, r.err = a.projectsSource().Milestone(ctx, t.Owner, "action_binding", r.project, r.id)
		}(i)
	}
	wg.Wait()
	out := []ext.ProjectMilestone{}
	for _, r := range reads {
		if r.err != nil {
			var failure *ext.ProjectToolFailure
			if errors.As(r.err, &failure) && failure.Code == "not_found" {
				if allowMissing {
					continue
				}
				return nil, errLaneCoverageUnresolved
			}
			return nil, bindingReadError{cause: r.err}
		}
		out = append(out, r.milestone)
	}
	return out, nil
}

// Preserve the underlying read class for a safe, useful explanation, while
// strict write callers keep the same robin_unavailable error contract.
type bindingReadError struct{ cause error }

func (e bindingReadError) Error() string   { return errRobinUnavailable.Error() }
func (e bindingReadError) Unwrap() []error { return []error{errRobinUnavailable, e.cause} }

// validateLaneDispatch is shared by preview and execution; it does not mutate.
func (a *App) validateLaneDispatch(ctx context.Context, t AgentTask, key, override string) (ActionLane, []string, error) {
	return a.validateLaneDispatchChecked(ctx, t, key, override, true)
}

func (a *App) validateLaneDispatchChecked(ctx context.Context, t AgentTask, key, override string, resolveCoverage bool) (ActionLane, []string, error) {
	if key != "" && !validLaneKey(key) {
		return ActionLane{}, nil, errInvalidArguments
	}
	if len(override) > 2000 {
		return ActionLane{}, nil, errInvalidArguments
	}
	if err := scanDossierText(override); err != nil {
		return ActionLane{}, nil, err
	}

	g, err := governanceOf(t)
	if err != nil {
		return ActionLane{}, nil, err
	}
	var warnings []string
	reject := func(code string) error {
		if g.Mode == "enforce" {
			return errors.New(code)
		}
		warnings = append(warnings, code)
		return nil
	}
	if key == "" {
		err = reject("lane_required")
		return ActionLane{}, warnings, err
	}
	l, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, key)
	if err != nil {
		return l, warnings, err
	}
	if !found {
		l = ActionLane{Owner: t.Owner, TaskID: t.ID, LaneKey: key}
	}
	if err = a.hnCoordinatorRunning(t, l.Coordinator); err != nil {
		return l, warnings, err
	}
	if strings.TrimSpace(l.Title) == "" {
		if err = reject("lane_title_required"); err != nil {
			return l, warnings, err
		}
	}
	var doc ActionDoc
	if l.BriefDoc != "" {
		doc, found, err = a.dossier.GetDoc(ctx, t.Owner, t.ID, l.BriefDoc, 0)
		if err != nil {
			return l, warnings, err
		}
	} else {
		found = false
	}
	if !found {
		if err = reject("lane_brief_required"); err != nil {
			return l, warnings, err
		}
	}
	if l.Contract == nil || len(l.Contract.Covers) == 0 {
		if err = reject("lane_coverage_required"); err != nil {
			return l, warnings, err
		}
	} else {
		if resolveCoverage {
			if err = a.validateLaneCoverage(ctx, t, g.Binding, l); err != nil {
				if stableCodeShape.MatchString(err.Error()) {
					err = reject(err.Error())
				}
				if err != nil {
					return l, warnings, err
				}
			}
		}
	}
	if l.Contract != nil && len(l.Contract.DependsOn) > 0 && strings.TrimSpace(override) == "" {
		others, e := a.dossier.ListLanes(ctx, t.Owner, t.ID)
		if e != nil {
			return l, warnings, e
		}
		completed := map[string]bool{}
		for _, other := range a.projectActionLanes(t, others, time.Now()) {
			completed[other.LaneKey] = other.Status == laneStatusDone
		}
		for _, dep := range l.Contract.DependsOn {
			if !completed[dep] {
				if err = reject("lane_dependency_open"); err != nil {
					return l, warnings, err
				}
			}
		}
	}
	for _, s := range a.taskSessions(t.ID) {
		if (s.TaskLane == key || s.ID == l.SessionID) && laneSessionActive(laneSessionState(s, time.Now(), a.laneReconnectGrace())) {
			if err = reject("lane_already_active"); err != nil {
				return l, warnings, err
			}
		}
	}
	if l.Contract == nil {
		l.Contract = &LaneContract{}
	}
	l.Contract.BriefVersion = doc.Version
	if l.ReportDoc == "" {
		l.ReportDoc = "报告/" + key + "/报告.md"
	}
	return l, warnings, nil
}

func (a *App) validateLaneCoverage(ctx context.Context, t AgentTask, b ActionBinding, l ActionLane) error {
	var milestones []ext.ProjectMilestone
	loadedMilestones := false
	plans := map[string][]ext.ProjectPlanItem{}
	for _, c := range l.Contract.Covers {
		switch c.Kind {
		case "support":
			if c.LaneKey == "" || c.LaneKey == l.LaneKey || strings.TrimSpace(c.Reason) == "" {
				return errors.New("lane_coverage_unresolved")
			}
			_, ok, err := a.dossier.GetLane(ctx, t.Owner, t.ID, c.LaneKey)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("lane_coverage_unresolved")
			}
		case "local_criterion":
			cs, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
			if err != nil {
				return err
			}
			found := false
			for _, v := range cs {
				if v.ID == c.Code {
					found = true
					break
				}
			}
			if !found {
				return errors.New("lane_coverage_unresolved")
			}
		case "robin_criterion", "robin_plan_item":
			project, bound := b.project(c.ProjectID)
			if !bound || (c.MilestoneID != "" && !slices.Contains(project.MilestoneIDs, c.MilestoneID)) {
				return errors.New("lane_coverage_out_of_scope")
			}
			found := false
			if c.Kind == "robin_criterion" {
				if !loadedMilestones {
					var err error
					milestones, err = a.bindingProjection(ctx, t, b)
					if err != nil {
						return err
					}
					loadedMilestones = true
				}
				for _, m := range milestones {
					if m.ProjectID == project.RobinProjectID && m.ID == c.MilestoneID {
						for _, v := range m.Criteria {
							if v.Code == c.Code {
								found = true
								break
							}
						}
					}
				}
			} else {
				ids := project.MilestoneIDs
				if c.MilestoneID != "" {
					ids = []string{c.MilestoneID}
				}
				for _, id := range ids {
					ps, loaded := plans[project.RobinProjectID+":"+id]
					if !loaded {
						var err error
						ps, err = a.projectsSource().PlanItems(ctx, t.Owner, "action_binding", project.RobinProjectID, id)
						if err != nil {
							return errRobinUnavailable
						}
						plans[project.RobinProjectID+":"+id] = ps
					}
					for _, p := range ps {
						if p.ID == c.PlanItemID {
							found = true
							break
						}
					}
					if found {
						break
					}
				}
			}
			if !found {
				return errors.New("lane_coverage_unresolved")
			}
		default:
			return errors.New("lane_coverage_unresolved")
		}
	}
	return nil
}

// Called under lockActionStart, so a check and its reservation cannot interleave.
func (s *actionGrantStore) laneReserved(ctx context.Context, owner, taskID, lane, exclude string) (bool, error) {
	if s.db != nil {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM action_member_reservations WHERE owner=? AND task_id=? AND state='starting' AND session_id<>? AND JSON_UNQUOTE(JSON_EXTRACT(dispatch_json,'$.taskLane'))=?) +
 (SELECT COUNT(*) FROM sessions WHERE task_id=? AND task_lane=? AND id<>? AND running=1)`, owner, taskID, exclude, lane, taskID, lane, exclude).Scan(&n)
		return n > 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.reservations {
		if r.Owner == owner && r.TaskID == taskID && r.State == reservationStarting && r.SessionID != exclude && r.Dispatch.TaskLane == lane {
			return true, nil
		}
	}
	return false, nil
}

type actionCriterionProjection struct {
	Status       string          `json:"status,omitempty"`
	ErrorCode    string          `json:"errorCode,omitempty"`
	ID           string          `json:"id"`
	ProjectID    string          `json:"projectId,omitempty"`
	Handoff      json.RawMessage `json:"handoff,omitempty"`
	MilestoneID  string          `json:"milestoneId,omitempty"`
	Code         string          `json:"code"`
	Text         string          `json:"text"`
	Met          bool            `json:"met"`
	EvidenceRef  string          `json:"evidenceRef,omitempty"`
	EvidenceRefs []string        `json:"evidenceRefs,omitempty"`
}

type actionBindingView struct {
	milestones      []ext.ProjectMilestone      // request-local snapshot reused by resume summary; never serialized
	CriteriaStatus  string                      `json:"criteriaStatus"`
	CriteriaError   string                      `json:"criteriaError,omitempty"`
	CriteriaMessage string                      `json:"criteriaMessage,omitempty"`
	Governance      ActionGovernance            `json:"governance"`
	Criteria        []actionCriterionProjection `json:"criteria"`
}

const (
	actionBindingReadParallelism = 4
	actionBindingReadRoundBudget = 750 * time.Millisecond
	actionBindingReadMaxBudget   = 3 * time.Second
	// Eleven milestones take three waves. Three seconds leaves 2.1s of
	// transport/scheduling headroom beyond the 3 × 300ms regression case.
	// End preview and execution use this independently of page latency policy.
	actionEndBindingReadBudget = 3 * time.Second
)

// Pages/resume allow the original 750ms per wave, capped at 3s. A single
// milestone keeps its existing short bound; eleven receive 2.25s, not 750ms.
// Strict writes still call resolveActionBinding with only the caller deadline.
func actionBindingPageReadBudget(g ActionGovernance) time.Duration {
	count := 0
	for _, project := range referenceReadScope(g.Binding, g.CriterionRefs).Projects {
		count += len(project.MilestoneIDs)
	}
	rounds := max(1, (count+actionBindingReadParallelism-1)/actionBindingReadParallelism)
	return min(actionBindingReadMaxBudget, time.Duration(rounds)*actionBindingReadRoundBudget)
}

func (a *App) projectActionBinding(ctx context.Context, t AgentTask) (actionBindingView, error) {
	g, err := governanceOf(t)
	if err != nil {
		return actionBindingView{}, err
	}
	return a.projectActionBindingWithBudget(ctx, t, actionBindingPageReadBudget(g))
}

// Projection and error semantics stay shared; only the caller's read budget
// differs. WithTimeout also respects any shorter deadline from the caller.
func (a *App) projectActionBindingWithBudget(ctx context.Context, t AgentTask, budget time.Duration) (actionBindingView, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	view, err := a.resolveActionBindingRefs(ctx, t, true)
	if errors.Is(err, errRobinUnavailable) {
		view.Criteria = []actionCriterionProjection{}
		view.CriteriaStatus, view.CriteriaError = "unavailable", err.Error()
		switch {
		case errors.Is(err, ext.ErrProjectNotConnected):
			view.CriteriaMessage = agenttext.T(agenttext.ZH, "runtime.criteria.unavailable", agenttext.P{
				"reason": a.textOverlay.Unit("eco.rt.criteria.not_connected", nil),
			})
		case errors.Is(err, ext.ErrProjectDenied):
			view.CriteriaMessage = agenttext.T(agenttext.ZH, "runtime.criteria.unavailable", agenttext.P{
				"reason": a.textOverlay.Unit("eco.rt.criteria.denied", nil),
			})
		default:
			view.CriteriaMessage = agenttext.T(agenttext.ZH, "runtime.criteria.unavailable_retry", agenttext.P{
				"reason": a.textOverlay.Unit("eco.rt.criteria.robin_down", nil),
			})
		}
		return view, nil
	}
	return view, err
}

// resolveActionBinding keeps writes strict. Read projections retain each missing
// reference and its coordinates while preserving the other readable criteria.
func (a *App) resolveActionBinding(ctx context.Context, t AgentTask) (actionBindingView, error) {
	return a.resolveActionBindingRefs(ctx, t, false)
}

func (a *App) resolveActionBindingRefs(ctx context.Context, t AgentTask, allowMissing bool) (actionBindingView, error) {
	g, err := governanceOf(t)
	if err != nil {
		return actionBindingView{}, err
	}
	out := actionBindingView{Governance: g, Criteria: []actionCriterionProjection{}, CriteriaStatus: "available"}
	if !g.Binding.hasProjects() && len(g.CriterionRefs) == 0 {
		return out, nil
	}
	ms, err := a.readBindingMilestones(ctx, t, referenceReadScope(g.Binding, g.CriterionRefs), allowMissing)
	if err != nil {
		return out, err
	}
	out.milestones = ms
	missing := []ActionCriterionRef{}
	for _, ref := range g.CriterionRefs {
		found := false
		for _, m := range ms {
			if m.ProjectID != ref.ProjectID || m.ID != ref.MilestoneID {
				continue
			}
			if ref.Code == "*" {
				found = true
			}
			for _, c := range m.Criteria {
				if ref.Code != c.Code && ref.Code != "*" {
					continue
				}
				found = true
				id := (ActionCriterionRef{ProjectID: m.ProjectID, MilestoneID: m.ID, Code: c.Code}).ID()
				duplicate := false
				for _, v := range out.Criteria {
					if v.ID == id {
						duplicate = true
						break
					}
				}
				if duplicate {
					continue
				}
				out.Criteria = append(out.Criteria, actionCriterionProjection{ID: id, ProjectID: m.ProjectID, MilestoneID: m.ID, Code: c.Code, Text: c.Text, Met: c.Met, Handoff: c.Handoff, EvidenceRef: c.EvidenceRef, EvidenceRefs: c.EvidenceRefs})
			}
		}
		if !found {
			if !allowMissing {
				missing = append(missing, ref)
				continue
			}
			out.Criteria = append(out.Criteria, actionCriterionProjection{ID: ref.ID(), ProjectID: ref.ProjectID, MilestoneID: ref.MilestoneID, Code: ref.Code, Status: "missing", ErrorCode: "criterion_ref_missing"})
		}
	}
	if len(missing) > 0 {
		remaining := make([]ActionCriterionRef, 0, len(g.CriterionRefs)-len(missing))
		for _, ref := range g.CriterionRefs {
			if !slices.Contains(missing, ref) {
				remaining = append(remaining, ref)
			}
		}
		return out, criterionRefMissingError{
			ActionID: t.ID, ExpectedRevision: t.DossierRev, Missing: missing, Remaining: remaining,
			lead: a.textOverlay.Unit("eco.rt.receipts.ref_missing", nil),
		}
	}

	return out, nil
}

func bindingContainsProject(b ActionBinding, id string) bool { _, ok := b.project(id); return ok }
