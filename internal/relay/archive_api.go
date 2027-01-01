package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
)

// maxArchiveUploadBytes 收档端点 body（gzip 后）上限：32MB——daemon 侧脱敏前已设 25MB 原始闸、gzip ~1/8，
// 此处给足余量同时防恶意大包打满内存。
const maxArchiveUploadBytes = 32 << 20

// postSessionArchive 收 daemon 上行的会话归档。
//
// 由 daemon 经出站 HTTPS POST（无 account 身份，凭 per-machine token 鉴权）：Verify token → 解本机 owner
// → 二次脱敏校验 → jsonl→md → 落 OSS（jsonl/md/meta 三对象）→ 写 session_archives 索引（绑 owner）。
// token 无效 → 401；归档开关关 → 403。owner 为空（dev/bootstrap）→ 归档落 _dev 命名空间、web dev 逃生可见。
func (a *App) postSessionArchive(c *gin.Context) {
	if !a.cfg.SessionArchiveEnable {
		c.JSON(http.StatusForbidden, gin.H{"error": "会话归档未启用"})
		return
	}
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		// 校验后端故障 → 503 可重试，不冒充「token 无效」（daemon 归档失败会重试，401 则会误导排障）。
		if errors.Is(err, ErrAuthUnavailable) {
			c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "接入校验暂不可用，请稍后重试"})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	sessionID := c.Query("sessionId")
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺 sessionId"})
		return
	}

	// X-Kite-Archive-Skipped is an HTTP contract: too_large records metadata only,
	// before gzip is read. Unknown values must never fall through to upload.
	if values, present := c.Request.Header[http.CanonicalHeaderKey("X-Kite-Archive-Skipped")]; present {
		if len(values) != 1 || values[0] != "too_large" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_archive_skip"})
			return
		}
		a.saveSkippedArchive(c, sessionID, mt.MachineID, strings.TrimSpace(mt.Owner))
		return
	}

	// 读 gzip body 并解压。
	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxArchiveUploadBytes)
	gzData, err := io.ReadAll(body)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "归档过大"})
		return
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "gzip 解码失败"})
		return
	}
	jsonl, err := io.ReadAll(io.LimitReader(gr, maxArchiveRawBytesRelay))
	_ = gr.Close()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "解压失败"})
		return
	}
	if len(jsonl) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "归档为空"})
		return
	}

	rawSize, _ := strconv.Atoi(c.GetHeader("X-Kite-Archive-Raw-Size"))
	if rawSize <= 0 {
		rawSize = len(jsonl)
	}

	// Verify 已从这枚经过校验的 machine token 同一行取回 owner；复用该不可变结果，
	// 避免校验成功后再做一次可失败查询并把后端故障误写成「无主」。
	owner := strings.TrimSpace(mt.Owner) // 无主（dev/bootstrap）→ ""

	// 会话权威元数据从 relay 自己的 sessions store 取（title/vendor/workspace）。
	// sess 可能取不到（ok=false）：建归档时该会话已不在活跃内存 map
	// （会话已结束被移除 / reconcile 丢弃 / daemon 重连掉出活跃集）→ sess 零值 → vendor/title/
	// workspace 全空 → 归档列「—」。下面 vendor 走回落链兜底（daemon header → 恒 claude-code）。
	sess, found := a.sessions.Get(sessionID)
	if found && sess.MachineID != mt.MachineID {
		c.JSON(http.StatusForbidden, gin.H{"error": "archive_session_denied"})
		return
	}
	// 归档按会话的机器锚点定位：对话被合并改挂到新电脑后，仍落在原电脑名下，回收站状态才不会被绕过。
	archiveMachine := mt.MachineID
	if found {
		archiveMachine = sess.ArchiveMachineOf()
	}
	vendor := archiveVendorFallback(sess.Vendor, c.GetHeader("X-Kite-Archive-Vendor"))

	// 厂商中立化：把该 vendor 的归档源归一化成 claude jsonl schema（codex rollout 转 schema、
	// 其余 vendor 的终端明文快照包成 assistant 文本），使 web parseTranscript / relay jsonlToMarkdown 两条渲染路
	// 无需 per-vendor 分支。claude 原样。归一化在脱敏**前**——脱敏对归一化产物同样生效（下方二次脱敏校验）。
	jsonl = normalizeArchiveToClaudeJSONL(jsonl, vendor)
	if len(jsonl) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "归档为空"})
		return
	}

	// 二次脱敏校验（[ 双层兜底）：daemon 已脱一遍，relay 对**归一化产物**再校验；仍命中则强制再脱 + 告警
	// （daemon 脱敏漏网或被旁路时的最后一道闸——绝不让密钥落库）。
	redacted := redact.JSONLines(jsonl)
	if redact.HasSecret(jsonl) {
		a.log.Warn("会话归档二次脱敏命中残留密钥，relay 强制再脱", zap.String("session", sessionID), zap.String("machine", mt.MachineID))
	}
	jsonl = redacted

	// 归档归属 = 发起 actor（AC-16）：grantee 起的会话归 grantee（StartedBy），
	// 而非恒 OwnerOf(machine)。StartedBy 已持久化——重启 Hydrate 回填
	// 仍取回真值，归档归属跨重启正确；仅 dev/旧档无 StartedBy 时优雅回落 OwnerOf。
	// owner 仍能看自己机器上 grantee 归档走 owner-of-machine 路径（archiveOwnedRow 叠加，AC-17），与本归属正交。
	// [should-fix STB-1] **排除 dev 逃生身份**：dev 模式 actor="web"，StartedBy 会是 "web" → 归档 AccountID="web"；
	// 但 getArchivedSessions/archiveOwnedRow 对 dev 把 accountID 归一成 ""（dev 归档落 _dev 命名空间），导致
	// dev 归档列表再也查不到（dev 归档回归）。故取 StartedBy 前排除 dev 逃生，保持 dev 归档归 ""（语义不回归）。
	archiveAccount := archiveAccountFor(owner, sess)
	userID := archiveUserID(archiveAccount)

	// jsonl→md + meta。
	md, meta := jsonlToMarkdown(jsonl, sessionID, true, rawSize)
	if meta.Title == "" {
		meta.Title = sess.Title
	}
	metaJSON, _ := json.Marshal(meta)

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	objectSession := sessionID
	if a.storage != nil {
		var generationErr error
		objectSession, generationErr = a.storage.archiveObjectSession(ctx, userID, archiveMachine, sessionID)
		if generationErr != nil {
			a.log.Warn("archive generation unavailable", zap.Error(generationErr))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage_archive_unavailable"})
			return
		}
	}
	keyJSONL := archiveKey(userID, archiveMachine, objectSession, archiveExtJSONL)
	keyMD := archiveKey(userID, archiveMachine, objectSession, archiveExtMD)
	keyMeta := archiveKey(userID, archiveMachine, objectSession, archiveExtMeta)
	put := func(ctx context.Context) error {
		for _, up := range []struct {
			key  string
			data []byte
			ct   string
		}{
			{keyJSONL, jsonl, "application/x-ndjson"},
			{keyMD, md, "text/markdown; charset=utf-8"},
			{keyMeta, metaJSON, "application/json"},
		} {
			if err := a.archiveStore.Put(ctx, up.key, up.data, up.ct); err != nil {
				a.log.Warn("会话归档落存储失败", zap.String("key", keyTail(up.key)), zap.Error(err))
				return archivePutError{err}
			}
		}
		return nil
	}

	title := meta.Title
	if title == "" {
		title = sessionID
	}
	// 归档时解析机器显示名（[修真机反馈：列表「机器」列显 UUID]）：会话刚结束、机器几乎必然还连着，此刻从
	// registry 取 DisplayName||Hostname 存进归档。归档自包含——机器日后重接入换 id / 被撤，web 仍显此名而非裸 id。
	machineName := ""
	if m, ok := a.registry.Get(archiveMachine); ok {
		if machineName = m.DisplayName; machineName == "" {
			machineName = m.Hostname
		}
	}
	row := SessionArchive{
		ID:          "arch_" + uuid.NewString(),
		SessionID:   sessionID,
		AccountID:   archiveAccount,
		MachineID:   archiveMachine,
		MachineName: machineName,
		Title:       title,
		Vendor:      vendor,
		Workspace:   sess.Workspace,
		KeyJSONL:    keyJSONL,
		KeyMD:       keyMD,
		KeyMeta:     keyMeta,
		Status:      archiveStatusArchived,
		Redacted:    true,
		RawSize:     int64(rawSize),
		ArchivedAt:  time.Now(),
	}
	var putErr archivePutError
	if err := a.saveUploadedArchive(ctx, row, owner, mt.MachineID, put); errors.Is(err, errFrozenConvRecord) || errors.Is(err, errArchiveCredentialGone) {
		c.JSON(http.StatusForbidden, gin.H{"error": "archive_session_denied"})
		return
	} else if errors.Is(err, ErrAuthUnavailable) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
		return
	} else if errors.As(err, &putErr) {
		c.JSON(http.StatusBadGateway, gin.H{"error": "归档落存储失败"})
		return
	} else if err != nil {
		a.log.Warn("会话归档写索引失败", zap.String("session", sessionID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "归档写索引失败"})
		return
	}
	a.log.Info("会话归档已落存储 + 索引",
		zap.String("session", sessionID), zap.String("owner", owner),
		zap.String("backend", a.archiveStore.Backend()), zap.Int("rawBytes", rawSize))
	c.JSON(http.StatusOK, gin.H{"id": row.ID, "backend": a.archiveStore.Backend()})
}

