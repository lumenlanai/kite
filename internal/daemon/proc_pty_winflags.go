package daemon

// ConPTY 子进程 CreateProcess 的创建标志。
//
// 本文件**无 build tag**（不像 proc_pty_windows.go 是 //go:build windows）：把「ConPTY 创建标志」抽成
// 一个可被 Linux CI 单测的纯函数，守门「绝不含 CREATE_NO_WINDOW」这条回归红线——CI 跑在 ubuntu，
// windows-tagged 文件/测试根本不编译、不执行（见 .github/workflows/ci.yml：go test/vet/build ./... 全
// 走 host 平台 linux），故把守门逻辑放无 tag 文件，Linux CI 才挡得住「有人再把 CREATE_NO_WINDOW 加回来」。
//
// 取值对齐 node-pty / UserExistsError·conpty / qsocket·conpty-go / ActiveState·termtest / 微软 EchoCon
// 等所有生产 ConPTY 实现：仅 EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT，**刻意不带任何
// 控制台创建标志**（CREATE_NO_WINDOW / CREATE_NEW_CONSOLE / DETACHED_PROCESS）——伪控制台属性
// （PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE）本身已让子进程既连上伪控制台、又无可见窗口（CreatePseudoConsole
// 内部起 conhost --headless）。叠 CREATE_NO_WINDOW 会让子进程绑到自己的隐形 console buffer、输出到不了
// outWrite → 网页零输出（本仓真机 bug 根因，与 node-pty 的唯一差异即此标志）。
//
// 原始数值与 golang.org/x/sys/windows 常量一致（windows 路另有 TestConPTYFlagConstantsMatchWindows 断言
// 等值，防 x/sys 升级后漂移）。放裸常量是因为本文件无 windows tag、不能引用 windows.*。
const (
	flagExtendedStartupInfoPresent uint32 = 0x00080000 // EXTENDED_STARTUPINFO_PRESENT
	flagCreateUnicodeEnvironment   uint32 = 0x00000400 // CREATE_UNICODE_ENVIRONMENT
	flagCreateNoWindow             uint32 = 0x08000000 // CREATE_NO_WINDOW（ConPTY 路绝不可用）
)

// conptyCreationFlags 返回 ConPTY 子进程 CreateProcess 的 dwCreationFlags。
// 不变量（由 proc_pty_winflags_test.go 守门）：必含 EXTENDED_STARTUPINFO_PRESENT 与 CREATE_UNICODE_ENVIRONMENT，
// 且**绝不含 CREATE_NO_WINDOW**。
func conptyCreationFlags() uint32 {
	return flagExtendedStartupInfoPresent | flagCreateUnicodeEnvironment
}
