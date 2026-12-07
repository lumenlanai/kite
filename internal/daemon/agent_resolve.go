package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// ── agent bin 解析（探测/启动共用同一解析口径）─────────────────────────
//
// 各家官方原生安装器普遍把 CLI 装进**用户级目录**并往 rc 文件（.bashrc/.zshrc）追加 PATH——只对
// 交互式 shell 生效；daemon 是 systemd/launchd 服务进程，不 source rc → 服务 PATH 看不见这些目录，
// `exec.LookPath` 恒 miss（用户实测：官方脚本装的 opencode 在机器设置里探测不到）。重探也没用
// （ProbeAgents 恒探 S 全集机制本身正常，是**视野**问题不是口径问题）。
//
// 两层视野修复，**分工不重叠**（单一真相源、避免双机制漂移）：
// applyPATHFix（pathfix.go）：把一批**通用**落点（~/.local/bin、Homebrew、npm/nvm/go
//     等，candidateBinDirs）**并进进程 PATH**——启动 + 每次 rescan 前重跑，探测（LookPath）与启动（PATH）
//     双双受益。claude/codex 原生安装器落 ~/.local/bin，故已被它覆盖。
//   - 本文件（per-vendor 私有落点兜底）：只补 applyPATHFix **通用表覆盖不到的 vendor 私有目录**
//     （例如 ~/.opencode/bin、~/.kimi-code/bin、Windows %LOCALAPPDATA% 下的原生安装目录）。
//     只 os.Stat 存在性 + 可执行位
//     （**不读 rc / 不起 login shell**：rc 解析是雷区，明写取舍），命中即用**绝对路径**。
//
// 探测（probeOneAgent）与启动（agentExecCmd）共用本兜底 + LookPath 先行的同一顺序，杜绝「探到却起不来」。
// Windows 也走同一解析口径：先 LookPath，再查官方 %LOCALAPPDATA% 落点，命中后仍交给
// agentExecCmdResolved 处理 .exe/.cmd/.bat/.ps1 launcher。

// vendorPrivateBinDirs 返回某 bin 的**vendor 私有安装落点**——applyPATHFix 通用表 candidateBinDirs
// 覆盖不到、须逐家登记的目录（绝对路径，未过滤存在性）。
//
// 出处（逐条官方安装器核实，绝不臆造——诚实红线）：
//   - opencode 官方 install（https://opencode.ai/install）：`INSTALL_DIR=$HOME/.opencode/bin`
//     （本机 dev-pc-01 实证：~/.opencode/bin/opencode v1.17.20，官方脚本装、PATH 经 .bashrc 追加）。
//   - Kimi Code 官方 install（https://code.kimi.com/kimi-code/install.sh）：
//     `KIMI_INSTALL_DIR=${KIMI_INSTALL_DIR:-$HOME/.kimi-code}`，最终安装 `${KIMI_INSTALL_DIR}/bin/kimi`
//     并只把该 bin 目录写进 shell rc；macOS launchd 不读 rc 时须走本兜底。
//   - TRAE 官方 install.sh：`${XDG_DATA_HOME:-$HOME/.local/share}/trae-cli/trae-cli`，
//     install.ps1：`%LOCALAPPDATA%\trae-cli\bin\{trae-cli,traecli,trae-agent,ta}.exe`。
//   - CodeBuddy 官方安装文档：Windows `%LOCALAPPDATA%\codebuddy\bin`（主 bin `codebuddy`）。
//
// 通用落点（claude/codex 原生安装器的 ~/.local/bin、mac Homebrew /opt/homebrew/bin·/usr/local/bin 等）
// **不在此重复登记**——它们由 applyPATHFix 并入 PATH、LookPath 先行即覆盖（见文件头分工）。新增一等 vendor
// 若其官方安装器落点非通用目录，在此加一行 + 附官方出处。
type agentBinProfile struct {
	windowsUserDir     string
	unixPrivateBin     string
	unixPrivateDir     string
	useXDGData         bool
	windowsPrivateDir  string
	windowsPrivateBins []string
	windowsPlatformBin string
	windowsEnv         []string
}

func vendorPrivateBinDirsForOS(bin, home, goos string, getenv func(string) string) []string {
	row, known := rowFor(bin)
	if !known {
		return nil
	}
	profile := row.bin
	if goos == "windows" {
		if !slices.Contains(profile.windowsPrivateBins, strings.ToLower(strings.TrimSpace(bin))) {
			return nil
		}
		localAppData := strings.TrimSpace(getenv("LOCALAPPDATA"))
		if localAppData == "" && home != "" {
			localAppData = filepath.Join(home, "AppData", "Local")
		}
		if localAppData != "" {
			return []string{filepath.Join(localAppData, profile.windowsPrivateDir, "bin")}
		}
		return nil
	}

	if profile.unixPrivateBin == "" || bin != profile.unixPrivateBin {
		return nil
	}
	directory := home
	if profile.useXDGData {
		directory = strings.TrimSpace(getenv("XDG_DATA_HOME"))
		if directory == "" && home != "" {
			directory = filepath.Join(home, ".local", "share")
		}
	}
	if directory == "" {
		return nil
	}
	return []string{filepath.Join(directory, profile.unixPrivateDir)}
}

// statExecutableIn 校验 dir/bin 是否为一个**存在、非目录、带可执行位**的文件；命中返回其绝对路径。
// Windows 无 Unix 可执行位语义，按 PATHEXT 常见后缀试探存在的非目录文件。
func statExecutableInForOS(dir, bin, goos string) (string, bool) {
	if dir == "" || bin == "" {
		return "", false
	}
	names := []string{bin}
	if goos == "windows" && filepath.Ext(bin) == "" {
		names = append(names, bin+".exe", bin+".cmd", bin+".bat", bin+".ps1")
	}
	for _, name := range names {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			continue
		}
		if goos != "windows" && info.Mode()&0o111 == 0 {
			continue // 存在但非可执行 → 不认（不假阳）
		}
		return p, true
	}
	return "", false
}

