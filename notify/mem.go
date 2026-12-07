package notify

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// MemStore 是 Store 的内存实现（dev / 无 DSN / 单测）：重启即丢，但链路通。
// 内存通知仓供无持久化存储时使用，支持并发访问。
type MemStore struct {
	mu    sync.Mutex
	items []*Notification            // 个人通知（append 序，List 时倒序）
	anns  []*Announcement            // 公告
	reads map[string]map[string]bool // accountID -> announcementID -> 已读
}

// LocalCenterStore is intentionally limited to the in-memory development center.
var _ LocalCenterStore = (*MemStore)(nil)

// NewMemStore 构建空内存通知仓。
func NewMemStore() *MemStore {
	return &MemStore{reads: make(map[string]map[string]bool)}
}

func (m *MemStore) Insert(_ context.Context, n *Notification) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n.DedupeKey != "" {
		for _, e := range m.items {
			if e.AccountID == n.AccountID && e.DedupeKey == n.DedupeKey {
				return false, nil // dedupe 命中：不重插
			}
		}
	}
	cp := *n
	m.items = append(m.items, &cp)
	return true, nil
}

func (m *MemStore) List(_ context.Context, accountID string, category Category, beforeID string, limit int) ([]Notification, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 50
	}
	// 倒序（最新在前）副本。
	all := make([]*Notification, 0, len(m.items))
	for _, e := range m.items {
		if e.AccountID != accountID {
			continue
		}
		if !category.Matches(e.Category) {
			continue
		}
		all = append(all, e)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].CreatedAt.Equal(all[j].CreatedAt) {
			return all[i].ID > all[j].ID
		}
		return all[i].CreatedAt.After(all[j].CreatedAt)
	})
	// 游标：跳过直到遇见 beforeID（含）之后。
	start := 0
	if beforeID != "" {
		for i, e := range all {
			if e.ID == beforeID {
				start = i + 1
				break
			}
		}
	}
	out := []Notification{}
	for i := start; i < len(all) && len(out) < limit; i++ {
		out = append(out, *all[i])
	}
	return out, nil
}

func (m *MemStore) Get(_ context.Context, accountID, id string) (*Notification, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.items {
		if e.ID == id && e.AccountID == accountID {
			cp := *e
			return &cp, true, nil
		}
	}
	return nil, false, nil
}

func (m *MemStore) UnreadByAccount(_ context.Context, accountID string) (Unread, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := Unread{ByCategory: make(map[Category]int)}
	for _, e := range m.items {
		if e.AccountID != accountID || e.Read() {
			continue
		}
		u.ByCategory[e.Category]++
		u.Total++
		if e.Urgent {
			u.Urgent = true
		}
	}
	return u, nil
}

