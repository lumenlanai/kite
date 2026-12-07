package relay

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// action_project_link.go —— 行动「项目」页签的关联项目与依据。
//
// 关联的唯一事实是 ActionGovernance.Binding.Projects（网页、MCP、续接包读同一份），每个项目带一份 Basis：
//   - manual    人或主持显式绑定（bind_action_project / 网页写入）；旧数据没有 Basis 也按它算；
//   - milestone 派路时发现这一路覆盖的项目管理应用里程碑所属项目还没关联，relay 自动补上，依据是哪一路、哪个里程碑；
//   - workspace 派路时，如果登记过的工作目录与项目管理应用中的项目指向同一个仓库，relay 自动补上关联，
//     依据是哪一路、哪台电脑的哪个目录、哪个仓库。
//
// 判定只在派路这一处做（noteLaneProjectLinks），结果落进 Binding 随行动持久化，网页只读，不在前端推断。
// 已经关联的项目不重复关联；被取消关联的项目记在 UnlinkedProjects，自动关联不再加回来，手动重新绑定才解除。
// 判定不了（目录没登记、仓库对不上、项目管理应用读不到）就什么也不加，如实留着「关联项目」入口。

const (
	projectBasisManual    = "manual"
	projectBasisMilestone = "milestone"
	projectBasisWorkspace = "workspace"

	// projectLinkPurpose 是自动关联读项目管理应用的用途（审计里可见）。
	projectLinkPurpose = "action_binding"

	// 并发写同一份治理（版本号冲突）时最多再读一遍重试几次。
	projectLinkAttempts = 3
)

// ActionProjectBasis 是一个关联项目的依据。
type ActionProjectBasis = ext.ActionProjectBasis

func validateProjectBasis(b *ActionProjectBasis) error {
	if b == nil {
		return nil
	}
	switch b.Kind {
	case projectBasisManual, projectBasisMilestone, projectBasisWorkspace:
	default:
		return errInvalidArguments
	}
	if len(b.LaneKey) > 64 || len(b.MilestoneID) > 160 || len(b.MachineID) > 160 || len(b.Path) > 1024 || len(b.Repo) > 256 || len(b.Codes) > 200 {
		return errInvalidArguments
	}
	for _, c := range b.Codes {
		if len(c) > 64 {
			return errInvalidArguments
		}
	}
	return scanDossierText(append([]string{b.LaneKey, b.MilestoneID, b.MachineID, b.Path, b.Repo}, b.Codes...)...)
}

// normalizeBindingBasis 在显式写入绑定时由 relay 定依据：已在绑定里的项目沿用原依据（旧数据没有就保持没有），新加的一律是手动关联；
// 调用方带来的 basis 不认（不能伪造「自动关联」）。被拿掉的项目记进 UnlinkedProjects，重新绑上的从名单里去掉。
func normalizeBindingBasis(before ActionGovernance, next ActionBinding) (ActionBinding, []string) {
	out := ActionBinding{Projects: make([]ActionProjectBinding, 0, len(next.Projects))}
	for _, p := range next.Projects {
		p.Basis = &ActionProjectBasis{Kind: projectBasisManual}
		p.FlickerLinks = nil
		if at := slices.IndexFunc(before.Binding.Projects, func(o ActionProjectBinding) bool { return o.RobinProjectID == p.RobinProjectID }); at >= 0 {
			for _, link := range before.Binding.Projects[at].FlickerLinks {
				if slices.Contains(p.MilestoneIDs, link.MilestoneID) {
					p.FlickerLinks = append(p.FlickerLinks, link)
				}
			}
			p.Basis = nil // 已在绑定里：沿用原依据（旧数据没有，保持没有，读时按手动关联）
			if old := before.Binding.Projects[at].Basis; old != nil {
				basis := *old
				p.Basis = &basis
			}
		}
		out.Projects = append(out.Projects, p)
	}
	unlinked := slices.Clone(before.UnlinkedProjects)
	for _, old := range before.Binding.Projects {
		if !out.hasProject(old.RobinProjectID) && !slices.Contains(unlinked, old.RobinProjectID) {
			unlinked = append(unlinked, old.RobinProjectID)
		}
	}
	unlinked = slices.DeleteFunc(unlinked, out.hasProject)
	return out, unlinked
}

func (b ActionBinding) hasProject(id string) bool {
	return slices.ContainsFunc(b.Projects, func(p ActionProjectBinding) bool { return p.RobinProjectID == id })
}

// projectLinkCandidate 是一次派路判出的、还没关联的项目。
type projectLinkCandidate struct {
	binding ActionProjectBinding
}

