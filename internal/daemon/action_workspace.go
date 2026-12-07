package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// resolveActionWorkspace is the daemon-authoritative workspace/git identity boundary. All git
// commands use fixed argv (no shell); relay receives only a fingerprint of the common git dir.
func resolveActionWorkspace(
	req wire.ActionWorkspaceResolveRequest,
) (canonicalWorkspace, canonicalGitRef, repoFingerprint string, err error) {
	canonicalWorkspace, err = canonicalWorkspaceForCommand(req.Workspace, req.WorkspacePolicy)
	if err != nil {
		return "", "", "", err
	}
	gitRef := strings.TrimSpace(req.GitRef)
	if gitRef == "" {
		return canonicalWorkspace, "", "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	refOutput, commandErr := newSysCmd(
		ctx, "git", "-C", canonicalWorkspace, "check-ref-format", "--branch", gitRef,
	).CombinedOutput()
	if commandErr != nil {
		return "", "", "", errors.New("invalid git ref: " + strings.TrimSpace(string(refOutput)))
	}
	canonicalGitRef = strings.TrimSpace(string(refOutput))
	if canonicalGitRef == "" {
		return "", "", "", errors.New("invalid git ref")
	}
	commonRaw, commandErr := newSysCmd(
		ctx, "git", "-C", canonicalWorkspace, "rev-parse", "--git-common-dir",
	).Output()
	if commandErr != nil {
		return "", "", "", errors.New("workspace is not a git repository")
	}
	commonDir := strings.TrimSpace(string(commonRaw))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(canonicalWorkspace, commonDir)
	}
	commonDir, err = filepath.Abs(commonDir)
	if err != nil {
		return "", "", "", err
	}
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil {
		return "", "", "", err
	}
	digest := sha256.Sum256([]byte(commonDir))
	return canonicalWorkspace, canonicalGitRef, hex.EncodeToString(digest[:]), nil
}
