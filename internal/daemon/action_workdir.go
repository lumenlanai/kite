package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// 受控工作流行动的工作目录（契约见 internal/wire/action_workdir.go）。
//
// 这台机器上的每一步都走固定 argv：relay 只说「做哪一步」，路径由这里按 repo + 行动号自己算，
// 模型与 relay 都指定不了任意路径或任意 git 参数。唯一的「任意命令」是计划里的验收命令，
// 只在这场行动的 worktree 里跑，且与执行体本来就能跑的命令同一个信任级别。

const (
	actionKiteDir         = ".kite"
	actionWorktreesSubdir = "worktrees"
	actionCacheSubdir     = "cache/action"
	actionExcludeLine     = ".kite/"
)

// actionWorkdirGit 是**真正跑 git / gh 的那一处**。测试替换它时验的仍是这里拼出来的 argv 与判断。
var actionWorkdirRun = func(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := newSysCmd(ctx, name, args...)
	cmd.Dir = dir
	// 🔴 鉴权不上要**立刻失败**，不能挂在一个没人会回答的提示上（与 clone 同一条纪律）。
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=", "GCM_INTERACTIVE=never",
		"GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "NO_COLOR=1",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// actionWorkdirHasGH 报告这台机器上有没有能用的 gh。只看「装了」，登录与否由开 PR 那一下如实回答。
var actionWorkdirHasGH = func() bool {
	_, err := exec.LookPath("gh")
	return err == nil
}

type actionWorkdirPaths struct {
	repo        string
	commonDir   string
	worktree    string
	actionDir   string
	integration string
}

type actionWorkdirError struct {
	code    string
	message string
}

func (e *actionWorkdirError) Error() string { return e.code + ": " + e.message }

func workdirErr(code, message string) error {
	return &actionWorkdirError{code: code, message: message}
}

// runActionWorkdir 执行一步，回结果或稳定失败码。
func runActionWorkdir(req wire.ActionWorkdirRequest) wire.ActionWorkdirResponse {
	response := wire.ActionWorkdirResponse{ReqID: req.ReqID, Op: req.Op}
	if err := wire.ValidateActionWorkdirRequest(req); err != nil {
		response.ErrorCode, response.Message = wire.ActionWorkdirErrInvalid, err.Error()
		return response
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(wire.ActionWorkdirServeSeconds(req))*time.Second)
	defer cancel()
	paths, err := resolveActionWorkdirPaths(ctx, req)
	if err == nil {
		switch req.Op {
		case wire.ActionWorkdirPrepare:
			err = actionWorkdirPrepare(ctx, paths, &response)
		case wire.ActionWorkdirWrite:
			err = actionWorkdirWrite(paths, req, &response)
		case wire.ActionWorkdirTaskBegin:
			err = actionWorkdirTaskBegin(ctx, paths, req, &response)
		case wire.ActionWorkdirVerify:
			err = actionWorkdirVerify(ctx, paths, req, &response)
		case wire.ActionWorkdirCommit:
			err = actionWorkdirCommit(ctx, paths, req, &response)
		case wire.ActionWorkdirPublish:
			err = actionWorkdirPublish(ctx, paths, req, &response)
		case wire.ActionWorkdirFinalize:
			err = actionWorkdirFinalize(ctx, paths, req, &response)
		case wire.ActionWorkdirCleanup:
			err = actionWorkdirCleanup(ctx, paths, &response)
		}
	}
	if err != nil {
		var typed *actionWorkdirError
		switch {
		case errors.As(err, &typed):
			response.ErrorCode, response.Message = typed.code, typed.message
		case ctx.Err() != nil:
			response.ErrorCode, response.Message = wire.ActionWorkdirErrTimeout, "这一步超过了时间上限"
		default:
			response.ErrorCode, response.Message = wire.ActionWorkdirErrGitFailed, err.Error()
		}
		if ctx.Err() != nil && response.ErrorCode == wire.ActionWorkdirErrGitFailed {
			response.ErrorCode = wire.ActionWorkdirErrTimeout
		}
	}
	return response
}

// resolveActionWorkdirPaths 规范化仓库并算出这场行动的全部路径。
//
// 🔴 先确认所选目录**自己**是一个仓（有 .git 目录或文件）：`git -C` 会向上找到父仓，
// 一个坐在别的仓里的普通目录会被当成那个父仓，活就跑进了别人的代码里。
func resolveActionWorkdirPaths(ctx context.Context, req wire.ActionWorkdirRequest) (actionWorkdirPaths, error) {
	repo, err := canonicalWorkspaceForCommand(req.Repo, req.WorkspacePolicy)
	if err != nil {
		return actionWorkdirPaths{}, workdirErr(wire.ActionWorkdirErrRepoRejected, err.Error())
	}
	if _, statErr := os.Stat(filepath.Join(repo, ".git")); statErr != nil {
		return actionWorkdirPaths{}, workdirErr(wire.ActionWorkdirErrNotGit, "所选目录不是 git 仓库的根")
	}
	common, err := actionWorkdirRun(ctx, repo, "git", "rev-parse", "--git-common-dir")
	if err != nil {
		return actionWorkdirPaths{}, workdirErr(wire.ActionWorkdirErrNotGit, lastLine(common, "读不出 git 目录"))
	}
	commonDir := strings.TrimSpace(common)
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repo, commonDir)
	}
	return actionWorkdirPaths{
		repo:        repo,
		commonDir:   filepath.Clean(commonDir),
		worktree:    filepath.Join(repo, actionKiteDir, actionWorktreesSubdir, req.RunID),
		actionDir:   filepath.Join(repo, actionKiteDir, filepath.FromSlash(actionCacheSubdir), req.RunID),
		integration: wire.ActionIntegrationBranch(req.RunID),
	}, nil
}

