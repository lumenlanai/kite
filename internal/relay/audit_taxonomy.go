package relay

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// 审计的业务模块分类与重复记录折叠。
//
// 在这之前审计只有一个 origin（app / self / agent），那说的是「谁发起的」。用户翻这一页时想问的
// 其实是另一个问题——**这是哪一类事**。同一类事散在三个 origin 里：一次跨机执行命令的放行记成
// origin=self，于是「来源」那一列写着「你」，用户一脸懵；同一次传输的调用又记成 origin=agent。
//
// 这里按业务模块分四类。它们是互斥的，一行有且只有一个：
//
//	crossMachine  跨机调用——从一台机器操作另一台机器：执行命令、委派任务、读写文件、列机群
//	authorization 授权行为——放行 / 拒绝 / 规则 / 点对点授权 / 接管 / 分享 / 应用连接 / 越权被拒
//	action        行动——用户自己发起的一场行动，以及领队为它做的每一次调用
//	delegation 应用委托——生态应用（文档应用 / 邮件应用 / 项目管理应用…）交办过来的事
//
// **只有 delegation 这一类才谈「来源」**（是哪个应用交办的）；其余三类用户想知道的是
// 「在哪台机器上、谁在做」，界面据此换列，不再显示没有信息量的「你」。
const (
	auditCategoryCrossMachine  = "crossMachine"
	auditCategoryAuthorization = "authorization"
	auditCategoryAction        = "action"
	auditCategoryFromApp       = "fromApp"
	auditCategoryDelegation    = "delegation" // legacy filter alias
	// auditCategoryRelease 发布：报价、确认、每一步、暂停、退回与结果（服务端发布推进器）。
	auditCategoryRelease = "release"
)

func auditCategoryValid(v string) bool {
	switch v {
	case auditCategoryCrossMachine, auditCategoryAuthorization, auditCategoryAction, auditCategoryDelegation, auditCategoryFromApp,
		auditCategoryRelease:
		return true
	}
	return false
}

// auditCategoryOfTask 判一条委派任务属于哪一类。
// 应用经受限 OpenAPI 交办的 → 应用委托；本机 agent 经 MCP 工具发起、或用户从控制台派的
// → 都是「从这里操作另一台机器」，即跨机调用。
func auditCategoryOfTask(_ DelegatedTask) string {
	return auditCategoryCrossMachine
}

// auditCategoryOfProject 判一场行动属于哪一类：有应用交办来源的算应用委托，否则是行动本身。
func auditCategoryOfProject(project ActionProject) string {
	if strings.TrimSpace(project.DelegateSource.AppID) != "" {
		return auditCategoryFromApp
	}
	return auditCategoryAction
}

// auditCategoryOfEvent 按事件码判类。事件码是审计 kind 原值或 call.* 合成码，
// 前缀就够判——新增 kind 时落进哪一类由它的前缀决定，不必回来改这张表。
func auditCategoryOfEvent(event string) string {
	switch {
	case strings.HasPrefix(event, string(AuditRelease)+"."), strings.HasPrefix(event, "flow."):
		return auditCategoryRelease
	case strings.HasPrefix(event, "remote."):
		return auditCategoryCrossMachine
	case event == string(AuditAppContract), event == "action.launch.app":
		return auditCategoryFromApp
	case strings.HasPrefix(event, "call.headless"), event == string(AuditHeadlessCall):
		return auditCategoryAction
	default:
		// authz.* / attach.* / share.* / app-connect.* / scope.denied 都是「谁被允许做什么」。
		return auditCategoryAuthorization
	}
}

// auditCategoryOfCall 判一次调用属于哪一类：应用打契约端点的算应用委托，其余是行动里的领队调用。
func auditCategoryOfCall(dto callAuditDTO) string {
	if strings.TrimSpace(dto.SourceApp) != "" {
		return auditCategoryFromApp
	}
	return auditCategoryOfEvent(auditEventOfCall(dto))
}

