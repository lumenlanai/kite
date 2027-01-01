package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
)

// 草稿可以依赖其他会话或项目管理应用中的里程碑和判据。
//
// 一条草稿可以声明：等另一条行动结束、等项目管理应用某个里程碑关闭、等项目管理应用某个里程碑上的某条判据达成。
// 依赖没满足时，启动（预览与确认两步）一律被拒，回 dependency_unmet 并列出还在等的项；
// 全部满足时给用户发一条「可以启动了」的通知，只发一次。
//
// 「已满足」不落库，每次读时对着行动 / 项目管理应用现状算（事实在源头：行动结束写在行动上，里程碑与判据写在项目管理应用）。
// 项目管理应用读不到时按「未满足、原因是读不到」处理，不放行。
//
// 触发（主信号 → 兜底）：
//   - 行动结束：performTaskEnd 之后立刻核对等它的草稿（reconcileDependents），这是行动依赖的主信号；
//   - 项目管理应用没有变更回调，也没有可订阅的事件：里程碑 / 判据的变化只能靠读，所以由 sweepActionDependencies 挂在
//     runDecisionSweeper 的节拍上兜底（至多每 10 分钟一轮、一轮至多 50 条草稿、同一轮同一个项目只读一次项目管理应用）；
//   - 同一个兜底也补行动结束那条路上没发出去的通知（relay 重启、通知写入失败）。

var (
	errDependencyLimit          = errors.New("dependency_limit_reached")
	errDependencyCycle          = errors.New("dependency_cycle")
	errDependencyNotFound       = errors.New("dependency_not_found")
	errDependencyTargetNotFound = errors.New("dependency_target_not_found")
	errDependencyTargetInvalid  = errors.New("dependency_target_invalid")
	errDependencyUnmet          = errors.New("dependency_unmet")
	// errDependencyChanged：确认启动检查过依赖之后、提交之前，草稿又加了依赖。这次启动作废，重新预览再确认。
	errDependencyChanged = errors.New("dependency_changed")
)

// 项目管理应用读取的用途（写进审计，用户能看到云鸢替他读了什么、为了什么）。
const ecoReadPurposeActionDependency = "action_dependency"

// 兜底扫描的节拍与上限。
const (
	dependencySweepEvery    = 10 * time.Minute
	dependencySweepBatch    = 50
	dependencySweepTimeout  = 45 * time.Second
	dependencyNoticeRetries = 5
	dependencyWalkMaxNodes  = 200
)

// 依赖没满足的原因（界面按码查文案）。
const (
	depReasonWaiting          = "waiting"             // 还在等
	depReasonTargetMissing    = "target_missing"      // 被等的行动 / 里程碑 / 判据已经不存在
	depReasonRobinUnreadable  = "robin_unreadable"    // 项目管理应用此刻读不到，无法确认
	depReasonMilestoneDropped = "milestone_abandoned" // 里程碑被放弃，不会再关闭
)

// dependencyView 是一个依赖加上它此刻的满足情况。
type dependencyView struct {
	ActionDependency
	Satisfied bool   `json:"satisfied"`
	Reason    string `json:"reason,omitempty"`
}

// dependencyUnmetError：启动被依赖拦下，带上还在等的项。
type dependencyUnmetError struct{ Items []dependencyView }

func (e dependencyUnmetError) Error() string        { return errDependencyUnmet.Error() }
func (e dependencyUnmetError) Is(target error) bool { return target == errDependencyUnmet }

// dependencyInput 是添加依赖的参数：kind 决定其余哪些字段必填。
type dependencyInput struct {
	Kind string `json:"kind"`
	// kind=action：被等的行动，编号与代号二选一。
	ActionID string `json:"actionId,omitempty"`
	Codename string `json:"codename,omitempty"`
	// kind=milestone 或 criterion 时填写所依赖的项目和里程碑；criterion 还需要判据编号。
	RobinProjectID string `json:"robinProjectId,omitempty"`
	MilestoneID    string `json:"milestoneId,omitempty"`
	CriterionCode  string `json:"criterionCode,omitempty"`
}

