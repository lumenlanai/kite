package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// 将行动当前状态收集为续接包。
//
// 续接包不单独存，每次读取时现场组装：新主对话收到的第一句就是它。上限 24 KB（能放进交接说明的首句里，还留出余量）。
// 文件只给目录不带正文，需要细节让接手者自己用工具去读，不读前任机器上的本地路径（渐进式披露）。

const (
	resumePackMaxBytes = 24 << 10
	// 按段分配字节预算（中文一个字 3 字节，不能按字数估）：目标约 8 KB 内，分路名册与待办保底不截，
	// 其余按「运行记录 → 文件目录 → 引用 → 前任说明 → 目标」的顺序让位。
	resumePackGoalBytes    = 8 << 10
	resumePackHandoffBytes = 4 << 10
	resumePackLogBytes     = 6 << 10
	resumePackFilesBytes   = 3 << 10
	// 绑定里程碑的判据进度、未合入的 PR：接手后第一眼要看的事实，预算给足，让位顺序排在目标之后。
	resumePackBindingsBytes = 3 << 10
	resumePackPRBytes       = 2 << 10
	resumePackRefsBytes     = 2 << 10
	resumePackLogTail       = 30
	// 文字里「达成条件」一节的预算：装不下就按 标题全文 → 标题 60 字 + 备注 40 字 → 标题 24 字 逐档收紧，条目一条不少。
	resumePackCriteriaBytes   = 5 << 10
	resumeTightNoticeRunes    = 40
	resumeTightLaneTitleRunes = 24
	// 名册里每路最多写几项交付：平时 3 项，文字压紧时 2 项。
	resumeLaneDeliveredShown      = 3
	resumeTightLaneDeliveredShown = 2
)

type resumeSessionView struct {
	SessionID  string `json:"sessionId"`
	Machine    string `json:"machine,omitempty"`
	Agent      string `json:"agent,omitempty"`
	State      string `json:"state"` // running / waiting / ended / removed
	LastNotice string `json:"lastNotice,omitempty"`
}

type resumeLaneView struct {
	ReworkCount              int               `json:"reworkCount"`
	IntakeIDs                []string          `json:"intakeIds,omitempty"`
	DependencyOverrideReason string            `json:"dependencyOverrideReason,omitempty"`
	Kind                     string            `json:"kind,omitempty"`
	Scenes                   []string          `json:"scenes,omitempty"`
	Tags                     []string          `json:"tags,omitempty"`
	Covers                   []LaneCover       `json:"covers,omitempty"`
	DependsOn                []string          `json:"dependsOn,omitempty"`
	Brief                    *laneBriefView    `json:"brief,omitempty"`
	Carrier                  *laneCarrierView  `json:"carrier,omitempty"`
	Deliverables             []LaneDeliverable `json:"deliverables,omitempty"`
	// DeliverablesMore：去重并封顶后没带上的交付条数（续接包里才会填）。
	DeliverablesMore int          `json:"deliverablesMore,omitempty"`
	Reviews          []LaneReview `json:"reviews,omitempty"`

	actionLaneWire
	DeclaredStatus string             `json:"declaredStatus"`
	Derived        laneDerived        `json:"derived"`
	Session        *resumeSessionView `json:"session,omitempty"`
	// compact：续接包装箱到最后一档时置位，这一路只按 resumeLaneMin 序列化。不进 JSON，只影响序列化形态。
	compact bool
	// aliases：紧凑名册里项目管理应用判据覆盖用的「项目 / 里程碑」别名（与 actionResumePack.MilestoneAliases 同一份）。不进 JSON。
	aliases       map[[2]string]string
	compactCovers *resumeCoversMin
}

// resumeLaneMin 是续接包里一路的最小名册投影：路编号、状态、会话（编号与状态）、报告路径，
// 以及分组形态的覆盖（一个坐标都不丢，只是不再每条重复字段名和 kind）。
type resumeLaneMin struct {
	Role        string             `json:"role,omitempty"`
	Coordinator string             `json:"coordinator,omitempty"`
	Rev         uint64             `json:"rev"`
	LaneKey     string             `json:"laneKey"`
	Status      string             `json:"status"`
	Session     *resumeSessionView `json:"session,omitempty"`
	Covers      *resumeCoversMin   `json:"covers,omitempty"`
	ReportDoc   string             `json:"reportDoc,omitempty"`
	Truncated   bool               `json:"truncated,omitempty"`
}

// resumeCoversMin 是覆盖的分组形态：
//
//	local：自有条件编号；
//	robin：项目管理应用判据覆盖，每条是 [别名, 判据编号]（别名在顶层 milestoneAliases 里对应 [项目, 里程碑]），
//	       没有别名可用时是完整的 [项目, 里程碑, 判据编号]；
//	other：其余覆盖，项目与里程碑坐标同样使用别名。
type resumeCoversMin struct {
	Local []string           `json:"local,omitempty"`
	Robin [][]string         `json:"robin,omitempty"`
	Other []resumeOtherCover `json:"other,omitempty"`
}

type resumeOtherCover struct {
	LaneCover
	Alias     string `json:"alias,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

const resumeCoverMaxBytes = 200

func groupLaneCovers(cs []LaneCover, aliases map[[2]string]string) *resumeCoversMin {
	if len(cs) == 0 {
		return nil
	}
	g := &resumeCoversMin{}
	for _, c := range cs {
		pair := [2]string{c.ProjectID, c.MilestoneID}
		alias := aliases[pair]
		shortAlias := alias != "" && boundedResumeAlias(alias, pair) != pair
		plain := c.EvidenceStage == "" && c.PlanItemID == "" && c.LaneKey == "" && c.Reason == ""
		if plain && c.Kind == "local_criterion" && pair == ([2]string{}) && resumeJSONSize(c.Code) <= resumeCoverMaxBytes {
			g.Local = append(g.Local, c.Code)
			continue
		}
		if plain && c.Kind == "robin_criterion" && !shortAlias {
			coords := []string{c.ProjectID, c.MilestoneID, c.Code}
			if alias != "" {
				coords = []string{alias, c.Code}
			}
			if resumeJSONSize(coords) <= resumeCoverMaxBytes {
				g.Robin = append(g.Robin, coords)
				continue
			}
		}
		g.Other = append(g.Other, compactResumeCover(c, alias, shortAlias))
	}
	return g
}

func compactResumeCover(c LaneCover, alias string, shortAlias bool) resumeOtherCover {
	item := resumeOtherCover{LaneCover: c, Alias: alias, Truncated: shortAlias}
	if alias != "" {
		item.ProjectID, item.MilestoneID = "", ""
	}
	if c.Kind == "support" {
		item.Reason = clampRunes(oneLine(c.Reason), 40)
		item.Truncated = item.Truncated || item.Reason != c.Reason
	}
	fields := []*string{&item.ProjectID, &item.MilestoneID, &item.PlanItemID, &item.Code,
		&item.LaneKey, &item.Reason, &item.EvidenceStage, &item.Kind}
	for size := resumeJSONSize(item); size > resumeCoverMaxBytes; size = resumeJSONSize(item) {
		if !item.Truncated {
			item.Truncated = true
			continue
		}
		longest, maxBytes := fields[0], 0
		for _, field := range fields {
			if n := resumeJSONSize(*field) - 2; n > maxBytes {
				longest, maxBytes = field, n
			}
		}
		budget := max(len("…"), maxBytes-(size-resumeCoverMaxBytes))
		*longest = boundResumeJSONString(*longest, budget)
	}
	return item
}

// resumeAliasMark 标记一条还没还原的别名覆盖：读回单独一路时没有别名表，先把别名放在 MilestoneID 前面带这个记号，
// 整份续接包读回时（actionResumePack.UnmarshalJSON）按 milestoneAliases 还原成完整的项目与里程碑。
const resumeAliasMark = "@"

// ungroup 还原成逐条覆盖（顺序为 自有条件、项目管理应用判据、其余；分组不保留原来的交错顺序）。
func (g *resumeCoversMin) ungroup() []LaneCover {
	if g == nil {
		return nil
	}
	var out []LaneCover
	for _, code := range g.Local {
		out = append(out, LaneCover{Kind: "local_criterion", Code: code})
	}
	for _, r := range g.Robin {
		switch len(r) {
		case 3:
			out = append(out, LaneCover{Kind: "robin_criterion", ProjectID: r[0], MilestoneID: r[1], Code: r[2]})
		case 2:
			out = append(out, LaneCover{Kind: "robin_criterion", MilestoneID: resumeAliasMark + r[0], Code: r[1]})
		}
	}
	for _, item := range g.Other {
		c := item.LaneCover
		if item.Alias != "" {
			c.MilestoneID = resumeAliasMark + item.Alias
		}
		out = append(out, c)
	}
	return out
}

// resolveAliases 把读回的别名覆盖还原成完整坐标。别名表里没有的别名保持原样（带记号），不猜。
func (p *actionResumePack) resolveAliases() {
	if len(p.MilestoneAliases) == 0 {
		return
	}
	for i := range p.Lanes {
		for j, c := range p.Lanes[i].Covers {
			if c.ProjectID != "" || !strings.HasPrefix(c.MilestoneID, resumeAliasMark) {
				continue
			}
			if pair, ok := p.MilestoneAliases[strings.TrimPrefix(c.MilestoneID, resumeAliasMark)]; ok {
				p.Lanes[i].Covers[j].ProjectID, p.Lanes[i].Covers[j].MilestoneID = pair[0], pair[1]
			}
		}
	}
}

// UnmarshalJSON 读回整份续接包后，把紧凑名册里的别名覆盖还原成完整坐标。
func (p *actionResumePack) UnmarshalJSON(b []byte) error {
	type plain actionResumePack // 没有方法，避免递归
	if err := json.Unmarshal(b, (*plain)(p)); err != nil {
		return err
	}
	p.resolveAliases()
	return nil
}

func (v resumeLaneView) MarshalJSON() ([]byte, error) {
	if v.compact {
		covers := v.compactCovers
		truncated := covers != nil && slices.ContainsFunc(covers.Other, func(c resumeOtherCover) bool { return c.Truncated })
		compact := resumeLaneMin{Role: v.Role, Coordinator: v.Coordinator, Rev: v.Rev, LaneKey: v.LaneKey, Status: v.Status,
			Session: v.Session, Covers: covers, ReportDoc: v.ReportDoc, Truncated: truncated}
		if size := resumeJSONSize(compact); size > 12<<10 {
			compact.Role, compact.Coordinator, compact.Truncated = "", "", true
			if size = resumeJSONSize(compact); size > 12<<10 {
				allowance := resumeJSONSize(compact.ReportDoc) - 2 - (size - (12 << 10))
				compact.ReportDoc = boundResumeJSONString(compact.ReportDoc, allowance)
			}
		}
		return json.Marshal(compact)
	}
	type plain resumeLaneView // 没有方法，避免递归；字段与此前逐字相同
	return json.Marshal(plain(v))
}

// UnmarshalJSON 读回两种形态：完整的一路，或紧凑投影（covers 为分组对象）。
func (v *resumeLaneView) UnmarshalJSON(b []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return err
	}
	var grouped *resumeCoversMin
	if raw, ok := fields["covers"]; ok && len(raw) > 0 && raw[0] == '{' {
		grouped = &resumeCoversMin{}
		if err := json.Unmarshal(raw, grouped); err != nil {
			return err
		}
		delete(fields, "covers")
		b, _ = json.Marshal(fields)
	}
	type plain resumeLaneView
	p := (*plain)(v)
	if err := json.Unmarshal(b, p); err != nil {
		return err
	}
	if grouped != nil {
		v.Covers = grouped.ungroup()
	}
	return nil
}

type resumeFinalView struct {
	Path        string    `json:"path"`
	FinalizedAt time.Time `json:"finalizedAt"`
}

// actionResumePack 是结构化的续接包（MCP 的 get_action_resume_pack 与网页「接手后会看到」都读它）。
// resumeProposal 是续接包里一条在等用户确认的改条件申请。
type resumeProposal struct {
	ID        string    `json:"id"`
	Reason    string    `json:"reason"`
	Changes   int       `json:"changes"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type actionResumePack struct {
	Continuations []resumeContinuation `json:"continuations,omitempty"`
	Dossier       ext.DossierUsage     `json:"dossier"`
	teamNormsText string
	Rules         *resumeRulesView   `json:"rules,omitempty"`
	RulesWarning  string             `json:"rulesWarning,omitempty"`
	Digest        actionDigest       `json:"digest"`
	Intakes       []ActionWorkRecord `json:"intakes"`
	Submissions   []ActionWorkRecord `json:"submissions"`
	Truncated     map[string]int     `json:"truncated,omitempty"`
	BindingView   actionBindingView  `json:"bindingView"`
	Action        actionHeadView     `json:"action"`
	Goal          string             `json:"goal,omitempty"`
	GoalTruncated bool               `json:"goalTruncated,omitempty"`
	Finalized     []resumeFinalView  `json:"finalized,omitempty"`
	Lanes         []resumeLaneView   `json:"lanes"`
	// FinishedLanes：装箱最后一档，已收尾的路（完成 / 放弃 / 已交付且对话不在跑）只留路编号，完整名册用 get_action 读。
	FinishedLanes []string            `json:"finishedLanes,omitempty"`
	Unassigned    []resumeSessionView `json:"unassignedMembers,omitempty"`
	OpenTodos     []ActionTodo        `json:"openTodos"`
	Log           []ActionLogEntry    `json:"log"`
	LastHandoff   string              `json:"lastHandoff,omitempty"`
	Files         []ActionDoc         `json:"files"`
	Refs          []ActionRef         `json:"refs"`
	HeldNotices   int                 `json:"heldNotices"`
	// 行动概览：达成条件（含 version，更新状态要带它）与条件集修订号、等用户待办上的最近回复、
	// 主持不在期间用户处理过的待办 / 条件（还没送到主持终端的那些）。
	Criteria []resumeCriterionView `json:"criteria"`
	// 每个绑定里程碑的判据进度（读自项目管理应用）与各路交付里还没合入的 PR（读自 GitHub）。
	Milestones       []resumeMilestoneView `json:"milestones"`
	MilestonesStatus string                `json:"milestonesStatus"`
	// MilestonesFullRead 只在里程碑明细被篇幅裁剪时给出取回完整判据的工具与参数；未裁剪时为空。
	MilestonesFullRead  string     `json:"milestonesFullRead,omitempty"`
	PullRequests        []resumePR `json:"pullRequests"`
	MergedPullRequests  int        `json:"mergedPullRequests"`
	SkippedPullRequests int        `json:"skippedPullRequests,omitempty"`
	// PendingProposals 是主持申请改条件、用户还没处理的（避免新主持重复申请）。
	PendingProposals []resumeProposal  `json:"pendingProposals,omitempty"`
	CriteriaRev      int64             `json:"criteriaRev"`
	TodoReplies      []ActionTodoReply `json:"todoReplies,omitempty"`
	WhileAwayUpdate  []userUpdateEntry `json:"whileAway,omitempty"`
	Text             string            `json:"text"`
	// MilestoneAliases：紧凑名册里 covers.robin 与文字里绑定判据行用的别名表，别名 → [项目, 里程碑]。
	// 只在名册压到最小档时才有；没有这张表时 covers.robin 每条都是完整的 [项目, 里程碑, 判据编号]。
	MilestoneAliases map[string][2]string `json:"milestoneAliases,omitempty"`
	// 以下几个只在组装与装箱时用，不进 JSON。renderText 按装箱前的事实重新渲染文字，名册用传入的（已让位的）各路；
	// textLevel：0 完整，1 紧凑（条件标题、最近进展、交付写短），2 最小（名册一行一路：路编号 · 状态 · 会话编号，条件只写编号 / 版本 / 状态 / 进度）；
	// textOmit：按内部章节键整节不写。装箱超限时由 boundActionResumePack 逐步推进。
	renderText func(o resumeTextOpts) string
	textLevel  int
	textOmit   map[string]bool
	// logFull：运行记录压缩前各条的单行原文（按编号），truncated.logBody 据此按「最终保留的记录里正文被截短的条数」重算，
	// 同一条经过多个档位只计一次，后来被丢掉的记录不计。
	logFull  map[int64]string
	logTotal int
	paging   bool
}

type resumeRulesView struct {
	Items  []ruleRef `json:"items"`
	Tokens int       `json:"tokens"`
	text   string
}

func (a *App) resumeSessionViewOf(s Session) resumeSessionView {
	v := resumeSessionView{SessionID: s.ID, Machine: a.machineNameOnly(s.MachineID), Agent: s.Agent, State: "ended"}
	switch {
	case s.EndedAt == nil && s.SuspendedAt != nil:
		v.State = "offline"
	case s.Running && s.Blocked:
		v.State = "waiting"
	case s.Running:
		v.State = "running"
	}
	if s.LastNotice != nil {
		v.LastNotice = textx.TruncRunes(s.LastNotice.Text, 160)
	}
	return v
}

// heldNoticeCount：没人主持期间攒在行动名下、还没送出的成员提醒条数。
func (a *App) heldNoticeCount(ctx context.Context, t AgentTask) int {
	rows, err := a.pendingMemberNotices(ctx)
	if err != nil {
		return 0
	}
	n, hold := 0, holdRecipient(t.ID)
	for _, row := range rows {
		if row.Owner == t.Owner && row.Recipient == hold && memberNoticeOpen(row.Status) {
			n++
		}
	}
	return n
}

// buildResumePack 组装一条代号行动的续接包。
func (a *App) buildResumePack(ctx context.Context, owner, taskID string) (actionResumePack, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return actionResumePack{}, err
	}
	return a.buildResumePackFor(ctx, t)
}

