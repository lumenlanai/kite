package daemon

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"go.uber.org/zap"
)

// ── 进程 env 白名单增补（macOS 开发者环境盲区根治）────────────────────────────
//
// 与 pathfix 同一病灶的另一半：launchd LaunchAgent 起的 daemon 不 source 登录 profile，profile 里
// export 的开发者环境（DEVELOPER_DIR / SDKROOT / SSH_AUTH_SOCK 等）子进程全拿不到——真机表现为
// 会话/委派内 xcrun·simctl·xcodebuild 不可用、git over SSH 无 agent。PATH 已由 pathfix 修，
// 这里把 login-shell 抽取从「只抽 PATH」扩到「抽关键 env 白名单」+ DEVELOPER_DIR 的 xcode-select
// 兜底探测。注入 daemon 自身 os.Environ() → 真 TUI（ptyEnv）与委派（runRemoteExec/runRemoteAgent）
// 继承同一份环境，一处修、全链路受益；委派仍保持 `-c` 不走 `-lc`（抽 env 但不继承交互 banner）。
//
// 红线：**白名单制、只补缺失、绝不覆盖已有值**（用户显式配置优先）；不注 API key、不覆盖 HOME
// （订阅计费红线不涉）。

// envFixMarker 是 login-shell 输出行的识别前缀：rc 文件可能往 stdout 打印任意杂音（motd / banner），
// 只有带此前缀的行才被解析。
const envFixMarker = "KITE_ENVFIX:"

// envWhitelistKeys 返回待抽取的关键 env 白名单（darwin 开发者链路）。
// DEVELOPER_DIR/SDKROOT：xcrun·simctl·xcodebuild 的活动工具链定位；SSH_AUTH_SOCK：git over SSH。
func envWhitelistKeys() []string {
	return []string{"DEVELOPER_DIR", "SDKROOT", "SSH_AUTH_SOCK"}
}

// loginShellEnv 用登录 shell 一次 `-l -c` 打印白名单 env（带 marker 前缀防杂音），解析成 map。
// 3s 超时；失败/超时安静返回 nil（增补尽力而为，不阻启动）。
func loginShellEnv(ctx context.Context, shell string, keys []string) map[string]string {
	if strings.TrimSpace(shell) == "" || len(keys) == 0 {
		return nil
	}
	var script strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&script, `printf '\n%s%s=%%s' "$%s";`, envFixMarker, k, k)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := newSysCmd(cctx, shell, "-l", "-c", script.String()).Output()
	if err != nil {
		return nil
	}
	return parseEnvFixOutput(string(out), keys)
}

// parseEnvFixOutput 从 login-shell 输出中解析 marker 行：只认「KITE_ENVFIX:<白名单 key>=<非空值>」，
// 白名单外的 key、空值、无 marker 的杂音行一律丢弃。
func parseEnvFixOutput(out string, keys []string) map[string]string {
	allow := make(map[string]bool, len(keys))
	for _, k := range keys {
		allow[k] = true
	}
	vals := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, envFixMarker) {
			continue
		}
		kv := strings.SplitN(strings.TrimPrefix(line, envFixMarker), "=", 2)
		if len(kv) != 2 {
			continue
		}
		k, v := kv[0], strings.TrimSpace(kv[1])
		if !allow[k] || v == "" {
			continue
		}
		vals[k] = v
	}
	if len(vals) == 0 {
		return nil
	}
	return vals
}

// fillMissingEnv 返回 vals 中「在白名单内、且当前进程**未设置**」的待注入子集——只补缺失、不覆盖
// （lookup 已有值（含显式设空）的一律尊重现状）。lookup 形如 os.LookupEnv，注入以便单测。
func fillMissingEnv(vals map[string]string, keys []string, lookup func(string) (string, bool)) map[string]string {
	if len(vals) == 0 {
		return nil
	}
	allow := make(map[string]bool, len(keys))
	for _, k := range keys {
		allow[k] = true
	}
	fill := make(map[string]string)
	for k, v := range vals {
		if !allow[k] || v == "" {
			continue
		}
		if _, exists := lookup(k); exists {
			continue
		}
		fill[k] = v
	}
	if len(fill) == 0 {
		return nil
	}
	return fill
}

// detectDeveloperDir 兜底探测活动开发者目录（用户 profile 没 export DEVELOPER_DIR 时）：
// `xcode-select -p` 读系统全局记录，输出须是存在的目录才采信。失败安静返回空。
func detectDeveloperDir(ctx context.Context) string {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := newSysCmd(cctx, "xcode-select", "-p").Output()
	if err != nil {
		return ""
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// applyEnvFix 启动期把关键开发者 env 注入本进程（仅 darwin——问题面是 launchd；linux systemd 由
// service.go 注 Environment=，Windows 服务 env 走注册表，机制不同不掺和）。
// 须在 applyPATHFix 之后、能力探测/起会话之前调用。
func applyEnvFix(ctx context.Context, log *zap.Logger) {
	if runtime.GOOS != "darwin" {
		return
	}
	keys := envWhitelistKeys()
	fill := fillMissingEnv(loginShellEnv(ctx, userLoginShell(), keys), keys, os.LookupEnv)
	var added []string
	for k, v := range fill {
		if err := os.Setenv(k, v); err == nil {
			added = append(added, k)
		}
	}
	// DEVELOPER_DIR 兜底：profile 没 export 时探 xcode-select 全局记录（simctl/xcodebuild 依赖活动工具链）。
	if _, exists := os.LookupEnv("DEVELOPER_DIR"); !exists {
		if dir := detectDeveloperDir(ctx); dir != "" {
			if err := os.Setenv("DEVELOPER_DIR", dir); err == nil {
				added = append(added, "DEVELOPER_DIR(xcode-select)")
			}
		}
	}
	if len(added) > 0 {
		log.Info("已增补进程 env（launchd 无登录 profile 下的开发者环境白名单）", zap.Strings("added", added))
	}
}
