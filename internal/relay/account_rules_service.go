package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

// ── 账号守则的服务层（R-STORE）──────────────────────────────────────────
//
// 网页与智能体操作同一份状态、同一组函数。本文件只做两件仓储不该做的事：
// 判定写入方是谁（成员一律不许写），和核验出处属于这个账号（要查会话与行动，仓储够不着）。
// 上限、冲突、版本这些不变量全在 account_rules.go 的 ruleSnapshot 里，不在这里。

// ruleWriterFor：谁在写。
//
// 允许：远程凭据、不属于任何行动的独立会话、行动此刻的主持会话。成员（含已交接的前主持）一律拒绝——
// 守则会进入以后所有任务单，执行的智能体能写就等于能给后面所有行动塞指令。
// 判断只用服务端状态：会话登记里的归属与任务行上的主持，不信调用方自述。
func (a *App) ruleWriterFor(ctx context.Context, c agentCredential) (ruleWriter, error) {
	sid := callerSessionOf(c)
	if sid == "" {
		return ruleWriter{Kind: ruleWriterAgent, ID: c.ID}, nil
	}
	denied := &ruleError{code: ruleCodeWriteNotAllowed}
	s, ok := a.sessions.Get(sid)
	if !ok || !a.ownsMachine(c.Owner, s.MachineID) {
		return ruleWriter{}, denied
	}
	if s.TaskID == "" {
		return ruleWriter{Kind: ruleWriterAgent, ID: sid}, nil
	}
	if a.tasks == nil {
		return ruleWriter{}, errors.New("request_unavailable")
	}
	t, found, err := a.tasks.GetTask(ctx, s.TaskID)
	if err != nil {
		return ruleWriter{}, errors.New("request_unavailable")
	}
	if !found || t.Owner != c.Owner || taskRoleOf(t, s) != taskRoleMain {
		return ruleWriter{}, denied
	}
	return ruleWriter{Kind: ruleWriterHost, ID: sid}, nil
}

// verifyRuleSources 核验出处属于这个账号：行动要是本账号的，会话要是本账号机器上的活会话或本账号的归档。
func (a *App) verifyRuleSources(ctx context.Context, owner string, sources []ruleSource) error {
	var problems []ruleProblem
	for i, src := range sources {
		ok := false
		switch src.Kind {
		case "action":
			if a.tasks != nil {
				t, found, err := a.tasks.GetTask(ctx, strings.TrimSpace(src.ID))
				if err != nil {
					return errors.New("request_unavailable")
				}
				ok = found && t.Owner == owner && t.DeletedAt == nil
			}
		case "session":
			id := strings.TrimSpace(src.ID)
			if s, live := a.sessions.Get(id); live && a.ownsMachine(owner, s.MachineID) {
				ok = true
				break
			}
			if store, can := a.archiveRepo.(archiveTitleStore); can {
				titles, err := store.TitlesBySessionIDs(ctx, owner, []string{id})
				if err != nil {
					return errors.New("request_unavailable")
				}
				_, ok = titles[id]
			}
		default:
			continue // 形态不对的已由字段校验列出，不在这里重复报。
		}
		if !ok {
			problems = append(problems, ruleProblem{Code: ruleCodeSourceNotFound, Field: fmt.Sprintf("sources[%d]", i), Reason: "not_found"})
		}
	}
	if len(problems) > 0 {
		return ruleProblems(problems)
	}
	return nil
}

// ── 视图 ───────────────────────────────────────────────────────────────────

// ruleView 是对外的一条守则：在 AccountRule 之上多一个读出来的 status（in_use / gated / retired）。
type ruleView struct {
	AccountRule
	Status       string             `json:"status"`
	LastInjected *ruleLastInjection `json:"lastInjected,omitempty"`
	Flags        []ruleFlag         `json:"flags"`
}

