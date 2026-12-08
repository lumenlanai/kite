package relay

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/tokcount"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_resume_bound.go —— 续接包的装箱：整个 JSON（含 text）≤ 24 KB。
//
// 让位顺序（先动的先让）：
//  1. 摘要正文、目标 → 1KB、文字压成紧凑形态、文字里可选节整节不写、前任说明；
//  2. 已定稿清单；运行记录先压成最近几条的紧凑尾部（档位 0）——是压缩，不是清空；
//     待办回复、你不在时的更新、引用、文件目录（逐条，计入 truncated）；
//  3. 条件的详情 / 备注 / 证据（criteriaDetail），绑定判据的证据引用；
//  4. 各路的可选明细：交付留 6 条 → 最近进展 → 历任会话与承载细节 → 交付留 3 / 1 / 0 条 →
//     改用续接紧凑投影（laneKey、状态、会话编号与状态、覆盖、报告路径）；每让一步，文字里的名册跟着重渲染；
//  5. 未合入 PR、绑定里程碑的明细（只留每个里程碑的判据进度行）、插单、提交记录；
//  6. 运行记录尾部压到档位 1——各路可选明细都让完之后才动它；
//  7. 绑定判据的重复坐标与引用清单、条件标题压到最短 / 去掉最后修改者；
//  8. 文字最小档：名册一行一路（路编号 · 状态 · 会话编号），条件只写编号 / 版本 / 状态 / 进度；
//  9. 运行记录尾部压到最后一档（档位 2）；
// 10. 仍装不下：逐条让出里程碑进度行（最后一档，见 dropMilestoneProgressRow）；
// 11. 已收尾的路（完成 / 放弃 / 已交付且对话不在跑）只留路编号（finishedLanes），再不行连编号也让出、只记条数；
//     在跑、待派、返工中的路一路不少（2026-11-06 生产：42 个对话的行动「继续」报服务暂时没有响应）；
// 12. 还装不下：按运行记录、待办、里程碑、成员、条件的顺序减少包中条目。
//
// 少带必读条目时，continuations 提供分节读取入口。「接手第一步」始终保留。
//
// 文字不从拼好的 Markdown 里再解析：让位按内部章节键做（actionResumePack.renderText 带 omit 重新渲染），
// 条件标题、待办正文这类用户文本在渲染时就压成单行，不会冒充章节标题。

const (
	// 条件标题：详情、备注让位时先截到 60 字，其余内容都让完仍装不下才压到 24 字。长度都含省略号在内。
	resumeCriterionTitleRunes      = 60
	resumeCriterionTitleRunesTight = 24
	resumeCriterionTitleRunesLeast = 12
	resumeCriterionReasonRunes     = 80
)

// resumeLogTiers 是运行记录紧凑尾部的三档：保留最近 keep 条，每条正文截到 runes 个字（含省略号）。
// 一条紧凑记录 = 编号 + 时刻 + 类别 + 正文，JSON 里固定开销约 90 字节，中文正文每字 3 字节：
//   - 档位 0（8 条 × 100 字 ≈ 3 KB）：装不下 24 KB 的第一步。8 条够还原最近一两个动作的来龙去脉，
//     100 字能写下一句完整的裁定或合入说明；它占的是整包的八分之一，不会逼着条件和各路先让位；
//   - 档位 1（5 条 × 60 字 ≈ 1.3 KB）：各路可选明细都让完之后；
//   - 档位 2（3 条 × 40 字 ≈ 0.6 KB）：分页前最后一档。
//
// 生产形态实测（35 路长编号 + 20 条自有条件 + 20 条绑定判据 + 30 条中文长记录）所有可选内容让完后只剩 1 KB 出头，
// 所以最后一档必须小到能放进去；更宽松的包会停在前面的档位。
var resumeLogTiers = [...]struct{ keep, runes int }{{8, 100}, {5, 60}, {3, 40}}

// yieldLogTail 把运行记录压到第 tier 档：只留最近 keep 条，正文截成单行 runes 个字，去掉写入者与引用。
// 被省掉的条数累加进 truncated.log；truncated.logBody 是「最终保留的记录里正文被截短的条数」，每次都按编号对照压缩前的原文重算——
// 同一条经过多个档位只计一次，后来被丢掉的记录不再计，只去掉写入者 / 引用或只是把换行并成空格的不算截短。
// 已经在这一档（或更紧）就返回 false。
func yieldLogTail(p *actionResumePack, tier int) bool {
	t := resumeLogTiers[tier]
	if len(p.Log) == 0 {
		return false
	}
	if p.logFull == nil { // 第一次压缩之前的原文；以后各档都对照它
		p.logFull = make(map[int64]string, len(p.Log))
		for _, e := range p.Log {
			p.logFull[e.ID] = oneLine(e.Body)
		}
	}
	log, dropped, changed := p.Log, 0, false
	if len(log) > t.keep {
		dropped = len(log) - t.keep
		log, changed = log[dropped:], true
	}
	out := make([]ActionLogEntry, len(log))
	for i, e := range log {
		if body := clampRunes(oneLine(e.Body), t.runes); body != e.Body {
			e.Body, changed = body, true
		}
		if e.Writer != "" || len(e.Refs) > 0 {
			e.Writer, e.Refs, changed = "", nil, true
		}
		out[i] = e
	}
	if !changed {
		return false
	}
	p.Log = out
	if dropped > 0 {
		p.Truncated["log"] += dropped
	}
	shortened := 0
	for _, e := range p.Log {
		if full, ok := p.logFull[e.ID]; ok && e.Body != full {
			shortened++
		}
	}
	if shortened > 0 {
		p.Truncated["logBody"] = shortened
	} else {
		delete(p.Truncated, "logBody")
	}
	return true
}

