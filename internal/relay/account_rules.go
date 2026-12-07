package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// ── 账号守则（R-STORE）──────────────────────────────────────────────────
//
// 守则是账号记忆的第五类，但**单独一张表**：它是用户背书、要带进任务单的协作习惯，
// 不能与「提炼出来、可能错、默认关」的结论层共用开关与校验。
//
// 🔴 与结论层同一条红线：守则只当默认值，不当判据——调度链路一行都不许读。
//
// 约束全部挂在仓储入口（ruleRepo.Tx 里的 ruleSnapshot 变更函数），不挂调用方：
// 网页、MCP 与以后的任何入口走的是同一组函数，换一条承载校验也不会消失。

const (
	ruleStateActive  = "active"
	ruleStateRetired = "retired"

	// 数字与枚举（在用上限、字数、场景数、合并条数、场景编码）只有 sessiontools 一份，这里不再抄；
	// 在用上限只数「会被带上的」：已退役与「已由检查保证」的不计。
	// 下面只留 relay 自己的：出处条数、区分理由下限、候选条数、相近度门槛。
	ruleSourcesMax = 50
	// 一句话字符数 ≤60 ⇒ 估算 token ≤60 ≤64：Estimate(s) 永远不超过字符数（字母数字段按每 3 个算 1，
	// 空白不计），所以 64 的 token 上限由字符数上限蕴含，不在这里再算一遍。
	ruleDistinctReasonMinRunes = 4
	ruleCandidateLimit         = 5

	// ruleSimilarityThreshold 是同场景下「说的可能是同一件事」的字面相近度门槛。
	// 改它必须同时改 account_rules_test.go 里的期望——夹具钉住了 10-21 样本与「去掉一个词」的对照。
	ruleSimilarityThreshold = 0.30
)

func validRuleScene(s string) bool {
	for _, v := range sessiontools.RuleScenes {
		if v == s {
			return true
		}
	}
	return false
}

// 写入方：user 是用户本人（网页），host 是行动主持会话，agent 是其余的智能体（远程凭据、独立会话）。
const (
	ruleWriterUser  = "user"
	ruleWriterHost  = "host"
	ruleWriterAgent = "agent"
)

type ruleWriter = ext.RuleWriter

// ruleSource 是一条守则的出处：来自哪个会话或行动。写入时核验归属。
type ruleSource = ext.RuleSource

// ruleGate 是「由检查保证」的引用（R-GATE 写入与巡检；本路只存取、并据此判断是否在用）。
type ruleGate = ext.RuleGate

const (
	ruleGateOK     = "ok"
	ruleGateLapsed = "lapsed"
)

// AccountRule 是一条守则。
type AccountRule struct {
	ID            string       `json:"id"`
	Owner         string       `json:"-"`
	Seq           int          `json:"seq"`
	OneLine       string       `json:"oneLine"`
	Detail        string       `json:"detail,omitempty"`
	Scenes        []string     `json:"scenes"`
	Sources       []ruleSource `json:"sources"`
	State         string       `json:"state"`
	Gate          *ruleGate    `json:"gate,omitempty"`
	MergedInto    string       `json:"mergedInto,omitempty"`
	RetiredReason string       `json:"retiredReason,omitempty"`
	DerivedFrom   []string     `json:"derivedFrom,omitempty"`
	Version       uint64       `json:"version"`
	Writer        ruleWriter   `json:"writer"`
	CreatedAt     time.Time    `json:"createdAt"`
	UpdatedAt     time.Time    `json:"updatedAt"`
}

// inUse：会被带给智能体、并占用上限的那一档。
// 由检查保证且检查正常的不在用；检查已失效的恢复在用。
func (r AccountRule) inUse() bool {
	if r.State != ruleStateActive {
		return false
	}
	return r.Gate == nil || r.Gate.Status == ruleGateLapsed
}

func (r AccountRule) gated() bool {
	return r.State == ruleStateActive && r.Gate != nil && r.Gate.Status != ruleGateLapsed
}

// 事件种类。injected / recurred / gate_* 由后续几路写，表与读取在本路建好。
const (
	ruleEventConflictAck  = "conflict_ack"
	ruleEventMerged       = "merged"
	ruleEventRetired      = "retired"
	ruleEventRestored     = "restored"
	ruleEventInjected     = "injected"
	ruleEventRecurred     = "recurred"
	ruleEventGateLapsed   = "gate_lapsed"
	ruleEventGateRestored = "gate_restored"
)

type ruleEvent = ext.RuleEvent

// ruleAck 是 conflict_ack 事件的 detail：这一对被写入方明确区分过。
// 以 (一句话 + 场景) 的签名为准——任一方再改写这两样就作废，只改说明或出处不作废。
type ruleAck = ext.RuleAck

func ruleSignature(r AccountRule) string {
	scenes := append([]string(nil), r.Scenes...)
	sort.Strings(scenes)
	sum := sha256.Sum256([]byte(r.OneLine + "\x00" + strings.Join(scenes, ",")))
	return hex.EncodeToString(sum[:8])
}

// ── 相近度 ─────────────────────────────────────────────────────────────────

var ruleASCIIWord = regexp.MustCompile(`[a-z0-9]{2,}`)

