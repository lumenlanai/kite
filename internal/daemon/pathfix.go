package daemon

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// ── 进程 PATH 增补（macOS launchd 最小 PATH 根治）────────────────────────────
//
// 服务态 daemon（macOS launchd LaunchAgent / linux systemd）不走登录 shell、不 source rc 文件，
// PATH 常只有 /usr/bin:/bin 一类最小集——Homebrew（/opt/homebrew/bin）、npm-global、nvm、~/.local/bin
// 全不在内 → `exec.LookPath` 探测（probeOneAgent）与真 TUI spawn（agentExecCmd）双双失明，
// 真机表现为「macOS 所有 CLI 显示未安装」。
//
// 修法：启动早期把「用户真实会有 CLI 的目录」**只追加**进本进程 PATH（存在才加、去重、不覆盖既有项）：
// 探测与 spawn 同一份环境（ptyEnv 继承 os.Environ），一处修、全链路受益，且与真 TUI 实际可执行性
// 一致（不假阳：追加的目录里真有二进制才可能 LookPath 命中）。不注 API key、不覆盖 HOME（计费红线不涉）。

// candidateBinDirs 返回某 OS 下编码 CLI 常见安装目录（未做存在过滤——由 mergePATH 统一过滤）。
func candidateBinDirs(home, goos string) []string {
	var dirs []string
	if goos == "windows" {
		// Windows 原生/npm/winget/scoop 的用户级落点。服务进程在安装器修改用户 PATH
		// 前已启动时，即使点“重新探测”也看不到注册表的新 PATH；显式候选让重扫立即生效。
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			dirs = append(dirs, filepath.Join(appData, "npm"))
		}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Microsoft", "WinGet", "Links"))
			for _, vendor := range wire.SupportedVendors {
				if dir := agentRows[vendor.Vendor].bin.windowsUserDir; dir != "" {
					dirs = append(dirs, filepath.Join(localAppData, dir))
				}
			}
		}
		if home != "" {
			dirs = append(dirs, filepath.Join(home, "scoop", "shims"), filepath.Join(home, ".local", "bin"))
		}
		if programData := strings.TrimSpace(os.Getenv("ProgramData")); programData != "" {
			dirs = append(dirs, filepath.Join(programData, "chocolatey", "bin"))
		}
		return dirs
	}
	if goos == "darwin" {
		// Apple Silicon Homebrew / Intel Homebrew（/usr/local/bin 双义：Intel brew + npm 默认全局）。
		dirs = append(dirs, "/opt/homebrew/bin")
	}
	dirs = append(dirs, "/usr/local/bin")
	dirs = append(dirs, "/usr/local/go/bin") // 官方 go tarball 标准安装（go 本体），darwin/linux 通用
	if home == "" {
		return dirs
	}
	dirs = append(dirs,
		filepath.Join(home, ".local", "bin"), // pipx / uv / claude 原生安装器
		filepath.Join(home, "bin"),
		filepath.Join(home, ".npm-global", "bin"), // npm prefix 惯用改法
		filepath.Join(home, ".volta", "bin"),
		filepath.Join(home, ".bun", "bin"),
		filepath.Join(home, ".deno", "bin"),
		filepath.Join(home, ".yarn", "bin"),
	)
	if xdgBinHome := strings.TrimSpace(os.Getenv("XDG_BIN_HOME")); xdgBinHome != "" {
		// TRAE 等官方原生安装器尊重 XDG_BIN_HOME；用户改过时不能只猜 ~/.local/bin。
		dirs = append(dirs, xdgBinHome)
	}
	// go 工具链 + `go install` 落点（Linux 上「新开会话找不到 go/golangci-lint」的另一半）：
	// ~/.local/go/bin = 用户级 go 本体（如 ~/.local/go/bin/go）；go install 的 bin 目录按
	// $GOBIN > $GOPATH/bin > ~/go/bin 取（env 有值优先，否则回落默认 ~/go/bin，golangci-lint 惯常落此）。
	dirs = append(dirs, filepath.Join(home, ".local", "go", "bin"))
	if gobin := strings.TrimSpace(os.Getenv("GOBIN")); gobin != "" {
		dirs = append(dirs, gobin)
	} else if gopath := strings.TrimSpace(os.Getenv("GOPATH")); gopath != "" {
		// GOPATH 可含多路径（PathListSeparator 分隔）；go install 落首个的 bin。
		dirs = append(dirs, filepath.Join(filepath.SplitList(gopath)[0], "bin"))
	} else {
		dirs = append(dirs, filepath.Join(home, "go", "bin"))
	}
	// pnpm 全局 bin：darwin 默认 ~/Library/pnpm，linux 默认 ~/.local/share/pnpm。
	if goos == "darwin" {
		dirs = append(dirs, filepath.Join(home, "Library", "pnpm"))
	} else {
		dirs = append(dirs, filepath.Join(home, ".local", "share", "pnpm"))
	}
	// nvm：每个 node 版本各一个 bin 目录，全部候选、新版本在前（glob 结果字典序逆排近似版本新旧）。
	if vs, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin")); err == nil && len(vs) > 0 {
		sort.Sort(sort.Reverse(sort.StringSlice(vs)))
		dirs = append(dirs, vs...)
	}
	return dirs
}

