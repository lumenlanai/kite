package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 会话变更将当前工作目录与会话开始时记下的基线比较。
//
//   - 已跟踪文件：`git diff --numstat <基线 HEAD>`，行数直接用 git 的；
//   - 未跟踪文件：逐个数行（二进制只列名字）；
//   - 会话开始时就已经脏的文件：基线里存了当时的副本，对比副本而不是 HEAD，所以开始前的改动不算这个会话的；
//   - 编辑工具、sed、git apply、脚本改的文件一视同仁，不看对话记录。
const (
	changesReadTimeout = 10 * time.Second
	// changesMaxFiles 是一次最多列出的文件数；改动多到列不全就整条不显示，不给估算数。
	changesMaxFiles = baselineMaxFiles
	// scanMaxBytes 以上的文件不逐行数（按「没法逐行比」处理，只列名字）。
	scanMaxBytes = 16 << 20
	// gitListMaxOutput 是 numstat / ls-files 单条命令输出的字节上限。
	gitListMaxOutput = 16 << 20
)

// changeCand 是一个可能改过的文件：现在的 git 视角（numstat / name-status / 未跟踪）加上基线里的记录。
type changeCand struct {
	repoPath  string
	gitStatus byte // name-status 的第一个字母；0 = git 没列出它
	hasNum    bool
	added     int
	removed   int
	binary    bool
	untracked bool
	base      *baselineEntry
}

// SessionChanges 回答「这个会话的工作目录自开始以来改了什么」。任何拿不到的情形都回 unavailable 加原因码。
func (p *ProcSupervisor) SessionChanges(ctx context.Context, req wire.SessionChangesRequest) wire.SessionChangesResponse {
	resp := wire.SessionChangesResponse{ReqID: req.ReqID, SessionID: req.SessionID, State: wire.SessionChangesUnavailable}
	dir := p.baselineDir(req.SessionID)
	if dir == "" {
		resp.Reason = wire.SessionChangesNoBaseline
		return resp
	}
	lock := p.baselines.of(req.SessionID)
	lock.Lock()
	defer lock.Unlock()
	meta, ok := loadBaselineMeta(dir)
	if !ok {
		resp.Reason = wire.SessionChangesNoBaseline
		return resp
	}
	resp.BaseAtMs = meta.AtMs
	if meta.State != wire.SessionChangesOK {
		resp.Reason = meta.Reason
		return resp
	}
	if _, err := canonicalWorkspaceForCommand(meta.Workspace, req.WorkspacePolicy); err != nil {
		resp.Reason = wire.SessionChangesReadFailed
		return resp
	}
	ctx, cancel := context.WithTimeout(ctx, changesReadTimeout)
	defer cancel()
	files, reason := meta.changes(ctx, dir)
	if reason != "" {
		resp.Reason = reason
		if reason == wire.SessionChangesReadFailed {
			p.log.Warn("读取会话变更失败", zap.String("session", req.SessionID))
		}
		return resp
	}
	resp.State, resp.Files = wire.SessionChangesOK, files
	for _, f := range files {
		resp.Added += f.Added
		resp.Removed += f.Removed
	}
	return resp
}

// changes 列出全部改动的文件（按路径排序）；失败回原因码。
func (m *baselineMeta) changes(ctx context.Context, dir string) ([]wire.SessionChangeFile, string) {
	cands, reason := m.candidates(ctx, "")
	if reason != "" {
		return nil, reason
	}
	files := make([]wire.SessionChangeFile, 0, len(cands))
	for _, c := range cands {
		if ctx.Err() != nil {
			return nil, wire.SessionChangesTimeout
		}
		f, changed, err := m.classify(ctx, dir, c)
		if err != nil {
			return nil, gitFailReasonOr(ctx, err)
		}
		if !changed {
			continue
		}
		if len(files) >= changesMaxFiles {
			return nil, wire.SessionChangesTooMany
		}
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, ""
}

func gitFailReasonOr(ctx context.Context, err error) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return wire.SessionChangesTimeout
	}
	if errors.Is(err, errGitOutputTooLarge) {
		return wire.SessionChangesTooMany
	}
	return wire.SessionChangesReadFailed
}

