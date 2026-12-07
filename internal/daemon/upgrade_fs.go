package daemon

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// daemonAssetName 是本机 os/arch 对应的发布资产名，与 build-daemon.sh / install.sh / release.yml
// 同款命名 `kite-daemon-<os>-<arch>[.exe]`（daemon 据本机自拼、relay 给不出 URL）。
func daemonAssetName() string {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	return fmt.Sprintf("kite-daemon-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext)
}

// upgradeJitter 返回 [0, seconds] 内的随机时长，错开不同设备的下载。
// 用 crypto/rand 取均匀随机；区别于 relaylink.go 的退避抖动 jitter()。
func upgradeJitter(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	maxN := int64(seconds)*int64(time.Second) + 1
	n, err := rand.Int(rand.Reader, big.NewInt(maxN))
	if err != nil {
		return time.Duration(seconds) * time.Second // 退化为最大延时（仍错峰、偏保守）
	}
	return time.Duration(n.Int64())
}

// contextWithTimeout 包一层便于 selfCheck 用（独立函数便于测试替身，虽当前直用 std）。
func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

// writable 判目录是否可写（U6 权限错位兜底）：实际建删一个临时文件探测，
// 比 stat 权限位更可靠（避免 root-owned 目录误判 / ACL 差异）。
func writable(dir string) bool {
	probe := filepath.Join(dir, ".kite-write-probe")
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return true
}

// copyFilePreserve 把 src 复制到 dst（保留可执行位），先写同目录 temp 再原子 rename——
// 原子替换保证 .old 完整，断电或中断也不会留下半截文件。
func copyFilePreserve(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".kite-old-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, cerr := io.Copy(tmp, in)
	if err := tmp.Close(); err != nil && cerr == nil {
		cerr = err
	}
	if cerr != nil {
		_ = os.Remove(tmpName)
		return cerr
	}
	if err := os.Chmod(tmpName, info.Mode().Perm()); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
