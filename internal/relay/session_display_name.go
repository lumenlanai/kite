package relay

import (
	"context"
	"strings"
	"sync"
	"time"
)

// 会话「给人看的名称」的唯一出处。
//
// 会话上存的 Title 是首句截断 / 用户改名，分路成员会话的首句就是任务书里那一句「先读…」，
// 放到「谁发来的」「谁在问」这类位置上，与行动左侧分路列表里的名字对不上。
// 凡是把会话名字摆给人看的地方（会话列表、读会话的返回、发件方、暂存来源、待决卡的来源、通知、行动记录），
// 一律经这里取，不各自读 Title；Goal 是目标，不当名字用。
//
//   - 是某行动某分路的成员：用该分路的名称（ActionLane.Title，与分路列表同一字段）；分路还没起名就用分路编号
//     （laneKey，与分路列表加粗的主标识一致），不回退到会话首句。名字跟着分路走：同一分路换了会话仍沿用。
//   - 用户亲手改过名的会话（TitleSource=user，网页改名或 CLI 里 /rename）：用户的名字优先。
//   - 其余（主持、无行动的会话）：沿用会话自己的 Title。
//
// 只改视图，不改会话首句、不落库；存量成员会话读时自然显示对。

// titleSourceUser 是用户亲手起的会话名（网页改名、CLI 里 /rename）的来源标记。
const titleSourceUser = "user"

// laneNameWarnEvery 是同一行动读分路失败时 Warn 的最小间隔：取名在每秒一次的循环里也会被调到。
const laneNameWarnEvery = time.Minute

// 故障期间同一行动最多每秒重试一次，避免快照中的每个成员都等一次数据库超时。
const laneNameRetryEvery = time.Second

type laneNameEntry struct {
	rev   uint64            // 缓存时行动的档案修订号；行动的修订号前进，这一份就作废
	names map[string]string // 分路编号 → 分路名称（没起名的是空串）
}

// laneNameCache 是进程内的分路名缓存，键是行动编号，凭「档案修订号」判新旧。
//
// 分路改名一定让档案修订号前进：分路的所有写入口（批量写档案 / UpsertLane / 分诊新建分路）都在
// 同一个事务里推进 dossier_rev；而取名读到的修订号来自 taskOf 的行动缓存，所以每个直接写分路的
// 地方都要在写完后让行动缓存失效（见 upsertLane、writeActionRecord），批量写档案本来就会重新缓存行动。
type laneNameCache struct {
	mu       sync.Mutex
	byTask   map[string]laneNameEntry
	warnAt   map[string]time.Time
	inflight map[string]*laneNameFlight
	retryAt  map[string]time.Time
	now      func() time.Time
}

type laneNameFlight struct {
	done  chan struct{}
	rev   uint64
	names map[string]string
	ok    bool
}

// load 按行动合并在途读取；失败退避也按行动，不因修订号前进而绕开。
func (c *laneNameCache) load(taskID string, rev uint64, deadline time.Time, read func() (map[string]string, uint64, bool)) (map[string]string, bool) {
	for {
		c.mu.Lock()
		now := time.Now()
		if c.now != nil {
			now = c.now()
		}
		if !deadline.IsZero() && !now.Before(deadline) {
			c.mu.Unlock()
			return nil, false
		}
		if e, ok := c.byTask[taskID]; ok && e.rev == rev {
			c.mu.Unlock()
			return e.names, true
		}
		if now.Before(c.retryAt[taskID]) {
			c.mu.Unlock()
			return nil, false
		}
		if f := c.inflight[taskID]; f != nil {
			c.mu.Unlock()
			if deadline.IsZero() {
				<-f.done
			} else {
				waitCtx, cancel := context.WithDeadline(context.Background(), deadline)
				select {
				case <-f.done:
					cancel()
				case <-waitCtx.Done():
					cancel()
					return nil, false
				}
			}
			if f.rev == rev {
				return f.names, f.ok
			}
			continue
		}
		f := &laneNameFlight{done: make(chan struct{}), rev: rev}
		if c.inflight == nil {
			c.inflight = map[string]*laneNameFlight{}
		}
		c.inflight[taskID] = f
		c.mu.Unlock()

		var sourceRev uint64
		f.names, sourceRev, f.ok = read()
		c.mu.Lock()
		if f.ok {
			if sourceRev == rev {
				if c.byTask == nil {
					c.byTask = map[string]laneNameEntry{}
				}
				c.byTask[taskID] = laneNameEntry{rev: rev, names: f.names}
			}
			delete(c.retryAt, taskID)
		} else {
			if c.retryAt == nil {
				c.retryAt = map[string]time.Time{}
			}
			now = time.Now()
			if c.now != nil {
				now = c.now()
			}
			c.retryAt[taskID] = now.Add(laneNameRetryEvery)
		}
		delete(c.inflight, taskID)
		close(f.done)
		c.mu.Unlock()
		return f.names, f.ok
	}
}

