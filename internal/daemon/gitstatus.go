package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// ── 会话工作区 git 状态直采────────────────────────────────────────────
//
// 读侧红线：**固定 argv、零用户输入拼接、只读命令白名单**——本文件只跑两条 git 只读命令
// （status --porcelain=v2 --branch / log -1），workspace 由 relay 权威覆写后作 -C 参数传入
// （argv 数组传递、不经 shell，无注入面）；--no-optional-locks 保证连 optional index 刷新锁
// 都不落，对仓库零写副作用。写类动作（commit/push/PR）不落 daemon——经 web 预填指令注入
// 会话由 agent 在其原生审批流里执行（动作侧哲学：零新增 RCE 面）。
//
// 抗挂死（继承不变量）：git 子进程在 TCC 保护目录 / 死挂载仓上同样可无限阻塞——
// 每条子命令 exec.CommandContext 3s 超时；整个 handler 另有 5s 硬顶（guardedHandler）保响应
// 必回包；读循环侧 goroutine 分发（relaylink.go），零子进程/FS IO。

// gitStatusCmdTimeout 是单条 git 子命令的超时上界；gitStatusHardCap 是整个请求的硬顶
// （两条子命令 + 解析的总预算，超窗回诚实超时响应，协议无黑洞）。
const (
	gitStatusCmdTimeout = 3 * time.Second
	gitStatusHardCap    = 5 * time.Second
	// gitHeadReadTimeout 是超时兜底路直读 .git/HEAD 的预算（纯小文件读，比子命令严得多）。
	gitHeadReadTimeout = 500 * time.Millisecond
)

// errGitTimeout 是 git 子命令超时的用户可读错因（web 直显）：大仓 / 目录等待系统授权都可能命中。
const errGitTimeout = "git 状态获取超时：仓库过大或目录在等待系统授权（macOS 隐私与安全性）"

// gitRunner 抽象「在 workdir 下跑一条固定 argv 的 git 只读命令」，供单测注入可控输出 / 挂死。
// 返回 stdout；err 非 nil 时保留原始错误链（errors.Is 可判 exec.ErrNotFound / context 超时）。
type gitRunner func(ctx context.Context, workdir string, args ...string) (string, error)

