package relay

import (
	"sort"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// archive_query.go —— 归档列表在仓储层按条件查询（网页滚动翻页、网页左栏计数、MCP list_archives 共用这一份）。
//
// 此前列表是「每个来源先取最近 2000 条整行读进内存、再在内存里筛选、切页、数分组」：翻一页读一遍、
// 数一次分组再读一遍，超过 2000 条的更早归档根本看不到。现在筛选、排序、翻页、计数都下到库里，
// relay 只读当页要的那几行。
//
// 可见性 = 本人名下的归档 ∪ 自有机器上他人（被授权的人）起的会话归档。
// 两个来源各走自己的索引（idx_archives_account / idx_archives_machine，都是 (键, archived_at) 升序），
// 各取够一页再合并去重，所以翻页的代价只和页大小、自有机器数有关，不随归档总数增长。

const (
	// archiveSpecMaxRows 是一次查询能「跳过 + 取」的行数上限：旧的 offset 形态靠它兜底
	// （游标形态每页都从游标往后读，不受影响）。
	archiveSpecMaxRows = 10000
	// archiveKeywordRunesMax 关键字最长取这么多字符：再长的不可能是标题 / 机器名 / 路径的一段。
	archiveKeywordRunesMax = 200
)

// ArchiveListSpec 描述「列哪些归档、怎么排、取哪一段」。零值 = 本人（账号为空串的 dev 命名空间）名下全部归档、新的在前。
type ArchiveListSpec ext.ArchiveListSpec

// keywordOnly 只保留可见性和关键字：网页左栏的计数在「关键词已筛、分组维度未筛」的集合上算。
func (s ArchiveListSpec) keywordOnly() ArchiveListSpec {
	return ArchiveListSpec{
		AccountID: s.AccountID, MachineIDs: s.MachineIDs,
		Keyword: s.Keyword, KeywordSessionID: s.KeywordSessionID, KeywordMachineIDs: s.KeywordMachineIDs,
	}
}

// normalized 修正越界的 Skip / Limit，关键字去空白并截断。
func (s ArchiveListSpec) normalized() ArchiveListSpec {
	s.Keyword = strings.TrimSpace(s.Keyword)
	if r := []rune(s.Keyword); len(r) > archiveKeywordRunesMax {
		s.Keyword = string(r[:archiveKeywordRunesMax])
	}
	if s.Skip < 0 {
		s.Skip = 0
	}
	if s.Limit < 0 {
		s.Limit = 0
	}
	if s.Skip > archiveSpecMaxRows {
		s.Skip = archiveSpecMaxRows
	}
	if s.Skip+s.Limit > archiveSpecMaxRows {
		s.Limit = archiveSpecMaxRows - s.Skip
	}
	return s
}

// sees 报告这条归档是否在可见范围内（内存实现用；库实现把同一个条件写进 SQL）。
func (s ArchiveListSpec) sees(a SessionArchive) bool {
	if a.AccountID == s.AccountID {
		return true
	}
	for _, id := range s.MachineIDs {
		if a.MachineID == id {
			return true
		}
	}
	return false
}

// matches 是 sees + 全部筛选条件在内存里的写法，和库里 WHERE 的语义逐条对应。
func (s ArchiveListSpec) matches(a SessionArchive) bool {
	if a.Status == archiveStatusDeleted || !s.sees(a) {
		return false
	}
	if s.Vendor != "" && archiveVendorOf(a) != s.Vendor {
		return false
	}
	if s.MachineID != "" && a.MachineID != s.MachineID {
		return false
	}
	if !s.Since.IsZero() && a.ArchivedAt.Before(s.Since) {
		return false
	}
	if !s.Before.IsZero() && !a.ArchivedAt.Before(s.Before) {
		return false
	}
	if s.OnlyPending && a.DigestedAt != nil {
		return false
	}
	if s.Keyword != "" && !s.keywordMatches(a) {
		return false
	}
	return true
}

func (s ArchiveListSpec) keywordMatches(a SessionArchive) bool {
	kw := strings.ToLower(s.Keyword)
	fields := []string{a.Title, a.MachineName, a.MachineID, a.Vendor, a.Workspace}
	if s.KeywordSessionID {
		fields = append(fields, a.SessionID)
	}
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), kw) {
			return true
		}
	}
	if a.MachineName == "" {
		for _, id := range s.KeywordMachineIDs {
			if a.MachineID == id {
				return true
			}
		}
	}
	return false
}

// after 报告 a 是否排在游标之后（按本次的排序方向）。
func (s ArchiveListSpec) after(a SessionArchive) bool {
	if !s.HasAfter {
		return true
	}
	cmp := compareArchivePosition(a, s.AfterAt, s.AfterID)
	if s.Oldest {
		return cmp > 0
	}
	return cmp < 0
}

// compareArchivePosition 比较 (archived_at, id)：a 比 (at, id) 小返回负数。时间取库里的精度（微秒）。
func compareArchivePosition(a SessionArchive, at time.Time, id string) int {
	x, y := a.ArchivedAt.UnixMicro(), at.UnixMicro()
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return strings.Compare(a.ID, id)
}

// sortArchives 按 (archived_at, id) 排：默认新的在前、同一时刻按编号降序（与升序索引同向倒扫一致）。
func sortArchives(list []SessionArchive, oldest bool) {
	sort.SliceStable(list, func(i, j int) bool {
		c := compareArchivePosition(list[i], list[j].ArchivedAt, list[j].ID)
		if oldest {
			return c < 0
		}
		return c > 0
	})
}

// mergeArchivePages 把几个来源各自取到的行合并：按编号去重、按排序方向排好、跳过 Skip 行后取 Limit 行。
func mergeArchivePages(spec ArchiveListSpec, sources ...[]SessionArchive) []SessionArchive {
	seen := map[string]struct{}{}
	var all []SessionArchive
	for _, src := range sources {
		for _, a := range src {
			if _, dup := seen[a.ID]; dup {
				continue
			}
			seen[a.ID] = struct{}{}
			all = append(all, a)
		}
	}
	sortArchives(all, spec.Oldest)
	if spec.Skip >= len(all) {
		return nil
	}
	all = all[spec.Skip:]
	if spec.Limit > 0 && len(all) > spec.Limit {
		all = all[:spec.Limit]
	}
	return all
}

// sortArchiveGroups 把「库里数出来的」几组计数整理成左栏要的形状：多的在前，一样多按名字，顺序稳定。
func sortArchiveGroups(g *archiveGroups) {
	sort.Slice(g.Vendors, func(i, j int) bool {
		if g.Vendors[i].N != g.Vendors[j].N {
			return g.Vendors[i].N > g.Vendors[j].N
		}
		return g.Vendors[i].Key < g.Vendors[j].Key
	})
	sort.Slice(g.Machines, func(i, j int) bool {
		if g.Machines[i].N != g.Machines[j].N {
			return g.Machines[i].N > g.Machines[j].N
		}
		return g.Machines[i].Label+g.Machines[i].Key < g.Machines[j].Label+g.Machines[j].Key
	})
}
