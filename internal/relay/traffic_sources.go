package relay

import (
	"cmp"
	"context"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// 本计费周期「谁在耗流量」：把周期内的用量按来源拆开——各会话、各调试页（机器 · 端口）、文件传输，
// 按用量从大到小。数据就是 traffic_monthly 同一批增量（来源键沿用 session_id 那一列，调试页键见
// traffic_debug_tunnel.go），只是多了小时刻度，能对上订阅计费周期；不新造口径。
//
// 为什么要有它：2026-10-12 用户账号本周期用掉 20GB 以上，真正的消耗源是另一条行动开着的一个调试页
// （每 10 秒整份拉取约 10MB），用户在界面上完全看不到是它在耗，只知道额度没了。

const (
	trafficSourceSession = "session"
	trafficSourceFile    = "file_transfer"
	// trafficSourceEndedSessions 是「已结束、热表与会话库都查不到名字」的会话按机器合并出的一行（PENDING 142）。
	trafficSourceEndedSessions = "ended_sessions"
	trafficSourcesMaxRows      = 20 // 接口最多给多少个来源；网页默认只摆前几项，其余折叠
)

// buildTrafficSources 把来源明细行整理成接口出口：归类、算占比、截前 N、算其余与归不到来源的余量。纯函数。
//
//   - attributedTotal 是窗口内**所有**已记录来源的合计（可能大于 rows 之和：查询按个数截断过）。≤ 0 或小于 rows 之和时按 rows 算。
//   - visible 为 nil 表示全部可见；否则只列它放行的来源，其余（范围外的机器、文件传输等）只并入 OtherBytes 合计，
//     不出任何名称、端口、会话 id 或标题。
//   - OtherBytes = 已记录来源合计 − 列出来的；EarlierBytes = 已用 − 已记录来源合计（按来源记账之前的用量）。
func buildTrafficSources(rows []ext.TrafficUsageRow, attributedTotal, used int64, start, end time.Time, visible func(ext.TrafficUsageRow) bool, name func(ext.TrafficUsageRow) ext.TrafficSourceView) ext.TrafficSourcesView {
	out := ext.TrafficSourcesView{WindowStart: start, WindowEnd: end, UsedBytes: used, Sources: []ext.TrafficSourceView{}}
	all := make([]ext.TrafficSourceView, 0, len(rows))
	// 查不到名字的已结束会话：同一台机器的合并成一行，免得多行长得一模一样、无法区分（PENDING 142）。
	var unresolvedOrder []string
	unresolvedBy := map[string][]ext.TrafficSourceView{}
	var rowsSum int64
	for _, r := range rows {
		total := r.Down + r.Up
		if total <= 0 {
			continue
		}
		rowsSum += total
		if visible != nil && !visible(r) {
			continue
		}
		v := name(r)
		v.Bytes, v.Down, v.Up = total, r.Down, r.Up
		if v.Unresolved {
			if _, seen := unresolvedBy[v.MachineID]; !seen {
				unresolvedOrder = append(unresolvedOrder, v.MachineID)
			}
			unresolvedBy[v.MachineID] = append(unresolvedBy[v.MachineID], v)
			continue
		}
		all = append(all, v)
	}
	for _, machineID := range unresolvedOrder {
		group := unresolvedBy[machineID]
		if len(group) == 1 {
			all = append(all, group[0]) // 只有一个：照旧一行，网页写「已结束的会话 · 机器」
			continue
		}
		merged := ext.TrafficSourceView{Kind: trafficSourceEndedSessions, MachineID: machineID, MachineName: group[0].MachineName, Count: len(group)}
		for _, g := range group {
			merged.Bytes += g.Bytes
			merged.Down += g.Down
			merged.Up += g.Up
		}
		all = append(all, merged)
	}
	attributed := attributedTotal
	if attributed < rowsSum {
		attributed = rowsSum
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Bytes > all[j].Bytes })
	if len(all) > trafficSourcesMaxRows {
		all = all[:trafficSourcesMaxRows]
	}
	var listed int64
	for i := range all {
		listed += all[i].Bytes
		if used > 0 {
			all[i].Share = float64(all[i].Bytes) / float64(used)
			if all[i].Share > 1 {
				all[i].Share = 1
			}
		}
	}
	out.Sources = append(out.Sources, all...)
	out.OtherBytes = attributed - listed
	if used > attributed {
		out.EarlierBytes = used - attributed
	}
	return out
}

// trafficSourceNamer 把一行来源明细翻成带可读名的出口行：调试页「机器 · 端口」、会话标题、文件传输。
func (a *App) trafficSourceNamer(owner string) func(ext.TrafficUsageRow) ext.TrafficSourceView {
	return func(r ext.TrafficUsageRow) ext.TrafficSourceView {
		if machineID, port, ok := ext.ParseDebugTrafficKey(r.SessionID); ok {
			v := ext.TrafficSourceView{Kind: ext.TrafficSourceDebug, MachineID: machineID, Port: port}
			v.MachineName = a.ownedMachineName(owner, machineID)
			return v
		}
		if r.SessionID == ext.FileTransferSourceKey {
			return ext.TrafficSourceView{Kind: trafficSourceFile}
		}
		v := ext.TrafficSourceView{Kind: trafficSourceSession, SessionID: r.SessionID, MachineID: r.MachineID}
		v.MachineName = a.ownedMachineName(owner, r.MachineID)
		if s, found := a.Sessions().GetSession(r.SessionID); found {
			v.Title = a.Sessions().SessionDisplayTitle(s.SessionTitleInput)
		} else {
			v.Unresolved = true
		}
		return v
	}
}

