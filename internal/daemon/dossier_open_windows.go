//go:build windows

package daemon

import "os"

// openNoBlock：Windows 上没有 FIFO 的阻塞问题，普通打开即可。
func openNoBlock(path string) (*os.File, error) { return os.Open(path) }
