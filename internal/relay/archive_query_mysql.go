package relay

import (
	"context"
	"strings"
	"time"
)

// archive_query_mysql.go —— 归档列表的库内查询（ArchiveRepo.ListPage / Count / GroupCounts 的 MySQL 实现）。
//
// 🔴 翻页走已有的两个升序索引 idx_archives_account (account_id, archived_at) 与 idx_archives_machine (machine_id, archived_at)
// （InnoDB 二级索引末尾自带主键 id，所以实际是 (键, archived_at, id)），查询写「同向倒扫」：
// ORDER BY archived_at DESC, id DESC，游标条件同序：(archived_at < ? OR (archived_at = ? AND id < ?))。
// 不要为它另建倒序索引：mysql:8.0.13 在倒序索引上读 OR 形式的游标条件会丢并列行，。
// 旧的在前（Oldest）则是正向读：ORDER BY archived_at ASC, id ASC。因此**没有新增迁移**。
//
// 可见性是两个来源的并集（本人名下 ∪ 自有机器上他人起的），分来源各取够一页再合并去重：
// 单条 SQL 写 account_id=? OR machine_id IN (…) 会让优化器做 index merge 再文件排序，翻页代价随总数增长。

// archiveColumns 是列表要读的列（和 scanArchives 的顺序一致）。
const archiveColumns = `id, session_id, account_id, machine_id, machine_name, title, vendor, workspace,
			key_jsonl, key_md, key_meta, status, archive_status, redacted, raw_size, archived_at, digested_at`

// archiveFilterSQL 把分组维度、关键字、待纳入记忆这些筛选写成 " AND …" 串（不含可见性和游标）。
func archiveFilterSQL(spec ArchiveListSpec) (string, []any) {
	var sb strings.Builder
	var args []any
	if spec.Vendor != "" {
		if spec.Vendor == archiveDefaultVendor {
			sb.WriteString(" AND (vendor=? OR vendor='')")
		} else {
			sb.WriteString(" AND vendor=?")
		}
		args = append(args, spec.Vendor)
	}
	if spec.MachineID != "" {
		sb.WriteString(" AND machine_id=?")
		args = append(args, spec.MachineID)
	}
	if !spec.Since.IsZero() {
		sb.WriteString(" AND archived_at>=?")
		args = append(args, spec.Since.UTC())
	}
	if !spec.Before.IsZero() {
		sb.WriteString(" AND archived_at<?")
		args = append(args, spec.Before.UTC())
	}
	if spec.OnlyPending {
		sb.WriteString(" AND digested_at IS NULL")
	}
	if spec.Keyword != "" {
		like := "%" + archiveEscapeLike(strings.ToLower(spec.Keyword)) + "%"
		cols := []string{"title", "machine_name", "machine_id", "vendor", "IFNULL(workspace,'')"}
		if spec.KeywordSessionID {
			cols = append(cols, "session_id")
		}
		conds := make([]string, 0, len(cols)+1)
		for _, c := range cols {
			conds = append(conds, "LOWER("+c+") LIKE ? ESCAPE '|'")
			args = append(args, like)
		}
		if len(spec.KeywordMachineIDs) > 0 {
			ph, ids := archiveIDPlaceholders(spec.KeywordMachineIDs)
			conds = append(conds, "(machine_name='' AND machine_id IN ("+ph+"))")
			args = append(args, ids...)
		}
		sb.WriteString(" AND (" + strings.Join(conds, " OR ") + ")")
	}
	return sb.String(), args
}

// archiveEscapeLike 转义 LIKE 的通配符（以 | 为转义符，和 SQL 里的 ESCAPE '|' 对应）。
func archiveEscapeLike(s string) string {
	r := strings.NewReplacer("|", "||", "%", "|%", "_", "|_")
	return r.Replace(s)
}

func archiveIDPlaceholders(ids []string) (string, []any) {
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	return strings.Join(ph, ","), args
}

// archivePageSource 是一个取数来源：按本人账号，或按某台自有机器。
type archivePageSource struct {
	col string // account_id / machine_id
	val string
}

// archivePageSources 列出这次要查的来源。指定了机器筛选时，只有那台机器（或本人名下落在那台机器上的）有可能命中，其余来源省掉。
func archivePageSources(spec ArchiveListSpec) []archivePageSource {
	out := []archivePageSource{{"account_id", spec.AccountID}}
	seen := map[string]struct{}{}
	for _, id := range spec.MachineIDs {
		if _, dup := seen[id]; dup || id == "" {
			continue
		}
		seen[id] = struct{}{}
		if spec.MachineID != "" && id != spec.MachineID {
			continue
		}
		out = append(out, archivePageSource{"machine_id", id})
	}
	return out
}

