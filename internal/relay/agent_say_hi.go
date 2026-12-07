package relay

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

const (
	SayHiRunClaimed   = "claimed"
	SayHiRunSucceeded = "succeeded"
	SayHiRunFailed    = "failed"
)

var errInvalidAgentSayHiRun = errors.New("agent say-hi run: invalid identity or schedule slot")
var errInvalidAgentSayHiWindow = errors.New("agent say-hi window: invalid provider reset window")
var ErrAgentSayHiRunNotFound = errors.New("agent say-hi run: request not found")

// AgentSayHiSchedule 只保留一个 wire 兼容版本。新调度不再使用用户填写的民用时间或时区；
// provider 真实额度窗口才是权威。
type AgentSayHiSchedule = ext.AgentSayHiSchedule

// AgentSayHiWindow 是 relay 校验过的 provider 额度窗口，时间统一持久化为 UTC。
// 缺少可信 reset/duration 时保持无调度，绝不制造每日 fallback。
type AgentSayHiWindow = ext.AgentSayHiWindow

// AgentSayHiPolicy 是一项 machine×agent 开关。无行等价 enabled=false（默认全关闭）。
type AgentSayHiPolicy = ext.AgentSayHiPolicy

// AgentSayHiConfig 是一个 owner 的完整配置。PUT 采用整体替换，避免残留已撤销机器项。
type AgentSayHiConfig = ext.AgentSayHiConfig

// AgentSayHiRun 是调度器将来 claim 的唯一执行槽；ScheduleDate 是计划时区下的 YYYY-MM-DD。
type AgentSayHiRun = ext.AgentSayHiRun

// AgentSayHiRepo 同时承配置与运行槽。配置独立于 MachineScope；ClaimRun 由唯一键保证多实例只赢一个。
type AgentSayHiRepo interface {
	GetConfig(ctx context.Context, accountID string) (AgentSayHiConfig, error)
	ReplaceConfig(ctx context.Context, cfg *AgentSayHiConfig) error
	// DeleteMachine 删除 owner 对某台机器的所有 agent 开关。机器被永久移除时必须
	// 同步调用，否则同 machine_id 重新入册后会意外复活旧的 opt-in。运行历史保留。
	DeleteMachine(ctx context.Context, accountID, machineID string) error
	// DeleteAccount 删除 owner 的 schedule、machine×agent 开关与运行账本。账号
	// 注销时由 purgeAccountData 调用；审计流水仍按合规保留，与此用户配置数据分离。
	DeleteAccount(ctx context.Context, accountID string) error
	// ListEnabledConfigs 只返 schedule 完整且至少一项 enabled 的 owner；Policies 已过滤为 enabled=true。
	ListEnabledConfigs(ctx context.Context) ([]AgentSayHiConfig, error)
	ObserveWindow(ctx context.Context, accountID string, window AgentSayHiWindow) error
	ClaimRun(ctx context.Context, run *AgentSayHiRun) (inserted bool, err error)
	GetRunByRequest(ctx context.Context, requestID string) (*AgentSayHiRun, bool, error)
	GetLatestRun(ctx context.Context, accountID string) (*AgentSayHiRun, bool, error)
	// FinalizeRunResult 只允许 claimed→终态；并发响应、lease 回收和跨 relay 重投中仅首次写入获胜。
	FinalizeRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) (updated bool, err error)
	// UpdateRunResult 保留给无需区分是否获胜的仓储调用；同样遵守首次终态不可覆盖。
	UpdateRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) error
	// ExpireClaimedRuns 原子回收 lease 已到期的 claimed 槽，保证 relay 重启后也不会永久悬挂。
	ExpireClaimedRuns(ctx context.Context, now time.Time) (expired int64, err error)
}

type memAgentSayHiRepo struct {
	mu         sync.RWMutex
	configs    map[string]AgentSayHiConfig
	runSlots   map[string]AgentSayHiRun
	requestIDs map[string]string // requestID → run slot key
	windows    map[string]AgentSayHiWindow
}