// loginShellPATH 用用户的登录 shell 取真实 PATH（服务态 daemon 不 source 登录 profile，唯有此路能拿到
// brew shellenv / nvm / go 等在登录 shell 里动态注入或 export 的目录；darwin=launchd、linux=systemd --user
// 同病灶）。3s 超时保护；rc 文件可能往 stdout 打印杂音（motd 等），
// 取输出末行再按 : 拆分。失败/超时安静返回 nil（增补是尽力而为，不阻启动）。
func loginShellPATH(ctx context.Context, shell string) []string {
	if strings.TrimSpace(shell) == "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := newSysCmd(cctx, shell, "-l", "-c", `printf '\n%s' "$PATH"`).Output()
	if err != nil {
		return nil
	}
	s := strings.TrimSpace(string(out))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	if s == "" {
		return nil
	}
	return filepath.SplitList(s)
}

// userLoginShell 取用户登录 shell：$SHELL 优先；darwin launchd 下常无 SHELL → dscl 查 UserShell →
// 回落 /bin/zsh（macOS 10.15+ 默认）。非 darwin 无 $SHELL 时返回空（不猜）。
func userLoginShell() string {
	if s := strings.TrimSpace(os.Getenv("SHELL")); s != "" {
		return s
	}
	if runtime.GOOS != "darwin" {
		return ""
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		if out, err := newSysCmd(context.Background(), "dscl", ".", "-read", "/Users/"+u.Username, "UserShell").Output(); err == nil {
			f := strings.Fields(string(out))
			if len(f) >= 2 && strings.HasPrefix(f[len(f)-1], "/") {
				return f[len(f)-1]
			}
		}
	}
	return "/bin/zsh"
}

// mergePATH 把 extras 中「存在、是目录、且不在 cur 里」的项追加到 cur 末尾（不覆盖、不重排既有项）。
// 返回合并结果与实际新增的目录（空 = 无变化）。
func mergePATH(cur string, extras []string) (string, []string) {
	seen := make(map[string]bool)
	for _, d := range filepath.SplitList(cur) {
		seen[d] = true
	}
	var added []string
	for _, d := range extras {
		d = strings.TrimSpace(d)
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() {
			continue
		}
		added = append(added, d)
	}
	if len(added) == 0 {
		return cur, nil
	}
	sep := string(os.PathListSeparator)
	merged := cur
	if merged != "" {
		merged += sep
	}
	return merged + strings.Join(added, sep), added
}

// applyPATHFix 启动期/重扫前增补本进程 PATH。Windows 不起 login shell，但会增补官方原生安装器
// 与 npm/winget/scoop/chocolatey 的用户级落点，解决安装后旧进程 PATH 快照不刷新的问题。
// 必须在能力探测（NewRelayLink → ProbeAgents）之前调用。
func applyPATHFix(ctx context.Context, log *zap.Logger) {
	defer scrubDaemonManagedPATH()
	home := homeDir()
	extras := append(currentRegistryPATH(), candidateBinDirs(home, runtime.GOOS)...)
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		// login-shell 真实 PATH 优先于静态候选（用户显式配的顺序更可信）。
		// linux systemd `--user` 同样不 source 登录 profile → 沿用最小 PATH，登录 shell 里 export 的
		// go 目录等动态注入全拿不到；$SHELL 常带值时能抽到真实 PATH，缺失/超时安静回落静态候选。
		extras = append(loginShellPATH(ctx, userLoginShell()), extras...)
	}
	merged, added := mergePATH(os.Getenv("PATH"), extras)
	if len(added) == 0 {
		return
	}
	if err := os.Setenv("PATH", merged); err != nil {
		log.Warn("增补进程 PATH 失败（探测/起进程沿用原 PATH）", zap.Error(err))
		return
	}
	log.Info("已增补进程 PATH（服务态最小 PATH 下探测 CLI 安装目录）", zap.Strings("added", added))
}