func (a *App) buildResumePackFor(ctx context.Context, t AgentTask) (actionResumePack, error) {
	fail := func(part string, err error) (actionResumePack, error) {
		return actionResumePack{}, resumePartError{part, err}
	}
	pack := actionResumePack{Action: actionHeadOf(t)}
	if a.rules == nil {
		pack.RulesWarning = "rules_unavailable"
	} else if snap, readErr := a.rules.Snapshot(ctx, t.Owner); readErr != nil {
		pack.RulesWarning = "rules_unavailable"
	} else {
		block := renderRulesBlock(snap, ruleTarget{Kind: "host", Scenes: []string{"host"}}, rulesBlockTokenBudget)
		if block.Text != "" {
			pack.Rules = &resumeRulesView{Items: block.Items, Tokens: block.Tokens, text: block.Text}
		}
	}
	if a.hasTeamPolicy() {
		if snap, err := a.teamPolicy().TeamNormsSnapshot(ctx, t.Owner); err == nil {
			pack.teamNormsText = renderTeamNormsBlock(snap, ruleTarget{Kind: "host", Scenes: []string{"host"}}, "", teamNormsTokenBudget).Text
		}
	}
	var err error
	pack.Dossier, err = a.dossierUsage(ctx, t.Owner, t.ID)
	if err != nil {
		return fail("usage", err)
	}
	pack.BindingView, err = a.projectActionBinding(ctx, t)
	if err != nil {
		return fail("binding", err)
	}
	docs, err := a.dossier.ListDocs(ctx, t.Owner, t.ID)
	if err != nil {
		return fail("docs", err)
	}
	pack.Files = withGeneratedPlan(docs, t)
	for _, d := range docs {
		if d.FinalizedAt != nil {
			pack.Finalized = append(pack.Finalized, resumeFinalView{Path: d.Path, FinalizedAt: *d.FinalizedAt})
		}
	}
	if t.GoalDocPath != "" {
		if goal, ok, err := a.dossier.GetDoc(ctx, t.Owner, t.ID, t.GoalDocPath, 0); err != nil {
			return fail("goal", err)
		} else if ok && utf8.Valid(goal.Content) {
			if len(goal.Content) > resumePackGoalBytes {
				pack.Goal, pack.GoalTruncated = clampUTF8(string(goal.Content), resumePackGoalBytes), true
			} else {
				pack.Goal = string(goal.Content)
			}
		}
	}
	lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
	if err != nil {
		return fail("lanes", err)
	}
	live := a.taskSessions(t.ID)
	inLane := map[string]bool{}
	pack.Lanes = a.projectActionLanes(t, lanes, time.Now())
	for _, l := range pack.Lanes {
		if l.Session != nil {
			inLane[l.Session.SessionID] = true
		}
	}
	for _, s := range live {
		if !inLane[s.ID] && taskRoleOf(t, s) == taskRoleMember {
			pack.Unassigned = append(pack.Unassigned, a.resumeSessionViewOf(s))
		}
	}
	todos, err := a.dossier.ListTodos(ctx, t.Owner, t.ID, true)
	if err != nil {
		return fail("todos", err)
	}
	todos = presentTodos(todos)
	sort.SliceStable(todos, func(i, j int) bool {
		if todos[i].Who != todos[j].Who {
			return todos[i].Who == "user"
		}
		return todos[i].UpdatedAt.After(todos[j].UpdatedAt)
	})
	pack.OpenTodos = todos
	if pack.OpenTodos == nil {
		pack.OpenTodos = []ActionTodo{}
	}
	pack.Log, err = a.dossier.ListLogTail(ctx, t.Owner, t.ID, resumePackLogTail)
	if err != nil {
		return fail("log", err)
	}
	if pack.Log == nil {
		pack.Log = []ActionLogEntry{}
	}
	if handoffs, err := a.tasks.ListHandoffs(ctx, t.Owner, t.ID); err == nil {
		for i := len(handoffs) - 1; i >= 0; i-- {
			if handoffs[i].BriefSource == handoffBriefSelf && strings.TrimSpace(handoffs[i].Brief) != "" {
				pack.LastHandoff = clampUTF8(handoffs[i].Brief, resumePackHandoffBytes)
				break
			}
		}
	}
	pack.Refs, err = a.dossier.ListRefs(ctx, t.Owner, t.ID)
	if err != nil {
		return fail("docs", err)
	}
	if pack.Refs == nil {
		pack.Refs = []ActionRef{}
	}
	pack.HeldNotices = a.heldNoticeCount(ctx, t)
	criteria, rev, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
	if err != nil {
		return fail("binding", err)
	}
	pack.Criteria, pack.CriteriaRev = resumeCriterionViews(criteria), rev
	if props, err := a.dossier.ListCriteriaProposals(ctx, t.Owner, true, 50); err == nil {
		now := time.Now()
		for _, pr := range props {
			if pr.TaskID == t.ID && pr.effectiveStatus(now) == decisionPending {
				pack.PendingProposals = append(pack.PendingProposals, resumeProposal{ID: pr.ID, Reason: pr.Reason, Changes: len(pr.Changes), ExpiresAt: pr.ExpiresAt})
			}
		}
	}
	if replies, err := a.dossier.ListTodoReplies(ctx, t.Owner, t.ID); err == nil {
		open := map[int64]bool{}
		for _, td := range pack.OpenTodos {
			open[td.ID] = true
		}
		perTodo := map[int64]int{}
		for i := len(replies) - 1; i >= 0; i-- { // 每条待办只带最近 3 条
			if r := replies[i]; open[r.TodoID] && perTodo[r.TodoID] < 3 {
				perTodo[r.TodoID]++
				pack.TodoReplies = append([]ActionTodoReply{r}, pack.TodoReplies...)
			}
		}
	}
	pack.WhileAwayUpdate = a.heldUserUpdates(ctx, t)
	projection, err := a.projectActionDigestWithBinding(ctx, t, "", pack.BindingView)
	if err != nil {
		return fail("lanes", err)
	}
	pack.Digest = renderActionDigest(t, projection, "", actionDigestFullBytes)
	pack.Intakes = projection.Intakes
	pack.Lanes = projection.Lanes
	pack.Submissions = projection.Submissions
	// The rendered pack is the sole prose copy; keep the digest cursor and
	// status without repeating goal and lane text in a second summary.
	pack.Digest.Text = ""
	pack.Milestones, pack.MilestonesStatus = resumeMilestones(pack.BindingView)
	pack.PullRequests, pack.MergedPullRequests, pack.SkippedPullRequests = a.resumePullRequests(ctx, t, pack.Lanes)
	// PR 要从完整的交付里取，所以去重封顶放在它之后。
	for i := range pack.Lanes {
		pack.Lanes[i].Deliverables, pack.Lanes[i].DeliverablesMore = dedupeResumeDeliverables(pack.Lanes[i].Deliverables)
	}
	// 文字压紧时仍按装箱前的完整事实渲染，不随 JSON 里被让位掉的明细一起变短；
	// 让位按渲染前的内部章节键做，不回头解析拼好的 Markdown。
	snapshot := pack
	pack.renderText = func(o resumeTextOpts) string {
		p := snapshot
		p.textLevel, p.textOmit, p.Lanes, p.MilestoneAliases = o.level, o.omit, o.lanes, o.aliases
		p.Continuations = o.continuations
		p.Truncated = map[string]int{"finishedLanes": o.finishedLanes}
		if o.paged {
			p.paging = true
			p.Goal, p.Criteria, p.OpenTodos, p.Log = o.goal, nil, nil, nil
			p.BindingView, p.Milestones, p.Finalized = actionBindingView{}, nil, nil
			p.Lanes, p.TodoReplies, p.Unassigned = nil, nil, nil
			p.Files, p.Refs, p.WhileAwayUpdate, p.PullRequests = nil, nil, nil, nil
			p.LastHandoff, p.teamNormsText = "", ""
			p.Rules = nil
		}
		return a.renderResumePack(t, p, 8<<10)
	}
	pack.Text = pack.renderText(resumeTextOpts{lanes: pack.Lanes})
	if err = boundActionResumePack(&pack); err != nil {
		return actionResumePack{}, err
	}
	if pack.Truncated["log"] > 0 {
		if err := a.visitResumeLog(ctx, t, func(ActionLogEntry) { pack.logTotal++ }); err != nil {
			return fail("log", err)
		}
		if err := boundActionResumePack(&pack); err != nil {
			return actionResumePack{}, err
		}
	}
	return pack, nil
}

