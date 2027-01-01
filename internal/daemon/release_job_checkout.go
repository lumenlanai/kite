package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

// 发布 checkout 同步（汇流 RL-1）。
//
// 推进器本版不在服务端合并、不打标签：候选是 origin 上已经存在的 RC 标签。发布机执行任何模式前，入口所在的
// 专用发布 checkout 必须正好在这次的提交上（verifyReleaseTree 的硬要求）。以前要有人先手动切过去，「点一次」
// 就做不成；这里让 daemon 自己切，但收得很紧：
//
//  1. 只在专用发布 checkout 根（KITE_DAEMON_RELEASE_CHECKOUT_ROOT）内、登记入口所在的那个工作树里做；
//     入口路径仍只来自本机配置，relay 选不了目录；没有配 checkout 根就不切。
//  2. relay 只给「版本 + RC 标签名 + 期望提交」。daemon 自己从 origin 取这个标签与 main、release/*，
//     解析标签指向的提交，必须等于期望提交，且该提交在 origin 的 main 或某个 release/* 上可达——
//     不盲信 relay 给的 sha。
//  3. 工作树不干净（含被忽略的文件、隐藏改动标记）直接拒绝，不做 stash / reset / clean。
//  4. 只做 `git checkout --detach <提交>`；切完照旧走 verifyEntry 的全部核对（HEAD、干净、摘要、属主权限）。
//  5. 每次切换写日志并在任务元信息里留记录，回执带给 relay 写时间线与审计。
//
// 取回的引用全部写进私有命名空间 refs/kite-release/*，不动用户的分支与标签；所有 git 调用禁用钩子
// （core.hooksPath=/dev/null）、不递归子模块、不读系统 / 全局配置。

const (
	releaseSyncRefPrefix  = "refs/kite-release/"
	releaseSyncFetchLimit = 2 * time.Minute
	releaseSyncGitLimit   = 30 * time.Second
)

// errSyncTransient：网络等暂时性失败（fetch 不通），按「暂时没能开始」回 relay，稍后重试。
var errSyncTransient = errors.New("release checkout sync: transient")

