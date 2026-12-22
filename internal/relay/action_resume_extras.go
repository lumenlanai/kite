package relay

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_resume_extras.go —— 续接包里「跨项目判据进度」与「未合入的 PR」两节。
//
// 两节都是读时现场取，不落库：判据的事实在项目管理应用，PR 的事实在 GitHub，续接包只把它们摆到一处。
// 读不到时如实写「读不到」，绝不当成「没有」或「已合入」。

const (
	resumePRMax        = 20
	resumePRReadBudget = 3 * time.Second
	// 每个里程碑最多列出几条没达成的判据；超出的只给个数。
	resumeUnmetPerMilestone = 8
)

var resumePRURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9-]+/[A-Za-z0-9._-]+)/pull/([0-9]+)(?:[/?#].*)?$`)

// resumeUnmetCriterion 是一个里程碑里还没达成的判据。
type resumeUnmetCriterion struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// resumeMilestoneView 是一个绑定里程碑的判据进度：总数、已达成、已转交、没达成的哪几条。
type resumeMilestoneView struct {
	ProjectID   string                 `json:"projectId"`
	MilestoneID string                 `json:"milestoneId"`
	Name        string                 `json:"name,omitempty"`
	Status      string                 `json:"status,omitempty"` // 项目管理应用里程碑状态：planned / active / closed / abandoned
	Total       int                    `json:"total"`
	Met         int                    `json:"met"`
	HandedOff   int                    `json:"handedOff"`
	Unmet       []resumeUnmetCriterion `json:"unmet,omitempty"`
	UnmetMore   int                    `json:"unmetMore,omitempty"`
	// ErrorCode 非空 = 这个里程碑读不到（如 milestone_not_found），其余数字不可信。
	ErrorCode string `json:"errorCode,omitempty"`
}

// resumePR 是一条还没合入的 PR（或读不到状态的 PR）。
type resumePR struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	URL     string `json:"url"`
	LaneKey string `json:"laneKey,omitempty"`
	// State：open / draft / closed（关闭但没合）/ unreadable（读不到，Reason 说明）。已合入的不列，只计数。
	State  string `json:"state"`
	Base   string `json:"base,omitempty"`
	Title  string `json:"title,omitempty"`
	Reason string `json:"reason,omitempty"` // unreadable 时：not_configured / unavailable / not_found
}

// resumePRFact 是 GitHub 上一条 PR 此刻的状态。
type resumePRFact struct {
	State  string // open / closed
	Merged bool
	Draft  bool
	Base   string
	Title  string
}

// resumePRReader 按账号读取一条 PR。
type resumePRReader func(ctx context.Context, owner, repo string, number int) (resumePRFact, error)

var (
	errPRNotConfigured = errors.New("pr_not_configured")
	errPRUnavailable   = errors.New("pr_unavailable")
	errPRNotFound      = errors.New("pr_not_found")
)

// resumeMilestones 汇总行动绑定的每个里程碑的判据进度。第二个返回值是整体可读性：
// 项目管理应用暂不可读时整节标 unavailable，进度未知，不当成零条或全达成；行动没有绑定、也没有判据引用时标 unbound。
func resumeMilestones(view actionBindingView) ([]resumeMilestoneView, string) {
	out := []resumeMilestoneView{}
	// 与读取项目管理应用用的是同一个范围（绑定加判据引用）：只经判据引用关联的里程碑也要输出。
	b := referenceReadScope(view.Governance.Binding, view.Governance.CriterionRefs)
	if len(b.Projects) == 0 {
		return out, "unbound"
	}
	if view.CriteriaStatus != "available" {
		return out, "unavailable"
	}
	ms := view.milestones
	byKey := map[string]ext.ProjectMilestone{}
	for _, m := range ms {
		byKey[m.ProjectID+"\x00"+m.ID] = m
	}
	for _, p := range b.Projects {
		for _, id := range p.MilestoneIDs {
			m, ok := byKey[p.RobinProjectID+"\x00"+id]
			v := resumeMilestoneView{ProjectID: p.RobinProjectID, MilestoneID: id}
			if !ok {
				v.ErrorCode = "milestone_not_found"
				out = append(out, v)
				continue
			}
			v.Name, v.Status, v.Total = m.Name, m.Status, len(m.Criteria)
			for _, c := range m.Criteria {
				switch {
				case c.Met:
					v.Met++
				case criterionHandedOff(c.Handoff):
					v.HandedOff++
				case len(v.Unmet) < resumeUnmetPerMilestone:
					v.Unmet = append(v.Unmet, resumeUnmetCriterion{Code: c.Code, Text: textx.TruncRunes(strings.Join(strings.Fields(c.Text), " "), 80)})
				default:
					v.UnmetMore++
				}
			}
			out = append(out, v)
		}
	}
	return out, "available"
}

// githubReadableRepos 是 owner 允许服务端只读令牌触达的仓库：只认账号可读的仓库，
// 工具里随手给的任何 URL 都不能扩大它。
func (a *App) githubReadableRepos(ctx context.Context, owner string) (map[string]bool, error) {
	if a.accountReadableRepos == nil {
		return map[string]bool{}, nil
	}
	return a.accountReadableRepos(ctx, owner)
}

type resumePRSource struct {
	repo, laneKey, url string
	number             int
	at                 time.Time // 这条 PR 最近一次被某路交付的时间：超出读取上限时按它取最新的
}

// collectResumePRs 从各路交付里取出 PR 链接：同一个 PR 只算一次（取最近一次交付的时间与所属路），
// 结果按交付时间从旧到新排，超过读取上限时取最后（最新）的那些。
func collectResumePRs(lanes []resumeLaneView) []resumePRSource {
	var out []resumePRSource
	index := map[string]int{}
	for _, l := range lanes {
		for _, d := range l.Deliverables {
			if d.Type != "pr" {
				continue
			}
			m := resumePRURL.FindStringSubmatch(strings.TrimSpace(d.Value))
			if m == nil {
				continue
			}
			n, err := strconv.Atoi(m[2])
			if err != nil {
				continue
			}
			src := resumePRSource{repo: m[1], number: n, laneKey: l.LaneKey, at: d.At, url: "https://github.com/" + m[1] + "/pull/" + m[2]}
			if i, ok := index[m[1]+"#"+m[2]]; ok {
				if d.At.After(out[i].at) {
					out[i] = src
				}
				continue
			}
			index[m[1]+"#"+m[2]] = len(out)
			out = append(out, src)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.Before(out[j].at) })
	return out
}

// resumePullRequests 读各路交付里 PR 的 GitHub 状态：返回还没合入的（含读不到的）与已合入的个数。
// 超过 resumePRMax 的 PR 不读，计入第三个返回值，让接手者知道还有没看的。
func (a *App) resumePullRequests(ctx context.Context, t AgentTask, lanes []resumeLaneView) (open []resumePR, merged, skipped int) {
	open = []resumePR{}
	srcs := collectResumePRs(lanes)
	if len(srcs) == 0 {
		return open, 0, 0
	}
	if len(srcs) > resumePRMax {
		skipped = len(srcs) - resumePRMax
		srcs = srcs[len(srcs)-resumePRMax:] // 越靠后的越新
	}
	declared := map[string]bool{}
	for _, lane := range lanes {
		if lane.Contract != nil && lane.Contract.Git != nil {
			declared[strings.ToLower(lane.Contract.Git.Repo)] = true
		}
	}
	allowed, allowErr := a.githubReadableRepos(ctx, t.Owner)
	ctx, cancel := context.WithTimeout(ctx, resumePRReadBudget)
	defer cancel()

	type result struct {
		fact resumePRFact
		err  error
	}
	results := make([]result, len(srcs))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, s := range srcs {
		if allowErr != nil { // 查登记名单失败：不知道登记没登记，不能说「没登记」
			results[i].err = errPRUnavailable
			continue
		}
		wg.Add(1)
		go func(i int, s resumePRSource) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			access, err := a.laneRepoAccess(ctx, s.repo, allowed[s.repo], declared[strings.ToLower(s.repo)])
			if err != nil {
				results[i].err = errPRUnavailable
				return
			}
			read, owner := a.resumePRReader, t.Owner
			switch access {
			case laneRepositoryDenied:
				results[i].err = errPRNotConfigured
				return
			case laneRepositoryPublic:
				// Read public PRs live so a visibility change also stops cached PR results.
				read, owner = a.actionGitHubPublic.githubPRFact, ""
			}
			if read == nil {
				results[i].err = errPRUnavailable
				return
			}
			results[i].fact, results[i].err = read(ctx, owner, s.repo, s.number)
		}(i, s)
	}
	wg.Wait()
	for i, s := range srcs {
		r := results[i]
		pr := resumePR{Repo: s.repo, Number: s.number, URL: s.url, LaneKey: s.laneKey}
		switch {
		case r.err != nil:
			pr.State = "unreadable"
			switch {
			case errors.Is(r.err, errPRNotConfigured):
				pr.Reason = "not_configured"
			case errors.Is(r.err, errPRNotFound):
				pr.Reason = "not_found"
			default:
				pr.Reason = "unavailable"
			}
		case r.fact.Merged:
			merged++
			continue
		case r.fact.State == "closed":
			pr.State = "closed"
		case r.fact.Draft:
			pr.State = "draft"
		default:
			pr.State = "open"
		}
		pr.Base, pr.Title = r.fact.Base, textx.TruncRunes(r.fact.Title, 80)
		open = append(open, pr)
	}
	sort.SliceStable(open, func(i, j int) bool { return open[i].State == "unreadable" && open[j].State != "unreadable" })
	return open, merged, skipped
}

