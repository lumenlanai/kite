//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

func safeKimiQuotaCredentialInfo(info os.FileInfo) bool {
	if info == nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > kimiQuotaCredentialMaxBytes || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