// lookupVendorPrivateBin 只查 vendor 私有落点兜底（不含 LookPath）。命中返回绝对路径 + true。
// 探测与启动共用（启动侧在 PATH LookPath miss 后调它，与探测同一兜底口径）。
func lookupVendorPrivateBinForOS(bin, home, goos string, getenv func(string) string) (string, bool) {
	for _, dir := range vendorPrivateBinDirsForOS(bin, home, goos, getenv) {
		if abs, ok := statExecutableInForOS(dir, bin, goos); ok {
			return abs, true
		}
	}
	return "", false
}

func lookupVendorPrivateBin(bin string) (string, bool) {
	return lookupVendorPrivateBinForOS(bin, homeDir(), runtime.GOOS, os.Getenv)
}

func preferWindowsOpenCodePlatformBinForOS(
	resolved, goos, goarch string,
	stat func(string) (os.FileInfo, error),
) string {
	if goos != "windows" {
		return resolved
	}
	base := strings.ToLower(filepath.Base(resolved))
	extension := filepath.Ext(base)
	switch extension {
	case "", ".exe", ".cmd", ".bat", ".ps1":
	default:
		return resolved
	}
	name := strings.TrimSuffix(base, extension)
	row, known := rowFor(name)
	if !known || row.bin.windowsPlatformBin != name {
		return resolved
	}
	var platformPackage string
	switch goarch {
	case "amd64":
		platformPackage = name + "-windows-x64"
	case "arm64":
		platformPackage = name + "-windows-arm64"
	default:
		return resolved
	}
	packageRoots := make([]string, 0, 2)
	binDir := filepath.Dir(resolved)
	packageRoot := filepath.Dir(binDir)
	if strings.EqualFold(filepath.Base(binDir), "bin") &&
		strings.EqualFold(filepath.Base(packageRoot), name+"-ai") {
		// Direct path from the package's generic executable (the path shown by the
		// Windows incompatibility dialog).
		packageRoots = append(packageRoots, packageRoot)
	}
	// npm normally resolves a global command through <npm-prefix>/opencode.cmd or
	// opencode.ps1. Its architecture package lives below the sibling node_modules.
	packageRoots = append(packageRoots, filepath.Join(binDir, "node_modules", "opencode-ai"))
	for _, root := range packageRoots {
		candidate := filepath.Join(
			root, "node_modules", platformPackage, "bin", name+".exe",
		)
		if info, err := stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return resolved
}

func agentBinForLaunchForOS(configured, resolved, goos string) string {
	if goos == "windows" {
		return resolved
	}
	return configured
}

func managedAgentSessionEnvForOS(vendor, goos string) []string {
	if goos == "windows" {
		row, _ := rowFor(vendor)
		return slices.Clone(row.bin.windowsEnv)
	}
	return nil
}

// resolveAgentBin 解析一个 agent bin 的可执行路径（探测用）：服务 PATH LookPath 先行（含 applyPATHFix
// 已并入的通用目录，npm -g / PATH 内已装场景零回归），miss 则查 vendor 私有落点兜底。命中返回绝对
// 路径 + true；全 miss 返回 "" + false。
func resolveAgentBin(bin string) (string, bool) {
	if resolved, err := exec.LookPath(bin); err == nil {
		if filepath.Base(bin) == bin {
			resolved = preferWindowsOpenCodePlatformBinForOS(
				resolved, runtime.GOOS, runtime.GOARCH, os.Stat,
			)
		}
		return resolved, true
	}
	return lookupVendorPrivateBin(bin)
}

func platformAgentBins(vendor string, bins []string, goos string) []string {
	row, _ := rowFor(vendor)
	if goos == "windows" && row.acp != nil && row.acp.windowsBin != "" {
		return []string{row.acp.windowsBin}
	}
	return bins
}

// preferredRunnableAgentBin 让真实启动与探测共用 VendorSpec.Bins 候选集。
// 只对“裸命令 + 已登记官方候选”做回落；用户显式配置的绝对/相对路径或自定义命令
// 始终原样保留，避免被自动猜测绕过。这也使 qoder/codebuddy/trae 等多 bin vendor 不再
// 出现“探测命中别名，启动仍死用默认 bin”的分叉。
func preferredRunnableAgentBin(vendor, configured string) string {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		return ""
	}
	if isManagedAgentVendor(vendor) {
		return ""
	}
	spec, known := wire.VendorSpecByName(vendor)
	bins := platformAgentBins(vendor, spec.Bins, runtime.GOOS)
	if len(bins) == 1 && slices.Contains(spec.Bins, configured) {
		configured = bins[0]
	}
	if resolved, ok := resolveAgentBin(configured); ok {
		return agentBinForLaunchForOS(configured, resolved, runtime.GOOS)
	}
	if filepath.Base(configured) != configured {
		return configured // 显式路径 fail closed，不悄悄换命令
	}
	if !known {
		return configured
	}
	isOfficialCandidate := false
	for _, candidate := range spec.Bins {
		if strings.EqualFold(candidate, configured) {
			isOfficialCandidate = true
			break
		}
	}
	if !isOfficialCandidate {
		return configured
	}
	for _, candidate := range bins {
		if resolved, found := resolveAgentBin(candidate); found {
			return resolved
		}
	}
	return configured
}