func resumePRStateLabel(state, reason string) string {
	switch state {
	case "open":
		return "待合入"
	case "draft":
		return "草稿"
	case "closed":
		return "已关闭，没合入"
	}
	switch reason {
	case "not_configured":
		return agenttext.T(agenttext.ZH, "resume.pr.not_configured", nil)
	case "not_found":
		return "读不到（PR 不存在或无权查看）"
	}
	return "读不到（GitHub 暂时读不了，稍后再读）"
}

// resumeMilestonesSection / resumePRSection 把两节写成给智能体看的文字。
func resumeMilestonesSection(p actionResumePack, o sessiontools.TextOverlay) *packSection {
	title := agenttext.T(agenttext.ZH, "runtime.resume.milestones_title", agenttext.P{
		"source": o.Unit("eco.rt.resume.milestones_source", nil),
	})
	sec := &packSection{lines: []string{title}, maxBytes: resumePackBindingsBytes}
	if p.MilestonesStatus == "unavailable" {
		sec.lines = append(sec.lines, "- "+o.Unit("eco.rt.resume.milestones_unavailable", nil)+"\n")
		return sec
	}
	if len(p.Milestones) == 0 {
		return nil
	}
	for _, m := range p.Milestones {
		if m.ErrorCode != "" {
			sec.lines = append(sec.lines, fmt.Sprintf("- %s/%s · 读不到（%s）\n", oneLine(m.ProjectID), oneLine(m.MilestoneID), oneLine(m.ErrorCode)))
			continue
		}
		line := fmt.Sprintf("- %s/%s · %s · %s · 已达成 %d/%d", oneLine(m.ProjectID), oneLine(m.MilestoneID), orDash(oneLine(m.Name)), orDash(oneLine(m.Status)), m.Met, m.Total)
		if m.HandedOff > 0 {
			line += fmt.Sprintf("，已转交 %d", m.HandedOff)
		}
		sec.lines = append(sec.lines, line+"\n")
		for _, u := range m.Unmet {
			sec.lines = append(sec.lines, fmt.Sprintf("  未达成 %s：%s\n", oneLine(u.Code), oneLine(u.Text)))
		}
		if m.UnmetMore > 0 {
			sec.lines = append(sec.lines, fmt.Sprintf("  …另有 %d 条未达成\n", m.UnmetMore))
		}
	}
	return sec
}

