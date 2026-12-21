package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
)

// Local archive uploads accept the session workspace, its repository worktrees and the
// configured worktree root (KITE_DAEMON_WORKTREE_ROOT, default ~/worktree).
// Relative paths always use the session workspace. Hidden paths, traversal,
// symlink escapes, special files and oversized files fail before reading bytes.
// Only ordinary files below a root-level .kite-uploads directory are exempt from hidden-path rejection.

const dossierUploadsDir = ".kite-uploads"

var errDossierLocalFileTooLarge = errors.New("doc_too_large")

// readDossierLocalFile reads an archive upload. The allowed roots are the session
// workspace, the other worktrees of its git repository and worktreeRoot. A worktreeRoot
// which is empty, cannot be resolved or is too broad or sensitive (see usableDossierWorktreeRoot) grants nothing. Every root goes through the same
// hidden-path, traversal and symlink checks.
func readDossierLocalFile(root, worktreeRoot, path string) ([]byte, error) {
	worktreeRoot = usableDossierWorktreeRoot(worktreeRoot) // validated once; grant and error text share it
	extraRoots := dossierRepositoryWorktrees(root)
	if worktreeRoot != "" {
		extraRoots = append(extraRoots, worktreeRoot)
	}
	f, err := openDossierLocalFile(root, path, dossierLocalFileMax, extraRoots...)
	if err != nil {
		if err.Error() == "doc_local_path_outside_roots" {
			return nil, dossierOutsideRootsErr(root, worktreeRoot)
		}
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, dossierLocalFileMax+1))
	if err != nil {
		return nil, err
	}
	if len(data) > dossierLocalFileMax {
		return nil, errDossierLocalFileTooLarge
	}
	return data, nil
}

func openDossierLocalFile(root, path string, maxBytes int64, extraRoots ...string) (*os.File, error) {
	rel := strings.TrimSpace(path)
	if rel == "" || strings.ContainsRune(rel, 0) {
		return nil, errors.New("doc_local_path_invalid")
	}
	// Reject before Clean: even a path which returns inside its root cannot use .. .
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return nil, errors.New("doc_local_path_traversal: 路径里有「..」，不能跳出允许的目录")
		}
	}
	// An absolute path is judged below, relative to the root that contains it: a root
	// which itself lives under a dot-directory is still a legitimate root.
	if !filepath.IsAbs(rel) {
		if seg := dossierHiddenSegment(rel, true); seg != "" {
			return nil, dossierSensitiveErr(rel, rel, seg)
		}
	}
	if filepath.VolumeName(rel) != "" && !filepath.IsAbs(rel) {
		return nil, errors.New("doc_local_path_invalid")
	}
	realRoot, err := canonicalWorkspacePath(root)
	if err != nil {
		return nil, fmt.Errorf("doc_local_workspace_unavailable: %w", err)
	}
	target := rel
	if !filepath.IsAbs(target) {
		target = filepath.Join(realRoot, rel)
	}
	target = filepath.Clean(target)
	abs, err := resolveLongestExisting(target)
	if err != nil {
		return nil, fmt.Errorf("doc_local_path_unavailable: %w", err)
	}
	var roots []dossierLocalRoot
	for _, candidate := range append([]string{root}, extraRoots...) {
		if candidate == "" {
			continue
		}
		candidateAbs, absErr := filepath.Abs(candidate)
		canonical, canonicalErr := canonicalWorkspacePath(candidate)
		if absErr == nil && canonicalErr == nil {
			roots = append(roots, dossierLocalRoot{canonical: canonical, spelling: candidateAbs})
		}
	}
	matchedRoot, spellingRoot := dossierLocalRootForPath(target, abs, roots)
	allowed := matchedRoot != "" && canonicalPathContained(matchedRoot, abs)
	if allowed {
		// Preserve hidden segments in both spellings: resolving a .hidden link
		// to an ordinary file must not erase the reason to reject it.
		innerTarget, targetErr := filepath.Rel(spellingRoot, target)
		innerAbs, absRelErr := filepath.Rel(matchedRoot, abs)
		if targetErr != nil || absRelErr != nil {
			return nil, errors.New("doc_local_path_sensitive")
		}
		if seg := dossierHiddenSegment(innerTarget, true); seg != "" {
			return nil, dossierSensitiveErr(innerTarget, innerTarget, seg)
		}
		if seg := dossierHiddenSegment(innerAbs, true); seg != "" {
			return nil, dossierSensitiveErr(innerTarget, innerAbs, seg)
		}
	}
	if !allowed {
		// Outside every root. A path that also names credentials keeps the more specific reason.
		if seg := dossierHiddenSegment(abs, false); seg != "" {
			return nil, dossierSensitiveErr(target, abs, seg)
		}
		if seg := dossierHiddenSegment(target, false); seg != "" {
			return nil, dossierSensitiveErr(target, target, seg)
		}
		return nil, errors.New("doc_local_path_outside_roots")
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return nil, fmt.Errorf("doc_local_file_not_found: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("doc_local_file_not_regular: 只能读普通文件（目录、管道、设备都不行）：%s", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: 文件超过 %d MiB 上限", errDossierLocalFileTooLarge, maxBytes>>20)
	}
	f, err := openNoBlock(abs)
	if err != nil {
		return nil, fmt.Errorf("doc_local_file_open_failed: %w", err)
	}
	// 打开的必须还是刚才检查过的那个普通文件（检查之后被换成 FIFO / 别的文件就拒）。
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = f.Close()
		return nil, errors.New("doc_local_file_changed")
	}
	return f, nil
}

