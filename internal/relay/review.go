package relay

import (
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

// review.go —— agent 主动评审通道的 relay 侧 pending 台账。
//
// 生命周期：daemon review.request 上行 → Add（落 pending + web 出卡 + 锁屏推送）→ 用户 review.response
// 答复 → Resolve（出队 + 回流 daemon 唤醒阻塞的 MCP 调用）→ web 各端收 review.resolved 出卡。
// 发起方超时 / 会话结束 → daemon review.cancel → Drop。机器断连 → DropMachine（答案无处回流，与其留
// 幽灵卡不如诚实撤下；daemon 侧等待窗超时自会给 agent 诚实超时文案）。
//
// 存储形态：**纯内存**（同 question 交互提问，区别于 approval 的 MySQL 持久）——评审的权威等待方是
// daemon 侧阻塞的 MCP 调用（有超时上限），relay 重启丢 pending 时 daemon 超时兜底、**绝不默认放行**
// （红线 G1）；不为一个有界等待窗引入持久化面。ExpiresAt 惰性剔除兜底 daemon cancel 帧丢失。
type PendingReview = ext.PendingReview

// ReviewStore 是待评审集合（内存态，见文件头）。
type ReviewStore struct {
	mu      sync.Mutex
	pending map[string]*PendingReview
	now     func() time.Time
}

func NewReviewStore() *ReviewStore {
	return &ReviewStore{pending: make(map[string]*PendingReview), now: time.Now}
}

// reviewExpirySlack 是 relay 侧惰性过期在发起方等待窗之上多留的余量：daemon 超时后会发 review.cancel
// 主动清，本余量只兜底 cancel 帧丢失（断连窗）——宁多留一会儿，不抢在 daemon 之前把还在等的评审撤下。
const reviewExpirySlack = time.Minute

// Add 落一条待评审。expires 按发起方等待窗 + 余量推算（TimeoutMs<=0 时按默认 10min 计）。
func (s *ReviewStore) Add(req wire.ReviewRequest, agent string) *PendingReview {
	window := time.Duration(req.TimeoutMs) * time.Millisecond
	if window <= 0 {
		window = 10 * time.Minute
	}
	now := s.now()
	p := &PendingReview{
		Req: req, MachineID: req.MachineID, Agent: agent,
		At: now, ExpiresAt: now.Add(window + reviewExpirySlack),
	}
	// 持久待决项不随发起方的等待窗消失：挂到答复 / 撤回 / 显式期限为止。
	if req.Persistent {
		p.ExpiresAt = now.Add(persistentReviewHorizon)
		if req.ExpireAfterMs > 0 {
			p.ExpiresAt = now.Add(time.Duration(req.ExpireAfterMs)*time.Millisecond + reviewExpirySlack)
		}
	}
	s.mu.Lock()
	s.pending[req.ReqID] = p
	s.mu.Unlock()
	return p
}

// persistentReviewHorizon 是持久待决项在内存索引里的「不过期」：它挂到答复 / 撤回 / 显式期限为止
// （到期由 runDecisionSweeper 按库里的 expires_at 落定，不靠这里的惰性剔除）。
const persistentReviewHorizon = 100 * 365 * 24 * time.Hour

// AddRestored 把库里仍在等的持久待决项放回索引（relay 重启后），保留原创建时刻。
func (s *ReviewStore) AddRestored(req wire.ReviewRequest, agent string, expiresAt *time.Time) {
	at := s.now()
	if req.CreatedAt != nil {
		at = *req.CreatedAt
	}
	exp := at.Add(persistentReviewHorizon)
	if expiresAt != nil {
		exp = expiresAt.Add(reviewExpirySlack)
	}
	s.mu.Lock()
	s.pending[req.ReqID] = &PendingReview{Req: req, MachineID: req.MachineID, Agent: agent, At: at, ExpiresAt: exp}
	s.mu.Unlock()
}

// Resolve 取出并删除一条待评审（用户答复路）。不存在 / 已过期 → (zero, false)。
func (s *ReviewStore) Resolve(reqID string) (PendingReview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[reqID]
	if !ok || s.now().After(p.ExpiresAt) {
		delete(s.pending, reqID)
		return PendingReview{}, false
	}
	delete(s.pending, reqID)
	return *p, true
}

// Drop 删除一条待评审（daemon cancel 路），返回其快照供 web 收卡通知。
func (s *ReviewStore) Drop(reqID string) (PendingReview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[reqID]
	if !ok {
		return PendingReview{}, false
	}
	delete(s.pending, reqID)
	return *p, true
}

// Peek 只读取一条待评审快照（守门用，不出队、不改状态）。
func (s *ReviewStore) Peek(reqID string) (PendingReview, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[reqID]
	if !ok {
		return PendingReview{}, false
	}
	return *p, true
}

// MachineOf 反查某待评审归属机器（多租守门用，不改状态）。
func (s *ReviewStore) MachineOf(reqID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[reqID]
	if !ok {
		return "", false
	}
	return p.MachineID, true
}

// Pending 返回未过期的待评审快照（惰性剔除过期项——daemon cancel 帧丢失的兜底）。
func (s *ReviewStore) Pending() []PendingReview {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PendingReview, 0, len(s.pending))
	for id, p := range s.pending {
		if now.After(p.ExpiresAt) {
			delete(s.pending, id)
			continue
		}
		out = append(out, *p)
	}
	return out
}

// DropMachine 删除某机全部待评审（机器断连：答案无处回流），返回被删项供 web 收卡。
func (s *ReviewStore) DropMachine(machineID string) []PendingReview {
	s.mu.Lock()
	defer s.mu.Unlock()
	var dropped []PendingReview
	for id, p := range s.pending {
		// 持久待决项不因机器断连撤下：答复落库后等机器回来再送，或由 get_decision 取。
		if p.MachineID == machineID && !p.Req.Persistent {
			dropped = append(dropped, *p)
			delete(s.pending, id)
		}
	}
	return dropped
}

// DropSession 删除某会话全部待评审（会话结束），返回被删项供 web 收卡。
func (s *ReviewStore) DropSession(sessionID string) []PendingReview {
	s.mu.Lock()
	defer s.mu.Unlock()
	var dropped []PendingReview
	for id, p := range s.pending {
		// 持久待决项比发问会话活得久：派它的协调会话仍可能在等这个答复。
		if p.Req.SessionID == sessionID && !p.Req.Persistent {
			dropped = append(dropped, *p)
			delete(s.pending, id)
		}
	}
	return dropped
}