func (in dependencyInput) valid() bool {
	if len(in.ActionID) > 64 || len(in.Codename) > 200 || len(in.RobinProjectID) > 160 || len(in.MilestoneID) > 160 || len(in.CriterionCode) > 64 {
		return false
	}
	switch in.Kind {
	case depKindAction:
		return (in.ActionID == "") != (strings.TrimSpace(in.Codename) == "") && in.RobinProjectID == "" && in.MilestoneID == "" && in.CriterionCode == ""
	case depKindMilestone:
		return in.RobinProjectID != "" && in.MilestoneID != "" && in.CriterionCode == "" && in.ActionID == "" && in.Codename == ""
	case depKindCriterion:
		return in.RobinProjectID != "" && in.MilestoneID != "" && in.CriterionCode != "" && in.ActionID == "" && in.Codename == ""
	}
	return false
}

// resolveDependency 把参数落成要存的依赖（校验目标存在、取名字）。不写库。
func (a *App) resolveDependency(ctx context.Context, t AgentTask, in dependencyInput) (ActionDependency, error) {
	if !in.valid() {
		return ActionDependency{}, errInvalidArguments
	}
	if err := scanDossierText(in.ActionID, in.Codename, in.RobinProjectID, in.MilestoneID, in.CriterionCode); err != nil {
		return ActionDependency{}, err
	}
	d := ActionDependency{Owner: t.Owner, TaskID: t.ID, Kind: in.Kind, CreatedAt: time.Now().UTC()}
	if in.Kind == depKindAction {
		target, err := a.resolveDossierTask(ctx, t.Owner, dossierTarget{ActionID: in.ActionID, Codename: in.Codename})
		if err != nil {
			if errors.Is(err, errActionNotFound) || errors.Is(err, errActionNotCodenm) {
				return ActionDependency{}, errDependencyTargetNotFound
			}
			return ActionDependency{}, err
		}
		if target.ID == t.ID {
			return ActionDependency{}, errDependencyCycle
		}
		d.TargetTaskID, d.Label = target.ID, textx.TruncRunes(target.Codename, 100)
		return d, nil
	}
	m, err := a.projectsSource().Milestone(ctx, t.Owner, ecoReadPurposeActionDependency, in.RobinProjectID, in.MilestoneID)
	if err != nil {
		var tf *ext.ProjectToolFailure
		if errors.As(err, &tf) && tf.Code == "not_found" {
			return ActionDependency{}, errDependencyTargetNotFound
		}
		return ActionDependency{}, bindingReadError{cause: err}
	}
	found := &m
	if found.Status == "abandoned" {
		// 被放弃的里程碑不会再关闭，等它等于永远启动不了。
		return ActionDependency{}, errDependencyTargetInvalid
	}
	d.RobinProjectID, d.MilestoneID, d.Label = in.RobinProjectID, in.MilestoneID, textx.TruncRunes(found.Name, 100)
	if in.Kind == depKindCriterion {
		ok := false
		for _, c := range found.Criteria {
			if c.Code == in.CriterionCode {
				ok = true
				break
			}
		}
		if !ok {
			return ActionDependency{}, errDependencyTargetNotFound
		}
		d.CriterionCode = in.CriterionCode
		d.Label = textx.TruncRunes(found.Name, 80) + " · " + in.CriterionCode
	}
	return d, nil
}

// dependencyReaches：从 from 这条行动出发，沿「它在等谁」一路走，能不能走到 want。
// 只沿仍是草稿的行动走：启动过的行动不会再等任何事，它留下的旧记录不构成环。
func (a *App) dependencyReaches(ctx context.Context, owner, from, want string) (bool, error) {
	seen := map[string]bool{}
	queue := []string{from}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == want {
			return true, nil
		}
		if seen[id] {
			continue
		}
		if seen[id] = true; len(seen) > dependencyWalkMaxNodes {
			return false, errDependencyCycle // 链长得不正常：宁可拒收，也不放一个查不清的环进去
		}
		t, found, err := a.tasks.GetTask(ctx, id)
		if err != nil {
			return false, err
		}
		if !found || t.Owner != owner || t.DeletedAt != nil || t.codenameState() != actionStateDraft {
			continue
		}
		deps, err := a.dossier.ListDependencies(ctx, owner, id)
		if err != nil {
			return false, err
		}
		for _, d := range deps {
			if d.Kind == depKindAction {
				queue = append(queue, d.TargetTaskID)
			}
		}
	}
	return false, nil
}

