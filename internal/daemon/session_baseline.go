package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 会话基线（打磨 N5）：会话开始时对工作目录记一份基线——`git rev-parse HEAD` 加上那一刻
// 已有改动（含未跟踪）的文件副本；之后「这个目录自会话开始以来改了什么」永远是现在的工作区对比这份基线，
// 与是谁改的无关（编辑工具、sed、git apply、脚本一视同仁），不再从对话记录里累加。
//
// 基线只存在本机：副本放在 daemon 自己的会话目录里、不上传；会话结束（正常结束、被移除、daemon 重启后
// 发现会话已不在）即清理。拿不到（不是 git 仓库 / 还没有提交 / 开始时已改动的文件超过上限）时记一份
// state=unavailable 的基线并记一行日志，之后的每次读取都如实回 unavailable，不给估算数。
const (
	// baselineMaxBytes / baselineMaxFiles 是单会话基线副本的总量上限，常量只此一处（relay 与网页不另存一份）。
	baselineMaxBytes = 64 << 20
	baselineMaxFiles = 2000
	// baselineCaptureTimeout 是记基线的整体预算；超了按 timeout 记 unavailable，不拖住会话启动。
	baselineCaptureTimeout = 2 * time.Second
	// baselineMetaVersion 变了就当旧基线不可用（不去猜旧格式）。
	baselineMetaVersion = 1
	baselineMetaFile    = "meta.json"
	baselineFilesDir    = "files"
	baselineDirName     = "session-baselines"
)

// baselineEntry 是会话开始时已经和 HEAD 不同的一个文件。
type baselineEntry struct {
	// Path 相对 git 仓库根，正斜杠。
	Path string `json:"path"`
	// Stored 非空 = 开始时的文件内容副本在 files/<Stored>；Deleted = 开始时已被删掉；Link = 开始时是符号链接及其指向。
	Stored    string `json:"stored,omitempty"`
	Deleted   bool   `json:"deleted,omitempty"`
	Link      string `json:"link,omitempty"`
	Untracked bool   `json:"untracked,omitempty"`
}

type baselineMeta struct {
	Version   int    `json:"version"`
	Workspace string `json:"workspace"`
	GitRoot   string `json:"gitRoot,omitempty"`
	// Prefix 是会话工作目录相对仓库根的路径（带结尾斜杠，仓库根本身为空）；变更只看这个目录之下。
	Prefix  string          `json:"prefix,omitempty"`
	Head    string          `json:"head,omitempty"`
	AtMs    int64           `json:"atMs"`
	State   string          `json:"state"`
	Reason  string          `json:"reason,omitempty"`
	Entries []baselineEntry `json:"entries,omitempty"`
}

// baselineLocks 给每个会话一把锁，让「记基线」「读变更」「清理」互相不踩。零值可用。
type baselineLocks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

func (b *baselineLocks) of(sessionID string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*sync.Mutex{}
	}
	l, ok := b.m[sessionID]
	if !ok {
		l = &sync.Mutex{}
		b.m[sessionID] = l
	}
	return l
}

func (b *baselineLocks) drop(sessionID string) {
	b.mu.Lock()
	delete(b.m, sessionID)
	b.mu.Unlock()
}

// baselineRoot 是所有基线的父目录，与送达账本同在 daemon 配置目录里；没有配置目录时为空（基线记不了）。
func (p *ProcSupervisor) baselineRoot() string {
	if p.state == nil || p.state.path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p.state.path), baselineDirName)
}

func (p *ProcSupervisor) baselineDir(sessionID string) string {
	root := p.baselineRoot()
	if root == "" || sessionID == "" {
		return ""
	}
	return filepath.Join(root, deliveryDigest(sessionID))
}