// candidates 收集可能改过的文件：git 现在列出的（已跟踪的差异 + 未跟踪）加上基线里开始时就脏的。
// onlyRepoPath 非空时只看这一个文件（单文件差异用）。
func (m *baselineMeta) candidates(ctx context.Context, onlyRepoPath string) ([]*changeCand, string) {
	byPath := map[string]*changeCand{}
	get := func(p string) *changeCand {
		c, ok := byPath[p]
		if !ok {
			c = &changeCand{repoPath: p}
			byPath[p] = c
		}
		return c
	}
	spec := strings.TrimSuffix(m.Prefix, "/")
	if onlyRepoPath != "" {
		spec = onlyRepoPath
	}
	pathspec := []string{}
	if spec != "" {
		pathspec = []string{"--", spec}
	}
	diffArgs := func(extra ...string) []string {
		args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "-z"}, extra...)
		args = append(args, m.Head)
		return append(args, pathspec...)
	}

	numstat, err := runGitOutput(ctx, m.GitRoot, gitListMaxOutput, diffArgs("--numstat")...)
	if err != nil {
		return nil, gitFailReasonOr(ctx, err)
	}
	// numstat -z（没有改名）：每条 `<增>\t<删>\t<路径>\0`，二进制是 `-\t-\t<路径>\0`。
	for _, rec := range splitNUL(numstat) {
		parts := strings.SplitN(rec, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		c := get(parts[2])
		c.hasNum = true
		if parts[0] == "-" || parts[1] == "-" {
			c.binary = true
			continue
		}
		c.added, _ = strconv.Atoi(parts[0])
		c.removed, _ = strconv.Atoi(parts[1])
	}
	status, err := runGitOutput(ctx, m.GitRoot, gitListMaxOutput, diffArgs("--name-status")...)
	if err != nil {
		return nil, gitFailReasonOr(ctx, err)
	}
	// name-status -z：`<状态>\0<路径>\0` 成对。
	recs := splitNUL(status)
	for i := 0; i+1 < len(recs); i += 2 {
		if st := recs[i]; st != "" {
			get(recs[i+1]).gitStatus = st[0]
		}
	}
	lsArgs := append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, pathspec...)
	others, err := runGitOutput(ctx, m.GitRoot, gitListMaxOutput, lsArgs...)
	if err != nil {
		return nil, gitFailReasonOr(ctx, err)
	}
	for _, rel := range splitNUL(others) {
		get(rel).untracked = true
	}
	for i := range m.Entries {
		e := &m.Entries[i]
		if onlyRepoPath != "" && e.Path != onlyRepoPath {
			continue
		}
		if _, inside := m.relToWorkspace(e.Path); !inside {
			continue
		}
		get(e.Path).base = e
	}
	if len(byPath) > changesMaxFiles*4 {
		// 候选远多于能列的上限：不逐个去判，直接说列不全。
		return nil, wire.SessionChangesTooMany
	}
	out := make([]*changeCand, 0, len(byPath))
	for _, c := range byPath {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].repoPath < out[j].repoPath })
	return out, ""
}

// classify 判定一个候选文件相对基线有没有变、变成什么样、各加删几行。
func (m *baselineMeta) classify(ctx context.Context, dir string, c *changeCand) (wire.SessionChangeFile, bool, error) {
	wsRel, inside := m.relToWorkspace(c.repoPath)
	f := wire.SessionChangeFile{Path: wsRel}
	if !inside {
		return f, false, nil
	}
	abs := filepath.Join(m.GitRoot, filepath.FromSlash(c.repoPath))
	cur, err := probeFile(abs)
	if err != nil {
		return f, false, err
	}
	if cur.isDir {
		return f, false, nil // 子模块 / 嵌套仓库：不逐个文件列
	}
	if c.base != nil {
		return m.classifyAgainstBaseline(ctx, dir, c, f, abs, cur)
	}
	switch {
	case c.untracked:
		f.Status = wire.SessionChangeAdded
		if cur.exists {
			f.Added, f.Binary, err = countFileLines(abs, cur)
		}
		return f, cur.exists, err
	case c.hasNum || c.gitStatus != 0:
		switch c.gitStatus {
		case 'A':
			f.Status = wire.SessionChangeAdded
		case 'D':
			f.Status = wire.SessionChangeDeleted
		default:
			f.Status = wire.SessionChangeModified
		}
		f.Added, f.Removed, f.Binary = c.added, c.removed, c.binary
		return f, true, nil
	}
	return f, false, nil
}