// addActionDependency 给草稿加一个依赖；同一个依赖重复添加是幂等的（created=false）。
func (a *App) addActionDependency(ctx context.Context, owner string, actor dossierActor, taskID string, in dependencyInput) (dependencyView, bool, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return dependencyView{}, false, err
	}
	if t.codenameState() != actionStateDraft {
		return dependencyView{}, false, errActionState
	}
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return dependencyView{}, false, err
	}
	d, err := a.resolveDependency(ctx, t, in)
	if err != nil {
		return dependencyView{}, false, err
	}
	// 成环检查、「还是草稿」的复核与写入放在同一把锁里：两个人同时加 A→B 与 B→A 不会一起通过；
	// 启动提交也拿这把锁（executeActionStart），所以「启动正在提交」与「又加一个依赖」只会有一个先到。
	// 存储层的任务行锁里还会再核对一次草稿（TaskGuard.Draft），这里的复核只是更早、更清楚地回错。
	a.dependencyMu.Lock()
	var created bool
	cur, err := a.loadCodenameTask(ctx, owner, taskID)
	switch {
	case err != nil:
	case cur.codenameState() != actionStateDraft:
		err = errActionState
	case d.Kind == depKindAction:
		var cyclic bool
		if cyclic, err = a.dependencyReaches(ctx, owner, d.TargetTaskID, t.ID); err == nil && cyclic {
			err = errDependencyCycle
		}
	}
	if err == nil {
		d, created, err = a.dossier.AddDependency(ctx, d)
	}
	a.dependencyMu.Unlock()
	if err != nil {
		return dependencyView{}, false, err
	}
	if created {
		a.afterDependencyChange(ctx, t, actor, "添加启动依赖："+dependencyPhrase(dependencyView{ActionDependency: d}))
	}
	view := a.viewOfDependency(ctx, t, d)
	return view, created, nil
}

// removeActionDependency 去掉草稿的一个依赖。
func (a *App) removeActionDependency(ctx context.Context, owner string, actor dossierActor, taskID, depID string) error {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return err
	}
	if t.codenameState() != actionStateDraft {
		return errActionState
	}
	if err = a.authorizeDossierWrite(t, actor, ""); err != nil {
		return err
	}
	if len(depID) > 40 {
		return errInvalidArguments
	}
	deps, err := a.dossier.ListDependencies(ctx, owner, t.ID)
	if err != nil {
		return err
	}
	var gone ActionDependency
	for _, d := range deps {
		if d.ID == depID {
			gone = d
		}
	}
	removed, err := a.dossier.RemoveDependency(ctx, owner, t.ID, depID)
	if err != nil {
		return err
	}
	if !removed {
		return errDependencyNotFound
	}
	a.afterDependencyChange(ctx, t, actor, "去掉启动依赖："+dependencyPhrase(dependencyView{ActionDependency: gone}))
	return nil
}

// afterDependencyChange：依赖变了——记一条运行记录与审计、刷新事务已提交的游标、
// 并核对一次：用户这一手之后如果已经全部满足，就不必再为它发「可以启动了」。
func (a *App) afterDependencyChange(ctx context.Context, t AgentTask, actor dossierActor, note string) {
	a.refreshOverviewRevision(ctx, t)
	_, _ = a.appendDossierLog(ctx, t, logKindState, note, actor.writer(), nil)
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: t.Owner, Result: "ok", Detail: appAuditDetail(ctx, "task="+t.ID+" dependency by="+actor.writer())})
	if views, err := a.evaluateDependencies(ctx, t); err == nil && allDependenciesSatisfied(views) {
		if _, err := a.dossier.SettleDependencies(ctx, t.Owner, t.ID, dependencyViewIDs(views), time.Now()); err != nil {
			a.log.Warn("relay: 依赖结清标记失败", zap.String("task", t.ID), zap.Error(err))
		}
	}
	a.broadcastFleet()
}

