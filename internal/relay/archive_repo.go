package relay

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// 归档状态枚举：禁散落魔法串。Go 侧赋值/比较走常量；SQL 语句内的 'archived'/'deleted'
// 字面量与之对应（值一致），不参数化（DDL/WHERE 字面量是惯例，可读 > 参数化）。
const (
	archiveStatusArchived  = "archived"
	archiveStatusDeleted   = ext.ArchiveStatusDeleted
	archiveStored          = "stored"
	archiveSkippedTooLarge = "skipped_too_large"
)

type SessionArchive = ext.SessionArchive

// ArchiveRepo 持久化会话归档索引。nil 不允许——app 总挂内存兜底（memArchiveRepo），
// 让 dev / 无 DSN 也能列/读/删（重启丢，但链路通）。接真 DSN 时换 mysqlArchiveRepo（重启不丢）。
type ArchiveRepo interface {
	Save(ctx context.Context, a SessionArchive) error
	// ListByAccount 返回某 owner 未删除的归档（按归档时间倒序），limit<=0 不限。
	ListByAccount(ctx context.Context, accountID string, limit int) ([]SessionArchive, error)
	// ListByMachineIDs 返回这些机器上未删除的归档（按归档时间倒序）：
	// owner 看自己拥有机器上 grantee 起的归档（AccountID 是 grantee、但 MachineID 属 owner）。limit<=0 不限。
	// machineIDs 空 → 返回空（不全表扫）。
	ListByMachineIDs(ctx context.Context, machineIDs []string, limit int) ([]SessionArchive, error)
	// ListPage 按条件取一段（筛选 / 排序 / 游标或 Skip 都在库里做，不整批读进内存）：返回 [Skip, Skip+Limit) 这一段。
	// 调用方要判断「后面还有没有」就多要一行（Limit+1）。
	ListPage(ctx context.Context, spec ArchiveListSpec) ([]SessionArchive, error)
	// Count 数满足条件的归档总数（忽略游标、Skip、Limit）。
	Count(ctx context.Context, spec ArchiveListSpec) (int, error)
	// GroupCounts 在满足条件的归档上数左栏的三种分组：时间（edges 给界，从新到旧）、智能体、机器。
	GroupCounts(ctx context.Context, spec ArchiveListSpec, edges []time.Time) (archiveGroups, error)
	// Get 取一条归档（含已删？否——已删返回 found=false，回放/删除据此 404 幂等）。
	Get(ctx context.Context, id string) (SessionArchive, bool, error)
}

// archiveTitleStore 按会话 ID 定向取归档标题（只取 session_id 与 title 两列）。
// 单独一个小接口、不进 ArchiveRepo 主契约：只有「谁在消耗流量」回落取名字用它，且只取调用方点名的会话，
// 不整批读归档（整批带全部列读取是 那次 503 的读法，别回去）。
// 只认 accountID 自己名下的归档：别人在你机器上开的会话，归档记在对方名下，这里不借来用（取不到名字，由调用方合并成一行）。
type archiveTitleStore interface {
	TitlesBySessionIDs(ctx context.Context, accountID string, sessionIDs []string) (map[string]string, error)
}

// archivedSessionInfo 是一条归档里「认出这是哪个会话」要的几样：标题、智能体厂商、归档当时的机器显示名。
type archivedSessionInfo = ext.ArchivedSessionInfo

// ── 存量回洗要的两件小事──
//
// 单独两个小接口、不进 ArchiveRepo 主契约：它们只服务于一次性的运维回洗，
// 让主契约替一个回洗工具变宽是不划算的。

// ── 内存实现（dev / 无 DSN / 单测）──

type memArchiveRepo struct {
	recordWriteMu sync.Mutex
	mu            sync.RWMutex
	rows          map[string]SessionArchive
	// digestState 是提炼队列的状态：MySQL 那边是表上的三列，
	// 内存这边单独一张表，免得动 SessionArchive 的形状——它是对外的 JSON 契约。
	digestState map[string]memArchiveDigestState
	// recordState 同理：会话记录的索引列，按归档编号存。
	recordState map[string]ArchiveRecordState
}

