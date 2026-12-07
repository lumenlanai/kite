package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"
)

// ── 归档工具─────────────────────────────
//
// 🔴 **给工具，不给流程**（用户 2026-08-23 定死）：读几条、先读哪条、什么时候算读完，
// 都归智能体自己规划。云鸢只保证四件事——**列得出、找得着、读得到、记得住读到哪儿了**。
// 因此这里没有批量策略、没有补课进度、没有「读完为止」的调度：那些都是意图。
//
// 病灶： 承诺的是「记忆智能体扫归档提炼」，交出来的是「扫标题」——
// `renderMemoryDigestPrompt` 每条归档只喂五个字段，正文一个字都没进过提炼，
// 而当时那七条工具里也没有一条能读到归档。这几条补上那个缺口。
//
// 🔴 可见性不另写一份：与 `/v1/archives` 同口径——自己 AccountID 的归档 ∪ 自己拥有
// 机器上的归档（`archiveOwnedRow` / `visibleArchives` 的并集）。
const (
	memoryMethodArchiveList         = "kite_list_archives"
	memoryMethodArchiveSearch       = "kite_search_archives"
	memoryMethodArchiveRead         = "kite_read_archive"
	memoryMethodArchiveMarkDigested = "kite_mark_archive_digested"

	archiveToolListDefaultLimit = 50
	archiveToolListMaxLimit     = 200
	archiveToolMarkMaxIDs       = 100
	archiveReadDefaultBytes     = 16 << 10
	archiveReadMaxBytes         = 64 << 10 // 读多少烧多少额度，烧的是用户自己的
	archiveToolFetchCap         = 2000     // 列表扫描上限：够一个账号的全部归档，又不至于全表拖垮

	// 正文检索的三道界：它按条拉对象，成本比列表高一个量级。
	archiveSearchMaxDocs        = 60
	archiveSearchScanBytes      = 256 << 10
	archiveSearchDefaultLimit   = 10
	archiveSearchMaxLimit       = 50
	archiveSearchDefaultContext = 200
	archiveSearchMaxContext     = 600
	archiveSearchHitsPerDoc     = 3

	// 限频：读多少烧多少额度，而额度是用户自己的。搜比读贵一个量级，单独一档更紧的。
	archiveToolReadPerMin   = 120
	archiveToolReadBurst    = 20
	archiveToolSearchPerMin = 20
	archiveToolSearchBurst  = 5

	archiveToolContentUnavailableMsg = "这一条没读到"
)

// 归档正文的两种形态。默认给清洗过的：工具调用过程对提炼毫无用处，
// 却占满上下文、把用户原话冲淡到检索不出来。
const (
	archiveBodyClean = "clean"
	archiveBodyRaw   = "raw"
)

// errArchiveToolUnavailable —— 这个部署没有归档库（内存兜底不实现提炼队列时）。
var errArchiveToolUnavailable = errors.New("archive digest queue unavailable")

// errArchiveGone —— 这条归档没了（不存在 / 已删）。**不静默回空**：
// 空读不出是「没有」还是「没取到」，而两者的处置完全不同。
var errArchiveGone = errors.New("这条归档已经不在了")

type archiveListArgs struct {
	// OnlyPending 只看「还没纳入记忆的」。默认 false = 全都列。
	OnlyPending bool `json:"onlyPending,omitempty"`
	// Query 是标题 / 机器 / 目录 / 工具上的关键词（正文检索走 archive_search）。
	Query     string `json:"query,omitempty"`
	MachineID string `json:"machineId,omitempty"`
	// Vendor 只看某个工具的（与知识页「按智能体」分组同一口径：没记下工具名的旧归档算 claude-code）。
	Vendor string `json:"vendor,omitempty"`
	// WithGroups 一并回按智能体 / 机器分组的计数（在其余条件已筛、智能体与机器未筛的集合上算）。
	WithGroups bool `json:"withGroups,omitempty"`
	// TimeEdges 是按时间分组的界：从新到旧的几个时刻（RFC3339，如今天零点、昨天零点、七天前零点）。
	// 给了且 WithGroups 时，groups 里多一项 time：time[i] 落在 [edges[i], edges[i-1])，末项早于最后一个界。
	// 「今天从哪一刻算起」只有调用方知道（服务端没有用户时区），所以界由调用方给，与网页左栏同一算法。
	TimeEdges []string `json:"timeEdges,omitempty"`
	// Since / Until 是归档时刻的闭区间，RFC3339。
	Since string `json:"since,omitempty"`
	Until string `json:"until,omitempty"`
	// Sort: recent（默认，新的在前）/ oldest。
	Sort   string `json:"sort,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

// archiveToolRow 是列表里的一行。**不外泄 OSS Key**（防越权直构造），
// 时间一律 UTC 的 RFC3339——服务端不做任何时区呈现。
type archiveToolRow struct {
	ID            string `json:"id"`
	StorageStatus string `json:"storageStatus"`
	Title         string `json:"title"`
	MachineID     string `json:"machineId"`
	MachineName   string `json:"machineName,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	Vendor        string `json:"vendor,omitempty"`
	ArchivedAt    string `json:"archivedAt"`
	Bytes         int64  `json:"bytes"`
	Redacted      bool   `json:"redacted,omitempty"`
	// Digested / DigestedAt 是「这条被纳入记忆了吗、什么时候」。
	Digested   bool   `json:"digested"`
	DigestedAt string `json:"digestedAt,omitempty"`
}