func dependencyViewIDs(views []dependencyView) []string {
	ids := make([]string, 0, len(views))
	for _, v := range views {
		ids = append(ids, v.ID)
	}
	return ids
}

func dependencyIDs(deps []ActionDependency) []string {
	ids := make([]string, 0, len(deps))
	for _, d := range deps {
		ids = append(ids, d.ID)
	}
	return ids
}

func allDependenciesSatisfied(views []dependencyView) bool {
	for _, v := range views {
		if !v.Satisfied {
			return false
		}
	}
	return len(views) > 0
}

// dependencyPhrase 是一个依赖的人话（给运行记录与智能体的提示用）。
func dependencyPhrase(v dependencyView) string {
	switch v.Kind {
	case depKindAction:
		return "会话「" + v.Label + "」结束"
	case depKindMilestone:
		return "里程碑「" + v.Label + "」关闭"
	}
	return "判据「" + v.Label + "」达成"
}

// ── 求值 ────────────────────────────────────────────────────────────────────

type robinMilestonesResult struct {
	ms  []ext.ProjectMilestone
	err error
}

// dependencyEvaluator 在一轮求值里缓存项目管理应用读取：同一个项目只读一次。
// shared=true 时再借一份 20 秒的进程内缓存（页面轮询用，免得开着草稿页就一直读项目管理应用）；
// 启动闸门与通知核对永远不用它：放行与「可以启动了」必须是现读的结果。
type dependencyEvaluator struct {
	a        *App
	owner    string
	projects map[string]robinMilestonesResult
}

func (a *App) newDependencyEvaluator(owner string) *dependencyEvaluator {
	return &dependencyEvaluator{a: a, owner: owner, projects: map[string]robinMilestonesResult{}}
}

func (a *App) newSharedDependencyEvaluator(owner string) *dependencyEvaluator {
	return a.newDependencyEvaluator(owner)
}

func (e *dependencyEvaluator) milestones(ctx context.Context, project, milestone string) robinMilestonesResult {
	projectKey := project + "\x00" + milestone
	if r, ok := e.projects[projectKey]; ok {
		return r
	}
	m, err := e.a.projectsSource().Milestone(ctx, e.owner, ecoReadPurposeActionDependency, project, milestone)
	r := robinMilestonesResult{err: err}
	if err == nil {
		r.ms = []ext.ProjectMilestone{m}
	}
	e.projects[projectKey] = r

	return r
}

func (e *dependencyEvaluator) view(ctx context.Context, d ActionDependency) dependencyView {
	v := dependencyView{ActionDependency: d, Reason: depReasonWaiting}
	switch d.Kind {
	case depKindAction:
		target, found, err := e.a.tasks.GetTask(ctx, d.TargetTaskID)
		switch {
		case err != nil:
			return v // 读不到行动库：不放行，仍是「在等」
		case !found || target.Owner != e.owner || target.DeletedAt != nil:
			v.Reason = depReasonTargetMissing
		case target.EndedAt != nil || target.codenameState() == actionStateEnded:
			v.Satisfied, v.Reason = true, ""
		}
		return v
	case depKindMilestone, depKindCriterion:
		res := e.milestones(ctx, d.RobinProjectID, d.MilestoneID)
		if res.err != nil {
			v.Reason = depReasonRobinUnreadable
			return v
		}
		var m *ext.ProjectMilestone
		for i := range res.ms {
			if res.ms[i].ID == d.MilestoneID {
				m = &res.ms[i]
				break
			}
		}
		if m == nil {
			v.Reason = depReasonTargetMissing
			return v
		}
		if d.Kind == depKindMilestone {
			switch m.Status {
			case "closed":
				v.Satisfied, v.Reason = true, ""
			case "abandoned":
				v.Reason = depReasonMilestoneDropped
			}
			return v
		}
		for _, c := range m.Criteria {
			if c.Code == d.CriterionCode {
				if c.Met {
					v.Satisfied, v.Reason = true, ""
				}
				return v
			}
		}
		v.Reason = depReasonTargetMissing
	}
	return v
}

