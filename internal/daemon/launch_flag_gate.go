package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/wire"
)

const flagRefusalWindow = 10 * time.Second
const launchFlagRefused = "launch_flag_refused"

var (
	launchSemver        = regexp.MustCompile(`[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?`)
	unknownClaudeFlag   = regexp.MustCompile(`(?m)^\s*(?:error: )?unknown option '(--[^']+)'\s*$`)
	unexpectedCodexFlag = regexp.MustCompile(`(?m)^\s*(?:error: )?unexpected argument '([^']+)'`)
	managedClaudeFlag   = regexp.MustCompile(`(?m)^\s*(?:error: )?['"]?(--[a-zA-Z0-9-]+)['"]? is disabled by your organization's managed settings \(disableSideloadFlags\)`)
)

type flagGate struct {
	arg        string
	minVersion string
	refused    []*regexp.Regexp
	unapplied  string
	takesValue bool
}

type flagRefusalKey struct {
	bin, version, arg string
}

type flagRefusalEntry struct {
	reason  string
	expires time.Time
}

var launchRefusalCache sync.Map

type launchVersionKey struct {
	bin      string
	prefix   string
	size     int64
	modified time.Time
}

var launchVersionCache sync.Map

type launchFlags struct {
	gates                    []flagGate
	bin, version, schemaFlag string
	requiresTools            bool
}

func newLaunchFlags(ctx context.Context, row agentRow, bin string, prefix []string, dir, reportedVersion string, requiredTools bool, schemaFlag string) launchFlags {
	flags := launchFlags{gates: row.flagGates, bin: bin, requiresTools: requiredTools, schemaFlag: schemaFlag}
	if len(flags.gates) == 0 || bin == "" {
		return flags
	}
	flags.bin, flags.version = launchBinVersion(ctx, bin, prefix, dir, reportedVersion)
	return flags
}

// launchBinVersion ties a probe to the same binary and managed launcher prefix
// used for the session or one-shot invocation.
func launchBinVersion(ctx context.Context, bin string, prefix []string, dir, reportedVersion string) (string, string) {
	resolvedBin := bin
	if resolved, err := exec.LookPath(bin); err == nil {
		resolvedBin = resolved
	}
	if resolved, err := filepath.EvalSymlinks(resolvedBin); err == nil {
		resolvedBin = resolved
	}
	raw := reportedVersion
	if raw == "" {
		if stat, err := os.Stat(resolvedBin); err == nil {
			cacheKey := launchVersionKey{bin: resolvedBin, prefix: strings.Join(prefix, "\x00"), size: stat.Size(), modified: stat.ModTime()}
			if known, ok := launchVersionCache.Load(cacheKey); ok {
				raw = known.(string)
			} else {
				probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				cmd := agentExecCmd(probeCtx, bin, append(append([]string(nil), prefix...), "--version"))
				cmd.Dir = dir
				cmd.WaitDelay = 250 * time.Millisecond
				configureShimCommandLine(cmd)
				line, runErr := cmd.Output()
				cancel()
				if runErr == nil {
					raw = strings.TrimSpace(string(line))
					launchVersionCache.Store(cacheKey, raw)
				}
			}
		}
	}
	version := "v" + launchSemver.FindString(raw)
	if !semver.IsValid(version) {
		version = ""
	}
	return resolvedBin, version
}

func (f launchFlags) required(gate flagGate) bool {
	return f.requiresTools && gate.unapplied == "kite_tools" ||
		f.schemaFlag != "" && gate.arg == f.schemaFlag
}

func findLaunchFlag(argv []string, arg string) int {
	for i, word := range argv {
		if word == "--" {
			break
		}
		if word == arg || strings.HasPrefix(word, arg+"=") {
			return i
		}
	}
	return -1
}

func removeLaunchFlag(argv []string, gate flagGate) []string {
	out := append([]string(nil), argv...)
	for {
		at := findLaunchFlag(out, gate.arg)
		if at < 0 {
			return out
		}
		end := at + 1
		if gate.takesValue && out[at] == gate.arg && end < len(out) {
			end++
		}
		out = append(out[:at], out[end:]...)
	}
}

func (f launchFlags) blockReason(gate flagGate) string {
	if f.version != "" && gate.minVersion != "" && semver.Compare(f.version, "v"+gate.minVersion) < 0 {
		return "version_too_old"
	}
	if f.version == "" {
		return ""
	}
	if key := (flagRefusalKey{f.bin, f.version, gate.arg}); f.bin != "" {
		if raw, ok := launchRefusalCache.Load(key); ok {
			entry := raw.(flagRefusalEntry)
			if entry.expires.IsZero() || entry.expires.After(time.Now()) {
				return entry.reason
			}
			launchRefusalCache.CompareAndDelete(key, entry)
		}
	}
	return ""
}

func (f launchFlags) filter(argv []string) ([]string, []wire.UnappliedDetail, string) {
	var details []wire.UnappliedDetail
	for _, gate := range f.gates {
		if findLaunchFlag(argv, gate.arg) < 0 {
			continue
		}
		if reason := f.blockReason(gate); reason != "" {
			details = append(details, wire.UnappliedDetail{Code: gate.unapplied, Reason: reason})
			if f.required(gate) {
				return argv, details, gate.arg
			}
			argv = removeLaunchFlag(argv, gate)
		}
	}
	return argv, details, ""
}

func (f launchFlags) refused(argv []string, tail string) (flagGate, string) {
	for _, gate := range f.gates {
		if findLaunchFlag(argv, gate.arg) < 0 {
			continue
		}
		for _, pattern := range gate.refused {
			for _, match := range pattern.FindAllStringSubmatch(tail, -1) {
				if len(match) < 2 || match[1] != gate.arg {
					continue
				}
				reason := "unknown_option"
				entry := flagRefusalEntry{reason: reason}
				if pattern == managedClaudeFlag {
					reason = "managed_refused"
					entry = flagRefusalEntry{reason: reason, expires: time.Now().Add(5 * time.Minute)}
				}
				if f.version != "" && f.bin != "" {
					launchRefusalCache.Store(flagRefusalKey{f.bin, f.version, gate.arg}, entry)
				}
				return gate, reason
			}
		}
	}
	return flagGate{}, ""
}
