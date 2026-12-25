package daemon

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Older, malformed and prerelease versions fail closed.
var claudeReleaseVersion = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?: \(Claude Code\))?$`)

func claudeVersionAtLeast(version string, major, minor, patch int) bool {
	m := claudeReleaseVersion.FindStringSubmatch(strings.TrimSpace(version))
	if m == nil {
		return false
	}
	var v [3]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return false
		}
		v[i] = n
	}
	return slices.Compare(v[:], []int{major, minor, patch}) >= 0
}

// The design's binary inspection establishes StopFailure in 2.1.314. RG-CLAUDE-STOPFAILURE must
// confirm this floor before rollout; do not lower it on the strength of a fixture.
func stopFailureHooksSupported(version string) bool { return claudeVersionAtLeast(version, 2, 1, 314) }

// permissionWaitEnabled：授权钩子能否接住确认框。只在 Linux 上实测过 2.1.358 起钩子等待时终端框照常可用；
// macOS 与 Windows 未实测，走原来的识别路径。
func permissionWaitEnabled(goos, version string) bool {
	return goos == "linux" && claudeVersionAtLeast(version, 2, 1, 358)
}

// claudeVersionForBin 跑一次 --version；读不出返回空串（按不支持处理）。
func claudeVersionForBin(ctx context.Context, bin, workspace string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := agentExecCmd(ctx, bin, []string{"--version"})
	cmd.Dir = workspace
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}
