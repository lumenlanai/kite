package relay

import (
	"testing"
)

// 持久生命周期队列的行为契约。
//
// 每条用例对应 的一条关闭判据，命名直接写出「不该发生什么」——
// 这样有人改坏时，失败信息本身就是需求。

func TestLifecycleStateMachineForbidsResurrectingTerminalStates(t *testing.T) {
	terminal := []string{
		LifecycleActionSucceeded, LifecycleActionCanceled,
		LifecycleActionExpired, LifecycleActionDead,
	}
	targets := []string{
		LifecycleActionPending, LifecycleActionLeased, LifecycleActionRunning,
		LifecycleActionFailed, LifecycleActionSucceeded,
	}
	for _, from := range terminal {
		for _, to := range targets {
			if from == to {
				continue
			}
			if lifecycleStateTransitionAllowed(from, to) {
				t.Fatalf("终态 %s 不得迁往 %s", from, to)
			}
		}
	}
	// pending 只能被 TryLease 推进到 leased，普通 CAS 不行。
	if lifecycleStateTransitionAllowed(LifecycleActionPending, LifecycleActionLeased) {
		t.Fatal("pending → leased 必须由租约仲裁完成，状态机不得直接放行")
	}
}
