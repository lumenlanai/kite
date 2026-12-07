package relay

import (
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// archive_groups.go —— 会话归档按「时间 / 智能体 / 机器」分组（汇流 DK，知识页会话归档左栏）。
//
// 网页的分组栏与 MCP 的 list_archives 用这同一份：同一套筛选（智能体 / 机器 / 时间段）、同一种计数，
// 两处各写一份迟早漂成两种口径。计数在「关键词已筛、分组维度未筛」的集合上算——左栏每一格的数字是
// 「点它会看到几条」，不随当前选中的那一格变。
//
// 时间分组的界由调用方给（timeEdges：从新到旧的几个时刻，如今天零点、昨天零点、七天前零点）：
// 服务端没有「用户所在时区」这个概念，今天从哪一刻算起只有界面知道。

// archiveDefaultVendor 是没记下工具名的旧归档的工具：归档最初只收 Claude Code 会话（daemon 侧 isClaudeVendor 闸），
// 界面一向把空值显示成它，分组与筛选也按它算，免得同一批会话分成「claude-code」和「空」两组。
const archiveDefaultVendor = "claude-code"

const archiveMaxTimeEdges = 8

func archiveVendorOf(row SessionArchive) string {
	if v := strings.TrimSpace(row.Vendor); v != "" {
		return v
	}
	return archiveDefaultVendor
}

// archiveFilter 是请求里带来的分组维度筛选（智能体 / 机器 / 时间段）。零值 = 不筛。查询时转成 ArchiveListSpec，见 archive_query.go。
type archiveFilter struct {
	Vendor    string
	MachineID string
	Since     time.Time // 含
	Before    time.Time // 不含
}

type archiveGroupCount = ext.ArchiveGroupCount

// archiveGroups 是左栏三种分组的计数。Time[i] 是落在 [edges[i], edges[i-1]) 的条数（edges[-1] = 现在之后），
// 末项是早于最后一个界的；没给界时 Time 为空。
type archiveGroups = ext.ArchiveGroups

// parseArchiveTimeEdges 解析从新到旧的时间界（逗号分隔的 RFC3339）。
func parseArchiveTimeEdges(raw string) ([]time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > archiveMaxTimeEdges {
		return nil, errors.New("too many time edges")
	}
	out := make([]time.Time, 0, len(parts))
	for i, p := range parts {
		at, err := time.Parse(time.RFC3339, strings.TrimSpace(p))
		if err != nil {
			return nil, err
		}
		if i > 0 && !at.Before(out[i-1]) {
			return nil, errors.New("time edges must go from newest to oldest")
		}
		out = append(out, at.UTC())
	}
	return out, nil
}

func countArchiveGroups(list []SessionArchive, edges []time.Time) archiveGroups {
	g := archiveGroups{Time: []int{}, Vendors: []archiveGroupCount{}, Machines: []archiveGroupCount{}}
	if len(edges) > 0 {
		g.Time = make([]int, len(edges)+1)
	}
	vendors := map[string]int{}
	machines := map[string]*archiveGroupCount{}
	for _, row := range list {
		if len(edges) > 0 {
			bucket := len(edges)
			for i, edge := range edges {
				if !row.ArchivedAt.Before(edge) {
					bucket = i
					break
				}
			}
			g.Time[bucket]++
		}
		vendors[archiveVendorOf(row)]++
		m := machines[row.MachineID]
		if m == nil {
			m = &archiveGroupCount{Key: row.MachineID}
			machines[row.MachineID] = m
		}
		if m.Label == "" {
			m.Label = row.MachineName
		}
		m.N++
	}
	for k, n := range vendors {
		g.Vendors = append(g.Vendors, archiveGroupCount{Key: k, N: n})
	}
	for _, m := range machines {
		g.Machines = append(g.Machines, *m)
	}
	sortArchiveGroups(&g)
	return g
}