func newMemAgentSayHiRepo() *memAgentSayHiRepo {
	return &memAgentSayHiRepo{
		configs:    make(map[string]AgentSayHiConfig),
		runSlots:   make(map[string]AgentSayHiRun),
		requestIDs: make(map[string]string),
		windows:    make(map[string]AgentSayHiWindow),
	}
}

var _ AgentSayHiRepo = (*memAgentSayHiRepo)(nil)

func emptyAgentSayHiConfig(accountID string) AgentSayHiConfig {
	return AgentSayHiConfig{AccountID: accountID, Policies: []AgentSayHiPolicy{}}
}

func cloneAgentSayHiConfig(cfg AgentSayHiConfig) AgentSayHiConfig {
	out := cfg
	out.Policies = append(make([]AgentSayHiPolicy, 0, len(cfg.Policies)), cfg.Policies...)
	out.Windows = append(make([]AgentSayHiWindow, 0, len(cfg.Windows)), cfg.Windows...)
	return out
}

func sortAgentSayHiPolicies(policies []AgentSayHiPolicy) {
	sort.Slice(policies, func(i, j int) bool {
		if policies[i].MachineID != policies[j].MachineID {
			return policies[i].MachineID < policies[j].MachineID
		}
		return policies[i].Agent < policies[j].Agent
	})
}

func (m *memAgentSayHiRepo) GetConfig(_ context.Context, accountID string) (AgentSayHiConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cfg, ok := m.configs[accountID]
	if !ok {
		cfg = emptyAgentSayHiConfig(accountID)
	}
	out := cloneAgentSayHiConfig(cfg)
	for key, window := range m.windows {
		if strings.HasPrefix(key, accountID+"\x00") {
			out.Windows = append(out.Windows, window)
		}
	}
	sort.Slice(out.Windows, func(i, j int) bool { return out.Windows[i].Vendor < out.Windows[j].Vendor })
	return out, nil
}

func (m *memAgentSayHiRepo) ReplaceConfig(_ context.Context, cfg *AgentSayHiConfig) error {
	if cfg == nil || strings.TrimSpace(cfg.AccountID) == "" {
		return errors.New("agent say-hi config: account_id is required")
	}
	cp := cloneAgentSayHiConfig(*cfg)
	// provider 窗口由 ObserveWindow 独立维护；PUT 配置不得把调用方携带的只读快照
	// 写回或在内存实现中制造重复窗口。
	cp.Windows = nil
	sortAgentSayHiPolicies(cp.Policies)
	m.mu.Lock()
	m.configs[cp.AccountID] = cp
	m.mu.Unlock()
	return nil
}

func (m *memAgentSayHiRepo) DeleteMachine(_ context.Context, accountID, machineID string) error {
	accountID = strings.TrimSpace(accountID)
	machineID = strings.TrimSpace(machineID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) || !validMachineID(machineID) {
		return errInvalidAgentSayHiRun
	}
	m.mu.Lock()
	if cfg, ok := m.configs[accountID]; ok {
		policies := cfg.Policies[:0]
		for _, policy := range cfg.Policies {
			if policy.MachineID != machineID {
				policies = append(policies, policy)
			}
		}
		cfg.Policies = policies
		m.configs[accountID] = cfg
	}
	m.mu.Unlock()
	return nil
}

func (m *memAgentSayHiRepo) DeleteAccount(_ context.Context, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) {
		return errInvalidAgentSayHiRun
	}
	m.mu.Lock()
	delete(m.configs, accountID)
	for key := range m.windows {
		if strings.HasPrefix(key, accountID+"\x00") {
			delete(m.windows, key)
		}
	}
	for key, run := range m.runSlots {
		if run.AccountID != accountID {
			continue
		}
		delete(m.requestIDs, run.RequestID)
		delete(m.runSlots, key)
	}
	m.mu.Unlock()
	return nil
}