func (m *MemStore) MarkRead(_ context.Context, accountID, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, e := range m.items {
		if e.ID == id && e.AccountID == accountID {
			if e.Read() {
				return false, nil
			}
			e.ReadAt = &now
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) MarkAllRead(_ context.Context, accountID string, category Category) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	n := 0
	for _, e := range m.items {
		if e.AccountID != accountID || e.Read() {
			continue
		}
		if !category.Matches(e.Category) {
			continue
		}
		e.ReadAt = &now
		n++
	}
	return n, nil
}

func (m *MemStore) SetActionState(_ context.Context, accountID, id string, st ActionState) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.items {
		if e.ID == id && e.AccountID == accountID {
			e.ActionState = st
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) SetActionStateIf(_ context.Context, accountID, id string, from, to ActionState) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.items {
		if e.ID == id && e.AccountID == accountID {
			if e.ActionState != from {
				return false, nil
			}
			e.ActionState = to
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) UpdatePendingContent(_ context.Context, accountID, id, body string, payload json.RawMessage) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.items {
		if e.ID == id && e.AccountID == accountID && e.ActionState == ActionPending {
			e.Body = body
			e.Payload = append(json.RawMessage(nil), payload...)
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) ListPending(_ context.Context, accountID, typ string, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Notification{}
	for i := len(m.items) - 1; i >= 0 && len(out) < limit; i-- {
		e := m.items[i]
		if e.AccountID == accountID && e.Type == typ && e.ActionState == ActionPending {
			out = append(out, *e)
		}
	}
	return out, nil
}

// ListByTypeSince 列某账号某类型里 created_at 不早于 since 的通知，新的在前。只按类型取（数量天然很少），
// 不受「分类列表第一页」限制。
func (m *MemStore) ListByTypeSince(_ context.Context, accountID, typ string, since time.Time, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Notification{}
	for i := len(m.items) - 1; i >= 0 && len(out) < limit; i-- {
		e := m.items[i]
		if e.AccountID == accountID && e.Type == typ && !e.CreatedAt.Before(since) {
			out = append(out, *e)
		}
	}
	return out, nil
}

// ListHandled 列某账号某类型里已处理（接受 / 忽略）的通知，处理时间新的在前。
func (m *MemStore) ListHandled(_ context.Context, accountID, typ string, limit int) ([]Notification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Notification{}
	for _, e := range m.items {
		if e.AccountID == accountID && e.Type == typ && (e.ActionState == ActionAccepted || e.ActionState == ActionDismissed) {
			out = append(out, *e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return handledAt(out[i]).After(handledAt(out[j])) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// handledAt 取一条已处理通知的处理时刻：处理时会顺带置已读，没有已读时间就退回创建时间。
func handledAt(n Notification) time.Time {
	if n.ReadAt != nil {
		return *n.ReadAt
	}
	return n.CreatedAt
}

// HandledAt 是 handledAt 的导出形式，供 relay 的“已结束”列表使用。
func HandledAt(n Notification) time.Time { return handledAt(n) }

func (m *MemStore) MarkReadByDedupe(_ context.Context, accountID, dedupeKey string) (bool, error) {
	if dedupeKey == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	changed := false
	for _, e := range m.items {
		if e.AccountID == accountID && e.DedupeKey == dedupeKey && !e.Read() {
			e.ReadAt = &now
			changed = true
		}
	}
	return changed, nil
}

func (m *MemStore) IsReadByDedupe(_ context.Context, accountID, dedupeKey string) (bool, error) {
	if dedupeKey == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.items {
		if e.AccountID == accountID && e.DedupeKey == dedupeKey && e.Read() {
			return true, nil
		}
	}
	return false, nil
}

func (m *MemStore) InsertAnnouncement(_ context.Context, a *Announcement) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *a
	m.anns = append(m.anns, &cp)
	return nil
}

func (m *MemStore) ActiveAnnouncements(_ context.Context, now time.Time) ([]Announcement, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Announcement{}
	for _, a := range m.anns {
		if a.StartsAt != nil && now.Before(*a.StartsAt) {
			continue
		}
		if a.EndsAt != nil && now.After(*a.EndsAt) {
			continue
		}
		out = append(out, *a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (m *MemStore) AnnouncementReadSet(_ context.Context, accountID string) (map[string]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool)
	for id, v := range m.reads[accountID] {
		if v {
			out[id] = true
		}
	}
	return out, nil
}

func (m *MemStore) MarkAnnouncementRead(_ context.Context, accountID, announcementID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reads[accountID] == nil {
		m.reads[accountID] = make(map[string]bool)
	}
	m.reads[accountID][announcementID] = true
	return nil
}

func (m *MemStore) PurgeExpired(_ context.Context, readBefore, unreadBefore time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.items[:0:0]
	var deleted int64
	for _, e := range m.items {
		expired := (e.Read() && e.ReadAt.Before(readBefore)) || (!e.Read() && e.CreatedAt.Before(unreadBefore))
		if expired {
			deleted++
			continue
		}
		kept = append(kept, e)
	}
	m.items = kept
	return deleted, nil
}

func (m *MemStore) PurgeExpiredAnnouncements(_ context.Context, endedBefore time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.anns[:0:0]
	var deleted int64
	for _, a := range m.anns {
		if a.EndsAt != nil && a.EndsAt.Before(endedBefore) {
			deleted++
			// 级联删该公告的所有已读记录（防 announcement_reads 单调增长）。
			for acct := range m.reads {
				delete(m.reads[acct], a.ID)
			}
			continue
		}
		kept = append(kept, a)
	}
	m.anns = kept
	return deleted, nil
}

func (m *MemStore) MarkAllReadIDs(_ context.Context, accountID string, category Category) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var ids []string
	for _, n := range m.items {
		if n.AccountID == accountID && !n.Read() && category.Matches(n.Category) {
			n.ReadAt = &now
			ids = append(ids, n.ID)
		}
	}
	return ids, nil
}