func ruleStatus(r AccountRule) string {
	switch {
	case r.State == ruleStateRetired:
		return "retired"
	case r.gated():
		return "gated"
	}
	return "in_use"
}

func viewRule(r AccountRule, includeDetail bool) ruleView {
	if !includeDetail {
		r.Detail = ""
	}
	return ruleView{AccountRule: r, Status: ruleStatus(r), Flags: []ruleFlag{}}
}

type ruleCounts struct {
	InUse   int `json:"inUse"`
	Gated   int `json:"gated"`
	Retired int `json:"retired"`
	Limit   int `json:"limit"`
}

func countRules(s *ruleSnapshot) ruleCounts {
	c := ruleCounts{Limit: sessiontools.RuleInUseLimit}
	for _, r := range s.Rules {
		switch ruleStatus(r) {
		case "in_use":
			c.InUse++
		case "gated":
			c.Gated++
		default:
			c.Retired++
		}
	}
	return c
}

// ruleReceipt 是写入回执里的一条守则：只够确认「写成了哪一条、现在是第几版、什么状态」，
// 不回显补充说明与出处——要看全文用 list_rules 带 ruleId 取。
type ruleReceipt struct {
	ID      string `json:"id"`
	Seq     int    `json:"seq"`
	Version uint64 `json:"version"`
	Status  string `json:"status"`
	OneLine string `json:"oneLine"`
}

func ruleReceiptOf(r AccountRule) ruleReceipt {
	return ruleReceipt{ID: r.ID, Seq: r.Seq, Version: r.Version, Status: ruleStatus(r), OneLine: r.OneLine}
}

// ruleWriteResult 是写类工具的统一返回：回执 + 计数 + 同场景的在用条目（写完立刻能看到身边还有谁）。
type ruleWriteResult struct {
	Rule      ruleReceipt   `json:"rule"`
	Retired   []ruleReceipt `json:"retired,omitempty"`
	SameScene []ruleBrief   `json:"sameScene"`
	InUse     int           `json:"inUse"`
	Gated     int           `json:"gated"`
	Limit     int           `json:"limit"`
	Revision  uint64        `json:"revision"`
}

func writeResult(s *ruleSnapshot, rule AccountRule, retired ...AccountRule) ruleWriteResult {
	c := countRules(s)
	out := ruleWriteResult{
		Rule: ruleReceiptOf(rule), SameScene: []ruleBrief{}, InUse: c.InUse, Gated: c.Gated, Limit: c.Limit, Revision: s.Revision,
	}
	if rule.State == ruleStateActive {
		out.SameScene = s.sameScene(rule.Scenes, map[string]bool{rule.ID: true})
		if len(out.SameScene) > sessiontools.RuleInUseLimit {
			out.SameScene = out.SameScene[:sessiontools.RuleInUseLimit]
		}
	}
	for _, r := range retired {
		out.Retired = append(out.Retired, ruleReceiptOf(r))
	}
	return out
}

// ruleOverview 是 get_memory_overview 里「守则」那一段：只数，不展开（展开用 list_rules）。
func (a *App) ruleOverview(ctx context.Context, owner string) map[string]any {
	snap, err := a.rules.Snapshot(ctx, owner)
	if err != nil {
		return map[string]any{"unavailable": true}
	}
	c := countRules(snap)
	return map[string]any{
		"inUse": c.InUse, "gated": c.Gated, "retired": c.Retired, "limit": c.Limit, "revision": snap.Revision,
		"hint": "守则是账号的协作习惯，不在记忆检索里；用 list_rules 读，写之前先读同场景已有的。",
	}
}

// ── 工具入口 ───────────────────────────────────────────────────────────────

type ruleSourceArg struct {
	Kind  string    `json:"kind"`
	ID    string    `json:"id"`
	Label string    `json:"label,omitempty"`
	At    time.Time `json:"at,omitzero"`
}