func (m *memAgentSayHiRepo) ListEnabledConfigs(_ context.Context) ([]AgentSayHiConfig, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	accounts := make([]string, 0, len(m.configs))
	for account := range m.configs {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	out := make([]AgentSayHiConfig, 0, len(accounts))
	for _, account := range accounts {
		cfg := m.configs[account]
		enabled := emptyAgentSayHiConfig(account)
		for _, p := range cfg.Policies {
			if p.Enabled {
				enabled.Policies = append(enabled.Policies, p)
			}
		}
		if len(enabled.Policies) > 0 {
			for key, window := range m.windows {
				if strings.HasPrefix(key, account+"\x00") {
					enabled.Windows = append(enabled.Windows, window)
				}
			}
			sortAgentSayHiPolicies(enabled.Policies)
			sort.Slice(enabled.Windows, func(i, j int) bool { return enabled.Windows[i].Vendor < enabled.Windows[j].Vendor })
			out = append(out, enabled)
		}
	}
	return out, nil
}

func normalizeAgentSayHiWindow(accountID string, window AgentSayHiWindow) (string, AgentSayHiWindow, error) {
	accountID = strings.TrimSpace(accountID)
	window.Vendor = wire.VendorOf(strings.TrimSpace(window.Vendor))
	window.ResetAt = window.ResetAt.UTC()
	window.ObservedAt = window.ObservedAt.UTC()
	if window.ObservedAt.IsZero() {
		window.ObservedAt = time.Now().UTC()
	}
	_, supported := wire.VendorSpecByName(window.Vendor)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) || !supported ||
		window.ResetAt.IsZero() || window.WindowMinutes <= 0 || window.WindowMinutes > 10*366*24*60 {
		return "", AgentSayHiWindow{}, errInvalidAgentSayHiWindow
	}
	return accountID, window, nil
}

func (m *memAgentSayHiRepo) ObserveWindow(_ context.Context, accountID string, window AgentSayHiWindow) error {
	accountID, window, err := normalizeAgentSayHiWindow(accountID, window)
	if err != nil {
		return err
	}
	key := accountID + "\x00" + window.Vendor
	m.mu.Lock()
	if previous, ok := m.windows[key]; !ok || !window.ObservedAt.Before(previous.ObservedAt) {
		m.windows[key] = window
	}
	m.mu.Unlock()
	return nil
}

func normalizeAgentSayHiRun(in *AgentSayHiRun) (AgentSayHiRun, error) {
	if in == nil {
		return AgentSayHiRun{}, errInvalidAgentSayHiRun
	}
	run := *in
	run.AccountID = strings.TrimSpace(run.AccountID)
	run.Vendor = strings.TrimSpace(run.Vendor)
	run.SubscriptionKey = strings.TrimSpace(run.SubscriptionKey)
	run.ScheduleDate = strings.TrimSpace(run.ScheduleDate)
	run.RequestID = strings.TrimSpace(run.RequestID)
	run.MachineID = strings.TrimSpace(run.MachineID)
	run.Agent = strings.TrimSpace(run.Agent)
	run.Status = strings.TrimSpace(run.Status)
	if run.Status == "" {
		run.Status = SayHiRunClaimed
	}
	_, dateErr := time.Parse("2006-01-02", run.ScheduleDate)
	if run.ScheduledAt.IsZero() && dateErr == nil {
		run.ScheduledAt, _ = time.Parse("2006-01-02", run.ScheduleDate)
	}
	run.ScheduledAt = run.ScheduledAt.UTC().Truncate(time.Second)
	if run.AccountID == "" || run.Vendor == "" || run.SubscriptionKey == "" || run.RequestID == "" ||
		run.MachineID == "" || run.Agent == "" || dateErr != nil || run.ScheduledAt.IsZero() ||
		!textx.Bounded(run.AccountID, maxIDLen) || !textx.Bounded(run.SubscriptionKey, maxIDLen) ||
		!textx.Bounded(run.RequestID, maxIDLen) || !validMachineID(run.MachineID) ||
		!textx.Bounded(run.Vendor, 64) || !textx.Bounded(run.Agent, 64) || !textx.Bounded(run.Status, 32) {
		return AgentSayHiRun{}, errInvalidAgentSayHiRun
	}
	return run, nil
}

func sayHiRunSlotKey(run AgentSayHiRun) string {
	return run.AccountID + "\x00" + run.Vendor + "\x00" + run.SubscriptionKey + "\x00" + run.ScheduledAt.Format(time.RFC3339)
}