// classifyAgainstBaseline 处理会话开始时就已经和 HEAD 不同的文件：拿开始时存的副本当「之前」。
func (m *baselineMeta) classifyAgainstBaseline(ctx context.Context, dir string, c *changeCand, f wire.SessionChangeFile, abs string, cur fileProbe) (wire.SessionChangeFile, bool, error) {
	e := c.base
	var err error
	switch {
	case e.Deleted:
		if !cur.exists {
			return f, false, nil
		}
		f.Status = wire.SessionChangeAdded
		f.Added, f.Binary, err = countFileLines(abs, cur)
		return f, true, err
	case e.Link != "":
		if cur.exists && cur.link && cur.target == e.Link {
			return f, false, nil
		}
		f.Binary = true
		f.Status = wire.SessionChangeModified
		if !cur.exists {
			f.Status = wire.SessionChangeDeleted
		}
		return f, true, nil
	}
	stored := filepath.Join(dir, baselineFilesDir, e.Stored)
	if !cur.exists {
		f.Status = wire.SessionChangeDeleted
		storedProbe, perr := probeFile(stored)
		if perr != nil {
			return f, false, perr
		}
		f.Removed, f.Binary, err = countFileLines(stored, storedProbe)
		return f, true, err
	}
	if cur.link {
		f.Status, f.Binary = wire.SessionChangeModified, true
		return f, true, nil
	}
	same, err := sameFileContent(stored, abs)
	if err != nil || same {
		return f, false, err
	}
	f.Status = wire.SessionChangeModified
	added, removed, binary, err := numstatNoIndex(ctx, m.GitRoot, stored, abs)
	if err != nil {
		return f, false, err
	}
	f.Added, f.Removed, f.Binary = added, removed, binary
	return f, true, nil
}

// numstatNoIndex 比两个普通文件，取 git 的增删行数（二进制 binary=true）。
func numstatNoIndex(ctx context.Context, dir, oldPath, newPath string) (added, removed int, binary bool, err error) {
	out, code, runErr := runGit(ctx, dir, 1<<16, "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--numstat", "--", oldPath, newPath)
	if runErr != nil {
		return 0, 0, false, runErr
	}
	if code != 0 && code != 1 {
		return 0, 0, false, errors.New("git diff --no-index failed")
	}
	line := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) < 3 {
		return 0, 0, false, nil
	}
	if parts[0] == "-" || parts[1] == "-" {
		return 0, 0, true, nil
	}
	added, _ = strconv.Atoi(parts[0])
	removed, _ = strconv.Atoi(parts[1])
	return added, removed, false, nil
}

type fileProbe struct {
	exists bool // 存在且是普通文件或符号链接
	isDir  bool
	link   bool
	target string
	size   int64
}

func probeFile(abs string) (fileProbe, error) {
	info, err := os.Lstat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return fileProbe{}, nil
	}
	if err != nil {
		return fileProbe{}, err
	}
	switch {
	case info.IsDir():
		return fileProbe{isDir: true}, nil
	case info.Mode()&fs.ModeSymlink != 0:
		target, linkErr := os.Readlink(abs)
		if linkErr != nil {
			return fileProbe{}, linkErr
		}
		return fileProbe{exists: true, link: true, target: target}, nil
	case info.Mode().IsRegular():
		return fileProbe{exists: true, size: info.Size()}, nil
	}
	return fileProbe{}, nil // 套接字、设备文件：不是源码，当不存在
}