// ensureSessionBaseline 在会话起进程之前记基线。已经有这个会话的基线（daemon 重启后重挂）就沿用，
// 返回 fresh=false；新记的返回 fresh=true，调用方在起进程失败时据此撤销。
func (p *ProcSupervisor) ensureSessionBaseline(sessionID, workspace string) (fresh bool) {
	dir := p.baselineDir(sessionID)
	if dir == "" || workspace == "" {
		p.log.Warn("会话没有记基线：没有可用的本机存放目录", zap.String("session", sessionID))
		return false
	}
	lock := p.baselines.of(sessionID)
	lock.Lock()
	defer lock.Unlock()
	if _, ok := loadBaselineMeta(dir); ok {
		return false
	}
	ctx, cancel := context.WithTimeout(p.ctx, baselineCaptureTimeout)
	defer cancel()
	meta, err := captureBaseline(ctx, dir, workspace)
	if err != nil {
		// 目录写不进去：没有基线可读，之后读变更时按 no_baseline 如实回 unavailable。
		p.log.Warn("会话基线没有记下", zap.String("session", sessionID), zap.Error(err))
		return false
	}
	if meta.State != wire.SessionChangesOK {
		p.log.Info("会话基线不可用，变更小条不显示", zap.String("session", sessionID), zap.String("reason", meta.Reason))
	}
	return true
}

// removeSessionBaseline 清掉一个会话的基线。目录不存在不算错；清不掉记一行日志。
func (p *ProcSupervisor) removeSessionBaseline(sessionID string) {
	dir := p.baselineDir(sessionID)
	if dir == "" {
		return
	}
	lock := p.baselines.of(sessionID)
	lock.Lock()
	err := os.RemoveAll(dir)
	lock.Unlock()
	p.baselines.drop(sessionID)
	if err != nil {
		p.log.Warn("清理会话基线失败", zap.String("session", sessionID), zap.Error(err))
	}
}

// sweepSessionBaselines 在 daemon 启动、会话重挂之前把不属于任何「还会继续的会话」的基线整目录清掉：
// 它们的会话已经不在了（daemon 被杀、会话被诚实标结束、会话被移除时 daemon 没在线）。
func (p *ProcSupervisor) sweepSessionBaselines() {
	root := p.baselineRoot()
	if root == "" {
		return
	}
	keep := map[string]bool{}
	for _, r := range p.state.loadAll() {
		if !r.Ended {
			keep[deliveryDigest(r.SessionID)] = true
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			p.log.Warn("读取会话基线目录失败", zap.Error(err))
		}
		return
	}
	for _, e := range entries {
		if keep[e.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
			p.log.Warn("清理遗留的会话基线失败", zap.String("dir", e.Name()), zap.Error(err))
		}
	}
}

func loadBaselineMeta(dir string) (baselineMeta, bool) {
	var meta baselineMeta
	data, err := os.ReadFile(filepath.Join(dir, baselineMetaFile)) //nolint:gosec // 路径由 daemon 配置目录与会话号摘要派生
	if err != nil || json.Unmarshal(data, &meta) != nil || meta.Version != baselineMetaVersion {
		return baselineMeta{}, false
	}
	return meta, true
}

// captureBaseline 把基线记进 dir。先写进同级临时目录再整体改名，读的人要么看到完整的基线、要么什么都没有。
// 工作目录不是 git 仓库、没有提交、或开始时的改动超过上限，都是「记下一份 unavailable」而不是错误；
// 只有本机目录写不进去才返回 error。
func captureBaseline(ctx context.Context, dir, workspace string) (baselineMeta, error) {
	meta := baselineMeta{Version: baselineMetaVersion, Workspace: workspace, AtMs: time.Now().UnixMilli(), State: wire.SessionChangesOK}
	tmp := dir + ".tmp-" + randomHex(6)
	if err := os.MkdirAll(filepath.Join(tmp, baselineFilesDir), 0o700); err != nil {
		return meta, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = os.RemoveAll(tmp)
		}
	}()
	fillBaseline(ctx, &meta, tmp, workspace)
	if meta.State != wire.SessionChangesOK {
		meta.Entries = nil
		_ = os.RemoveAll(filepath.Join(tmp, baselineFilesDir))
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return meta, err
	}
	if err := os.WriteFile(filepath.Join(tmp, baselineMetaFile), data, 0o600); err != nil {
		return meta, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return meta, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return meta, err
	}
	committed = true
	return meta, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// fillBaseline 做 git 那部分：认仓库、取 HEAD、列开始时已改动的文件并存副本。任何一步不行就把 meta 标成
