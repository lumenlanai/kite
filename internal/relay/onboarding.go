package relay

import (
	"context"
	"encoding/json"
	"sync"
)

// 首登激活引导状态（onboarding_state 表，per-account）。relay 只承「不透明存储」：
// completed/dismissed/tourSeen 是三个布尔位，checklist 是 web 拥有键语义的 JSON 对象——relay 原样
// 存取、绝不解析其内部键（完成判据全在 web 侧由 fleet/session 快照喂）。服务端权威、跨设备一致；
// web localStorage 仅 first-paint 加速。

// onboardingChecklistMaxBytes 限 checklist JSON 体积（防灌写——它是 web 端 ≤5 项小对象，几十字节足够）。
const onboardingChecklistMaxBytes = 4 << 10 // 4KB

// OnboardingState 是 onboarding_state 一行的内存表示。Checklist 为不透明 JSON 对象（nil = 尚未设置）。
type OnboardingState struct {
	AccountID string
	Completed bool
	Dismissed bool
	TourSeen  bool
	// Checklist 是 web 拥有语义的进度对象（如 {machineConnected:true,...}）。relay 不解析键，原样存取。
	// nil / 空 → 视作「{}」（web 侧缺键即 false）。
	Checklist json.RawMessage
}

// OnboardingRepo 是首登引导状态持久层。owner 守门在调用方（account_id = 已验签 actor）。
type OnboardingRepo interface {
	// Get 按 account_id 取状态行；无行返回 (nil, false, nil)（handler 回默认空态）。
	Get(ctx context.Context, accountID string) (*OnboardingState, bool, error)
	// Upsert 写状态行（INSERT ... ON DUPLICATE KEY UPDATE）；updated_at 应用层写 NOW(6)（GTID-safe）。
	Upsert(ctx context.Context, st *OnboardingState) error
}

// memOnboardingRepo 是无 DB（dev / 单测）时的内存兜底仓（重启丢，但链路通）。
type memOnboardingRepo struct {
	mu   sync.RWMutex
	rows map[string]OnboardingState
}

func newMemOnboardingRepo() *memOnboardingRepo {
	return &memOnboardingRepo{rows: map[string]OnboardingState{}}
}

func (m *memOnboardingRepo) Get(_ context.Context, accountID string) (*OnboardingState, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.rows[accountID]
	if !ok {
		return nil, false, nil
	}
	cp := r
	// 复制底层切片，避免调用方改动污染内存仓存的字节。
	if r.Checklist != nil {
		cp.Checklist = append(json.RawMessage(nil), r.Checklist...)
	}
	return &cp, true, nil
}

func (m *memOnboardingRepo) Upsert(_ context.Context, st *OnboardingState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *st
	if st.Checklist != nil {
		cp.Checklist = append(json.RawMessage(nil), st.Checklist...)
	}
	m.rows[st.AccountID] = cp
	return nil
}
