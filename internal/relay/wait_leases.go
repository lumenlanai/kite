package relay

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// wait_leases.go —— 等待租约。
//
// 在途的 wait_events / 命令行等待只活在 relay 内存里；relay 发布滚动重启时它们随旧进程消失，而调用方
// 可能还挂着那次调用（生产实撞：旧版 daemon 不把断线告诉调用，挂到 9.5 分钟超时）。新 relay 看不到
// 任何等待，就对正在等的派发者走了兜底推送。这里把每次真正阻塞的等待登记成租约（对象、过滤器、到期时刻），
// relay 启动时恢复：租约未到期、且这个会话还没重新挂上新的等待之前，照样视为「在等」，事件只交给等待方。

// waitLeaseSlack 是租约在等待时长之外多留的余量：调用方（daemon）那一侧的等待上限比 relay 多约 30 秒，
// 再加两次等待之间的续等宽限。
var waitLeaseSlack = 45 * time.Second

type waitLease struct {
	ID        string
	Owner     string
	Session   string
	ByDefault bool
	Sessions  []string
	Filter    sessiontools.EventFilter
	ExpiresAt time.Time
}

type waitLeaseStore struct {
	mu   sync.Mutex
	rows map[string]waitLease
	db   *sql.DB
}

func newWaitLeaseID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "wl_" + hex.EncodeToString(b)
}

func (s *waitLeaseStore) put(ctx context.Context, l waitLease) error {
	if s.db != nil {
		sessions, _ := json.Marshal(l.Sessions)
		filter, _ := json.Marshal(l.Filter)
		_, err := s.db.ExecContext(ctx, `INSERT INTO agent_wait_leases (lease_id,owner,session_id,by_default,sessions_json,filter_json,expires_at) VALUES (?,?,?,?,?,?,?)`,
			l.ID, l.Owner, l.Session, l.ByDefault, sessions, filter, l.ExpiresAt.UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]waitLease{}
	}
	s.rows[l.ID] = l
	return nil
}

func (s *waitLeaseStore) drop(ctx context.Context, id string) error {
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `DELETE FROM agent_wait_leases WHERE lease_id=?`, id)
		return err
	}
	s.mu.Lock()
	delete(s.rows, id)
	s.mu.Unlock()
	return nil
}

// active 返回未到期的租约，并顺手清掉已到期的。
func (s *waitLeaseStore) active(ctx context.Context, now time.Time) ([]waitLease, error) {
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_wait_leases WHERE expires_at < ? LIMIT 1000`, now.UTC()); err != nil {
			return nil, err
		}
		rows, err := s.db.QueryContext(ctx, `SELECT lease_id,owner,session_id,by_default,sessions_json,filter_json,expires_at FROM agent_wait_leases WHERE expires_at >= ?`, now.UTC())
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := []waitLease{}
		for rows.Next() {
			var l waitLease
			var sessions, filter []byte
			if err := rows.Scan(&l.ID, &l.Owner, &l.Session, &l.ByDefault, &sessions, &filter, &l.ExpiresAt); err != nil {
				return nil, err
			}
			_ = json.Unmarshal(sessions, &l.Sessions)
			_ = json.Unmarshal(filter, &l.Filter)
			out = append(out, l)
		}
		return out, rows.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []waitLease{}
	for id, l := range s.rows {
		if l.ExpiresAt.Before(now) {
			delete(s.rows, id)
			continue
		}
		out = append(out, l)
	}
	return out, nil
}

// leaseWaiter 把一次真正阻塞的等待登记成租约，返回注销函数。登记失败不影响等待本身，只少一层重启保护。
func (a *App) leaseWaiter(w *agentEventWaiter, wait time.Duration) func() {
	if a.waitLeases == nil || !w.blocking || w.session == "" {
		return func() {}
	}
	sessions := []string{}
	for id := range w.sessions {
		sessions = append(sessions, id)
	}
	l := waitLease{ID: newWaitLeaseID(), Owner: w.owner, Session: w.session, ByDefault: w.byDefault, Sessions: sessions,
		Filter: w.filter, ExpiresAt: time.Now().Add(wait + waitLeaseSlack)}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.waitLeases.put(ctx, l); err != nil {
		a.log.Warn("relay: 等待租约登记失败（不影响本次等待）", zap.Error(err))
		return func() {}
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = a.waitLeases.drop(ctx, l.ID)
	}
}

// restoreWaitLeases 在 relay 启动时把未到期的租约挂回事件中心。
func (a *App) restoreWaitLeases(ctx context.Context) {
	if a.waitLeases == nil {
		return
	}
	leases, err := a.waitLeases.active(ctx, time.Now())
	if err != nil {
		a.log.Warn("relay: 恢复等待租约失败（重启后的几分钟里可能对正在等的派发者多推一次）", zap.Error(err))
		return
	}
	for _, l := range leases {
		a.agentEventWaiters.restore(l)
	}
	if len(leases) > 0 {
		a.log.Info("relay: 已恢复在途等待租约", zap.Int("count", len(leases)))
	}
}
