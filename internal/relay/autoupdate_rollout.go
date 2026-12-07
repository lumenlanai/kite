package relay

import (
	"sync"

	"go.uber.org/zap"
)

// rolloutTracker 是 fleet 自更新的 **halt-on-error** 状态机。
//
// 安全意义：单台 daemon 报「验签失败 / 回滚」可能是偶发；但**多台同时**报同一目标版本失败 = 强信号
// ——要么该版本本身坏（会变砖整个 fleet），要么 `/dl` 被篡改 / relay 失陷在投毒。此时必须**自动暂停**
// 向其余机器推该版本（halt rollout）+ 告警，而非继续把坏版本铺满全机群。
//
// 触发判据：同一目标版本被 **≥ threshold 台不同机器** 报 alert（验签失败 / 回滚 / sha256 不符等）。
// halt 后 maybeDispatchUpgrade 拒再下发该版本，直到运维换目标版本（halt 按版本号记，换版本即解）。
type rolloutTracker struct {
	mu        sync.Mutex
	alerters  map[string]map[string]bool // version → 报过 alert 的机器集合（去重）
	halted    map[string]bool            // 已 halt 的版本
	threshold int
	log       *zap.Logger
}

func newRolloutTracker(threshold int, log *zap.Logger) *rolloutTracker {
	if threshold < 1 {
		threshold = 1
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &rolloutTracker{
		alerters:  map[string]map[string]bool{},
		halted:    map[string]bool{},
		threshold: threshold,
		log:       log,
	}
}

// recordAlert 记某机对某版本的告警；去重计数到达 threshold 时把该版本置 halt 并返回 justHalted=true
// （供调用方记安全告警审计、只告警一次）。version 空 = 无从归属，忽略。
func (t *rolloutTracker) recordAlert(machineID, version string) (justHalted bool) {
	if version == "" || machineID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	set := t.alerters[version]
	if set == nil {
		set = map[string]bool{}
		t.alerters[version] = set
	}
	set[machineID] = true
	if !t.halted[version] && len(set) >= t.threshold {
		t.halted[version] = true
		t.log.Warn("kite-relay: fleet 自更新 halt——多机同版本失败，暂停下发该版本",
			zap.String("version", version), zap.Int("alerters", len(set)), zap.Int("threshold", t.threshold))
		return true
	}
	return false
}

// isHalted 判某版本是否已 halt（maybeDispatchUpgrade 下发前查）。
func (t *rolloutTracker) isHalted(version string) bool {
	if version == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.halted[version]
}

// alerterCount 返回某版本累计的告警机器数（观测 / 测试用）。
func (t *rolloutTracker) alerterCount(version string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.alerters[version])
}