type archivePutError struct{ error }

func (e archivePutError) Unwrap() error { return e.error }

type archiveUploadStore interface {
	WithArchiveUpload(context.Context, SessionArchive, string, archiveCredentialHold, func(context.Context) error) error
}

// saveUploadedArchive stores the objects, then the index row. A repository
// that keeps conversation streams refuses a session frozen or deleted for purge.
func (a *App) saveUploadedArchive(ctx context.Context, row SessionArchive, owner, machine string, put func(context.Context) error) error {
	if put == nil {
		put = func(context.Context) error { return nil }
	}
	return a.withArchiveCredential(ctx, machine, func(ctx context.Context, hold archiveCredentialHold) error {
		if store, ok := a.archiveRepo.(archiveUploadStore); ok {
			return store.WithArchiveUpload(ctx, row, owner, hold, put)
		}
		if err := hold(ctx, nil); err != nil {
			return err
		}
		if err := put(ctx); err != nil {
			return err
		}
		return a.archiveRepo.Save(ctx, row)
	})
}

// saveSkippedArchive writes only an index, never an object.
func (a *App) saveSkippedArchive(c *gin.Context, sessionID, machineID, owner string) {
	rawSize, err := strconv.ParseInt(c.GetHeader("X-Kite-Archive-Raw-Size"), 10, 64)
	vendor := strings.TrimSpace(c.GetHeader("X-Kite-Archive-Vendor"))
	if err != nil || rawSize <= 0 || vendor == "" || len(vendor) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_archive_skip_metadata"})
		return
	}
	sess, found := a.sessions.Get(sessionID)
	if found && sess.MachineID != machineID {
		c.JSON(http.StatusForbidden, gin.H{"error": "archive_session_denied"})
		return
	}
	archiveMachine := machineID
	if found {
		archiveMachine = sess.ArchiveMachineOf() // 与正式归档同一个锚点
	}
	title := sess.Title
	if title == "" {
		title = sessionID
	}
	machineName := ""
	if m, ok := a.registry.Get(archiveMachine); ok {
		machineName = m.DisplayName
		if machineName == "" {
			machineName = m.Hostname
		}
	}
	row := SessionArchive{ID: "arch_" + uuid.NewString(), SessionID: sessionID, AccountID: archiveAccountFor(owner, sess), MachineID: archiveMachine, MachineName: machineName, Title: title, Vendor: vendor, Workspace: sess.Workspace, Status: archiveStatusArchived, StorageStatus: archiveSkippedTooLarge, RawSize: rawSize, ArchivedAt: time.Now()}
	if err := a.saveUploadedArchive(c.Request.Context(), row, owner, machineID, nil); errors.Is(err, errFrozenConvRecord) || errors.Is(err, errArchiveCredentialGone) {
		c.JSON(http.StatusForbidden, gin.H{"error": "archive_session_denied"})
		return
	} else if errors.Is(err, ErrAuthUnavailable) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
		return
	} else if err != nil {
		a.log.Warn("会话归档写索引失败", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "archive_index_unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": row.ID, "storageStatus": row.StorageStatus})
}