// evaluateDependencies 读出草稿的全部依赖并求值。
func (a *App) evaluateDependencies(ctx context.Context, t AgentTask) ([]dependencyView, error) {
	deps, err := a.dossier.ListDependencies(ctx, t.Owner, t.ID)
	if err != nil {
		return nil, err
	}
	return a.evaluateDependencyList(ctx, a.newDependencyEvaluator(t.Owner), deps), nil
}

func (a *App) evaluateDependencyList(ctx context.Context, ev *dependencyEvaluator, deps []ActionDependency) []dependencyView {
	views := make([]dependencyView, 0, len(deps))
	for _, d := range deps {
		views = append(views, ev.view(ctx, d))
	}
	return views
}

func (a *App) viewOfDependency(ctx context.Context, t AgentTask, d ActionDependency) dependencyView {
	return a.newDependencyEvaluator(t.Owner).view(ctx, d)
}

// checkLaunchDependencies 是启动闸门：草稿还有没满足的依赖就拒绝。预览与确认两步都过这里。
// 通过时返回这次核对过的依赖编号：确认启动在提交前会拿它再比对一次（launchDependenciesUnchanged），
// 核对到提交之间新加的依赖一律不放行。
func (a *App) checkLaunchDependencies(ctx context.Context, t AgentTask) ([]string, error) {
	if t.codenameState() != actionStateDraft {
		return nil, nil
	}
	views, err := a.evaluateDependencies(ctx, t)
	if err != nil {
		return nil, err
	}
	var unmet []dependencyView
	for _, v := range views {
		if !v.Satisfied {
			unmet = append(unmet, v)
		}
	}
	if len(unmet) > 0 {
		return nil, dependencyUnmetError{Items: unmet}
	}
	return dependencyViewIDs(views), nil
}

// launchDependenciesUnchanged 在启动提交前、持着 dependencyMu 调用：草稿现在的依赖必须都在刚才核对过的那一组里。
// 持锁期间不会再有依赖写进来（addActionDependency 同一把锁），所以紧接着的提交看到的就是这一组。
func (a *App) launchDependenciesUnchanged(ctx context.Context, t AgentTask, checked []string) error {
	deps, err := a.dossier.ListDependencies(ctx, t.Owner, t.ID)
	if err != nil {
		return err
	}
	for _, d := range deps {
		if !slices.Contains(checked, d.ID) {
			return errDependencyChanged
		}
	}
	return nil
}

// dependencyUnmetHint 是给智能体的提示：还在等什么、下一步做什么。
func dependencyUnmetHint(items []dependencyView, o sessiontools.TextOverlay) string {
	parts := make([]string, 0, len(items))
	for _, v := range items {
		p := dependencyPhrase(v)
		switch v.Reason {
		case depReasonRobinUnreadable:
			p += "（" + o.Unit("eco.rt.dependency.unmet_unreadable", nil) + "）"
		case depReasonTargetMissing:
			p += "（它已经不存在，去掉这个依赖才能继续）"
		case depReasonMilestoneDropped:
			p += "（这个里程碑已被放弃，不会再关闭，去掉这个依赖才能继续）"
		}
		parts = append(parts, p)
	}
	return "这条草稿还在等：" + strings.Join(parts, "；") + "。依赖没满足时启动会一直被拒，不能绕过；等它们满足后再启动，" +
		"用 list_action_dependencies 看现状。已经不需要的依赖用 remove_action_dependency 去掉。"
}

// ── 通知 ────────────────────────────────────────────────────────────────────