// countFileLines 数一个文件的行数。含 NUL（只看开头 8000 字节，与 git 同口径）或超过 scanMaxBytes 的当二进制，不给行数。
func countFileLines(abs string, probe fileProbe) (lines int, binary bool, err error) {
	if probe.link {
		return 0, true, nil
	}
	if probe.size > scanMaxBytes {
		return 0, true, nil
	}
	f, err := os.Open(abs) //nolint:gosec // abs 来自 git 在会话工作目录里列出的路径或基线副本
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	var last byte = '\n'
	first := true
	for {
		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if first {
				head := chunk
				if len(head) > 8000 {
					head = head[:8000]
				}
				if bytes.IndexByte(head, 0) >= 0 {
					return 0, true, nil
				}
				first = false
			}
			lines += bytes.Count(chunk, []byte{'\n'})
			last = chunk[n-1]
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return 0, false, readErr
		}
	}
	if last != '\n' {
		lines++
	}
	return lines, false, nil
}

func sameFileContent(a, b string) (bool, error) {
	ia, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	if ia.Size() != ib.Size() {
		return false, nil
	}
	fa, err := os.Open(a) //nolint:gosec // 基线副本
	if err != nil {
		return false, err
	}
	defer fa.Close()
	fb, err := os.Open(b) //nolint:gosec // 会话工作目录里的文件
	if err != nil {
		return false, err
	}
	defer fb.Close()
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		na, errA := io.ReadFull(fa, bufA)
		nb, errB := io.ReadFull(fb, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false, nil
		}
		if errA != nil || errB != nil {
			if (errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF)) &&
				(errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)) {
				return true, nil
			}
			if errA != nil && !errors.Is(errA, io.EOF) && !errors.Is(errA, io.ErrUnexpectedEOF) {
				return false, errA
			}
			if errB != nil && !errors.Is(errB, io.EOF) && !errors.Is(errB, io.ErrUnexpectedEOF) {
				return false, errB
			}
			return false, nil
		}
	}
}

// SessionFileDiff 回答一个文件相对基线的差异原文（unified diff，头部用工作目录相对路径）。
func (p *ProcSupervisor) SessionFileDiff(ctx context.Context, req wire.SessionFileDiffRequest) wire.SessionFileDiffResponse {
	resp := wire.SessionFileDiffResponse{ReqID: req.ReqID, SessionID: req.SessionID, Path: req.Path, Status: wire.FileStatusError}
	wsRel, ok := cleanWorkspaceRel(req.Path)
	if !ok {
		resp.Error = "invalid_path"
		return resp
	}
	dir := p.baselineDir(req.SessionID)
	if dir == "" {
		resp.Error = wire.SessionChangesNoBaseline
		return resp
	}
	lock := p.baselines.of(req.SessionID)
	lock.Lock()
	defer lock.Unlock()
	meta, ok := loadBaselineMeta(dir)
	if !ok || meta.State != wire.SessionChangesOK {
		resp.Error = wire.SessionChangesNoBaseline
		return resp
	}
	if _, err := canonicalWorkspaceForCommand(meta.Workspace, req.WorkspacePolicy); err != nil {
		resp.Error = wire.SessionChangesReadFailed
		return resp
	}
	ctx, cancel := context.WithTimeout(ctx, changesReadTimeout)
	defer cancel()
	repoPath := meta.repoPath(wsRel)
	cands, reason := meta.candidates(ctx, repoPath)
	if reason != "" {
		resp.Error = reason
		return resp
	}
	var cand *changeCand
	for _, c := range cands {
		if c.repoPath == repoPath {
			cand = c
		}
	}
	if cand == nil {
		resp.Error = "not_changed"
		return resp
	}
	file, changed, err := meta.classify(ctx, dir, cand)
	if err != nil {
		resp.Error = gitFailReasonOr(ctx, err)
		return resp
	}
	if !changed {
		resp.Error = "not_changed"
		return resp
	}
	resp.FileState, resp.Added, resp.Removed, resp.Binary = file.Status, file.Added, file.Removed, file.Binary
	if file.Binary {
		resp.Status = wire.FileStatusOK
		return resp
	}
	diff, truncated, err := meta.diffText(ctx, dir, cand, wsRel, file.Status)
	if err != nil {
		resp.Error = gitFailReasonOr(ctx, err)
		return resp
	}
	resp.Status, resp.Diff, resp.Truncated = wire.FileStatusOK, diff, truncated
	return resp
}

