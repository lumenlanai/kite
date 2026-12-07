package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.uber.org/zap"
)

// vcs_credentials.go —— 让无人值守执行体**真的推得动分支**。
//
// 非交互执行所用的 Git 环境与宿主环境可能不同：
// 执行体在 codex 沙箱里干活时，有两样东西是「看着有、实际用不了」的，
// 而两样都不是权限没给够，是沙箱的副作用把用户自己的凭据挡在了外面。
//
//	① **系统 ssh 配置**：沙箱走 user namespace，宿主的 uid 0(root) 在里面显示成 65534(nobody)。
//	   ssh 客户端检查配置文件属主时只认 root 或调用者本人，看到 nobody 就**整份配置拒绝加载**：
//	       Bad owner or permissions on /etc/ssh/ssh_config.d/20-systemd-ssh-proxy.conf
//	   于是所有 SSH remote 一律推不动——密钥好好的，被挡住的是配置。
//	   `ssh -F <file>` 会让系统级配置被忽略（man ssh: "the system-wide configuration file
//	   will be ignored"），正是这条的出口。实测：加上 -F 之后 git ls-remote 立刻拿到远端 ref。
//
//	② **gh 的登录态**：token 存在 keyring 里，沙箱内 DBus 不可达，gh 于是回退到 hosts.yml
//	   里那份早就过期的 token，报「token invalid」。把 keyring 里的真 token 以 GH_TOKEN
//	   传进去即可（实测注入后 `gh api user` 正常）。
//
// 两件都**不改沙箱、不放宽权限**：沙箱该拦的照拦，只是别把用户自己的凭据一起拦在外面。
//
// 为什么这条非修不可：`wire.ActionScopeVCSPush` 的定义里写着「把它禁掉的代价是
// **自动推进里程碑**这件事从此做不成——那不是安全，是产品失效」。scope 层放行了，
// 沙箱层做不到，等于那条设计意图从来没生效过。2026-08-26 那场行动之所以推成功，
// 只是因为 hosts.yml 里的 token 当时还没过期——**能力一直寄生在一个会过期的东西上**。

const (
	// ghTokenProbeTimeout 取 keyring 里的 token 有多久的耐心。
	// 它挂在起调用的关键路径上，keyring 已解锁时是毫秒级；卡住多半是 keyring 锁着或没装 gh，
	// 那两种情况等下去也没有结果。
	ghTokenProbeTimeout = 4 * time.Second

	// vcsGitHubTokenUnappliedCode 是「这台机器上没能取到 GitHub 登录态」的稳定码。
	// 它随工单回到 relay，界面据码说话——relay 只回码不回文案（红线）。
	vcsGitHubTokenUnappliedCode = "githubToken"
)

// vcsCredentialResult 报告这次给执行体补了什么、还缺什么。
// missing 里的每一项都会如实往上报（[红线：做不到就如实说，绝不静默丢]）。
type vcsCredentialResult struct {
	env     []string
	missing []string
}

// vcsCredentialEnvFor 算出要补给执行体的凭据环境。
//
// 两条都**不覆盖调用方已经显式给出的值**：用户/relay 自己设了就听他们的，
// 这里只补「本该能用却被沙箱挡住」的那部分。
func vcsCredentialEnvFor(ctx context.Context, l *zap.Logger, base []string) vcsCredentialResult {
	out := vcsCredentialResult{}
	existing := envKeySet(base)

	// ① ssh：只在 Linux 补。uid 映射这件事是 Linux user namespace 特有的；
	// 在别的平台强行加 -F 反而会把用户的系统级 ssh 配置（企业代理、跳板机）弄丢。
	if runtime.GOOS == "linux" && !existing["GIT_SSH_COMMAND"] {
		out.env = append(out.env, "GIT_SSH_COMMAND="+sandboxSafeSSHCommand())
	}

	// ② gh：keyring 里有真 token 就传进去。取不到不算错——这台机器可能压根没装 gh、
	// 没登录，或者 keyring 还锁着。那几种都不该让整件活失败，但要说出来。
	if !existing["GH_TOKEN"] && !existing["GITHUB_TOKEN"] {
		token, err := readGitHubTokenFromKeyring(ctx)
		switch {
		case err != nil:
			out.missing = append(out.missing, vcsGitHubTokenUnappliedCode)
			if l != nil {
				// 只记原因，绝不记 token 本身。
				l.Info("daemon: 没能从本机取到 GitHub 登录态，执行体将没有 gh 凭据",
					zap.String("reason", err.Error()))
			}
		case token != "":
			out.env = append(out.env, "GH_TOKEN="+token)
		}
	}
	return out
}

// sandboxSafeSSHCommand 组一条**绕开系统级 ssh 配置**的 ssh 命令。
//
// 有用户自己的 ~/.ssh/config 就用它（Host 别名、IdentityFile、跳板机都在里面，不能丢）；
// 没有就用 /dev/null——重点从来不是"用哪份配置"，而是"只要显式给了 -F，
// 系统那份就不再被读"，而恰恰是系统那份在沙箱里会因属主看起来是 nobody 而整份被拒。
func sandboxSafeSSHCommand() string {
	confPath := "/dev/null"
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidate := filepath.Join(home, ".ssh", "config")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			confPath = candidate
		}
	}
	// BatchMode：无人值守链路上没人能回答口令提示，卡住比失败更糟。
	return "ssh -F " + confPath + " -o BatchMode=yes"
}

// readGitHubTokenFromKeyring 走 `gh auth token` 取当前登录态。
//
// 为什么不自己读 keyring：gh 在各平台的存储后端不一样（keyring / conf 文件 / Windows 凭据管理器），
// 它自己最清楚该从哪读。daemon 这一侧只要"当前有效的那个 token"，不关心它躺在哪。
func readGitHubTokenFromKeyring(ctx context.Context) (string, error) {
	bin, err := exec.LookPath("gh")
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, ghTokenProbeTimeout)
	defer cancel()
	cmd := newSysCmd(ctx, bin, "auth", "token")
	// 用 daemon 自己的环境：keyring 要靠 DBUS_SESSION_BUS_ADDRESS / XDG_RUNTIME_DIR 才打得开，
	// 而 daemon 是 user service，这两个它本来就有。
	cmd.Env = os.Environ()
	outBytes, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(outBytes)), nil
}

// envKeySet 把 KEY=VALUE 列表折成一个键集合，用来判断"调用方是不是已经给过了"。
func envKeySet(env []string) map[string]bool {
	out := make(map[string]bool, len(env))
	for _, entry := range env {
		if key, _, ok := strings.Cut(entry, "="); ok && key != "" {
			out[strings.ToUpper(key)] = true
		}
	}
	return out
}
