package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/usageprice"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// kite_get_usage_report：跨行动看花费。数据与复盘事实同源（每条原生对话的用量汇总），金额读取时按
// 价目表估算；各工具自己显示的金额（cliUsd）并列给出，不作比较口径。
//
// 可读范围：用户凭据与不在任何行动里的对话读本账号全部行动；在行动里的对话（主持或成员）只读自己所在的那个行动。
// 时间段按对话计：一条原生对话的用量起止与时间段有重叠，就整条计入，不按消息切分。

const (
	usageReportMaxWindow  = 93 * 24 * time.Hour
	usageReportMaxActions = 1000
	usageReportMaxLimit   = 200
)

var usageReportDimensions = []string{"action", "lane", "tier", "role", "agent", "model", "day"}

type usageReportParams struct {
	From     string   `json:"from"`
	To       string   `json:"to"`
	ActionID string   `json:"actionId"`
	Codename string   `json:"codename"`
	GroupBy  []string `json:"groupBy"`
	Cursor   string   `json:"cursor"`
	Limit    int      `json:"limit"`
}

type usageReportAmount struct {
	Tokens         wire.UsageTokens `json:"tokens"`
	Reasoning      int64            `json:"reasoningTokens"`
	Calls          int64            `json:"calls"`
	Turns          int64            `json:"turns"`
	Conversations  int              `json:"conversations"`
	EstimateUSD    *float64         `json:"estimateUsd"`
	UnpricedModels []string         `json:"unpricedModels,omitempty"`
	CLIUSD         *float64         `json:"cliUsd,omitempty"`
	sessions       map[string]bool
	unpriced       map[string]bool
}

type usageReportRow struct {
	Group map[string]string `json:"group"`
	usageReportAmount
}