// runGitCmd 是生产实现：经 newSysCmd（唯一 sanctioned 无窗口工厂）起 git 子进程。
// --no-optional-locks 置于 -C 之前（全局旗标）：status 连 optional index 刷新锁都不写，只读坐实。
func runGitCmd(ctx context.Context, workdir string, args ...string) (string, error) {
	argv := append([]string{"--no-optional-locks", "-C", workdir}, args...)
	cmd := newSysCmd(ctx, "git", argv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// stderr 是 git 的人读错因（"fatal: not a git repository …"），前置进错误文本；
		// %w 保留原始错误链——isNotGitRepo 读文本、exec.ErrNotFound / ctx 超时走 errors.Is。
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return stdout.String(), fmt.Errorf("%s: %w", msg, err)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

// gitStatusGuarded 是读循环外的安全入口：整体硬顶兜底，超窗回诚实超时响应（带 ReqID/SessionID
// 关联 + Workspace——relay 按 Workspace 做响应侧路径级收窄，空 Workspace 会被过滤掉）。
var gitStatusGuarded = guardedHandler(gitStatusHardCap, gitStatus, func(req wire.GitStatusRequest) wire.GitStatusResponse {
	return wire.GitStatusResponse{ReqID: req.ReqID, SessionID: req.SessionID, Workspace: req.Workspace, Error: errGitTimeout}
})

// gitStatus 采集 workspace 的 git 状态（生产入口：真 git 子进程）。
func gitStatus(req wire.GitStatusRequest) wire.GitStatusResponse {
	return gitStatusWith(req, runGitCmd)
}

// gitStatusWith 是可注入实现（单测注入 runner 模拟各类输出 / 挂死 / git 缺失）。
func gitStatusWith(req wire.GitStatusRequest, run gitRunner) wire.GitStatusResponse {
	resp := wire.GitStatusResponse{ReqID: req.ReqID, SessionID: req.SessionID, Workspace: req.Workspace}
	ws := strings.TrimSpace(req.Workspace)
	if ws == "" {
		resp.Error = "会话未登记工作区路径"
		return resp
	}
	// 防御性 ~ 展开（resolveDirPath：纯字符串操作零 FS IO）：会话 workspace 经 validateWorkspace
	// 起会话时已保证绝对路径，这里兜的是远古持久化数据 / 异构 relay 的非常态形态。
	if abs, ok := resolveDirPath(ws); ok {
		ws = abs
	}
	if req.WorkspacePolicy != nil {
		canonical, err := canonicalWorkspaceWithinPolicy(ws, req.WorkspacePolicy)
		if err != nil {
			resp.Error = "工作区未获 relay 授权"
			return resp
		}
		ws = canonical
		resp.Workspace = canonical
	}

	// 三条命令相互独立，**并行**跑（各自 3s 预算）：串行最坏 ~9s 会撞 5s 整体硬顶，把已
	// 成功的 status 结果一并丢弃成假超时；并行最坏 ~3s，稳落硬顶内。
	logCtx, logCancel := context.WithTimeout(context.Background(), gitStatusCmdTimeout)
	defer logCancel()
	type logResult struct {
		out string
		err error
	}
	logCh := make(chan logResult, 1)
	go func() {
		out, err := run(logCtx, ws, "log", "-1", "--format=%h %s")
		logCh <- logResult{out, err}
	}()

	// 本地分支列表：并行采、仅真仓才回带（供 web 分支选择器 +
	// 写侧 switch 白名单校验）。采失败/无分支 → 空，web 选择器诚实降级为只显当前分支。
	branchCtx, branchCancel := context.WithTimeout(context.Background(), gitStatusCmdTimeout)
	defer branchCancel()
	branchCh := make(chan []string, 1)
	go func() {
		bs, err := collectLocalBranches(branchCtx, ws, run)
		if err != nil {
			bs = nil
		}
		branchCh <- bs
	}()

	// 远端分支列表：与本地分支并行采。此前只采本地，
	// 远端分支从源头就没进过响应 → web 把远端已存在的分支误判为「新建分支」→ switch -c 从当前
	// HEAD 派生同名空壳分支（R4）。采失败 → nil，消费方诚实降级（不得据空判定「远端无该分支」）。
	remoteCtx, remoteCancel := context.WithTimeout(context.Background(), gitStatusCmdTimeout)
	defer remoteCancel()
	remoteCh := make(chan []string, 1)
	go func() {
		bs, err := collectRemoteBranches(remoteCtx, ws, run)
		if err != nil {
			bs = nil
		}
		remoteCh <- bs
	}()

	ctx, cancel := context.WithTimeout(context.Background(), gitStatusCmdTimeout)
	defer cancel()
	out, err := run(ctx, ws, "status", "--porcelain=v2", "--branch")
	if err != nil {
		switch {
		case isNotGitRepo(err):
			// 诚实态：不是 git 仓不是错误（web 显示「非 git 仓库」低调一行）。
			return resp
		case errors.Is(err, exec.ErrNotFound):
			resp.Error = "该机器未安装 git"
			return resp
		case ctx.Err() != nil:
			// 子命令超时（大仓 / TCC 待决）：兜底直读 .git/HEAD 拿分支名——诚实降级，
			// 显示分支 + 超时错因，不假装脏态/同步数准确。HEAD 读本身也可能挂在同一
			// 保护目录上，走 fsCall 短预算。
			resp.Error = errGitTimeout
			if branch, ok := readHeadBranch(ws); ok {
				resp.IsRepo = true
				resp.Branch = branch
			}
			return resp
		default:
			resp.Error = "git 状态获取失败：" + err.Error()
			return resp
		}
	}
	resp.IsRepo = true
	parsePorcelainV2(out, &resp)

	// 汇合最近提交（并行分支）：%h=短 SHA，%s=主题。空仓（无提交）报错 → 两字段留空，不算错误。
	if lr := <-logCh; lr.err == nil {
		line := firstLine(lr.out)
		if sha, subject, ok := strings.Cut(line, " "); ok {
			resp.LastCommitShortSHA = sha
			resp.LastCommitSubject = subject
		} else if line != "" {
			resp.LastCommitShortSHA = line // 主题为空的提交：只有短 SHA
		}
	}
	// 汇合本地分支列表（并行分支）：真仓才回带，空/采失败留 nil。
	resp.LocalBranches = <-branchCh
	// 汇合远端分支列表：同上，真仓才回带、采失败留 nil。
	resp.RemoteBranches = <-remoteCh
	return resp
}

// collectLocalBranches 采本地分支名列表（固定 argv `git branch --format=%(refname:short)` 只读、白名单）。
// 供读侧回带 web 选择器 + 写侧 switch 白名单校验（daemon 只切列表内已存在分支）。返回去空行分支名；
// err 保留供调用方诚实降级（读侧置 nil，写侧拒 switch）。分支名整体作 argv 参数、绝不进 shell。
func collectLocalBranches(ctx context.Context, ws string, run gitRunner) ([]string, error) {
	out, err := run(ctx, ws, "branch", "--format=%(refname:short)")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		if b := strings.TrimSpace(line); b != "" {
			branches = append(branches, b)
		}
	}
	// 返回前按自然序排序，避免按字典序把版本号中的数字段排错。
	sort.Slice(branches, func(i, j int) bool { return naturalLess(branches[i], branches[j]) })
	return branches, nil
}

// collectRemoteBranches 采远端分支名列表（固定 argv `git branch -r --format=%(refname:short)` 只读、白名单）。
// 返回形如 `origin/main`、`origin/release/v0.6.3`，供读侧回带 web 选择器 + 写侧 switch --track 白名单校验。
//
// 剔除三类条目：
//   - `origin/HEAD`（符号引用、指向默认分支，不是可切分支——切它会 detached）；
//   - `origin/HEAD -> origin/main` 形式的箭头行（个别 git 版本/配置下 -r 会带出，含空格必非合法分支名）；
//   - **`-` 起头的 ref**（防御纵深，同 gitexec.go switch 分支名一票否决）。远端名可以 `-` 起头
//     ——`git remote add -- -evil <url>` 实测成功，`branch -r` 遂吐出 `-evil/foo`；该 ref 一旦作为
//     `git switch --track <ref>` 的位置参数就会被当选项串解析。此处在**源头**剔掉，让下游
//     （resolveRemoteTrackingRef → switch --track argv）恒不可能拿到 option-parseable 的 ref。
//     代价：`-` 起头远端下的分支不被提供（诚实降级），此类远端名本就是病态构造。
//
// err 保留供调用方诚实降级（读侧置 nil）。分支名整体作 argv 参数、绝不进 shell。
func collectRemoteBranches(ctx context.Context, ws string, run gitRunner) ([]string, error) {
	out, err := run(ctx, ws, "branch", "-r", "--format=%(refname:short)")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, line := range strings.Split(out, "\n") {
		b := strings.TrimSpace(line)
		if b == "" || strings.HasPrefix(b, "-") || isRemoteHEADRef(b) {
			continue
		}
		branches = append(branches, b)
	}
	// 远端分支与本地分支使用同一自然排序。
	sort.Slice(branches, func(i, j int) bool { return naturalLess(branches[i], branches[j]) })
	return branches, nil
}

// isRemoteHEADRef 判断远端 ref 是否为 HEAD 符号引用（`origin/HEAD` 或 `origin/HEAD -> origin/main`）。
// 只认**恰好两段**且末段为 HEAD 的形式，兼容任意 remote 名（origin / upstream / fork…）。
//
// 为何不按「末段 == HEAD」宽判：`origin/feature/HEAD` 是合法可切分支（三段），宽判会把它误剔。
// 符号引用恒为 `<remote>/HEAD` 两段式，故按段数精确匹配。带箭头的行含空格、必非合法分支名，一并剔除。
func isRemoteHEADRef(ref string) bool {
	if strings.ContainsAny(ref, " \t") {
		return true
	}
	remote, rest, ok := strings.Cut(ref, "/")
	if !ok {
		return ref == "HEAD"
	}
	return remote != "" && rest == "HEAD"
}

// isNotGitRepo 识别「workspace 不是 git 仓库」的 git 报错（fatal: not a git repository …）。
func isNotGitRepo(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "not a git repository")
}