type resumePartError struct {
	Part  string
	cause error
}

func (e resumePartError) Error() string { return "request_unavailable" }
func (e resumePartError) Unwrap() error { return e.cause }

var errResumeCursorStale = errors.New("resume_cursor_stale")

type resumeSectionArgs struct {
	ActionID string `json:"actionId"`
	Section  string `json:"section"`
	After    string `json:"after,omitempty"`
}

type resumeSectionNext struct {
	Tool      string            `json:"tool"`
	Arguments resumeSectionArgs `json:"arguments"`
}

func resumeSectionCall(actionID, section, key string) resumeSectionNext {
	args := resumeSectionArgs{ActionID: actionID, Section: section}
	if key != "" {
		args.After = base64.StdEncoding.EncodeToString([]byte(section + ":" + key))
	}
	return resumeSectionNext{Tool: sessiontools.GetActionResumePack, Arguments: args}
}

type resumeContinuation struct {
	Section string            `json:"section"`
	Shown   int               `json:"shown"`
	Total   int               `json:"total"`
	Next    resumeSectionNext `json:"next"`
}

type resumeSectionPage struct {
	ActionID         string               `json:"actionId"`
	Section          string               `json:"section"`
	Items            []any                `json:"items"`
	Total            int                  `json:"total"`
	MilestoneAliases map[string][2]string `json:"milestoneAliases,omitempty"`
	Next             *resumeSectionNext   `json:"next,omitempty"`
}

type resumeSectionItem struct {
	key   string
	value any
}

type resumeTodoMin struct {
	ID          int64  `json:"id"`
	Version     int    `json:"version"`
	Who         string `json:"who"`
	State       string `json:"state"`
	Kind        string `json:"kind"`
	LaneKey     string `json:"laneKey,omitempty"`
	Body        string `json:"body"`
	ReplyCount  int    `json:"replyCount,omitempty"`
	LatestReply string `json:"latestReply,omitempty"`
}

func (a *App) resumePackSection(ctx context.Context, t AgentTask, section, after string) (resumeSectionPage, error) {
	var anchor string
	if after != "" {
		decoded, err := base64.StdEncoding.DecodeString(after)
		prefix, key, found := strings.Cut(string(decoded), ":")
		if err != nil || !found || prefix != section || key == "" {
			return resumeSectionPage{}, errInvalidArguments
		}
		anchor = key
	}
	items, aliases, err := a.resumeSectionItems(ctx, t, section)
	if err != nil {
		return resumeSectionPage{}, err
	}
	start := 0
	if anchor != "" {
		i := slices.IndexFunc(items, func(item resumeSectionItem) bool { return item.key == anchor })
		if i < 0 {
			return resumeSectionPage{}, hintedError{code: errResumeCursorStale.Error(), hint: agenttext.T(agenttext.ZH, "resume.paged.cursor_stale", nil)}
		}
		start = i + 1
	}
	page := resumeSectionPage{ActionID: t.ID, Section: section, Total: len(items), Items: []any{}}
	for i := start; i < len(items); i++ {
		item := items[i]
		candidate := page
		candidate.Items = append(page.Items, item.value)
		if lane, ok := item.value.(resumeLaneView); ok {
			candidate.MilestoneAliases = resumeAliasesForLanes([]resumeLaneView{lane}, aliases)
			for alias, pair := range page.MilestoneAliases {
				candidate.MilestoneAliases[alias] = pair
			}
		}
		if i+1 < len(items) {
			next := resumeSectionCall(t.ID, section, item.key)
			candidate.Next = &next
		} else {
			candidate.Next = nil
		}
		raw, err := json.Marshal(candidate)
		if err != nil {
			return resumeSectionPage{}, err
		}
		if len(raw) > resumePackMaxBytes {
			break
		}
		page = candidate
	}
	return page, nil
}

func (a *App) resumeSectionItems(ctx context.Context, t AgentTask, section string) ([]resumeSectionItem, map[string][2]string, error) {
	var items []resumeSectionItem
	var aliases map[string][2]string
	fail := func(part string, err error) ([]resumeSectionItem, map[string][2]string, error) {
		return nil, nil, resumePartError{part, err}
	}
	switch section {
	case "log":
		err := a.visitResumeLog(ctx, t, func(row ActionLogEntry) {
			row.Writer, row.Refs, row.Body = "", nil, clampRunes(oneLine(row.Body), 100)
			items = append(items, resumeSectionItem{strconv.FormatInt(row.ID, 10), row})
		})
		if err != nil {
			return fail("log", err)
		}
		slices.Reverse(items)
	case "todos":
		todos, err := a.dossier.ListTodos(ctx, t.Owner, t.ID, true)
		if err != nil {
			return fail("todos", err)
		}
		replies, err := a.dossier.ListTodoReplies(ctx, t.Owner, t.ID)
		if err != nil {
			return fail("todos", err)
		}
		count, latest := map[int64]int{}, map[int64]string{}
		for _, reply := range replies {
			count[reply.TodoID]++
			latest[reply.TodoID] = clampRunes(oneLine(reply.Text), 100)
		}
		todos = presentTodos(todos)
		sort.Slice(todos, func(i, j int) bool { return todos[i].ID < todos[j].ID })
		for _, row := range todos {
			view := resumeTodoMin{ID: row.ID, Version: row.Version, Who: row.Who, State: row.State, Kind: row.Kind,
				LaneKey: row.LaneKey, Body: clampRunes(row.Body, actionTodoBodyMaxRunes), ReplyCount: count[row.ID], LatestReply: latest[row.ID]}
			items = append(items, resumeSectionItem{strconv.FormatInt(row.ID, 10), view})
		}
	case "milestones":
		binding, err := a.projectActionBinding(ctx, t)
		if err != nil {
			return fail("binding", err)
		}
		if binding.CriteriaStatus == "unavailable" {
			return fail("binding", errRobinUnavailable)
		}
		milestones, _ := resumeMilestones(binding)
		for _, row := range milestones {
			row.Name, row.Status, row.Unmet, row.UnmetMore = "", "", nil, 0
			items = append(items, resumeSectionItem{row.ProjectID + "/" + row.MilestoneID, row})
		}
	case "lanes":
		lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
		if err != nil {
			return fail("lanes", err)
		}
		projection := actionDigestState{Lanes: a.projectActionLanes(t, lanes, time.Now())}
		if err := a.projectSubmissions(ctx, t, "", &projection); err != nil {
			return fail("lanes", err)
		}
		pack := actionResumePack{Lanes: projection.Lanes, Truncated: map[string]int{}}
		cutLaneToMinimal(&pack)
		aliases = pack.MilestoneAliases
		for _, row := range pack.Lanes {
			items = append(items, resumeSectionItem{row.LaneKey, row})
		}
	case "criteria":
		criteria, _, err := a.dossier.ListCriteria(ctx, t.Owner, t.ID)
		if err != nil {
			return fail("binding", err)
		}
		for _, row := range criteria {
			view := resumeCriterionView{ID: row.ID, Version: row.Version, State: row.State, Progress: row.Progress, Title: clampRunes(row.Title, 24)}
			items = append(items, resumeSectionItem{row.ID, view})
		}
	default:
		return nil, nil, errInvalidArguments
	}
	if section != "todos" && section != "log" {
		slices.SortFunc(items, func(a, b resumeSectionItem) int { return strings.Compare(a.key, b.key) })
	}
	return items, aliases, nil
}

func (a *App) visitResumeLog(ctx context.Context, t AgentTask, visit func(ActionLogEntry)) error {
	const batchSize = 500
	var last int64
	for {
		rows, err := a.dossier.ListLogAfter(ctx, t.Owner, t.ID, last, batchSize)
		if err != nil {
			return err
		}
		for _, row := range rows {
			visit(row)
			last = row.ID
		}
		if len(rows) < batchSize {
			return nil
		}
	}
}

func laneStatusLabel(s string) string {
	return map[string]string{
		laneStatusQueued: "排队待派", laneStatusRework: "待返工", laneStatusPlanned: "待派", laneStatusRunning: "进行中", laneStatusDelivered: "已交付", laneStatusInReview: "审查中",
		laneStatusDone: "已完成", laneStatusDropped: "已放弃",
		laneStatusSessionEnded: "对话已结束", laneStatusOffline: "对话离线",
	}[s]
}

func sessionStateLabel(s string) string {
	return map[string]string{"running": "在跑", "waiting": "停下来等人", "reconnecting": "在跑", "ended": "已结束", "offline": "所在电脑离线", "removed": "已移除", "archived": agenttext.T(agenttext.ZH, "resume.session_state.archived", nil)}[s]
}

// packSection 是续接包里的一节。keep 的节（分路名册、待办）保底不截；其余的节超出预算时先砍。
type packSection struct {
	lines []string
	// dropFront：超限时从前面砍（运行记录最旧的先让位）；否则从后面砍。
	dropFront bool
	maxBytes  int // 0 = 不单独限
	keep      bool
}

func (sec *packSection) size() int {
	n := 0
	for _, l := range sec.lines {
		n += len(l)
	}
	return n
}

// shrinkTo 把节砍到 max 字节以内，留下一行说明。keep 的节不砍。
func (sec *packSection) shrinkTo(max int) {
	if sec.keep || len(sec.lines) <= 2 {
		return
	}
	dropped := 0
	for sec.size() > max && len(sec.lines) > 2 {
		if sec.dropFront {
			sec.lines = append(sec.lines[:1:1], sec.lines[2:]...) // 第 0 行是标题
		} else {
			sec.lines = sec.lines[:len(sec.lines)-1]
		}
		dropped++
	}
	if dropped > 0 {
		sec.lines = append(sec.lines, fmt.Sprintf(qualifyKiteText("…（已省略 %d 行；用 get_action_resume_pack / read_action_doc 取全部）\n"), dropped))
	}
}

