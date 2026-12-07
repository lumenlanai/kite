package daemon

import (
	"context"
)

// Compile-only references keep the reserved N2/N3 types visible to unused
// analysis without adding production calls, function implementations, runtime
// tests, lint exclusions or deadcode baseline entries. Behavioral contract
// tests move with their first production implementation per the host ruling.
const _ = dshSourceStaging

var (
	_ runtimePairRecord
	_ runtimeInUseRecord
	_ stagingLaunchConstructor
	_ managedLaunchCommander
	_ managedCmdLifecycle
)

// stagingLaunchConstructor freezes stagingLaunch(nodeDir, dshDir) for N2/N3.
// L7 must use that constructor, with Source=staging and PairID empty. Exe is
// <nodeDir>/bin/node (Windows: <nodeDir>/node.exe); Prefix is the absolute
// <dshDir>/node_modules/@deepseek-ai/dsh/lib/bin.js, or empty for a Node-only
// check. The installer holds install.lock throughout construction/Start/Wait.
// No formal pair record or in-use marker is read or written for staging.
type stagingLaunchConstructor func(nodeDir, dshDir string) managedLaunch

// managedLaunchCommander freezes managedLaunch.command for N3.
// All sources execute Exe directly with a copied Prefix followed by args, never
// cmd.exe. Use the existing hidden-window factory (Windows: CREATE_NO_WINDOW
// and HideWindow), on top of taskEnvScrubbedCmd or ptyEnv.
//
// Remove KITE_DAEMON_AGENTS_DIR and KITE_DSH_BIN; filter PATH entries
// inside <agents> using Clean/EvalSymlinks (literal Clean fallback on errors,
// Windows path and variable names case-insensitive). Other variables containing
// <agents> have those path-list entries removed, or the whole variable removed
// when indivisible. Do not add NODE/npm_node_execpath/NODE_PATH pointing to the
// bundled Node. Preserve remaining HOME/USERPROFILE, locale, terminal, proxy,
// NODE_OPTIONS, enterprise CA and user configuration. Append ephemeralEnv last,
// unchanged. These rules do not alter daemon/child environments in N0.
//
// locked/retained: callers take rt/.lock shared BEFORE resolveManagedLaunch
// and hold it through Start. Start also holds rt/.lock shared, writes a pending marker BEFORE
// spawning with the actual NodeDir/DSHDir snapshot, renames it to PID-ctime
// after Start, then releases the lock. Marker failure returns
// runtime_marker_failed and leaves no unmarked live process. Wait removes the
// marker on success, nonzero exit and cancellation.
// staging: no marker or pair I/O; caller holds install.lock through Wait.
// override: no markers; resolveOverride enforces that the resolved executable is outside rt.
type managedLaunchCommander interface {
	command(ctx context.Context, args ...string) (*managedCmd, error)
}

// managedCmdLifecycle freezes the methods N3 must implement on *managedCmd.
// Run is Start+Wait; Output captures stdout and reports nonzero exit/stderr
// consistently with exec.Cmd.Output while retaining marker cleanup.
type managedCmdLifecycle interface {
	Start() error
	Wait() error
	Run() error
	Output() ([]byte, error)
}