func actionWorkdirPrepare(ctx context.Context, p actionWorkdirPaths, response *wire.ActionWorkdirResponse) error {
	if err := os.MkdirAll(filepath.Join(p.actionDir, "tasks"), 0o755); err != nil {
		return workdirErr(wire.ActionWorkdirErrRepoRejected, "建不出会话目录")
	}
	if err := ensureActionExclude(p.commonDir); err != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, "写不进本地排除规则")
	}
	response.ActionDir = p.actionDir
	response.IntegrationBranch = p.integration
	if originURL, err := actionWorkdirRun(ctx, p.repo, "git", "remote", "get-url", "origin"); err == nil &&
		strings.TrimSpace(originURL) != "" {
		response.HasOrigin = true
	}
	if worktreePresent(p.worktree) {
		// 续跑：worktree 本来就在。基线信息 relay 第一次就记下了，这里只回当前事实。
		response.AlreadyPrepared = true
		response.Worktree = p.worktree
		return nil
	}
	if branch, err := actionWorkdirRun(ctx, p.repo, "git", "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		response.BaseBranch = strings.TrimSpace(branch)
	}
	base, err := actionWorkdirRun(ctx, p.repo, "git", "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || strings.TrimSpace(base) == "" {
		return workdirErr(wire.ActionWorkdirErrNoCommit, "仓库还没有任何提交")
	}
	response.BaseCommit = strings.TrimSpace(base)
	if err := os.MkdirAll(filepath.Dir(p.worktree), 0o755); err != nil {
		return workdirErr(wire.ActionWorkdirErrRepoRejected, "建不出 worktree 目录")
	}
	// 分支已在（上一次 prepare 建了分支、worktree 后来被删）就接上它，不重新切——切了会丢掉已合进来的任务。
	if _, err := actionWorkdirRun(ctx, p.repo, "git", "rev-parse", "--verify", "--quiet",
		"refs/heads/"+p.integration); err == nil {
		if out, addErr := actionWorkdirRun(ctx, p.repo, "git", "worktree", "add", "--", p.worktree, p.integration); addErr != nil {
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "建 worktree 失败"))
		}
	} else if out, addErr := actionWorkdirRun(ctx, p.repo, "git", "worktree", "add", "-b", p.integration,
		"--", p.worktree, response.BaseCommit); addErr != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "建 worktree 失败"))
	}
	response.Worktree = p.worktree
	if response.HasOrigin {
		if _, err := actionWorkdirRun(ctx, p.worktree, "git", "push", "--set-upstream", "origin", p.integration); err != nil {
			response.Note = wire.ActionWorkdirPushFailed
		} else {
			response.Pushed = true
		}
	} else {
		response.Note = wire.ActionWorkdirPRSkippedNoOrigin
	}
	return nil
}