// archiveAccountFor 选取归档归属 account：
//   - 优先发起 actor（sess.StartedBy，grantee 起的会话归 grantee）——StartedBy 已持久化（migration 0026），
//     relay 重启后 Hydrate 回填仍取回真值，归属跨重启正确（治此前回落 owner 误归属）。
//   - 排除 dev 逃生身份（actor="web"/""）：保持归 owner（dev 归档落 _dev 命名空间不回归，[should-fix STB-1]）。
//   - StartedBy 空（dev/旧档/无 StartedBy）→ 回落 OwnerOf(machine)=owner（优雅降级）。
//
// 行为与此前内联逻辑（archive_api.go:98-101）完全一致，仅抽出为纯函数供 AC-12 单测断言归属选取。
func archiveAccountFor(owner string, sess Session) string {
	if sess.StartedBy != "" && !isDevEscapeActor(sess.StartedBy) {
		return sess.StartedBy
	}
	return owner
}

// maxArchiveRawBytesRelay 解压上限（防 gzip 炸弹）：64MB，宽于 daemon 侧 25MB 原始闸。
const maxArchiveRawBytesRelay = 64 << 20

// 归档列表的页大小：网页滚动翻页默认 20、单页最多 100；旧的 offset 形态单页同样最多 100。
const (
	archivePageDefault = 20
	archivePageMax     = 100
)