// unavailable 并写明原因码。
func fillBaseline(ctx context.Context, meta *baselineMeta, tmp, workspace string) {
	fail := func(reason string) {
		meta.State, meta.Reason = wire.SessionChangesUnavailable, reason
	}
	top, prefix, code := gitTopLevel(ctx, workspace)
	if code != "" {
		fail(code)
		return
	}
	meta.GitRoot, meta.Prefix = top, prefix
	head, ok, err := gitHead(ctx, top)
	switch {
	case ctx.Err() != nil:
		fail(wire.SessionChangesTimeout)
		return
	case err != nil:
		fail(wire.SessionChangesReadFailed)
		return
	case !ok:
		fail(wire.SessionChangesNoCommit)
		return
	}
	meta.Head = head

	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=all"}
	if prefix != "" {
		args = append(args, "--", strings.TrimSuffix(prefix, "/"))
	}
	out, err := runGitOutput(ctx, top, 16<<20, args...)
	if err != nil {
		fail(gitFailReason(ctx, err))
		return
	}
	var total int64
	var jobs []copyJob
	for _, rec := range splitNUL(out) {
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		xy, rel := rec[:2], rec[3:]
		if xy == "!!" || rel == "" {
			continue
		}
		entry := baselineEntry{Path: rel, Untracked: xy == "??"}
		abs := filepath.Join(top, filepath.FromSlash(rel))
		info, statErr := os.Lstat(abs)
		switch {
		case errors.Is(statErr, fs.ErrNotExist):
			entry.Deleted = true
		case statErr != nil:
			fail(wire.SessionChangesReadFailed)
			return
		case info.IsDir():
			continue // 子模块或嵌套仓库：不逐个文件记
		case info.Mode()&fs.ModeSymlink != 0:
			target, linkErr := os.Readlink(abs)
			if linkErr != nil {
				fail(wire.SessionChangesReadFailed)
				return
			}
			entry.Link = target
		case info.Mode().IsRegular():
			if len(meta.Entries) >= baselineMaxFiles || total+info.Size() > baselineMaxBytes {
				fail(wire.SessionChangesOverLimit)
				return
			}
			entry.Stored = strconv.Itoa(len(meta.Entries))
			jobs = append(jobs, copyJob{src: abs, dst: filepath.Join(tmp, baselineFilesDir, entry.Stored)})
			total += info.Size()
		default:
			continue // 套接字、设备文件之类：不是源码
		}
		if len(meta.Entries) >= baselineMaxFiles {
			fail(wire.SessionChangesOverLimit)
			return
		}
		meta.Entries = append(meta.Entries, entry)
	}
	// 先把清单与上限定下来（只做 stat，很快），再并行拷贝：Windows 上逐个新建文件要过杀毒软件扫描，串行拷几百个文件会拖慢会话启动。
	if reason := copyBaselineFiles(ctx, jobs); reason != "" {
		fail(reason)
	}
}

type copyJob struct{ src, dst string }

// baselineCopyWorkers 是并行拷贝的路数。
const baselineCopyWorkers = 8

// copyBaselineFiles 并行拷贝；预算用完按 timeout、拷不动按 read_failed 返回原因码，成功返回空串。
func copyBaselineFiles(ctx context.Context, jobs []copyJob) string {
	if len(jobs) == 0 {
		return ""
	}
	workers := baselineCopyWorkers
	if len(jobs) < workers {
		workers = len(jobs)
	}
	ch := make(chan copyJob)
	var wg sync.WaitGroup
	var once sync.Once
	reason := ""
	setReason := func(r string) { once.Do(func() { reason = r }) }
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range ch {
				if ctx.Err() != nil {
					setReason(wire.SessionChangesTimeout)
					continue
				}
				if err := copyBaselineFile(j.src, j.dst); err != nil {
					setReason(wire.SessionChangesReadFailed)
				}
			}
		}()
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	return reason
}

func copyBaselineFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // src 来自 git status 在会话工作目录里列出的文件
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// gitTopLevel 返回工作目录所在仓库的根与工作目录相对根的前缀；不是仓库（或没有 git）回 not_git。
func gitTopLevel(ctx context.Context, workspace string) (top, prefix, reasonCode string) {
	out, err := runGitOutput(ctx, workspace, 1<<16, "rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		if ctx.Err() != nil {
			return "", "", wire.SessionChangesTimeout
		}
		return "", "", wire.SessionChangesNotGit
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	if len(lines) < 1 || strings.TrimSpace(lines[0]) == "" {
		return "", "", wire.SessionChangesNotGit
	}
	top = filepath.FromSlash(strings.TrimSpace(lines[0]))
	if len(lines) > 1 {
		prefix = strings.TrimSpace(lines[1])
	}
	return top, prefix, ""
}