func (m *memAgentSayHiRepo) ClaimRun(_ context.Context, in *AgentSayHiRun) (bool, error) {
	run, err := normalizeAgentSayHiRun(in)
	if err != nil {
		return false, err
	}
	key := sayHiRunSlotKey(run)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, duplicate := m.runSlots[key]; duplicate {
		return false, nil
	}
	if _, duplicate := m.requestIDs[run.RequestID]; duplicate {
		return false, nil
	}
	now := time.Now()
	run.CreatedAt = now
	run.UpdatedAt = now
	m.runSlots[key] = run
	m.requestIDs[run.RequestID] = key
	return true, nil
}

func (m *memAgentSayHiRepo) GetRunByRequest(_ context.Context, requestID string) (*AgentSayHiRun, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, false, errInvalidAgentSayHiRun
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	key, ok := m.requestIDs[requestID]
	if !ok {
		return nil, false, nil
	}
	run := m.runSlots[key]
	return &run, true, nil
}

func (m *memAgentSayHiRepo) GetLatestRun(_ context.Context, accountID string) (*AgentSayHiRun, bool, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || !textx.Bounded(accountID, maxIDLen) {
		return nil, false, errInvalidAgentSayHiRun
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var latest AgentSayHiRun
	found := false
	for _, run := range m.runSlots {
		if run.AccountID != accountID {
			continue
		}
		if !found || agentSayHiRunNewer(run, latest) {
			latest = run
			found = true
		}
	}
	if !found {
		return nil, false, nil
	}
	return &latest, true, nil
}

func agentSayHiRunNewer(candidate, current AgentSayHiRun) bool {
	if !candidate.CreatedAt.Equal(current.CreatedAt) {
		return candidate.CreatedAt.After(current.CreatedAt)
	}
	if !candidate.UpdatedAt.Equal(current.UpdatedAt) {
		return candidate.UpdatedAt.After(current.UpdatedAt)
	}
	return candidate.RequestID > current.RequestID
}

func normalizeAgentSayHiResult(requestID, status, errorCode string, finishedAt time.Time) (string, string, string, time.Time, error) {
	requestID = strings.TrimSpace(requestID)
	status = strings.TrimSpace(status)
	errorCode = strings.TrimSpace(errorCode)
	if requestID == "" || status == "" || !textx.Bounded(requestID, maxIDLen) ||
		!textx.Bounded(status, 32) || !textx.Bounded(errorCode, 64) {
		return "", "", "", time.Time{}, errInvalidAgentSayHiRun
	}
	if finishedAt.IsZero() {
		finishedAt = time.Now()
	}
	return requestID, status, errorCode, finishedAt, nil
}

func (m *memAgentSayHiRepo) FinalizeRunResult(_ context.Context, requestID, status, errorCode string, finishedAt time.Time) (bool, error) {
	requestID, status, errorCode, finishedAt, err := normalizeAgentSayHiResult(requestID, status, errorCode, finishedAt)
	if err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key, ok := m.requestIDs[requestID]
	if !ok {
		return false, ErrAgentSayHiRunNotFound
	}
	run := m.runSlots[key]
	if run.Status != SayHiRunClaimed {
		return false, nil
	}
	run.Status = status
	run.ErrorCode = errorCode
	run.CompletedAt = finishedAt
	run.UpdatedAt = finishedAt
	m.runSlots[key] = run
	return true, nil
}

func (m *memAgentSayHiRepo) UpdateRunResult(ctx context.Context, requestID, status, errorCode string, finishedAt time.Time) error {
	_, err := m.FinalizeRunResult(ctx, requestID, status, errorCode, finishedAt)
	return err
}

func (m *memAgentSayHiRepo) ExpireClaimedRuns(_ context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		return 0, errInvalidAgentSayHiRun
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var expired int64
	for key, run := range m.runSlots {
		if run.Status != SayHiRunClaimed || run.LeaseUntil.IsZero() || run.LeaseUntil.After(now) {
			continue
		}
		run.Status = SayHiRunFailed
		run.ErrorCode = string(wire.AgentSayHiErrorDeadlineExceeded)
		run.CompletedAt = now
		run.UpdatedAt = now
		m.runSlots[key] = run
		expired++
	}
	return expired, nil
}
