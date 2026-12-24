package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

// 账号派发的分档策略。
//
// 用户把「哪类活派给哪家的哪个模型、想多深」存进账号；派会话 / 新建行动时带上 tier（或不带，用账号默认档位）
// 就按它预填。纪律与模型 / 深度一脉相承（model_options.go、action_effort.go）：
//   - 档位里存的是原名，不在存的时候校验「当下是否可选」——可用性随机器而变，存的时候没法判；
//   - 派发时分档里的智能体 / 模型 / 深度在这台机器上不可选 → 明确拒绝（tier_option_unavailable，带下一步），
//     绝不悄悄换成默认；
//   - 显式给的 agent / model / effort 永远优先于分档，分档优先于账号默认档位，最后才是智能体自己的默认；
//   - 没存过策略 = 空配置，沿用智能体默认；推荐五档仅供用户主动设置。

// 旧版五个 key 仅用于兼容存量与推荐模板；账号档位的 key 不再是闭词表。
const (
	tierImplement = "implement"
	tierDesign    = "design"
	tierReview    = "review"
	tierChore     = "chore"
	tierCopy      = "copy"
)

// dispatchTierKeys 只定义推荐模板的初始顺序。
var dispatchTierKeys = []string{tierImplement, tierDesign, tierReview, tierChore, tierCopy}

// dispatchTierDefaultLabels 是各任务类型默认显示名（用户可改）。
var dispatchTierDefaultLabels = map[string]string{
	tierImplement: "实现",
	tierDesign:    "设计与排障",
	tierReview:    "评审与决策",
	tierChore:     "杂活",
	tierCopy:      "文案",
}

// 旧五档 label 为空时网页仍做本地化；名称选择须与中英文界面显示一致。
var dispatchTierEnglishLabels = map[string]string{
	tierImplement: "Implementation", tierDesign: "Design & troubleshooting",
	tierReview: "Review & decisions", tierChore: "Chores", tierCopy: "Copywriting",
}

const (
	dispatchTierLabelMaxRunes       = 40
	dispatchTierDescriptionMaxRunes = 240
	dispatchTierMaxCount            = ext.DispatchTierMaxCount
	dispatchTierKeyMaxLen           = 64
	dispatchTierAgentMaxLen         = 64
	dispatchTierEffortMaxLen        = 32
)

// 分档相关的码。
const (
	errTierNotFound          = ext.ErrTierNotFound
	errTierNotConfigured     = ext.ErrTierNotConfigured
	errTierInUse             = "tier_in_use"
	errTierAgentMismatch     = ext.ErrTierAgentMismatch
	errTierOptionUnavailable = ext.ErrTierOptionUnavailable
	errPolicyConflict        = "conflict"
	errPolicyInvalid         = "invalid_policy"
)

