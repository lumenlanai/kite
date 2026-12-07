package daemon

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The design's binary inspection establishes StopFailure in 2.1.314. Older,
// malformed and prerelease versions fail closed. RG-CLAUDE-STOPFAILURE must
// confirm this floor before rollout; do not lower it on the strength of a fixture.
var claudeStopFailureVersion = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?: \(Claude Code\))?$`)

func stopFailureHooksSupported(version string) bool {
	m := claudeStopFailureVersion.FindStringSubmatch(strings.TrimSpace(version))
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
	return v[0] > 2 || v[0] == 2 && (v[1] > 1 || v[1] == 1 && v[2] >= 314)
}

func claudeStopFailureForBin(ctx context.Context, bin, workspace string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := agentExecCmd(ctx, bin, []string{"--version"})
	cmd.Dir = workspace
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	return err == nil && stopFailureHooksSupported(string(out))
}