// ruleTokens：小写后长度 ≥2 的 [a-z0-9] 词 ∪ 汉字串的相邻字对。确定、可测、不跑模型。
func ruleTokens(s string) map[string]struct{} {
	s = strings.ToLower(s)
	out := map[string]struct{}{}
	for _, w := range ruleASCIIWord.FindAllString(s, -1) {
		out[w] = struct{}{}
	}
	var run []rune
	flush := func() {
		for i := 0; i+1 < len(run); i++ {
			out[string(run[i:i+2])] = struct{}{}
		}
		run = run[:0]
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			run = append(run, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// ruleSimilarity 是重合系数 |A∩B| / min(|A|,|B|)（短句比 Jaccard 稳），并给出共同的词。
func ruleSimilarity(a, b string) (float64, []string) {
	ta, tb := ruleTokens(a), ruleTokens(b)
	shared := []string{}
	for k := range ta {
		if _, ok := tb[k]; ok {
			shared = append(shared, k)
		}
	}
	sort.Strings(shared)
	denom := min(len(ta), len(tb))
	if denom < 1 {
		denom = 1
	}
	return float64(len(shared)) / float64(denom), shared
}

// ── 错误 ───────────────────────────────────────────────────────────────────

const (
	ruleCodeLineRequired    = "rule_line_required"
	ruleCodeLineTooLong     = "rule_line_too_long"
	ruleCodeDetailTooLong   = "rule_detail_too_long"
	ruleCodeSceneRequired   = "rule_scene_required"
	ruleCodeSceneInvalid    = "rule_scene_invalid"
	ruleCodeSourceRequired  = "rule_source_required"
	ruleCodeSourceInvalid   = "rule_source_invalid"
	ruleCodeSourceNotFound  = "rule_source_not_found"
	ruleCodeSecretLike      = "secret_like_content"
	ruleCodeContentForbid   = "rule_content_forbidden"
	ruleCodeWriteNotAllowed = "rule_write_not_allowed"
	ruleCodeLimitReached    = "rule_limit_reached"
	ruleCodeConflict        = "rule_conflict"
	ruleCodeVersionConflict = "rule_version_conflict"
	ruleCodeNotFound        = "rule_not_found"
	ruleCodeRetired         = "rule_retired"
	ruleCodeNotRetired      = "rule_not_retired"
	ruleCodeMergeInvalid    = "rule_merge_invalid"
	ruleCodeDistinctInvalid = "rule_distinct_invalid"
	ruleCodeIdemReused      = "rule_idempotency_key_reused"
)

// ruleProblem 是一处不合要求：形态与 problems:[{field,reason,limit,current}] 一致，逐项列出。
type ruleProblem struct {
	Code    string   `json:"code"`
	Field   string   `json:"field,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Limit   int      `json:"limit,omitempty"`
	Current int      `json:"current,omitempty"`
	Allowed []string `json:"allowed,omitempty"`
}

type ruleCandidate struct {
	ID         string   `json:"id"`
	Seq        int      `json:"seq"`
	OneLine    string   `json:"oneLine"`
	Scenes     []string `json:"scenes"`
	Similarity float64  `json:"similarity"`
	Shared     []string `json:"shared"`
}

type ruleBrief struct {
	ID      string   `json:"id"`
	Seq     int      `json:"seq"`
	OneLine string   `json:"oneLine"`
	Scenes  []string `json:"scenes"`
}

type ruleMergePair struct {
	IDs        [2]string `json:"ids"`
	Similarity float64   `json:"similarity"`
}

type ruleRetireCandidate struct {
	ID  string `json:"id"`
	Seq int    `json:"seq"`
	// IdleStreak：连续几场行动没被带上，由复盘事实按事件算出。
	IdleStreak int `json:"idleStreak"`
}

// ruleError 是守则层拒绝的唯一形态：码 + 结构化事实（REST 体与 MCP 的 structuredContent 同一份）。
type ruleError struct {
	code            string
	problems        []ruleProblem
	currentVersion  *uint64
	ruleID          string
	limit, inUse    int
	mergeable       []ruleMergePair
	retireCandidate []ruleRetireCandidate
	candidates      []ruleCandidate
	sameScene       []ruleBrief
	inUseRules      []ruleBrief
	field           string
}

func (e *ruleError) Error() string { return e.code }

func (e *ruleError) detail() map[string]any {
	out := map[string]any{"error": e.code}
	if len(e.problems) > 0 {
		out["problems"] = e.problems
		if p := e.problems[0]; p.Field != "" {
			out["field"] = p.Field
		}
	}
	if e.field != "" {
		out["field"] = e.field
	}
	if e.ruleID != "" {
		out["ruleId"] = e.ruleID
	}
	if e.currentVersion != nil {
		out["currentVersion"] = *e.currentVersion
	}
	if e.code == ruleCodeLimitReached {
		out["limit"], out["inUse"] = e.limit, e.inUse
		out["mergeable"], out["retireCandidates"] = nonNilPairs(e.mergeable), nonNilRetire(e.retireCandidate)
		out["inUseRules"] = e.inUseRules
	}
	if e.code == ruleCodeConflict {
		out["candidates"], out["sameScene"] = e.candidates, e.sameScene
	}
	return out
}

func nonNilPairs(v []ruleMergePair) []ruleMergePair {
	if v == nil {
		return []ruleMergePair{}
	}
	return v
}

func nonNilRetire(v []ruleRetireCandidate) []ruleRetireCandidate {
	if v == nil {
		return []ruleRetireCandidate{}
	}
	return v
}

// hint 是交给智能体的一句话：哪里不对、怎么改。
func (e *ruleError) hint() string {
	switch e.code {
	case ruleCodeLineRequired:
		return "oneLine 不能为空：用一句智能体读了就能照做的话。"
	case ruleCodeLineTooLong:
		return fmt.Sprintf("oneLine 最多 %d 个字符，你给了 %d 个。细节放进 detail。", sessiontools.RuleLineMaxRunes, e.problemCurrent(e.code))
	case ruleCodeDetailTooLong:
		return fmt.Sprintf("detail 最多 %d 个字符，你给了 %d 个。", sessiontools.RuleDetailMaxRunes, e.problemCurrent(e.code))
	case ruleCodeSceneRequired:
		return fmt.Sprintf("scenes 要给 1–%d 个场景，可选：%s。", sessiontools.RuleScenesMax, strings.Join(sessiontools.RuleScenes, " / "))
	case ruleCodeSceneInvalid:
		return fmt.Sprintf("scenes 只能从 %s 里选，最多 %d 个，不能重复。", strings.Join(sessiontools.RuleScenes, " / "), sessiontools.RuleScenesMax)
	case ruleCodeSourceRequired:
		return "sources 至少要有一处出处（来自哪个会话或对话）。"
	case ruleCodeSourceInvalid:
		return fmt.Sprintf("sources 里每一处要写 kind 和 id（kind 只能取工具参数里列出的两种），最多 %d 处，不能重复。", ruleSourcesMax)
	case ruleCodeSourceNotFound:
		return "sources 里有的会话或对话不属于这个账号，或已经不存在。换成这个账号自己的。"
	case ruleCodeSecretLike:
		return "内容里含有密钥形态的文本，整体拒收。守则里不要写凭据。"
	case ruleCodeContentForbid:
		return "内容里含有看不见的控制字符、格式字符（零宽、方向控制、行分隔等），或 HTML 注释的 <!-- / -->。守则要原样写进任务单，请改成纯文本，problems 里逐项列出了位置。"
	case ruleCodeWriteNotAllowed:
		return "成员不能写守则：守则会进入以后所有任务单。觉得哪条该改，写进报告交给主持。"
	case ruleCodeLimitReached:
		return fmt.Sprintf("在用的守则已满 %d 条。按 mergeable 合并相近的，或退役用不上的，不要删别的条目腾位置。", e.limit)
	case ruleCodeConflict:
		return "同场景里有说法相近的守则。读 candidates 与 sameScene：说的是一件事就 merge_rules；你这条写得不准就改写再写；确实不是一回事，在 distinctFrom 里写一句理由。"
	case ruleCodeVersionConflict:
		if e.currentVersion != nil {
			return fmt.Sprintf("这条守则在你读过之后被改过（现在是第 %d 版）。重新用 list_rules 读一遍再改。", *e.currentVersion)
		}
		return "这条守则在你读过之后被改过。重新用 list_rules 读一遍再改。"
	case ruleCodeNotFound:
		return "没有找到这条守则，或它不属于这个账号。"
	case ruleCodeRetired:
		return "这条守则已退役，改不了。要继续用先 restore_rule。"
	case ruleCodeNotRetired:
		return "这条守则没有退役，不需要恢复。"
	case ruleCodeMergeInvalid:
		return fmt.Sprintf("ruleIds 要给 %d–%d 条不同的在用守则，并为每一条带上 expectedVersions。", sessiontools.RuleMergeMin, sessiontools.RuleMergeMax)
	case ruleCodeDistinctInvalid:
		return fmt.Sprintf("distinctFrom 里每一项要写 ruleId 和至少 %d 个字的理由，ruleId 必须是一条现有的在用守则。", ruleDistinctReasonMinRunes)
	case ruleCodeIdemReused:
		return "这个 idempotencyKey 已经用在内容不同的另一次调用上。换一个新的键。"
	}
	return ""
}

func (e *ruleError) problemCurrent(code string) int {
	for _, p := range e.problems {
		if p.Code == code {
			return p.Current
		}
	}
	return 0
}

func ruleProblems(ps []ruleProblem) *ruleError {
	return &ruleError{code: ps[0].Code, problems: ps}
}

func ruleNotFound(id string) *ruleError { return &ruleError{code: ruleCodeNotFound, ruleID: id} }

func ruleVersionConflict(id string, current uint64) *ruleError {
	return &ruleError{code: ruleCodeVersionConflict, ruleID: id, currentVersion: &current}
}

// ── 输入与校验 ─────────────────────────────────────────────────────────────

// ruleInput 是新建与改写共用的字段集。指针 / nil 表示「没给」（改写时不动）。
type ruleInput struct {
	OneLine *string
	Detail  *string
	Scenes  []string
	Sources []ruleSource
	// 改写：Scenes / Sources 非 nil 即替换。
	DistinctFrom []ruleDistinct
	DerivedFrom  []string
}

type ruleDistinct struct {
	RuleID string `json:"ruleId"`
	Reason string `json:"reason"`
}

func collapseSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// validateRuleFields 把一条（已合并好的）守则的字段一次校验完，逐项列出（I2）。
func validateRuleFields(oneLine, detail string, scenes []string, sources []ruleSource) []ruleProblem {
	var ps []ruleProblem
	if oneLine == "" {
		ps = append(ps, ruleProblem{Code: ruleCodeLineRequired, Field: "oneLine", Reason: "empty"})
	} else if n := utf8.RuneCountInString(oneLine); n > sessiontools.RuleLineMaxRunes {
		ps = append(ps, ruleProblem{Code: ruleCodeLineTooLong, Field: "oneLine", Reason: "too_long", Limit: sessiontools.RuleLineMaxRunes, Current: n})
	}
	if n := utf8.RuneCountInString(detail); n > sessiontools.RuleDetailMaxRunes {
		ps = append(ps, ruleProblem{Code: ruleCodeDetailTooLong, Field: "detail", Reason: "too_long", Limit: sessiontools.RuleDetailMaxRunes, Current: n})
	}
	switch {
	case len(scenes) == 0:
		ps = append(ps, ruleProblem{Code: ruleCodeSceneRequired, Field: "scenes", Reason: "empty", Allowed: sessiontools.RuleScenes})
	case len(scenes) > sessiontools.RuleScenesMax:
		ps = append(ps, ruleProblem{Code: ruleCodeSceneInvalid, Field: "scenes", Reason: "too_many", Limit: sessiontools.RuleScenesMax, Current: len(scenes)})
	default:
		seen := map[string]bool{}
		for i, s := range scenes {
			field := fmt.Sprintf("scenes[%d]", i)
			switch {
			case !validRuleScene(s):
				ps = append(ps, ruleProblem{Code: ruleCodeSceneInvalid, Field: field, Reason: "not_allowed", Allowed: sessiontools.RuleScenes})
			case seen[s]:
				ps = append(ps, ruleProblem{Code: ruleCodeSceneInvalid, Field: field, Reason: "duplicate"})
			}
			seen[s] = true
		}
	}
	switch {
	case len(sources) == 0:
		ps = append(ps, ruleProblem{Code: ruleCodeSourceRequired, Field: "sources", Reason: "empty"})
	case len(sources) > ruleSourcesMax:
		ps = append(ps, ruleProblem{Code: ruleCodeSourceInvalid, Field: "sources", Reason: "too_many", Limit: ruleSourcesMax, Current: len(sources)})
	default:
		seen := map[string]bool{}
		for i, s := range sources {
			field := fmt.Sprintf("sources[%d]", i)
			key := s.Kind + "\x00" + s.ID
			switch {
			case s.Kind != "action" || strings.TrimSpace(s.ID) == "" || len(s.ID) > 191:
				ps = append(ps, ruleProblem{Code: ruleCodeSourceInvalid, Field: field, Reason: "bad_value", Allowed: []string{"action"}})
			case seen[key]:
				ps = append(ps, ruleProblem{Code: ruleCodeSourceInvalid, Field: field, Reason: "duplicate"})
			}
			seen[key] = true
		}
	}
	// 守则会被原样拼进任务单：看不见的字符与 HTML 注释界定符能把别的内容藏进去或截断前后文，入库入口拒收。
	ps = append(ps, forbiddenRuleContent("oneLine", oneLine, false)...)
	ps = append(ps, forbiddenRuleContent("detail", detail, true)...)
	for i, src := range sources {
		ps = append(ps, forbiddenRuleContent(fmt.Sprintf("sources[%d].id", i), strings.TrimSpace(src.ID), false)...)
		ps = append(ps, forbiddenRuleContent(fmt.Sprintf("sources[%d].label", i), collapseSpaces(src.Label), false)...)
	}
	// 守则会被换一台机器读出来、写进任务单：含密钥形态的文字整体拒收（与行动档案同一条扫描）。
	if scanDossierText(oneLine) != nil {
		ps = append(ps, ruleProblem{Code: ruleCodeSecretLike, Field: "oneLine", Reason: "secret_like"})
	}
	if scanDossierText(detail) != nil {
		ps = append(ps, ruleProblem{Code: ruleCodeSecretLike, Field: "detail", Reason: "secret_like"})
	}
	return ps
}

// forbiddenRuleContent 找出一段文字里不许入库的东西：非法 UTF-8、控制字符、格式字符（零宽 / 方向控制 / 字节序标记等）、
// 行与段分隔符（U+2028 / U+2029），以及 HTML 注释的 <!-- 和 -->。multiline 为真时允许换行与制表（补充说明可以分行）。
// 每一类各报一项（同一字段同一原因只出现一次），Reason 里不回显原文，避免把不可见字符再带回应答。
func forbiddenRuleContent(field, text string, multiline bool) []ruleProblem {
	if text == "" {
		return nil
	}
	var ps []ruleProblem
	add := func(reason string) {
		ps = append(ps, ruleProblem{Code: ruleCodeContentForbid, Field: field, Reason: reason})
	}
	if !utf8.ValidString(text) {
		add("invalid_utf8")
	}
	var control, format, separator bool
	for _, r := range text {
		switch {
		case r == utf8.RuneError:
		case multiline && (r == '\n' || r == '\t'):
		case unicode.Is(unicode.Cc, r):
			control = true
		case unicode.Is(unicode.Cf, r):
			format = true
		case unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			separator = true
		}
	}
	if control {
		add("control_char")
	}
	if format {
		add("format_char")
	}
	if separator {
		add("line_separator")
	}
	if strings.Contains(text, "<!--") || strings.Contains(text, "-->") {
		add("html_comment")
	}
	return ps
}

func sortedScenes(scenes []string) []string {
	out := append([]string{}, scenes...)
	sort.SliceStable(out, func(i, j int) bool { return ruleSceneRank(out[i]) < ruleSceneRank(out[j]) })
	return out
}

func ruleSceneRank(s string) int {
	for i, v := range sessiontools.RuleScenes {
		if v == s {
			return i
		}
	}
	return len(sessiontools.RuleScenes)
}

// ── 一个账号的全部守则：变更的纯函数核 ────────────────────────────────────

// ruleSnapshot 是一个账号全部守则 + 元数据 + 区分记录的快照。仓储在账号串行化下读出它、
// 交给变更函数改、再把差异原子落库——内存实现与 MySQL 实现共用同一份变更逻辑，语义不可能走样。
type ruleSnapshot struct {
	Owner    string
	Revision uint64
	NextSeq  int
	Rules    []AccountRule
	// Acks 是仍然记着的 conflict_ack 事件的 detail（按所属规则索引），用来判断一对是否已被区分。
	acks map[string][]ruleAck
	// 本次变更产出，由仓储落库。
	changed []AccountRule
	events  []ruleEvent
	dirty   bool
}

func (s *ruleSnapshot) find(id string) (int, bool) {
	for i := range s.Rules {
		if s.Rules[i].ID == id {
			return i, true
		}
	}
	return -1, false
}

func (s *ruleSnapshot) inUseCount() int {
	n := 0
	for _, r := range s.Rules {
		if r.inUse() {
			n++
		}
	}
	return n
}

func (s *ruleSnapshot) put(r AccountRule) {
	if i, ok := s.find(r.ID); ok {
		s.Rules[i] = r
	} else {
		s.Rules = append(s.Rules, r)
	}
	for i := range s.changed {
		if s.changed[i].ID == r.ID {
			s.changed[i] = r
			s.dirty = true
			return
		}
	}
	s.changed = append(s.changed, r)
	s.dirty = true
}

func (s *ruleSnapshot) emit(e ruleEvent) { s.events = append(s.events, e); s.dirty = true }

// acked：这一对（以当前内容为准）是否已被写入方明确区分过。
func (s *ruleSnapshot) acked(a, b AccountRule) bool {
	for _, ack := range s.acks[a.ID] {
		if ack.Other == b.ID && ack.SigSelf == ruleSignature(a) && ack.SigOther == ruleSignature(b) {
			return true
		}
	}
	for _, ack := range s.acks[b.ID] {
		if ack.Other == a.ID && ack.SigSelf == ruleSignature(b) && ack.SigOther == ruleSignature(a) {
			return true
		}
	}
	return false
}

func sharesScene(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

// conflictsFor 找出与 cand 同场景、字面相近度达标且没被区分过的现有守则。
// 范围含「已由检查保证」的——说法相反的检查保证同样要处理。
// skip 里的 id（自己、被合并的来源）不参与。
func (s *ruleSnapshot) conflictsFor(cand AccountRule, skip map[string]bool) []ruleCandidate {
	out := []ruleCandidate{}
	for _, other := range s.Rules {
		if other.State != ruleStateActive || skip[other.ID] || !sharesScene(cand.Scenes, other.Scenes) {
			continue
		}
		sim, shared := ruleSimilarity(cand.OneLine, other.OneLine)
		if sim < ruleSimilarityThreshold || s.acked(cand, other) {
			continue
		}
		out = append(out, ruleCandidate{ID: other.ID, Seq: other.Seq, OneLine: other.OneLine, Scenes: other.Scenes, Similarity: round2(sim), Shared: shared})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		return out[i].Seq < out[j].Seq
	})
	return out
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

func (s *ruleSnapshot) sameScene(scenes []string, skip map[string]bool) []ruleBrief {
	out := []ruleBrief{}
	for _, r := range s.Rules {
		if r.State == ruleStateActive && !skip[r.ID] && sharesScene(scenes, r.Scenes) {
			out = append(out, ruleBrief{ID: r.ID, Seq: r.Seq, OneLine: r.OneLine, Scenes: r.Scenes})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out
}

// limitError 在「在用」会因这次变更变多且超过上限时给出 rule_limit_reached：附上同场景相近度最高的前几对
// 和待退役候选，让写入方知道合并谁、退役谁，而不是删别的条目腾位置。
func (s *ruleSnapshot) limitError(after, before int) *ruleError {
	if after <= sessiontools.RuleInUseLimit || after <= before {
		return nil
	}
	e := &ruleError{code: ruleCodeLimitReached, limit: sessiontools.RuleInUseLimit, inUse: before}
	e.inUseRules = []ruleBrief{}
	var inUse []AccountRule
	for _, r := range s.Rules {
		if r.inUse() {
			inUse = append(inUse, r)
			e.inUseRules = append(e.inUseRules, ruleBrief{ID: r.ID, Seq: r.Seq, OneLine: r.OneLine, Scenes: r.Scenes})
		}
	}
	for i := range inUse {
		for j := i + 1; j < len(inUse); j++ {
			if !sharesScene(inUse[i].Scenes, inUse[j].Scenes) {
				continue
			}
			sim, _ := ruleSimilarity(inUse[i].OneLine, inUse[j].OneLine)
			if sim <= 0 {
				continue // 同场景但一个共同的词都没有的不算「可合并」，别拿它们凑数。
			}
			e.mergeable = append(e.mergeable, ruleMergePair{IDs: [2]string{inUse[i].ID, inUse[j].ID}, Similarity: round2(sim)})
		}
	}
	sort.SliceStable(e.mergeable, func(i, j int) bool { return e.mergeable[i].Similarity > e.mergeable[j].Similarity })
	if len(e.mergeable) > ruleCandidateLimit {
		e.mergeable = e.mergeable[:ruleCandidateLimit]
	}
	// inUseRules 是全部在用条目的一句话：上限满了，写入方要能直接挑出合并或退役谁，不必再读一遍。
	// retireCandidates（待退役）由复盘事实按注入事件算出，注入事件由后面几路写入；本路还没有这份数据，
	// 如实给空数组，不拿「编号最小的几条」冒充候选。
	return e
}

// distinctReasonProblems 让「不是一回事」的理由过与正文同一道内容检查：理由会进事件记录和审计，不能夹带看不见的字符或注释界定符。
func distinctReasonProblems(items []ruleDistinct) []ruleProblem {
	var ps []ruleProblem
	for i, d := range items {
		ps = append(ps, forbiddenRuleContent(fmt.Sprintf("distinctFrom[%d].reason", i), collapseSpaces(d.Reason), false)...)
	}
	return ps
}

// resolveDistinct 校验 distinctFrom：每一项指向一条现有在用守则、理由够长。
func (s *ruleSnapshot) resolveDistinct(items []ruleDistinct, skip map[string]bool) (map[string]string, *ruleError) {
	out := map[string]string{}
	for i, d := range items {
		reason := collapseSpaces(d.Reason)
		idx, ok := s.find(d.RuleID)
		if !ok || s.Rules[idx].State != ruleStateActive || skip[d.RuleID] || utf8.RuneCountInString(reason) < ruleDistinctReasonMinRunes {
			return nil, &ruleError{code: ruleCodeDistinctInvalid, field: fmt.Sprintf("distinctFrom[%d]", i), ruleID: d.RuleID}
		}
		out[d.RuleID] = reason
	}
	return out, nil
}

// settleConflicts：有未处理候选就拒；候选都被 distinctFrom 区分过则记 conflict_ack。
// self 是已经带好 id / version 的新内容（新建时 version 是将要落库的版本）。
func (s *ruleSnapshot) settleConflicts(self AccountRule, skip map[string]bool, distinct map[string]string, now time.Time) *ruleError {
	cands := s.conflictsFor(self, skip)
	var rest []ruleCandidate
	for _, c := range cands {
		if _, ok := distinct[c.ID]; !ok {
			rest = append(rest, c)
		}
	}
	if len(rest) > 0 {
		return &ruleError{code: ruleCodeConflict, candidates: rest, sameScene: s.sameScene(self.Scenes, skip)}
	}
	ids := make([]string, 0, len(distinct))
	for id := range distinct {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		idx, _ := s.find(id)
		other := s.Rules[idx]
		ack := ruleAck{Other: other.ID, SigSelf: ruleSignature(self), SigOther: ruleSignature(other), Reason: distinct[id]}
		raw, _ := json.Marshal(ack)
		s.emit(ruleEvent{RuleID: self.ID, RuleVersion: self.Version, Kind: ruleEventConflictAck, Detail: raw, At: now})
		s.acks[self.ID] = append(s.acks[self.ID], ack)
	}
	return nil
}

func newRuleID() string { return "rule_" + uuid.NewString() }

// create 新建一条守则（I1 I2 I3）。校验顺序：字段 → 区分项 → 上限 → 冲突。
func (s *ruleSnapshot) create(in ruleInput, w ruleWriter, now time.Time) (AccountRule, error) {
	oneLine, detail := "", ""
	if in.OneLine != nil {
		oneLine = collapseSpaces(*in.OneLine)
	}
	if in.Detail != nil {
		detail = strings.TrimSpace(*in.Detail)
	}
	scenes := sortedScenes(in.Scenes)
	ps := append(validateRuleFields(oneLine, detail, in.Scenes, in.Sources), distinctReasonProblems(in.DistinctFrom)...)
	if len(ps) > 0 {
		return AccountRule{}, ruleProblems(ps)
	}
	distinct, err := s.resolveDistinct(in.DistinctFrom, nil)
	if err != nil {
		return AccountRule{}, err
	}
	if e := s.limitError(s.inUseCount()+1, s.inUseCount()); e != nil {
		return AccountRule{}, e
	}
	rule := AccountRule{
		ID: newRuleID(), Owner: s.Owner, Seq: s.NextSeq, OneLine: oneLine, Detail: detail, Scenes: scenes,
		Sources: normalizeSources(in.Sources, now), State: ruleStateActive, DerivedFrom: in.DerivedFrom, Version: 1, Writer: w,
		CreatedAt: now, UpdatedAt: now,
	}
	if e := s.settleConflicts(rule, nil, distinct, now); e != nil {
		s.events = nil
		return AccountRule{}, e
	}
	s.NextSeq++
	s.Revision++
	s.put(rule)
	return rule, nil
}

func normalizeSources(in []ruleSource, now time.Time) []ruleSource {
	out := make([]ruleSource, len(in))
	for i, src := range in {
		src.ID = strings.TrimSpace(src.ID)
		src.Label = textx.TruncRunes(collapseSpaces(src.Label), 120)
		if src.At.IsZero() {
			src.At = now
		}
		out[i] = src
	}
	return out
}

// update 改写一条守则（只动给出的字段）。expected 必须等于当前版本。
func (s *ruleSnapshot) update(id string, expected uint64, in ruleInput, w ruleWriter, now time.Time) (AccountRule, error) {
	idx, ok := s.find(id)
	if !ok {
		return AccountRule{}, ruleNotFound(id)
	}
	cur := s.Rules[idx]
	if cur.Version != expected {
		return AccountRule{}, ruleVersionConflict(id, cur.Version)
	}
	if cur.State != ruleStateActive {
		return AccountRule{}, &ruleError{code: ruleCodeRetired, ruleID: id}
	}
	next := cur
	next.Scenes = append([]string(nil), cur.Scenes...)
	if in.OneLine != nil {
		next.OneLine = collapseSpaces(*in.OneLine)
	}
	if in.Detail != nil {
		next.Detail = strings.TrimSpace(*in.Detail)
	}
	if in.Scenes != nil {
		next.Scenes = in.Scenes
	}
	if in.Sources != nil {
		next.Sources = in.Sources
	}
	if ps := append(validateRuleFields(next.OneLine, next.Detail, next.Scenes, next.Sources), distinctReasonProblems(in.DistinctFrom)...); len(ps) > 0 {
		return AccountRule{}, ruleProblems(ps)
	}
	next.Scenes = sortedScenes(next.Scenes)
	if in.Sources != nil {
		next.Sources = normalizeSources(in.Sources, now)
	}
	skip := map[string]bool{id: true}
	distinct, err := s.resolveDistinct(in.DistinctFrom, skip)
	if err != nil {
		return AccountRule{}, err
	}
	next.Version, next.UpdatedAt = cur.Version+1, now
	// 一句话与场景没动，就不重算相近度：既有的并存（含被区分过的）不因改说明而重新被拦。
	if ruleSignature(next) != ruleSignature(cur) || len(distinct) > 0 {
		if e := s.settleConflicts(next, skip, distinct, now); e != nil {
			s.events = nil
			return AccountRule{}, e
		}
	}
	next.Writer = w
	s.Revision++
	s.put(next)
	return next, nil
}

// retire 退役一条守则（可恢复，所以不走预览确认）。
func (s *ruleSnapshot) retire(id string, expected uint64, reason string, now time.Time) (AccountRule, error) {
	idx, ok := s.find(id)
	if !ok {
		return AccountRule{}, ruleNotFound(id)
	}
	cur := s.Rules[idx]
	if cur.Version != expected {
		return AccountRule{}, ruleVersionConflict(id, cur.Version)
	}
	if cur.State != ruleStateActive {
		return AccountRule{}, &ruleError{code: ruleCodeRetired, ruleID: id}
	}
	reason = collapseSpaces(reason)
	if ps := forbiddenRuleContent("reason", reason, false); len(ps) > 0 {
		return AccountRule{}, ruleProblems(ps)
	}
	cur.State, cur.RetiredReason = ruleStateRetired, textx.TruncRunes(reason, 500)
	cur.Version, cur.UpdatedAt = cur.Version+1, now
	s.Revision++
	s.put(cur)
	s.emit(ruleEvent{RuleID: cur.ID, RuleVersion: cur.Version, Kind: ruleEventRetired, At: now})
	return cur, nil
}

// restore 恢复一条已退役的守则：过上限与冲突检查，和新建走同一组校验（I3 恢复路径单独一例）。
func (s *ruleSnapshot) restore(id string, expected uint64, items []ruleDistinct, now time.Time) (AccountRule, error) {
	idx, ok := s.find(id)
	if !ok {
		return AccountRule{}, ruleNotFound(id)
	}
	cur := s.Rules[idx]
	if cur.Version != expected {
		return AccountRule{}, ruleVersionConflict(id, cur.Version)
	}
	if cur.State != ruleStateRetired {
		return AccountRule{}, &ruleError{code: ruleCodeNotRetired, ruleID: id}
	}
	next := cur
	next.State, next.MergedInto, next.RetiredReason = ruleStateActive, "", ""
	next.Version, next.UpdatedAt = cur.Version+1, now
	skip := map[string]bool{id: true}
	if ps := distinctReasonProblems(items); len(ps) > 0 {
		return AccountRule{}, ruleProblems(ps)
	}
	distinct, err := s.resolveDistinct(items, skip)
	if err != nil {
		return AccountRule{}, err
	}
	if e := s.limitError(s.inUseCount()+1, s.inUseCount()); e != nil {
		return AccountRule{}, e
	}
	if e := s.settleConflicts(next, skip, distinct, now); e != nil {
		return AccountRule{}, e
	}
	s.Revision++
	s.put(next)
	s.emit(ruleEvent{RuleID: next.ID, RuleVersion: next.Version, Kind: ruleEventRestored, At: now})
	return next, nil
}

type ruleMergeInput struct {
	IDs      []string
	Expected map[string]uint64
	ruleInput
}

// merge 把 2–5 条在用守则并成一条新的：来源退役并指向新条目（可恢复）。
// 场景默认取并集、出处取并集；注入历史不迁移，merged 事件把旧 id 指向新 id（复盘沿 merged_into 链取）。
func (s *ruleSnapshot) merge(in ruleMergeInput, w ruleWriter, now time.Time) (AccountRule, []AccountRule, error) {
	if len(in.IDs) < sessiontools.RuleMergeMin || len(in.IDs) > sessiontools.RuleMergeMax {
		return AccountRule{}, nil, &ruleError{code: ruleCodeMergeInvalid, field: "ruleIds"}
	}
	skip := map[string]bool{}
	var sources []AccountRule
	for _, id := range in.IDs {
		if skip[id] {
			return AccountRule{}, nil, &ruleError{code: ruleCodeMergeInvalid, field: "ruleIds", ruleID: id}
		}
		skip[id] = true
		idx, ok := s.find(id)
		if !ok {
			return AccountRule{}, nil, ruleNotFound(id)
		}
		src := s.Rules[idx]
		want, given := in.Expected[id]
		if !given {
			return AccountRule{}, nil, &ruleError{code: ruleCodeMergeInvalid, field: "expectedVersions", ruleID: id}
		}
		if src.Version != want {
			return AccountRule{}, nil, ruleVersionConflict(id, src.Version)
		}
		if src.State != ruleStateActive {
			return AccountRule{}, nil, &ruleError{code: ruleCodeRetired, ruleID: id}
		}
		sources = append(sources, src)
	}
	oneLine, detail := "", ""
	if in.OneLine != nil {
		oneLine = collapseSpaces(*in.OneLine)
	}
	if in.Detail != nil {
		detail = strings.TrimSpace(*in.Detail)
	}
	scenes, srcs := in.Scenes, in.Sources
	if scenes == nil {
		seen := map[string]bool{}
		for _, r := range sources {
			for _, sc := range r.Scenes {
				if !seen[sc] {
					seen[sc] = true
					scenes = append(scenes, sc)
				}
			}
		}
	}
	if srcs == nil {
		seen := map[string]bool{}
		for _, r := range sources {
			for _, sc := range r.Sources {
				if k := sc.Kind + "\x00" + sc.ID; !seen[k] {
					seen[k] = true
					srcs = append(srcs, sc)
				}
			}
		}
	}
	if ps := append(validateRuleFields(oneLine, detail, scenes, srcs), distinctReasonProblems(in.DistinctFrom)...); len(ps) > 0 {
		return AccountRule{}, nil, ruleProblems(ps)
	}
	distinct, err := s.resolveDistinct(in.DistinctFrom, skip)
	if err != nil {
		return AccountRule{}, nil, err
	}
	before := s.inUseCount()
	after := before + 1
	for _, r := range sources {
		if r.inUse() {
			after--
		}
	}
	if e := s.limitError(after, before); e != nil {
		return AccountRule{}, nil, e
	}
	merged := AccountRule{
		ID: newRuleID(), Owner: s.Owner, Seq: s.NextSeq, OneLine: oneLine, Detail: detail, Scenes: sortedScenes(scenes),
		Sources: normalizeSources(srcs, now), State: ruleStateActive, Version: 1, Writer: w, CreatedAt: now, UpdatedAt: now,
	}
	if e := s.settleConflicts(merged, skip, distinct, now); e != nil {
		s.events = nil
		return AccountRule{}, nil, e
	}
	s.NextSeq++
	s.Revision++
	s.put(merged)
	retired := make([]AccountRule, 0, len(sources))
	for _, src := range sources {
		src.State, src.MergedInto, src.Version, src.UpdatedAt = ruleStateRetired, merged.ID, src.Version+1, now
		s.put(src)
		raw, _ := json.Marshal(map[string]string{"into": merged.ID})
		s.emit(ruleEvent{RuleID: src.ID, RuleVersion: src.Version, Kind: ruleEventMerged, Detail: raw, At: now})
		retired = append(retired, src)
	}
	return merged, retired, nil
}

// ── 仓储口 ─────────────────────────────────────────────────────────────────

// ruleIdem 是写类工具的幂等声明：同键同参重放回原结果，同键异参拒绝。
type ruleIdem = ext.RuleIdem

// ruleIdemRetention：幂等记录留多久。超过的在该账号下一次写入时顺手清掉，重放窗口以此为界。
const ruleIdemRetention = 7 * 24 * time.Hour

// ruleIdemPruneBatch：一次写入最多清掉多少条过期记录，免得一次事务拖得太长。
const ruleIdemPruneBatch = 100

type ruleRepo interface {
	AppendEvents(ctx context.Context, owner string, events []ruleEvent) error
	// Tx 在该账号的串行化下读出全部守则，交给 fn 改；fn 成功且有改动时原子落库。
	// 带 idem 时，同键同参的重放直接回上次的响应（replayed=true），同键异参回 rule_idempotency_key_reused。
	Tx(ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error)) (resp json.RawMessage, replayed bool, err error)
	// Replay 只读地查一个幂等键：同键同参且没过期就回上次的响应（found=true）；同键异参回 rule_idempotency_key_reused；
	// 没有记录、或记录已过期回 found=false。不加锁、不改库；真正的去重仍以 Tx 里加锁后的那次查询为准。
	Replay(ctx context.Context, owner string, idem *ruleIdem) (resp json.RawMessage, found bool, err error)
	// Snapshot 只读。
	Snapshot(ctx context.Context, owner string) (*ruleSnapshot, error)
	// Events 读某账号的事件（按时间正序），kind 空 = 全部。
	Events(ctx context.Context, owner, kind string) ([]ruleEvent, error)
	// DeleteOwner 注销账号：内存实现清掉该账号；有库时由 accountDeletionTables 统一清，这里什么都不做。
	DeleteOwner(owner string)
}

func newRuleSnapshot(owner string) *ruleSnapshot {
	return &ruleSnapshot{Owner: owner, NextSeq: 1, acks: map[string][]ruleAck{}}
}

func ruleArgsSHA(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
