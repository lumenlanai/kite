package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/lumenlanai/kite/internal/usageprice"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

type retroMemberFacts struct {
	usageCost
	UnpricedModels []string `json:"unpricedModels,omitempty"`
	taskMemberView
	Vendor              string                 `json:"vendor"`
	CarrierStatus       string                 `json:"carrierStatus"`
	Carriers            []actionCarrierFact    `json:"carriers"`
	UsageStatus         string                 `json:"usageStatus"`
	Usage               *wire.Usage            `json:"usage"`
	UsageAsOf           *time.Time             `json:"usageAsOf,omitempty"`
	EstimatedUSD        *float64               `json:"estimatedUsd"`
	Models              []wire.UsageModelTotal `json:"models,omitempty"`
	PriceEstimate       *usageprice.Estimate   `json:"priceEstimate,omitempty"`
	ReportedStartEvents int                    `json:"reportedStartEvents"`
	ReportedResumes     *int                   `json:"reportedResumes"`
	ResumeStatus        string                 `json:"resumeStatus"`
	ResumeUnreported    int                    `json:"resumeUnreported"`
}
type retroLaneFacts struct {
	SessionIDs      []string          `json:"sessionIds"`
	SessionCount    int               `json:"sessionCount"`
	ReportedResumes *int              `json:"reportedResumes"`
	ResumeStatus    string            `json:"resumeStatus"`
	LaneKey         string            `json:"laneKey"`
	ReworkRounds    int               `json:"reworkRounds"`
	BriefPath       string            `json:"briefPath"`
	BriefVersions   int               `json:"briefVersions"`
	ReportPath      string            `json:"reportPath"`
	ReportVersions  int               `json:"reportVersions"`
	Deliverables    []LaneDeliverable `json:"deliverables"`
	Reviews         []LaneReview      `json:"reviews"`
}
type retroDecisionFacts struct {
	ID         string     `json:"id"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"createdAt"`
	ResolvedAt *time.Time `json:"resolvedAt"`
	WaitMS     *int64     `json:"waitMs"`
}
type actionRetroFacts struct {
	usageCost
	UnpricedModels       []string               `json:"unpricedModels,omitempty"`
	Rules                *retroRuleFacts        `json:"rules"`
	ToolFailures         []retroToolFailure     `json:"toolFailures"`
	ToolFailuresStatus   string                 `json:"toolFailuresStatus"`
	ActionID             string                 `json:"actionId"`
	Codename             string                 `json:"codename"`
	CreatedAt            time.Time              `json:"createdAt"`
	EndedAt              *time.Time             `json:"endedAt"`
	SessionCount         int                    `json:"sessionCount"`
	MemberCount          int                    `json:"memberCount"`
	Members              []retroMemberFacts     `json:"members"`
	Lanes                []retroLaneFacts       `json:"lanes"`
	Files                []ActionDoc            `json:"files"`
	Decisions            []retroDecisionFacts   `json:"decisions"`
	DecisionsTruncated   bool                   `json:"decisionsTruncated"`
	UsageStatus          string                 `json:"usageStatus"`
	Usage                *wire.Usage            `json:"usage"`
	EstimatedUSD         *float64               `json:"estimatedUsd"`
	Models               []wire.UsageModelTotal `json:"models,omitempty"`
	PriceEstimate        *usageprice.Estimate   `json:"priceEstimate,omitempty"`
	NativeFacts          []actionUsageFact      `json:"nativeFacts"`
	NativeFactsCount     int                    `json:"nativeFactsCount"`
	NativeFactsTruncated bool                   `json:"nativeFactsTruncated"`
	LaneCount            int                    `json:"laneCount"`
	CI                   []retroCIFacts         `json:"ci"`
	Notes                []string               `json:"notes"`
}

func addNativeTokens(to *wire.Usage, from wire.Usage) {
	to.InputTokens += from.InputTokens
	to.OutputTokens += from.OutputTokens
	to.CacheReadTokens += from.CacheReadTokens
	to.CacheCreationTokens += from.CacheCreationTokens
	to.ReasoningTokens += from.ReasoningTokens
}

