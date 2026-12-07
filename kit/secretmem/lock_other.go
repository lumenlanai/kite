//go:build !linux && !darwin

package secretmem

// Windows 等平台不提供此内存锁实现。
func lockedAlloc(int) ([]byte, func([]byte) error, error) {
	return nil, nil, ErrUnsupported
}
