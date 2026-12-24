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

// kite_get_usage_report：跨行动看花费。与复盘事实共用每条原生对话的花费计算。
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

type usageCost struct {
	CostUSD          *float64 `json:"costUsd"`
	ReportedCostUSD  float64  `json:"reportedCostUsd"`
	EstimatedCostUSD float64  `json:"estimatedCostUsd"`
}

func (c *usageCost) add(other usageCost) {
	if other.CostUSD != nil {
		c.ReportedCostUSD += other.ReportedCostUSD
		c.EstimatedCostUSD += other.EstimatedCostUSD
		total := c.ReportedCostUSD + c.EstimatedCostUSD
		c.CostUSD = &total
	}
}

type usageReportAmount struct {
	usageCost
	Tokens         wire.UsageTokens `json:"tokens"`
	Reasoning      int64            `json:"reasoningTokens"`
	Calls          int64            `json:"calls"`
	Turns          int64            `json:"turns"`
	Conversations  int              `json:"conversations"`
	EstimateUSD    *float64         `json:"estimateUsd"`
	UnpricedModels []usageUnpriced  `json:"unpricedModels,omitempty"`
	CLIUSD         *float64         `json:"cliUsd,omitempty"`
	sessions       map[string]bool
	unpriced       map[string]usageUnpriced
}

// usageUnpriced 是一个没有价目的模型：model 是键（可回填），modelLabel 是给人看的名字。
// 内部先按用量桶（键@分档）去重，出口处换成键与显示名。
type usageUnpriced struct {
	Model      string `json:"model"`
	ModelLabel string `json:"modelLabel"`
	agent      string
	machineID  string
}

// usageReportRow 按模型看时，每一行带 model（键，回填用）/ modelLabel / provider / providerLabel，
// 以及说明这一桶按哪种时段或上下文计价的 priceTierLabel（标准档留空）。
// 同一个模型的不同计价档各占一行：靠 priceTierLabel 区分。
type usageReportRow struct {
	Group map[string]string `json:"group"`
	usageReportAmount
	modelFields
	PriceTierLabel string `json:"priceTierLabel,omitempty"`
	bucket         string
	agent          string
	machineID      string
}

type usageReportPrice struct {
	Model         string   `json:"model"`
	Input         float64  `json:"input"`
	CacheRead     float64  `json:"cacheRead"`
	CacheWrite    *float64 `json:"cacheWrite,omitempty"`
	Output        float64  `json:"output"`
	Source        string   `json:"source"`
	CheckedAt     string   `json:"checkedAt"`
	Note          string   `json:"note,omitempty"`
	InheritedFrom string   `json:"inheritedFrom,omitempty"`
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
	session   string
	dims      map[string]string
	agent     string
	machineID string
	usageCostLine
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

// usageReportWindow 是解析好的时间段与翻页起点。
type usageReportWindow struct {
	from, to time.Time
	offset   int
}

func parseUsageReportParams(raw json.RawMessage) (usageReportParams, usageReportWindow, error) {
	var p usageReportParams
	var w usageReportWindow
	if jsonx.DecodeStrict(raw, &p) != nil || p.Limit < 0 || p.Limit > usageReportMaxLimit || len(p.GroupBy) > 3 {
		return p, w, errInvalidArguments
	}
	for i, d := range p.GroupBy {
		if !slices.Contains(usageReportDimensions, d) || slices.Contains(p.GroupBy[:i], d) {
			return p, w, errInvalidArguments
		}
	}
	if len(p.GroupBy) == 0 {
		p.GroupBy = []string{"action"}
	}
	if p.Limit == 0 {
		p.Limit = 50
	}
	if p.Cursor != "" {
		n, err := strconv.Atoi(p.Cursor)
		if err != nil || n < 0 {
			return p, w, errInvalidArguments
		}
		w.offset = n
	}
	now := time.Now().UTC()
	to, hasTo, err := parseUsageReportTime(p.To, true)
	if err != nil {
		return p, w, err
	}
	if !hasTo {
		to = now
	}
	from, hasFrom, err := parseUsageReportTime(p.From, false)
	if err != nil {
		return p, w, err
	}
	if !hasFrom {
		from = to.Add(-7 * 24 * time.Hour)
	}
	if !from.Before(to) || to.Sub(from) > usageReportMaxWindow {
		return p, w, errInvalidArguments
	}
	w.from, w.to = from, to
	return p, w, nil
}

func (a *App) getUsageReport(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	p, w, err := parseUsageReportParams(raw)
	if err != nil {
		return nil, err
	}
	from, to := w.from, w.to
	if a.tasks == nil || a.dossier == nil {
		return nil, errors.New("request_unavailable")
	}

	// 在行动里的对话只读自己所在的行动。
	only := ""
	locale := a.accountAgentLocaleCtx(ctx, c.Owner)
	if sid := callerSessionOf(c); sid != "" {
		s, ok := a.sessions.Get(sid)
		if !ok || !a.ownsMachine(c.Owner, s.MachineID) {
			return nil, errors.New("request_unavailable")
		}
		only = s.TaskID
		locale = a.agentLocaleOf(sid)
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
	out.Total.sessions, out.Total.unpriced = map[string]bool{}, map[string]usageUnpriced{}
	groups := map[string]*usageReportRow{}
	usedPrices := map[string]usageprice.Row{}
	for _, t := range tasks {
		lines, err := a.actionUsageLines(ctx, t, from, to, table, locale)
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
				row = &usageReportRow{Group: group, bucket: l.model.Model, agent: l.agent, machineID: l.machineID}
				row.sessions, row.unpriced = map[string]bool{}, map[string]usageUnpriced{}
				groups[key] = row
			}
			row.add(l)
			out.Total.add(l)
			if l.price.Model != "" {
				usedPrices[l.price.Model] = l.price
			}
		}
	}
	out.finish(groups, usedPrices, w.offset, p.Limit, truncated, locale)
	a.fillUsageModelFields(ctx, c.Owner, locale, &out)
	return out, nil
}

