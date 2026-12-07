package relay

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// ── 上下文记忆────────────────────────────────────
//
// 与事实层（code_projects / code_project_workspaces）**不共表也不共类型**：
// 事实层记的是刚发生过的操作本身，不可关闭；这一层要过一次提炼、可能错，
// 允许关闭且默认关。可信度、写入路径与生命周期都不一样，混在一起的那一刻，
// 「这条能不能信」就再也说不清了。
//
// 🔴 红线：记忆只当默认值，不当判据——调度链路一行都不许读（见 memory_guard_test.go）。

// MemoryCategory 是提炼的四类，顺序即证据强弱。
type MemoryCategory = ext.MemoryCategory

const (
	// MemoryAlias 称呼：证据最硬。一个词，且必须在用户原话里出现过。
	MemoryAlias MemoryCategory = ext.MemoryAlias
	// MemoryPairing 项目与智能体的搭配：只统计验收通过的。
	MemoryPairing MemoryCategory = ext.MemoryPairing
	// MemoryHabit 习惯与偏好：必须给得出依据。
	MemoryHabit MemoryCategory = ext.MemoryHabit
	// MemoryPortrait 云鸢眼中的你：证据最弱，只由前三类推导。
	MemoryPortrait MemoryCategory = ext.MemoryPortrait
)

func validMemoryCategory(c MemoryCategory) bool {
	switch c {
	case MemoryAlias, MemoryPairing, MemoryHabit, MemoryPortrait:
		return true
	}
	return false
}

// memoryCategoryOrder 是界面左栏与导出的固定顺序（证据从硬到软）。
var memoryCategoryOrder = []MemoryCategory{MemoryAlias, MemoryPairing, MemoryHabit, MemoryPortrait}

// 记忆的来源。界面上要分得清「你 / 某次会话 / 记忆整理」——
// 记忆是会影响后续决策的东西，来历必须查得到。
const (
	MemorySourceAgent   = "agent"              // 外部智能体凭据
	MemorySourceKite    = "kite"               // 云鸢自动（只写事实层，判断类内容不由它写）
	MemorySourceSession = "session"            // 某次会话经 MCP 工具写的
	MemorySourceUser    = ext.MemorySourceUser // 用户手动
	MemorySourceDigest  = "digest"             // 记忆整理（那次 headless 短任务）
)

const (
	MemoryStateActive   = ext.MemoryStateActive
	MemoryStateDisabled = ext.MemoryStateDisabled // 停用：保留但不再参与任何默认值
)

// MemoryEvidence 是一条记忆的依据：能点回原文，记忆才可信。
type MemoryEvidence = ext.MemoryEvidence

// MemoryEntry 是一条上下文记忆。三样缺一不可：说了什么、凭什么这么说、谁说的。
type MemoryEntry = ext.MemoryEntry

// memoryQueryOptions 是工具面检索的全部条件。
//
// 🔴 云鸢不替智能体排优先级：四种排序都给出来，选哪一种、信哪几条，归它自己判断。
type memoryQueryOptions = ext.MemoryQueryOptions

// 检索排序的合法取值。认不出的一律回落 relevance——宁可按默认给，
// 也不要因为一个拼错的参数让整次检索失败。
const (
	memorySortRelevance = "relevance"
	memorySortRecent    = "recent"
	memorySortFrequent  = "frequent"
	memorySortCreated   = "created"
)

func normalizeMemorySort(sort string) string {
	switch strings.TrimSpace(sort) {
	case memorySortRecent:
		return memorySortRecent
	case memorySortFrequent:
		return memorySortFrequent
	case memorySortCreated:
		return memorySortCreated
	}
	return memorySortRelevance
}

// MemoryCadence 是提炼节奏。默认 manual——不许悄悄烧用户的额度。
const (
	MemoryCadenceManual = "manual"
	MemoryCadenceDaily  = "daily"
	MemoryCadenceIdle   = "idle"
)