// addModelTotals 按模型名合并（金额只在两边都有时相加，缺失不当零）。
func addModelTotals(to []wire.UsageModelTotal, from []wire.UsageModelTotal) []wire.UsageModelTotal {
	for _, m := range from {
		i := slices.IndexFunc(to, func(x wire.UsageModelTotal) bool { return x.Model == m.Model })
		if i < 0 {
			to = append(to, m)
			if m.CLIUSD != nil {
				v := *m.CLIUSD
				to[len(to)-1].CLIUSD = &v
			}
			continue
		}
		x := &to[i]
		x.Tokens.Input += m.Tokens.Input
		x.Tokens.Output += m.Tokens.Output
		x.Tokens.CacheRead += m.Tokens.CacheRead
		x.Tokens.CacheWrite += m.Tokens.CacheWrite
		x.Reasoning += m.Reasoning
		x.Calls += m.Calls
		x.Turns += m.Turns
		if m.CLIUSD != nil {
			x.CLIUSD = addUSD(x.CLIUSD, *m.CLIUSD)
		}
	}
	sort.Slice(to, func(i, j int) bool { return to[i].Model < to[j].Model })
	return to
}

func (a *App) getActionRetroFacts(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p dossierTarget
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p)
	if err != nil {
		return nil, err
	}
	if sid := callerSessionOf(c); sid != "" && sid != t.MainSessionID {
		return nil, errors.New("not_action_host")
	}
	if err = a.checkTaskEndMachines(ctx, c, t.ID); err != nil {
		return nil, err
	}
	out, err := a.buildActionRetroFacts(ctx, t)
	if err != nil {
		return nil, err
	}
	out.Rules, err = a.actionRetroRules(ctx, t)
	if err != nil {
		return nil, err
	}
	if hasScope(c.Scopes, "release.read") {
		lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
		if err != nil {
			return nil, err
		}
		out.CI, err = a.actionRetroCI(ctx, t, lanes)
		if err != nil {
			return nil, err
		}
	} else {
		out.Notes = append(out.Notes, "CI 未读取：当前凭据没有 release.read。")
	}
	return out, nil
}