// resumeCriterionView 是续接包里的一条自有条件。必备部分：编号、版本、状态、进度、标题；
// 详情、备注、证据装不下时先让位。创建 / 更新时间与排序键不进续接包（读它的人只需要现在的状态）。
type resumeCriterionView struct {
	ID            string              `json:"id"`
	Version       int                 `json:"version"`
	State         string              `json:"state"`
	Progress      *int                `json:"progress,omitempty"`
	Title         string              `json:"title"`
	Handoff       *CriterionHandoff   `json:"handoff,omitempty"`
	UpdatedByKind string              `json:"updatedByKind,omitempty"`
	Detail        string              `json:"detail,omitempty"`
	Note          string              `json:"note,omitempty"`
	Evidence      []CriterionEvidence `json:"evidence,omitempty"`
}

func resumeCriterionViews(cs []ActionCriterion) []resumeCriterionView {
	out := make([]resumeCriterionView, 0, len(cs))
	for _, c := range cs {
		out = append(out, resumeCriterionView{
			ID: c.ID, Version: c.Version, State: c.State, Progress: c.Progress, Title: c.Title, Handoff: c.Handoff,
			UpdatedByKind: c.UpdatedByKind, Detail: c.Detail, Note: c.Note, Evidence: c.Evidence,
		})
	}
	return out
}

// clampRunes 把 s 截到总长（含省略号）不超过 max 个字；已经不超过就原样返回。
// 与 textx.TruncRunes 的区别：它的结果再截一次不会变（truncRunes 会在 max 个字后追加省略号，结果比预算多一个字，
// 拿它做「还有没有变化」的判断会永远判成有变化）。
func clampRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max-1]) + "…"
}

// 文字里可以整节不写的几节（内部章节键），按让位顺序排；标题只用于文字开头的说明。
var resumeTextYield = [...]string{"log", "files", "refs", "handoff", "prs", "bindings"}

// resumeTextReadHow 是每一节被整节让出文字后的真实读法（哪个工具、什么参数，或哪个 JSON 字段）。
// 文字可能是新主持的第一句话（没有 JSON 在手），所以字段都点明出自 get_action_resume_pack；
// 字段本身也可能被让出的（refs、pullRequests），同时写明字段空了去哪读，不笼统说「在 JSON 里」。
// 外部引用没有单独的读取工具，如实写出来，不假装有。
var resumeTextReadHow = map[string]string{
	"log":     qualifyKiteText("最近运行记录：log 字段带最近几条；更早的与完整正文用 list_action_log（不带 after 取最新一页，after=0 从最早一条起，往后翻带上一页返回的 nextAfter）"),
	"files":   qualifyKiteText("档案文件目录：list_action_files（after 取上一页的 nextAfter）"),
	"refs":    "外部引用：refs 字段；truncated.refs 大于 0 说明有几条没带上，这些引用没有单独的读取工具，请用户到网页的会话档案里看",
	"handoff": "前任写的交接说明：lastHandoff 字段",
	"prs":     qualifyKiteText("未合入的 PR：pullRequests 字段；被让出的到各个成员报告里查，用 read_action_doc 读 lanes 里的 reportDoc"),
}

// resumeMilestonesFullRead 是绑定里程碑明细被篇幅裁剪后取回完整判据的办法（工具与参数）。
// 用云鸢自己的项目读取工具：projectId 与 milestoneId 都能在 milestones 的进度行里找到；
// 只带 projectId 会列出该项目全部里程碑，适合一次看完整条路线。
var resumeMilestonesFullRead = qualifyKiteText("完整判据用 get_project 读取：projectId 填项目编号，milestoneId 填里程碑编号；一次看该项目全部里程碑可只带 projectId。")