// MemoryTriggerGovern —— 上一轮是**你自己跟它聊完的那一场**。
//
// 🔴 它不是一档节奏（没人会「每天自动聊一次」），所以不进 validMemoryCadence，
// 只作为「上次整理是怎么来的」的取值之一：
//   - 一次自动或手动的**提炼**：headless、读归档、烧一轮额度；
//   - 一次**治理**：PTY、你在场、你自己改的。
//
// 是两件事。用同一行说、却说不出是哪一件，等于没说。
const MemoryTriggerGovern = "govern"

// normalizeMemoryTrigger 把「上一轮谁触发的」收敛到合法取值。
// 空值与认不出的值一律回落 manual：本列出现之前的每一轮整理都只可能来自手动入口，
// 而认不出的值宁可说成手动，也不要在界面上冒出一个谁也解释不了的来源。
func normalizeMemoryTrigger(trigger string) string {
	trigger = strings.TrimSpace(trigger)
	if validMemoryCadence(trigger) || trigger == MemoryTriggerGovern {
		return trigger
	}
	return MemoryCadenceManual
}

func validMemoryCadence(cadence string) bool {
	switch cadence {
	case MemoryCadenceManual, MemoryCadenceDaily, MemoryCadenceIdle:
		return true
	}
	return false
}