func validDispatchTierKey(key string) bool {
	if key == "" || len(key) > dispatchTierKeyMaxLen {
		return false
	}
	for _, r := range key {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

var dispatchTierDefaultDescriptions = map[string]string{
	tierImplement: "实现功能、修复缺陷与维护服务端代码",
	tierDesign:    "设计方案、界面与排查复杂问题",
	tierReview:    "评审代码、安全边界与技术决策",
	tierChore:     "整理文件、配置与例行维护",
	tierCopy:      "撰写与修改文案、说明和内容",
}

func recommendedDispatchPolicy() dispatchPolicy {
	p := dispatchPolicy{Tiers: []dispatchTier{}}
	for _, key := range dispatchTierKeys {
		p.Tiers = append(p.Tiers, dispatchTier{Key: key, Description: dispatchTierDefaultDescriptions[key]})
	}
	return p
}

// upgradeDispatchPolicy 是读时兼容升级：不改旧 key、名称、取值、默认或顺序，不复活已删除的档位。
// 下一次用户带 revision 写入时，这些补齐字段与其它修改一起落库。
func upgradeDispatchPolicy(p dispatchPolicy) dispatchPolicy {
	p.Tiers = append([]dispatchTier{}, p.Tiers...)
	for i := range p.Tiers {
		if p.Tiers[i].Description == "" {
			p.Tiers[i].Description = dispatchTierDefaultDescriptions[p.Tiers[i].Key]
		}
	}
	return p
}

func dispatchNameKey(name string) string {
	return strings.ToLower(norm.NFKC.String(strings.TrimSpace(name)))
}

func validDispatchText(text string, max int, name bool) bool {
	if !utf8.ValidString(text) || utf8.RuneCountInString(text) > max {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return false
		}
		if name && !(unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || r == ' ') {
			return false
		}
	}
	return true
}

// dispatchTier 是一个任务类型对应的派发配置。Model / Effort 为空 = 该智能体自己的默认。
type dispatchTier = ext.DispatchTier

// dispatchPolicy 是账号分档表。数组顺序即用户排序，空数组是显式空表。
type dispatchPolicy = ext.DispatchPolicy

// name 是这一档给人看的名字：用户改过显示名用显示名，否则用任务类型的默认名。
func dispatchTierName(t dispatchTier) string {
	if t.Label != "" {
		return t.Label
	}
	return dispatchTierLabel(t.Key)
}

func dispatchTierNames(t dispatchTier) []string {
	out := []string{dispatchTierName(t)}
	if t.Label == "" && dispatchTierEnglishLabels[t.Key] != "" {
		out = append(out, dispatchTierEnglishLabels[t.Key])
	}
	return out
}

// tier 仅按稳定 key 查询，用于引用与删除判断。
func findDispatchTier(p dispatchPolicy, key string) (dispatchTier, bool) {
	for _, t := range p.Tiers {
		if t.Key == key {
			return t, true
		}
	}
	return dispatchTier{}, false
}

// selectTier 允许按 key 或名称选择，结果总是稳定 key。
func selectDispatchTier(p dispatchPolicy, selector string) (dispatchTier, bool) {
	if t, ok := findDispatchTier(p, strings.TrimSpace(selector)); ok {
		return t, true
	}
	var selected dispatchTier
	found := false
	for _, t := range p.Tiers {
		for _, name := range dispatchTierNames(t) {
			if dispatchNameKey(name) == dispatchNameKey(selector) {
				if found && selected.Key != t.Key {
					return dispatchTier{}, false
				}
				selected, found = t, true
			}
		}
	}
	return selected, found
}

// dispatchPolicyRecord 是落库的一份：Revision 从 0 起（0 = 从没存过），每次成功修改加 1。
type dispatchPolicyRecord = ext.DispatchPolicyRecord

// normalizeDispatchPolicy 校验账号自定义表，保留用户排序；旧版 label/description 缺省兼容。
// 新增项的 key 在 prepareDispatchPolicy 中生成，不能由调用方自造。
func normalizeDispatchPolicy(in dispatchPolicy, previous ...dispatchPolicy) (dispatchPolicy, error) {
	before := dispatchPolicy{}
	if len(previous) > 0 {
		before = previous[0]
	}
	out := dispatchPolicy{Tiers: []dispatchTier{}}
	if len(in.Tiers) > dispatchTierMaxCount {
		return out, hintedError{code: errPolicyInvalid, hint: "最多保存 20 个档位。"}
	}
	seen, changedNames := map[string]bool{}, map[string]bool{}
	for _, t := range in.Tiers {
		t.Key = strings.TrimSpace(t.Key)
		old, existed := findDispatchTier(before, t.Key)
		changedNames[t.Key] = !existed || old.Label != t.Label
		if changedNames[t.Key] {
			t.Label = strings.TrimSpace(t.Label)
		}
		t.Agent, t.Model, t.Effort = strings.TrimSpace(t.Agent), strings.TrimSpace(t.Model), strings.TrimSpace(t.Effort)
		t.Description = strings.TrimSpace(t.Description)
		if !validDispatchTierKey(t.Key) || seen[t.Key] {
			return out, hintedError{code: errPolicyInvalid, hint: "档位标识不合法或重复。请保留读取到的 key，新增时省略 key。"}
		}
		if changedNames[t.Key] && (t.Label == "" && dispatchTierDefaultLabels[t.Key] == "" || !validDispatchText(t.Label, dispatchTierLabelMaxRunes, true)) {
			return out, hintedError{code: errPolicyInvalid, hint: "档位名称需为 1–40 字，不能包含控制或不可见字符。"}
		}

		if t.Description == "" {
			t.Description = dispatchTierDefaultDescriptions[t.Key]
		}
		if t.Description == "" || !validDispatchText(t.Description, dispatchTierDescriptionMaxRunes, false) {
			return out, hintedError{code: errPolicyInvalid, hint: "请用 1–240 字的一句话说明用途，不能包含控制字符。"}
		}
		if t.Agent == "" && (!existed || t.Model != "" || t.Effort != "") || len(t.Agent) > dispatchTierAgentMaxLen || strings.ContainsAny(t.Agent, " \x00\x1b\r\n\t") {
			return out, hintedError{code: errPolicyInvalid, hint: "每个档位都要写明智能体。"}
		}
		if t.Model != "" && (len(t.Model) > wire.ModelKeyMaxLen || !wire.DSRModelValueValid(t.Agent, t.Model)) {
			return out, hintedError{code: errPolicyInvalid, hint: "模型写法不对，请用智能体自己的模型原名。"}
		}
		if t.Effort != "" && (len(t.Effort) > dispatchTierEffortMaxLen || !wire.EffortValueValid(t.Effort)) {
			return out, hintedError{code: errPolicyInvalid, hint: "思考深度写法不对，请用可选清单中的原名。"}
		}
		seen[t.Key] = true
		out.Tiers = append(out.Tiers, t)
	}
	for _, t := range out.Tiers {
		if !changedNames[t.Key] {
			continue // 未改名的存量名称（包括重名）原样放行。
		}
		for _, other := range out.Tiers {
			if t.Key == other.Key {
				continue
			}
			for _, name := range dispatchTierNames(t) {
				for _, otherName := range dispatchTierNames(other) {
					if dispatchNameKey(name) == dispatchNameKey(otherName) {
						return out, hintedError{code: errPolicyInvalid, hint: "同一账号的新档位名称不能重复。"}
					}
				}
				if dispatchNameKey(name) == dispatchNameKey(other.Key) {
					return out, hintedError{code: errPolicyInvalid, hint: "档位名称不能与另一个档位的标识相同。"}
				}
			}
		}
	}
	out.DefaultTier = strings.TrimSpace(in.DefaultTier)
	if out.DefaultTier != "" {
		t, found := selectDispatchTier(out, out.DefaultTier)
		if !found {
			return out, hintedError{code: errPolicyInvalid, hint: "默认档位必须在分档表中。"}
		}
		out.DefaultTier = t.Key
	}
	return out, nil
}

// prepareDispatchPolicy 发出新 key；已有 key 和旧五档入口可设置，不能自造自定义 key。
func prepareDispatchPolicy(before, in dispatchPolicy) (dispatchPolicy, error) {
	in.Tiers = append([]dispatchTier{}, in.Tiers...)
	for i := range in.Tiers {
		key := strings.TrimSpace(in.Tiers[i].Key)
		if key == "" {
			generated, err := ids.Random("dt_")
			if err != nil {
				return dispatchPolicy{}, errors.New("request_unavailable")
			}
			in.Tiers[i].Key = generated[:35]
		} else if _, ok := findDispatchTier(before, key); !ok && dispatchTierDefaultLabels[key] == "" {
			return dispatchPolicy{}, hintedError{code: errPolicyInvalid, hint: "不能自行创建档位标识。新增时省略 key，其余保留读取到的 key。"}
		}
	}
	return normalizeDispatchPolicy(in, before)
}

// ── 存储 ─────────────────────────────────────────────────────────────────────

// dispatchPolicyStore 按账号存策略：有库落库，没有库用内存（dev / 测试）。修改带版本号比对，冲突不覆盖。
type dispatchPolicyStore struct {
	mu sync.Mutex
	// editLocks 按账号串行策略删除与持久引用写入；不同账号互不阻塞。
	editLocksMu sync.Mutex
	editLocks   map[string]*dispatchPolicyEditLock
	rows        map[string]dispatchPolicyRecord
	db          *sql.DB
}

type dispatchPolicyEditLock struct {
	mu    sync.Mutex
	users int
}

func (s *dispatchPolicyStore) lockOwner(owner string) func() {
	s.editLocksMu.Lock()
	if s.editLocks == nil {
		s.editLocks = map[string]*dispatchPolicyEditLock{}
	}
	entry := s.editLocks[owner]
	if entry == nil {
		entry = &dispatchPolicyEditLock{}
		s.editLocks[owner] = entry
	}
	entry.users++
	s.editLocksMu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		s.editLocksMu.Lock()
		entry.users--
		if entry.users == 0 {
			delete(s.editLocks, owner)
		}
		s.editLocksMu.Unlock()
	}
}