// resumeOmitNotice 写文字开头的「哪几节没写进来、怎么读」。omitted 是被整节让出的内部章节键；没有就不写。
// 每一节的读法按 resumeTextYield 的顺序列出，保证同一批章节每次渲染出同样的话。
func resumeOmitNotice(omitted []string, o sessiontools.TextOverlay) string {
	if len(omitted) == 0 {
		return ""
	}
	var hows []string
	for _, key := range resumeTextYield {
		if !slices.Contains(omitted, key) {
			continue
		}
		how := resumeTextReadHow[key]
		if key == "bindings" {
			how = qualifyKiteText(agenttext.T(agenttext.ZH, "runtime.resume.bindings_read_how", agenttext.P{
				"unavailable": o.Unit("eco.rt.resume.bindings_unavailable", nil),
			}))
		}
		hows = append(hows, how)
	}
	return qualifyKiteText("\n（篇幅所限，下面这几节没有写进文字，读法如下；「字段」指 get_action_resume_pack 返回的 JSON 里的字段。）\n- ") + strings.Join(hows, "\n- ") + "\n"
}

// boundActionResumePack 把续接包压进 24 KB。条目超限时，分节续读。
func boundActionResumePack(p *actionResumePack) error {
	if p.Truncated == nil {
		p.Truncated = map[string]int{}
	}
	laneStep := 0
	for {
		writeContinuations(p)
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if len(raw) <= resumePackMaxBytes {
			return nil
		}
		if !p.paging && yieldResumePackOnce(p, &laneStep) {
			continue
		}
		pageRequiredSections(p)
	}
}

func pageRequiredSections(p *actionResumePack) {
	if !p.paging {
		p.paging = true
		p.BindingView = actionBindingView{CriteriaStatus: p.BindingView.CriteriaStatus}
		p.Action.Brief = clampUTF8(p.Action.Brief, 1024)
		p.Action.Launch, p.Action.StartFailure, p.Action.Lanes = nil, nil, nil
		p.Goal = clampUTF8(p.Goal, 1024)
		p.LastHandoff = ""
		p.Rules = nil
		p.TodoReplies = nil
		p.OpenTodos = append([]ActionTodo{}, p.OpenTodos...)
		for i := range p.OpenTodos {
			todo := &p.OpenTodos[i]
			todo.Body = clampRunes(todo.Body, actionTodoBodyMaxRunes)
			todo.Refs, todo.Links, todo.DecisionID, todo.DoneBy, todo.DoneAt = nil, nil, "", "", nil
		}
		prioritizeResumeLanes(p.Lanes)
		slices.SortStableFunc(p.Criteria, func(a, b resumeCriterionView) int {
			return resumeCompleted(a.State) - resumeCompleted(b.State)
		})
		p.MilestoneAliases = resumeAliasesForLanes(p.Lanes, p.MilestoneAliases)
		if p.renderText != nil {
			p.rerenderText(p.textLevel, p.textOmit)
		}
		return
	}
	switch {
	case len(p.Log) > 0:
		p.Log = p.Log[1:]
		p.Truncated["log"]++
		shortened := 0
		for _, e := range p.Log {
			if full, ok := p.logFull[e.ID]; ok && e.Body != full {
				shortened++
			}
		}
		if shortened == 0 {
			delete(p.Truncated, "logBody")
		} else {
			p.Truncated["logBody"] = shortened
		}
	case len(p.OpenTodos) > 0:
		p.OpenTodos = p.OpenTodos[:len(p.OpenTodos)-1]
		p.Truncated["todos"]++
	case dropMilestoneProgressRow(p):
	case len(p.Lanes) > 0:
		p.Lanes = p.Lanes[:len(p.Lanes)-1]
		p.Truncated["lanes"]++
		p.MilestoneAliases = resumeAliasesForLanes(p.Lanes, p.MilestoneAliases)
	case len(p.Criteria) > 0:
		p.Criteria = p.Criteria[:len(p.Criteria)-1]
		p.Truncated["criteria"]++
	}
}

func resumeCompleted(state string) int {
	switch state {
	case criterionMet, criterionDropped, criterionHandoff:
		return 1
	default:
		return 0
	}
}