// ensureActionExclude 把 `.kite/` 写进本地排除规则（common dir 下的 info/exclude，不改仓库文件）。
func ensureActionExclude(commonDir string) error {
	path := filepath.Join(commonDir, "info", "exclude")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == actionExcludeLine || strings.TrimSpace(line) == "/"+actionExcludeLine {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content := string(existing)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += "# 云鸢会话的工作目录与任务书（本地排除，不进提交）\n" + actionExcludeLine + "\n"
	return os.WriteFile(path, []byte(content), 0o644)
}

func worktreePresent(worktree string) bool {
	_, err := os.Stat(filepath.Join(worktree, ".git"))
	return err == nil
}

func actionWorkdirWrite(p actionWorkdirPaths, req wire.ActionWorkdirRequest, response *wire.ActionWorkdirResponse) error {
	target := filepath.Join(p.actionDir, filepath.FromSlash(req.File))
	// 名字已由白名单收住，这里仍再确认一次落点在会话目录里（第二层）。
	if !canonicalPathContained(p.actionDir, target) {
		return workdirErr(wire.ActionWorkdirErrInvalid, "文件落点不在会话目录内")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return workdirErr(wire.ActionWorkdirErrRepoRejected, "建不出会话目录")
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(req.Content), 0o644); err != nil {
		return workdirErr(wire.ActionWorkdirErrRepoRejected, "写不进文件")
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return workdirErr(wire.ActionWorkdirErrRepoRejected, "写不进文件")
	}
	response.ActionDir = p.actionDir
	return nil
}

// actionWorkdirTaskBegin 把 worktree 复位到这个任务的起点（D10：每次执行前都复位，保证幂等）。
//
// `clean -fd` 不带 -x：被忽略的构建缓存（node_modules 之类）留着，只清执行体上一次留下的未跟踪文件。
func actionWorkdirTaskBegin(ctx context.Context, p actionWorkdirPaths, req wire.ActionWorkdirRequest,
	response *wire.ActionWorkdirResponse) error {
	if !worktreePresent(p.worktree) {
		return workdirErr(wire.ActionWorkdirErrNotPrepared, "这个会话的工作目录不在了")
	}
	steps := [][]string{{"reset", "--hard"}, {"clean", "-fd"}}
	branch := p.integration
	if req.PerTaskBranch {
		branch = wire.ActionTaskBranch(filepath.Base(p.worktree), req.TaskSeq)
		steps = append(steps, []string{"checkout", "-B", branch, p.integration})
	} else {
		steps = append(steps, []string{"checkout", p.integration})
	}
	for _, args := range steps {
		if out, err := actionWorkdirRun(ctx, p.worktree, "git", args...); err != nil {
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "复位工作目录失败"))
		}
	}
	head, err := actionWorkdirRun(ctx, p.worktree, "git", "rev-parse", "HEAD")
	if err != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(head, "读不出当前提交"))
	}
	response.Worktree = p.worktree
	response.Branch = branch
	response.StartCommit = strings.TrimSpace(head)
	return nil
}