// archivePageSQL 生成一个来源的翻页 SQL 与参数。测试对同一份 SQL 做 EXPLAIN。
func archivePageSQL(src archivePageSource, spec ArchiveListSpec, rows int) (string, []any) {
	filter, fargs := archiveFilterSQL(spec)
	q := `SELECT ` + archiveColumns + ` FROM session_archives WHERE ` + src.col + `=? AND status='archived' AND state='active'` + filter
	args := append([]any{src.val}, fargs...)
	order := ` ORDER BY archived_at DESC, id DESC`
	if spec.Oldest {
		order = ` ORDER BY archived_at ASC, id ASC`
	}
	if spec.HasAfter {
		at := time.UnixMicro(spec.AfterAt.UnixMicro()).UTC()
		if spec.Oldest {
			q += ` AND (archived_at > ? OR (archived_at = ? AND id > ?))`
		} else {
			q += ` AND (archived_at < ? OR (archived_at = ? AND id < ?))`
		}
		args = append(args, at, at, spec.AfterID)
	}
	q += order + ` LIMIT ?`
	args = append(args, rows)
	return q, args
}

func (r *mysqlArchiveRepo) ListPage(_ context.Context, spec ArchiveListSpec) ([]SessionArchive, error) {
	spec = spec.normalized()
	rows := spec.Skip + spec.Limit
	if spec.Limit <= 0 {
		rows = archiveSpecMaxRows
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	var sources [][]SessionArchive
	for _, src := range archivePageSources(spec) {
		q, args := archivePageSQL(src, spec, rows)
		res, err := r.pg.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		list, err := scanArchives(res)
		res.Close()
		if err != nil {
			return nil, err
		}
		sources = append(sources, list)
	}
	return mergeArchivePages(spec, sources...), nil
}

// archiveVisibleSQL 是可见性条件（本人名下 ∪ 自有机器上的），用于只数数、不取行的查询。
func archiveVisibleSQL(spec ArchiveListSpec) (string, []any) {
	if len(spec.MachineIDs) == 0 {
		return "account_id=?", []any{spec.AccountID}
	}
	ph, ids := archiveIDPlaceholders(spec.MachineIDs)
	return "(account_id=? OR machine_id IN (" + ph + "))", append([]any{spec.AccountID}, ids...)
}

// archiveCountWhere 是计数类查询共用的 WHERE（不含游标）。
func archiveCountWhere(spec ArchiveListSpec) (string, []any) {
	vis, vargs := archiveVisibleSQL(spec)
	filter, fargs := archiveFilterSQL(spec)
	return ` WHERE ` + vis + ` AND status='archived' AND state='active'` + filter, append(vargs, fargs...)
}

func (r *mysqlArchiveRepo) Count(_ context.Context, spec ArchiveListSpec) (int, error) {
	spec = spec.normalized()
	ctx, cancel := r.queryCtx()
	defer cancel()
	where, args := archiveCountWhere(spec)
	var n int
	if err := r.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_archives`+where, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (r *mysqlArchiveRepo) GroupCounts(_ context.Context, spec ArchiveListSpec, edges []time.Time) (archiveGroups, error) {
	spec = spec.normalized()
	ctx, cancel := r.queryCtx()
	defer cancel()
	where, args := archiveCountWhere(spec)
	g := archiveGroups{Time: []int{}, Vendors: []archiveGroupCount{}, Machines: []archiveGroupCount{}}

	vrows, err := r.pg.db.QueryContext(ctx,
		`SELECT IF(vendor='', '`+archiveDefaultVendor+`', vendor), COUNT(*) FROM session_archives`+where+` GROUP BY 1`, args...)
	if err != nil {
		return g, err
	}
	for vrows.Next() {
		var c archiveGroupCount
		if err := vrows.Scan(&c.Key, &c.N); err != nil {
			vrows.Close()
			return g, err
		}
		g.Vendors = append(g.Vendors, c)
	}
	if err := vrows.Err(); err != nil {
		vrows.Close()
		return g, err
	}
	vrows.Close()

	mrows, err := r.pg.db.QueryContext(ctx,
		`SELECT machine_id, COUNT(*), MAX(machine_name) FROM session_archives`+where+` GROUP BY machine_id`, args...)
	if err != nil {
		return g, err
	}
	for mrows.Next() {
		var c archiveGroupCount
		if err := mrows.Scan(&c.Key, &c.N, &c.Label); err != nil {
			mrows.Close()
			return g, err
		}
		g.Machines = append(g.Machines, c)
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return g, err
	}
	mrows.Close()

	if len(edges) > 0 {
		// 每个界一列「不早于它的有几条」，相邻两列相减就是落在两个界之间的条数；末项是早于最后一个界的。
		sel := []string{"COUNT(*)"}
		targs := make([]any, 0, len(edges)+len(args))
		for _, e := range edges {
			sel = append(sel, "COUNT(CASE WHEN archived_at>=? THEN 1 END)")
			targs = append(targs, e.UTC())
		}
		targs = append(targs, args...)
		cum := make([]int, len(edges)+1)
		dest := make([]any, len(cum))
		for i := range cum {
			dest[i] = &cum[i]
		}
		if err := r.pg.db.QueryRowContext(ctx,
			`SELECT `+strings.Join(sel, ", ")+` FROM session_archives`+where, targs...).Scan(dest...); err != nil {
			return g, err
		}
		total := cum[0]
		g.Time = make([]int, len(edges)+1)
		prev := 0
		for i := range edges {
			g.Time[i] = cum[i+1] - prev
			prev = cum[i+1]
		}
		g.Time[len(edges)] = total - prev
	}
	sortArchiveGroups(&g)
	return g, nil
}