// gitHead 取 HEAD 的提交号；仓库里还没有提交时 ok=false 且不算错。
func gitHead(ctx context.Context, top string) (head string, ok bool, err error) {
	out, code, runErr := runGit(ctx, top, 1<<12, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if runErr != nil {
		return "", false, runErr
	}
	if code != 0 {
		return "", false, nil
	}
	return strings.TrimSpace(string(out)), true, nil
}

func gitFailReason(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return wire.SessionChangesTimeout
	}
	return wire.SessionChangesReadFailed
}

func splitNUL(b []byte) []string {
	var out []string
	for _, rec := range bytes.Split(b, []byte{0}) {
		if len(rec) > 0 {
			out = append(out, string(rec))
		}
	}
	return out
}

// runGit 在 dir 里跑一条只读 git 命令（经 newSysCmd，Windows 无黑框）。stdout 最多保留 maxOut 字节，超出的丢掉
// 并报错（调用方宁可不显示也不拿半截数据）。返回 git 的退出码；没跑起来（没装 git、超时）返回 err。
// 不写 index（GIT_OPTIONAL_LOCKS=0），不触发外部 diff / 文本转换，不读分页器。
func runGit(ctx context.Context, dir string, maxOut int, args ...string) ([]byte, int, error) {
	out, code, truncated, err := runGitEx(ctx, dir, maxOut, args...)
	if err == nil && truncated {
		return nil, -1, errGitOutputTooLarge
	}
	return out, code, err
}

// runGitEx 同 runGit，但输出超出 maxOut 时保留前 maxOut 字节并标 truncated（差异原文要的是「截断并如实说」）。
func runGitEx(ctx context.Context, dir string, maxOut int, args ...string) (out []byte, code int, truncated bool, err error) {
	argv := append([]string{"-c", "core.quotepath=off", "-c", "core.fsmonitor=false"}, args...)
	cmd := newSysCmd(ctx, "git", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "LC_ALL=C")
	var stdout limitedBuffer
	stdout.limit = maxOut
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	runErr := cmd.Run()
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		return stdout.Bytes(), exit.ExitCode(), stdout.over, nil
	}
	if runErr != nil {
		return nil, -1, false, runErr
	}
	return stdout.Bytes(), 0, stdout.over, nil
}

var errGitOutputTooLarge = errors.New("git output too large")

// runGitOutput 要求退出码为 0。
func runGitOutput(ctx context.Context, dir string, maxOut int, args ...string) ([]byte, error) {
	out, code, err := runGit(ctx, dir, maxOut, args...)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("git %s: exit %d", args[0], code)
	}
	return out, nil
}

// limitedBuffer 只留前 limit 字节；超出的继续吞掉（让 git 把管道写完退出），并记 over。
//
// 不内嵌 bytes.Buffer：exec 往 Stdout 拷贝时会优先走 io.ReaderFrom，内嵌会把 Buffer.ReadFrom 提升出来绕过这里的 Write，上限就失效了。
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Bytes() []byte { return b.buf.Bytes() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

// relToWorkspace 把仓库根相对路径换成会话工作目录相对路径；不在工作目录之下的返回 ok=false。
func (m *baselineMeta) relToWorkspace(repoRel string) (string, bool) {
	if m.Prefix == "" {
		return repoRel, true
	}
	if !strings.HasPrefix(repoRel, m.Prefix) {
		return "", false
	}
	return strings.TrimPrefix(repoRel, m.Prefix), true
}

// repoPath 是 relToWorkspace 的反向：会话工作目录相对路径 → 仓库根相对路径。调用方先保证路径干净。
func (m *baselineMeta) repoPath(wsRel string) string { return m.Prefix + wsRel }

// cleanWorkspaceRel 校验网页 / MCP 传来的相对路径：必须是工作目录之下的干净相对路径。
func cleanWorkspaceRel(p string) (string, bool) {
	if p == "" || len(p) > 4096 || strings.ContainsAny(p, "\x00\r\n") || strings.Contains(p, "\\") {
		return "", false
	}
	if strings.HasPrefix(p, "/") || path.IsAbs(p) {
		return "", false
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != p {
		return "", false
	}
	return clean, true
}
