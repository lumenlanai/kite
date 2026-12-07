//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

// openNoBlock 以非阻塞只读方式打开：对 FIFO 也不会卡住（随后由调用方核对是不是预期的普通文件）。
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