// archiveTitlesForSources 给「热表里查不到」的会话回落查会话库（归档索引）取标题：只收这一批来源里点名的会话 ID，
// 定向查（只取 session_id、title 两列、走会话 ID 索引），不整批读归档。只认账号自己名下的归档——别人在这个账号的机器上
// 开的会话，归档记在对方名下，这里不借用，取不到名字的会话由 buildTrafficSources 并进「已结束的会话（N 个）」。
// 没有要查的、仓库不支持、查询失败都返回 nil：宁可合并成一行，也不让这条只读接口因此变慢或失败。
func (a *App) archiveTitlesForSources(ctx context.Context, owner string, rows []ext.TrafficUsageRow) map[string]string {
	store, ok := a.Blobs().ArchiveRepo().(ext.ArchiveSessionTitleReader)
	if !ok {
		return nil
	}
	var ids []string
	seen := map[string]struct{}{}
	for _, r := range rows {
		if r.SessionID == "" || r.SessionID == ext.FileTransferSourceKey {
			continue
		}
		if _, _, isDebug := ext.ParseDebugTrafficKey(r.SessionID); isDebug {
			continue
		}
		if _, found := a.Sessions().GetSession(r.SessionID); found {
			continue
		}
		if _, dup := seen[r.SessionID]; dup {
			continue
		}
		seen[r.SessionID] = struct{}{}
		ids = append(ids, r.SessionID)
	}
	if len(ids) == 0 {
		return nil
	}
	titles, err := store.TitlesBySessionIDs(ctx, owner, ids)
	if err != nil {
		a.Runtime().Logger().Warn("流量来源回落查会话库取名字失败，已结束的会话先合并显示", zap.String("owner", owner), zap.Error(err))
		return nil
	}
	return titles
}

// trafficSourceNamerWithTitles 在 trafficSourceNamer 之上，把热表查不到的会话用会话库里取到的标题补上；
// 仍没有名字的保持 unresolved，交给 buildTrafficSources 按机器合并。
func (a *App) trafficSourceNamerWithTitles(owner string, titles map[string]string) func(ext.TrafficUsageRow) ext.TrafficSourceView {
	base := a.trafficSourceNamer(owner)
	return func(r ext.TrafficUsageRow) ext.TrafficSourceView {
		v := base(r)
		if v.Unresolved {
			if title := strings.TrimSpace(titles[r.SessionID]); title != "" {
				v.Title, v.Unresolved = titles[r.SessionID], false
			}
		}
		return v
	}
}

// ownedMachineName 取账号自己名下某台机器的可读名；不是他的机器、查不到都返回空，绝不借此泄露别人的机器名。
func (a *App) ownedMachineName(owner, machineID string) string {
	if machineID == "" {
		return ""
	}
	if o, owned, err := a.Machines().Owner(machineID); err != nil || !owned || o != owner {
		return ""
	}
	if m, found := a.Web().GetMachine(machineID); found {
		return cmp.Or(m.DisplayName, m.Hostname, m.ID)
	}
	return ""
}

// trafficSourcesInWindow reads metered usage over the supplied time interval.
func (a *App) trafficSourcesInWindow(ctx context.Context, actor string, start, end time.Time, inScope func(string) bool) (ext.TrafficSourcesView, error) {
	used, err := a.trafficLedger.UsageInWindow(ctx, actor, start, end)
	if err != nil {
		return ext.TrafficSourcesView{}, err
	}
	var rows []ext.TrafficUsageRow
	var attributed int64
	if src, ok := a.trafficRepo.(trafficSourceStore); ok {
		rows, attributed, err = src.SourcesInWindow(ctx, actor, start, end)
		if err != nil {
			return ext.TrafficSourcesView{}, err
		}
	} else {
		// 没有持久层（开发 / 单测）：退回内存计量，口径是「本次进程启动以来」。
		for _, r := range a.traffic.Snapshot() {
			if o, _, ownerErr := a.Machines().Owner(r.MachineID); ownerErr == nil && o == actor {
				rows = append(rows, ext.TrafficUsageRow{AccountID: actor, SessionID: r.SessionID, MachineID: r.MachineID, Down: r.Down, Up: r.Up})
			}
		}
	}
	var visible func(ext.TrafficUsageRow) bool
	if inScope != nil {
		visible = func(r ext.TrafficUsageRow) bool {
			if machineID, _, ok := ext.ParseDebugTrafficKey(r.SessionID); ok {
				return inScope(machineID)
			}
			if r.SessionID == ext.FileTransferSourceKey || r.MachineID == "" {
				return false // 文件传输与没有机器归属的来源：范围受限时只并入合计
			}
			return inScope(r.MachineID)
		}
	}
	return buildTrafficSources(rows, attributed, used, start, end, visible, a.trafficSourceNamerWithTitles(actor, a.archiveTitlesForSources(ctx, actor, rows))), nil
}