func (a *App) archiveListTool(ctx context.Context, owner string, raw json.RawMessage) (any, error) {
	var args archiveListArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = archiveToolListDefaultLimit
	}
	if limit > archiveToolListMaxLimit {
		limit = archiveToolListMaxLimit
	}
	offset := args.Offset
	if offset < 0 {
		offset = 0
	}
	since, err := parseArchiveToolTime(args.Since)
	if err != nil {
		return nil, errors.New("since must be RFC3339")
	}
	until, err := parseArchiveToolTime(args.Until)
	if err != nil {
		return nil, errors.New("until must be RFC3339")
	}
	edges, err := parseArchiveTimeEdges(strings.Join(args.TimeEdges, ","))
	if err != nil {
		return nil, errors.New("timeEdges must be RFC3339 times from newest to oldest (at most 8)")
	}
	spec, err := a.archiveSpecFor(owner)
	if err != nil {
		return nil, err
	}
	spec.OnlyPending = args.OnlyPending
	spec.Keyword = strings.TrimSpace(args.Query)
	spec.KeywordMachineIDs = a.archiveKeywordMachineIDs(spec.Keyword, spec)
	spec.MachineID = strings.TrimSpace(args.MachineID)
	spec.Since = since
	if !until.IsZero() {
		spec.Before = until.Add(time.Microsecond) // until 含：库里时间精度是微秒
	}
	spec.Oldest = strings.EqualFold(strings.TrimSpace(args.Sort), "oldest")
	var groups *archiveGroups
	if args.WithGroups {
		// 分组计数不含智能体筛选：点哪一格会看到几条，不随当前选中的那一格变。
		g, err := a.archiveRepo.GroupCounts(ctx, spec, edges)
		if err != nil {
			return nil, err
		}
		a.labelArchiveGroups(&g)
		groups = &g
	}
	spec.Vendor = strings.TrimSpace(args.Vendor)
	total, err := a.archiveRepo.Count(ctx, spec)
	if err != nil {
		return nil, err
	}
	spec.Skip, spec.Limit = offset, limit
	page, err := a.archiveRepo.ListPage(ctx, spec)
	if err != nil {
		return nil, err
	}
	backfillMachineNames(page, a.registry)
	rows := make([]archiveToolRow, 0, len(page))
	for _, row := range page {
		rows = append(rows, archiveToolRowOf(row))
	}
	out := map[string]any{
		"archives": rows, "total": total, "limit": limit, "offset": offset,
		"onlyPending": args.OnlyPending,
	}
	if groups != nil {
		g := map[string]any{"vendors": groups.Vendors, "machines": groups.Machines}
		if len(edges) > 0 {
			g["time"] = groups.Time
		}
		out["groups"] = g
	}
	return out, nil
}