// readHeadBranch 直读 {ws}/.git/HEAD 解析当前分支（超时兜底路）。仅认 "ref: refs/heads/<branch>"
// 符号引用；detached（裸 SHA）/ worktree（.git 是文件）诚实放弃——兜底路不追求全覆盖。
func readHeadBranch(ws string) (string, bool) {
	head, err := fsCall(gitHeadReadTimeout, func() ([]byte, error) {
		return os.ReadFile(filepath.Join(ws, ".git", "HEAD"))
	})
	if err != nil {
		return "", false
	}
	if branch, ok := strings.CutPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/"); ok && branch != "" {
		return branch, true
	}
	return "", false
}

// parsePorcelainV2 解析 `git status --porcelain=v2 --branch` 输出，填分支/同步/三类脏计数。
// 行型（git-status(1) Porcelain Format Version 2）：
//
//	# branch.head <name>            当前分支；detached 时字面 "(detached)"
//	# branch.oid <sha|(initial)>
//	# branch.ab +<ahead> -<behind>  仅设了 upstream 才出现
//	1 <XY> ...                      普通变更；X=staged 位，Y=unstaged 位（'.' 为无）
//	2 <XY> ...                      重命名/复制，同上
//	u ...                           未合并冲突（计入 unstaged——待用户处理的工作区态）
//	? <path>                        未跟踪
//	! <path>                        被忽略（不计数）
func parsePorcelainV2(out string, resp *wire.GitStatusResponse) {
	var branchOID string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			head := strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			if head == "(detached)" {
				resp.Detached = true
			} else {
				resp.Branch = head
			}
		case strings.HasPrefix(line, "# branch.oid "):
			branchOID = strings.TrimSpace(strings.TrimPrefix(line, "# branch.oid "))
		case strings.HasPrefix(line, "# branch.ab "):
			resp.HasUpstream = true
			for _, tok := range strings.Fields(strings.TrimPrefix(line, "# branch.ab ")) {
				if len(tok) < 2 {
					continue
				}
				n, err := strconv.Atoi(tok[1:])
				if err != nil {
					continue
				}
				switch tok[0] {
				case '+':
					resp.Ahead = n
				case '-':
					resp.Behind = n
				}
			}
		case strings.HasPrefix(line, "1 ") || strings.HasPrefix(line, "2 "):
			if len(line) >= 4 {
				if line[2] != '.' {
					resp.Staged++
				}
				if line[3] != '.' {
					resp.Unstaged++
				}
			}
		case strings.HasPrefix(line, "u "):
			resp.Unstaged++
		case strings.HasPrefix(line, "? "):
			resp.Untracked++
		}
	}
	// detached：分支名缺位，用 HEAD 短 SHA 顶上（web 显「游离 HEAD @ abc1234」）。(initial)=空仓不带。
	if resp.Detached && resp.Branch == "" && branchOID != "" && branchOID != "(initial)" {
		if len(branchOID) > 7 {
			branchOID = branchOID[:7]
		}
		resp.Branch = branchOID
	}
}
