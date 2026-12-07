//go:build !linux

package daemon

// secretDaemonHarden：macOS 读别的进程的内存要过 task_for_pid（受 SIP 与签名约束），没有对应的开关；其它平台不开放这项能力。
// Windows 上 daemon 侧不锁页、没有防转储加固。
// DSH 子进程在三个平台上都不锁页（设计 R7）；这里的空实现不承诺这些保护。
func secretDaemonHarden() error { return nil }