// finish 排序、翻页，并写上用到的单价与说明。
func (r *usageReport) finish(groups map[string]*usageReportRow, usedPrices map[string]usageprice.Row, offset, limit int, truncated bool, locale agenttext.Locale) {
	for _, row := range groups {
		row.finish()
		r.Rows = append(r.Rows, *row)
	}
	r.Total.finish()
	sort.Slice(r.Rows, func(i, j int) bool {
		x, y := r.Rows[i], r.Rows[j]
		xv, yv := 0.0, 0.0
		if x.CostUSD != nil {
			xv = *x.CostUSD
		}
		if y.CostUSD != nil {
			yv = *y.CostUSD
		}
		if xv != yv {
			return xv > yv
		}
		xt, yt := usageTokenSum(x.Tokens), usageTokenSum(y.Tokens)
		if xt != yt {
			return xt > yt
		}
		return strings.Join(groupValues(x.Group, r.GroupBy), "\x00") < strings.Join(groupValues(y.Group, r.GroupBy), "\x00")
	})
	if offset > len(r.Rows) {
		offset = len(r.Rows)
	}
	end := min(offset+limit, len(r.Rows))
	if end < len(r.Rows) {
		r.NextCursor = strconv.Itoa(end)
	}
	r.Rows = r.Rows[offset:end]
	for _, price := range usedPrices {
		r.Prices = append(r.Prices, usageReportPrice{Model: price.Model, Input: price.Input, CacheRead: price.CacheRead, CacheWrite: price.CacheWrite, Output: price.Output, Source: price.Source, CheckedAt: price.CheckedAt, Note: price.Note, InheritedFrom: price.InheritedFrom})
	}
	sort.Slice(r.Prices, func(i, j int) bool { return r.Prices[i].Model < r.Prices[j].Model })
	r.Notes = []string{
		agenttext.T(locale, "usage_report.note.estimate", nil),
		agenttext.T(locale, "usage_report.note.unpriced", nil),
		agenttext.T(locale, "usage_report.note.cli", nil),
		agenttext.T(locale, "usage_report.note.window", nil),
		agenttext.T(locale, "usage_report.note.tiers", nil),
		agenttext.T(locale, "usage_report.note.inherited", nil),
	}
	if truncated {
		r.Notes = append(r.Notes, agenttext.T(locale, "usage_report.note.truncated", agenttext.P{"limit": usageReportMaxActions}))
	}
}