func prioritizeResumeLanes(lanes []resumeLaneView) {
	rank := func(l resumeLaneView) int {
		switch l.Status {
		case laneStatusDispatched, laneStatusRunning, laneStatusRework:
			return 0
		case laneStatusPlanned, laneStatusQueued:
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(lanes, func(a, b resumeLaneView) int { return rank(a) - rank(b) })
}

func writeContinuations(p *actionResumePack) {
	var next []resumeContinuation
	for _, s := range []struct {
		name           string
		shown, omitted int
	}{
		{"log", len(p.Log), p.Truncated["log"]},
		{"todos", len(p.OpenTodos), p.Truncated["todos"]},
		{"milestones", len(p.Milestones), p.Truncated["milestones"]},
		{"lanes", len(p.Lanes), p.Truncated["lanes"] + p.Truncated["finishedLanes"]},
		{"criteria", len(p.Criteria), p.Truncated["criteria"]},
	} {
		if s.omitted > 0 {
			total := s.shown + s.omitted
			if s.name == "log" {
				total = max(total, p.logTotal)
			}
			next = append(next, resumeContinuation{Section: s.name, Shown: s.shown, Total: total, Next: resumeSectionCall(p.Action.ID, s.name, "")})
		}
	}
	changed := len(next) != len(p.Continuations)
	p.Continuations = next
	if changed && p.renderText != nil {
		p.rerenderText(p.textLevel, p.textOmit)
	}
}

// rerenderText 在新的渲染选项下重写文字，名册用此刻（可能已让位的）各路。
// 选项推进一步就算让位一步（每个选项只会推进一次，所以必然终止）。
func (p *actionResumePack) rerenderText(level int, omit map[string]bool) {
	p.textLevel, p.textOmit = level, omit
	p.Text = p.renderText(resumeTextOpts{
		level: level, omit: omit, lanes: p.Lanes, aliases: p.MilestoneAliases,
		continuations: p.Continuations, paged: p.paging, goal: p.Goal, finishedLanes: p.Truncated["finishedLanes"],
	})
}

// resumeTextOpts 是重新渲染文字时的选项：level 见 actionResumePack.textLevel，omit 是整节不写的内部章节键，
// lanes 是此刻（可能已让位的）各路，aliases 是紧凑名册用的「项目 / 里程碑」别名表。
type resumeTextOpts struct {
	level         int
	omit          map[string]bool
	lanes         []resumeLaneView
	aliases       map[string][2]string
	continuations []resumeContinuation
	paged         bool
	goal          string
	finishedLanes int
}

// ensureMilestoneAliases 给绑定的「项目 / 里程碑」起别名 m1、m2……（按绑定里出现的先后，再补各路覆盖里出现的）。
// 生产里项目与里程碑编号都是 36 字符的长编号，每路每条项目管理应用判据覆盖、每行文字里的判据都写一遍就是几 KB；
// 别名表在包里只写一次，坐标可以完整还原。已经建过就不再动（JSON 与文字用的是同一张表）。
func ensureMilestoneAliases(p *actionResumePack) {
	if p.MilestoneAliases != nil {
		return
	}
	seen := map[[2]string]bool{}
	var pairs [][2]string
	add := func(project, milestone string) {
		k := [2]string{project, milestone}
		if project == "" && milestone == "" || seen[k] {
			return
		}
		seen[k] = true
		pairs = append(pairs, k)
	}
	for _, pr := range p.BindingView.Governance.Binding.Projects {
		for _, m := range pr.MilestoneIDs {
			add(pr.RobinProjectID, m)
		}
	}
	for _, l := range p.Lanes {
		for _, c := range l.Covers {
			add(c.ProjectID, c.MilestoneID)
		}
	}
	if len(pairs) == 0 {
		return
	}
	p.MilestoneAliases = make(map[string][2]string, len(pairs))
	for i, k := range pairs {
		p.MilestoneAliases[fmt.Sprintf("m%d", i+1)] = k
	}
}

func resumeAliasesForLanes(lanes []resumeLaneView, aliases map[string][2]string) map[string][2]string {
	used := make(map[string][2]string)
	for _, lane := range lanes {
		for _, c := range lane.Covers {
			pair := [2]string{c.ProjectID, c.MilestoneID}
			if alias := lane.aliases[pair]; alias != "" {
				used[alias] = boundedResumeAlias(alias, aliases[alias])
			}
		}
	}
	return used
}

func resumeJSONSize(value any) int {
	raw, _ := json.Marshal(value)
	return len(raw)
}

func boundedResumeAlias(alias string, pair [2]string) [2]string {
	// Include the JSON map key, colon and comma in the allowance for this alias.
	budget := resumeCoverMaxBytes - resumeJSONSize(alias) - len(`:["",""],`)
	projBytes, milestoneBytes := resumeJSONSize(pair[0])-2, resumeJSONSize(pair[1])-2
	if projBytes+milestoneBytes <= budget {
		return pair
	}
	projBudget := min(projBytes, max(budget/2, budget-milestoneBytes))
	return [2]string{boundResumeJSONString(pair[0], projBudget), boundResumeJSONString(pair[1], budget-projBudget)}
}

func boundResumeJSONString(value string, budget int) string {
	if resumeJSONSize(value)-2 <= budget {
		return value
	}
	const ellipsis = "…"
	if budget < len(ellipsis) {
		return ""
	}
	characters := []rune(value)
	cut := sort.Search(len(characters)+1, func(n int) bool {
		return resumeJSONSize(string(characters[:n])+ellipsis)-2 > budget
	})
	return string(characters[:cut-1]) + ellipsis
}

// aliasLookup 把别名表倒过来：[项目, 里程碑] → 别名。
func aliasLookup(aliases map[string][2]string) map[[2]string]string {
	if len(aliases) == 0 {
		return nil
	}
	out := make(map[[2]string]string, len(aliases))
	for alias, pair := range aliases {
		out[pair] = alias
	}
	return out
}

// yieldTextOnce：文字先压成紧凑形态，仍超过 4 KB 再按顺序整节不写。没有可推进的选项返回 false。
func yieldTextOnce(p *actionResumePack) bool {
	if p.renderText == nil {
		return false
	}
	if p.textLevel < 1 {
		p.rerenderText(1, p.textOmit)
		return true
	}
	if len(p.Text) <= 4<<10 {
		return false
	}
	for _, key := range resumeTextYield {
		if !p.textOmit[key] {
			omit := maps.Clone(p.textOmit)
			if omit == nil {
				omit = map[string]bool{}
			}
			omit[key] = true
			p.rerenderText(p.textLevel, omit)
			return true
		}
	}
	return false
}

// yieldTextMinimal：最后一档——名册一行一路（路编号 · 状态 · 会话编号），条件只写编号 / 版本 / 状态 / 进度。
func yieldTextMinimal(p *actionResumePack) bool {
	if p.renderText == nil || p.textLevel >= 2 {
		return false
	}
	ensureMilestoneAliases(p)
	p.rerenderText(2, p.textOmit)
	return true
}

// yieldResumeRules preserves every matching rule number when full text no longer
// fits. Only full-text items count as injections; a number is a prompt to read.
func yieldResumeRules(p *actionResumePack) bool {
	if p.renderText == nil || p.Rules == nil || len(p.Rules.Items) == 0 {
		return false
	}
	ids := make([]string, 0, len(p.Rules.Items))
	for _, item := range p.Rules.Items {
		ids = append(ids, fmt.Sprintf("#%d", item.Seq))
	}
	// The rendered overflow line already carries rules that did not fit the
	// token budget. Its number tokens must survive this separate byte budget.
	for _, line := range strings.Split(p.Rules.text, "\n") {
		if strings.HasPrefix(line, "- #") {
			continue
		}
		for _, word := range strings.Fields(line) {
			if strings.HasPrefix(word, "#") {
				if n, err := strconv.Atoi(strings.TrimPrefix(word, "#")); err == nil && n > 0 {
					ids = append(ids, word)
				}
			}
		}
	}
	p.Truncated["rules"] += len(p.Rules.Items)
	p.Rules.Items = []ruleRef{}
	p.Rules.text = "<!-- kite:rules -->\n" + agenttext.T(agenttext.ZH, "rules.block.host_heading", nil) + "\n" +
		agenttext.T(agenttext.ZH, "rules.block.overflow", agenttext.P{"ids": strings.Join(ids, " ")}) + "\n<!-- /kite:rules -->"
	p.Rules.Tokens = tokcount.Estimate(p.Rules.text)
	p.rerenderText(p.textLevel, p.textOmit)
	return true
}

// yieldLaneDetailAndText：各路让位一步之后，文字里的名册跟着 JSON 一起让位，不再锁在装箱前的快照上。
func yieldLaneDetailAndText(p *actionResumePack, step *int) bool {
	if !yieldLaneDetail(p, step) {
		return false
	}
	if p.renderText != nil && p.textLevel >= 1 {
		p.rerenderText(p.textLevel, p.textOmit)
	}
	return true
}

// yieldResumePackOnce 按让位顺序做一步；没有可让的了返回 false。
func yieldResumePackOnce(p *actionResumePack, laneStep *int) bool {
	trim := func(name string, n int, drop func()) bool {
		if n == 0 {
			return false
		}
		drop()
		p.Truncated[name]++
		return true
	}
	switch {
	case len(p.Digest.Text) > 0:
		p.Digest.Text = ""
		p.Truncated["digest"]++
	case len(p.Goal) > 1024:
		p.Goal = clampUTF8(p.Goal, 1024)
		p.GoalTruncated = true
	case yieldTextOnce(p):
	case len(p.LastHandoff) > 512:
		p.LastHandoff = clampUTF8(p.LastHandoff, 512)
	case trim("finalized", len(p.Finalized), func() { p.Finalized = p.Finalized[:len(p.Finalized)-1] }):
	case yieldLogTail(p, 0):
	case trim("todoReplies", len(p.TodoReplies), func() { p.TodoReplies = p.TodoReplies[1:] }):
	case trim("whileAway", len(p.WhileAwayUpdate), func() { p.WhileAwayUpdate = p.WhileAwayUpdate[1:] }):
	case trim("refs", len(p.Refs), func() { p.Refs = p.Refs[:len(p.Refs)-1] }):
	case trim("files", len(p.Files), func() { p.Files = p.Files[:len(p.Files)-1] }):
	case yieldCriteriaDetail(p):
	case yieldLaneDetailAndText(p, laneStep):
	case trim("pullRequests", len(p.PullRequests), func() { p.PullRequests = p.PullRequests[:len(p.PullRequests)-1] }):
	case compactMilestoneProgress(p):
	case trim("intakes", len(p.Intakes), func() { p.Intakes = p.Intakes[:len(p.Intakes)-1] }):
	case trim("submissions", len(p.Submissions), func() { p.Submissions = p.Submissions[:len(p.Submissions)-1] }):
	case yieldLogTail(p, 1):
	case compactBindingView(p):
	case tightenCriteriaTitles(p, resumeCriterionTitleRunesTight):
	case yieldResumeRules(p):
	case yieldTextMinimal(p):
	case tightenCriteriaTitles(p, resumeCriterionTitleRunesLeast):
	case yieldLogTail(p, 2):
	case trim("unassigned", len(p.Unassigned), func() { p.Unassigned = p.Unassigned[:len(p.Unassigned)-1] }):
	case trim("pendingProposals", len(p.PendingProposals), func() { p.PendingProposals = p.PendingProposals[:len(p.PendingProposals)-1] }):
	case dropMilestoneProgressRow(p):
	case collapseFinishedLanes(p):
	case dropFinishedLaneKeys(p):
	default:
		return false
	}
	return true
}

// yieldCriteriaDetail：条件的详情、备注、证据，以及绑定判据的证据引用，先于任何整条内容让位；
// 标题与转交原因截短但不清空。只有内容真的变了才算一次让位并计数——已经是紧凑形态时返回 false。
func yieldCriteriaDetail(p *actionResumePack) bool {
	touched, bound := 0, 0
	if len(p.Criteria) > 0 {
		cs := slices.Clone(p.Criteria)
		for i := range cs {
			c := &cs[i]
			did := c.Detail != "" || c.Note != "" || len(c.Evidence) > 0
			c.Detail, c.Note, c.Evidence = "", "", nil
			if t := clampRunes(c.Title, resumeCriterionTitleRunes); t != c.Title {
				c.Title, did = t, true
			}
			if c.Handoff != nil {
				if r := clampRunes(c.Handoff.Reason, resumeCriterionReasonRunes); r != c.Handoff.Reason {
					h := *c.Handoff
					h.Reason, c.Handoff, did = r, &h, true
				}
			}
			if did {
				touched++
			}
		}
		if touched > 0 {
			p.Criteria = cs
		}
	}
	if len(p.BindingView.Criteria) > 0 {
		cs := slices.Clone(p.BindingView.Criteria)
		for i := range cs {
			c := &cs[i]
			did := c.EvidenceRef != "" || len(c.EvidenceRefs) > 0
			c.EvidenceRef, c.EvidenceRefs = "", nil
			if t := clampRunes(c.Text, resumeCriterionTitleRunes); t != c.Text {
				c.Text, did = t, true
			}
			if did {
				bound++
			}
		}
		if bound > 0 {
			p.BindingView.Criteria = cs
		}
	}
	if touched > 0 {
		p.Truncated["criteriaDetail"] += touched
	}
	if bound > 0 {
		p.Truncated["bindingCriteriaDetail"] += bound
	}
	return touched+bound > 0
}

// tightenCriteriaTitles：整条内容都让完之后，条件标题压到 runes 个字、去掉最后修改者。编号、版本、状态、进度不动。
func tightenCriteriaTitles(p *actionResumePack, runes int) bool {
	touched, meta, bound := 0, 0, 0
	if len(p.Criteria) > 0 {
		cs := slices.Clone(p.Criteria)
		for i := range cs {
			if t := clampRunes(cs[i].Title, runes); t != cs[i].Title {
				cs[i].Title = t
				touched++
			}
			// 最后修改者只用来在文字里标「用户改过」，文字按装箱前的事实渲染，JSON 里这一项可以让位。
			if cs[i].UpdatedByKind != "" {
				cs[i].UpdatedByKind = ""
				meta++
			}
		}
		if touched+meta > 0 {
			p.Criteria = cs
		}
	}
	if len(p.BindingView.Criteria) > 0 {
		cs := slices.Clone(p.BindingView.Criteria)
		for i := range cs {
			if t := clampRunes(cs[i].Text, runes); t != cs[i].Text {
				cs[i].Text = t
				bound++
			}
		}
		if bound > 0 {
			p.BindingView.Criteria = cs
		}
	}
	if touched > 0 {
		p.Truncated["criteriaTitle"] += touched
	}
	if meta > 0 {
		p.Truncated["criteriaMeta"] += meta
	}
	if bound > 0 {
		p.Truncated["bindingCriteriaTitle"] += bound
	}
	return touched+meta+bound > 0
}

// yieldLaneDetail：各路里的可选明细逐档让位。各路的最小名册（laneKey、状态、会话编号、覆盖、报告路径）保留，整路不删。
// 档位：交付留最近 6 条 → 最近进展 → 历任会话与承载细节 → 交付留 3 / 1 / 0 条 → 最小名册之外的其余可选字段。
// 让掉的交付计入各路的 deliverablesMore 与 truncated。
func yieldLaneDetail(p *actionResumePack, step *int) bool {
	if len(p.Lanes) == 0 {
		return false
	}
	// 装箱前的路列表与调用方的快照共用底层数组，先复制再改。
	if *step == 0 {
		p.Lanes = slices.Clone(p.Lanes)
	}
	stages := [...]func() bool{
		func() bool { return cutLaneDeliverables(p, 6) },
		func() bool { return cutLaneNotice(p) },
		func() bool { return cutLaneExtras(p) },
		func() bool { return cutLaneDeliverables(p, 3) },
		func() bool { return cutLaneDeliverables(p, 1) },
		func() bool { return cutLaneDeliverables(p, 0) },
		func() bool { return cutLaneToMinimal(p) },
	}
	for *step < len(stages) {
		cut := stages[*step]
		*step++
		if cut() {
			return true
		}
	}
	return false
}

func cutLaneDeliverables(p *actionResumePack, keep int) bool {
	removed := 0
	for i := range p.Lanes {
		l := &p.Lanes[i]
		if len(l.Deliverables) <= keep {
			continue
		}
		cut := len(l.Deliverables) - keep
		l.Deliverables = slices.Clone(l.Deliverables[cut:])
		if keep == 0 {
			l.Deliverables = nil
		}
		l.DeliverablesMore += cut
		removed += cut
	}
	if removed > 0 {
		p.Truncated["laneDeliverables"] += removed
	}
	return removed > 0
}

// withSession 复制一路的会话对象后再改，调用方快照里的会话不受影响。
func withSession(l *resumeLaneView, edit func(s *resumeSessionView)) {
	s := *l.Session
	edit(&s)
	l.Session = &s
}

// cutLaneNotice：各路会话的最近进展（文字里有一份）。
func cutLaneNotice(p *actionResumePack) bool {
	n := 0
	for i := range p.Lanes {
		if l := &p.Lanes[i]; l.Session != nil && l.Session.LastNotice != "" {
			withSession(l, func(s *resumeSessionView) { s.LastNotice = "" })
			n++
		}
	}
	if n > 0 {
		p.Truncated["laneNotice"] += n
	}
	return n > 0
}

func cutLaneExtras(p *actionResumePack) bool {
	history, detail := 0, 0
	for i := range p.Lanes {
		l := &p.Lanes[i]
		if len(l.History) > 0 {
			history += len(l.History)
			l.History = nil
		}
		// 承载（含平铺的 agent / model / effort 别名）、简报版本、类型与标签：路的身份和状态不依赖它们。
		if l.Carrier != nil || l.Brief != nil || l.Kind != "" || len(l.Tags) > 0 || l.actionLaneWire.Agent != "" || l.actionLaneWire.Model != "" || l.actionLaneWire.Effort != "" {
			detail++
			l.Carrier, l.Brief, l.Kind, l.Tags = nil, nil, "", nil
			l.actionLaneWire.Agent, l.actionLaneWire.Model, l.actionLaneWire.Effort = "", "", ""
		}
	}
	if history > 0 {
		p.Truncated["laneHistory"] += history
	}
	if detail > 0 {
		p.Truncated["laneDetail"] += detail
	}
	return history+detail > 0
}

// cutLaneToMinimal：各路改用续接的紧凑投影——laneKey、状态、会话（编号与状态）、覆盖（完整）、报告路径。
// 标题、更新时间、返工次数、声明状态与派生状态、简报路径、依赖、复审记录、会话所在电脑与智能体名、
// 顶层重复的会话编号别名，全部让位；路本身、它的会话与覆盖关系一路不少。
func cutLaneToMinimal(p *actionResumePack) bool {
	n := 0
	ensureMilestoneAliases(p)
	byPair := aliasLookup(p.MilestoneAliases)
	for i := range p.Lanes {
		l := &p.Lanes[i]
		if l.compact {
			continue
		}
		n++
		l.compact, l.aliases = true, byPair
		l.compactCovers = groupLaneCovers(l.Covers, byPair)
		if l.Session != nil {
			withSession(l, func(s *resumeSessionView) { s.Machine, s.Agent, s.LastNotice = "", "", "" })
		}
	}
	if n > 0 {
		p.Truncated["laneOptional"] += n
	}
	return n > 0
}

// compactMilestoneProgress：绑定里程碑的明细让位，但每个里程碑的进度行保留。
// 一行 = 项目 / 里程碑编号、已达成数 / 总数、已转交数（以及读不到时的错误码）；名称、状态、
// 未达成判据清单这些明细压掉。整条里程碑不删——删掉后接手者连绑定了哪几段、各自达成多少都不知道；
// 完整判据用 resumeMilestonesFullRead 指的工具和参数读。已经压过就返回 false，保证装箱可终止。
func compactMilestoneProgress(p *actionResumePack) bool {
	if len(p.Milestones) == 0 || p.MilestonesStatus == "unavailable" {
		return false
	}
	touched := 0
	ms := slices.Clone(p.Milestones)
	for i := range ms {
		m := &ms[i]
		did := m.Name != "" || m.Status != "" || len(m.Unmet) > 0 || m.UnmetMore != 0
		m.Name, m.Status, m.Unmet, m.UnmetMore = "", "", nil, 0
		if did {
			touched++
		}
	}
	if touched == 0 {
		return false
	}
	if p.Truncated == nil {
		p.Truncated = map[string]int{}
	}
	p.Milestones = ms
	p.MilestonesStatus = "truncated"
	p.MilestonesFullRead = resumeMilestonesFullRead
	p.Truncated["milestoneDetails"] += touched
	return true
}

// compactBindingView：绑定判据的紧凑形态。判据编号 robin:<项目>:<里程碑>:<编号> 已含项目与里程碑，
// 单条里不再重复写；治理里的判据引用清单与已列出的判据完全重复，也不再写。
// 判据逐条还在（编号、状态、是否达成、转交、正文截短），只是少了重复的坐标。
// 判据暂不可读（读不到项目管理应用）时没有可对照的判据列表，引用清单照留。
func compactBindingView(p *actionResumePack) bool {
	v := &p.BindingView
	touched, refs := 0, 0
	if len(v.Criteria) > 0 {
		cs := slices.Clone(v.Criteria)
		for i := range cs {
			c := &cs[i]
			if c.ProjectID != "" || c.MilestoneID != "" {
				c.ProjectID, c.MilestoneID = "", ""
				touched++
			}
		}
		if touched > 0 {
			v.Criteria = cs
		}
	}
	if len(v.Governance.CriterionRefs) > 0 && v.CriteriaStatus != "unavailable" {
		listed := map[string]bool{}
		for _, c := range v.Criteria {
			listed[c.ID] = true
		}
		covered := true
		for _, r := range v.Governance.CriterionRefs {
			if !listed[r.ID()] {
				covered = false
				break
			}
		}
		if covered {
			refs = len(v.Governance.CriterionRefs)
			v.Governance.CriterionRefs = []ActionCriterionRef{}
		}
	}
	if touched > 0 {
		p.Truncated["bindingCriteriaCoords"] += touched
	}
	if refs > 0 {
		p.Truncated["bindingRefs"] += refs
	}
	return touched+refs > 0
}

// dropMilestoneProgressRow 是装箱的最后一档：别的全部让完仍装不下时，逐条让出里程碑进度行，
// 而不是让整个续接包失败——续接包失败会阻断行动接手。
// 让出的条数计入 truncated.milestones，milestonesFullRead 写明完整判据的读法。
func dropMilestoneProgressRow(p *actionResumePack) bool {
	if len(p.Milestones) == 0 {
		return false
	}
	p.Milestones = p.Milestones[:len(p.Milestones)-1]
	if p.MilestonesStatus != "unavailable" {
		p.MilestonesStatus = "truncated"
	}
	p.MilestonesFullRead = resumeMilestonesFullRead
	p.Truncated["milestones"]++
	return true
}

// laneFinished：这一路已经收尾——完成、放弃，或已交付且对话已经不在跑。接手的主持不需要它的会话与覆盖才能往下推。
func laneFinished(l resumeLaneView) bool {
	switch l.DeclaredStatus {
	case laneStatusDone, laneStatusDropped:
		return true
	case laneStatusDelivered:
		return l.Session == nil || (l.Session.State != "running" && l.Session.State != "waiting")
	}
	return false
}

var resumeFinishedLanesNote = qualifyKiteText("\n（篇幅所限，已收尾的 %d 路只列路编号，见字段 finishedLanes；它们的会话、覆盖与报告用 get_action 读。）\n")

// collapseFinishedLanes：别的都让完仍装不下时，已收尾的路整体收成路编号；没收尾的路原样保留。
func collapseFinishedLanes(p *actionResumePack) bool {
	if len(p.FinishedLanes) > 0 || p.Truncated["finishedLanes"] > 0 {
		return false
	}
	keep := make([]resumeLaneView, 0, len(p.Lanes))
	var finished []string
	for _, l := range p.Lanes {
		if laneFinished(l) {
			finished = append(finished, l.LaneKey)
			continue
		}
		keep = append(keep, l)
	}
	if len(finished) == 0 {
		return false
	}
	p.Lanes, p.FinishedLanes = keep, finished
	p.Truncated["finishedLanes"] = len(finished)
	if p.renderText != nil {
		p.rerenderText(p.textLevel, p.textOmit)
	}
	return true
}

// dropFinishedLaneKeys：已收尾的路连编号也装不下时只留条数（truncated.finishedLanes），文字里的说明照旧指向 get_action。
func dropFinishedLaneKeys(p *actionResumePack) bool {
	if len(p.FinishedLanes) == 0 {
		return false
	}
	p.FinishedLanes = nil
	return true
}