// dependencyFingerprint：这批依赖的指纹。依赖集合变了（又加了一个）之后再次全部满足，算新的一次通知。
func dependencyFingerprint(deps []ActionDependency) string {
	ids := make([]string, 0, len(deps))
	for _, d := range deps {
		ids = append(ids, d.ID)
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return hex.EncodeToString(sum[:])[:16]
}

// reconcileDependencies 核对一条草稿：依赖全部满足就发一次「可以启动了」并结清；草稿已经不是草稿就静默结清。
// 返回 error 表示这次没处理完（留着，下一个信号或兜底扫描再来）。
//
// 结清只结本次核对过的那一组依赖（按编号）：发通知期间新加的依赖不受影响，它们满足时还会再通知。
// 通知连续写失败的次数落库（RecordNoticeFailure）：达到上限就放弃重投、落审计并结清；
// 「放弃」这个结清写不进去时次数仍在库里，下一轮只补写结清，不会重新数、更不会再往通知里重投。
func (a *App) reconcileDependencies(ctx context.Context, ev *dependencyEvaluator, owner, taskID string) error {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil || t.codenameState() != actionStateDraft {
		if err != nil && !errors.Is(err, errActionNotFound) {
			return err
		}
		ids, lerr := a.dossier.ListDependencies(ctx, owner, taskID)
		if lerr != nil {
			return lerr
		}
		_, serr := a.dossier.SettleDependencies(ctx, owner, taskID, dependencyIDs(ids), time.Now())
		return serr
	}
	deps, err := a.dossier.ListDependencies(ctx, owner, taskID)
	if err != nil {
		return err
	}
	var pending []ActionDependency
	attempts := 0
	for _, d := range deps {
		if d.NotifiedAt == nil {
			pending = append(pending, d)
			attempts = max(attempts, d.NoticeAttempts)
		}
	}
	if len(pending) == 0 {
		return nil // 都已结清（通知发过，或用户自己改完依赖后就已满足）：不再为它发通知
	}
	if attempts >= dependencyNoticeRetries {
		return a.giveUpDependencyNotice(ctx, t, pending)
	}
	if !allDependenciesSatisfied(a.evaluateDependencyList(ctx, ev, deps)) {
		return nil
	}
	if err = a.emitDependenciesReady(ctx, t, deps); err != nil {
		n, rerr := a.dossier.RecordNoticeFailure(ctx, owner, taskID, dependencyIDs(pending))
		if rerr != nil {
			a.log.Error("relay: 依赖通知失败次数没能落库", zap.String("task", taskID), zap.Error(rerr))
			return errors.Join(err, rerr)
		}
		a.log.Warn("relay: 草稿依赖通知写入失败", zap.String("task", taskID), zap.Int("attempt", n), zap.Error(err))
		if n >= dependencyNoticeRetries {
			return errors.Join(err, a.giveUpDependencyNotice(ctx, t, pending))
		}
		return err
	}
	_, err = a.dossier.SettleDependencies(ctx, owner, taskID, dependencyIDs(pending), time.Now())
	return err
}

// giveUpDependencyNotice：重试预算用完，落审计与告警并把这一组结清。结清写失败就返回错误、下一轮再补，次数不清零。
func (a *App) giveUpDependencyNotice(ctx context.Context, t AgentTask, pending []ActionDependency) error {
	if _, err := a.dossier.SettleDependencies(ctx, t.Owner, t.ID, dependencyIDs(pending), time.Now()); err != nil {
		a.log.Error("relay: 草稿依赖通知已放弃重投，但结清没写进去，下一轮补写", zap.String("task", t.ID), zap.Error(err))
		return err
	}
	a.log.Error("relay: 草稿依赖通知连续失败，已放弃重投", zap.String("task", t.ID))
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: t.Owner, Result: "failed", Detail: "task=" + t.ID + " dependencies_ready_notice_gave_up"})
	return nil
}