// actionVerifyShell 是跑一条验收命令的那一处。测试替换它时验的是 actionWorkdirVerify 的判定。
var actionVerifyShell = func(ctx context.Context, dir, command string, timeout time.Duration) (string, int, bool) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = newSysCmd(runCtx, "cmd", "/C", command)
	} else {
		cmd = newSysCmd(runCtx, "/bin/sh", "-c", command)
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CI=1", "GIT_TERMINAL_PROMPT=0", "NO_COLOR=1")
	// 🔴 超时要整组收割：`go test` 之类会再拉起子进程，只杀 sh 的话它们带着管道继续活，
	// CombinedOutput 会一直等到它们自己退出——时限形同虚设。
	setProcGroup(cmd)
	cmd.Cancel = func() error {
		killProcGroup(cmd)
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	tail := &tailBuffer{limit: wire.ActionWorkdirOutputTailBytes}
	cmd.Stdout, cmd.Stderr = tail, tail
	err := cmd.Run()
	timedOut := runCtx.Err() == context.DeadlineExceeded
	exitCode := 0
	if err != nil {
		exitCode = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
			exitCode = exitErr.ExitCode()
		}
	}
	if timedOut && exitCode == 0 {
		exitCode = -1
	}
	return tail.String(), exitCode, timedOut
}

func actionWorkdirVerify(ctx context.Context, p actionWorkdirPaths, req wire.ActionWorkdirRequest,
	response *wire.ActionWorkdirResponse) error {
	if !worktreePresent(p.worktree) {
		return workdirErr(wire.ActionWorkdirErrNotPrepared, "这个会话的工作目录不在了")
	}
	per := req.CommandSeconds
	if per <= 0 {
		per = wire.ActionWorkdirDefaultCommandSeconds
	}
	// 每一条都跑：执行体下一次重试需要看到全部不过的地方，而不只是第一条。
	passed := true
	for _, command := range req.Commands {
		started := time.Now()
		output, exitCode, timedOut := actionVerifyShell(ctx, p.worktree, command, time.Duration(per)*time.Second)
		response.Results = append(response.Results, wire.ActionVerifyResult{
			Command: command, ExitCode: exitCode, TimedOut: timedOut,
			DurationMs: time.Since(started).Milliseconds(), OutputTail: output,
		})
		if exitCode != 0 || timedOut {
			passed = false
		}
		if ctx.Err() != nil {
			passed = false
			break
		}
	}
	response.Passed = passed
	response.Worktree = p.worktree
	return nil
}

// actionWorkdirCommit 把这个任务的改动提交下来。执行体不提交（D5）：worktree 的 .git 在主仓里，
// 沙箱档常写不进去；更要紧的是这一步必须确定性。没有改动不算失败，如实回 NoChanges。
func actionWorkdirCommit(ctx context.Context, p actionWorkdirPaths, req wire.ActionWorkdirRequest,
	response *wire.ActionWorkdirResponse) error {
	if !worktreePresent(p.worktree) {
		return workdirErr(wire.ActionWorkdirErrNotPrepared, "这个会话的工作目录不在了")
	}
	if out, err := actionWorkdirRun(ctx, p.worktree, "git", "add", "-A"); err != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "暂存改动失败"))
	}
	names, err := actionWorkdirRun(ctx, p.worktree, "git", "diff", "--cached", "--name-only")
	if err != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(names, "读不出改动"))
	}
	changed := 0
	for _, line := range strings.Split(names, "\n") {
		if strings.TrimSpace(line) != "" {
			changed++
		}
	}
	if changed == 0 {
		response.NoChanges = true
	} else {
		message := strings.TrimSpace(req.CommitMessage)
		if message == "" {
			message = fmt.Sprintf("task %02d", req.TaskSeq)
		}
		args := []string{"commit", "--no-verify", "-m", message}
		// 这台机器没配 git 身份时用一个说得清来历的身份，而不是让提交失败。
		if email, _ := actionWorkdirRun(ctx, p.worktree, "git", "config", "user.email"); strings.TrimSpace(email) == "" {
			args = append([]string{"-c", "user.name=Kite Action", "-c", "user.email=kite-action@localhost"}, args...)
		}
		if out, err := actionWorkdirRun(ctx, p.worktree, "git", args...); err != nil {
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "提交失败"))
		}
	}
	head, err := actionWorkdirRun(ctx, p.worktree, "git", "rev-parse", "HEAD")
	if err != nil {
		return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(head, "读不出当前提交"))
	}
	response.Commit = strings.TrimSpace(head)
	response.ChangedFiles = changed
	return nil
}

