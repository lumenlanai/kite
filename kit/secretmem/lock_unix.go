//go:build linux || darwin

package secretmem

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// lockedAlloc 匿名映射 size 字节并 mlock；Linux 另加 MADV_DONTDUMP。
// 先查 RLIMIT_MEMLOCK：软限额不够就直接报 ErrMemlockLimit，免得 mlock 到一半才失败。
func lockedAlloc(size int) ([]byte, func([]byte) error, error) {
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &lim); err == nil {
		if lim.Cur != unix.RLIM_INFINITY && lim.Cur < uint64(size) {
			return nil, nil, fmt.Errorf("%w: 限额 %d 字节，需要 %d 字节", ErrMemlockLimit, lim.Cur, size)
		}
	}
	mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		return nil, nil, fmt.Errorf("secretmem: mmap 失败: %w", err)
	}
	if err := unix.Mlock(mem); err != nil {
		_ = unix.Munmap(mem)
		if errors.Is(err, unix.ENOMEM) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EAGAIN) {
			return nil, nil, fmt.Errorf("%w: %v", ErrMemlockLimit, err)
		}
		return nil, nil, fmt.Errorf("secretmem: mlock 失败: %w", err)
	}
	dontDump(mem)
	return mem, func(m []byte) error {
		_ = unix.Munlock(m)
		return unix.Munmap(m)
	}, nil
}