// memArchiveDigestState 对应 session_archives 的 digested_at / digest_version / digest_attempts。
type memArchiveDigestState struct {
	at       time.Time
	version  int
	attempts int
}

func newMemArchiveRepo() *memArchiveRepo {
	return &memArchiveRepo{
		rows:        make(map[string]SessionArchive),
		digestState: make(map[string]memArchiveDigestState),
		recordState: make(map[string]ArchiveRecordState),
	}
}

// withDigest 把提炼状态填回这一行——内存这边它单存一张表（免动 SessionArchive 的形状），
// 但**读出来的行必须带上它**，否则「什么时候被记住的」在 dev / 单测里永远是空的。
// 调用方持读锁。
func (r *memArchiveRepo) withDigest(a SessionArchive) SessionArchive {
	if state, ok := r.digestState[a.ID]; ok && !state.at.IsZero() {
		at := state.at
		a.DigestedAt = &at
	}
	return a
}

func validArchiveStorageStatus(a *SessionArchive) error {
	if a.StorageStatus == "" {
		a.StorageStatus = archiveStored
	}
	if a.StorageStatus != archiveStored && a.StorageStatus != archiveSkippedTooLarge {
		return fmt.Errorf("invalid archive storage status")
	}
	return nil
}

func (r *memArchiveRepo) Save(_ context.Context, a SessionArchive) error {
	if err := validArchiveStorageStatus(&a); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[a.ID] = a
	return nil
}

