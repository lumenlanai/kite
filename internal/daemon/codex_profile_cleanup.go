package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

// Only our reserved numeric filenames are eligible. New profiles carry the
// daemon PID so another live daemon's assets survive startup cleanup. Legacy
// files have no owner PID; remove them only if process arguments can prove that
// no live CLI references that profile. Unknown ownership is preserved.
func cleanupOrphanCodexProfiles(ctx context.Context, dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	removed := 0
	var failures []error
	var legacyRefs map[string]bool
	var legacyErr error
	legacyScanned := false
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".config.toml") {
			continue
		}
		prefix := "kite-readonly-"
		if strings.HasPrefix(e.Name(), "kite-trust-") {
			prefix = "kite-trust-"
		} else if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		stem := strings.TrimSuffix(strings.TrimPrefix(e.Name(), prefix), ".config.toml")
		owner, random, hasOwner := strings.Cut(stem, "-")
		if prefix == "kite-trust-" && !hasOwner {
			continue
		}
		if !hasOwner {
			random = owner
		}
		if _, parseErr := strconv.ParseUint(random, 10, 64); parseErr != nil {
			continue
		}
		if hasOwner {
			pid, parseErr := strconv.ParseInt(owner, 10, 32)
			if parseErr != nil || pid <= 0 {
				continue
			}
			alive, probeErr := process.PidExistsWithContext(ctx, int32(pid))
			if probeErr != nil {
				failures = append(failures, probeErr)
				continue
			}
			if alive {
				continue
			}
		} else {
			if !legacyScanned {
				legacyRefs, legacyErr = codexProfileProcessReferences(ctx)
				legacyScanned = true
			}
			if legacyErr != nil {
				continue
			}
			profile := strings.TrimSuffix(e.Name(), ".config.toml")
			if legacyRefs[profile] {
				continue
			}
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) {
			failures = append(failures, err)
		} else {
			removed++
		}
	}
	if legacyErr != nil {
		failures = append(failures, legacyErr)
	}
	return removed, errors.Join(failures...)
}

func codexProfileProcessReferences(ctx context.Context) (map[string]bool, error) {
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		return nil, err
	}
	refs := make(map[string]bool)
	for _, p := range processes {
		args, err := p.CmdlineSliceWithContext(ctx)
		if err != nil { // A process may exit while scanning. Other failures cannot prove absence.
			alive, aliveErr := process.PidExistsWithContext(ctx, p.Pid)
			if aliveErr != nil || alive {
				return nil, err
			}
			continue
		}
		for i, arg := range args {
			if (arg == "--profile" || arg == "-p") && i+1 < len(args) {
				refs[args[i+1]] = true
			}
			if name, ok := strings.CutPrefix(arg, "--profile="); ok {
				refs[name] = true
			}
		}
	}
	return refs, nil
}
