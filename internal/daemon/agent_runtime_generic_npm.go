package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

// npm_tree uses the bundled Node and verified per-package tarballs.
//
// Node stays outside PATH; entries execute with its absolute path.

// nodeArtifact 是本平台自带 Node 的锁定归档（与 DSH 的配对 Node 同一份锁定记录、同一个 CDN 源）。
func (r *agentVendorRuntime) nodeArtifact() (agents.Lock, agents.Artifact, error) {
	from := r.nodeFrom
	if from == nil {
		from = agents.DSH
	}
	lock, err := from()
	if err != nil {
		return agents.Lock{}, agents.Artifact{}, err
	}
	a, ok := lock.Node.Platforms[r.platform()]
	if !ok {
		return agents.Lock{}, agents.Artifact{}, fmt.Errorf("no bundled node for %s", r.platform())
	}
	return lock, a, nil
}

// nodeDir 是自带 Node 的冻结根目录：<agents base>/node/<version>-<platform>。
func (r *agentVendorRuntime) nodeDir(lock agents.Lock) string {
	return filepath.Join(filepath.Dir(r.root), "node", lock.Node.Version+"-"+r.platform())
}

// nodeReady 报告 Node 根目录完整。full=false 只核文件在且大小对（启动路径用）。
func (r *agentVendorRuntime) nodeReady(dir, digest string, full bool) bool {
	return vendorDirComplete(dir, digest, full)
}

// planNPM reports unknown download size: npm locks carry integrity but no tarball size.
//
// Disk includes registered unpacked size, 20% headroom and any missing Node archive.
func (r *agentVendorRuntime) planNPM() *wire.AgentInstallPlan {
	unpacked := r.lock.UnpackedBytes[r.platform()]
	if unpacked <= 0 {
		return nil
	}
	disk := unpacked + unpacked/5
	if lock, a, err := r.nodeArtifact(); err == nil && !r.nodeReady(r.nodeDir(lock), a.SHA256, false) {
		disk += a.Size * 6
	}
	return &wire.AgentInstallPlan{DiskBytes: disk}
}

// nodeRuntime 返回自带 Node 的根目录。allowDownload=false 只做本地查找（启动路径用：
// 起一个会话不能因为要下载 Node 而卡住）；安装路径才允许现下。
func (r *agentVendorRuntime) nodeRuntime(ctx context.Context, allowDownload bool) (string, error) {
	lock, a, err := r.nodeArtifact()
	if err != nil {
		return "", err
	}
	dir := r.nodeDir(lock)
	if r.nodeReady(dir, a.SHA256, allowDownload) {
		return dir, nil
	}
	if !allowDownload {
		return "", errors.New("bundled node runtime is not installed yet")
	}
	ctx, cancel := r.withTimeout(ctx, 30*time.Minute)
	defer cancel()
	base := filepath.Dir(dir)
	if err := os.MkdirAll(base, 0700); err != nil {
		return "", err
	}
	nodeLock, err := lockRuntimeFile(ctx, filepath.Join(base, ".lock"), true, true)
	if err != nil {
		return "", err
	}
	defer func() { _ = nodeLock.Close() }()
	if r.nodeReady(dir, a.SHA256, true) {
		return dir, nil
	}
	if err := runtimeRemoteBlocked(); err != nil {
		return "", err
	}
	source, err := lock.SourceURL(daemonUpdateChannel().RuntimeMirror)
	if err != nil {
		return "", dshFail(err.Error(), err)
	}
	dl, err := r.newDownload(runtimedl.Options{
		Source:          source,
		DownloadDir:     filepath.Join(base, ".dl"),
		AttemptStateDir: base,
		Now:             r.now,
		OnProgress:      func(runtimedl.Progress) { r.notify() },
	})
	if err != nil {
		return "", err
	}
	if r.downloadRetry {
		if err := dl.Reset(a.SHA256); err != nil {
			return "", err
		}
	}
	archive, err := dl.Download(ctx, runtimedl.Artifact{Path: lock.NodePath(r.platform()), SHA256: a.SHA256, Size: a.Size})
	if err != nil {
		r.noteRetry(err, dl, a.SHA256)
		return "", err
	}
	staging, err := os.MkdirTemp(base, ".st-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := unpackRuntime(archive, staging, r.goos, runtimeUnpackNode, runtimeArchiveFormat(a.File), a.Size*6, 20000); err != nil {
		return "", err
	}
	if err := r.checkNode(ctx, staging, lock.Node.Version); err != nil {
		return "", err
	}
	complete, err := nodeRuntimeComplete(staging, r.goos, a.SHA256)
	if err != nil {
		return "", err
	}
	if err := runtimeAtomicJSON(filepath.Join(staging, ".kite-complete"), complete); err != nil {
		return "", err
	}
	// 旧目录不完整：先挪开再换上，换不上就挪回来。
	// 正在跑的进程拿着的是已打开的文件，挪走目录不影响它们；Windows 上挪不动就如实失败。
	var old string
	if _, err := os.Lstat(dir); err == nil {
		old = filepath.Join(base, ".old-"+uuid.NewString())
		if err := os.Rename(dir, old); err != nil {
			return "", err
		}
	}
	if err := os.Rename(staging, dir); err != nil {
		if old != "" {
			_ = os.Rename(old, dir)
		}
		return "", err
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}
	for _, name := range []string{strings.ToLower(a.SHA256) + ".part", strings.ToLower(a.SHA256) + ".part.meta"} {
		_ = os.Remove(filepath.Join(base, ".dl", name))
	}
	return dir, nil
}

