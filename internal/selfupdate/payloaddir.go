package selfupdate

import (
	"os"
	"path/filepath"
	"runtime"
)

// PayloadDirEnv 是 payload 目录的环境变量覆盖键（install 脚本据机器情况注入；空则用编译期默认）。
const PayloadDirEnv = "KITE_DAEMON_PAYLOAD_DIR"

// PayloadDir 解析 payload（daemon 二进制）所在目录。
//
// 红线：daemon payload 必须落**用户可写**目录——daemon 跑用户态，若 payload 在 root-owned
// /usr/local/bin 则**无权覆盖自己**、自更新对现存机直接不可用。launcher 自身可装 /usr/local/bin
// （装一次、永不自更新），但它管理的 payload 必须在用户可写处。
//
// 优先级：env 覆盖 > 各 OS 的 per-user 数据目录 > home 兜底。launcher 据此定位要 exec/回滚的 daemon；
// install 脚本据同款规则铺 payload，两端一致。
func PayloadDir() string {
	if d := os.Getenv(PayloadDirEnv); d != "" {
		return d
	}
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "Library", "Application Support", "Kite", "bin")
		}
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			return filepath.Join(local, "Kite", "bin")
		}
	default: // linux 及其它类 unix：遵 XDG。
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			return filepath.Join(xdg, "kite", "bin")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "share", "kite", "bin")
		}
	}
	// 兜底：home/.kite/bin（取不到 home 时退化为相对目录，install 脚本一般会显式注入 env）。
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".kite", "bin")
	}
	return filepath.Join(".kite", "bin")
}
