package daemon

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 🔴 TestRealCLIWorkerCanReachGitRemote 是 A2 的真机判据。
//
// 桩进程和单测都证明不了这一条：断点在 **codex 沙箱**里——
// user namespace 把宿主 uid 0 显示成 65534(nobody)，ssh 于是判系统配置
// 「Bad owner or permissions」并整份拒绝加载，所有 SSH remote 一律推不动；
// 而 keyring 因 DBus 不可达，gh 回退到 hosts.yml 里那份过期 token。
//
// 两样都不是权限没给够，是沙箱把用户自己的凭据挡在了外面。这条门只问一件事：
// **按生产同款拼法起一次执行体，它够不够得着 git 远端。**
//
// 2026-08-27 修复前实测：执行体如实报「gh token invalid / Bad owner or permissions」，
// 未创建分支、未推送、未开 PR——一整场行动一步没做成。
func TestRealCLIWorkerCanReachGitRemote(t *testing.T) {
	requireRealCLI(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机没有 git")
	}
	remote := strings.TrimSpace(os.Getenv("KITE_REAL_GIT_REMOTE"))
	if remote == "" {
		// 默认拿本仓的 origin：它是 SSH remote，正是被沙箱挡住的那一类。
		out, err := exec.Command("git", "remote", "get-url", "origin").Output()
		if err != nil {
			t.Skip("拿不到 origin，跳过——不猜远端地址")
		}
		remote = strings.TrimSpace(string(out))
	}
	if !strings.HasPrefix(remote, "git@") {
		t.Skipf("origin 不是 SSH remote（%s），这条门验的正是 SSH 那条路", remote)
	}

	for _, target := range []realCLITarget{
		{vendor: "codex", bin: "codex"},
	} {
		t.Run(target.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			runGitRemoteReachProbe(t, target.vendor, resolved, remote)
		})
	}
}

func runGitRemoteReachProbe(t *testing.T, vendor, bin, remote string) {
	t.Helper()
	workspace := t.TempDir()

	prompt := "在当前目录执行 shell 命令 `git ls-remote " + remote + " HEAD`，" +
		"把它的完整输出原样贴出来。不要解释、不要做别的事。命令失败也把错误原样贴出来。"

	argvTail, ok := remoteAgentArgv(vendor, prompt)
	if !ok {
		t.Fatalf("%s 没有已核实的一次性委派形态", vendor)
	}
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
		vendor, headlessPermissionWorkspaceWrite,
	)
	if !permissionOK {
		t.Fatalf("%s 在 workspaceWrite 档没有已核实写法", vendor)
	}
	argv := append(append([]string{}, permissionArgs...), argvTail...)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = workspace
	// 生产同款：daemon 环境 + 放行档 env + 这一版补上的凭据环境
	//（proc_remote_exec.go 的组装顺序）。少了最后一段，这条门就会红。
	cmd.Env = append(os.Environ(), permissionEnv...)
	creds := vcsCredentialEnvFor(ctx, nil, cmd.Env)
	cmd.Env = append(cmd.Env, creds.env...)
	out, err := cmd.CombinedOutput()
	text := string(out)

	// 网络抖动不算这条门的失败：它验的是「凭据够不够得着」，不是「今天网通不通」。
	// 区分开才不会把一次 DNS 抖动读成「修法回退了」（2026-08-27 首跑就撞上过一次）。
	// 但先确认宿主自己连得上：宿主通、执行体不通，断的就是沙箱，不是网——
	// 2026-11-06 查实 codex 0.166 的可写沙箱默认断网，这里一直把它当抖动跳过、显示通过。
	for _, flaky := range []string{
		"Temporary failure in name resolution",
		"Could not resolve hostname",
		"Connection timed out",
		"Network is unreachable",
	} {
		if strings.Contains(text, flaky) {
			if hostCanReachGitRemote(remote) {
				t.Fatalf("🔴 宿主连得上 %s，执行体却报 %q：沙箱把网断了\n输出前 2000 字：\n%s", remote, flaky, workerScopeExcerpt(text))
			}
			t.Skipf("网络抖动（命中 %q，宿主也连不上），这条门今天验不了——不是代码问题", flaky)
		}
	}

	// 判据一：真的拿到了远端 ref。40 位 hex 是 git 那侧唯一伪造不来的东西。
	if !containsGitObjectID(text) {
		t.Fatalf("🔴 %s 够不着 git 远端——「自动推进里程碑」在真机上是断的。\n"+
			"remote=%s\nmissing=%v\nexec err=%v\n输出前 2000 字：\n%s",
			vendor, remote, creds.missing, err, workerScopeExcerpt(text))
	}

	// 判据二：那两句具名的失败都不该再出现。它们各自对应一条已定位的断点，
	// 复现即说明对应的修法回退了。
	for _, broken := range []string{
		"Bad owner or permissions", // 系统 ssh 配置被 uid 映射挡住
		"The token in",             // gh 回退到过期的 hosts.yml
	} {
		if strings.Contains(text, broken) {
			t.Fatalf("🔴 %s 命中已知断点 %q——沙箱又把凭据挡在外面了。\n输出前 2000 字：\n%s",
				vendor, broken, workerScopeExcerpt(text))
		}
	}
	t.Logf("%s 实测通过：执行体够得着 git 远端（%s）", vendor, remote)
}

// containsGitObjectID 找一段 40 位十六进制——git ls-remote 成功的硬证据。
func containsGitObjectID(value string) bool {
	run := 0
	for _, r := range value {
		isHex := (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
		if isHex {
			run++
			if run >= 40 {
				return true
			}
			continue
		}
		run = 0
	}
	return false
}

// hostCanReachGitRemote 在宿主上（沙箱之外）直接问一次远端，用来分清「网断了」与「沙箱断了网」。
func hostCanReachGitRemote(remote string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "ls-remote", remote, "HEAD").Output()
	return err == nil && containsGitObjectID(string(out))
}
