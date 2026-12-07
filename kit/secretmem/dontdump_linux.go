//go:build linux

package secretmem

import "golang.org/x/sys/unix"

// dontDump 让这块内存不进 core dump。失败不致命（mlock 已经成功），所以忽略错误。
func dontDump(mem []byte) { _ = unix.Madvise(mem, unix.MADV_DONTDUMP) }