func (s *dispatchPolicyStore) get(ctx context.Context, owner string) (dispatchPolicyRecord, error) {
	if s == nil {
		return dispatchPolicyRecord{Policy: dispatchPolicy{Tiers: []dispatchTier{}}}, nil
	}
	if s.db != nil {
		var (
			rev       uint64
			data      []byte
			updatedAt time.Time
			updatedBy string
		)
		err := s.db.QueryRowContext(ctx, `SELECT revision, policy_json, updated_at, updated_by FROM account_dispatch_policy WHERE owner=?`, owner).
			Scan(&rev, &data, &updatedAt, &updatedBy)
		if errors.Is(err, sql.ErrNoRows) {
			return dispatchPolicyRecord{Policy: dispatchPolicy{Tiers: []dispatchTier{}}}, nil
		}
		if err != nil {
			return dispatchPolicyRecord{}, err
		}
		var p dispatchPolicy
		if err := json.Unmarshal(data, &p); err != nil {
			return dispatchPolicyRecord{}, err
		}
		if p.Tiers == nil {
			p.Tiers = []dispatchTier{}
		}
		return dispatchPolicyRecord{Revision: rev, Policy: upgradeDispatchPolicy(p), UpdatedAt: updatedAt.UTC(), UpdatedBy: updatedBy}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.rows[owner]; ok {
		rec.Policy = upgradeDispatchPolicy(rec.Policy)
		return rec, nil
	}
	return dispatchPolicyRecord{Policy: dispatchPolicy{Tiers: []dispatchTier{}}}, nil
}

var errDispatchPolicyConflict = errors.New(errPolicyConflict)

// put 在 expectedRevision 仍是当前版本时写入并返回新记录；否则返回 errDispatchPolicyConflict。
func (s *dispatchPolicyStore) put(ctx context.Context, owner string, expectedRevision uint64, p dispatchPolicy, by string) (dispatchPolicyRecord, error) {
	now := time.Now().UTC()
	rec := dispatchPolicyRecord{Revision: expectedRevision + 1, Policy: p, UpdatedAt: now, UpdatedBy: by}
	if s.db != nil {
		data, _ := json.Marshal(p)
		if expectedRevision == 0 {
			res, err := s.db.ExecContext(ctx, `INSERT IGNORE INTO account_dispatch_policy(owner, revision, policy_json, updated_at, updated_by) VALUES(?,?,?,?,?)`,
				owner, rec.Revision, data, now, by)
			if err != nil {
				return dispatchPolicyRecord{}, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return dispatchPolicyRecord{}, errDispatchPolicyConflict
			}
			return rec, nil
		}
		res, err := s.db.ExecContext(ctx, `UPDATE account_dispatch_policy SET revision=?, policy_json=?, updated_at=?, updated_by=? WHERE owner=? AND revision=?`,
			rec.Revision, data, now, by, owner, expectedRevision)
		if err != nil {
			return dispatchPolicyRecord{}, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return dispatchPolicyRecord{}, errDispatchPolicyConflict
		}
		return rec, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]dispatchPolicyRecord{}
	}
	if s.rows[owner].Revision != expectedRevision {
		return dispatchPolicyRecord{}, errDispatchPolicyConflict
	}
	rec.Policy = upgradeDispatchPolicy(p)
	s.rows[owner] = rec
	// 返回值也隔离切片；调用方修改后续调整草稿不能提前改掉存储中的当前版。
	rec.Policy = upgradeDispatchPolicy(rec.Policy)
	return rec, nil
}