// ── 重复记录折叠（Q-01 / Q-07）─────────────────────────────────────────────
//
// 一次大文件传输会被 agent 自己切成几十个分片，每片一次跨机调用、一条记录：审计上层于是被
// 六十行 `…/bundle-b7e39e7.part.aa*` 刷满，真正要看的事被挤出屏幕。云鸢不管分片怎么切
// （那是 agent 在它自己机器上干的事），但**记录这一侧不该假装没看见**。
//
// 折叠口径刻意保守，宁可少折一组，不要把两件事揉成一件：
//   - 只折叠「同一类、同一台机器、同一个智能体、同一个动作」的连续记录；
//   - 只折叠自己没有下层的行（有调用流水挂在下面的，展开的位置留给它自己的流水）；
//   - 相邻两条间隔超过 auditGroupGapMax 就断开，算两组；
//   - 少于 auditGroupMin 条不折叠——三条以下折起来只是多一次点击。
//
// 折叠出来的容器行**不是新记录**：它不进任何计数等式，展开后一条不少地列出被折的每一行。
const (
	auditGroupMin    = 3
	auditGroupGapMax = 90 * time.Second
)

// auditGroupID 是容器行的 id：带上组内第一条的时刻与折叠键，保证同一份数据算出同一个 id
// （展开时按 id 回找，不能每次装配都变）。
func auditGroupID(key string, first time.Time) string {
	return "group:" + auditIDSafe(key) + ":" + first.UTC().Format(time.RFC3339Nano)
}

// groupRepeatedThreads 把连续重复的记录折成容器行。
// 返回：折叠后的上层行、容器 id → 被折叠的原始行、被折叠的总条数。
func groupRepeatedThreads(threads []auditThreadDTO) ([]auditThreadDTO, map[string][]auditThreadDTO, int) {
	groups := map[string][]auditThreadDTO{}
	out := make([]auditThreadDTO, 0, len(threads))
	grouped := 0

	for i := 0; i < len(threads); {
		head := threads[i]
		key := head.groupKey
		if key == "" || head.Steps > 0 {
			out = append(out, head)
			i++
			continue
		}
		j := i + 1
		for j < len(threads) &&
			threads[j].groupKey == key &&
			threads[j].Steps == 0 &&
			threads[j-1].At.Sub(threads[j].At) <= auditGroupGapMax { // 列表按时间倒序，前一条更晚
			j++
		}
		run := threads[i:j]
		if len(run) < auditGroupMin {
			out = append(out, run...)
			i = j
			continue
		}
		id := auditGroupID(key, run[len(run)-1].At)
		container := auditThreadDTO{
			ID:         id,
			Kind:       auditThreadKindGroup,
			At:         head.At,
			Title:      auditCommonTitlePrefix(run),
			Event:      head.Event,
			Category:   head.Category,
			Origin:     head.Origin,
			SourceApp:  head.SourceApp,
			SourceName: head.SourceName,
			MachineID:  head.MachineID,
			Agent:      head.Agent,
			DurationMs: auditGroupDuration(run),
			Result:     auditGroupResult(run),
			Steps:      len(run),
			Expandable: true,
			LastAt:     head.LastAt,
		}
		container.searchText = auditGroupSearchText(run)
		groups[id] = append([]auditThreadDTO(nil), run...)
		grouped += len(run)
		out = append(out, container)
		i = j
	}
	return out, groups, grouped
}

// auditCommonTitlePrefix 取被折叠这几行标题的公共前缀，作为容器行的标题。
// 六十个分片的公共前缀就是那个文件本身（`…/bundle-b7e39e7.part.`），一眼看得出折的是什么；
// 没有公共前缀时留空，界面改说「N 次<这类事>」，不硬编一个标题。
func auditCommonTitlePrefix(rows []auditThreadDTO) string {
	prefix := []rune(rows[0].Title)
	for _, row := range rows[1:] {
		other := []rune(row.Title)
		n := min(len(prefix), len(other))
		k := 0
		for k < n && prefix[k] == other[k] {
			k++
		}
		prefix = prefix[:k]
		if len(prefix) == 0 {
			return ""
		}
	}
	trimmed := strings.TrimSpace(string(prefix))
	if len([]rune(trimmed)) < 4 {
		return "" // 只共了一两个字符，说明它们本来就不像同一件事，不冒充标题
	}
	return trimmed
}