// Read-only source projection. No terminal scraping, planned model, document
// rewrites, or migration-on-read is permitted here. priceEstimate is computed on
// read from the versioned price table and never stored.
func (a *App) buildActionRetroFacts(ctx context.Context, t AgentTask) (actionRetroFacts, error) {
	out := actionRetroFacts{ActionID: t.ID, Codename: t.Codename, CreatedAt: t.CreatedAt, EndedAt: t.EndedAt, UsageStatus: "未上报", Members: []retroMemberFacts{}, Lanes: []retroLaneFacts{}, NativeFacts: []actionUsageFact{}, Decisions: []retroDecisionFacts{}, CI: []retroCIFacts{}, Notes: []string{
		"token 合计仅含已上报的互斥桶；上下文读数不计入花费。缺失不当零，不估算补齐。",
		"sessionCount 包含主持及所有成员的对话；memberCount 只计 role=member 的对话；laneCount 是成员名单成员数。原生明细最多展示200条，合计覆盖全部已存事实。",
		"Codex 累计及原生费用按 native_session_lifetime 标注，可能包含接入会话前的原生历史；Claude 消息仅统计本次进程观察到的记录。",
		"工具报的金额按工具本身的口径计算。续接计数只认 daemon 源头明确的 resumed 标记；旧启动未上报不推断。",
		agenttext.T(agenttext.ZH, "retro.notes.price_estimate", nil),
		"CI 是关联仓在会话时间窗内的运行数及 failure 数，不声称全部由本会话触发。",
		"遥测尽力而为：每类每会话最多512行；原生消息累计无条数上限，仅最近256条快照可修订，窗口外旧消息忽略。触顶、窗口外迟到修订或写入失败可能漏报，不声明完整花费。",
	}}
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return out, err
	}
	out.ToolFailures, out.ToolFailuresStatus, err = a.actionToolFailures(ctx, t)
	if err != nil {
		return out, err
	}
	out.Notes = append(out.Notes, "统计本会话内主持与成员的工具调用失败，按工具与错误码汇总，每次失败计一次（含重试）；记录保留期与调用审计一致，期限之外的失败不在统计内。lastParameters 只列参数名，不保存参数值。")
	index := map[string]int{}
	for _, m := range members {
		index[m.SessionID] = len(out.Members)
		out.Members = append(out.Members, retroMemberFacts{taskMemberView: m, Vendor: "", CarrierStatus: "未上报", UsageStatus: "未上报", Carriers: []actionCarrierFact{}, ResumeStatus: "未上报"})
		if m.Role == "member" {
			out.MemberCount++
		}
	}
	out.SessionCount = len(members)
	carriers, err := a.collectActionRetroCarriers(ctx, t, &out, index)
	if err != nil {
		return out, err
	}
	if err := a.collectActionRetroUsage(ctx, t, &out, index); err != nil {
		return out, err
	}
	out.Files, err = a.dossier.ListDocs(ctx, t.Owner, t.ID)
	if err != nil {
		return out, err
	}
	versions := map[string]int{}
	for _, d := range out.Files {
		versions[d.Path] = d.Version
	}
	lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
	if err != nil {
		return out, err
	}
	out.LaneCount = len(lanes)
	briefVersions := map[string]int{}
	for _, l := range lanes {
		f := retroLaneFacts{LaneKey: l.LaneKey, BriefPath: l.BriefDoc, BriefVersions: versions[l.BriefDoc], ReportPath: l.ReportDoc, ReportVersions: versions[l.ReportDoc]}
		if l.BriefDoc != "" {
			count, known := briefVersions[l.BriefDoc]
			if !known {
				docs, listErr := a.dossier.ListDocVersions(ctx, t.Owner, t.ID, l.BriefDoc)
				if listErr != nil {
					return out, listErr
				}
				for _, doc := range docs {
					if doc.WriterKind != "relay" {
						count++
					}
				}
				briefVersions[l.BriefDoc] = count
			}
			f.BriefVersions = count
		}
		if l.Contract != nil {
			f.Deliverables = l.Contract.Deliverables
			f.Reviews = l.Contract.Reviews
			for _, r := range f.Reviews {
				if r.Verdict == "must_fix" {
					f.ReworkRounds++
				}
			}
		}
		ids := map[string]bool{}
		for _, sid := range append(append([]string{}, l.History...), l.SessionID) {
			if sid != "" {
				ids[sid] = true
			}
		}
		for _, c := range carriers {
			if c.LaneKey == l.LaneKey {
				ids[c.SessionID] = true
			}
		}
		f.SessionIDs = []string{}
		f.ResumeStatus = "未上报"
		for sid := range ids {
			f.SessionIDs = append(f.SessionIDs, sid)
			if i, ok := index[sid]; ok && out.Members[i].ReportedResumes != nil {
				if f.ReportedResumes == nil {
					f.ReportedResumes = new(int)
				}
				*f.ReportedResumes += *out.Members[i].ReportedResumes
				f.ResumeStatus = "已上报"
			}
		}
		if f.ReportedResumes != nil {
			for sid := range ids {
				i, ok := index[sid]
				if !ok || out.Members[i].ResumeStatus != "已上报" {
					f.ResumeStatus = "部分未上报"
				}
			}
		}
		sort.Strings(f.SessionIDs)
		f.SessionCount = len(f.SessionIDs)
		out.Lanes = append(out.Lanes, f)
	}
	// Store limit is 200. Explicit completeness marker prevents treating a capped
	// historical list as an exact count; no missing values are invented.
	decisions, err := a.decisions.ListTaskDecisions(ctx, t.Owner, t.ID, 200)
	if err != nil {
		return out, err
	}
	out.DecisionsTruncated = len(decisions) == 200
	for _, d := range decisions {
		f := retroDecisionFacts{ID: d.ID, Status: d.Status, CreatedAt: d.CreatedAt, ResolvedAt: d.ResolvedAt}
		if d.ResolvedAt != nil {
			ms := d.ResolvedAt.Sub(d.CreatedAt).Milliseconds()
			f.WaitMS = &ms
		}
		out.Decisions = append(out.Decisions, f)
	}
	return out, nil
}