// laneProjectLinks 判定这一路该自动关联哪些项目：先看这一路覆盖的项目管理应用里程碑，再看工作目录对应的仓库。
// 已关联的、被取消过关联的、重复的都不返回。
//
// 只要有一条依据要问项目管理应用，开头统一读一次项目列表（两种依据共用，也用它补项目的文档应用编号）；读不到就整次报
// errRobinUnavailable，一个也不判——不会出现「里程碑那半判完了、目录那半丢了」。下次派路再试。
func (a *App) laneProjectLinks(ctx context.Context, t AgentTask, g ActionGovernance, laneKey, machineID, workspace string) ([]projectLinkCandidate, *ActionRepoLinkHint, error) {
	covers, err := a.laneRobinCovers(ctx, t, laneKey)
	if err != nil {
		return nil, nil, err
	}
	repoFingerprint, err := a.workspaceRepoFingerprint(ctx, t.Owner, machineID, workspace)
	if err != nil {
		return nil, nil, err
	}
	if len(covers) == 0 && repoFingerprint == "" {
		return nil, nil, nil
	}
	robin := a.projectsSource()
	projects, err := robin.Projects(ctx, t.Owner, projectLinkPurpose)
	if err != nil {
		return nil, nil, errRobinUnavailable
	}
	byID := make(map[string]ext.ExternalProject, len(projects))
	for _, p := range projects {
		byID[p.ID] = p
	}

	var out []projectLinkCandidate
	want := func(id string) bool {
		_, known := byID[id]
		return known && !g.Binding.hasProject(id) && !slices.Contains(g.UnlinkedProjects, id) &&
			!slices.ContainsFunc(out, func(c projectLinkCandidate) bool { return c.binding.RobinProjectID == id })
	}

	for _, c := range covers {
		at := slices.IndexFunc(out, func(x projectLinkCandidate) bool { return x.binding.RobinProjectID == c.ProjectID })
		if at < 0 {
			if !want(c.ProjectID) {
				continue
			}
			out = append(out, projectLinkCandidate{ActionProjectBinding{
				RobinProjectID: c.ProjectID, MilestoneIDs: []string{c.MilestoneID}, DeerlightProjectID: byID[c.ProjectID].LinkedProjectID,
				Basis: &ActionProjectBasis{Kind: projectBasisMilestone, LaneKey: laneKey, MilestoneID: c.MilestoneID},
			}})
			at = len(out) - 1
		}
		// 同一项目的多条覆盖合成一条依据；引用的判据编号（robin_criterion）都记下，其余里程碑不另关联。
		if basis := out[at].binding.Basis; basis.MilestoneID == c.MilestoneID && c.Kind == "robin_criterion" && c.Code != "" && !slices.Contains(basis.Codes, c.Code) {
			basis.Codes = append(basis.Codes, c.Code)
		}
	}

	if repoFingerprint == "" {
		return out, nil, nil
	}
	var matches []ext.ExternalProject
	for _, p := range projects {
		if p.Repo != "" && strings.EqualFold(repoFingerprint, "github.com/"+p.Repo) {
			matches = append(matches, p)
		}
	}
	if len(matches) > 1 {
		for _, p := range matches {
			if g.Binding.hasProject(p.ID) || slices.ContainsFunc(out, func(c projectLinkCandidate) bool { return c.binding.RobinProjectID == p.ID }) {
				return out, nil, nil
			}
		}
		hint := &ActionRepoLinkHint{LaneKey: laneKey, Repo: matches[0].Repo, At: time.Now().UTC()}
		for _, p := range matches {
			if len(hint.Candidates) == 10 {
				break
			}
			hint.Candidates = append(hint.Candidates, ActionRepoCandidate{RobinProjectID: p.ID, Name: p.Name})
		}
		return out, hint, nil
	}
	for _, p := range matches {
		if !want(p.ID) {
			continue
		}
		ms, err := robin.MilestoneSummaries(ctx, t.Owner, projectLinkPurpose, p.ID)
		if err != nil {
			return nil, nil, errRobinUnavailable
		}
		id := currentMilestoneID(ms)
		if id == "" {
			continue // 项目里还没有可关联的里程碑：关联不上，留着入口
		}
		out = append(out, projectLinkCandidate{ActionProjectBinding{
			RobinProjectID: p.ID, MilestoneIDs: []string{id}, DeerlightProjectID: p.LinkedProjectID,
			Basis: &ActionProjectBasis{Kind: projectBasisWorkspace, LaneKey: laneKey, MachineID: machineID, Path: workspace, Repo: p.Repo},
		}})
	}
	return out, nil, nil
}

// laneRobinCovers 取这一路覆盖的项目管理应用里程碑条目（判据 / 计划条目）；没写里程碑的判不了，不返回。
func (a *App) laneRobinCovers(ctx context.Context, t AgentTask, laneKey string) ([]LaneCover, error) {
	lane, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, laneKey)
	if err != nil || !found || lane.Contract == nil {
		return nil, err
	}
	var out []LaneCover
	for _, c := range lane.Contract.Covers {
		if (c.Kind == "robin_criterion" || c.Kind == "robin_plan_item") && c.MilestoneID != "" && c.ProjectID != "" {
			out = append(out, c)
		}
	}
	return out, nil
}

// currentMilestoneID：进行中的那一段；没有就取排在最前的计划中的那段；都没有回空。
func currentMilestoneID(ms []ext.ProjectMilestone) string {
	pick := func(status string) string {
		best := -1
		for i, m := range ms {
			if m.Status == status && (best < 0 || m.Seq < ms[best].Seq) {
				best = i
			}
		}
		if best < 0 {
			return ""
		}
		return ms[best].ID
	}
	if id := pick("active"); id != "" {
		return id
	}
	return pick("planned")
}

