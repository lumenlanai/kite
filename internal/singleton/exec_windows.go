//go:build windows

package singleton

// Windows 无 exec 语义：launcher 常驻自排重启循环，锁随 launcher 进程存续，无需跨 exec 保留。
func keepAcrossExec(Release) error { return nil }