// renderResumePack 把续接包写成给智能体看的一段文字（不是界面文案），按十节顺序，整体不超过 24 KB。
// 每节有自己的字节预算；总量超限时按 运行记录 → 文件目录 → 引用 → 前任说明 → 目标 的顺序继续砍，分路名册与待办最后才动。
func (a *App) renderResumePack(t AgentTask, p actionResumePack, budgets ...int) string {
	maxBytes, goalBudget := resumePackMaxBytes, resumePackGoalBytes
	if len(budgets) > 0 {
		maxBytes = budgets[0]
		goalBudget = min(goalBudget, maxBytes/4)
	}
	var head strings.Builder
	fmt.Fprintf(&head, "【云鸢 · 会话续接】你现在是会话「%s」的主持（会话编号 %s，状态 %s）。这份说明代替了前任主持的全部上下文；需要细节时用工具读，不要读前任所在电脑上的本地路径。\n", oneLine(t.Codename), t.ID, oneLine(p.Action.State))
	if t.Brief != "" && !p.paging {
		fmt.Fprintf(&head, "简介：%s\n", oneLine(t.Brief))
	}
	if l := decodeLaunch(t.LaunchJSON); l != (actionLaunchSpec{}) && !p.paging {
		nameCtx, cancelName := context.WithTimeout(context.Background(), time.Second)
		model := a.shownModel(nameCtx, t.Owner, l.MachineID, l.Agent, l.Model)
		cancelName()
		fmt.Fprintf(&head, "建议的启动设定：电脑 %s · 目录 %s · %s %s %s\n", orDash(oneLine(a.machineNameOnly(l.MachineID))), orDash(oneLine(l.Workspace)), orDash(oneLine(l.Agent)), oneLine(model), oneLine(l.Effort))
	}
	if p.textLevel >= 2 {
		head.WriteString("（篇幅所限，下面只列编号、版本、状态和对话编号；完整标题与覆盖见 JSON 的 criteria / `lanes` 字段。）\n")
		if len(p.MilestoneAliases) > 0 {
			head.WriteString("（绑定判据写作 [别名/判据编号]，别名对应的项目与里程碑见 JSON 的 milestoneAliases。）\n")
		}
	}
	sec := map[string]*packSection{}
	order := []string{"goal", "final", "rules", "teamNorms", "criteria", "bindings", "lanes", "prs", "away", "handoff", "log", "files", "refs"}
	if p.Rules != nil && p.Rules.text != "" {
		text := strings.TrimPrefix(p.Rules.text, "<!-- kite:rules -->\n")
		text = strings.TrimSuffix(text, "\n<!-- /kite:rules -->")
		sec["rules"] = &packSection{lines: []string{"\n" + text + "\n"}, keep: true}
	}
	if p.teamNormsText != "" {
		sec["teamNorms"] = &packSection{lines: []string{"\n" + p.teamNormsText + "\n"}, keep: true}
	}
	if p.Goal != "" {
		g := &packSection{lines: []string{"\n## 目标\n", clampUTF8(p.Goal, goalBudget) + "\n"}}
		if p.GoalTruncated || len(p.Goal) > goalBudget {
			g.lines = append(g.lines, fmt.Sprintf(qualifyKiteText("（目标较长，上面只是前一部分；全文用 read_action_doc 读「%s」。）\n"), oneLine(t.GoalDocPath)))
		}
		sec["goal"] = g
	}
	if len(p.Finalized) > 0 {
		f := &packSection{lines: []string{"\n## 已定稿的文件（不要擅自改；确实要改先请用户确认）\n"}, keep: true}
		for _, x := range p.Finalized {
			f.lines = append(f.lines, fmt.Sprintf("- %s（%s 定稿）\n", oneLine(x.Path), x.FinalizedAt.Format("1月2日")))
		}
		sec["final"] = f
	}
	sec["criteria"] = resumeCriteriaSection(p, a.textOverlay)
	if x := resumeMilestonesSection(p, a.textOverlay); x != nil {
		sec["bindings"] = x
	}
	if x := resumePRSection(p); x != nil {
		sec["prs"] = x
	}
	lanes := &packSection{lines: []string{"\n## 成员名单\n"}, keep: true}
	if len(p.Lanes) == 0 && len(p.Unassigned) == 0 {
		lanes.lines = append(lanes.lines, "- （还没有成员）\n")
	}
	tight, minimal := p.textLevel >= 1, p.textLevel >= 2
	for _, l := range p.Lanes {
		var b strings.Builder
		key := oneLine(l.LaneKey)
		if minimal { // 一行一路：路编号 · 状态 · 会话编号；其余（标题、报告、覆盖、进展、交付）在 JSON 的 lanes 里
			fmt.Fprintf(&b, "- 成员 %s · %s", key, orDash(laneStatusLabel(l.Status)))
			if l.Session != nil {
				fmt.Fprintf(&b, " · 对话 %s", oneLine(l.Session.SessionID))
			}
			b.WriteString("\n")
			lanes.lines = append(lanes.lines, b.String())
			continue
		}
		title := oneLine(l.Title)
		if tight {
			title = textx.TruncRunes(title, resumeTightLaneTitleRunes)
		}
		fmt.Fprintf(&b, "- 成员 %s · %s · %s", key, orDash(title), orDash(laneStatusLabel(l.Status)))
		if l.Session != nil {
			if tight { // 所在电脑与智能体名在 JSON 的 session 里
				fmt.Fprintf(&b, " · 对话 %s（%s）", oneLine(l.Session.SessionID), orDash(sessionStateLabel(l.Session.State)))
			} else {
				fmt.Fprintf(&b, " · 对话 %s（%s · %s · %s）", oneLine(l.Session.SessionID), orDash(oneLine(l.Session.Agent)), orDash(oneLine(l.Session.Machine)), orDash(sessionStateLabel(l.Session.State)))
			}
		}
		if l.ReportDoc != "" && !tight { // 紧凑形态不重复写报告路径：JSON 的 reportDoc 里有
			fmt.Fprintf(&b, " · 报告 %s", oneLine(l.ReportDoc))
		}
		b.WriteString("\n")
		if l.Session != nil && l.Session.LastNotice != "" {
			notice := oneLine(l.Session.LastNotice)
			if tight {
				notice = textx.TruncRunes(notice, resumeTightNoticeRunes)
			}
			fmt.Fprintf(&b, "  最近进展：%s\n", notice)
		}
		shown := resumeLaneDeliveredShown
		if tight {
			shown = resumeTightLaneDeliveredShown
		}
		b.WriteString(resumeLaneDelivered(l.Deliverables, l.ReportDoc, shown))
		lanes.lines = append(lanes.lines, b.String())
	}
	for _, s := range p.Unassigned {
		lanes.lines = append(lanes.lines, fmt.Sprintf("- 未归成员的对话 · 对话 %s（%s · %s · %s）\n", oneLine(s.SessionID), orDash(oneLine(s.Agent)), orDash(oneLine(s.Machine)), orDash(sessionStateLabel(s.State))))
	}
	sec["lanes"] = lanes
	todos := &packSection{lines: []string{"\n## 还开着的待办（先列等用户的）\n"}, keep: true}
	if len(p.OpenTodos) == 0 {
		todos.lines = append(todos.lines, "- （没有）\n")
	}
	for _, td := range p.OpenTodos {
		who := "主持自己"
		if td.Who == "user" {
			who = "等用户"
		}
		line := fmt.Sprintf("- [%s] %s", who, oneLine(td.Body))
		if td.LaneKey != "" {
			line += fmt.Sprintf("（成员 %s）", oneLine(td.LaneKey))
		}
		if td.DecisionID != "" {
			line += fmt.Sprintf("（待决项 %s）", oneLine(td.DecisionID))
		}
		todos.lines = append(todos.lines, line+"\n")
		for _, r := range p.TodoReplies {
			if r.TodoID == td.ID {
				todos.lines = append(todos.lines, fmt.Sprintf("  用户回复（%s）：%s\n", orDash(map[string]string{"queued": "还没送到你", "delivered": "已送到你"}[r.Delivery]), textx.TruncRunes(strings.Join(strings.Fields(r.Text), " "), 300)))
			}
		}
	}
	sec["todos"] = todos
	if len(p.WhileAwayUpdate) > 0 {
		away := &packSection{lines: []string{"\n## 你不在时用户处理过的（还没送到主持）\n"}, keep: true}
		for _, e := range p.WhileAwayUpdate {
			switch e.Type {
			case updateTodoDone:
				away.lines = append(away.lines, fmt.Sprintf("- 标成完成：%s\n", oneLine(e.Text)))
			case updateTodoReopen:
				away.lines = append(away.lines, fmt.Sprintf("- 重新打开：%s\n", oneLine(e.Text)))
			case updateReply:
				away.lines = append(away.lines, fmt.Sprintf("- 回复「%s」：%s\n", oneLine(e.Text), textx.TruncRunes(oneLine(e.Reply), 300)))
			case updateCriteriaAdd:
				away.lines = append(away.lines, fmt.Sprintf("- 新增条件：%s\n", oneLine(e.To)))
			case updateCriteriaRemove:
				away.lines = append(away.lines, fmt.Sprintf("- 删掉条件：%s\n", oneLine(e.From)))
			case updateCriteriaEdit:
				away.lines = append(away.lines, fmt.Sprintf("- 改条件：「%s」→「%s」\n", oneLine(e.From), oneLine(e.To)))
			}
		}
		sec["away"] = away
	}
	if p.LastHandoff != "" {
		sec["handoff"] = &packSection{lines: []string{"\n## 前任写的交接说明\n", p.LastHandoff + "\n"}}
	}
	if len(p.Log) > 0 {
		lg := &packSection{lines: []string{fmt.Sprintf(qualifyKiteText("\n## 最近 %d 条运行记录（#编号可作 list_action_log 的 after）\n"), len(p.Log))}, dropFront: true, maxBytes: resumePackLogBytes}
		for _, e := range p.Log {
			lg.lines = append(lg.lines, fmt.Sprintf("- #%d · %s · %s · %s\n", e.ID, e.At.Format("01-02 15:04"), oneLine(e.Kind), textx.TruncRunes(strings.Join(strings.Fields(e.Body), " "), 200)))
		}
		sec["log"] = lg
	}
	files := &packSection{lines: []string{"\n## 档案文件目录（不带正文）\n"}, maxBytes: resumePackFilesBytes}
	if len(p.Files) == 0 {
		files.lines = append(files.lines, "- （还没有文件）\n")
	}
	for _, f := range p.Files {
		lock := ""
		if f.FinalizedAt != nil {
			lock = " · 已定稿"
		}
		files.lines = append(files.lines, fmt.Sprintf("- %s · v%d · %d 字节%s\n", oneLine(f.Path), f.Version, f.Size, lock))
	}
	sec["files"] = files
	if len(p.Refs) > 0 {
		rf := &packSection{lines: []string{"\n## 外部引用（只存引用，判据 / 条文 / PR 以对方为准）\n"}, maxBytes: resumePackRefsBytes}
		for _, r := range p.Refs {
			pin := ""
			if r.Pin != "" {
				pin = " @" + oneLine(r.Pin)
			}
			rf.lines = append(rf.lines, fmt.Sprintf("- %s · %s%s%s\n", oneLine(r.Kind), oneLine(r.Ref), pin, labelSuffix(oneLine(r.Label))))
		}
		sec["refs"] = rf
	}
	held := ""
	if p.HeldNotices > 0 {
		held = qualifyKiteText(agenttext.T(agenttext.ZH, "resume.held_notices", agenttext.P{"count": p.HeldNotices}))
	}
	if n := p.Truncated["finishedLanes"]; n > 0 {
		held += fmt.Sprintf(resumeFinishedLanesNote, n)
	}
	footer := "\n## " + agenttext.T(agenttext.ZH, "resume.paged.heading", nil) + "\n"
	if len(p.Continuations) > 0 {
		loc := a.agentLocaleOf(t.MainSessionID)
		sections := make([]string, 0, len(p.Continuations))
		for _, c := range p.Continuations {
			sections = append(sections, agenttext.T(loc, "resume.paged."+c.Section, nil))
		}
		footer += agenttext.T(loc, "resume.paged.first", agenttext.P{"sections": strings.Join(sections, agenttext.T(loc, "resume.paged.separator", nil))}) + "\n"
	}
	footer += qualifyKiteText(agenttext.T(agenttext.ZH, "resume.paged.handoff", nil))
	if p.Dossier.State == "near" || p.Dossier.State == "full" {
		usage := agenttext.T(agenttext.ZH, "runtime.dossier.resume_usage", agenttext.P{
			"used": dossierByteLabel(p.Dossier.UsedBytes), "limit": dossierByteLabel(p.Dossier.LimitBytes),
		})
		footer = "\n" + usage + "\n" + footer
	}
	// 先整节不写 omit 里点名的可选节，再按各节自己的预算砍，最后按总量让位。
	var omitted []string // 被整节让出的内部章节键
	omitSection := func(key string) {
		if sec[key] != nil {
			delete(sec, key)
			omitted = append(omitted, key)
		}
	}
	for _, key := range resumeTextYield {
		if p.textOmit[key] {
			omitSection(key)
		}
	}
	for _, name := range order {
		if x := sec[name]; x != nil && x.maxBytes > 0 {
			x.shrinkTo(x.maxBytes)
		}
	}
	// 让出说明的长度随被让出的章节而变，按已点名的那几节预留；后面继续让出的章节由最后的总量检查兜住。
	omitNoticeSlack := len(resumeOmitNotice(omitted, a.textOverlay))
	limit := maxBytes - len(footer) - todos.size() - len(held) - len(head.String()) - omitNoticeSlack
	total := func() int {
		n := 0
		for _, name := range order {
			if x := sec[name]; x != nil {
				n += x.size()
			}
		}
		return n
	}
	for _, name := range []string{"log", "files", "refs", "handoff", "goal", "prs", "bindings"} {
		if x := sec[name]; x != nil && total() > limit {
			over := total() - limit
			x.shrinkTo(max(x.size()-over, 0))
		}
	}
	assemble := func() string {
		var out strings.Builder
		out.WriteString(head.String())
		out.WriteString(resumeOmitNotice(omitted, a.textOverlay))
		for _, name := range order {
			if x := sec[name]; x != nil {
				for _, l := range x.lines {
					out.WriteString(l)
				}
			}
		}
		out.WriteString(held)
		for _, line := range todos.lines {
			out.WriteString(line)
		}
		out.WriteString(footer)
		return out.String()
	}
	body := assemble()
	// 仍超出就继续整节让掉可选的几节；条件、分路名册、待办与「接手第一步」是必备内容，不截。
	// 必备内容超限时，由 boundActionResumePack 提供分节续读。
	for _, key := range resumeTextYield {
		if len(body) <= maxBytes {
			break
		}
		if sec[key] != nil {
			omitSection(key)
			body = assemble()
		}
	}
	return body
}