// workspaceRepoFingerprint 把「某台电脑上的某个目录」认成账号登记过的代码项目，回它的仓库指纹（host/owner/repo）。
// 目录等于登记的工作目录或在它里面都算；认不出（没登记、项目没有托管仓库）回空，不按目录名猜。
func (a *App) workspaceRepoFingerprint(ctx context.Context, owner, machineID, workspace string) (string, error) {
	machineID, workspace = strings.TrimSpace(machineID), strings.TrimSpace(workspace)
	if machineID == "" || workspace == "" || a.codeProjects == nil {
		return "", nil
	}
	list, err := a.codeProjects.ListWorkspacesByMachine(ctx, owner, machineID)
	if err != nil {
		return "", err
	}
	target, ok := cleanPortableWorkspacePath(workspace)
	if !ok {
		target = workspace
	}
	for _, ws := range list {
		root, ok := cleanPortableWorkspacePath(ws.Path)
		if !ok {
			root = ws.Path
		}
		if target != root && !strings.HasPrefix(target, strings.TrimRight(root, "/")+"/") {
			continue
		}
		project, found, err := a.codeProjects.GetProject(ctx, owner, ws.ProjectID)
		if err != nil {
			return "", err
		}
		if found && project.Fingerprint != "" {
			return project.Fingerprint, nil
		}
	}
	return "", nil
}

// linkActionProjectsForLane 把这一路判出来的项目写进行动的关联，返回新加的那些。写入走和手动关联同一个治理入口，
// 版本号冲突（主持同时在改）时重读再判，最多几次。
func (a *App) linkActionProjectsForLane(ctx context.Context, owner, taskID, laneKey, machineID, workspace string) ([]ActionProjectBinding, *ActionRepoLinkHint, error) {
	var lastErr error
	for range projectLinkAttempts {
		t, err := a.loadCodenameTask(ctx, owner, taskID)
		if err != nil {
			return nil, nil, err
		}
		g, err := governanceOf(t)
		if err != nil {
			return nil, nil, err
		}
		cands, hint, err := a.laneProjectLinks(ctx, t, g, laneKey, machineID, workspace)
		if err != nil || (len(cands) == 0 && hint == nil) {
			return nil, nil, err
		}
		var added []ActionProjectBinding
		_, _, err = a.changeActionGovernance(ctx, owner, dossierActor{Kind: dossierActorRelay}, t.ID, t.DossierRev, func(_ AgentTask, g ActionGovernance) (ActionGovernance, error) {
			added = added[:0]
			if hint != nil {
				g.RepoLinkHints = slices.DeleteFunc(g.RepoLinkHints, func(h ActionRepoLinkHint) bool { return strings.EqualFold(h.Repo, hint.Repo) })
				g.RepoLinkHints = append(g.RepoLinkHints, *hint)
			}
			for _, c := range cands {
				if g.Binding.hasProject(c.binding.RobinProjectID) {
					continue
				}
				if len(g.Binding.Projects) >= 30 {
					return g, errInvalidArguments
				}
				g.Binding.Projects = append(g.Binding.Projects, c.binding)
				added = append(added, c.binding)
			}
			g.RepoLinkHints = slices.DeleteFunc(g.RepoLinkHints, func(h ActionRepoLinkHint) bool {
				return slices.ContainsFunc(h.Candidates, func(c ActionRepoCandidate) bool { return g.Binding.hasProject(c.RobinProjectID) })
			})
			return g, nil
		})
		if errors.Is(err, errDossierConflict) {
			lastErr = err
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return added, hint, nil
	}
	return nil, nil, lastErr
}

// noteLaneProjectLinks 在一路成员起来之后做自动关联。关联不上不挡派路（成员已经起了），但不吞：
// 失败记日志、在派出结果里带 projectLinkError，让主持看得见；成功的在结果里带 projectLinks。
func (a *App) noteLaneProjectLinks(ctx context.Context, t AgentTask, run sessionToolArgs, result any) {
	m, ok := result.(map[string]any)
	if t.Codename == "" || strings.TrimSpace(run.Lane) == "" || !ok {
		return
	}
	added, hint, err := a.linkActionProjectsForLane(ctx, t.Owner, t.ID, strings.TrimSpace(run.Lane), run.MachineID, run.Workspace)
	if err != nil {
		a.log.Warn("relay: 派路后自动关联项目失败", zap.String("task", t.ID), zap.String("lane", run.Lane), zap.Error(err))
		m["projectLinkError"] = err.Error()
		return
	}
	if hint != nil {
		ids := make([]string, 0, len(hint.Candidates))
		for _, c := range hint.Candidates {
			ids = append(ids, c.RobinProjectID)
		}
		m["projectLinkSkipped"] = map[string]any{"reason": "repo_matches_multiple_projects", "repo": hint.Repo, "candidates": ids}
	}
	if len(added) == 0 {
		return
	}
	ids := make([]string, 0, len(added))
	for _, p := range added {
		ids = append(ids, p.RobinProjectID)
	}
	m["projectLinks"] = ids
}
