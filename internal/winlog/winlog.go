// Package winlog 给云鸢的 Windows 客户机提供**持久化日志文件**。
//
// Windows 上 launcher/daemon 只写 stderr 时，日志随登录会话结束而丢失。
// 控制台。HKCU\Run 自启拉起的那个 cmd 窗口一关，stderr 即丢、整树退出，且**无任何持久日志**可排查——
// 「关窗就离线」「装完弹窗口」这些真机故障全无据可查。
//
// 本包提供一个带轮转（按大小切到 .1 备份、上限两份）+ 容量自限的 io.WriteCloser，把 launcher/daemon 的
// 日志落到 `%LOCALAPPDATA%\Kite\logs\{launcher,daemon}.log`。它本身平台无关（纯文件 + mutex），仅
// LogDir() 的路径解析按 OS 走——这样核心轮转逻辑能在 Linux 上单测，无需 Windows 真机。
//
// 设计取舍：不引第三方（lumberjack 等），保持 daemon/launcher 依赖极小（尤其 launcher 红线「仅 stdlib +
// internal/selfupdate」）；轮转策略极简（单备份、同步写），日志量小、可靠优先。
package winlog

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// DirEnv 是日志目录的环境变量覆盖键（测试 / 特殊部署可注入；空则用 OS 默认）。
const DirEnv = "KITE_LOG_DIR"

const (
	// maxLogBytes 是单个日志文件切轮转的大小上界（2MB）。超过即把当前文件改名 .1、开新文件。
	maxLogBytes = 2 * 1024 * 1024
	// keptBackups 是保留的历史备份份数（当前 + .1 共两份，约 4MB 上界）——客户机排查只需近况，不留长档。
	keptBackups = 1
)

// LogDir 解析云鸢客户机日志目录。
//
// 优先级：env 覆盖 > 各 OS 的 per-user 日志目录 > home 兜底。与 selfupdate.PayloadDir 同构
// （Windows=%LOCALAPPDATA%\Kite\logs；mac=~/Library/Logs/Kite；linux=XDG_STATE_HOME 或 ~/.local/state）。
func LogDir() string {
	if d := os.Getenv(DirEnv); d != "" {
		return d
	}
	switch runtime.GOOS {
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			return filepath.Join(local, "Kite", "logs")
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, "Library", "Logs", "Kite")
		}
	default: // linux 及其它类 unix：遵 XDG state。
		if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
			return filepath.Join(xdg, "kite", "logs")
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "state", "kite", "logs")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".kite", "logs")
	}
	return filepath.Join(".kite", "logs")
}

// LogPath 返回某组件（"daemon" / "launcher"）的日志文件绝对路径。
func LogPath(name string) string { return filepath.Join(LogDir(), name+".log") }

// rotatingFile 是一个按大小轮转的 io.WriteCloser：写入累积超 maxLogBytes 时把
// 当前文件改名 .1（覆盖旧备份）、重开新文件。并发安全（mutex 串行化 Write/Close/rotate）。
type rotatingFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

// Open 打开（或新建）某组件的轮转日志文件。创建目录、以追加方式打开当前文件，
// 续上既有大小（重启后接着写、超界即轮转）。目录建不了 / 文件打不开则返回错误，由调用方决定回落
// （daemon/launcher 应回落仅 stderr，不因日志文件失败而起不来——红线 G1 诚实降级、不静默崩）。
func Open(name string) (*rotatingFile, error) {
	dir := LogDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("建日志目录失败 %s：%w", dir, err)
	}
	path := filepath.Join(dir, name+".log")
	f, size, err := openLogFile(path)
	if err != nil {
		return nil, fmt.Errorf("打开日志文件失败 %s：%w", path, err)
	}
	return &rotatingFile{path: path, f: f, size: size}, nil
}

func openLogFile(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if info.Size() == 0 && runtime.GOOS == "windows" {
		n, err := f.WriteString("\xef\xbb\xbf")
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, int64(n), nil
	}
	return f, info.Size(), nil
}

// Write 实现 io.Writer：写当前文件，写后若超界则轮转。轮转失败不丢本次写（已落盘），仅下次再试。
func (w *rotatingFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	if err != nil {
		return n, err
	}
	if w.size >= maxLogBytes {
		w.rotate()
	}
	return n, nil
}

// rotate 把当前文件改名 .1（覆盖旧备份）、重开新文件。须在持锁下调。任何一步失败都尽力恢复到「有一个
// 可写文件」的状态（best-effort），失败时保留旧句柄继续写（宁可不轮转也不丢日志能力）。
func (w *rotatingFile) rotate() {
	if w.f != nil {
		_ = w.f.Close()
	}
	// 单备份：当前 → .1（os.Rename 覆盖既有 .1）。keptBackups 当前固定为 1，保留常量以便后续扩展。
	_ = keptBackups
	backup := w.path + ".1"
	_ = os.Remove(backup)
	if err := os.Rename(w.path, backup); err != nil {
		// 改名失败（文件被占用等）：重开原文件追加，至少不丢写能力（不轮转）。
		w.f, w.size, _ = openLogFile(w.path)
		return
	}
	w.f, w.size, _ = openLogFile(w.path)
}

// Close 关闭底层文件句柄。
func (w *rotatingFile) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}
