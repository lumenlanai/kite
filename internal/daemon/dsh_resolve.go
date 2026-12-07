package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// ── DeepSeek Harness 的自管安装与统一解析入口（P5）──────────────────────────────────
//
// 为什么 dsh 不走 PATH：它的接入面（ACP）随版本变，用户全局装的哪一版、装没装，我们都管不到；
// 版本漂移时「探测说有、启动却不对」是最难查的那类故障。所以云鸢自己把锁定版本装进自己的前缀，
// 探测与启动都只认这一个前缀。
//
// 🔴 不变量（DS-T23）：找不到锁定前缀时，**绝不回退到 PATH 里的 dsh**。回退一次，
// 「真机门验过的版本」与「用户实际跑的版本」就不是同一个东西了。唯一的例外是显式的
// KITE_DSH_BIN（引导阶段与真机门用），它是调用方亲手指定的路径，不是猜出来的。

const (
	// dshBinEnv 显式指定 dsh 可执行文件，仅供引导阶段与真机门使用。设了但路径不可用 → 判不可用，
	// 不再往下找锁定前缀：调用方指定了要用哪个，用不了就该报错，而不是悄悄换一个。
	dshBinEnv = "KITE_DSH_BIN"
	// dshAgentsDirEnv 覆盖自管前缀的根目录（测试与真机门放进任务目录，不碰用户的数据目录）。
	dshAgentsDirEnv = "KITE_DAEMON_AGENTS_DIR"
	// 出厂就有的 KITE_DAEMON_DEEPSEEK_BIN 不再影响自管的这一家：它能把机器指到任意一个 dsh
	// （包括用户全局装的旧版），等于绕过版本锁定。要指定路径只有 KITE_DSH_BIN 这一个口子。
)

// dshResolution 是统一解析入口的结果。
type dshResolution struct {
	Path    string
	Source  string // dshSource*
	Version string // 前缀目录对应的版本；override 时为空
}

const (
	dshSourceOverride = "override" // KITE_DSH_BIN
	dshSourceLocked   = "locked"   // 锁定版本的自管前缀
	dshSourceRetained = "retained" // 旧的自管前缀，版本不低于 minVersion
)

// dshManager 管理自管前缀：解析、安装、状态。
type dshManager struct {
	root    string
	lock    agents.Lock
	goos    string
	runtime *dshRuntime
	env     func(string) string

	// beforeRuntimeResolve observes resolution under the shared lock in tests.
	beforeRuntimeResolve func()

	mu       sync.Mutex
	state    string // "" / wire.AgentInstalling / wire.AgentInstallFailed
	reason   string
	onChange func()
}

// newManagedDSHManager 构造管理器；有数据目录时接上唯一的安装路径（Node + bundle 配对）。
func newManagedDSHManager(root string, lock agents.Lock) *dshManager {
	m := &dshManager{root: root, lock: lock, goos: runtime.GOOS, env: os.Getenv}
	if root != "" {
		m.runtime = newDSHRuntime(m) // poll-ok: 安装截止、退避到期与进程退出是主信号，构造器只注入时钟。
	}
	return m
}

// dshAgentsRoot 返回自管前缀根目录：~/.local/share/kite/agents/dsh（Windows 为 %LOCALAPPDATA%\kite\agents\dsh）。
func dshAgentsRoot(getenv func(string) string, goos, home string) string {
	if dir := strings.TrimSpace(getenv(dshAgentsDirEnv)); dir != "" {
		return dir
	}
	if goos == "windows" {
		base := strings.TrimSpace(getenv("LOCALAPPDATA"))
		if base == "" && home != "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		if base == "" {
			return ""
		}
		return filepath.Join(base, "kite", "agents", "dsh")
	}
	data := strings.TrimSpace(getenv("XDG_DATA_HOME"))
	if data == "" && home != "" {
		data = filepath.Join(home, ".local", "share")
	}
	if data == "" {
		return ""
	}
	return filepath.Join(data, "kite", "agents", "dsh")
}

var (
	errRuntimeUnavailable        = errors.New("runtime_unavailable")
	errDSHOverrideManagedRuntime = errors.New("dsh_override_in_managed_runtime")
)

// normalizeOverrideBoundaryPath resolves the closest existing ancestor and
// appends the missing tail. Both sides of the rt check must use this, so aliases
// remain comparable even when the executable or rt itself does not exist yet.
// Permission errors, symlink loops and other resolution failures are not absence.
func normalizeOverrideBoundaryPath(p string) (string, error) {
	ancestor := filepath.Clean(p)
	var tail string
	for {
		resolved, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			return filepath.Clean(filepath.Join(resolved, tail)), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		tail = filepath.Join(filepath.Base(ancestor), tail)
		ancestor = parent
	}
}

func (m *dshManager) resolveOverride(p string) (dshResolution, error) {
	if !filepath.IsAbs(p) {
		return dshResolution{}, errRuntimeUnavailable
	}
	// Preserve the caller's spelling for discovery and launch. Canonical paths
	// are used only for the boundary check, on both sides (e.g. macOS /var).
	p = filepath.Clean(p)
	resolved, err := normalizeOverrideBoundaryPath(p)
	if err != nil {
		return dshResolution{}, errRuntimeUnavailable
	}
	// Overrides have no .inuse marker. Their resolved executable must therefore
	// stay outside rt, including rt itself and case aliases on Windows.
	rt := filepath.Join(filepath.Dir(m.root), "rt")
	resolvedRT, err := normalizeOverrideBoundaryPath(rt)
	if err != nil {
		return dshResolution{}, errRuntimeUnavailable
	}
	if managedPathWithin(resolved, resolvedRT, m.goos) {
		return dshResolution{}, errDSHOverrideManagedRuntime
	}
	info, err := os.Stat(p)
	if err != nil || info.IsDir() {
		return dshResolution{}, errRuntimeUnavailable
	}
	if m.goos != "windows" && info.Mode()&0o111 == 0 {
		return dshResolution{}, errRuntimeUnavailable
	}
	return dshResolution{Path: p, Source: dshSourceOverride}, nil
}

// versionDirs 列出根目录下形如 <semver> 的前缀（不含 .partial），按版本从高到低。
func (m *dshManager) versionDirs() []string {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || !semver.IsValid("v"+e.Name()) {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Slice(out, func(i, j int) bool { return semver.Compare("v"+out[i], "v"+out[j]) > 0 })
	return out
}

// ── 进程级单例与对外入口 ──────────────────────────────────────────────────────────

var (
	dshManagerMu   sync.Mutex
	dshManagerInst *dshManager
)

// dshManaged 返回进程唯一的管理器；锁定文件坏了（发布产物本身有问题）时返回 nil，调用方按「未安装」处理。
func dshManaged() *dshManager {
	dshManagerMu.Lock()
	defer dshManagerMu.Unlock()
	if dshManagerInst != nil {
		return dshManagerInst
	}
	lock, err := agents.DSH()
	if err != nil {
		return nil
	}
	dshManagerInst = newManagedDSHManager(dshAgentsRoot(os.Getenv, runtime.GOOS, homeDir()), lock)
	return dshManagerInst
}

func dshRuntimeLockPath() (string, bool) {
	m := dshManaged()
	if m == nil {
		return "", false
	}
	return filepath.Join(filepath.Dir(m.root), "rt", ".lock"), true
}

func dshInstallState(info *wire.AgentInfo) bool {
	m := dshManaged()
	if m == nil {
		return false
	}
	info.Install, info.InstallReason = m.State()
	if m.runtime != nil {
		m.runtime.apply(info)
	}
	return true
}