// actionWorkdirPublish 把一个做完的任务送出去：
//
//	per-task：推任务分支 → 开 PR（base = 集成分支）→ 本地 merge --no-ff 进集成分支 → 推集成分支
//	          （GitHub 看到集成分支已含那些提交，会把 PR 标成已合并）；
//	否则：    任务直接提交在集成分支上，只需推送。
//
// 没有 origin / gh 时照常把任务合进本地集成分支，Note 说清跳过了什么。可重放：重跑时
// 已存在的 PR 直接取回地址，已合并的分支 merge 是空操作。
func actionWorkdirPublish(ctx context.Context, p actionWorkdirPaths, req wire.ActionWorkdirRequest,
	response *wire.ActionWorkdirResponse) error {
	if !worktreePresent(p.worktree) {
		return workdirErr(wire.ActionWorkdirErrNotPrepared, "这个会话的工作目录不在了")
	}
	hasOrigin := false
	if url, err := actionWorkdirRun(ctx, p.repo, "git", "remote", "get-url", "origin"); err == nil && strings.TrimSpace(url) != "" {
		hasOrigin = true
	}
	if req.PerTaskBranch {
		taskBranch := wire.ActionTaskBranch(filepath.Base(p.worktree), req.TaskSeq)
		if hasOrigin && req.OpenPR {
			if _, err := actionWorkdirRun(ctx, p.worktree, "git", "push", "--force-with-lease", "--set-upstream",
				"origin", taskBranch); err != nil {
				response.Note = wire.ActionWorkdirPushFailed
			} else if url, note := openOrFindPR(ctx, p.worktree, p.integration, taskBranch, req.PRTitle, req.PRBody); url != "" {
				response.PRURL = url
			} else {
				response.Note = note
			}
		}
		if out, err := actionWorkdirRun(ctx, p.worktree, "git", "checkout", p.integration); err != nil {
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "切回集成分支失败"))
		}
		mergeArgs := []string{"merge", "--no-ff", "--no-edit", "-m",
			fmt.Sprintf("Merge task %02d: %s", req.TaskSeq, strings.TrimSpace(req.PRTitle)), taskBranch}
		if email, _ := actionWorkdirRun(ctx, p.worktree, "git", "config", "user.email"); strings.TrimSpace(email) == "" {
			mergeArgs = append([]string{"-c", "user.name=Kite Action", "-c", "user.email=kite-action@localhost"}, mergeArgs...)
		}
		if out, err := actionWorkdirRun(ctx, p.worktree, "git", mergeArgs...); err != nil {
			_, _ = actionWorkdirRun(ctx, p.worktree, "git", "merge", "--abort")
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "合进集成分支失败"))
		}
		response.Merged = true
	}
	if !hasOrigin {
		if response.Note == "" {
			response.Note = wire.ActionWorkdirPRSkippedNoOrigin
		}
	} else if _, err := actionWorkdirRun(ctx, p.worktree, "git", "push", "origin", p.integration); err != nil {
		response.Note = wire.ActionWorkdirPushFailed
	} else {
		response.Pushed = true
	}
	head, err := actionWorkdirRun(ctx, p.worktree, "git", "rev-parse", "HEAD")
	if err == nil {
		response.Commit = strings.TrimSpace(head)
	}
	return nil
}