func resumePRSection(p actionResumePack) *packSection {
	if len(p.PullRequests) == 0 && p.MergedPullRequests == 0 && p.SkippedPullRequests == 0 {
		return nil
	}
	sec := &packSection{lines: []string{"\n## 未合入的 PR（各个成员交付里的 PR，状态读自 GitHub）\n"}, maxBytes: resumePackPRBytes}
	for _, pr := range p.PullRequests {
		line := fmt.Sprintf("- %s#%d · %s", oneLine(pr.Repo), pr.Number, resumePRStateLabel(pr.State, pr.Reason))
		if pr.Base != "" {
			line += " → " + oneLine(pr.Base)
		}
		if pr.LaneKey != "" {
			line += " · 路 " + oneLine(pr.LaneKey)
		}
		if pr.Title != "" {
			line += " · " + oneLine(pr.Title)
		}
		sec.lines = append(sec.lines, line+"\n")
	}
	// 结论句只在「全都读到了、而且全都已合入」时才能写：读不到的、没读取的状态未知，单列计数并说明，不能混进「已合入」。
	unreadable := 0
	for _, pr := range p.PullRequests {
		if pr.State == "unreadable" {
			unreadable++
		}
	}
	if len(p.PullRequests) == 0 && p.SkippedPullRequests == 0 {
		sec.lines = append(sec.lines, fmt.Sprintf("- 各个成员交付的 PR 都已合入（共 %d 个，状态都已读到）\n", p.MergedPullRequests))
		return sec
	}
	if p.MergedPullRequests > 0 {
		sec.lines = append(sec.lines, fmt.Sprintf("- 已读到状态并已合入：%d 个\n", p.MergedPullRequests))
	}
	if unreadable > 0 {
		sec.lines = append(sec.lines, fmt.Sprintf("- 读不到状态：%d 个（上面逐条写了原因；状态未知，不能当成已合入）\n", unreadable))
	}
	if p.SkippedPullRequests > 0 {
		sec.lines = append(sec.lines, fmt.Sprintf("- 另有 %d 个较早的 PR 没有读取（状态未知，不能当成已合入），需要时到各个成员报告里查\n", p.SkippedPullRequests))
	}
	return sec
}