// readDispatchPolicy 读账号分档表，并把每一档里 0.51 之前存下的模型原值换成规范键（换不了的原样留着，
// 在目录里查不到，自然不可选）。库里的写法不动，保存时才落成键加快照。团队的分档表由团队策略自己管。
func (a *App) readDispatchPolicy(ctx context.Context, owner string) (dispatchPolicyRecord, error) {
	rec, err := a.dispatchPolicies.get(ctx, owner)
	if err != nil || strings.HasPrefix(owner, "team:") {
		return rec, err
	}
	tiers := append([]dispatchTier{}, rec.Policy.Tiers...)
	for i := range tiers {
		if tiers[i].Agent == "" || tiers[i].Model == "" {
			continue
		}
		if key, ok := a.readStoredModel(ctx, owner, "", tiers[i].Agent, tiers[i].Model); ok {
			tiers[i].Model = key
		}
	}
	rec.Policy.Tiers = tiers
	return rec, nil
}

// stampDispatchPolicyModels 在保存前把每一档的模型落成规范键，并随键存下 provider / modelLabel 快照
// （目录里一时查不到这个键时，显示靠它兜底）。目录里没有、而这一档原来存的就是同一个键，沿用原快照。
func (a *App) stampDispatchPolicyModels(ctx context.Context, owner string, next *dispatchPolicy, before dispatchPolicy) {
	if strings.HasPrefix(owner, "team:") {
		return
	}
	for i := range next.Tiers {
		t := &next.Tiers[i]
		if t.Agent == "" || t.Model == "" {
			t.Provider, t.ModelLabel = "", ""
			continue
		}
		if key, ok := a.readStoredModel(ctx, owner, "", t.Agent, t.Model); ok {
			t.Model = key
		}
		if provider, label, found := a.modelSnapshot(ctx, owner, "", t.Agent, t.Model); found {
			t.Provider, t.ModelLabel = provider, label
			continue
		}
		if prior, ok := findDispatchTier(before, t.Key); ok && prior.Model == t.Model {
			t.Provider, t.ModelLabel = prior.Provider, prior.ModelLabel
			continue
		}
		t.Provider, t.ModelLabel = "", ""
	}
}

