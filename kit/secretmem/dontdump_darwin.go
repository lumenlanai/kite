//go:build darwin

package secretmem

// macOS 没有 MADV_DONTDUMP；只做 mlock。
func dontDump([]byte) {}