func (a *App) collectActionRetroCarriers(ctx context.Context, t AgentTask, out *actionRetroFacts, index map[string]int) ([]actionCarrierFact, error) {
	carriers, err := a.dossier.ListActionRecords(ctx, t.Owner, t.ID, "session_start")
	if err != nil {
		return nil, err
	}
	facts := []actionCarrierFact{}
	for _, r := range carriers {
		var aggregate carrierAggregate
		if err = json.Unmarshal(r.Data, &aggregate); err != nil {
			return nil, err
		}
		f := aggregate.Latest
		facts = append(facts, f)
		if i, ok := index[f.SessionID]; ok {
			m := &out.Members[i]
			m.Carriers = append(m.Carriers, f)
			if f.Vendor != "" {
				m.Vendor = f.Vendor
			}
			m.CarrierStatus = "已上报"
			if aggregate.Truncated {
				m.CarrierStatus = "部分未上报"
			}
			m.ReportedStartEvents += aggregate.Starts
			m.ResumeUnreported += aggregate.Unreported
			m.ReportedResumes = aggregate.Resumes
			if aggregate.Truncated {
				m.ResumeUnreported++
			}
		}
	}
	for i := range out.Members {
		m := &out.Members[i]
		sort.Slice(m.Carriers, func(i, j int) bool { return m.Carriers[i].At.Before(m.Carriers[j].At) })
		if m.ReportedResumes != nil {
			m.ResumeStatus = "已上报"
			if m.ResumeUnreported > 0 {
				m.ResumeStatus = "部分未上报"
			}
		}
	}
	return facts, nil
}

func (a *App) collectActionRetroUsage(ctx context.Context, t AgentTask, out *actionRetroFacts, index map[string]int) error {
	facts, err := a.actionUsageFacts(ctx, t)
	if err != nil {
		return err
	}
	carriers, err := a.latestActionCarriers(ctx, t)
	if err != nil {
		return err
	}
	table := usageprice.Current()
	for _, f := range facts {
		memberIndex, hasMember := index[f.SessionID]
		for _, line := range usageFactCosts(table, f, carriers[f.SessionID].Model) {
			out.usageCost.add(line.usageCost)
			if line.unpriced != "" && !slices.Contains(out.UnpricedModels, line.unpriced) {
				out.UnpricedModels = append(out.UnpricedModels, line.unpriced)
			}
			out.Models = addModelTotals(out.Models, []wire.UsageModelTotal{line.model})
			if hasMember {
				m := &out.Members[memberIndex]
				m.usageCost.add(line.usageCost)
				if line.unpriced != "" && !slices.Contains(m.UnpricedModels, line.unpriced) {
					m.UnpricedModels = append(m.UnpricedModels, line.unpriced)
				}
				m.Models = addModelTotals(m.Models, []wire.UsageModelTotal{line.model})
			}
		}
		if f.Truncated {
			out.Notes = append(out.Notes, "原生对话消息去重容量已满：合计不完整，仅含已接纳的消息；不会估算补齐。")
		}

		out.NativeFactsCount++
		if len(out.NativeFacts) < 200 {
			out.NativeFacts = append(out.NativeFacts, f)
		} else {
			out.NativeFactsTruncated = true
		}
		if hasMember && (f.Event.Usage != nil || f.Event.EstimatedUSD != nil) {
			m := &out.Members[memberIndex]
			m.UsageStatus = "已上报部分原生事实"
			m.UsageAsOf = latestUsageAsOfUS(m.UsageAsOf, f.Event.At)
		}
		if f.Event.Usage != nil {
			if out.Usage == nil {
				out.Usage = &wire.Usage{}
			}
			addNativeTokens(out.Usage, *f.Event.Usage)
			if hasMember {
				m := &out.Members[memberIndex]
				if m.Usage == nil {
					m.Usage = &wire.Usage{}
				}
				addNativeTokens(m.Usage, *f.Event.Usage)
			}
		}
		if f.Event.EstimatedUSD != nil {
			if out.EstimatedUSD == nil {
				out.EstimatedUSD = new(float64)
			}
			*out.EstimatedUSD += *f.Event.EstimatedUSD
			if hasMember {
				m := &out.Members[memberIndex]
				if m.EstimatedUSD == nil {
					m.EstimatedUSD = new(float64)
				}
				*m.EstimatedUSD += *f.Event.EstimatedUSD
			}
		}
	}
	if out.Usage != nil || out.EstimatedUSD != nil {
		out.UsageStatus = "已上报部分原生事实"
	}
	sort.Strings(out.UnpricedModels)
	if len(out.Models) > 0 {
		e := table.EstimateModels(out.Models)
		out.PriceEstimate = &e
	}
	for i := range out.Members {
		sort.Strings(out.Members[i].UnpricedModels)
		if len(out.Members[i].Models) > 0 {
			e := table.EstimateModels(out.Members[i].Models)
			out.Members[i].PriceEstimate = &e
		}
	}
	return nil
}