// ── 派发解析 ─────────────────────────────────────────────────────────────────

// 生效配置的来源。explicit = 请求里自己写的；tier = 请求点名的分档；default = 账号默认档位，或什么都没指定（智能体自己的默认）。
const (
	dispatchSourceExplicit = ext.DispatchSourceExplicit
	dispatchSourceTier     = ext.DispatchSourceTier
	dispatchSourceDefault  = ext.DispatchSourceDefault
)

type dispatchResolvedKey struct{}

type dispatchEffectiveKey struct{}

// withDispatchResolved 标记「分档已经解析过」：凭确认票执行时，取值就是预览时定下的那一份，不再按此刻的策略重补。
func withDispatchResolved(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchResolvedKey{}, true)
}

func dispatchResolved(ctx context.Context) bool {
	v, _ := ctx.Value(dispatchResolvedKey{}).(bool)
	return v
}

// withDispatchEffective 把已经解析好的生效配置带进执行上下文（凭票执行不再重解析），
// 供起会话处记录快照来由（explicit / tier + 档位键）。
func withDispatchEffective(ctx context.Context, eff dispatchEffective) context.Context {
	return context.WithValue(ctx, dispatchEffectiveKey{}, eff)
}

func dispatchEffectiveOf(ctx context.Context) (dispatchEffective, bool) {
	v, ok := ctx.Value(dispatchEffectiveKey{}).(dispatchEffective)
	return v, ok
}

// dispatchOriginOf 把分档解析结果翻成快照来由。没指定模型与深度时是智能体默认。
func dispatchOriginOf(eff dispatchEffective) (origin, tier string) {
	if eff.Model == "" && eff.Effort == "" {
		return wire.RuntimeOriginAgentDefault, ""
	}
	if eff.Source == dispatchSourceTier {
		return wire.RuntimeOriginTier, eff.Tier
	}
	return wire.RuntimeOriginExplicit, ""
}

type dispatchRequest = ext.DispatchRequest

type dispatchEffective = ext.DispatchEffective

func sameDispatchAgent(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a == b || wire.VendorOf(a) == wire.VendorOf(b)
}