// oneLine 把要内联进文字的用户文本压成单行：换行和连续空白变成一个空格，
// 正文里的「## …」不会顶格冒充章节。
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func labelSuffix(label string) string {
	if label == "" {
		return ""
	}
	return " · " + label
}

// ── 启动 / 继续 / 换主持 / 重新打开 ──────────────────────────────────────────

// 启动方式（由行动此刻的状态决定）。
const (
	startModeLaunch   = "launch"   // draft：先定稿、后启动
	startModeResume   = "resume"   // unhosted：没人主持，续接
	startModeHandover = "handover" // active：换主持
	startModeReopen   = "reopen"   // ended：重新打开
	startModeContinue = "continue" // ended：继续原来的主持对话
)

// actionStartParams 是一次启动 / 续接 / 换主持要做的事。Key 是幂等键：同一个键重复执行只起一个主对话。
type actionStartParams = ext.ActionStartParams

func startModeOf(t AgentTask) string {
	switch t.codenameState() {
	case actionStateDraft:
		return startModeLaunch
	case actionStateUnhosted:
		return startModeResume
	case actionStateActive:
		return startModeHandover
	case actionStateEnded:
		return startModeReopen
	}
	return ""
}

func (a *App) actionStartMode(ctx context.Context, owner string, t AgentTask, p actionStartParams) string {
	mode := startModeOf(t)
	if mode != startModeReopen || t.MainSessionID == "" {
		return mode
	}
	s, ok := a.sessions.Get(t.MainSessionID)
	if !ok || s.EndedAt == nil || s.MachineID != p.MachineID || s.Workspace != p.Workspace || s.Agent != p.Agent || (p.Model != "" && p.Model != s.Model) || (p.Effort != "" && p.Effort != s.Effort) {
		return mode
	}
	if a.continueCheck(ctx, owner, s.ID).Available {
		return startModeContinue
	}
	return mode
}

// fillStartDefaults：没填的机器、目录、智能体、模型、深度按启动设定补；机器换了就不沿用原来的模型 / 深度。
// 显式给出的机器与启动设定相同，视同没换机器；智能体写别名时归一成正式名（与 wire 别名表同一来源）。
func fillStartDefaults(t AgentTask, p actionStartParams) actionStartParams {
	l := decodeLaunch(t.LaunchJSON)
	sameMachine := p.MachineID != "" && p.MachineID == l.MachineID
	if p.MachineID == "" || sameMachine {
		p.MachineID = l.MachineID
		if p.Workspace == "" {
			p.Workspace = l.Workspace
		}
		if p.Agent == "" {
			p.Agent = l.Agent
		}
		// 同机器但换了智能体：原来的模型 / 深度属于另一家，不沿用。
		if !sameMachine || canonicalStartAgent(p.Agent) == canonicalStartAgent(l.Agent) {
			if p.Model == "" {
				p.Model = l.Model
			}
			if p.Effort == "" {
				p.Effort = l.Effort
			}
		}
	}
	p.Agent = canonicalStartAgent(p.Agent)
	return p
}

func canonicalStartAgent(agent string) string {
	if spec, ok := wire.VendorSpecByName(agent); ok {
		return spec.Name
	}
	return agent
}

func (a *App) resolveActionStart(ctx context.Context, owner string, t AgentTask, p actionStartParams) (actionStartParams, error) {
	if dispatchResolved(ctx) || p.TierResolved {
		p.Agent = canonicalStartAgent(p.Agent)
		return p, nil
	}
	p = fillStartDefaults(t, p)
	// 启动设定里存的可能是 0.51 之前的原值：按这台电脑的目录换成键，换不了的原样留着（会被当作「不在清单里」）。
	p.Model, _ = a.readStoredModel(ctx, owner, p.MachineID, p.Agent, p.Model)
	selector := p.Tier
	if selector == "" {
		selector = decodeLaunch(t.LaunchJSON).Tier
	}
	if selector == "" && !a.teamPolicy().TeamWorkspaceMachine(p.MachineID) {
		return p, nil
	}
	eff, err := a.resolveDispatch(ctx, owner, p.MachineID, dispatchRequest{Tier: selector, Agent: p.Agent, Model: p.Model, Effort: p.Effort, Scene: "unattended"})
	if err != nil {
		return p, err
	}
	p.Agent, p.Model, p.Effort, p.Tier = eff.Agent, eff.Model, eff.Effort, eff.Tier
	p.TierResolved = true
	p.TierFallback = eff.TierFallback
	return p, nil
}

// startArgsProblem 指出启动 / 继续缺哪一项或哪一项写得不对，以及从哪个工具取。
func startArgsProblem(p actionStartParams) error {
	switch {
	case strings.TrimSpace(p.MachineID) == "":
		return invalidArgs(qualifyKiteText("缺少 machineId（主持要起在哪台电脑）：用 list_machines 取在线电脑的 id。会话草稿里存过启动设定时可以不填，没有就必须给。"))
	case strings.TrimSpace(p.Workspace) == "":
		return invalidArgs(qualifyKiteText("缺少 workspace（主持的工作目录，那台电脑上的绝对路径）：用 lookup_workspace（按项目名或仓库地址查）或 list_workspaces 取，不要猜路径。会话草稿里存过启动设定时可以不填。"))
	case p.Agent == "":
		return invalidArgs(qualifyKiteText("缺少 agent（用哪家智能体）：用 list_machines 看那台电脑装了哪几家，可选的模型和思考深度用 list_action_options 看。会话草稿里存过启动设定时可以不填。"))
	case len(p.Workspace) > 1000 || strings.ContainsAny(p.Workspace, "\x00\x1b\r\n"):
		return invalidArgs("workspace 写法不对：不超过 1000 个字符，不能含换行或控制字符。")
	case len(p.Model) > 80 || len(p.Effort) > 40:
		return invalidArgs(qualifyKiteText("model 或 effort 太长：只能用 list_action_options 里这台电脑、这家智能体列出的原名。"))
	case len(p.Summary) > 32000 || strings.ContainsAny(p.Summary, "\x00\x1b") || len(p.Key) > 128:
		return errInvalidArguments
	}
	return nil
}

// validateStart 是预览与执行各过一次的同一组检查（确认时机器与可选清单可能已经变了）。
func (a *App) validateStart(ctx context.Context, owner string, actor dossierActor, p actionStartParams) error {
	if err := startArgsProblem(p); err != nil {
		return err
	}
	if !a.ownsMachine(owner, p.MachineID) {
		return errMachineDenied
	}
	if !actor.machineAllowed(p.MachineID) {
		return errMachineDenied
	}
	if code, msg := a.machinePurposeGate(p.MachineID); code != "" {
		return hintedError{code: code, hint: msg}
	}
	if m, ok := a.registry.Get(p.MachineID); !ok || !machineHasInstalledAgent(m, p.Agent) {
		return errAgentUnavailable
	}
	if err := a.checkSessionEffort(ctx, p.MachineID, p.Agent, p.Model, p.Effort); err != nil {
		return err
	}
	if code := a.checkSessionModel(ctx, p.MachineID, p.Agent, p.Model); code != "" {
		return modelRejection(code)
	}
	if err := scanDossierText(p.Summary); err != nil {
		return err
	}
	return nil
}

type startPackSummary struct {
	Members     int       `json:"members"`
	Running     int       `json:"running"`
	Waiting     int       `json:"waiting"`
	OpenTodos   int       `json:"openTodos"`
	UserTodos   int       `json:"userTodos"`
	HeldNotices int       `json:"heldNotices"`
	LastLogAt   time.Time `json:"lastLogAt,omitempty"`
	Goal        string    `json:"goal,omitempty"`
}

