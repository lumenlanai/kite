package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

var errWorkspacePolicyMissing = errors.New("relay 未协商 canonical workspace jail")

// canonicalWorkspacePath returns the actual directory used as cmd.Dir/file root. Unlike the old
// existence-only validation, it resolves symlinks and returns the canonical absolute path so a
// request cannot pass a check on one spelling and execute through another. Callers must discard
// the request spelling and use this return value for every subsequent exec/filesystem operation.
//
// Threat boundary: this closes remote scope escapes through pre-existing symlinks. A process that
// already runs locally as the daemon UID can still rename/replace a canonical path between this
// check and a later portable os/exec call. Cross-platform Go has no single openat2/handle-relative
// primitive for every operation here; that same-UID local attacker already has direct access to
// these files and is outside the remote credential-scope isolation boundary.
func canonicalWorkspacePath(workspace string) (string, error) {
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return "", fmt.Errorf("工作区为空")
	}
	if workspace == "~" || strings.HasPrefix(workspace, "~/") || strings.HasPrefix(workspace, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("工作区 home 不可解析: %q", workspace)
		}
		if workspace == "~" {
			workspace = home
		} else {
			workspace = filepath.Join(home, workspace[2:])
		}
	}
	if !filepath.IsAbs(workspace) {
		return "", fmt.Errorf("工作区须为绝对路径: %q", workspace)
	}
	real, err := filepath.EvalSymlinks(filepath.Clean(workspace))
	if err != nil {
		return "", fmt.Errorf("工作区不可访问: %q（%v）", workspace, err)
	}
	real, err = filepath.Abs(real)
	if err != nil {
		return "", fmt.Errorf("工作区绝对路径解析失败: %q", workspace)
	}
	real = filepath.Clean(real)
	info, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("工作区不可访问: %q（%v）", workspace, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("工作区不是目录: %q", workspace)
	}
	return real, nil
}

// canonicalWorkspaceWithinPolicy applies relay's effective roots. A missing policy is never
// unrestricted: production dispatch rejects it as an old-relay compatibility boundary. A nil
// AllowedRoots inside a present policy is the only unrestricted representation.
func canonicalWorkspaceWithinPolicy(workspace string, policy *wire.WorkspacePolicy) (string, error) {
	if policy == nil {
		return "", errWorkspacePolicyMissing
	}
	candidate, err := canonicalWorkspacePath(workspace)
	if err != nil {
		return "", err
	}
	if policy.AllowedRoots == nil {
		return candidate, nil
	}
	if len(policy.AllowedRoots) == 0 {
		return "", fmt.Errorf("工作区未获 relay scope 授权")
	}
	canonicalRoots := make([]string, 0, len(policy.AllowedRoots))
	for _, root := range policy.AllowedRoots {
		canonicalRoot, rootErr := canonicalWorkspacePath(root)
		if rootErr != nil {
			// A restricted root that cannot be resolved must never disappear into an implicit
			// unrestricted/partial policy. Fail the whole decision closed.
			return "", fmt.Errorf("受限工作区根不可解析")
		}
		canonicalRoots = append(canonicalRoots, canonicalRoot)
	}
	for _, root := range canonicalRoots {
		if canonicalPathContained(root, candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("工作区逃逸出 relay 授权根")
}

// canonicalWorkspaceForCommand keeps local-only/direct supervisor uses working while production
// relay dispatch separately requires a negotiated non-nil policy. Whenever a policy is present,
// containment is mandatory and the returned canonical path must be used for the operation.
func canonicalWorkspaceForCommand(workspace string, policy *wire.WorkspacePolicy) (string, error) {
	if policy == nil {
		return canonicalWorkspacePath(workspace)
	}
	return canonicalWorkspaceWithinPolicy(workspace, policy)
}

func canonicalPathContained(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}