// dossierOutsideRootsErr keeps the doc_local_path_outside_roots code and names the
// directories on this computer where the file can be put.
func dossierOutsideRootsErr(root, usableWorktreeRoot string) error {
	if usableWorktreeRoot != "" {
		return fmt.Errorf("doc_local_path_outside_roots: %s", agenttext.T(agenttext.ZH, "doc.local_outside_roots_worktree", agenttext.P{"workspace": root, "worktree": usableWorktreeRoot}))
	}
	return fmt.Errorf("doc_local_path_outside_roots: %s", agenttext.T(agenttext.ZH, "doc.local_outside_roots", agenttext.P{"workspace": root}))
}

// usableDossierWorktreeRoot returns the configured worktree root when it may be granted, otherwise "".
// It is refused (as if unconfigured) when, spelled or after resolving symlinks, it is a filesystem or
// volume root, the home directory or one of its ancestors, or has a hidden / credential segment.
func usableDossierWorktreeRoot(configured string) string {
	if configured == "" || !filepath.IsAbs(configured) {
		return ""
	}
	spelled := filepath.Clean(configured)
	real, err := canonicalWorkspacePath(spelled)
	if err != nil {
		return ""
	}
	paths := []string{spelled, real}
	for _, p := range paths {
		if strings.Trim(p[len(filepath.VolumeName(p)):], `/\`) == "" || filepath.Dir(p) == p || dossierHiddenSegment(p, false) != "" {
			return ""
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homes := []string{filepath.Clean(home)}
		if resolved, err := filepath.EvalSymlinks(home); err == nil {
			homes = append(homes, filepath.Clean(resolved))
		}
		for _, h := range homes {
			for _, p := range paths {
				if canonicalPathContained(p, h) {
					return ""
				}
			}
		}
	}
	return spelled
}

type dossierLocalRoot struct {
	canonical string
	spelling  string
}

// Keep the original root order, including session roots nested under another
// allowed repository. For each root, retain explicit spelling grants and then
// recognize equivalent aliases without granting an escape through another root.
func dossierLocalRootForPath(target, resolved string, roots []dossierLocalRoot) (canonical, spelling string) {
	var spellings []string
	for i, root := range roots {
		if !canonicalPathContained(root.canonical, resolved) {
			continue
		}
		if canonicalPathContained(root.spelling, target) {
			return root.canonical, root.spelling
		}
		if canonicalPathContained(root.canonical, target) {
			return root.canonical, root.canonical
		}
		if spellings == nil {
			spellings = make([]string, len(roots))
			for spellingRoot := target; ; {
				resolvedRoot, resolveErr := filepath.EvalSymlinks(spellingRoot)
				if resolveErr == nil {
					for j, candidate := range roots {
						if resolvedRoot == candidate.canonical {
							// Retain hidden self-links in this root's suffix.
							spellings[j] = spellingRoot
						}
					}
				}
				parent := filepath.Dir(spellingRoot)
				if parent == spellingRoot {
					break
				}
				spellingRoot = parent
			}
		}
		if spellings[i] == "" {
			continue
		}
		escaped := false
		for j, enclosing := range spellings {
			if enclosing != "" && canonicalPathContained(enclosing, spellings[i]) && !canonicalPathContained(roots[j].canonical, root.canonical) {
				escaped = true
				break
			}
		}
		if !escaped {
			return root.canonical, spellings[i]
		}
	}
	return "", ""
}

func dossierHiddenSegment(path string, rootRelative bool) string {
	first := true
	for _, seg := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." {
			continue
		}
		exempt := rootRelative && first && seg == dossierUploadsDir
		first = false
		if !exempt && (strings.HasPrefix(seg, ".") || strings.EqualFold(seg, "AppData")) {
			return seg
		}
	}
	return ""
}

func dossierSensitiveErr(spelled, resolved, seg string) error {
	reason := fmt.Sprintf("「%s」是隐藏目录，可能存放凭据，不能读取", seg)
	if strings.EqualFold(seg, "AppData") {
		reason = fmt.Sprintf("「%s」是系统应用数据目录，不能读取", seg)
	}
	if seg == dossierUploadsDir {
		reason = "「.kite-uploads」不在对话工作区根下，不能读取"
	}
	if spelled != resolved {
		return fmt.Errorf("doc_local_path_sensitive: 「%s」实际指向「%s」，其中%s", spelled, filepath.ToSlash(resolved), reason)
	}
	return fmt.Errorf("doc_local_path_sensitive: 路径里的%s；对话附件目录 .kite-uploads 下的普通文件可以", reason)
}

func resolveDossierWorktreeRoot(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("doc_worktree_root_unavailable: %w", err)
		}
		return filepath.Join(home, "worktree"), nil
	}
	if !filepath.IsAbs(configured) {
		return "", errors.New("doc_worktree_root_must_be_absolute")
	}
	return filepath.Clean(configured), nil
}

// Discover only this repository's registered worktrees. Failure grants no extra roots;
// non-git workspaces can still upload their own ordinary files. NUL records preserve
// spaces, newlines and Git quoting characters in paths. Never invoke a shell.
func dossierRepositoryWorktrees(workspace string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := newSysCmd(ctx, "git", "--no-optional-locks", "-C", workspace, "worktree", "list", "--porcelain", "-z").Output()
	if err != nil {
		return nil
	}
	var roots []string
	for _, record := range strings.Split(string(out), "\x00\x00") {
		var path string
		bare := false
		for _, field := range strings.Split(record, "\x00") {
			if strings.HasPrefix(field, "worktree ") {
				path = strings.TrimPrefix(field, "worktree ")
			}
			if field == "bare" {
				bare = true
			}
		}
		if path != "" && !bare && filepath.IsAbs(path) {
			roots = append(roots, path)
		}
	}
	return roots
}