type startPreviousView struct {
	SessionID string `json:"sessionId"`
	Machine   string `json:"machine,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Running   bool   `json:"running"`
}

// actionStartPlan 是「继续 / 启动 / 换主持」弹框要给用户看的预览。
// Explicit display projection: never serialize execution bookkeeping to callers.
// Keep in sync with the web StartPlan.params contract.
type actionStartParamsView struct {
	Tier         string `json:"tier,omitempty"`
	MachineID    string `json:"machineId"`
	Workspace    string `json:"workspace"`
	Agent        string `json:"agent"`
	Model        string `json:"model,omitempty"`
	Effort       string `json:"effort,omitempty"`
	KeepPrevious bool   `json:"keepPrevious,omitempty"`
}

func startParamsView(p actionStartParams) actionStartParamsView {
	return actionStartParamsView{Tier: p.Tier, MachineID: p.MachineID, Workspace: p.Workspace, Agent: p.Agent, Model: p.Model, Effort: p.Effort, KeepPrevious: p.KeepPrevious}
}

type actionStartPlan struct {
	DefaultModel    string                `json:"defaultModel,omitempty"`
	DefaultEffort   string                `json:"defaultEffort,omitempty"`
	executionParams actionStartParams     // frozen server-side confirmation inputs; never serialized
	Mode            string                `json:"mode"`
	Action          actionHeadView        `json:"action"`
	Params          actionStartParamsView `json:"params"`
	MachineName     string                `json:"machineName,omitempty"`
	Previous        *startPreviousView    `json:"previous,omitempty"`
	ClosesPrevious  bool                  `json:"closesPrevious"`
	Pack            startPackSummary      `json:"pack"`
	SlotsRequired   int                   `json:"concurrentSlotsRequired"`
	EffortOptions   []string              `json:"effortOptions,omitempty"`
	ModelEfforts    map[string][]string   `json:"modelEfforts,omitempty"`
	ModelOptions    any                   `json:"modelOptions,omitempty"`
	Warnings        []string              `json:"warnings,omitempty"`
}

// planActionStart 校验并做出预览。不改任何状态。
func (a *App) planActionStart(ctx context.Context, owner string, actor dossierActor, p actionStartParams) (actionStartPlan, error) {
	if actor.Kind == dossierActorApp {
		var err error
		p, _, err = appLaunchCarrier(p)
		if err != nil {
			return actionStartPlan{}, err
		}
	}
	t, err := a.loadCodenameTask(ctx, owner, p.TaskID)
	if err != nil {
		return actionStartPlan{}, err
	}
	if actor.Kind == dossierActorApp {
		probe := actor
		probe.Confirmed = true
		if err := a.authorizeStart(t, probe); err != nil {
			return actionStartPlan{}, err
		}
	}
	// 草稿还有没满足的依赖：预览阶段就拦下，不让用户去确认一个注定被拒的启动。
	if _, err := a.checkLaunchDependencies(ctx, t); err != nil {
		return actionStartPlan{}, err
	}
	p, err = a.resolveActionStart(ctx, owner, t, p)
	if err != nil {
		return actionStartPlan{}, err
	}
	if err := a.validateStart(ctx, owner, actor, p); err != nil {
		return actionStartPlan{}, err
	}
	// 预览里的摘要（待办数、目标前 200 字）只是给用户看一眼；续接包装不下也不能挡住「继续」。
	pack, err := a.buildResumePackFor(ctx, t)
	if err != nil {
		return actionStartPlan{}, err
	}
	plan := actionStartPlan{Mode: a.actionStartMode(ctx, owner, t, p), Action: actionHeadOf(t), Params: startParamsView(p), executionParams: p, MachineName: a.machineNameOnly(p.MachineID), SlotsRequired: 1}
	plan.EffortOptions = a.interactiveEffortOptions(ctx, p.MachineID, p.Agent)
	plan.ModelEfforts = a.modelEffortsOf(ctx, p.MachineID, p.Agent)
	plan.ModelOptions = a.interactiveModelOptions(ctx, p.MachineID, p.Agent)
	// Machine defaults label creation choices only; they never repair existing sessions.
	if machine, ok := a.registry.Get(p.MachineID); ok {
		for _, agent := range machine.ReportedAgents {
			if agent.Name == p.Agent {
				plan.DefaultModel, plan.DefaultEffort = safeDefaultModel(agent.DefaultModel), safeDefaultEffort(agent.DefaultEffort)
				break
			}
		}
	}
	sum := startPackSummary{OpenTodos: len(pack.OpenTodos), HeldNotices: pack.HeldNotices, Goal: textx.TruncRunes(strings.Join(strings.Fields(pack.Goal), " "), 200)}
	for _, td := range pack.OpenTodos {
		if td.Who == "user" {
			sum.UserTodos++
		}
	}
	count := func(v *resumeSessionView) {
		if v == nil {
			return
		}
		sum.Members++
		switch v.State {
		case "running":
			sum.Running++
		case "waiting":
			sum.Running++
			sum.Waiting++
		}
	}
	for i := range pack.Lanes {
		count(pack.Lanes[i].Session)
	}
	for i := range pack.Unassigned {
		count(&pack.Unassigned[i])
	}
	if n := len(pack.Log); n > 0 {
		sum.LastLogAt = pack.Log[n-1].At
	}
	plan.Pack = sum
	if prev, ok := a.sessions.Get(t.MainSessionID); ok && t.MainSessionID != "" {
		plan.Previous = &startPreviousView{SessionID: prev.ID, Machine: a.machineNameOnly(prev.MachineID), Agent: prev.Agent, Running: prev.Running}
		plan.ClosesPrevious = plan.Mode == startModeHandover && !p.KeepPrevious && prev.Running
		if plan.Mode == startModeResume && sessionHosts(prev) {
			plan.Warnings = append(plan.Warnings, "previous_host_may_be_online")
		}
	}
	if plan.Mode == startModeReopen {
		plan.Warnings = append(plan.Warnings, "reopen_needs_new_members")
	}
	return plan, nil
}

// startKeyLock 按 (行动, 钥匙) 串行化：同一把钥匙的并发确认排队，后到的看见先到的已经做完，原样回报，不会再起一次会话。
func (a *App) startKeyLock(taskID, key string) func() {
	k := taskID + "\x00" + key
	a.startKeyMu.Lock()
	if a.startKeys == nil {
		a.startKeys = map[string]*keyLockEntry{}
	}
	e := a.startKeys[k]
	if e == nil {
		e = &keyLockEntry{}
		a.startKeys[k] = e
	}
	e.refs++
	a.startKeyMu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		// 用完即删：没人再排队这把钥匙就把表项摘掉，表不会随确认次数一直涨。
		a.startKeyMu.Lock()
		if e.refs--; e.refs == 0 {
			delete(a.startKeys, k)
		}
		a.startKeyMu.Unlock()
	}
}

type keyLockEntry struct {
	mu   sync.Mutex
	refs int
}

// authorizeStart：谁可以启动 / 继续 / 换主持 / 重新打开。服务层自己要求 Confirmed（预览 → 确认）；
// 会话身份里，本行动的成员（任务对话）不行，前任主持也不行；账号下的其它会话（例如在新电脑上说出代号的那个）可以。
func (a *App) authorizeStart(t AgentTask, actor dossierActor) error {
	if !actor.Confirmed {
		return needsConfirmError{Reasons: []string{"start_action"}}
	}
	if actor.Kind == dossierActorApp && (actor.ID == "" || t.LaunchClient != actor.ID || t.codenameState() != actionStateDraft) {
		return errActionNotWritable
	}
	// 换主持会往前任所在的电脑注入交接请求、默认还要关掉它：凭据只授权了部分机器时，前任在范围外就不能动
	// （与 handoff_task 的 machine_denied 同口径；预览与确认走的是同一处）。
	if startModeOf(t) == startModeHandover && t.MainSessionID != "" {
		if prev, ok := a.sessions.Get(t.MainSessionID); ok && !actor.machineAllowed(prev.MachineID) {
			return errMachineDenied
		}
	}
	if actor.Kind != dossierActorSession {
		return nil
	}
	s, ok := a.sessions.Get(actor.ID)
	if !ok || a.loopOwnerOf(s) != t.Owner {
		return errActionNotWritable
	}
	if s.TaskID == t.ID {
		if role := taskRoleOf(t, s); role == taskRoleMember || role == taskRoleFormer {
			return errActionNotWritable
		}
	}
	return nil
}

// executeActionStart 执行一次启动 / 续接 / 换主持 / 重新打开。
//
// 幂等：会话号由 (行动, Key) 推出；同一个 Key 再执行（含并发），发现主对话已经是那个会话就原样回报，不起第二个。
// CAS：主对话换成新会话只在「状态与当前主对话都还是调用方看到的」时成立，两边同时点只成功一个；
// 输家多开的对话会被关掉（还没起来的，一起来就关）。
func (a *App) executeActionStart(ctx context.Context, owner string, actor dossierActor, p actionStartParams) (map[string]any, error) {
	t, err := a.loadCodenameTask(ctx, owner, p.TaskID)
	if err != nil {
		return nil, err
	}
	if err := a.authorizeStart(t, actor); err != nil {
		return nil, err
	}
	if p.Key == "" {
		p.Key = newTaskID()
	}
	unlock := a.startKeyLock(t.ID, p.Key)
	defer unlock()
	// 拿到锁以后再读一次：同钥匙的先到者可能已经做完。
	if t, err = a.loadCodenameTask(ctx, owner, p.TaskID); err != nil {
		return nil, err
	}
	key := "action-start:" + t.ID + ":" + p.Key
	planned := sessionCommandSessionID(owner, key)
	if t.MainSessionID == planned {
		return map[string]any{"status": "started", "taskId": t.ID, "sessionId": planned, "mode": startModeOf(t), "alreadyDone": true, "state": t.codenameState()}, nil
	}
	// 这把钥匙推出的会话已经存在、却不是此刻的主持：上一次确认在抢主持那一步输了，那个会话已被标记「起来即关」。
	// 用户在刷新后的预览上再点，要换钥匙；同钥匙再来就是冲突，不再用同一个会话号起第二遍。
	if s, exists := a.sessions.Get(planned); exists && s.ID != t.MainSessionID {
		return nil, errors.New("handoff_conflict")
	}
	// 确认这一步再查一遍：预览之后依赖可能又变了（又加了一个，或项目管理应用那边的里程碑被重开）。
	checkedDeps, err := a.checkLaunchDependencies(ctx, t)
	if err != nil {
		return nil, err
	}
	p, err = a.resolveActionStart(ctx, owner, t, p)
	if err != nil {
		return nil, err
	}
	if err := a.validateStart(ctx, owner, actor, p); err != nil {
		return nil, err
	}
	mode := a.actionStartMode(ctx, owner, t, p)
	if p.NoReopen && (mode == startModeReopen || mode == startModeContinue) {
		return nil, errActionState
	}
	// 发起方看到的是哪种情形（预览里的 mode）：此刻已经不是了（例如别处刚继续过），当作冲突，
	// 不能把「继续」悄悄变成「换主持」去顶掉刚上任的主持。
	if p.ExpectedMode != "" && p.ExpectedMode != mode {
		return nil, errors.New("handoff_conflict")
	}
	if mode == startModeContinue {
		if p.ExpectedMain != "" && p.ExpectedMain != t.MainSessionID {
			return nil, errors.New("handoff_conflict")
		}
		code := a.reopenSessionAs(ctx, owner, t.MainSessionID, "action-continue", "")
		if code != "" && code != "resuming" {
			return nil, errors.New(code)
		}
		return map[string]any{"status": "resuming", "taskId": t.ID, "sessionId": t.MainSessionID, "mode": startModeContinue, "state": actionStateActive}, nil
	}
	if mode == startModeHandover && p.ExpectedMain != "" && p.ExpectedMain != t.MainSessionID {
		return nil, errors.New("handoff_conflict")
	}
	if code := a.companionStartPrecheck(owner, p.MachineID); code != "" {
		return nil, errors.New(taskStartCode(code))
	}
	prevMain := t.MainSessionID
	var prev *Session
	if s, ok := a.sessions.Get(prevMain); ok && prevMain != "" {
		prev = &s
	}
	// 重新打开：先进「没人主持」，再按续接起主对话。起主对话失败时行动停在「没人主持」，不回到已结束。
	if mode == startModeReopen {
		reopened, changed, err := a.tasks.TransitionTask(ctx, owner, t.ID, TaskTransition{From: []string{actionStateEnded}, To: actionStateUnhosted, ExpectedMain: &prevMain, Reopen: true, At: time.Now().UTC()})
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if !changed {
			return nil, errors.New("handoff_conflict")
		}
		a.cacheTask(reopened)
		t = reopened
		_, _ = a.appendDossierLog(ctx, t, logKindState, "重新打开：会话进入「没人主持」，需要重新派成员", actor.writer(), nil)
		mode = startModeResume
	}
	if mode == startModeHandover {
		t = a.pinNoticeCursor(ctx, t)
	}
	text := hostOpeningText(t, mode)
	summary := strings.TrimSpace(p.Summary)
	if summary != "" {
		text += "\n\n## 前任刚写的交接说明\n" + summary
	}
	text = clampUTF8(text, handoffBriefMaxBytes)
	// 草稿启动：依赖复核、起会话、提交（草稿→进行中）整段持 dependencyMu。会话一旦带着首条任务起来就可能开始执行，
	// 所以「依赖没满足不能启动」必须在**任何带任务的会话发出之前**成立：先持锁复核，核对过之后新加的一律作废这次启动
	// （没起会话、没有残留）；持锁期间没有依赖能写进来，给草稿加依赖也同样先拿这把锁并核对仍是草稿。
	// 起会话只是把派发帧送出去（不等就绪），持锁时间很短；等就绪挪到提交之后。
	if mode == startModeLaunch && a.beforeLaunchCommit != nil {
		a.beforeLaunchCommit(t.ID)
	}
	unlockDeps := func() {}
	if mode == startModeLaunch {
		a.dependencyMu.Lock()
		unlockDeps = a.dependencyMu.Unlock
		if depErr := a.launchDependenciesUnchanged(ctx, t, checkedDeps); depErr != nil {
			unlockDeps()
			if errors.Is(depErr, errDependencyChanged) {
				return nil, errDependencyChanged
			}
			return nil, errors.New("request_unavailable")
		}
	}
	a.sessions.NoteDispatch(planned, sessionDispatch{TaskID: t.ID, TaskRole: taskRoleMain})
	source := "task_web"
	if p.By == handoffByAgent {
		source = "session_mcp"
	}
	// 行动主对话启动 / 换主持时送入的续接说明：对话页里画成「行动续接」，不是用户本人写的话。
	sid, code, startErr := a.startUserSessionClassed(owner, p.MachineID, p.Agent, p.Workspace, p.Effort, p.Model, text, key, source, " task="+t.ID+" action_start="+mode, wire.ConvClassResume)
	if startErr != nil || code != "" {
		unlockDeps()
		a.sessions.ForgetDispatch(planned)
		if c := taskStartCode(code); c != "" {
			return nil, errors.New(c)
		}
		return nil, errors.New("start_failed")
	}
	// 非草稿启动（继续 / 换主持 / 重新打开）保持原来的先等就绪再提交：那几条路径靠这一拍让「两边同时点」都读到同一份旧状态，
	// 由提交时的 CAS 裁出唯一赢家。草稿启动没有这个并发形态，且依赖锁不能跨等待，所以它的等待放在提交之后。
	ready := false
	if mode != startModeLaunch {
		outcome := a.waitSessionStartOutcome(sid, 8*time.Second)
		if outcome.Failed {
			// 新主持没起来：行动不换到它名下（前任还在原处，不能被一个死掉的主持顶掉），如实报错。
			return nil, a.abandonFailedStart(ctx, owner, t, planned, sid, p, outcome.FailedCode)
		}
		ready = outcome.Ready
	}
	from := []string{actionStateDraft, actionStateUnhosted, actionStateActive}
	updated, changed, err := a.tasks.TransitionTask(ctx, owner, t.ID, TaskTransition{From: from, To: actionStateActive, ExpectedMain: &prevMain, NextMain: &sid, At: time.Now().UTC()})
	unlockDeps()
	if err != nil {
		a.sessions.ForgetDispatch(planned)
		return nil, errors.New("request_unavailable")
	}
	if mode == startModeLaunch {
		outcome := a.waitSessionStartOutcome(sid, 8*time.Second)
		if outcome.Failed {
			// 草稿启动的提交在等就绪之前就做了（依赖锁不能跨等待）：这时行动已经挂在这个主会话名下，
			// 立刻让它按「主持没了」收口，别等清扫。
			a.reconcileCodenameTask(ctx, updated)
			return nil, a.abandonFailedStart(ctx, owner, updated, planned, sid, p, outcome.FailedCode)
		}
		ready = outcome.Ready
	}
	if !changed {
		if updated.MainSessionID == sid {
			// 同一个会话已经是主持：别处（同钥匙）先做完了。这不是冲突，更不能把它关掉。
			a.cacheTask(updated)
			return map[string]any{"status": "started", "taskId": t.ID, "sessionId": sid, "mode": mode, "alreadyDone": true, "state": updated.codenameState()}, nil
		}
		// 别处先接手了：这次多开出来的对话没有用处。撤掉派发登记，先挂成行动的任务对话（留下可查的痕迹），
		// 然后关掉它——还没起来的，一起来就关。
		a.sessions.ForgetDispatch(planned)
		if _, err := a.sessions.SetTask(sid, t.ID, taskRoleMember); err != nil {
			return nil, err
		}
		go a.closeWhenStarted(owner, sid)
		return nil, errors.New("handoff_conflict")
	}
	a.cacheTask(updated)
	if _, err := a.sessions.SetTask(sid, t.ID, taskRoleMain); err != nil {
		return nil, err
	}
	if prev != nil && prev.ID != sid {
		if _, err := a.sessions.SetTask(prev.ID, t.ID, taskRoleFormer); err != nil {
			return nil, err
		}
	}
	if err := a.dropHandoffRequestsFor(ctx, owner, t.ID); err != nil {
		return nil, err
	}
	// 交接说明单独存：前任自己写的才存原文；relay 现场组装的续接包每次读时重算，不落库。
	briefSource, briefStored := handoffBriefRelay, ""
	if summary != "" {
		briefSource, briefStored = handoffBriefSelf, summary
	}
	by := p.By
	if by == "" {
		by = handoffByUser
	}
	if err := a.tasks.AppendHandoff(ctx, AgentTaskHandoff{TaskID: t.ID, Owner: owner, FromSessionID: prevMain, ToSessionID: sid, By: by, BriefSource: briefSource, Brief: briefStored, At: time.Now().UTC()}); err != nil {
		a.log.Warn("relay: 接手记录落库失败", zap.String("task", t.ID), zap.Error(err))
	}
	closing := false
	if mode == startModeHandover && !p.KeepPrevious && prev != nil && prev.Running && ready {
		closing = true
		a.retirePreviousMain(owner, t.ID, prev.ID, p.By == handoffByAgent)
	}
	verb := map[string]string{startModeLaunch: "启动", startModeResume: "继续", startModeHandover: "换主持"}[mode]
	logBody := fmt.Sprintf("%s：新主持在 %s · %s", verb, orDash(a.machineNameOnly(p.MachineID)), p.Agent)
	if mode == startModeHandover && prev != nil {
		logBody = fmt.Sprintf("换主持：%s · %s → %s · %s", orDash(a.machineNameOnly(prev.MachineID)), prev.Agent, orDash(a.machineNameOnly(p.MachineID)), p.Agent)
	}
	_, _ = a.appendDossierLog(ctx, updated, logKindHandoff, logBody, actor.writer(), nil)
	a.audit.Log(AuditEntry{
		Kind: AuditTaskHandoff, Actor: owner, SessionID: sid, Result: "ok",
		Detail: fmt.Sprintf("task=%s mode=%s from=%s by=%s brief=%s close=%t", t.ID, mode, prevMain, by, briefSource, closing),
	})
	if actor.Kind == dossierActorApp && mode == startModeLaunch {
		result := "ok"
		if !ready {
			result = "unconfirmed"
		}
		a.audit.Log(AuditEntry{Kind: AuditActionLaunchApp, Actor: owner, Target: t.ID, Result: result,
			Detail: fmt.Sprintf("task=%s by=%s", t.ID, actor.writer())})
	}
	// 新主对话就绪：没人主持期间攒下的提醒由投递循环按「接收者变了」整体改投；对前任提问的答复这里补送。
	go func() {
		bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		a.redeliverTaskDecisions(bg, updated)
	}()
	a.broadcastFleet()
	status := "started"
	if !ready {
		status = "dispatch_unconfirmed"
	}
	out := map[string]any{"status": status, "taskId": t.ID, "sessionId": sid, "mode": mode, "state": actionStateActive, "previousClosed": closing}
	if s, ok := a.sessions.Get(sid); ok {
		out["effective"] = taskEffectiveView{Agent: s.Agent, Effort: p.Effort, Model: a.actualSessionModel(sid, p.Model)}
	}
	// 第一次启动按账号默认落成这条行动的审批方式与同时路数（续接 / 换主持 / 重新打开不再套）。
	if mode == startModeLaunch {
		a.applyActionDefaultsInto(ctx, updated, p.ApprovalChosen, out)
		a.noteActionSettingsIfDefaultsFailed(ctx, updated.ID, out)
	}
	return out, nil
}

// abandonFailedStart：新主会话在等就绪时就结束了（或终态先到了）。撤掉派发登记，把这个已经没用的会话
// 挂成行动的任务对话（留下可查的痕迹，同接手冲突那一条），在运行记录里写一句「在哪台电脑没能启动」，
// 并返回带机器与原因码的错误交给界面。
func (a *App) abandonFailedStart(ctx context.Context, owner string, t AgentTask, planned, sid string, p actionStartParams, code string) error {
	a.sessions.ForgetDispatch(planned)
	if _, err := a.sessions.SetTask(sid, t.ID, taskRoleMember); err != nil {
		a.log.Warn("relay: 起不来的主会话挂回行动失败", zap.String("task", t.ID), zap.String("session", sid), zap.Error(err))
	}
	machine := a.machineNameOnly(p.MachineID)
	_, _ = a.appendDossierLog(ctx, t, logKindState, startFailureLogBody(machine, code), "relay", nil)
	a.audit.Log(AuditEntry{
		Kind: AuditTaskHandoff, Actor: owner, SessionID: sid, Result: "start_exited",
		Detail: fmt.Sprintf("task=%s machine=%s code=%s", t.ID, p.MachineID, code),
	})
	a.broadcastFleet()
	return startExitedError{MachineID: p.MachineID, Machine: machine, Agent: p.Agent, Code: code}
}

// closeOnStartMark：一个多开出来的会话「起来即关」的标记（会话登记时消费）。
type closeOnStartMark struct {
	owner   string
	expires time.Time
}

const closeOnStartTTL = 10 * time.Minute

// closeWhenStarted 关掉一个已经没有用处的会话：已经起来了就立刻关；daemon 还没回 session.started 的，
// 留一个「起来即关」的标记，会话登记时消费（不靠轮询）。标记 10 分钟不被消费就作废，过期的顺手清掉。
func (a *App) closeWhenStarted(owner, sid string) {
	if a.closeSessionNow(owner, sid) {
		return
	}
	now := time.Now()
	a.closeOnStart.Range(func(k, v any) bool {
		if now.After(v.(closeOnStartMark).expires) {
			a.closeOnStart.Delete(k)
		}
		return true
	})
	a.closeOnStart.Store(sid, closeOnStartMark{owner: owner, expires: now.Add(closeOnStartTTL)})
	// 标记落下之前会话可能刚好登记完：再看一眼，登记已过就自己消费。
	if _, ok := a.sessions.Get(sid); ok {
		a.consumeCloseOnStart(sid)
	}
}

// closeSessionNow：会话已经登记且在跑就关掉它，返回「会话已登记」（不论关没关成）。
func (a *App) closeSessionNow(owner, sid string) bool {
	s, ok := a.sessions.Get(sid)
	if !ok {
		return false
	}
	if s.EndedAt != nil || !s.Running || s.SuspendedAt != nil {
		return true
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, _, err := a.executeSessionControl(closeCtx, owner, sessiontools.Close, sessionToolArgs{SessionID: sid}); err != nil {
		a.log.Warn("relay: 接手冲突后关闭多开的对话失败", zap.String("session", sid), zap.Error(err))
	}
	return true
}

// consumeCloseOnStart 在会话登记（session.started）时调用：有「起来即关」标记就把它关掉。
func (a *App) consumeCloseOnStart(sid string) {
	v, ok := a.closeOnStart.LoadAndDelete(sid)
	if !ok {
		return
	}
	mark := v.(closeOnStartMark)
	if time.Now().After(mark.expires) {
		return
	}
	go a.closeSessionNow(mark.owner, sid) // 登记还在持有会话生命周期锁时，不能在这里同步关
}

func clampUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// handoverAskWait：换主持时先请前任写交接说明，它这么久没交就不再等，直接用续接包。
var handoverAskWait = 60 * time.Second

// requestActionHandover 是「换主持」的入口。前任主对话还在跑就先请它写一份交接说明（复用既有的交接请求），
// 它写好后经 handoff_task 带 requestId 回来，relay 按 Target 起新主持；handoverAskWait 内没交就退回续接包，不卡住。
// 前任不在 / 不在跑，直接起。
func (a *App) requestActionHandover(ctx context.Context, owner string, actor dossierActor, p actionStartParams, askPrevious bool) (map[string]any, error) {
	t, err := a.loadCodenameTask(ctx, owner, p.TaskID)
	if err != nil {
		return nil, err
	}
	if err := a.authorizeStart(t, actor); err != nil {
		return nil, err
	}
	p, err = a.resolveActionStart(ctx, owner, t, p)
	if err != nil {
		return nil, err
	}
	if err := a.validateStart(ctx, owner, actor, p); err != nil {
		return nil, err
	}
	// 调用方带来的「它看到的情形 / 主持」先比对：别处已经换过主持了，就是冲突，不能去请刚上任的新主持写交接说明、
	// 再把它关掉。只有调用方没带这两个值时，才用此刻的值补上。
	if p.ExpectedMode != "" && p.ExpectedMode != startModeOf(t) || p.ExpectedMain != "" && p.ExpectedMain != t.MainSessionID {
		return nil, errors.New("handoff_conflict")
	}
	prev, ok := a.sessions.Get(t.MainSessionID)
	if !askPrevious || !ok || !prev.Running || startModeOf(t) != startModeHandover {
		return a.executeActionStart(ctx, owner, actor, p)
	}
	// 同一把钥匙已经请过前任了（两个标签页各点了一次）：原样回报，不再注入第二份交接请求把前一份作废。
	if p.Key != "" {
		requests, listErr := a.handoffRequests.list(ctx, owner, t.ID)
		if listErr != nil {
			return nil, listErr
		}
		for _, r := range requests {
			if r.Spec.Target != nil && r.Spec.Target.Key == p.Key {
				return map[string]any{"status": "asked", "requestId": r.ID, "alreadyAsked": true, "fallbackAfterSeconds": int(handoverAskWait.Seconds())}, nil
			}
		}
	}
	p.NoReopen = true // 前任写说明期间行动被结束了，不能因为这张请求回来就重新打开它
	// 兜底和请求都只认「发起这一刻的主持」：期间别处换过主持就是冲突，不再叠出第二次换主持。
	p.ExpectedMain, p.ExpectedMode = t.MainSessionID, startModeHandover
	spec := handoffSpec{TaskID: t.ID, ClosePrevious: !p.KeepPrevious, By: handoffByUser, ExpectedMain: t.MainSessionID, Target: &p}
	asked, err := a.askMainToHandoff(ctx, owner, spec)
	if errors.Is(err, errHandoffMainUnavailable) {
		return a.executeActionStart(ctx, owner, actor, p)
	}
	if err != nil {
		return nil, err
	}
	reqID, _ := asked["requestId"].(string)
	wait := handoverAskWait
	if err := a.armHandoverFallback(ctx, owner, reqID, wait); err != nil {
		return nil, err
	}
	asked["fallbackAfterSeconds"] = int(wait.Seconds())
	return asked, nil
}

// armHandoverFallback persists the deadline. The deadline scheduler resumes it
// after restart; completion removes the request before it is due.
func (a *App) armHandoverFallback(ctx context.Context, owner, reqID string, wait time.Duration) error {
	return a.handoffRequests.arm(ctx, reqID, owner, time.Now().Add(wait))
}

func (a *App) dispatchHandoverFallbacks(ctx context.Context) error {
	requests, err := a.handoffRequests.list(ctx, "", "")
	if err != nil {
		return err
	}
	now := time.Now()
	for _, req := range requests {
		if !now.Before(req.ExpiresAt) {
			if err := a.handoffRequests.remove(ctx, req.ID); err != nil {
				return err
			}
			continue
		}
		if req.FallbackAt.IsZero() || now.Before(req.FallbackAt) || req.Spec.Target == nil {
			continue
		}
		claimed, err := a.handoffRequests.claim(ctx, req.ID, req.Owner)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		go func(req handoffRequest) {
			bg, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if _, err := a.executeActionStart(bg, req.Owner, dossierActor{Kind: dossierActorUser, Confirmed: true}, *req.Spec.Target); err != nil {
				a.log.Warn("handover fallback failed; claim will expire", zap.String("task", req.Spec.TaskID), zap.Error(err))
				return
			}
			if err := a.handoffRequests.remove(bg, req.ID); err != nil {
				a.log.Error("handover request cleanup failed", zap.Error(err))
			}
		}(req)
	}
	return nil
}

// ── 收编在跑的成员（迁移用）──────────────────────────────────────────────────

// adoptItem 把一个在跑的会话收编为本行动的某一路。
type adoptItem struct {
	SessionID string `json:"sessionId"`
	LaneKey   string `json:"laneKey"`
	LaneTitle string `json:"laneTitle,omitempty"`
}

type adoptResult struct {
	Adopted []string `json:"adopted"`
	Ended   []string `json:"endedActions,omitempty"`
}

// adoptAffected 是预览里给用户看的影响：每个被收编的会话从哪条原行动来、那条行动会因此结束、
// 原行动里还有哪些在跑的其它成员会被放出来（离开那条行动，继续在跑，不再归任何行动）。
type adoptAffected struct {
	SessionID      string   `json:"sessionId"`
	LaneKey        string   `json:"laneKey"`
	FromTaskID     string   `json:"fromTaskId,omitempty"`
	FromTaskTitle  string   `json:"fromTaskTitle,omitempty"`
	EndsFromAction bool     `json:"endsFromAction"`
	ReleasedOthers []string `json:"releasedMembers,omitempty"`
}

type adoptPlan struct {
	Items []adoptAffected `json:"items"`
	// 核对通过后的内部清单。
	plans []adoptSession
}

type adoptSession struct {
	item adoptItem
	sess Session
	old  *AgentTask // 原来的独立陪同行动（没有归属则为 nil）
}

// planAdoptMembers 逐个核对被收编的会话并做出预览。任何一个不合格整体拒绝（errInvalidArguments），不留半截状态。
// 规则：会话必须属于 owner（机器归属与可见性都核对）、还在主持范围内（没结束）；它原来若挂在某条行动下，
// 那条行动必须查得到、属于 owner、且是独立的陪同行动（不是别的代号行动）——查不到一律拒。
func (a *App) planAdoptMembers(ctx context.Context, owner string, actor dossierActor, t AgentTask, items []adoptItem) (adoptPlan, error) {
	if len(items) == 0 || len(items) > 50 {
		return adoptPlan{}, errAdoptItemsRequired
	}
	var plan adoptPlan
	seen := map[string]bool{}
	for _, it := range items {
		it.LaneKey = strings.TrimSpace(it.LaneKey)
		s, ok := a.sessions.Get(it.SessionID)
		if it.LaneKey == "" || len(it.LaneKey) > 64 {
			return adoptPlan{}, invalidArgs("items 里每一项都要写 laneKey（归到哪个成员，不超过 64 个字符）。")
		}
		if !ok {
			return adoptPlan{}, invalidArgs("找不到对话 " + it.SessionID + qualifyKiteText("：sessionId 要用 list_sessions 里的对话编号。"))
		}
		if seen[s.ID] {
			return adoptPlan{}, invalidArgs("items 里对话 " + it.SessionID + " 出现了不止一次，每个对话只能收编一次。")
		}
		if a.loopOwnerOf(s) != owner || !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, s.ID) || !actor.machineAllowed(s.MachineID) {
			return adoptPlan{}, errInvalidArguments
		}
		if !sessionHosts(s) { // 已结束的会话不能被收编
			return adoptPlan{}, errInvalidArguments
		}
		// 会话要由本账号发起：被分享者在 owner 的机器上起的会话，机器主人不能顺手收编（旧数据没记发起人的按机器主人算）。
		if s.StartedBy != "" && s.StartedBy != owner {
			return adoptPlan{}, errInvalidArguments
		}
		if s.ID == t.MainSessionID {
			return adoptPlan{}, errInvalidArguments // 本行动自己的主持不能收编成成员
		}
		seen[s.ID] = true
		entry := adoptAffected{SessionID: s.ID, LaneKey: it.LaneKey}
		as := adoptSession{item: it, sess: s}
		if s.TaskID != "" && s.TaskID != t.ID {
			old, ok := a.taskOf(s.TaskID)
			if !ok || old.Owner != owner || old.hasCodename() {
				return adoptPlan{}, errInvalidArguments
			}
			if old.EndedAt == nil {
				entry.FromTaskID, entry.FromTaskTitle, entry.EndsFromAction = old.ID, old.Title, true
				for _, other := range a.taskSessions(old.ID) {
					if other.Running && other.ID != s.ID {
						entry.ReleasedOthers = append(entry.ReleasedOthers, other.ID)
					}
				}
			}
			as.old = &old
		}
		plan.Items = append(plan.Items, entry)
		plan.plans = append(plan.plans, as)
	}
	return plan, nil
}

// previewAdoptMembers 是收编的预览（不改任何状态）。
func (a *App) previewAdoptMembers(ctx context.Context, owner string, actor dossierActor, taskID string, items []adoptItem) (adoptPlan, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return adoptPlan{}, err
	}
	if err := a.authorizeDossierWrite(t, actor, ""); err != nil {
		return adoptPlan{}, err
	}
	return a.planAdoptMembers(ctx, owner, actor, t, items)
}

// adoptActionMembers 把在跑的会话（多半挂在各自独立的陪同行动下）改挂到本行动的某一路：会话不中断，
// 提醒改投给本行动的主持；原来的陪同行动以「改了方向（并入）」结束，**不收起会话**。
// 服务层的 Confirmed 只是布尔——MCP 入口必须用 confirmAgentPreviewOnce 签票，绝不能让智能体自己传 true。
func (a *App) adoptActionMembers(ctx context.Context, owner string, actor dossierActor, taskID string, items []adoptItem) (adoptResult, error) {
	t, err := a.loadCodenameTask(ctx, owner, taskID)
	if err != nil {
		return adoptResult{}, err
	}
	if err := a.authorizeDossierWrite(t, actor, ""); err != nil {
		return adoptResult{}, err
	}
	plan, err := a.planAdoptMembers(ctx, owner, actor, t, items)
	if err != nil {
		return adoptResult{}, err
	}
	if !actor.Confirmed {
		return adoptResult{}, needsConfirmError{Reasons: []string{"adopt_members"}}
	}
	var res adoptResult
	endedTasks := map[string]bool{}
	lanes := []ActionLane{}
	for _, p := range plan.plans {
		if p.old != nil && p.old.EndedAt == nil && !endedTasks[p.old.ID] {
			// 原陪同行动并入本行动：以 changed_course 结束，Close 为空——不收起任何会话。失败就整体停下，不带着半截状态往下。
			out, err := a.performTaskEnd(ctx, owner, taskEndSpec{TaskID: p.old.ID, Reason: taskEndChangedCourse, Note: "并入「" + t.Codename + "」", By: handoffByAgent, Close: nil})
			if err != nil {
				return res, err
			}
			if st, _ := out["status"].(string); st != "ended" {
				return res, errActionState
			}
			endedTasks[p.old.ID] = true
			res.Ended = append(res.Ended, p.old.ID)
		}
		if _, err := a.sessions.SetTask(p.sess.ID, t.ID, taskRoleMember); err != nil {
			return res, err
		}
		if _, err := a.sessions.SetTaskLane(p.sess.ID, p.item.LaneKey); err != nil {
			return res, err
		}
		lane := ActionLane{TaskID: t.ID, Owner: owner, LaneKey: p.item.LaneKey, Title: textx.TruncRunes(p.item.LaneTitle, 100), Status: laneStatusRunning, SessionID: p.sess.ID, UpdatedAt: time.Now().UTC()}
		if p.old != nil {
			lane.History = []string{p.old.ID}
		}
		actual := &LaneCarrier{Agent: p.sess.Agent, Model: p.sess.Model, Effort: p.sess.Effort, MachineID: p.sess.MachineID, Workspace: p.sess.Workspace, Source: "session"}
		a.stampCarrier(ctx, owner, actual)
		lane, err = applyLaneFact(lane, LaneFact{Owner: owner, TaskID: t.ID, LaneKey: lane.LaneKey, Actual: actual, At: lane.UpdatedAt})
		if err != nil {
			return res, err
		}
		lanes = append(lanes, lane)
		res.Adopted = append(res.Adopted, p.sess.ID)
	}
	if _, err := a.commitDossierBatch(ctx, owner, t.ID, dossierBatch{Lanes: lanes, Writer: actor.writer(), Guard: dossierWriteGuard(t, actor)}); err != nil {
		return res, err
	}
	_, _ = a.appendDossierLog(ctx, t, logKindDispatch, fmt.Sprintf("收编 %d 个在跑的对话为成员", len(res.Adopted)), actor.writer(), nil)
	a.broadcastFleet()
	return res, nil
}

type laneBriefView struct {
	Path    string `json:"path"`
	Version int    `json:"version"`
}
type laneCarrierView struct {
	Planned *LaneCarrier `json:"planned,omitempty"`
	Actual  *LaneCarrier `json:"actual,omitempty"`
}

// hostOpeningText 是新主持收到的第一句：只说它是谁的主持、怎么读档案、接手第一步，不附档案正文。
// 目标、达成条件、成员、待办与历史都由它自己用工具读（用户 2026-11-06：「新主持开场不要塞一堆，让它自己读判据，读历史即可」）。
func hostOpeningText(t AgentTask, mode string) string {
	how := map[string]string{
		startModeLaunch:   "这场会话刚启动，由你主持。",
		startModeResume:   "这场会话此前没人主持，现在由你接手。",
		startModeHandover: "这场会话换由你主持，前任交接后只读。",
		startModeReopen:   "这场会话被重新打开，由你主持。",
	}[mode]
	return qualifyKiteText(agenttext.T(agenttext.ZH, "resume.host_opening", agenttext.P{"codename": t.Codename, "id": t.ID, "how": how}))
}