// resolveDispatch 按「显式 > 点名的分档 > 账号默认档位 > 智能体默认」补全一次派发的 agent / model / effort。
//
// 分档只在智能体对得上时才补模型与深度：模型名是各家自己的，把 A 家的模型塞给 B 家只会得到一个注定被拒的请求。
//   - 点名了分档、却又显式指定了另一家智能体 → tier_agent_mismatch（矛盾，让调用方自己改）；
//   - 账号默认档位与显式指定的智能体不是同一家 → 默认档位不适用，按智能体默认走。
//
// 补进来的取值（只看分档贡献的那部分）在这台机器上不可选 → tier_option_unavailable，不悄悄降级；
// 显式给的取值不在这里判，交给既有的 checkSessionModel / checkSessionEffort 照原样拒绝。
func (a *App) resolveDispatch(ctx context.Context, owner, machineID string, req dispatchRequest) (dispatchEffective, error) {
	if a.hasTeamPolicy() {
		if machine, exists := a.registry.Get(machineID); exists && machine.DeviceKind == wire.DeviceKindTeamWorkspace {
			return a.teamPolicy().ResolveTeamDispatch(ctx, owner, req)
		}
		source := dispatchSourceDefault
		if req.Agent != "" || req.Model != "" || req.Effort != "" {
			source = dispatchSourceExplicit
		}
		return dispatchEffective{Agent: strings.TrimSpace(req.Agent), Model: strings.TrimSpace(req.Model), Effort: strings.TrimSpace(req.Effort), Source: source}, nil
	}
	req.Tier = strings.TrimSpace(req.Tier)
	req.Agent = strings.TrimSpace(req.Agent)
	req.Model = strings.TrimSpace(req.Model)
	req.Effort = strings.TrimSpace(req.Effort)
	eff := dispatchEffective{Agent: req.Agent, Model: req.Model, Effort: req.Effort}
	explicit := req.Agent != "" || req.Model != "" || req.Effort != ""
	rec, err := a.readDispatchPolicy(ctx, owner)
	if err != nil {
		return eff, errors.New("request_unavailable")
	}

	var entry dispatchTier
	var found bool
	source := dispatchSourceDefault
	switch {
	case req.Tier != "":
		entry, found = selectDispatchTier(rec.Policy, req.Tier)
		if !found {
			return eff, hintedError{code: errTierNotFound, hint: "未找到你点名的档位。先读 get_dispatch_policy，再按 key 或名称选择；不要回落到另一档。"}
		}
		if strings.TrimSpace(entry.Agent) == "" {
			return eff, hintedError{code: errTierNotConfigured, hint: "这一档还没选智能体，先到设置里配好。"}
		}
		if req.Agent != "" && entry.Agent != "" && !sameDispatchAgent(req.Agent, entry.Agent) {
			return eff, hintedError{code: errTierAgentMismatch, hint: "分档「" + dispatchTierName(entry) + "」用的是 " + entry.Agent + "，与你指定的 " + req.Agent + " 不是同一家。要么去掉 agent 用分档的，要么去掉 tier 自己指定。"}
		}
		source = dispatchSourceTier
	case rec.Policy.DefaultTier != "":
		if e, ok := findDispatchTier(rec.Policy, rec.Policy.DefaultTier); ok {
			if strings.TrimSpace(e.Agent) == "" {
				return eff, hintedError{code: errTierNotConfigured, hint: "默认档位还没选智能体，先到设置里配好，或取消默认档位。"}
			}
			if req.Agent == "" || sameDispatchAgent(req.Agent, e.Agent) {
				entry, found = e, true
			}
		}
	}

	if !found {
		if explicit {
			eff.Source = dispatchSourceExplicit
		} else {
			eff.Source = dispatchSourceDefault
		}
		return eff, nil
	}

	// 分档贡献了哪些取值：显式给的不动，空的才补。
	fromTier := dispatchEffective{}
	if eff.Agent == "" {
		eff.Agent, fromTier.Agent = entry.Agent, entry.Agent
	}
	if eff.Model == "" && entry.Model != "" {
		eff.Model, fromTier.Model = entry.Model, entry.Model
	}
	if eff.Effort == "" && entry.Effort != "" {
		eff.Effort, fromTier.Effort = entry.Effort, entry.Effort
	}
	if fromTier.Agent == "" && fromTier.Model == "" && fromTier.Effort == "" {
		eff.Tier = entry.Key
		// 分档没有补任何东西（取值都是显式给的，或分档本身就是智能体默认）。
		if explicit {
			eff.Source = dispatchSourceExplicit
		} else {
			eff.Source = dispatchSourceDefault
		}
		return eff, nil
	}
	eff.Source, eff.Tier = source, entry.Key
	if err := a.checkTierAvailable(ctx, owner, machineID, entry, eff, fromTier); err != nil {
		return eff, err
	}
	return eff, nil
}

func dispatchTierLabel(key string) string {
	if l := dispatchTierDefaultLabels[key]; l != "" {
		return l
	}
	return key
}