var errArchiveOwnershipUnavailable = errors.New("archive ownership unavailable")

// archiveSpecFor 给 actor 生成「能看到哪些归档」的查询底子：本人名下 ∪ 自有机器上他人起的。
// dev 逃生身份（actor ""/"web"）看 _dev 命名空间，没有自有机器。
func (a *App) archiveSpecFor(actor string) (ArchiveListSpec, error) {
	if isDevEscapeActor(actor) {
		return ArchiveListSpec{AccountID: ""}, nil
	}
	owned, err := a.machineIDsOwnedStrictChecked(actor)
	if err != nil {
		return ArchiveListSpec{}, errArchiveOwnershipUnavailable
	}
	ids := make([]string, 0, len(owned))
	for id := range owned {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ArchiveListSpec{AccountID: actor, MachineIDs: ids}, nil
}

// archiveKeywordMachineIDs 找出显示名命中关键字的机器：旧归档没存机器名，列表上显示的是 registry 里的名字，
// 搜索要和列出来的名字一致，所以把这些机器交给查询，让它们名下机器名为空的旧归档也算命中。
// 只在 spec 里的自有机器里找：别人的机器名不该参与这个人的搜索，也不让交给查询的编号随全站机器数增长。
// dev 逃生身份没有「自有机器」的概念，仍按 registry 全量找。
func (a *App) archiveKeywordMachineIDs(keyword string, spec ArchiveListSpec) []string {
	kw := strings.ToLower(strings.TrimSpace(keyword))
	if kw == "" || a.registry == nil {
		return nil
	}
	own := map[string]struct{}{}
	for _, id := range spec.MachineIDs {
		own[id] = struct{}{}
	}
	dev := isDevEscapeActor(spec.AccountID)
	var ids []string
	for _, m := range a.registry.List() {
		if _, mine := own[m.ID]; !mine && !dev {
			continue
		}
		name := m.DisplayName
		if name == "" {
			name = m.Hostname
		}
		if name != "" && strings.Contains(strings.ToLower(name), kw) {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

// archiveSpecFromQuery 读列表请求里的筛选：q、vendor、machineId、since（含）/ before（不含，RFC3339）。
// 参数不合法时已经回了 400。
func (a *App) archiveSpecFromQuery(c *gin.Context, actor string) (ArchiveListSpec, bool) {
	spec, err := a.archiveSpecFor(actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "机器归属校验暂不可用，请稍后重试"})
		return spec, false
	}
	f, ok := parseArchiveWebFilter(c)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return spec, false
	}
	spec.Vendor, spec.MachineID, spec.Since, spec.Before = f.Vendor, f.MachineID, f.Since, f.Before
	spec.Keyword = strings.TrimSpace(c.Query("q"))
	spec.KeywordSessionID = true
	spec.KeywordMachineIDs = a.archiveKeywordMachineIDs(spec.Keyword, spec)
	return spec, true
}

// getArchivedSessions 列出当前 owner 的归档会话（owner 守门）。
// dev 逃生身份（actor ""/"web"）列 _dev 命名空间归档（与收档 owner="" → userID=_dev 对应）。
//
// 两种形态，数据走同一条库内查询（archive_query.go）：
//   - 滚动翻页（带 paging=1 或 after）：?q&vendor&machineId&since&before&limit&after → {items,next}，
//     第一页另带 total（该筛选条件下的全量，页脚「共 N 条」用）。左栏的分组计数不挂在这里，走 GET /archives/groups。
//   - 旧的页码形态（其余请求）：?q&limit&offset[&groups=1&timeEdges] → {archives,total,limit,offset[,groups]}，
//     给还没迁到翻页的调用方（App、文档应用）留着。
func (a *App) getArchivedSessions(c *gin.Context) {
	actor := webActor(c)
	spec, ok := a.archiveSpecFromQuery(c, actor)
	if !ok {
		return
	}
	_, hasAfter := c.GetQuery(cursorParamAfter)
	if c.Query("paging") == "1" || hasAfter {
		a.getArchivedSessionsCursor(c, spec)
		return
	}
	a.getArchivedSessionsOffset(c, spec)
}

func (a *App) archiveListFailed(c *gin.Context, err error) {
	a.log.Warn("列归档失败", zap.Error(err))
	c.JSON(http.StatusInternalServerError, gin.H{"error": "查询失败"})
}

type archiveCursorPage struct {
	CursorPage[SessionArchive]
	// Total 只在第一页给：该筛选条件下可见归档的全量。
	Total *int `json:"total,omitempty"`
}

func (a *App) getArchivedSessionsCursor(c *gin.Context, spec ArchiveListSpec) {
	limit, after, ok := parseCursorPageQuery(c, archivePageDefault, archivePageMax)
	if !ok {
		return
	}
	spec.Limit = limit + 1 // 多要一行，判断后面还有没有
	if after != nil {
		spec.HasAfter, spec.AfterAt, spec.AfterID = true, time.UnixMicro(after.Key).UTC(), after.ID
	}
	rows, err := a.archiveRepo.ListPage(c.Request.Context(), spec)
	if err != nil {
		a.archiveListFailed(c, err)
		return
	}
	page := archiveCursorPage{CursorPage: CursorPage[SessionArchive]{Items: rows}}
	if len(rows) > limit {
		page.Items = rows[:limit]
		last := page.Items[limit-1]
		page.Next = encodeCursor(last.ArchivedAt.UnixMicro(), last.ID)
	}
	if page.Items == nil {
		page.Items = []SessionArchive{}
	}
	if after == nil {
		total, err := a.archiveRepo.Count(c.Request.Context(), spec)
		if err != nil {
			a.archiveListFailed(c, err)
			return
		}
		page.Total = &total
	}
	// 机器名回填只对当页的行做（旧归档没存机器名，从 registry 解析）。
	backfillMachineNames(page.Items, a.registry)
	c.JSON(http.StatusOK, page)
}

func (a *App) getArchivedSessionsOffset(c *gin.Context, spec ArchiveListSpec) {
	p := parsePageParams(c, archivePageMax)
	edges, err := parseArchiveTimeEdges(c.Query("timeEdges"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	ctx := c.Request.Context()
	resp := gin.H{}
	if c.Query("groups") == "1" {
		g, err := a.archiveRepo.GroupCounts(ctx, spec.keywordOnly(), edges)
		if err != nil {
			a.archiveListFailed(c, err)
			return
		}
		a.labelArchiveGroups(&g)
		resp["groups"] = g
	}
	total, err := a.archiveRepo.Count(ctx, spec)
	if err != nil {
		a.archiveListFailed(c, err)
		return
	}
	spec.Skip, spec.Limit = p.Offset, p.Limit
	rows, err := a.archiveRepo.ListPage(ctx, spec)
	if err != nil {
		a.archiveListFailed(c, err)
		return
	}
	if rows == nil {
		rows = []SessionArchive{}
	}
	backfillMachineNames(rows, a.registry)
	resp["archives"], resp["total"], resp["limit"], resp["offset"] = rows, total, p.Limit, p.Offset
	c.JSON(http.StatusOK, resp)
}

// getArchiveGroups 回左栏三种分组的计数：?q&timeEdges。计数在「关键词已筛、分组维度未筛」的集合上算，
// 只在进入页面、换关键词、删除之后取一次，不随翻页重算。
func (a *App) getArchiveGroups(c *gin.Context) {
	actor := webActor(c)
	spec, ok := a.archiveSpecFromQuery(c, actor)
	if !ok {
		return
	}
	edges, err := parseArchiveTimeEdges(c.Query("timeEdges"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
		return
	}
	g, err := a.archiveRepo.GroupCounts(c.Request.Context(), spec.keywordOnly(), edges)
	if err != nil {
		a.archiveListFailed(c, err)
		return
	}
	a.labelArchiveGroups(&g)
	c.JSON(http.StatusOK, g)
}

// labelArchiveGroups 给机器分组补显示名：库里取的是归档时存下的名字，旧归档没存的从 registry 解析。
func (a *App) labelArchiveGroups(g *archiveGroups) {
	if a.registry == nil {
		return
	}
	for i := range g.Machines {
		if g.Machines[i].Label != "" {
			continue
		}
		if m, ok := a.registry.Get(g.Machines[i].Key); ok {
			if m.DisplayName != "" {
				g.Machines[i].Label = m.DisplayName
			} else {
				g.Machines[i].Label = m.Hostname
			}
		}
	}
	sortArchiveGroups(g)
}

// parseArchiveWebFilter 读列表的分组筛选：vendor、machineId、since（含）/ before（不含，RFC3339）。
func parseArchiveWebFilter(c *gin.Context) (archiveFilter, bool) {
	f := archiveFilter{Vendor: strings.TrimSpace(c.Query("vendor")), MachineID: strings.TrimSpace(c.Query("machineId"))}
	for key, dst := range map[string]*time.Time{"since": &f.Since, "before": &f.Before} {
		if raw := strings.TrimSpace(c.Query(key)); raw != "" {
			at, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				return archiveFilter{}, false
			}
			*dst = at.UTC()
		}
	}
	return f, true
}

// visibleArchives 返回 actor 正常列表可见的同一并集。limit 仅约束每个来源；0 表示不限，
// 供“一键清空”真正覆盖全部历史，避免只清列表翻到的那一段。
func (a *App) visibleArchives(ctx context.Context, actor string, limit int) ([]SessionArchive, error) {
	accountID := actor
	if isDevEscapeActor(actor) {
		accountID = ""
	}
	list, err := a.archiveRepo.ListByAccount(ctx, accountID, limit)
	if err != nil {
		return nil, err
	}
	if isDevEscapeActor(actor) {
		return list, nil
	}
	owned, err := a.machineIDsOwnedStrictChecked(actor)
	if err != nil {
		return nil, errArchiveOwnershipUnavailable
	}
	if len(owned) == 0 {
		return list, nil
	}
	ids := make([]string, 0, len(owned))
	for id := range owned {
		ids = append(ids, id)
	}
	extra, err := a.archiveRepo.ListByMachineIDs(ctx, ids, limit)
	if err != nil {
		return nil, err
	}
	return mergeArchivesDedup(list, extra, 0), nil
}

// backfillMachineNames 给「机器名为空」的旧归档（#223 之前归档、当时未存 machine_name）回填显示名：
// 从 registry 解析 DisplayName||Hostname（机器只要仍注册——在线或离线但未被驱逐——即可恢复名）。
// 真正被驱逐出 registry 的机器解析不到，web 端再回落裸 id（CSS 省略 + title 悬浮）。registry nil
// （单测 / 无机群）则原样返回。不写库（registry 为权威源，每次列档即解析）。
func backfillMachineNames(list []SessionArchive, reg *Registry) {
	if reg == nil {
		return
	}
	for i := range list {
		if list[i].MachineName != "" {
			continue
		}
		m, ok := reg.Get(list[i].MachineID)
		if !ok {
			continue
		}
		if m.DisplayName != "" {
			list[i].MachineName = m.DisplayName
		} else if m.Hostname != "" {
			list[i].MachineName = m.Hostname
		}
	}
}

// getSessionArchive 回放一条归档（owner 守门）：从存储拉回 jsonl + md 内容返给 web 渲染。
// 非本人 / 不存在 → 404（不暴露存在性，与跨租 replay 同口径）。
//
// accountId = 归档真实归属（AC-16：grantee 起的会话归 grantee，非恒 OwnerOf(machine)）。
// 必须下发，因为 **owner 也能看自己机器上 grantee 起的归档**（AC-17 并集，archiveOwnedRow），
// 故本响应的归档 AccountID **可能 ≠ 请求者 actor** —— 消费方无从判断这条到底是谁的。
// 文档应用摄入归档时用它校验归属，避免将他人的对话计入当前账号；
// 此前 detail 不回传该字段，文档应用侧的归属校验恒拿到空值、永远无法生效，污染静默发生。
// 无新增泄露：列表端点 getArchivedSessions 序列化 SessionArchive 时本就下发 accountId
// （archive_repo.go `json:"accountId"`），能拿到本 detail 的人在列表里已能看到同一条的归属。
// dev 逃生下 AccountID 归一为 ""（_dev 命名空间语义，见 archiveAccountFor），此处如实回传空串。
func (a *App) getSessionArchive(c *gin.Context) {
	row, ok := a.archiveOwnedRow(c)
	if !ok {
		return
	}
	if row.StorageStatus == archiveSkippedTooLarge {
		c.JSON(http.StatusConflict, gin.H{"error": "archive_not_stored"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()
	jsonlData, _ := a.archiveStore.Get(ctx, row.KeyJSONL)
	mdData, _ := a.archiveStore.Get(ctx, row.KeyMD)
	c.JSON(http.StatusOK, gin.H{
		"id":            row.ID,
		"sessionId":     row.SessionID,
		"accountId":     row.AccountID,
		"storageStatus": row.StorageStatus,
		"title":         row.Title,
		"vendor":        row.Vendor,
		"workspace":     row.Workspace,
		"archivedAt":    row.ArchivedAt,
		"jsonl":         string(jsonlData),
		"md":            string(mdData),
	})
}

// deleteSessionArchive creates a trash preview only. Object and source state
// remain unchanged until the actual archive owner confirms its decision card.
func (a *App) deleteSessionArchive(c *gin.Context) {
	if a.archiveRepo == nil {
		storageWriteError(c, storageErr("storage_usage_unavailable"))
		return
	}
	row, ok := a.archiveOwnedRow(c)
	if !ok {
		return
	}
	if err := a.storageReady(); err != nil {
		storageWriteError(c, err)
		return
	}
	owner := webActor(c)
	t, err := a.storage.previewStorage(c.Request.Context(), owner, "user", archiveDeleteActor, "trash", []storageSelection{{Kind: "archive", ID: row.ID}}, false)
	if err != nil {
		storageWriteError(c, err)
		return
	}
	a.broadcastStorageDecision(t)
	c.JSON(200, t)
}

func (a *App) deleteAllSessionArchives(c *gin.Context) {
	owner := webActor(c)
	if err := a.storageReady(); err != nil {
		storageWriteError(c, err)
		return
	}
	rows, err := a.visibleArchives(c.Request.Context(), owner, 0)
	if err != nil {
		storageWriteError(c, storageErr("storage_usage_unavailable"))
		return
	}
	selections := []storageSelection{}
	for _, r := range rows {
		if r.AccountID == owner {
			selections = append(selections, storageSelection{Kind: "archive", ID: r.ID})
		}
	}
	if len(selections) == 0 {
		c.JSON(200, gin.H{"items": []any{}})
		return
	}
	t, err := a.storage.previewStorage(c.Request.Context(), owner, "user", owner, "trash", selections, false)
	if err != nil {
		storageWriteError(c, err)
		return
	}
	a.broadcastStorageDecision(t)
	c.JSON(200, t)
}

// archiveOwnedRow 取路径 :id 的归档行并做 owner 守门：非本人 / 不存在统一 404。
// 复用 dev 逃生语义（actor ""/"web" 看 _dev 归档 = AccountID ""）。
func (a *App) archiveOwnedRow(c *gin.Context) (SessionArchive, bool) {
	id := c.Param("id")
	row, found, err := a.archiveRepo.Get(c.Request.Context(), id)
	if err != nil || !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "归档不存在"})
		return SessionArchive{}, false
	}
	actor := webActor(c)
	// 可见 = 自己 AccountID 的归档（grantee 看自己的）∪ 自己拥有机器上的全部归档（owner-of-machine，
	// 叠加跨租守门、非替换）。dev 逃生看 _dev 归档（语义不回归）。
	if !isDevEscapeActor(actor) && actor != row.AccountID {
		owns, ownerErr := a.ownsMachineStrictChecked(actor, row.MachineID)
		if ownerErr != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "机器归属校验暂不可用，请稍后重试"})
			return SessionArchive{}, false
		}
		if !owns {
			a.log.Warn("拒绝跨租访问他人归档", zap.String("id", id), zap.String("owner", row.AccountID), zap.String("actor", actor))
			c.JSON(http.StatusNotFound, gin.H{"error": "归档不存在"})
			return SessionArchive{}, false
		}
	}
	return row, true
}