func ruleSourcesOf(in []ruleSourceArg) []ruleSource {
	if in == nil {
		return nil
	}
	out := make([]ruleSource, len(in))
	for i, s := range in {
		out[i] = ruleSource(s)
	}
	return out
}

type ruleFieldArgs struct {
	OneLine      *string         `json:"oneLine,omitempty"`
	Detail       *string         `json:"detail,omitempty"`
	Scenes       []string        `json:"scenes,omitempty"`
	Sources      []ruleSourceArg `json:"sources,omitempty"`
	DistinctFrom []ruleDistinct  `json:"distinctFrom,omitempty"`
}

func (f ruleFieldArgs) input() ruleInput {
	return ruleInput{OneLine: f.OneLine, Detail: f.Detail, Scenes: f.Scenes, Sources: ruleSourcesOf(f.Sources), DistinctFrom: f.DistinctFrom}
}

type writeRuleArgs struct {
	ruleFieldArgs
	IdempotencyKey string `json:"idempotencyKey"`
}

type updateRuleArgs struct {
	RuleID          string `json:"ruleId"`
	ExpectedVersion uint64 `json:"expectedVersion"`
	ruleFieldArgs
	IdempotencyKey string `json:"idempotencyKey"`
}

type mergeRulesArgs struct {
	RuleIDs          []string          `json:"ruleIds"`
	ExpectedVersions map[string]uint64 `json:"expectedVersions"`
	ruleFieldArgs
	IdempotencyKey string `json:"idempotencyKey"`
}

type retireRuleArgs struct {
	RuleID          string `json:"ruleId"`
	ExpectedVersion uint64 `json:"expectedVersion"`
	Reason          string `json:"reason,omitempty"`
	IdempotencyKey  string `json:"idempotencyKey"`
}

type restoreRuleArgs struct {
	RuleID          string         `json:"ruleId"`
	ExpectedVersion uint64         `json:"expectedVersion"`
	DistinctFrom    []ruleDistinct `json:"distinctFrom,omitempty"`
	IdempotencyKey  string         `json:"idempotencyKey"`
}

type listRulesArgs struct {
	ActionID      string `json:"actionId"`
	Codename      string `json:"codename"`
	LaneKey       string `json:"laneKey"`
	RuleID        string `json:"ruleId"`
	Scene         string `json:"scene"`
	State         string `json:"state"`
	IncludeDetail bool   `json:"includeDetail"`
}

// decodeRuleArgs 严格解码（内嵌的 ruleFieldArgs 字段平铺在顶层）。
func decodeRuleArgs(raw json.RawMessage, out any) error {
	return jsonx.DecodeStrict(raw, out)
}

// ruleIdemKeyMaxRunes 与工具参数说明里的 maxLength 同一口径：按字符数，不按字节数。
const ruleIdemKeyMaxRunes = 120

func validRuleIdemKey(key string) bool {
	return strings.TrimSpace(key) != "" && utf8.RuneCountInString(key) <= ruleIdemKeyMaxRunes
}

// agentRuleTool 分发守则的六件工具。c 是调用身份：远程凭据，或「会话里的智能体」（localSessionAgent）。
//
// 守则层的拒绝（字段、上限、冲突、版本、权限）都发生在仓储落库之前，所以标成「没写入」：
// 内容派生的幂等键不会把这次拒绝记成永久结果——合并之后同样内容的重试要能重新判断，而不是回放旧的 rule_limit_reached。
func (a *App) agentRuleTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	out, err := a.dispatchRuleTool(ctx, c, name, raw)
	var refusal *ruleError
	if errors.As(err, &refusal) || errors.Is(err, errInvalidArguments) {
		return nil, unwrittenToolError{err}
	}
	if err == nil && sessiontools.IsRuleWrite(name) {
		a.auditRuleWrite(c, name, out)
	}
	return out, err
}