// resumeLaneDelivered 是名册里一路的「交付」一行：PR 缩成 repo#n，文件只留路径，去重并限量。
func resumeLaneDelivered(ds []LaneDeliverable, reportDoc string, maxShown int) string {
	seen := map[string]bool{}
	var parts []string
	for _, d := range ds {
		var label string
		switch d.Type {
		case "pr":
			if m := resumePRURL.FindStringSubmatch(strings.TrimSpace(d.Value)); m != nil {
				label = "PR " + m[1] + "#" + m[2]
			} else {
				label = "PR " + oneLine(d.Value)
			}
		case "file":
			label = oneLine(strings.SplitN(d.Value, "@", 2)[0])
			if label == reportDoc {
				continue
			}
		default:
			continue
		}
		if !seen[label] {
			seen[label] = true
			parts = append(parts, label)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	more := ""
	if len(parts) > maxShown {
		more = fmt.Sprintf(" 等 %d 项", len(parts))
		parts = parts[:maxShown]
	}
	return "  交付：" + strings.Join(parts, "、") + more + "\n"
}

// resumeLaneDeliverableCap：续接包里每路最多带几条交付。每次重交报告都会把同一批 PR 再记一遍，
// 按（类型 + 去掉 @版本 的值）去重后再封顶，超出的只留个数；全部交付以各路报告为准。
const resumeLaneDeliverableCap = 12

func dedupeResumeDeliverables(ds []LaneDeliverable) (kept []LaneDeliverable, more int) {
	seen := map[string]bool{}
	for _, d := range ds {
		key := d.Type + "\x00" + strings.SplitN(d.Value, "@", 2)[0]
		if seen[key] {
			continue
		}
		seen[key] = true
		if len(kept) >= resumeLaneDeliverableCap {
			more++
			continue
		}
		kept = append(kept, d)
	}
	return kept, more
}