func groupValues(g map[string]string, dims []string) []string {
	out := make([]string, len(dims))
	for i, d := range dims {
		out[i] = g[d]
	}
	return out
}

func usageTokenSum(t wire.UsageTokens) int64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite }

func (r *usageReportAmount) add(l usageLine) {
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
	if l.estimate != nil {
		r.EstimateUSD = addUSD(r.EstimateUSD, *l.estimate)
	}
	r.usageCost.add(l.usageCost)
	if l.unpriced != "" {
		r.unpriced[l.unpriced] = usageUnpriced{Model: l.unpriced, agent: l.agent, machineID: l.machineID}
	}
}

func (r *usageReportAmount) finish() {
	r.Conversations = len(r.sessions)
	names := make([]string, 0, len(r.unpriced))
	for name := range r.unpriced {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r.UnpricedModels = append(r.UnpricedModels, r.unpriced[name])
	}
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
func (a *App) actionUsageLines(ctx context.Context, t AgentTask, from, to time.Time, table *usageprice.Table, locale agenttext.Locale) ([]usageLine, error) {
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
		for _, line := range a.usageFactCostsKeyed(ctx, t.Owner, table, f, carrier) {
			model := line.model.Model
			if line.unallocated {
				model = agenttext.T(locale, "usage_report.model.unallocated", nil)
			}
			lines = append(lines, usageLine{session: f.SessionID, usageCostLine: line, agent: usageFactAgent(f, carrier), machineID: usageFactMachine(f, carrier), dims: map[string]string{
				"action": t.Codename + " " + t.ID, "lane": lane, "tier": carrier.Tier, "role": role, "agent": agent, "model": model, "day": day,
			}})
		}
	}
	return lines, nil
}

func usageFactMachine(f actionUsageFact, carrier actionCarrierFact) string {
	if f.MachineID != "" {
		return f.MachineID
	}
	return carrier.MachineID
}

func usageFactAgent(f actionUsageFact, carrier actionCarrierFact) string {
	if f.Agent != "" {
		return f.Agent
	}
	return carrier.Agent
}

// usageFactCostsKeyed normalizes stored model buckets before pricing and grouping.
func (a *App) usageFactCostsKeyed(ctx context.Context, owner string, table *usageprice.Table, f actionUsageFact, carrier actionCarrierFact) []usageCostLine {
	return usageFactCosts(table, f, carrier.Model, func(model string) string {
		if model != "" {
			if bucket, ok := a.storedBucketKey(ctx, owner, usageFactMachine(f, carrier), usageFactAgent(f, carrier), model); ok {
				return bucket
			}
		}
		return model
	})
}

// fillUsageModelFields 在出口处把用量桶（键@分档）拆成 model / modelLabel / provider / providerLabel / priceTierLabel，
// 并把 unpricedModels 换成 [{model, modelLabel}]：回执里不出现 @、原生值与数组写法。
func (a *App) fillUsageModelFields(ctx context.Context, owner string, loc agenttext.Locale, r *usageReport) {
	for i := range r.Rows {
		row := &r.Rows[i]
		if _, byModel := row.Group["model"]; byModel {
			fields, tier := a.usageBucketFields(ctx, loc, owner, row.machineID, row.agent, row.bucket)
			row.modelFields, row.PriceTierLabel = fields, tier
			switch {
			case fields.Model != "":
				row.Group["model"] = fields.Model
			case row.bucket != "":
				row.Group["model"] = fields.ModelLabel
			}
		}
		row.UnpricedModels = a.usageUnpricedFields(ctx, owner, loc, row.UnpricedModels)
	}
	r.Total.UnpricedModels = a.usageUnpricedFields(ctx, owner, loc, r.Total.UnpricedModels)
}

