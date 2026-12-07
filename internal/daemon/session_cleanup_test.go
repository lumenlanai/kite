package daemon

import (
	"testing"
)

// 先释放测试会话，再等包括持久化在内的全部收尾任务；超时必须让测试失败。
func releaseAndWaitTestSessions(t *testing.T, sup *ProcSupervisor, release func()) {
	t.Helper()
	release()
	if !waitGroupTimeout(&sup.sessWG, closeAllSettleTimeout) {
		t.Error("会话收尾超时：仍可能向临时配置目录写入")
	}
}