// syncGit 在发布 checkout 里跑 git：最小环境、禁用钩子与 fsmonitor、不读外部 attributes / excludes。
// 取远端时额外放行 SSH_AUTH_SOCK，并让 ssh 只走非交互（拿不到密钥就失败，不卡住）。
func syncGit(ctx context.Context, dir string, network bool, args ...string) (string, error) {
	limit := releaseSyncGitLimit
	if network {
		limit = releaseSyncFetchLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	full := append([]string{
		"-C", dir,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.excludesFile=/dev/null",
		"-c", "submodule.recurse=false",
		"-c", "protocol.file.allow=user",
		"-c", "protocol.ext.allow=never",
		"-c", "advice.detachedHead=false",
	}, args...)
	cmd := newSysCmd(ctx, "git", full...)
	env := minimalGitEnv()
	if network {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
		if v, ok := os.LookupEnv("SSH_AUTH_SOCK"); ok && v != "" {
			env = append(env, "SSH_AUTH_SOCK="+v)
		}
	}
	cmd.Env = env
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\n"), err
}

// syncReleaseCheckout 在必要时把入口所在的发布 checkout 切到 req.SourceCommit。返回切换记录（没切为 nil）；
// 拒绝时返回拒绝码，工作树原样未动；errSyncTransient 表示暂时取不到远端。
func (m *releaseJobManager) syncReleaseCheckout(resolved string, req wire.JobStart) (*wire.JobCheckoutSync, string, string, error) {
	if m.checkoutRoot == "" {
		return nil, "", "", nil // 没配专用 checkout 根：不切，交给 verifyReleaseTree 照旧核对
	}
	root := m.checkoutRoot
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	if !pathWithin(root, resolved) {
		return nil, wire.JobRejectUntrusted, "发布入口不在专用发布目录内", nil
	}
	ctx := context.Background()
	dir := filepath.Dir(resolved)
	git := func(network bool, args ...string) (string, error) { return syncGit(ctx, dir, network, args...) }

	top, err := git(false, "rev-parse", "--show-toplevel")
	top = strings.TrimSpace(top)
	if err != nil || top == "" {
		return nil, wire.JobRejectTreeMismatch, "发布入口不在 git 工作树内", nil
	}
	topReal, err := filepath.EvalSymlinks(top)
	if err != nil || !pathWithin(topReal, resolved) || !pathWithin(root, topReal) && topReal != root {
		return nil, wire.JobRejectTreeMismatch, "发布入口不在专用发布目录的 git 工作树内", nil
	}
	gitDir, err := git(false, "rev-parse", "--absolute-git-dir")
	gitDir = strings.TrimSpace(gitDir)
	if err != nil || gitDir == "" {
		return nil, wire.JobRejectTreeMismatch, "无法确认发布目录的 git 目录", nil
	}
	if err := checkTrustedGitMeta(filepath.Join(topReal, ".git"), gitDir, filepath.Join(gitDir, "config"),
		filepath.Join(gitDir, "info"), filepath.Join(gitDir, "info", "attributes"), filepath.Join(gitDir, "info", "exclude")); err != nil {
		m.log.Warn("发布目录的 git 元数据信任检查未通过（切换前）", zap.Error(err))
		return nil, wire.JobRejectUntrusted, "发布目录的 git 配置属主或权限不可信", nil
	}
	head, err := git(false, "rev-parse", "HEAD")
	head = strings.TrimSpace(head)
	if err != nil {
		return nil, wire.JobRejectTreeMismatch, "无法读取发布目录当前的提交", nil
	}
	if req.To != "" {
		if _, err := git(true, "fetch", "--no-tags", "--no-recurse-submodules", "--quiet", "origin",
			"+refs/tags/"+req.To+":refs/tags/"+req.To); err != nil {
			// 区分「远端没有这个标签」与网络失败：ls-remote 能连上但查不到 = 没有。
			out, lsErr := git(true, "ls-remote", "--tags", "origin", "refs/tags/"+req.To)
			if lsErr == nil && strings.TrimSpace(out) == "" {
				return nil, wire.JobRejectRollbackTagNotFound, agenttext.T(agenttext.ZH, "release.ev.reject_rollback_tag_not_found", nil), nil
			}
			m.log.Warn("发布 checkout 同步：取回退标签失败", zap.String("to", req.To), zap.Error(err))
			return nil, "", "", errSyncTransient
		}
	}
	if head == req.SourceCommit {
		return nil, "", "", nil // 已经在这次的提交上
	}

	// 只允许切到 RC 标签指向的提交：标签名必须合规且属于这个版本。
	if !wire.ValidJobRC(req.RC) || !strings.HasPrefix(req.RC, req.Version+"-rc") {
		return nil, wire.JobRejectNotRC, "只能切到这个版本的候选版本，本次没有给出候选版本", nil
	}
	if code, msg := m.checkoutClean(git); code != "" {
		return nil, code, msg, nil
	}

	// 取远端：只取这个 RC 标签、main 与 release/*，写进私有命名空间。
	rcRef := releaseSyncRefPrefix + "rc/" + req.RC
	if _, err := git(true, "fetch", "--no-tags", "--no-recurse-submodules", "--prune", "--quiet", "origin",
		"+refs/heads/main:"+releaseSyncRefPrefix+"heads/main",
		"+refs/heads/release/*:"+releaseSyncRefPrefix+"heads/release/*"); err != nil {
		m.log.Warn("发布 checkout 同步：取远端分支失败", zap.String("entry", req.Entry), zap.Error(err))
		return nil, "", "", errSyncTransient
	}
	if _, err := git(true, "fetch", "--no-tags", "--no-recurse-submodules", "--quiet", "origin",
		"+refs/tags/"+req.RC+":"+rcRef); err != nil {
		// 区分「远端没有这个标签」与网络失败：ls-remote 能连上但查不到 = 没有。
		out, lsErr := git(true, "ls-remote", "--tags", "origin", "refs/tags/"+req.RC)
		if lsErr == nil && strings.TrimSpace(out) == "" {
			return nil, wire.JobRejectRCNotFound, "远端没有这个候选版本", nil
		}
		m.log.Warn("发布 checkout 同步：取候选标签失败", zap.String("rc", req.RC), zap.Error(err))
		return nil, "", "", errSyncTransient
	}
	tagCommit, err := git(false, "rev-parse", "--verify", "--quiet", rcRef+"^{commit}")
	if err != nil || strings.TrimSpace(tagCommit) == "" {
		return nil, wire.JobRejectRCNotFound, "远端没有这个候选版本", nil
	}
	if strings.TrimSpace(tagCommit) != req.SourceCommit {
		return nil, wire.JobRejectRCMismatch, "候选版本指向的提交与本次发布不一致", nil
	}
	if !m.reachableFromOrigin(git, req.SourceCommit) {
		return nil, wire.JobRejectUnreachable, "这个提交不在主线或发布分支上", nil
	}

	// 切换前再确认一次干净（fetch 期间工作树可能被动过）。
	if code, msg := m.checkoutClean(git); code != "" {
		return nil, code, msg, nil
	}
	if _, err := git(false, "checkout", "--detach", "--quiet", req.SourceCommit); err != nil {
		m.log.Warn("发布 checkout 同步：切换失败", zap.String("entry", req.Entry), zap.Error(err))
		return nil, wire.JobRejectTreeMismatch, "发布目录没能切到这次的提交", nil
	}
	rec := &wire.JobCheckoutSync{FromCommit: head, ToCommit: req.SourceCommit, RC: req.RC, AtUnixMs: m.now().UnixMilli()}
	m.log.Info("发布 checkout 已切换",
		zap.String("entry", req.Entry), zap.String("jobId", req.JobID), zap.String("rc", req.RC),
		zap.String("from", head), zap.String("to", req.SourceCommit))
	return rec, "", "", nil
}

// checkoutClean 与 verifyReleaseTree 同一口径的干净判定（不看 HEAD）：没有隐藏改动标记、没有未提交改动、
// 没有多余文件（被忽略的也算，除非在 daemon 配置的白名单里）。
func (m *releaseJobManager) checkoutClean(git func(bool, ...string) (string, error)) (string, string) {
	tags, err := git(false, "ls-files", "-v")
	if err != nil {
		return wire.JobRejectTreeMismatch, "无法确认发布目录是否干净"
	}
	for _, line := range strings.Split(tags, "\n") {
		if line != "" && line[0] != 'H' {
			return wire.JobRejectCheckoutDirty, "发布目录有被隐藏的改动标记，没有切换"
		}
	}
	status, err := git(false, "status", "--porcelain", "--untracked-files=all", "--ignored=matching")
	if err != nil {
		return wire.JobRejectTreeMismatch, "无法确认发布目录是否干净"
	}
	for _, line := range strings.Split(status, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "!! ") && m.ignoredAllowed(strings.TrimPrefix(line, "!! ")) {
			continue
		}
		return wire.JobRejectCheckoutDirty, "发布目录有未提交的改动或多余文件，没有切换"
	}
	return "", ""
}

// reachableFromOrigin：提交是否是刚取回的 origin main 或某个 release/* 的祖先（含相等）。
func (m *releaseJobManager) reachableFromOrigin(git func(bool, ...string) (string, error), commit string) bool {
	refs, err := git(false, "for-each-ref", "--format=%(refname)", releaseSyncRefPrefix+"heads/")
	if err != nil {
		return false
	}
	for _, ref := range strings.Split(refs, "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		_, err := git(false, "merge-base", "--is-ancestor", commit, ref)
		if err == nil {
			return true
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return false // git 本身跑不起来：不当成可达
		}
	}
	return false
}