// diffText 取 unified diff 正文，并换上统一的文件头（`a/<路径>`、`b/<路径>`，新增 / 删除用 /dev/null），
// 不让仓库根前缀、基线副本的存放路径露出来。
func (m *baselineMeta) diffText(ctx context.Context, dir string, c *changeCand, wsRel, state string) (string, bool, error) {
	abs := filepath.Join(m.GitRoot, filepath.FromSlash(c.repoPath))
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames"}
	switch {
	case c.base != nil && c.base.Stored != "" && state == wire.SessionChangeModified:
		args = append(args, "--no-index", "--", filepath.Join(dir, baselineFilesDir, c.base.Stored), abs)
	case c.base != nil && c.base.Stored != "" && state == wire.SessionChangeDeleted:
		args = append(args, "--no-index", "--", filepath.Join(dir, baselineFilesDir, c.base.Stored), os.DevNull)
	case state == wire.SessionChangeAdded && (c.untracked || c.base != nil):
		args = append(args, "--no-index", "--", os.DevNull, abs)
	default:
		args = append(args, m.Head, "--", c.repoPath)
	}
	out, code, truncated, err := runGitEx(ctx, m.GitRoot, wire.MaxSessionFileDiffBytes, args...)
	if err != nil {
		return "", false, err
	}
	if code != 0 && code != 1 {
		return "", false, errors.New("git diff failed")
	}
	if truncated {
		if i := bytes.LastIndexByte(out, '\n'); i >= 0 {
			out = out[:i+1]
		}
	}
	return rebuildDiffHeader(string(out), wsRel, state), truncated, nil
}

// rebuildDiffHeader 去掉 git 自己的文件头（第一个 @@ 之前的全部），换成只含工作目录相对路径的三行。
func rebuildDiffHeader(diff, wsRel, state string) string {
	body := ""
	if i := strings.Index(diff, "@@"); i >= 0 && (i == 0 || diff[i-1] == '\n') {
		body = diff[i:]
	} else if j := strings.Index(diff, "\n@@"); j >= 0 {
		body = diff[j+1:]
	}
	oldName, newName := "a/"+wsRel, "b/"+wsRel
	switch state {
	case wire.SessionChangeAdded:
		oldName = "/dev/null"
	case wire.SessionChangeDeleted:
		newName = "/dev/null"
	}
	header := "diff --git a/" + wsRel + " b/" + wsRel + "\n--- " + oldName + "\n+++ " + newName + "\n"
	return header + body
}

// ── file.stat：对话里的路径在不在 ──

// statPathsInRoot 批量判断路径是否存在。工作目录优先，outside 时才查询已获准的智能体产物目录。
func statPathsInRoot(root string, policy *wire.WorkspacePolicy, paths []string, agentRoots ...string) ([]wire.FileStatEntry, error) {
	realRoot, err := canonicalWorkspaceForCommand(root, policy)
	if err != nil {
		return nil, err
	}
	out := make([]wire.FileStatEntry, len(paths))
	for i, raw := range paths {
		out[i] = statWorkspacePath(root, realRoot, raw, policy)
		if out[i].Reason == wire.FileStatReasonOutside {
			for _, agentRoot := range agentRoots {
				if entry := statAgentPath(agentRoot, raw); entry.Reason != wire.FileStatReasonOutside {
					out[i] = entry
					break
				}
			}
		}
	}
	return out, nil
}

func statWorkspacePath(root, realRoot, raw string, policy *wire.WorkspacePolicy) wire.FileStatEntry {
	outside := wire.FileStatEntry{Path: raw, Reason: wire.FileStatReasonOutside}
	rel, ok := statRelPath(root, realRoot, raw)
	if !ok {
		return outside
	}
	resolved, err := resolveInWorkspaceWithPolicy(root, rel, policy)
	if err != nil {
		if filepath.IsLocal(rel) {
			if _, lerr := os.Lstat(filepath.Join(realRoot, rel)); errors.Is(lerr, fs.ErrPermission) {
				outside.Reason = wire.FileStatReasonDenied
			}
		}
		return outside
	}
	return statResolvedPath(raw, rel, resolved)
}