// auditRuleWrite 把一次落了库的守则写入记进审计（与记忆写入同一类）：守则会进入以后所有任务单，来历必须查得到。
// 重放不重复记。
func (a *App) auditRuleWrite(c agentCredential, tool string, out any) {
	raw, err := json.Marshal(out)
	if err != nil {
		return
	}
	var res struct {
		Rule     struct{ ID, OneLine string } `json:"rule"`
		Replayed bool                         `json:"replayed"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Replayed || res.Rule.ID == "" {
		return
	}
	summary := res.Rule.OneLine
	if !a.hasTeamPolicy() {
		summary = sessiontools.Canonical(tool) + " " + summary
	}
	if c.App != nil && c.App.InstallID != "" {
		summary = appAuditDetailForInstall(summary, c.App.InstallID)
	}
	a.auditMemoryWrite(c.Owner, callerSessionOf(c), "rule", res.Rule.ID, summary)
}

func (a *App) dispatchRuleTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	if a.rules == nil {
		return nil, errors.New("request_unavailable")
	}
	if name == sessiontools.ListRules {
		return a.listRulesTool(ctx, c.Owner, raw)
	}
	now := time.Now().UTC()
	switch name {
	case sessiontools.RecordRuleRecurrence:
		var p recordRuleRecurrenceArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) || p.RuleID == "" {
			return nil, errInvalidArguments
		}
		return a.recordRuleRecurrence(ctx, c, p, now)
	case sessiontools.WriteRule:
		var p writeRuleArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) {
			return nil, errInvalidArguments
		}
		in := p.input()
		return a.ruleCommit(ctx, c, name, p.IdempotencyKey, ruleKeyed(p), in.Sources, func(s *ruleSnapshot, writer ruleWriter) (any, error) {
			rule, err := s.create(in, writer, now)
			if err != nil {
				return nil, err
			}
			return writeResult(s, rule), nil
		})
	case sessiontools.UpdateRule:
		var p updateRuleArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) || p.RuleID == "" || p.ExpectedVersion == 0 {
			return nil, errInvalidArguments
		}
		in := p.input()
		return a.ruleCommit(ctx, c, name, p.IdempotencyKey, ruleKeyed(p), in.Sources, func(s *ruleSnapshot, writer ruleWriter) (any, error) {
			rule, err := s.update(p.RuleID, p.ExpectedVersion, in, writer, now)
			if err != nil {
				return nil, err
			}
			return writeResult(s, rule), nil
		})
	case sessiontools.MergeRules:
		var p mergeRulesArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) {
			return nil, errInvalidArguments
		}
		in := p.input()
		return a.ruleCommit(ctx, c, name, p.IdempotencyKey, ruleKeyed(p), in.Sources, func(s *ruleSnapshot, writer ruleWriter) (any, error) {
			rule, retired, err := s.merge(ruleMergeInput{IDs: p.RuleIDs, Expected: p.ExpectedVersions, ruleInput: in}, writer, now)
			if err != nil {
				return nil, err
			}
			return writeResult(s, rule, retired...), nil
		})
	case sessiontools.RetireRule:
		var p retireRuleArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) || p.RuleID == "" || p.ExpectedVersion == 0 {
			return nil, errInvalidArguments
		}
		return a.ruleCommit(ctx, c, name, p.IdempotencyKey, ruleKeyed(p), nil, func(s *ruleSnapshot, writer ruleWriter) (any, error) {
			rule, err := s.retire(p.RuleID, p.ExpectedVersion, p.Reason, now)
			if err != nil {
				return nil, err
			}
			return writeResult(s, rule), nil
		})
	case sessiontools.RestoreRule:
		var p restoreRuleArgs
		if err := decodeRuleArgs(raw, &p); err != nil || !validRuleIdemKey(p.IdempotencyKey) || p.RuleID == "" || p.ExpectedVersion == 0 {
			return nil, errInvalidArguments
		}
		return a.ruleCommit(ctx, c, name, p.IdempotencyKey, ruleKeyed(p), nil, func(s *ruleSnapshot, writer ruleWriter) (any, error) {
			rule, err := s.restore(p.RuleID, p.ExpectedVersion, p.DistinctFrom, now)
			if err != nil {
				return nil, err
			}
			return writeResult(s, rule), nil
		})
	}
	return nil, errors.New("unknown_tool")
}

// ruleKeyed 取「去掉幂等键之后的参数」做摘要：同键同参才算重放。
func ruleKeyed(p any) string {
	raw, _ := json.Marshal(p)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	delete(m, "idempotencyKey")
	return ruleArgsSHA(m)
}

// ruleIdemWho 是幂等键里的「写入方」：只用调用身份本身（会话编号或凭据编号），不依赖写入权限的判定结果，
// 这样「同一个键已有记录」可以在判定写入方与核验出处之前先查。
func ruleIdemWho(c agentCredential) string {
	if sid := callerSessionOf(c); sid != "" {
		return "session:" + sid
	}
	return "credential:" + c.ID
}

// ruleIdemKey 把写入方并进幂等键，并一律对整串取摘要：写入方编号很长，用 ":" 直接拼接还会有歧义
// （写入方 "a:b" + 键 "c" 与写入方 "a" + 键 "b:c" 拼出同一串）。摘要前先写明写入方编号的长度，拼法无歧义；
// 摘要定长（66 个字符），不会超出幂等表键列的宽度（VARCHAR(191)），也不会因截断撞键。
func ruleIdemKey(who, key string) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(len(who)) + ":" + who + key))
	return "h:" + hex.EncodeToString(sum[:])
}

// ruleCommit 是守则写入的唯一入口，顺序固定：
//  1. 同一写入方、同一个幂等键已有记录 → 直接回原结果（此后出处会话结束、写入方被收回权限，重试照样拿回原结果）；
//  2. 判定写入方；
//  3. 核验出处（sources 为空表示这次不动出处）；
//  4. 进仓储事务。
//
// 出处核验与写入方判定只在这里做，各工具分支不各自调——新增一件写工具时不会漏掉，也不会重复核验。
func (a *App) ruleCommit(
	ctx context.Context, c agentCredential, tool, key, sha string, sources []ruleSource, fn func(*ruleSnapshot, ruleWriter) (any, error),
) (any, error) {
	who := ruleIdemWho(c)
	webWriter, isWeb := ctx.Value(ruleWebWriterKey{}).(ruleWriter)
	if isWeb {
		who = "user:" + c.Owner
	}
	idemKey := ruleIdemKey(who, key)
	if raw, found, err := a.rules.Replay(ctx, c.Owner, &ruleIdem{Key: idemKey, Op: tool, ArgsSHA: sha}); err != nil {
		return nil, err
	} else if found {
		return replayedRuleResult(raw), nil
	}
	w := webWriter
	if !isWeb {
		var err error
		w, err = a.ruleWriterFor(ctx, c)
		if err != nil {
			return nil, err
		}
	}
	if err := a.verifyRuleSources(ctx, c.Owner, sources); err != nil {
		return nil, err
	}
	return a.ruleTx(ctx, c.Owner, w, tool, idemKey, sha, fn)
}

// ruleTx 进仓储事务。写入方已经并进 idemKey，两个写入方碰巧用了同一个键，不会互相重放对方的结果。
func (a *App) ruleTx(
	ctx context.Context, owner string, w ruleWriter, tool, idemKey, sha string, fn func(*ruleSnapshot, ruleWriter) (any, error),
) (any, error) {
	idem := &ruleIdem{Key: idemKey, Op: tool, ArgsSHA: sha}
	raw, replayed, err := a.rules.Tx(ctx, owner, idem, func(s *ruleSnapshot) (any, error) { return fn(s, w) })
	if err != nil {
		return nil, err
	}
	if !replayed {
		return json.RawMessage(raw), nil
	}
	return replayedRuleResult(raw), nil
}

// replayedRuleResult 是重放的回应：原结果加上 replayed=true。
func replayedRuleResult(raw json.RawMessage) any {
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return raw
	}
	out["replayed"] = true
	return out
}

func (a *App) listRulesTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var p listRulesArgs
	if err := decodeRuleArgs(raw, &p); err != nil {
		return nil, err
	}
	if p.Scene != "" && !validRuleScene(p.Scene) {
		return nil, errInvalidArguments
	}
	state := p.State
	if state == "" {
		state = "in_use"
	}
	switch state {
	case "in_use", "gated", "retired", "all":
	default:
		return nil, errInvalidArguments
	}
	snap, err := a.rules.Snapshot(ctx, owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	metadata, err := a.ruleListMetadata(ctx, owner, snap)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	var forLane any
	if p.LaneKey != "" {
		problems := []argcheck.Problem{}
		if p.ActionID == "" && p.Codename == "" {
			problems = append(problems, argcheck.Problem{Path: "actionId", Issue: "missing", Expected: "actionId or codename together with laneKey"})
		}
		if !validLaneKey(p.LaneKey) {
			problems = append(problems, argcheck.Problem{Path: "laneKey", Issue: "invalid", Expected: "a valid lane key"})
		}
		if p.RuleID != "" {
			problems = append(problems, argcheck.Problem{Path: "ruleId", Issue: "mutually_exclusive", Expected: "ruleId or laneKey, not both"})
		}
		if len(problems) > 0 {
			for _, tool := range sessiontools.RuleTools() {
				if tool.Name == sessiontools.ListRules {
					return nil, argcheck.NewError(tool.Arguments(), problems...)
				}
			}
		}
		task, resolveErr := a.resolveDossierTask(ctx, owner, dossierTarget{ActionID: p.ActionID, Codename: p.Codename})
		if resolveErr != nil {
			return nil, resolveErr
		}
		lane, found, readErr := a.dossier.GetLane(ctx, owner, task.ID, p.LaneKey)
		if readErr != nil {
			return nil, errors.New("request_unavailable")
		}
		if !found {
			return nil, errors.New("lane_not_found")
		}
		kind, target := laneRuleTarget(lane)
		block := renderRulesBlock(snap, target, rulesBlockTokenBudget)
		forLane = map[string]any{"kind": kind, "scenes": target.Scenes, "text": block.Text, "tokens": block.Tokens, "items": block.Items, "overflow": block.Overflow, "others": block.Others}
	}
	if p.RuleID != "" {
		// 点名取一条：不看场景与状态过滤，带补充说明与出处，写入回执里省掉的都在这里。
		idx, ok := snap.find(p.RuleID)
		if !ok {
			return nil, ruleNotFound(p.RuleID)
		}
		counts := countRules(snap)
		view := viewRule(snap.Rules[idx], true)
		view.Flags, view.LastInjected = metadata[view.ID].Flags, metadata[view.ID].LastInjected
		return map[string]any{
			"rules": []ruleView{view}, "inUse": counts.InUse, "gated": counts.Gated, "retired": counts.Retired,
			"limit": counts.Limit, "revision": snap.Revision,
		}, nil
	}
	rules := []ruleView{}
	for _, r := range snap.Rules {
		if p.Scene != "" && !slices.Contains(r.Scenes, p.Scene) {
			continue
		}
		if status := ruleStatus(r); state != "all" && status != state {
			continue
		}
		view := viewRule(r, p.IncludeDetail)
		view.Flags, view.LastInjected = metadata[r.ID].Flags, metadata[r.ID].LastInjected
		rules = append(rules, view)
	}
	counts := countRules(snap)
	result := map[string]any{
		"rules": rules, "inUse": counts.InUse, "gated": counts.Gated, "retired": counts.Retired,
		"limit": counts.Limit, "revision": snap.Revision,
	}
	if forLane != nil {
		result["forLane"] = forLane
	}
	return result, nil
}