// shouldWarn 同一行动一分钟内只报一次读分路失败。
func (c *laneNameCache) shouldWarn(taskID string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.warnAt == nil {
		c.warnAt = map[string]time.Time{}
	}
	if last, ok := c.warnAt[taskID]; ok && now.Sub(last) < laneNameWarnEvery {
		return false
	}
	c.warnAt[taskID] = now
	return true
}

// laneNamesWith 取一个行动各分路的名称；同一档案修订号下只查一次分路表。
func (a *App) laneNamesWith(r *snapshotReads, t AgentTask) (map[string]string, bool) {
	if r == nil {
		r = a.newSnapshotReads()
	}
	deadline := r.laneDeadline(t)
	return a.laneNames.load(t.ID, t.DossierRev, deadline, func() (map[string]string, uint64, bool) {
		rows, sourceRev, ok := r.laneRowsWithRev(t)
		if !ok {
			return nil, 0, false
		}
		names := make(map[string]string, len(rows))
		for _, l := range rows {
			names[l.LaneKey] = strings.TrimSpace(l.Title)
		}
		return names, sourceRev, true
	})
}

// sessionDisplayTitle 取会话给人看的名称。
func (a *App) sessionDisplayTitle(s Session) string {
	return a.sessionDisplayTitleWith(nil, s)
}

func (a *App) sessionDisplayTitleWith(r *snapshotReads, s Session) string {
	if s.TaskID == "" || s.TaskLane == "" || a.dossier == nil || s.TitleSource == titleSourceUser {
		return s.Title
	}
	t, ok := a.taskOf(s.TaskID)
	if !ok || !t.hasCodename() || t.DeletedAt != nil {
		return s.Title
	}
	names, ok := a.laneNamesWith(r, t)
	if !ok {
		return s.Title
	}
	if name := names[s.TaskLane]; name != "" {
		return name
	}
	return s.TaskLane
}

// withDisplayTitle 返回 Title 换成了给人看的名称的会话副本，给只读 Title 摆给人看的地方用（不要写回库）。
func (a *App) withDisplayTitle(s Session) Session {
	s.Title = a.sessionDisplayTitle(s)
	return s
}

// upsertLane 写一路并让行动缓存失效：分路写入推进了档案修订号，取名靠新的修订号换掉旧的分路名。
func (a *App) upsertLane(ctx context.Context, l ActionLane) (ActionLane, error) {
	got, err := a.dossier.UpsertLane(ctx, l)
	a.invalidateTaskCA2(l.TaskID)
	return got, err
}

// sessionWorkLabel 只有分路成员改用分路名；普通会话仍按原来的目标优先显示。
func (a *App) sessionWorkLabel(s Session) string {
	if s.TaskID != "" && s.TaskLane != "" {
		if t, ok := a.taskOf(s.TaskID); ok && t.hasCodename() && t.DeletedAt == nil {
			return a.sessionDisplayTitle(s)
		}
	}
	if s.Goal != "" {
		return s.Goal
	}
	return s.Title
}