// checkNode starts the newly unpacked Node and checks its locked version.
func (r *agentVendorRuntime) checkNode(ctx context.Context, dir, version string) error {
	home := filepath.Join(dir, ".home")
	if err := os.MkdirAll(home, 0700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()
	exe := runtimeNodeExe(dir, r.goos)
	check := newSysCmd(ctx, exe, "-e", "process.stdout.write(process.version)")
	check.Env = selfCheckEnv(os.Environ(), home, nil)
	out, err := check.Output()
	if err != nil {
		return fmt.Errorf("bundled node does not start: %w", err)
	}
	if got := strings.TrimPrefix(strings.TrimSpace(string(out)), "v"); got != version {
		return fmt.Errorf("bundled node version %q, lock wants %q", got, version)
	}
	return nil
}

// installNPMTree restores platform-applicable packages directly from the lock.
// No npm process, lifecycle script, user config or PATH modification is involved.
func (r *agentVendorRuntime) installNPMTree(ctx context.Context, usable bool) error {
	if len(r.lock.PackageJSON) == 0 || len(r.lock.Lockfile) == 0 {
		return r.fail(dshFail(wire.AgentInstallReasonInstall, errors.New("release artifact carries no npm tree lock")), usable)
	}
	// 安装之前再核一遍依赖树：每个 resolved 都必须是允许的 https 来源、带 sha512。
	if err := r.lock.ValidateTree(); err != nil {
		return r.fail(dshFail(wire.AgentInstallReasonInstall, fmt.Errorf("npm tree lock rejected: %w", err)), usable)
	}
	entry, ok := r.lock.EntryPath(r.platform())
	if !ok {
		return r.unsupported("not_verified", usable)
	}
	plan := r.plan()
	if plan == nil {
		return r.unsupported("not_verified", usable)
	}
	r.mu.Lock()
	r.snapshot.Plan = plan
	r.mu.Unlock()
	if err := r.precheckDisk(plan, usable); err != nil {
		return err
	}
	_, err := r.nodeRuntime(ctx, true)
	if err != nil {
		var dl *runtimedl.Error
		if errors.As(err, &dl) {
			return r.fail(err, usable) // Node 没下下来是网络 / 摘要问题，不是「运行环境起不来」
		}
		return r.fail(dshFail(wire.AgentInstallReasonRuntime, err), usable)
	}
	staging, err := r.newStaging()
	if err != nil {
		return r.fail(err, usable)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := r.installTreePackages(ctx, staging); err != nil {
		return r.fail(err, usable)
	}
	if err := os.WriteFile(filepath.Join(staging, "package.json"), r.lock.PackageJSON, 0600); err != nil {
		return r.fail(err, usable)
	}
	if err := os.WriteFile(filepath.Join(staging, "package-lock.json"), r.lock.Lockfile, 0600); err != nil {
		return r.fail(err, usable)
	}
	if info, err := os.Lstat(filepath.Join(staging, filepath.FromSlash(entry))); err != nil || !info.Mode().IsRegular() {
		return r.fail(dshFail(wire.AgentInstallReasonSelfCheck, errors.New("locked npm entry is missing")), usable)
	}
	versionOut, err := r.selfCheck(ctx, staging)
	if err != nil {
		return r.fail(err, usable)
	}
	got, ok := r.lock.VersionFromSelfCheck(versionOut)
	if !ok || got != r.lock.Version {
		return r.fail(dshFail(wire.AgentInstallReasonSelfCheck, fmt.Errorf("%s: --version printed %q, lock says %q", r.vendor, strings.TrimSpace(versionOut), r.lock.Version)), usable)
	}
	digest := r.expectedDigest()
	if digest == "" {
		return r.fail(dshFail(wire.AgentInstallReasonIntegrity, errors.New("cannot digest the npm tree lock")), usable)
	}
	if err := r.finish(ctx, staging, entry, digest, usable); err != nil {
		return err
	}
	r.update(wire.AgentInstallStateReady, "", "", 0)
	r.flushUpgrade()
	return nil
}