// checkTierAvailable 判定分档补进来的取值在这台机器上能不能用。只判分档贡献的部分。
func (a *App) checkTierAvailable(ctx context.Context, owner, machineID string, entry dispatchTier, eff, fromTier dispatchEffective) error {
	// 显示名只在要拒绝时才去取清单，通过的派发不多走一趟。
	shown := func(models []string) []string {
		out := make([]string, 0, len(models))
		for _, m := range models {
			out = append(out, a.shownModel(ctx, owner, machineID, eff.Agent, m))
		}
		return out
	}
	machine := a.thisMachineRef(machineID)
	unavailable := func(item, value string, available []string) error {
		tail := agenttext.T(agenttext.ZH, "dispatch.tier_unavailable.none", agenttext.P{"machine": machine})
		if len(available) > 0 {
			tail = agenttext.T(agenttext.ZH, "dispatch.tier_unavailable.list", agenttext.P{"machine": machine, "models": strings.Join(available, "、")})
		}
		return hintedError{code: errTierOptionUnavailable, hint: agenttext.T(agenttext.ZH, "dispatch.tier_unavailable.hint",
			agenttext.P{"tier": dispatchTierName(entry), "item": item, "value": value, "machine": machine, "tail": tail})}
	}
	if fromTier.Agent != "" {
		if code := a.checkAgentLaunch("", machineID, eff.Agent, true, true); code != "" {
			return errors.New(code)
		}
		if m, ok := a.registry.Get(machineID); !ok || !machineHasInstalledAgent(m, eff.Agent) {
			return unavailable("智能体", eff.Agent, nil)
		}
	}
	models, efforts := a.interactiveModelOptions(ctx, machineID, eff.Agent), a.interactiveEffortOptions(ctx, machineID, eff.Agent)
	if fromTier.Model != "" && !modelAllowed(models, fromTier.Model) {
		return unavailable("模型", a.shownModelWithSnapshot(ctx, owner, machineID, eff.Agent, fromTier.Model, entry.ModelLabel), shown(models))
	}
	if fromTier.Effort != "" {
		if dispatchPhaseFacts(eff.Agent, a.reportedDispatchCaps(machineID, eff.Agent)).PerModelEfforts {
			if !effortAllowed(a.reportedAgentModelEfforts(ctx, machineID, eff.Agent)[eff.Model], fromTier.Effort) {
				return unavailable("思考深度", fromTier.Effort, nil)
			}
		} else if list, perModel := a.dshEffortsForModel(ctx, machineID, eff.Agent, eff.Model); perModel {
			if !effortAllowed(list, fromTier.Effort) {
				return unavailable("思考深度", fromTier.Effort, list)
			}
		} else if !effortAllowed(efforts, fromTier.Effort) {
			return unavailable("思考深度", fromTier.Effort, efforts)
		}
	}
	return nil
}

// ── 可用性（界面与 get_dispatch_policy 共用）────────────────────────────────────

// dispatchTierMachineView 是「这一档在这台机器上能不能用」。Missing 列出缺哪一项（agent / model / effort）。
type dispatchTierMachineView = ext.DispatchTierMachineView

// dispatchMachineOptionsView 是一台机器上各家智能体能选的模型与思考深度（设置里的下拉与「这一档在哪些机器上能用」据此现算）。
type dispatchMachineOptionsView = ext.DispatchMachineOptionsView

type dispatchAgentOptionsView = ext.DispatchAgentOptionsView

// dshKeyReason 返回 DeepSeek 在这台机器上因密钥而不可用的就绪码；密钥没问题或只是暂时查不到时为空。
func (a *App) dshKeyReason(ctx context.Context, actor, machineID string) string {
	_, code := a.dshKeyPlan(ctx, actor, machineID, "dispatchAvailability")
	if code == "" {
		return ""
	}
	if _, item, blocking := readinessKeyGap(code); blocking {
		return item.Code
	}
	return ""
}

func (a *App) tierKeyReason(ctx context.Context, actor, machineID, agent string) string {
	if !isDSHVendor(agent) {
		return ""
	}
	return a.dshKeyReason(ctx, actor, machineID)
}

func (a *App) dispatchTierAvailability(ctx context.Context, actor string, tier dispatchTier) []dispatchTierMachineView {
	out := []dispatchTierMachineView{}
	for _, machine := range a.registry.List() {
		if !a.machineVisibleTo(actor, machine.ID) {
			continue
		}
		view := dispatchTierMachineView{
			MachineID: machine.ID, MachineName: machineLabel(machine),
			Online: a.hub != nil && a.hub.DaemonOnline(machine.ID),
		}
		if !machineHasInstalledAgent(machine, tier.Agent) {
			view.Missing = append(view.Missing, "agent")
		} else if reason := a.tierKeyReason(ctx, actor, machine.ID, tier.Agent); reason != "" {
			view.Missing = append(view.Missing, "key")
			view.KeyReason = reason
		} else {
			if tier.Model != "" && a.checkSessionModel(ctx, machine.ID, tier.Agent, tier.Model) != "" {
				view.Missing = append(view.Missing, "model")
			}
			if tier.Effort != "" && a.checkSessionEffort(ctx, machine.ID, tier.Agent, tier.Model, tier.Effort) != nil {
				view.Missing = append(view.Missing, "effort")
			}
		}
		view.Available = len(view.Missing) == 0
		out = append(out, view)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MachineID < out[j].MachineID })
	return out
}

func machineLabel(m Machine) string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	if m.Hostname != "" {
		return m.Hostname
	}
	return m.ID
}