// actionWorkdirFinalize 推集成分支并开一个进基线分支的 PR。**合并由用户做**（合进 main 是关键变更）。
func actionWorkdirFinalize(ctx context.Context, p actionWorkdirPaths, req wire.ActionWorkdirRequest,
	response *wire.ActionWorkdirResponse) error {
	if !worktreePresent(p.worktree) {
		return workdirErr(wire.ActionWorkdirErrNotPrepared, "这个会话的工作目录不在了")
	}
	if url, err := actionWorkdirRun(ctx, p.repo, "git", "remote", "get-url", "origin"); err != nil || strings.TrimSpace(url) == "" {
		response.Note = wire.ActionWorkdirPRSkippedNoOrigin
		return nil
	}
	if _, err := actionWorkdirRun(ctx, p.worktree, "git", "push", "--set-upstream", "origin", p.integration); err != nil {
		response.Note = wire.ActionWorkdirPushFailed
		return nil
	}
	response.Pushed = true
	base := strings.TrimSpace(req.BaseBranch)
	if base == "" {
		response.Note = wire.ActionWorkdirPRSkippedNoBase
		return nil
	}
	if url, note := openOrFindPR(ctx, p.worktree, base, p.integration, req.PRTitle, req.PRBody); url != "" {
		response.PRURL = url
	} else {
		response.Note = note
	}
	return nil
}

// openOrFindPR 开一个 PR；已经开过（续跑）就取回它的地址。gh 不可用时回说明码，不算失败。
func openOrFindPR(ctx context.Context, dir, base, head, title, body string) (string, string) {
	if !actionWorkdirHasGH() {
		return "", wire.ActionWorkdirPRSkippedNoGH
	}
	if existing, err := actionWorkdirRun(ctx, dir, "gh", "pr", "view", head, "--json", "url", "--jq", ".url"); err == nil {
		if url := strings.TrimSpace(existing); strings.HasPrefix(url, "https://") {
			return url, ""
		}
	}
	title = strings.TrimSpace(title)
	if title == "" {
		title = head
	}
	out, err := actionWorkdirRun(ctx, dir, "gh", "pr", "create", "--base", base, "--head", head,
		"--title", title, "--body", body)
	if err != nil {
		return "", wire.ActionWorkdirPRFailed
	}
	for _, line := range strings.Split(out, "\n") {
		if url := strings.TrimSpace(line); strings.HasPrefix(url, "https://") {
			return url, ""
		}
	}
	return "", wire.ActionWorkdirPRFailed
}

// actionWorkdirCleanup 移除 worktree。分支与会话目录（任务书、报告）都留着。
func actionWorkdirCleanup(ctx context.Context, p actionWorkdirPaths, response *wire.ActionWorkdirResponse) error {
	if worktreePresent(p.worktree) {
		if out, err := actionWorkdirRun(ctx, p.repo, "git", "worktree", "remove", "--force", p.worktree); err != nil {
			return workdirErr(wire.ActionWorkdirErrGitFailed, lastLine(out, "移除 worktree 失败"))
		}
	}
	_, _ = actionWorkdirRun(ctx, p.repo, "git", "worktree", "prune")
	response.ActionDir = p.actionDir
	return nil
}

// lastLine 取输出的最后一行有用的内容（至多 300 字节），给界面与排查用。
func lastLine(raw, fallback string) string {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if len(line) > 300 {
			line = line[:300]
		}
		return line
	}
	return fallback
}

// tailBuffer 只留最后 limit 字节的输出。
type tailBuffer struct {
	limit int
	buf   []byte
	total int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.total += len(p)
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.limit {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.limit:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t.total > len(t.buf) {
		return fmt.Sprintf("…（前 %d 字节已省略）\n", t.total-len(t.buf)) + string(t.buf)
	}
	return string(t.buf)
}