func statAgentPath(root, raw string) wire.FileStatEntry {
	outside := wire.FileStatEntry{Path: raw, Reason: wire.FileStatReasonOutside}
	path, ok := statInputPath(raw)
	if !ok || !filepath.IsAbs(path) {
		return outside
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return outside
	}
	for _, base := range []string{root, realRoot} {
		rel, err := filepath.Rel(base, path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		resolved, err := resolveInWorkspaceWithPolicy(root, rel, nil)
		if err != nil {
			return outside
		}
		realRel, err := filepath.Rel(realRoot, resolved)
		if err != nil || hasHiddenStatPath(rel) || hasHiddenStatPath(realRel) {
			return outside
		}
		entry := statResolvedPath(raw, rel, resolved)
		if entry.Exists {
			entry.Root = root
		}
		return entry
	}
	return outside
}

func hasHiddenStatPath(rel string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(rel), "/"), func(part string) bool {
		return part != "." && strings.HasPrefix(part, ".")
	})
}

func statResolvedPath(raw, rel, resolved string) wire.FileStatEntry {
	entry := wire.FileStatEntry{Path: raw}
	info, err := os.Stat(resolved)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		entry.Reason = wire.FileStatReasonMissing
	case errors.Is(err, fs.ErrPermission):
		entry.Reason = wire.FileStatReasonDenied
	case err != nil:
		// 网页与 MCP 把其它错误当「没问到」。
	case info.IsDir():
		entry.Exists, entry.Kind = true, wire.FileStatKindDir
	case info.Mode().IsRegular():
		entry.Exists, entry.Kind, entry.Size = true, wire.FileStatKindFile, info.Size()
	default:
		entry.Reason = wire.FileStatReasonNotFile
	}
	if entry.Exists {
		entry.RelPath = filepath.ToSlash(rel)
	}
	return entry
}

func statInputPath(raw string) (string, bool) {
	if raw == "" || len(raw) > wire.MaxFileStatPathLen || strings.ContainsAny(raw, "\x00\r\n") {
		return "", false
	}
	p := raw
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		home := homeDir()
		if home == "" {
			return "", false
		}
		p = filepath.Join(home, p[1:])
	}
	return p, true
}

// statRelPath 把对话里的路径原文换成相对 root 的路径；换不出来回 false。
func statRelPath(root, realRoot, raw string) (string, bool) {
	p, ok := statInputPath(raw)
	if !ok {
		return "", false
	}
	if !filepath.IsAbs(p) {
		return filepath.Clean(p), true // 相对会话工作目录；穿越由 resolveInWorkspace 拒
	}
	for _, base := range []string{filepath.Clean(root), realRoot} {
		rel, err := filepath.Rel(base, filepath.Clean(p))
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			return rel, true
		}
	}
	// 绝对路径可能写的是工作目录的另一种拼法（符号链接）：解析后再比一次。
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		if rel, err := filepath.Rel(realRoot, resolved); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			return rel, true
		}
	}
	return "", false
}

// handleFileStat 是 file.stat 的 daemon 侧入口。
func handleFileStat(req wire.FileStatRequest, agentRoots ...string) wire.FileStatResponse {
	resp := wire.FileStatResponse{ReqID: req.ReqID, Status: wire.FileStatusError}
	if len(req.Paths) == 0 || len(req.Paths) > wire.MaxFileStatPaths {
		resp.Error = "invalid_paths"
		return resp
	}
	entries, err := statPathsInRoot(req.Root, req.WorkspacePolicy, req.Paths, agentRoots...)
	if err != nil {
		resp.Error = workspaceJailRejectMessage
		return resp
	}
	resp.Status, resp.Entries = wire.FileStatusOK, entries
	return resp
}

// cmdCtx 是异步处理一条下行请求用的上下文：链接活着就跟着它，单测不挂链接时用 Background。
func (l *RelayLink) cmdCtx() context.Context {
	if l.ctx != nil {
		return l.ctx
	}
	return context.Background()
}