// emitDependenciesReady 发「可以启动了」。去重键由草稿与依赖集合推出：重复调用、重启后重放都落在同一条上。
func (a *App) emitDependenciesReady(ctx context.Context, t AgentTask, deps []ActionDependency) error {
	title := "「" + textx.TruncRunes(t.Codename, 24) + "」可以启动了"
	body := "它在等的事情都已完成，现在可以启动。"
	dedupe := "kite:action.dependencies_ready:" + t.ID + ":" + dependencyFingerprint(deps)
	payload := map[string]string{"noticeKind": "action_dependencies_ready", "actionId": t.ID, "codename": t.Codename}
	if a.notifyEnabled() {
		emitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if _, _, err := a.notify.Emit(emitCtx, notify.EmitInput{
			AccountID: t.Owner, Type: notify.TypeAgentNotice, Category: notify.CategorySession,
			Title: title, Body: body, Payload: jsonx.Must(payload), DedupeKey: dedupe,
		}); err != nil {
			return err
		}
	}
	if a.pushNotifier != nil {
		a.pushNotifier.Dispatch(pushEvent{
			UserID: t.Owner, Product: "kite", NotifType: notify.TypeAgentNotice, Title: title, Body: body,
			Deeplink: kiteActionDeeplink(t.ID), DedupeKey: dedupe, ThreadID: "action:" + t.ID, TS: time.Now().Unix(),
		})
	}
	a.audit.Log(AuditEntry{Kind: AuditTaskDossier, Actor: t.Owner, Result: "ok", Detail: "task=" + t.ID + " dependencies_ready"})
	return nil
}

// reconcileDependents 是行动结束这个主信号：核对所有在等它的草稿。失败的留给兜底扫描。
func (a *App) reconcileDependents(owner, endedTaskID string) {
	if a.dossier == nil || a.tasks == nil {
		return
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), dependencySweepTimeout)
	defer cancel()
	ids, err := a.dossier.ListDependentTasks(ctx, owner, endedTaskID, dependencySweepBatch)
	if err != nil {
		a.log.Warn("relay: 查找等待这条行动的草稿失败，留给兜底扫描", zap.String("task", endedTaskID), zap.Error(err))
		return
	}
	ev := a.newDependencyEvaluator(owner)
	for _, id := range ids {
		if err := a.reconcileDependencies(ctx, ev, owner, id); err != nil {
			a.log.Warn("relay: 草稿依赖核对失败，留给兜底扫描", zap.String("task", id), zap.Error(err))
		}
	}
}

// sweepActionDependencies 是兜底扫描，挂在 runDecisionSweeper 的节拍上。
// poll-ok: 行动结束事件是行动依赖的主信号；项目管理应用没有变更回调，里程碑 / 判据只能读。
// 上限：至多每 dependencySweepEvery 一轮、一轮至多 dependencySweepBatch 条草稿，游标轮转保证排在后面的不被饿死。
func (a *App) sweepActionDependencies(ctx context.Context) {
	if a.dossier == nil || a.tasks == nil {
		return
	}
	a.dependencySweepMu.Lock()
	defer a.dependencySweepMu.Unlock()
	if time.Since(a.dependencySweepLast) < dependencySweepEvery {
		return
	}
	a.dependencySweepLast = time.Now()
	ctx, cancel := context.WithTimeout(ctx, dependencySweepTimeout)
	defer cancel()
	refs, err := a.dossier.ListWaitingDependencyTasks(ctx, a.dependencySweepCursor, dependencySweepBatch)
	if err != nil {
		a.log.Warn("relay: 草稿依赖兜底扫描失败", zap.Error(err))
		return
	}
	if len(refs) < dependencySweepBatch {
		a.dependencySweepCursor = DependencyTaskRef{}
	} else {
		a.dependencySweepCursor = refs[len(refs)-1]
	}
	evaluators := map[string]*dependencyEvaluator{}
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		ev := evaluators[ref.Owner]
		if ev == nil {
			ev = a.newDependencyEvaluator(ref.Owner)
			evaluators[ref.Owner] = ev
		}
		a.settleOrRetryDependencies(ctx, ev, ref)
	}
}

// settleOrRetryDependencies：核对一条草稿并记下没处理完的原因。重试预算在库里（见 reconcileDependencies），这里不留状态。
func (a *App) settleOrRetryDependencies(ctx context.Context, ev *dependencyEvaluator, ref DependencyTaskRef) {
	if err := a.reconcileDependencies(ctx, ev, ref.Owner, ref.TaskID); err != nil {
		a.log.Warn("relay: 草稿依赖核对失败，留给下一轮", zap.String("task", ref.TaskID), zap.Error(err))
	}
}
