package wire

// ── Codex 对话走官方结构化接口 ──
//
// daemon 为每个 codex 对话起一个 codex app-server，终端用 --remote 挂到同一条线程。忙闲、送达、
// 排队、打断都以协议事件为准；relay 的对话排队条与轮末自动发送不变。
const (
	// CapCodexAppServerV1 表示这台 daemon 的 codex 对话走官方接口：relay 判闲、daemon 复核时 codex
	// 已在一轮里（用户刚在终端里回车、codex 自己的排队刚开了下一轮），回 waiting/WaitTurn，一个字节都
	// 没送，relay 轮末重新握手；「立即发送」进 codex 自己的排队；「强制送达」（TermInputIntentForceQueued）
	// 由 daemon 打断当前一轮后送出。旧 daemon 不声明，relay 对它们维持旧帧形态。
	CapCodexAppServerV1 = "codex.appserver.v1"

	// SessionErrCodexUpgradeRequired：这台电脑上的 codex 低于 CodexAppServerMinVersion，云鸢不能开或
	// 续接 codex 对话。session.error 的 message 带「当前版本 → 最低版本」，网页只按码出文案。
	SessionErrCodexUpgradeRequired = "codex_upgrade_required"

	// CodexAppServerMinVersion 是云鸢 codex 对话要求的最低 codex 版本（终端 --remote 挂接从这一版起可用）。
	CodexAppServerMinVersion = "0.161.0"
)
