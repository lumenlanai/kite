//go:build windows

package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// codexPrivateSockDir 是这个用户的 codex app-server 套接字目录。
//
// Windows 上 codex 判断「目录只属于当前用户」看的是 ACL：目录所有者必须是当前用户本人，访问控制表
// 只能有本人一条且不继承父目录（win-lab 实测：管理员账号建的目录所有者默认是 Administrators 组，
// codex 照样拒绝监听）。权限位 0700 在 Windows 上不起作用，这里显式设所有者与受保护的 DACL。
func codexPrivateSockDir() (string, error) {
	sid, err := codexCurrentUserSID()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(sid.String()))
	dir := filepath.Join(os.TempDir(), "kite-codex-"+hex.EncodeToString(sum[:6]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + sid.String() + ")")
	if err != nil {
		return "", err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return "", err
	}
	info := windows.SECURITY_INFORMATION(windows.OWNER_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, info, sid, nil, dacl, nil); err != nil {
		return "", err
	}
	return dir, nil
}

func codexCurrentUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid.Copy()
}