// dispatchMachineOptions 列出 actor 可见机器上已装智能体能选的模型与深度（与 start_session 的校验同一口径）。
func (a *App) dispatchMachineOptions(ctx context.Context, actor string) []dispatchMachineOptionsView {
	out := []dispatchMachineOptionsView{}
	for _, machine := range a.registry.List() {
		if !a.machineVisibleTo(actor, machine.ID) {
			continue
		}
		view := dispatchMachineOptionsView{
			MachineID: machine.ID, MachineName: machineLabel(machine),
			Online: a.hub != nil && a.hub.DaemonOnline(machine.ID), Agents: []dispatchAgentOptionsView{},
		}
		reported := machine.ReportedAgents
		if len(reported) == 0 {
			reported = machine.Agents
		}
		for _, info := range reported {
			if !agentRuntimeUsable(info) || (info.Caps != nil && !info.Caps.Dispatchable) {
				continue
			}
			agentView := dispatchAgentOptionsView{
				Agent:   info.Name,
				Models:  a.interactiveModelOptions(ctx, machine.ID, info.Name),
				Efforts: a.interactiveEffortOptions(ctx, machine.ID, info.Name),
			}
			agentView.ModelEfforts = a.modelEffortsOf(ctx, machine.ID, info.Name)
			if isDSHVendor(info.Name) {
				agentView.KeyReason = a.dshKeyReason(ctx, actor, machine.ID)
			}
			view.Agents = append(view.Agents, agentView)
		}
		sort.SliceStable(view.Agents, func(i, j int) bool { return view.Agents[i].Agent < view.Agents[j].Agent })
		out = append(out, view)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MachineID < out[j].MachineID })
	return out
}

// dispatchTierKeyView 是旧设置页的入口；是否已配置以 tiers 为准。
type dispatchTierKeyView = ext.DispatchTierKeyView

func dispatchTierKeyViews(p dispatchPolicy) []dispatchTierKeyView {
	out := make([]dispatchTierKeyView, 0, len(p.Tiers)+5)
	seen := map[string]bool{}
	// 保留旧设置页五个入口；未配置的入口不是可派发档位。
	for _, key := range dispatchTierKeys {
		label := dispatchTierLabel(key)
		if t, ok := findDispatchTier(p, key); ok {
			label = dispatchTierName(t)
		}
		out = append(out, dispatchTierKeyView{Key: key, DefaultLabel: label})
		seen[key] = true
	}
	for _, t := range p.Tiers {
		if !seen[t.Key] {
			out = append(out, dispatchTierKeyView{Key: t.Key, DefaultLabel: dispatchTierName(t)})
		}
	}
	return out
}

type dispatchTierRecommendation = ext.DispatchTierRecommendation

type dispatchTierStateView = ext.DispatchTierStateView

// dispatchPolicyView 是网页与 get_dispatch_policy 共用的读视图。
type dispatchPolicyView = ext.DispatchPolicyView

func (a *App) dispatchPolicyViewFor(ctx context.Context, actor string, withOptions bool) (dispatchPolicyView, error) {
	rec, err := a.readDispatchPolicy(ctx, actor)
	if err != nil {
		return dispatchPolicyView{}, errors.New("request_unavailable")
	}
	view := dispatchPolicyView{
		Revision: rec.Revision, DefaultTier: rec.Policy.DefaultTier, MaxTiers: dispatchTierMaxCount, RecommendedTiers: []dispatchTierRecommendation{},
		Tiers: []dispatchTierStateView{}, TierKeys: dispatchTierKeyViews(rec.Policy), Machines: []dispatchMachineOptionsView{},
	}
	if rec.Revision > 0 {
		at := rec.UpdatedAt
		view.UpdatedAt = &at
	}
	for _, t := range recommendedDispatchPolicy().Tiers {
		view.RecommendedTiers = append(view.RecommendedTiers, dispatchTierRecommendation{Key: t.Key, Label: dispatchTierName(t), Description: t.Description})
	}
	for _, t := range rec.Policy.Tiers {
		machines := []dispatchTierMachineView{}
		if t.Agent != "" {
			machines = a.dispatchTierAvailability(ctx, actor, t)
		}
		shown := dispatchTierStateView{DispatchTier: t, Name: dispatchTierName(t), Machines: machines}
		if t.Agent != "" && t.Model != "" {
			fields := a.modelFieldsOf(ctx, actor, "", t.Agent, t.Model, t.ModelLabel, t.Provider)
			shown.Provider, shown.ModelLabel, shown.ProviderLabel = fields.Provider, fields.ModelLabel, fields.ProviderLabel
		}
		view.Tiers = append(view.Tiers, shown)
	}
	if withOptions {
		view.Machines = a.dispatchMachineOptions(ctx, actor)
	}
	return view, nil
}