// archiveCandidates 是列表与正文检索共用的那一份筛选：同一套可见性、同一套条件、
// 同一种排序。两处各写一遍迟早漂成两种口径。
func (a *App) archiveCandidates(
	ctx context.Context, owner string, args archiveListArgs, since, until time.Time,
) ([]SessionArchive, error) {
	list, err := a.visibleArchives(ctx, owner, archiveToolFetchCap)
	if err != nil {
		return nil, err
	}
	backfillMachineNames(list, a.registry)
	query := strings.ToLower(strings.TrimSpace(args.Query))
	machineID := strings.TrimSpace(args.MachineID)
	out := make([]SessionArchive, 0, len(list))
	for _, row := range list {
		if args.OnlyPending && row.DigestedAt != nil {
			continue
		}
		if machineID != "" && row.MachineID != machineID {
			continue
		}
		if !since.IsZero() && row.ArchivedAt.Before(since) {
			continue
		}
		if !until.IsZero() && row.ArchivedAt.After(until) {
			continue
		}
		if query != "" && !archiveMetaMatches(row, query) {
			continue
		}
		out = append(out, row)
	}
	oldestFirst := strings.EqualFold(strings.TrimSpace(args.Sort), "oldest")
	sort.SliceStable(out, func(i, j int) bool {
		if oldestFirst {
			return out[i].ArchivedAt.Before(out[j].ArchivedAt)
		}
		return out[i].ArchivedAt.After(out[j].ArchivedAt)
	})
	return out, nil
}

func archiveMetaMatches(row SessionArchive, lowerQuery string) bool {
	for _, field := range []string{row.Title, row.MachineName, row.MachineID, row.Workspace, row.Vendor} {
		if strings.Contains(strings.ToLower(field), lowerQuery) {
			return true
		}
	}
	return false
}

func parseArchiveToolTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, err
	}
	return at.UTC(), nil
}

func archiveToolRowOf(row SessionArchive) archiveToolRow {
	out := archiveToolRow{
		ID: row.ID, StorageStatus: row.StorageStatus, Title: row.Title, MachineID: row.MachineID, MachineName: row.MachineName,
		Workspace: row.Workspace, Vendor: row.Vendor,
		ArchivedAt: row.ArchivedAt.UTC().Format(time.RFC3339), Bytes: row.RawSize,
		Redacted: row.Redacted,
	}
	if row.DigestedAt != nil {
		out.Digested = true
		out.DigestedAt = row.DigestedAt.UTC().Format(time.RFC3339)
	}
	return out
}

