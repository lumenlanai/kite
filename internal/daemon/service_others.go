//go:build !windows

package daemon

// runWindowsServiceCommand 在非 Windows 上是空实现（永不被调用——service.go 的
// runtime.GOOS=="windows" 分支保证只有 Windows 才进来）。存在仅为让 runtime 分支跨平台编译过。
func runWindowsServiceCommand(string) int {
	return 0
}
