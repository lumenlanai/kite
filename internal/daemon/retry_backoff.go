package daemon

import (
	"errors"
	"time"
)

// Credential retries use longer delays while waiting for user authorization than after transient failures.

const (
	// 瞬时故障阶梯（原值，**不改**：account 恢复后仍须秒级自愈）。
	transientBaseBackoff = 3 * time.Second
	transientMaxBackoff  = 60 * time.Second

	// 等人阶梯（本 plan 新增）。起点 1min 而非更长：单轮 device flow 本身已给了用户 10min 批准窗口，
	// 首轮失败后仍留短间隔，覆盖「装完去泡茶、半小时后才回来批」的正常节奏
	// （累计窗口 = 10+1+10+2+10+4+10+8… ≈ 前 30min 内共 4 次机会）。之后指数拉长到 1h 封顶。
	awaitUserBaseBackoff = 1 * time.Minute
	awaitUserMaxBackoff  = 1 * time.Hour

	// awaitUserNoticeRounds：连续多少轮等不到授权后，把日志措辞从「等待中」升级为「此机从未接入，
	// 如不再需要请卸载」（接入状态诚实可见——风暴的真因是**没人知道这台机在等授权**，
	// 生产那两台就这么静静轮询了 15 天没人管）。5 轮 ≈ 累计 ~1 小时，足以判定「没人在管」。
	awaitUserNoticeRounds = 5
)

// retryBackoff 持有两条**互不干扰**的退避阶梯。
// 抽成独立状态机而非内联进 ensureCredentialsWithRetry 的循环，是为了可单测
// （否则要注入时钟才能测 time.After，见 retry_backoff_test.go）。
type retryBackoff struct {
	transient time.Duration
	awaiting  time.Duration
	// awaitRounds 累计「等人没等到」的轮次（仅此类失败自增，瞬时故障不计）。
	awaitRounds int
}

func newRetryBackoff() *retryBackoff {
	return &retryBackoff{transient: transientBaseBackoff, awaiting: awaitUserBaseBackoff}
}

// isAwaitingUser 报告某次失败是否属于「在等人批准」而非「网络/服务端故障」。
//
// 判据 = errDeviceExpired，它涵盖两种「人没批」的形态（account.go:96/:132 + WaitDeviceAuthorized 的
// deadline 分支）：① 单轮 10min 全程 authorization_pending 后超时；② device_code 被服务端判过期。
// 两者都意味着「码发出去了，人没点」。errors.Is 可穿透 RunDeviceEnrollment 的 `%w` 包装
// （deviceauth.go:64 `fmt.Errorf("等待授权失败: %w", err)` → ensureCredentials:225 原样 return）。
func isAwaitingUser(err error) bool {
	return errors.Is(err, errDeviceExpired)
}

// next 依据错误类型推进对应阶梯，返回本次该等多久、以及是否属「等人」类。
// 两条阶梯**各自独立推进**：网络抖动不会把「等人」的阶梯拽回起点（否则用户不批的场景下，
// 一次网络波动就能让风暴复原），反之亦然。
func (r *retryBackoff) next(err error) (wait time.Duration, awaiting bool) {
	if isAwaitingUser(err) {
		r.awaitRounds++
		wait = r.awaiting
		r.awaiting = bumpBackoff(r.awaiting, awaitUserMaxBackoff)
		return wait, true
	}
	wait = r.transient
	r.transient = bumpBackoff(r.transient, transientMaxBackoff)
	return wait, false
}

// shouldNotice 报告是否该升级措辞（连续等人轮次达阈值后，每到阈值倍数提示一次，避免每轮刷屏）。
func (r *retryBackoff) shouldNotice() bool {
	return r.awaitRounds >= awaitUserNoticeRounds && r.awaitRounds%awaitUserNoticeRounds == 0
}

// bumpBackoff 指数翻倍并按 max 封顶。
func bumpBackoff(cur, max time.Duration) time.Duration {
	if cur >= max {
		return max
	}
	if cur *= 2; cur > max {
		cur = max
	}
	return cur
}