func (r *memArchiveRepo) ListByAccount(_ context.Context, accountID string, limit int) ([]SessionArchive, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []SessionArchive
	for _, a := range r.rows {
		if a.Status == archiveStatusDeleted || a.AccountID != accountID {
			continue
		}
		out = append(out, r.withDigest(a))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArchivedAt.After(out[j].ArchivedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// TitlesBySessionIDs 见 archiveTitleStore。同一会话有多条归档时取最近一条非空标题。
func (r *memArchiveRepo) TitlesBySessionIDs(ctx context.Context, accountID string, sessionIDs []string) (map[string]string, error) {
	info, _ := r.InfoBySessionIDs(ctx, accountID, sessionIDs)
	out := make(map[string]string, len(info))
	for id, i := range info {
		out[id] = i.Title
	}
	return out, nil
}

// InfoBySessionIDs implements ext.ArchiveSessionInfoReader.
func (r *memArchiveRepo) InfoBySessionIDs(_ context.Context, accountID string, sessionIDs []string) (map[string]archivedSessionInfo, error) {
	want := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		want[id] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	latest := map[string]time.Time{}
	out := map[string]archivedSessionInfo{}
	for _, a := range r.rows {
		if _, ok := want[a.SessionID]; !ok || a.Status == archiveStatusDeleted || a.AccountID != accountID || strings.TrimSpace(a.Title) == "" {
			continue
		}
		if prev, seen := latest[a.SessionID]; !seen || a.ArchivedAt.After(prev) {
			latest[a.SessionID] = a.ArchivedAt
			out[a.SessionID] = archivedSessionInfo{Title: a.Title, Vendor: a.Vendor, MachineName: a.MachineName}
		}
	}
	return out, nil
}

func (r *memArchiveRepo) ListByMachineIDs(_ context.Context, machineIDs []string, limit int) ([]SessionArchive, error) {
	if len(machineIDs) == 0 {
		return nil, nil
	}
	set := make(map[string]struct{}, len(machineIDs))
	for _, id := range machineIDs {
		set[id] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []SessionArchive
	for _, a := range r.rows {
		if a.Status == archiveStatusDeleted {
			continue
		}
		if _, ok := set[a.MachineID]; !ok {
			continue
		}
		out = append(out, r.withDigest(a))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArchivedAt.After(out[j].ArchivedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memArchiveRepo) filtered(spec ArchiveListSpec) []SessionArchive {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []SessionArchive
	for _, a := range r.rows {
		a = r.withDigest(a)
		if spec.matches(a) {
			out = append(out, a)
		}
	}
	return out
}

func (r *memArchiveRepo) ListPage(_ context.Context, spec ArchiveListSpec) ([]SessionArchive, error) {
	spec = spec.normalized()
	var afterCursor []SessionArchive
	for _, a := range r.filtered(spec) {
		if spec.after(a) {
			afterCursor = append(afterCursor, a)
		}
	}
	return mergeArchivePages(spec, afterCursor), nil
}

func (r *memArchiveRepo) Count(_ context.Context, spec ArchiveListSpec) (int, error) {
	return len(r.filtered(spec.normalized())), nil
}

func (r *memArchiveRepo) GroupCounts(_ context.Context, spec ArchiveListSpec, edges []time.Time) (archiveGroups, error) {
	list := r.filtered(spec.normalized())
	sortArchives(list, false)
	return countArchiveGroups(list, edges), nil
}

func (r *memArchiveRepo) Get(_ context.Context, id string) (SessionArchive, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.rows[id]
	if !ok || a.Status == archiveStatusDeleted {
		return SessionArchive{}, false, nil
	}
	return r.withDigest(a), true, nil
}

// ── 提炼队列的内存实现──────────────────────────────────────────
//
// 与 MySQL 实现同语义：没提炼过或版本落后的排前面，试过太多次的排掉。
// dev / 无 DSN 也能把记忆整理这条链走通（重启丢，但链路通）。

var _ archiveDigestQueue = (*memArchiveRepo)(nil)

func (r *memArchiveRepo) ListPendingDigest(
	_ context.Context, accountID string, version, limit int,
) ([]SessionArchive, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SessionArchive, 0, limit)
	for _, row := range r.rows {
		if row.AccountID != accountID || row.DeletedAt != nil || row.Status == "deleted" || row.StorageStatus == archiveSkippedTooLarge {
			continue
		}
		state := r.digestState[row.ID]
		if state.attempts >= memoryDigestMaxAttempts {
			continue
		}
		if !state.at.IsZero() && state.version >= version {
			continue
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArchivedAt.After(out[j].ArchivedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memArchiveRepo) MarkDigested(_ context.Context, ids []string, version int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		r.digestState[id] = memArchiveDigestState{at: time.Now().UTC(), version: version}
	}
	return nil
}

func (r *memArchiveRepo) MarkDigestFailed(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.digestState[id]
	state.attempts++
	r.digestState[id] = state
	return nil
}

// SetTitle 改一条归档的标题（回洗用）。
func (r *memArchiveRepo) SetTitle(_ context.Context, id, title string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	row, ok := r.rows[id]
	if !ok {
		return nil // 不在了就算了：回洗不该因为一条消失的归档而失败
	}
	row.Title = title
	r.rows[id] = row
	return nil
}

// ListForRescrub 按归档时间升序翻页列出某 vendor 的未删归档（回洗用）。
// after 为零值时从头开始；游标用 archived_at 严格大于，翻页不重不漏（同一时刻多条的极端情况除外，
// 那时会漏掉同刻的其余几条——回洗是幂等的，再跑一遍即可，不为此引入复合游标）。
func (r *memArchiveRepo) ListForRescrub(
	_ context.Context, vendor string, after time.Time, limit int,
) ([]SessionArchive, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if limit <= 0 {
		limit = 200
	}
	out := make([]SessionArchive, 0, limit)
	for _, row := range r.rows {
		if row.Status == archiveStatusDeleted || row.DeletedAt != nil {
			continue
		}
		if vendor != "" && row.Vendor != vendor {
			continue
		}
		if !after.IsZero() && !row.ArchivedAt.After(after) {
			continue
		}
		out = append(out, r.withDigest(row))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArchivedAt.Before(out[j].ArchivedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