// ownsMachineStrictChecked 报告 actor 是否**严格拥有**该机（OwnerOf==actor）。用于
// owner-of-machine 归档可见路径——不含无主机器 / 分享 grant。
// 归属存储失败必须显式上抛，不能由无损 wrapper 吞错后冒充“不属于”。
func (a *App) ownsMachineStrictChecked(actor, machineID string) (bool, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return false, nil
	}
	owner, ok, err := lookupMachineOwner(a.authn, machineID)
	if err != nil {
		return false, err
	}
	return ok && owner == actor, nil
}

// mergeArchivesDedup 合并两批归档（按 ID 去重，归档时间倒序，截断到 limit）。owner 看到的 = 自己 AccountID
// 的归档 ∪ 自己拥有机器上的全部归档（并集）。
func mergeArchivesDedup(a, b []SessionArchive, limit int) []SessionArchive {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]SessionArchive, 0, len(a)+len(b))
	for _, lst := range [][]SessionArchive{a, b} {
		for _, row := range lst {
			if _, ok := seen[row.ID]; ok {
				continue
			}
			seen[row.ID] = struct{}{}
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArchivedAt.After(out[j].ArchivedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// archiveVendorFallback 求归档行的 vendor（回落链，根治「归档 agent 列空」）。
//
// 回落顺序：① 活跃会话内存 map 的 sess.Vendor（命中即权威）；② daemon 上传时带的
// X-Kite-Archive-Vendor header（建档时会话已不在活跃集 → sess 零值 vendor 空，daemon 的 meta.vendor
// 才是权威）；③ 都空 → "claude-code"。
//
// 归档放开全 vendor 后，②的 header vendor 才是权威（codex/opencode 归档不再是 claude）——
// **优先 header**：daemon 建档时 meta.vendor 权威且随 header 上行，比可能滞后/掉出活跃集的 sess.Vendor 更可信；
// 仅 header 缺失才回落 sess.Vendor，再回落 claude-code（旧档 / 无 header 的兼容兜底）。
func archiveVendorFallback(sessVendor, headerVendor string) string {
	if v := strings.TrimSpace(headerVendor); v != "" {
		return v
	}
	if v := strings.TrimSpace(sessVendor); v != "" {
		return v
	}
	return "claude-code"
}

// archiveUserID 把 owner 映射成 OSS Key 的 userID 段：空（dev/bootstrap）→ "_dev"（KeyBuilder 禁空 userID）。
func archiveUserID(owner string) string {
	if owner == "" {
		return "_dev"
	}
	return owner
}