type archiveSearchArgs struct {
	Query       string `json:"query"`
	OnlyPending bool   `json:"onlyPending,omitempty"`
	MachineID   string `json:"machineId,omitempty"`
	Since       string `json:"since,omitempty"`
	Until       string `json:"until,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	// Context 是命中前后各留多少字符。
	Context int `json:"context,omitempty"`
}

// archiveSearchTool 在**正文里**找：给关键词，回哪几条命中、
// 命中在第几字节、前后各一段上下文。随后用 archive_read 从那个 offset 精确取。
//
// 🔴 三道界都在：最多扫 archiveSearchMaxDocs 条、每条只扫前 archiveSearchScanBytes 字节、
// 整轮受 owner 限频。扫不完就**如实说没扫完**，不假装「全库就这几条」。
func (a *App) archiveSearchTool(
	ctx context.Context, owner, sessionID string, raw json.RawMessage,
) (any, error) {
	var args archiveSearchArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	if a.archiveSearchLimiter != nil {
		if ok, retry := a.archiveSearchLimiter.Allow(owner); !ok {
			return nil, fmt.Errorf("搜归档太频繁，%d 秒后再试", int(retry.Seconds())+1)
		}
	}
	limit := args.Limit
	if limit <= 0 {
		limit = archiveSearchDefaultLimit
	}
	if limit > archiveSearchMaxLimit {
		limit = archiveSearchMaxLimit
	}
	window := args.Context
	if window <= 0 {
		window = archiveSearchDefaultContext
	}
	if window > archiveSearchMaxContext {
		window = archiveSearchMaxContext
	}
	since, err := parseArchiveToolTime(args.Since)
	if err != nil {
		return nil, errors.New("since must be RFC3339")
	}
	until, err := parseArchiveToolTime(args.Until)
	if err != nil {
		return nil, errors.New("until must be RFC3339")
	}
	candidates, err := a.archiveCandidates(ctx, owner, archiveListArgs{
		OnlyPending: args.OnlyPending, MachineID: args.MachineID,
	}, since, until)
	if err != nil {
		return nil, err
	}
	truncated := false
	if len(candidates) > archiveSearchMaxDocs {
		candidates = candidates[:archiveSearchMaxDocs]
		truncated = true // 没扫完这件事必须说出来
	}
	lower := strings.ToLower(query)
	matches := make([]map[string]any, 0, limit)
	scanned, unreadable := 0, 0
	for _, row := range candidates {
		if len(matches) >= limit {
			break
		}
		body, format, _, bodyErr := a.archiveBody(ctx, row, archiveBodyClean)
		if bodyErr != nil {
			unreadable++ // 取不到字节的如实计数，不假装它不含关键词
			continue
		}
		scanned++
		if len(body) > archiveSearchScanBytes {
			body = trimToRuneBoundary(body[:archiveSearchScanBytes])
		}
		hits := findArchiveHits(body, lower, window)
		if len(hits) == 0 {
			continue
		}
		match := map[string]any{
			"id": row.ID, "title": row.Title, "format": format, "storageStatus": row.StorageStatus,
			"archivedAt": row.ArchivedAt.UTC().Format(time.RFC3339),
			"hits":       hits, "hitCount": len(hits),
			"digested": row.DigestedAt != nil,
		}
		if row.DigestedAt != nil {
			match["digestedAt"] = row.DigestedAt.UTC().Format(time.RFC3339)
		}
		matches = append(matches, match)
	}
	a.auditArchiveSearch(owner, sessionID, scanned, len(matches))
	return map[string]any{
		"matches": matches, "matchCount": len(matches),
		"scanned": scanned, "candidates": len(candidates),
		"unreadable": unreadable, "truncated": truncated,
		"scanBytesPerArchive": archiveSearchScanBytes,
	}, nil
}

// findArchiveHits 找出关键词在正文里的位置与前后文。offset 是**字节**位置，
// 与 archive_read 的窗口同一把尺子——换算不一致的两把尺子等于没有游标。
func findArchiveHits(body []byte, lowerQuery string, window int) []map[string]any {
	text := string(body)
	lowerText := strings.ToLower(text)
	hits := make([]map[string]any, 0, archiveSearchHitsPerDoc)
	from := 0
	for len(hits) < archiveSearchHitsPerDoc {
		idx := strings.Index(lowerText[from:], lowerQuery)
		if idx < 0 {
			break
		}
		at := from + idx
		start, end := at-window, at+len(lowerQuery)+window
		if start < 0 {
			start = 0
		}
		if end > len(text) {
			end = len(text)
		}
		excerpt := trimToRuneBoundary([]byte(text[start:end]))
		hits = append(hits, map[string]any{
			"offset": at, "excerpt": string(excerpt), "excerptOffset": start,
		})
		from = at + len(lowerQuery)
		if from >= len(lowerText) {
			break
		}
	}
	return hits
}

type archiveReadArgs struct {
	ID     string `json:"id"`
	Offset int    `json:"offset,omitempty"`
	Limit  int    `json:"limit,omitempty"`
	// Format: clean（默认，只留人与 agent 的话和附件占位）/ raw（完整转录，含工具调用过程）。
	Format string `json:"format,omitempty"`
}

// archiveReadTool 按 id 读一条归档的正文，**窗口有界**（offset + limit，字节封顶），
// 并回下一段的游标。读到哪儿、算不算读完由智能体自己判断——这里只负责把字节给它。
func (a *App) archiveReadTool(
	ctx context.Context, owner, sessionID string, raw json.RawMessage,
) (any, error) {
	var args archiveReadArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	id := strings.TrimSpace(args.ID)
	if id == "" {
		return nil, errors.New("id is required")
	}
	want := archiveBodyClean
	switch strings.TrimSpace(args.Format) {
	case "", archiveBodyClean:
	case archiveBodyRaw:
		want = archiveBodyRaw
	default:
		return nil, errors.New("format must be clean or raw")
	}
	// 限频按 owner：读多少烧多少额度，而额度是用户自己的。
	if a.archiveReadLimiter != nil {
		if ok, retry := a.archiveReadLimiter.Allow(owner); !ok {
			return nil, fmt.Errorf("读归档太频繁，%d 秒后再试", int(retry.Seconds())+1)
		}
	}
	limit := args.Limit
	if limit <= 0 {
		limit = archiveReadDefaultBytes
	}
	if limit > archiveReadMaxBytes {
		limit = archiveReadMaxBytes
	}
	offset := args.Offset
	if offset < 0 {
		offset = 0
	}
	row, err := a.archiveVisibleTo(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	data, format, stats, err := a.archiveBody(ctx, row, want)
	if err != nil {
		// 取不到字节（对象存储抖动、对象已不在）如实回报，不假装读过、也不回空。
		a.auditArchiveRead(owner, sessionID, row, 0, 0, "error")
		return nil, err
	}
	total := len(data)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	chunk := trimToRuneBoundary(data[offset:end])
	next := offset + len(chunk)
	result := map[string]any{
		"id": row.ID, "title": row.Title, "format": format, "storageStatus": row.StorageStatus,
		"archivedAt": row.ArchivedAt.UTC().Format(time.RFC3339),
		"offset":     offset, "bytes": len(chunk), "totalBytes": total,
		"content": string(chunk), "eof": next >= total,
		"redacted": row.Redacted,
	}
	if next < total {
		result["nextOffset"] = next
	}
	if stats != nil {
		// 清掉了多少工具调用要说出来——否则一段只剩两句话的转录会被读成「这次会话没干什么」。
		result["cleaned"] = stats
	}
	if row.DigestedAt != nil {
		result["digestedAt"] = row.DigestedAt.UTC().Format(time.RFC3339)
	}
	a.auditArchiveRead(owner, sessionID, row, offset, len(chunk), "ok")
	return result, nil
}

type archiveMarkDigestedArgs struct {
	// ID 与 IDs 都收：一条一条标是常态，一批标也合理。
	ID  string   `json:"id,omitempty"`
	IDs []string `json:"ids,omitempty"`
}

// archiveMarkDigestedTool 记下「这条我读过、提炼完了」。
//
// 🔴 由智能体自己调，**relay 不代劳**：读到哪儿、算不算读完，是它的判断。
// relay 只保管这个事实，不替它下结论。
func (a *App) archiveMarkDigestedTool(
	ctx context.Context, owner, sessionID string, raw json.RawMessage,
) (any, error) {
	var args archiveMarkDigestedArgs
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return nil, errors.New("invalid arguments")
	}
	ids := make([]string, 0, len(args.IDs)+1)
	seen := map[string]bool{}
	for _, candidate := range append(append([]string{}, args.IDs...), args.ID) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		ids = append(ids, candidate)
	}
	if len(ids) == 0 {
		return nil, errors.New("id is required")
	}
	if len(ids) > archiveToolMarkMaxIDs {
		return nil, fmt.Errorf("一次最多标记 %d 条", archiveToolMarkMaxIDs)
	}
	queue, ok := a.archiveRepo.(archiveDigestQueue)
	if !ok {
		return nil, errArchiveToolUnavailable
	}
	marked := make([]string, 0, len(ids))
	missing := make([]string, 0)
	for _, id := range ids {
		if _, err := a.archiveVisibleTo(ctx, owner, id); err != nil {
			if errors.Is(err, errArchiveGone) {
				missing = append(missing, id) // 已删 / 不存在：如实说，不静默当成功
				continue
			}
			return nil, err
		}
		marked = append(marked, id)
	}
	if len(marked) > 0 {
		if err := queue.MarkDigested(ctx, marked, memoryDigestVersion); err != nil {
			return nil, err
		}
		a.auditArchiveDigested(owner, sessionID, marked)
	}
	return map[string]any{
		"marked": marked, "markedCount": len(marked), "missing": missing,
		"digestedAt": time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// archiveVisibleTo 与 `/v1/archives` 同一条可见性守门（archiveOwnedRow）：
// 自己 AccountID 的归档 ∪ 自己拥有机器上的归档。**不另写一份规则。**
func (a *App) archiveVisibleTo(ctx context.Context, owner, id string) (SessionArchive, error) {
	row, found, err := a.archiveRepo.Get(ctx, id)
	if err != nil {
		return SessionArchive{}, err
	}
	if !found {
		return SessionArchive{}, errArchiveGone
	}
	if row.AccountID == owner {
		return row, nil
	}
	owns, err := a.ownsMachineStrictChecked(owner, row.MachineID)
	if err != nil {
		return SessionArchive{}, errors.New("机器归属校验暂不可用，请稍后重试")
	}
	if !owns {
		// 越权一律按「不存在」回，别把别人有没有这条归档也泄出去。
		a.log.Warn("relay: 拒绝跨账号读归档",
			zap.String("archive", id), zap.String("actor", owner), zap.String("owner", row.AccountID))
		return SessionArchive{}, errArchiveGone
	}
	return row, nil
}

// archiveBody 取正文。
//
// want=clean（默认）：从 jsonl 现场清洗，只留人与 agent 的话和附件占位。
// 清洗渲染不出来（这一家的 jsonl 不是这个形状、或对象取不到）就回落既有 md 并
// **如实标注这一份没清洗过**——不拿一份空文本冒充「这次会话没说什么」。
// want=raw：完整转录（md 优先，含工具调用过程）。
//
// 已脱敏（redacted）的照读——脱敏是归档那一刻就做完的事，不在读的时候再做一遍。
func (a *App) archiveBody(
	ctx context.Context, row SessionArchive, want string,
) ([]byte, string, *cleanTranscriptStats, error) {
	if row.StorageStatus == archiveSkippedTooLarge {
		return nil, "", nil, errors.New("archive_not_stored")
	}
	if a.archiveStore == nil {
		return nil, "", nil, errors.New(archiveToolContentUnavailableMsg)
	}
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	fetch := func(key string) []byte {
		if key == "" {
			return nil
		}
		data, err := a.archiveStore.Get(readCtx, key)
		if err != nil || len(data) == 0 {
			return nil
		}
		return data
	}
	if want == archiveBodyClean {
		if jsonl := fetch(row.KeyJSONL); len(jsonl) > 0 {
			if clean, stats, ok := jsonlToCleanTranscript(jsonl); ok {
				return clean, archiveBodyClean, &stats, nil
			}
		}
		if md := fetch(row.KeyMD); len(md) > 0 {
			return md, "markdown-uncleaned", nil, nil
		}
		if jsonl := fetch(row.KeyJSONL); len(jsonl) > 0 {
			return jsonl, "jsonl-uncleaned", nil, nil
		}
		return nil, "", nil, errors.New(archiveToolContentUnavailableMsg)
	}
	if md := fetch(row.KeyMD); len(md) > 0 {
		return md, "markdown", nil, nil
	}
	if jsonl := fetch(row.KeyJSONL); len(jsonl) > 0 {
		return jsonl, "jsonl", nil, nil
	}
	return nil, "", nil, errors.New(archiveToolContentUnavailableMsg)
}

// trimToRuneBoundary 把窗口尾部切在完整字符上：按字节切窗口会把一个汉字劈成两半，
// 拼回去之前那半个字既不是原文、也没法用来核对原话。
func trimToRuneBoundary(chunk []byte) []byte {
	for len(chunk) > 0 && !utf8.Valid(chunk) {
		chunk = chunk[:len(chunk)-1]
	}
	return chunk
}

// auditArchiveRead 记下「谁在什么时候读了哪一条、读了哪一段」。
//
// 🔴 **正文一个字节都不进审计**——审计只保存必要元数据，这是既有红线。
func (a *App) auditArchiveRead(
	owner, sessionID string, row SessionArchive, offset, length int, result string,
) {
	if a.audit == nil {
		return
	}
	a.audit.Log(AuditEntry{
		At: time.Now().UTC(), Kind: AuditMemoryArchiveRead, Actor: owner, SessionID: sessionID,
		MachineID: row.MachineID, Target: row.ID, Result: result,
		Detail: fmt.Sprintf("archive read offset=%d bytes=%d", offset, length),
	})
}

// auditArchiveSearch 同理：只记「扫了几条、命中几条」，关键词与正文都不进审计。
func (a *App) auditArchiveSearch(owner, sessionID string, scanned, matched int) {
	if a.audit == nil {
		return
	}
	a.audit.Log(AuditEntry{
		At: time.Now().UTC(), Kind: AuditMemoryArchiveRead, Actor: owner, SessionID: sessionID,
		Result: "ok", Detail: fmt.Sprintf("archive search scanned=%d matched=%d", scanned, matched),
	})
}

func (a *App) auditArchiveDigested(owner, sessionID string, ids []string) {
	if a.audit == nil {
		return
	}
	a.audit.Log(AuditEntry{
		At: time.Now().UTC(), Kind: AuditMemoryArchiveDigested, Actor: owner, SessionID: sessionID,
		Target: ids[0], Result: "ok",
		Detail: fmt.Sprintf("archive digested count=%d version=%d", len(ids), memoryDigestVersion),
	})
}