// auditGroupSearchText 把被折那几行的标题拼起来当容器的可搜索文本：搜一个分片名，
// 仍要能找到折着它的那一行。拼串有长度上限，六十个分片不至于把一行撑成几千字。
func auditGroupSearchText(rows []auditThreadDTO) string {
	var b strings.Builder
	for _, row := range rows {
		if row.Title == "" {
			continue
		}
		if b.Len()+len(row.Title) > 4096 {
			break
		}
		b.WriteString(row.Title)
		b.WriteByte('\n')
	}
	return b.String()
}

func auditGroupDuration(rows []auditThreadDTO) int64 {
	var sum int64
	for _, row := range rows {
		sum += row.DurationMs
	}
	return sum
}

// auditGroupResult 取组的结果：有一条不成就是不成——折叠不许把失败藏进去。
func auditGroupResult(rows []auditThreadDTO) string {
	worst := "ok"
	for _, row := range rows {
		switch row.Result {
		case "error":
			return "error"
		case "denied":
			worst = "denied"
		}
	}
	return worst
}

// ── 装配缓存（Q-07）────────────────────────────────────────────────────────
//
// buildAuditMerged 要读委派表、行动表与审计流水，还要按需反查工单与会话——一次装配的代价不小，
// 而一屏操作会连着触发好几次：进页面一次、翻页一次、每展开一件事又一次（展开走的是另一个端点，
// 那边**又整份重算**）。这里给每个 owner 一份短命缓存 + 同 owner 并发只装配一次：
//
//	3 秒内的重复请求直接复用，用户点得再快也只算一遍；
//	3 秒一过就重算，审计页不会因此显示过期的事实（刷新按钮同样落到新的一遍）。
const auditMergedCacheTTL = 3 * time.Second

type auditMergedCacheEntry struct {
	mu    sync.Mutex // 同 key 的并发装配串行化：后到的等前一次装完直接用，不重复打库
	at    time.Time
	src   auditMergedSource
	built bool
}

type auditMergedCache struct {
	mu      sync.Mutex
	entries map[string]*auditMergedCacheEntry
	builds  int64 // 真正装配了几次（测试断言缓存生效）
	hits    int64
	now     func() time.Time // 测试可替换
}

func newAuditMergedCache() *auditMergedCache {
	return &auditMergedCache{entries: map[string]*auditMergedCacheEntry{}, now: time.Now}
}

// get 取一份装配结果：缓存未过期直接用，否则调 build 重算（同 key 只有一个人在算）。
func (c *auditMergedCache) get(key string, build func() auditMergedSource) auditMergedSource {
	c.mu.Lock()
	entry, ok := c.entries[key]
	if !ok {
		entry = &auditMergedCacheEntry{}
		c.entries[key] = entry
	}
	c.sweepLocked()
	c.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	now := c.now()
	if entry.built && now.Sub(entry.at) < auditMergedCacheTTL {
		c.mu.Lock()
		c.hits++
		c.mu.Unlock()
		return entry.src
	}
	src := build()
	entry.src, entry.at, entry.built = src, now, src.err == nil
	c.mu.Lock()
	c.builds++
	c.mu.Unlock()
	return src
}

// sweepLocked 清掉过期条目，防止 owner 多了之后这张表只涨不落（调用方持 c.mu）。
func (c *auditMergedCache) sweepLocked() {
	if len(c.entries) < 64 {
		return
	}
	now := c.now()
	for key, entry := range c.entries {
		if entry.built && now.Sub(entry.at) > 10*auditMergedCacheTTL {
			delete(c.entries, key)
		}
	}
}

// auditMergedFor 取一份（可能来自缓存的）装配结果。key 按 owner + 取数窗口分。
func (a *App) auditMergedFor(ctx context.Context, owner string, w auditReadWindow, window string) auditMergedSource {
	if a.auditMerged == nil {
		return a.buildAuditMerged(ctx, owner, w)
	}
	return a.auditMerged.get(owner+"|"+window, func() auditMergedSource {
		return a.buildAuditMerged(ctx, owner, w)
	})
}

// sortThreadsByTime 两类行按时间穿插（判据 C1）：最新在前。
func sortThreadsByTime(threads []auditThreadDTO) {
	sort.SliceStable(threads, func(i, j int) bool { return threads[i].At.After(threads[j].At) })
}
