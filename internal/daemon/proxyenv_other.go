//go:build !windows

package daemon

// detectSystemProxy 在非 Windows 平台不读系统设置：Unix/macOS 的代理约定本就走 *_PROXY 环境变量
// （由 ptyEnv() 全量继承 os.Environ() 自然透传），无需额外探测。读不出系统级设置时由 daemon.env
// 显式 HTTPS_PROXY 兜底。返回零值（mergeProxyEnv 见零 Server 即不注入、只尊重 existing 已有项）。
func detectSystemProxy() systemProxy { return systemProxy{} }
