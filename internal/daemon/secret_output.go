package daemon

import (
	"time"

	"github.com/lumenlanai/kite/internal/daemon/internal/secretout"
	"github.com/lumenlanai/kite/kit/secretguard"
)

// secret_output.go —— 密钥交付的流式过滤 ③在各承载上的接线；过滤器本身在 internal/secretout。
//
// 会话输出在进 ring / plain / 屏幕模型、上行、以及从它们派生的一切（重连快照、菜单与提问探测、收尾归档）
// **之前**过滤。各承载只是喂法不同：
//   - PTY（proc_pty_common.go）：Run 循环自己合批、自己定时，直接用 secretOutputFilter；
//   - DSH ACP（acp_session.go）、turn.delta 文本流（Kimi ACP 与旧 adapter，见 secret_delta.go）：
//     来一块喂一块，用 secretOutputPump——扣住的尾巴由它的定时器到点放行。
//
// 写留存的函数只收 filteredOutput（= secretout.Output）：它的字段不导出，本包构造不出非零值，只能从过滤器拿；
// TestSecretOutputSinksOnlyTakeFilteredBytes 另外枚举全部写入点，守着「留存只在这几处写」。

// filteredOutput 是过滤器 ③ 放行的字节。
type filteredOutput = secretout.Output

type (
	secretOutputFilter = secretout.Filter
	secretOutputPump   = secretout.Pump
)

// secretOutEnv 是过滤器的唯一接线：进程级守卫与命中上报。过滤器只能用它建（守护测试检查）。
var secretOutEnv = secretout.Env{Guard: secretEgressGuard, Hit: noteSecretHit}

// 各承载的扣尾放行等待。终端回显要跟手，30 ms；模型按 token 流式输出，块与块之间常常隔得更久，等长一些
// 能让一个值多半在一块里遮完（DeepSeek 只在一轮模型输出期间用它，键入回显与轮外输出仍是 30 ms）。等不到
// 也不要紧：值的后半截来时由续接接着遮（secretguard.Stream）。
const (
	secretPTYIdleFlush    = secretguard.IdleFlush
	secretStreamIdleFlush = 400 * time.Millisecond
)

func newSecretOutputFilter(sessionID string, idle time.Duration) *secretOutputFilter {
	return secretout.NewFilter(secretOutEnv, sessionID, idle)
}

func newSecretOutputPump(sessionID, exit string, idle time.Duration, deliver func(filteredOutput)) *secretOutputPump {
	return secretout.NewPump(secretOutEnv, sessionID, exit, idle, deliver)
}

// newSecretOutputHoldPump 建一路不按空闲放行的过滤器（turn.delta，见 secret_delta.go）。
func newSecretOutputHoldPump(sessionID, exit string, deliver func(filteredOutput)) *secretOutputPump {
	return secretout.NewHoldPump(secretOutEnv, sessionID, exit, deliver)
}