// usageUnpricedFields 把没价目的用量桶换成键与显示名，同一个模型的不同计价档只列一次。
func (a *App) usageUnpricedFields(ctx context.Context, owner string, loc agenttext.Locale, in []usageUnpriced) []usageUnpriced {
	if len(in) == 0 {
		return nil
	}
	out := make([]usageUnpriced, 0, len(in))
	seen := map[string]bool{}
	for _, item := range in {
		var fields modelFields
		if item.Model == usageprice.UnknownModel {
			fields = modelFields{Model: item.Model, ModelLabel: agenttext.T(loc, "model.unknown", nil)}
		} else {
			fields, _ = a.usageBucketFields(ctx, loc, owner, item.machineID, item.agent, item.Model)
		}
		if seen[fields.Model+"\x00"+fields.ModelLabel] {
			continue
		}
		seen[fields.Model+"\x00"+fields.ModelLabel] = true
		out = append(out, usageUnpriced{Model: fields.Model, ModelLabel: fields.ModelLabel})
	}
	return out
}

type usageCostLine struct {
	model       wire.UsageModelTotal
	estimate    *float64
	price       usageprice.Row
	unpriced    string
	unallocated bool
	usageCost
}

// usageFactCosts estimates uncovered model usage unless an unattributed tool amount covers the conversation.
func usageFactCosts(table *usageprice.Table, f actionUsageFact, fallback string, bucketKey func(string) string) []usageCostLine {
	lines := make([]usageCostLine, 0, len(f.Models)+1)
	var modelUSD float64
	var reported, hasTokens bool
	for _, m := range f.Models {
		lines = append(lines, usageCostLine{model: m})
		if m.CLIUSD != nil {
			modelUSD += *m.CLIUSD
			reported = true
		}
		hasTokens = hasTokens || m.Tokens != (wire.UsageTokens{}) || m.Reasoning != 0
	}
	if u := f.Event.Usage; u != nil {
		tokens := wire.UsageTokens{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheCreationTokens}
		hasTokens = hasTokens || tokens != (wire.UsageTokens{}) || u.ReasoningTokens != 0
		if len(lines) == 0 && (hasTokens || f.MessageCount != 0 || f.Event.EstimatedUSD != nil) {
			lines = append(lines, usageCostLine{model: wire.UsageModelTotal{Model: fallback, Tokens: tokens, Reasoning: u.ReasoningTokens, Calls: int64(f.MessageCount)}})
		}
	}
	// Preserve per-model tool amounts and put the unattributed remainder on its own line.
	hasRemainder := f.Event.EstimatedUSD != nil && *f.Event.EstimatedUSD-modelUSD > 1e-9
	if hasRemainder {
		rest := *f.Event.EstimatedUSD - modelUSD
		if len(lines) == 1 && lines[0].model.CLIUSD == nil {
			lines[0].model.CLIUSD = &rest
		} else {
			lines = append(lines, usageCostLine{model: wire.UsageModelTotal{CLIUSD: &rest}, unallocated: true})
		}
	}
	if len(lines) == 0 && f.Event.EstimatedUSD != nil {
		lines = append(lines, usageCostLine{model: wire.UsageModelTotal{Model: fallback}})
	}
	for i := range lines {
		line := &lines[i]
		line.model.Model = bucketKey(line.model.Model)
		m := line.model
		line.price, _ = table.Lookup(m.Model)
		hasBillableTokens := m.Tokens != (wire.UsageTokens{})
		if hasBillableTokens && line.price.Model != "" {
			if usd, ok := line.price.Cost(m.Tokens); ok {
				line.estimate = &usd
			}
		}
		amount := m.CLIUSD
		if amount == nil && i == 0 && !hasRemainder && !reported && !hasTokens {
			amount = f.Event.EstimatedUSD
		}
		switch {
		case amount != nil && (*amount > 0 || hasRemainder || !hasBillableTokens && m.Reasoning == 0):
			line.CostUSD, line.ReportedCostUSD = amount, *amount
		case hasRemainder || !hasBillableTokens:
			continue
		case line.estimate != nil:
			line.CostUSD, line.EstimatedCostUSD = line.estimate, *line.estimate
		default:
			line.unpriced = m.Model
			if line.unpriced == "" {
				line.unpriced = usageprice.UnknownModel
			}
		}
	}
	return lines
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