type usageReportPrice struct {
	Model      string   `json:"model"`
	Input      float64  `json:"input"`
	CacheRead  float64  `json:"cacheRead"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
	Output     float64  `json:"output"`
	Source     string   `json:"source"`
	CheckedAt  string   `json:"checkedAt"`
	Note       string   `json:"note,omitempty"`
}

type usageReport struct {
	From         time.Time          `json:"from"`
	To           time.Time          `json:"to"`
	GroupBy      []string           `json:"groupBy"`
	PriceVersion string             `json:"priceVersion"`
	Actions      int                `json:"actions"`
	Total        usageReportAmount  `json:"total"`
	Rows         []usageReportRow   `json:"rows"`
	NextCursor   string             `json:"nextCursor,omitempty"`
	Prices       []usageReportPrice `json:"prices"`
	Notes        []string           `json:"notes"`
}

// usageLine 是一条原生对话在一个模型名下的用量，带上它的归属维度。
type usageLine struct {
	session string
	dims    map[string]string
	model   wire.UsageModelTotal
}

func parseUsageReportTime(s string, end bool) (time.Time, bool, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), true, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, false, errInvalidArguments
	}
	if end {
		t = t.Add(24 * time.Hour) // 只给日期时，到这一天结束
	}
	return t.UTC(), true, nil
}

func (a *App) getUsageReport(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p usageReportParams
	if jsonx.DecodeStrict(raw, &p) != nil || p.Limit < 0 || p.Limit > usageReportMaxLimit || len(p.GroupBy) > 3 {
		return nil, errInvalidArguments
	}
	for i, d := range p.GroupBy {
		if !slices.Contains(usageReportDimensions, d) || slices.Contains(p.GroupBy[:i], d) {
			return nil, errInvalidArguments
		}
	}
	if len(p.GroupBy) == 0 {
		p.GroupBy = []string{"action"}
	}
	if p.Limit == 0 {
		p.Limit = 50
	}
	offset := 0
	if p.Cursor != "" {
		n, err := strconv.Atoi(p.Cursor)
		if err != nil || n < 0 {
			return nil, errInvalidArguments
		}
		offset = n
	}
	now := time.Now().UTC()
	to, hasTo, err := parseUsageReportTime(p.To, true)
	if err != nil {
		return nil, err
	}
	if !hasTo {
		to = now
	}
	from, hasFrom, err := parseUsageReportTime(p.From, false)
	if err != nil {
		return nil, err
	}
	if !hasFrom {
		from = to.Add(-7 * 24 * time.Hour)
	}
	if !from.Before(to) || to.Sub(from) > usageReportMaxWindow {
		return nil, errInvalidArguments
	}
	if a.tasks == nil || a.dossier == nil {
		return nil, errors.New("request_unavailable")
	}

	// 在行动里的对话只读自己所在的行动。
	only := ""
	if sid := callerSessionOf(c); sid != "" {
		s, ok := a.sessions.Get(sid)
		if !ok || !a.ownsMachine(c.Owner, s.MachineID) {
			return nil, errors.New("request_unavailable")
		}
		only = s.TaskID
	}
	var tasks []AgentTask
	truncated := false
	switch {
	case p.ActionID != "" || strings.TrimSpace(p.Codename) != "":
		t, err := a.resolveDossierTask(ctx, c.Owner, dossierTarget{ActionID: p.ActionID, Codename: p.Codename})
		if err != nil {
			return nil, err
		}
		if only != "" && t.ID != only {
			return nil, errors.New("not_action_member")
		}
		tasks = []AgentTask{t}
	case only != "":
		t, found, err := a.tasks.GetTask(ctx, only)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if found && t.Owner == c.Owner && t.DeletedAt == nil {
			tasks = []AgentTask{t}
		}
	default:
		tasks, truncated, err = a.usageReportTasks(ctx, c.Owner, from, to)
		if err != nil {
			return nil, err
		}
	}

	table := usageprice.Current()
	out := usageReport{From: from, To: to, GroupBy: p.GroupBy, PriceVersion: table.Version, Rows: []usageReportRow{}, Prices: []usageReportPrice{}}
	out.Total.sessions, out.Total.unpriced = map[string]bool{}, map[string]bool{}
	groups := map[string]*usageReportRow{}
	usedPrices := map[string]usageprice.Row{}
	for _, t := range tasks {
		lines, err := a.actionUsageLines(ctx, t, from, to)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if len(lines) > 0 {
			out.Actions++
		}
		for _, l := range lines {
			parts := make([]string, len(p.GroupBy))
			group := make(map[string]string, len(p.GroupBy))
			for i, d := range p.GroupBy {
				parts[i] = l.dims[d]
				group[d] = l.dims[d]
			}
			key := strings.Join(parts, "\x00")
			row := groups[key]
			if row == nil {
				row = &usageReportRow{Group: group}
				row.sessions, row.unpriced = map[string]bool{}, map[string]bool{}
				groups[key] = row
			}
			row.add(table, l)
			out.Total.add(table, l)
			if r, ok := table.Lookup(l.model.Model); ok {
				usedPrices[r.Model] = r
			}
		}
	}
	for _, row := range groups {
		row.finish()
		out.Rows = append(out.Rows, *row)
	}
	out.Total.finish()
	sort.Slice(out.Rows, func(i, j int) bool {
		x, y := out.Rows[i], out.Rows[j]
		xv, yv := 0.0, 0.0
		if x.EstimateUSD != nil {
			xv = *x.EstimateUSD
		}
		if y.EstimateUSD != nil {
			yv = *y.EstimateUSD
		}
		if xv != yv {
			return xv > yv
		}
		xt, yt := usageTokenSum(x.Tokens), usageTokenSum(y.Tokens)
		if xt != yt {
			return xt > yt
		}
		return strings.Join(groupValues(x.Group, p.GroupBy), "\x00") < strings.Join(groupValues(y.Group, p.GroupBy), "\x00")
	})
	if offset > len(out.Rows) {
		offset = len(out.Rows)
	}
	end := min(offset+p.Limit, len(out.Rows))
	if end < len(out.Rows) {
		out.NextCursor = strconv.Itoa(end)
	}
	out.Rows = out.Rows[offset:end]
	for _, r := range usedPrices {
		out.Prices = append(out.Prices, usageReportPrice{Model: r.Model, Input: r.Input, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite, Output: r.Output, Source: r.Source, CheckedAt: r.CheckedAt, Note: r.Note})
	}
	sort.Slice(out.Prices, func(i, j int) bool { return out.Prices[i].Model < out.Prices[j].Model })
	out.Notes = []string{
		agenttext.T(agenttext.ZH, "usage_report.note.estimate", nil),
		agenttext.T(agenttext.ZH, "usage_report.note.unpriced", nil),
		agenttext.T(agenttext.ZH, "usage_report.note.cli", nil),
		agenttext.T(agenttext.ZH, "usage_report.note.window", nil),
		agenttext.T(agenttext.ZH, "usage_report.note.tiers", nil),
	}
	if truncated {
		out.Notes = append(out.Notes, agenttext.T(agenttext.ZH, "usage_report.note.truncated", agenttext.P{"limit": usageReportMaxActions}))
	}
	return out, nil
}

func groupValues(g map[string]string, dims []string) []string {
	out := make([]string, len(dims))
	for i, d := range dims {
		out[i] = g[d]
	}
	return out
}

func usageTokenSum(t wire.UsageTokens) int64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite }

func (r *usageReportAmount) add(table *usageprice.Table, l usageLine) {
	m := l.model
	r.Tokens.Input += m.Tokens.Input
	r.Tokens.Output += m.Tokens.Output
	r.Tokens.CacheRead += m.Tokens.CacheRead
	r.Tokens.CacheWrite += m.Tokens.CacheWrite
	r.Reasoning += m.Reasoning
	r.Calls += m.Calls
	r.Turns += m.Turns
	r.sessions[l.session] = true
	if m.CLIUSD != nil {
		r.CLIUSD = addUSD(r.CLIUSD, *m.CLIUSD)
	}
	if m.Tokens == (wire.UsageTokens{}) {
		return
	}
	if usd, ok := table.Cost(m); ok {
		r.EstimateUSD = addUSD(r.EstimateUSD, usd)
		return
	}
	name := m.Model
	if name == "" {
		name = usageprice.UnknownModel
	}
	r.unpriced[name] = true
}

func (r *usageReportAmount) finish() {
	r.Conversations = len(r.sessions)
	for name := range r.unpriced {
		r.UnpricedModels = append(r.UnpricedModels, name)
	}
	sort.Strings(r.UnpricedModels)
}

func addUSD(to *float64, v float64) *float64 {
	if to == nil {
		return &v
	}
	sum := *to + v
	return &sum
}

// usageReportTasks 列出与时间段有交集的行动：进行中的全部，已结束的按结束时间从近到远翻页，
// 结束早于时间段起点就停。
func (a *App) usageReportTasks(ctx context.Context, owner string, from, to time.Time) ([]AgentTask, bool, error) {
	out := []AgentTask{}
	keep := func(t AgentTask) bool {
		return t.DeletedAt == nil && t.CreatedAt.Before(to) && (t.EndedAt == nil || !t.EndedAt.Before(from))
	}
	active, err := a.tasks.ListTasksPage(ctx, owner, AgentTaskPageQuery{Kind: "all", Ended: false, Limit: taskListMaxLimit})
	if err != nil {
		return nil, false, errors.New("request_unavailable")
	}
	cut := len(active) > taskListMaxLimit // 进行中的超过一页：只统计这一页
	for _, t := range active[:min(len(active), taskListMaxLimit)] {
		if t.EndedAt == nil && keep(t) {
			out = append(out, t)
		}
	}
	q := AgentTaskPageQuery{Kind: "all", Ended: true, Limit: taskListMaxLimit}
	for len(out) < usageReportMaxActions {
		page, err := a.tasks.ListTasksPage(ctx, owner, q)
		if err != nil {
			return nil, false, errors.New("request_unavailable")
		}
		if len(page) > taskListMaxLimit {
			page = page[:taskListMaxLimit]
		}
		stop := len(page) < taskListMaxLimit
		for _, t := range page {
			if agentTaskEndedKey(t) < from.UnixMicro() {
				stop = true
				break
			}
			if keep(t) {
				out = append(out, t)
				if len(out) >= usageReportMaxActions {
					return out, true, nil
				}
			}
		}
		if stop || len(page) == 0 {
			break
		}
		last := page[len(page)-1]
		q.After = &cursorPos{Key: agentTaskEndedKey(last), ID: last.ID}
	}
	return out, cut, nil
}

// actionUsageLines 读一个行动里每条原生对话的用量（与复盘事实同源），按模型拆开并带上归属维度。
// 没有按模型分开的旧记录，记在这条对话最近一次承载的模型名下。
func (a *App) actionUsageLines(ctx context.Context, t AgentTask, from, to time.Time) ([]usageLine, error) {
	facts, err := a.actionUsageFacts(ctx, t)
	if err != nil {
		return nil, err
	}
	if len(facts) == 0 {
		return nil, nil
	}
	members, err := a.taskMemberViews(ctx, t)
	if err != nil {
		return nil, err
	}
	carriers, err := a.latestActionCarriers(ctx, t)
	if err != nil {
		return nil, err
	}
	byMember := map[string]taskMemberView{}
	for _, m := range members {
		byMember[m.SessionID] = m
	}
	lines := []usageLine{}
	for _, f := range facts {
		if !f.FirstAt.IsZero() && !f.FirstAt.Before(to) || !f.LastAt.IsZero() && f.LastAt.Before(from) {
			continue
		}
		m := byMember[f.SessionID]
		carrier := carriers[f.SessionID]
		role := "member"
		if m.Role != taskRoleMember {
			role = "host"
		}
		agent := m.Agent
		if agent == "" {
			agent = f.Agent
		}
		lane := m.Lane
		if lane == "" {
			lane = f.LaneKey
		}
		day := ""
		if !f.LastAt.IsZero() {
			day = f.LastAt.UTC().Format(time.DateOnly)
		}
		for _, model := range usageFactModels(f, carrier.Model) {
			lines = append(lines, usageLine{session: f.SessionID, model: model, dims: map[string]string{
				"action": t.Codename + " " + t.ID, "lane": lane, "tier": carrier.Tier, "role": role, "agent": agent, "model": model.Model, "day": day,
			}})
		}
	}
	return lines, nil
}

// usageFactModels 把一条对话的用量按模型拆开。没有分模型的记录整条记在 fallback 名下；
// 工具自报金额没有落到任何模型上的部分，单列一行（不带 token），不分摊。
func usageFactModels(f actionUsageFact, fallback string) []wire.UsageModelTotal {
	out := []wire.UsageModelTotal{}
	var modelUSD float64
	for _, m := range f.Models {
		out = append(out, m)
		if m.CLIUSD != nil {
			modelUSD += *m.CLIUSD
		}
	}
	if len(out) == 0 && f.Event.Usage != nil {
		u := f.Event.Usage
		out = append(out, wire.UsageModelTotal{Model: fallback, Tokens: wire.UsageTokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheCreationTokens}, Reasoning: u.ReasoningTokens, Calls: int64(f.MessageCount)})
	}
	if f.Event.EstimatedUSD != nil && *f.Event.EstimatedUSD-modelUSD > 1e-9 {
		rest := *f.Event.EstimatedUSD - modelUSD
		if len(out) == 1 && out[0].CLIUSD == nil {
			out[0].CLIUSD = &rest
		} else {
			out = append(out, wire.UsageModelTotal{CLIUSD: &rest})
		}
	}
	return out
}

func (a *App) actionUsageFacts(ctx context.Context, t AgentTask) ([]actionUsageFact, error) {
	records, err := a.dossier.ListActionRecords(ctx, t.Owner, t.ID, "usage")
	if err != nil {
		return nil, err
	}
	legacy := make([]actionUsageFact, 0, len(records))
	for _, r := range records {
		var aggregate nativeUsageAggregate
		if err = json.Unmarshal(r.Data, &aggregate); err != nil {
			return nil, err
		}
		if aggregate.Fact.Event.Kind != "aggregate" {
			return nil, errors.New("invalid_usage_fact")
		}
		legacy = append(legacy, aggregate.Fact)
	}
	summaries, err := a.readActionUsageRowsUS(ctx, t)
	if err != nil {
		return nil, err
	}
	return mergeUsageFactsUS(legacy, summaries), nil
}

func (a *App) latestActionCarriers(ctx context.Context, t AgentTask) (map[string]actionCarrierFact, error) {
	records, err := a.dossier.ListActionRecords(ctx, t.Owner, t.ID, "session_start")
	if err != nil {
		return nil, err
	}
	out := map[string]actionCarrierFact{}
	for _, r := range records {
		var aggregate carrierAggregate
		if err = json.Unmarshal(r.Data, &aggregate); err != nil {
			return nil, err
		}
		f := aggregate.Latest
		if old, ok := out[f.SessionID]; !ok || f.At.After(old.At) {
			out[f.SessionID] = f
		}
	}
	return out, nil
}