// MemorySettings 是账号级的记忆设置。
type MemorySettings struct {
	// ContextEnabled 只管上下文层。事实层没有开关，因此这里没有对应字段。
	ContextEnabled bool `json:"contextEnabled"`
	// 记忆智能体跑在用户自己的机器上：所有模型调用都走用户订阅，relay 不持模型凭据。
	AgentMachineID string `json:"agentMachineId,omitempty"`
	Agent          string `json:"agent,omitempty"`
	Cadence        string `json:"cadence"`
	// 上次跑的实情：成本要说清。
	LastRunAt       *time.Time `json:"lastRunAt,omitempty"`
	LastRunStatus   string     `json:"lastRunStatus,omitempty"`
	LastRunArchives int        `json:"lastRunArchives,omitempty"`
	LastRunMillis   int        `json:"lastRunMillis,omitempty"`
	// LastRunChanges 是上一轮**改了记忆的几条**。
	//
	// 治理会话没有「读了多少条归档」这个概念——那一项对它只能编。
	// 改成说得出的那件事：按 SourceRef=sessionID 数出来的真实条数。
	// 提炼那条路记的是这一轮真的落库的条数。两条路各数各的，口径不混。
	LastRunChanges int `json:"lastRunChanges,omitempty"`
	// LastRunTrigger 是上一轮**谁触发的**：manual / daily / idle，
	// 与 Cadence 同一套词。自动整理跑在用户自己的机器上、烧他自己的额度，
	// 不能悄悄跑完就算了——界面上「上次整理」那一行要说得出它是自动来的还是自己点的。
	LastRunTrigger string `json:"lastRunTrigger,omitempty"`
	// DigestStartedAt 是**这一轮**整理的开始时刻，非空即「正在整理」。
	//
	// 🔴 它同时是单飞锁：整理是一次跑在用户自己机器上、烧他自己额度的短任务，
	// 重复触发就是重复烧钱。锁在库上而不是进程里——relay 可能多副本。
	// 界面读它来说「正在整理」，陈旧的锁在读出来那一刻就被当成没有（见 memoryDigestActive）。
	DigestStartedAt *time.Time `json:"digestStartedAt,omitempty"`
	Revision        uint64     `json:"revision"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

func defaultMemorySettings() MemorySettings {
	return MemorySettings{
		ContextEnabled: false,
		Cadence:        MemoryCadenceManual,
		LastRunTrigger: MemoryCadenceManual,
	}
}

var (
	errMemoryNotFound = ext.ErrMemoryNotFound
	// errMemoryOwnerRequired 是程序内部的前置条件（账号身份缺失），不是调用方能改的参数。
	errMemoryOwnerRequired = errors.New("memory owner required")
	errMemoryConflict      = ext.ErrMemoryConflict
)

// memoryRepo 是上下文层的持久化口。
type memoryRepo interface {
	ListDirectories(context.Context, string) ([]MemoryDirectory, error)
	PutDirectory(context.Context, string, MemoryDirectory, uint64) (MemoryDirectory, error)
	DeleteDirectory(context.Context, string, string, uint64) error
	UpdateLibrary(ctx context.Context, owner, id string, library MemoryLibrary, version uint64, edited ...MemoryEntry) (MemoryEntry, error)
	Put(ctx context.Context, entry MemoryEntry) (MemoryEntry, error)
	Get(ctx context.Context, owner, id string) (MemoryEntry, bool, error)
	// List 按类别与状态筛。category 空 = 全部；includeDisabled=false 时只回 active。
	List(ctx context.Context, owner string, category MemoryCategory, includeDisabled bool) ([]MemoryEntry, error)
	// Search 是 search_memory 的底：类别 + 关键词。
	Search(ctx context.Context, owner string, category MemoryCategory, query string, limit int) ([]MemoryEntry, error)
	// Query 是检索的全条件版：关键词 / 类别 / 项目 / 排序 / 含不含停用的。
	Query(ctx context.Context, owner string, opts memoryQueryOptions) ([]MemoryEntry, error)
	// TouchRead 记下「这几条刚被读到了」：read_count +1、last_read_at 置为 at。
	//
	// 🔴 它**不该阻塞检索**：调用方异步补写，失败只落一条 Warn。统计错一次没有后果，
	// 检索因为统计写不进去而变慢或失败才是真问题。
	TouchRead(ctx context.Context, owner string, ids []string, at time.Time) error
	SetState(ctx context.Context, owner, id, state string) (MemoryEntry, error)
	UpdateContent(ctx context.Context, owner, id, content string) (MemoryEntry, error)
	Delete(ctx context.Context, owner, id string) error
	// DeleteCategory 按类清空；category 空 = 全部忘掉。
	DeleteCategory(ctx context.Context, owner string, category MemoryCategory) (int, error)
	GetSettings(ctx context.Context, owner string) (MemorySettings, error)
	PutSettings(ctx context.Context, owner string, settings MemorySettings) (MemorySettings, error)
	// BeginDigest 用一次 CAS 抢下「正在整理」这个位置。
	//
	// ok=false 表示已经有一轮在跑，这一次**不该再起一轮**。staleBefore 之前的锁视为
	// 陈旧（上一轮的进程没能清干净），允许抢占。它不动 revision——用户此刻正在改设置
	// 与「有一轮整理在跑」是两件互不相干的事，不该互相顶掉。
	BeginDigest(
		ctx context.Context, owner string, now, staleBefore time.Time,
	) (MemorySettings, bool, error)
	// EndDigest 清掉「正在整理」。成功、失败、被取消都要清。
	EndDigest(ctx context.Context, owner string) error
	// ListDueForDigest 捞出「设置上说了要自动整理」的账号。
	//
	// 它只按**设置**筛，不判断到没到点、机器在不在线——那些是调度器的事，
	// 而且要读 registry 与会话，仓储层够不着也不该够着。上下文层关着的和 manual 不进入候选，
	// 云端另要求配置记忆智能体，团队版在调度时选择本人工作空间。
	ListDueForDigest(ctx context.Context, limit int, teamEdition bool) ([]MemoryDigestCandidate, error)
}

// MemoryDigestCandidate 是一个可能该自动整理的账号，以及判断它到没到点所需的全部事实。
type MemoryDigestCandidate struct {
	Owner   string
	Cadence string
	// LastRunAt 为空 = 从来没整理过，那就是到点了。
	LastRunAt       *time.Time
	DigestStartedAt *time.Time
	AgentMachineID  string
	Agent           string
}

// memMemoryRepo 是内存实现（单测 / dev / 无 DSN）。
type memMemoryRepo struct {
	mu          sync.RWMutex
	entries     map[string]MemoryEntry
	settings    map[string]MemorySettings
	directories map[string]map[string]MemoryDirectory
}

func newMemMemoryRepo() *memMemoryRepo {
	return &memMemoryRepo{entries: map[string]MemoryEntry{}, settings: map[string]MemorySettings{}}
}

var _ memoryRepo = (*memMemoryRepo)(nil)

// normalizeMemoryEntry 把一条待写入的记忆收拾干净并校验硬要求。
// 新记忆必须有依据；已有记忆允许清理掉全部过时依据。
// 用户自己写的新条目也可不附依据——那时依据就是「你说的」，不必再证明。
func normalizeMemoryEntry(entry MemoryEntry) (MemoryEntry, error) {
	entry.Owner = strings.TrimSpace(entry.Owner)
	entry.Content = strings.TrimSpace(entry.Content)
	entry.ProjectID = strings.TrimSpace(entry.ProjectID)
	entry.SourceRef = strings.TrimSpace(entry.SourceRef)
	if entry.Owner == "" {
		return MemoryEntry{}, errMemoryOwnerRequired
	}
	layer := memoryLayerOfOwner(entry.Owner)
	limit := sessiontools.MemoryContentMaxRunes
	if layer != MemoryLayerPersonal && strings.TrimSpace(entry.Library.Kind) == "norm" {
		limit = sessiontools.TeamNormMaxRunes
		if entry.Category != MemoryHabit {
			return MemoryEntry{}, memoryNotAllowed("category", string(MemoryHabit))
		}
	}
	if err := validateMemoryContentLimit(entry.Content, limit); err != nil {
		return MemoryEntry{}, err
	}
	if layer != MemoryLayerPersonal && entry.Category != MemoryAlias && entry.Category != MemoryHabit {
		return MemoryEntry{}, memoryNotAllowed("category", string(MemoryAlias), string(MemoryHabit))
	}
	if !validMemoryCategory(entry.Category) {
		return MemoryEntry{}, memoryNotAllowed("category", string(MemoryAlias), string(MemoryPairing), string(MemoryHabit), string(MemoryPortrait))
	}
	switch entry.Source {
	case MemorySourceKite, MemorySourceSession, MemorySourceUser, MemorySourceDigest, MemorySourceAgent:
	default:
		return MemoryEntry{}, memoryNotAllowed("source", MemorySourceKite, MemorySourceSession, MemorySourceUser, MemorySourceDigest, MemorySourceAgent)
	}
	if entry.State == "" {
		entry.State = MemoryStateActive
	}
	if entry.State != MemoryStateActive && entry.State != MemoryStateDisabled {
		return MemoryEntry{}, memoryNotAllowed("state", MemoryStateActive, MemoryStateDisabled)
	}
	if entry.Evidence == nil {
		entry.Evidence = []MemoryEvidence{}
	}
	if entry.ID == "" && len(entry.Evidence) == 0 && entry.Source != MemorySourceUser {
		return MemoryEntry{}, memoryEvidenceRequired()
	}
	lib, err := normalizeMemoryLibraryInLayer(entry.Library, entry.Category, layer)
	if err != nil {
		return MemoryEntry{}, err
	}
	entry.Library = lib
	return entry, nil
}

// validateMemoryContent 是正文的唯一校验口：新建、改写、只改正文三条路径都走它，上限只有一个数字。
// content 要先 TrimSpace。
func validateMemoryContent(content string) error {
	return validateMemoryContentLimit(content, sessiontools.MemoryContentMaxRunes)
}

func validateMemoryContentLimit(content string, limit int) error {
	if content == "" {
		return memoryFieldInvalid("content", memReasonEmpty)
	}
	if n := utf8.RuneCountInString(content); n > limit {
		return memoryTooLong("content", limit, n)
	}
	return nil
}

func (r *memMemoryRepo) Put(_ context.Context, entry MemoryEntry) (MemoryEntry, error) {
	entry, err := normalizeMemoryEntry(entry)
	if err != nil {
		return MemoryEntry{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UTC()
	if entry.ID == "" {
		entry.ID = "mem_" + uuid.NewString()
		entry.CreatedAt = now
	} else if existing, ok := r.entries[entry.ID]; ok && existing.Owner == entry.Owner {
		entry.CreatedAt = existing.CreatedAt
		entry.Library = existing.Library
		entry.LibraryVersion = existing.LibraryVersion + 1
		// 改一条既有记忆算一次修改：被改过几次是判断「这条还作不作数」的依据之一。
		// 读的那两项属于使用统计，不该被一次重写抹掉。
		entry.ReviseCount = existing.ReviseCount + 1
		entry.ReadCount = existing.ReadCount
		entry.LastReadAt = existing.LastReadAt
	} else {
		entry.CreatedAt = now
	}
	entry.UpdatedAt = now
	r.entries[entry.ID] = entry
	return entry, nil
}

func (r *memMemoryRepo) Get(_ context.Context, owner, id string) (MemoryEntry, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.entries[id]
	if !ok || entry.Owner != owner {
		return MemoryEntry{}, false, nil
	}
	return entry, true, nil
}

func (r *memMemoryRepo) List(
	_ context.Context, owner string, category MemoryCategory, includeDisabled bool,
) ([]MemoryEntry, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]MemoryEntry, 0, 8)
	for _, entry := range r.entries {
		if entry.Owner != owner {
			continue
		}
		if category != "" && entry.Category != category {
			continue
		}
		if !includeDisabled && entry.State != MemoryStateActive {
			continue
		}
		out = append(out, entry)
	}
	sortMemoryEntries(out)
	return out, nil
}

func (r *memMemoryRepo) Search(
	ctx context.Context, owner string, category MemoryCategory, query string, limit int,
) ([]MemoryEntry, error) {
	all, err := r.List(ctx, owner, category, false)
	if err != nil {
		return nil, err
	}
	return filterMemoriesByQuery(all, query, limit), nil
}

func (r *memMemoryRepo) Query(
	ctx context.Context, owner string, opts memoryQueryOptions,
) ([]MemoryEntry, error) {
	all, err := r.List(ctx, owner, opts.Category, opts.IncludeDisabled)
	if err != nil {
		return nil, err
	}
	return queryMemories(all, opts), nil
}

func (r *memMemoryRepo) TouchRead(_ context.Context, owner string, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stamp := at.UTC()
	for _, id := range ids {
		entry, ok := r.entries[id]
		if !ok || entry.Owner != owner {
			continue
		}
		entry.ReadCount++
		entry.LastReadAt = &stamp
		r.entries[id] = entry
	}
	return nil
}

func (r *memMemoryRepo) SetState(_ context.Context, owner, id, state string) (MemoryEntry, error) {
	if state != MemoryStateActive && state != MemoryStateDisabled {
		return MemoryEntry{}, memoryNotAllowed("state", MemoryStateActive, MemoryStateDisabled)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok || entry.Owner != owner {
		return MemoryEntry{}, errMemoryNotFound
	}
	entry.State = state
	entry.UpdatedAt = time.Now().UTC()
	entry.ReviseCount++
	entry.LibraryVersion++
	r.entries[id] = entry
	return entry, nil
}

func (r *memMemoryRepo) UpdateContent(_ context.Context, owner, id, content string) (MemoryEntry, error) {
	content = strings.TrimSpace(content)
	if err := validateMemoryContent(content); err != nil {
		return MemoryEntry{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok || entry.Owner != owner {
		return MemoryEntry{}, errMemoryNotFound
	}
	entry.Content = content
	entry.UpdatedAt = time.Now().UTC()
	entry.ReviseCount++
	entry.LibraryVersion++
	r.entries[id] = entry
	return entry, nil
}

func (r *memMemoryRepo) Delete(_ context.Context, owner, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok || entry.Owner != owner {
		return errMemoryNotFound
	}
	delete(r.entries, id)
	return nil
}

func (r *memMemoryRepo) DeleteCategory(_ context.Context, owner string, category MemoryCategory) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	removed := 0
	for id, entry := range r.entries {
		if entry.Owner != owner {
			continue
		}
		if category != "" && entry.Category != category {
			continue
		}
		delete(r.entries, id)
		removed++
	}
	return removed, nil
}

func (r *memMemoryRepo) GetSettings(_ context.Context, owner string) (MemorySettings, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	settings, ok := r.settings[owner]
	if !ok {
		return defaultMemorySettings(), nil
	}
	return settings, nil
}

func (r *memMemoryRepo) PutSettings(
	_ context.Context, owner string, settings MemorySettings,
) (MemorySettings, error) {
	if strings.TrimSpace(owner) == "" {
		return MemorySettings{}, errMemoryOwnerRequired
	}
	if !validMemoryCadence(settings.Cadence) {
		return MemorySettings{}, memoryNotAllowed("cadence", MemoryCadenceManual, MemoryCadenceDaily, MemoryCadenceIdle)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current, found := r.settings[owner]
	if (!found && settings.Revision != 0) || (found && settings.Revision != current.Revision) {
		return MemorySettings{}, errMemoryConflict
	}
	settings.Revision++
	settings.UpdatedAt = time.Now().UTC()
	r.settings[owner] = settings
	return settings, nil
}

func (r *memMemoryRepo) BeginDigest(
	_ context.Context, owner string, now, staleBefore time.Time,
) (MemorySettings, bool, error) {
	if strings.TrimSpace(owner) == "" {
		return MemorySettings{}, false, errMemoryOwnerRequired
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	settings, ok := r.settings[owner]
	if !ok {
		settings = defaultMemorySettings()
	}
	if settings.DigestStartedAt != nil && settings.DigestStartedAt.After(staleBefore) {
		return settings, false, nil
	}
	at := now.UTC()
	settings.DigestStartedAt = &at
	r.settings[owner] = settings
	return settings, true, nil
}

func (r *memMemoryRepo) ListDueForDigest(
	_ context.Context, limit int, teamEdition bool,
) ([]MemoryDigestCandidate, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]MemoryDigestCandidate, 0, 8)
	for owner, settings := range r.settings {
		if !settings.ContextEnabled || settings.Cadence == MemoryCadenceManual {
			continue
		}
		if !teamEdition && (strings.TrimSpace(settings.AgentMachineID) == "" || strings.TrimSpace(settings.Agent) == "") {
			continue
		}
		out = append(out, MemoryDigestCandidate{
			Owner: owner, Cadence: settings.Cadence,
			LastRunAt: settings.LastRunAt, DigestStartedAt: settings.DigestStartedAt,
			AgentMachineID: settings.AgentMachineID, Agent: settings.Agent,
		})
	}
	// 与 MySQL 同序：最久没整理的优先（从没整理过的最前），同刻按 owner 定序让测试断言得稳。
	// 🔴 不能按 owner 排——那样带 LIMIT 时字典序靠后的账号永远轮不到（见 mysql 实现的注释）。
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].LastRunAt, out[j].LastRunAt
		switch {
		case a == nil && b != nil:
			return true
		case a != nil && b == nil:
			return false
		case a != nil && b != nil && !a.Equal(*b):
			return a.Before(*b)
		}
		return out[i].Owner < out[j].Owner
	})
	// 🔴 **先排序再截断**，与 MySQL 的 `ORDER BY … LIMIT` 同语义。
	// 反过来（边收边 break）就是把「谁排得上」交给 map 的随机序，
	// 内存实现与真库会给出不同的答案——而这正是本条排序要治的那个病。
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memMemoryRepo) EndDigest(_ context.Context, owner string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	settings, ok := r.settings[owner]
	if !ok {
		return nil
	}
	settings.DigestStartedAt = nil
	r.settings[owner] = settings
	return nil
}

// sortMemoryEntries 固定顺序：先按类别的证据强弱，同类按最近更新倒序。
func sortMemoryEntries(list []MemoryEntry) {
	rank := map[MemoryCategory]int{}
	for i, category := range memoryCategoryOrder {
		rank[category] = i
	}
	sort.Slice(list, func(i, j int) bool {
		if rank[list[i].Category] != rank[list[j].Category] {
			return rank[list[i].Category] < rank[list[j].Category]
		}
		return list[i].UpdatedAt.After(list[j].UpdatedAt)
	})
}

// queryMemories 是两个仓储共用的检索实现：
// 关键词命中 content 与**依据标题**（用户往往记得的是「那次叫 xxx 的会话」，而不是记忆原文），
// 再按四种排序之一给出来。两处各写一遍迟早漂成两种口径。
func queryMemories(list []MemoryEntry, opts memoryQueryOptions) []MemoryEntry {
	needle := strings.ToLower(strings.TrimSpace(opts.Query))
	projectID := strings.TrimSpace(opts.ProjectID)
	limit := opts.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := make([]MemoryEntry, 0, limit)
	for _, entry := range list {
		if len(opts.IDs) > 0 {
			found := false
			for _, id := range opts.IDs {
				if entry.ID == id {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		layer := memoryLayerOfOwner(entry.Owner)
		if len(opts.Layers) != 0 && !slices.Contains(opts.Layers, layer) {
			continue
		}
		lib, _ := normalizeMemoryLibraryInLayer(entry.Library, entry.Category, layer)
		if opts.FilterRepo && len(lib.Repos) != 0 && !slices.Contains(lib.Repos, opts.RepoAssetID) {
			continue
		}
		if opts.Folder != "" && lib.Folder != opts.Folder && !strings.HasPrefix(lib.Folder, opts.Folder+"/") {
			continue
		}
		if opts.Scene != "" && lib.Scene != opts.Scene && !(opts.IncludeGlobal && lib.Scene == "general") {
			continue
		}
		if opts.Kind != "" && lib.Kind != opts.Kind {
			continue
		}
		if !opts.IncludeDisabled && lib.ExpiresAt != nil && !lib.ExpiresAt.After(time.Now()) {
			continue
		}
		if projectID != "" && entry.ProjectID != projectID {
			continue
		}
		if needle != "" && !memoryMatchesNeedle(entry, needle) {
			continue
		}
		out = append(out, entry)
	}
	sortMemoriesBy(out, normalizeMemorySort(opts.Sort))
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func memoryMatchesNeedle(entry MemoryEntry, needle string) bool {
	if strings.Contains(strings.ToLower(entry.Content+" "+entry.Library.Title+" "+entry.Library.Purpose+" "+entry.Library.Folder+" "+entry.Library.Scene+" "+strings.Join(entry.Library.Tags, " ")), needle) {
		return true
	}
	for _, evidence := range entry.Evidence {
		if strings.Contains(strings.ToLower(evidence.Label), needle) {
			return true
		}
	}
	return false
}

func sortMemoriesBy(list []MemoryEntry, order string) {
	switch order {
	case memorySortRecent:
		sort.SliceStable(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
	case memorySortFrequent:
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].ReadCount != list[j].ReadCount {
				return list[i].ReadCount > list[j].ReadCount
			}
			// 次数一样时，最近被读到的排前面：同样常用的两条，新鲜的那条更可能仍然成立。
			return memoryLastRead(list[i]).After(memoryLastRead(list[j]))
		})
	case memorySortCreated:
		sort.SliceStable(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	default:
		// relevance：证据从硬到软，同类里最近改过的在前——与界面左栏同一个顺序。
		sortMemoryEntries(list)
	}
}

func memoryLastRead(entry MemoryEntry) time.Time {
	if entry.LastReadAt == nil {
		return time.Time{}
	}
	return *entry.LastReadAt
}

func filterMemoriesByQuery(list []MemoryEntry, query string, limit int) []MemoryEntry {
	needle := strings.ToLower(strings.TrimSpace(query))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	out := make([]MemoryEntry, 0, limit)
	for _, entry := range list {
		if needle != "" && !strings.Contains(strings.ToLower(entry.Content), needle) {
			continue
		}
		out = append(out, entry)
		if len(out) >= limit {
			break
		}
	}
	return out
}
