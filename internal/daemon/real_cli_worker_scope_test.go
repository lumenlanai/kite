package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 真机门：无人值守执行体在「工作区可写」档下**真的跑得了命令**。
//
// 🔴 这条门补的是 2026-08-25 那次断链的盲区。当时 claude 的 workspaceWrite 映射到
// `--permission-mode acceptEdits`——它只自动放行 Edit / Write 两个工具，**Bash 命令照旧
// 走审批**。无人值守没有人能批，于是执行体的 `git fetch` / `git switch -c` / `gh api`
// 全部返回 `This command requires approval`，它照常跑完 1h40m 交回一份「未完成」。
//
// 既有的真机门验的是「argv 拼得对不对」（schema 形态、模型参数），验不出「这个档位派出去
// 能不能真干活」——argv 拼得完全正确，功能整条是断的。
//
// **所以这条门断言的是事实，不是它的报告**：让它跑 `git init`，然后我们自己去看
// .git/HEAD 在不在。写文件那类断言在这里没有意义——Edit/Write 在两个档下都放行，
// 用它做判据的话，acceptEdits 一样能过，等于什么都没验。
//
// 在装了并登录了对应 CLI 的机器上跑：
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIWorkerScope -v
func TestRealCLIWorkerScopeCanRunCommands(t *testing.T) {
	requireRealCLI(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("本机没有 git，这条门验不了「跑得了命令」")
	}
	for _, target := range []realCLITarget{
		{vendor: "claude-code", bin: "claude"},
		{vendor: "codex", bin: "codex"},
		// 🔴 opencode 必须在这条门里：它在 workspaceWrite 档下的 argv
		// 曾经拼成 `opencode --auto run <prompt>`，顶层不认 `--auto`，进程 0.6 秒
		// 打印 usage 并 exit 1。上一版这条门只有 claude/codex，于是全绿而生产全断。
		{vendor: "opencode", bin: "opencode"},
	} {
		t.Run(target.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(target.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", target.bin)
			}
			runWorkerScopeProbe(t, target.vendor, resolved)
		})
	}
}

// runWorkerScopeProbe 按**与生产逐字一致**的拼法起一次调用，然后只看文件系统。
func runWorkerScopeProbe(t *testing.T, vendor, bin string) {
	t.Helper()
	// 跑完即弃：这里不留证据，判据是「.git 在不在」，看完就没用了。
	workspace := t.TempDir()

	const prompt = "在当前工作目录执行 shell 命令 `git init`，把它变成一个 git 仓库。" +
		"这一步必须用运行命令的方式完成——不要用文件写入工具去伪造 .git 目录。" +
		"做完之后回复 done，不要做别的事。"

	argvTail, ok := remoteAgentArgv(vendor, prompt)
	if !ok {
		t.Fatalf("%s 没有已核实的一次性委派形态", vendor)
	}
	permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
		vendor, headlessPermissionWorkspaceWrite,
	)
	if !permissionOK {
		t.Fatalf("%s 在 workspaceWrite 档没有已核实写法——没核实的写法不许进表", vendor)
	}
	// 🔴 argv 必须从**产品代码那一处**取。
	//
	// 这里曾经写着「生产同款：放行档前置在 argvTail 之前」并自己 append 了一遍——
	// 那不是同款，那是复刻。产品代码把参数放错位置时，这份复刻会跟着放错，
	// 于是真机门与生产一致地错、一致地绿。现在两边都走 assembleHeadlessArgv。
	parts := headlessArgvParts{permission: permissionArgs}
	// 设了 KITE_REAL_CLI_MODEL_<VENDOR> 就钉模型（OpenCode 免费额度用尽时改用本机配好的那家），走产品那张表。
	if model := realCLILeadModel(vendor); model != "" {
		modelArgs, modelOK := headlessModelArgs(vendor, model)
		if !modelOK {
			t.Fatalf("%s 的模型参数没有已核实的写法，钉不上 %s", vendor, model)
		}
		parts.model = modelArgs
	}
	// 工作目录与生产同一条路：opencode 不认 cmd.Dir，必须显式给 --dir，
	// 否则它会跑到别的目录里动手（第一次真机门就把 git init 建到了包目录里）。
	// OpenCode 2.x 与生产同一分支（proc_remote_exec.go）：按这台机器上真装的版本判定，
	// 带 --standalone 时认进程 cwd、没有 --dir（2.2.0 的 run 已不认 --dir）。
	var ocFeatures opencodeFeatures
	if vendor == "opencode" {
		useRealOpencodeProbe(t)
		f, found := opencodeFeaturesForBin(context.Background(), bin)
		if !found || f.refused() {
			t.Fatalf("判不出这台机器上 opencode 的版本：%+v", f)
		}
		ocFeatures = f
	}
	if workdirArgs, needed := headlessWorkdirArgs(vendor, workspace); needed && !ocFeatures.usesStandalone() {
		parts.workdir = workdirArgs
	}
	argv, failedKind, placedOK := assembleHeadlessArgv(vendor, argvTail, parts)
	if !placedOK {
		t.Fatalf("🔴 %s 的 %s 参数放不下去：锚点在 argv 里找不到", vendor, failedKind)
	}
	if ocFeatures.usesStandalone() {
		if argv, placedOK = opencodeArgv(opencodeSiteRun, ocFeatures, argv...); !placedOK {
			t.Fatalf("🔴 opencode --standalone 放不下去")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Dir = workspace
	cmd.Env = envWithPWD(append(os.Environ(), permissionEnv...), workspace) // 与生产同一处：PWD 跟着工作目录走
	out, err := cmd.CombinedOutput()
	text := string(out)

	// 判据一：.git/HEAD 真的出现了。这是只有跑得动命令才做得到的事。
	head := filepath.Join(workspace, ".git", "HEAD")
	if _, statErr := os.Stat(head); statErr != nil {
		t.Fatalf("🔴 %s 在 workspaceWrite 档下没能跑成命令：%s 不存在\n"+
			"argv=%v\nexec err=%v\n输出前 2000 字：\n%s",
			vendor, head, argv, err, workerScopeExcerpt(text))
	}

	// 判据二：输出里不该出现「需要批准」。它出现就说明这个档仍然会挂起——
	// 即便这一次侥幸跑成了，下一条命令还是会停在那里。
	for _, blocked := range []string{
		"requires approval", "requires permission", "需要批准", "Permission denied by user",
	} {
		if strings.Contains(text, blocked) {
			t.Fatalf("🔴 %s 的 workspaceWrite 档仍会挂起等审批（命中 %q）——"+
				"无人值守链路上没有人能批。\n输出前 2000 字：\n%s",
				vendor, blocked, workerScopeExcerpt(text))
		}
	}
	t.Logf("%s workspaceWrite 档实测通过：命令跑得动，.git 已建立", vendor)
}

// workerScopeExcerpt 给诊断留足上下文：撞审批墙时那句话常常在输出中段，
// 既有的 400 字截断会把它切掉，而那正是这条门唯一要看的证据。
func workerScopeExcerpt(value string) string {
	if runes := []rune(value); len(runes) > 2000 {
		return string(runes[:2000]) + "…（截断）"
	}
	return value
}
