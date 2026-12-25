package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// managedRuntimeCommand is the production lock/resolve boundary. Start owns
// marker creation and releases this lease only after promotion (or failure).
func managedRuntimeCommand(ctx context.Context, vendor string, args ...string) (*managedCmd, error) {
	return managedRuntimeCommandWithBudget(ctx, ctx, vendor, args...)
}

func managedRuntimeCommandWithBudget(commandCtx, ctx context.Context, vendor string, args ...string) (*managedCmd, error) {
	if !isManagedAgentVendor(vendor) {
		return nil, errors.New("runtime_unavailable")
	}
	lockPath, ok := managedRuntimeLockPath(vendor)
	if !ok {
		return nil, errors.New("runtime_unavailable")
	}
	lock, err := lockRuntimeFile(ctx, lockPath, false, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errRuntimeMarkerFailed, err)
	}
	l, err := resolveManagedLaunch(vendor)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	c, err := l.command(commandCtx, args...)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	c.resolutionLock = lock
	return c, nil
}

func (c *managedCmd) closeResolutionLock() error {
	if c.resolutionLock == nil {
		return nil
	}
	err := c.resolutionLock.Close()
	c.resolutionLock = nil
	return err
}

// command copies argv and executes the absolute binary directly on every OS.
// Start applies the runtime environment filter after the caller configures the command.
func (l managedLaunch) command(ctx context.Context, args ...string) (*managedCmd, error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	argv := append(append([]string(nil), l.Prefix...), args...)
	l.Prefix = append([]string(nil), l.Prefix...)
	return &managedCmd{Cmd: taskEnvScrubbedCmd(newSysCmd(ctx, l.Exe, argv...)), launch: l, ctx: ctx, rename: os.Rename, processCTime: runtimeProcessCTime}, nil
}

func (l managedLaunch) validate() error {
	if !filepath.IsAbs(l.Exe) {
		return errors.New("runtime executable must be absolute")
	}
	switch l.Source {
	case dshSourceLocked, dshSourceRetained:
		if !runtimeRecordName(l.PairID) || len(l.Prefix) != 1 || !filepath.IsAbs(l.Prefix[0]) {
			return errors.New("incomplete managed runtime launch")
		}
		if _, err := runtimeSnapshotRoot(l.NodeDir, l.DSHDir); err != nil {
			return err
		}
		if filepath.Clean(l.Exe) != runtimeNodeExe(l.NodeDir, runtime.GOOS) || filepath.Clean(l.Prefix[0]) != runtimeDSHEntry(l.DSHDir) {
			return errors.New("runtime launch does not match directory snapshot")
		}
	case dshSourceStaging:
		if l.PairID != "" || !filepath.IsAbs(l.NodeDir) || l.Exe != runtimeNodeExe(l.NodeDir, runtime.GOOS) {
			return errors.New("invalid staging runtime launch")
		}
		if l.DSHDir == "" {
			if len(l.Prefix) != 0 {
				return errors.New("invalid Node-only runtime launch")
			}
		} else if !filepath.IsAbs(l.DSHDir) || len(l.Prefix) != 1 || l.Prefix[0] != runtimeDSHEntry(l.DSHDir) {
			return errors.New("invalid staging runtime entry")
		}
	case dshSourceVendor:
		// 归档里直接是一个可执行文件（Prefix 为空）；npm_tree 是「自带 Node + 一个脚本入口」（Prefix 一条）。
		// 入口必须落在 VendorDir 这个版本目录里：存活标记按它保留目录。
		if l.PairID != "" || l.NodeDir != "" || l.DSHDir != "" || len(l.Prefix) > 1 {
			return errors.New("vendor launch must be a bare executable or one script entry")
		}
		if !filepath.IsAbs(l.VendorDir) {
			return errors.New("vendor launch directory must be absolute")
		}
		entry := l.Exe
		if len(l.Prefix) == 1 {
			entry = l.Prefix[0]
		}
		if !filepath.IsAbs(entry) || !managedPathWithin(entry, l.VendorDir, runtime.GOOS) {
			return errors.New("vendor entry must be inside its version directory")
		}
	case dshSourceOverride:
		if len(l.Prefix) != 0 || l.PairID != "" || l.NodeDir != "" || l.DSHDir != "" {
			return errors.New("invalid override runtime launch")
		}
	default:
		return errors.New("unknown managed runtime source")
	}
	return nil
}

// withRuntimeKey checks the key generation and deadline around the actual
// OS Start while managedCmd owns the runtime lock and marker around that gate.
func (c *managedCmd) withRuntimeKey(key runtimeKeyResult) {
	if key.Identity.Source == "key" {
		for _, entry := range c.Cmd.Env {
			if strings.HasPrefix(entry, "DEEPSEEK_API_KEY=") || strings.HasPrefix(entry, dshSavedKeyEnv+"=") {
				c.ephemeralEnv = append(c.ephemeralEnv, entry)
			}
		}
	}
	key.Env = nil
	c.startProcess = func() error { return startRuntimeCommand(c.Cmd, key) }
}

func (c *managedCmd) Start() (err error) {
	defer clearEnvSecret(c.Cmd)
	defer func() { c.ephemeralEnv = nil }()
	start := c.Cmd.Start
	if c.startProcess != nil {
		start = c.startProcess
	}
	c.launchedAt = time.Now()
	if c.started {
		return errors.New("exec: already started")
	}
	defer func() {
		if closeErr := c.closeResolutionLock(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if err := c.launch.validate(); err != nil {
		return err
	}
	envRoot := managedEnvironmentRoot()
	if c.launch.Source == dshSourceLocked || c.launch.Source == dshSourceRetained {
		envRoot = filepath.Dir(filepath.Dir(filepath.Dir(c.launch.NodeDir)))
	}
	c.Cmd.Env = managedRuntimeEnvironment(c.Cmd.Environ(), envRoot, runtime.GOOS, c.ephemeralEnv)
	// Cmd.Environ does not update PWD when Env is already explicit. Preserve
	// the caller's logical workspace path, including macOS /var symlinks.
	if c.Cmd.Dir != "" {
		c.Cmd.Env = envWith(c.Cmd.Env, map[string]string{"PWD": c.Cmd.Dir})
	}
	c.envNames = envVarNames(c.Cmd.Env)
	formal := c.launch.Source == dshSourceLocked || c.launch.Source == dshSourceRetained
	vendor := c.launch.Source == dshSourceVendor
	if !formal && !vendor {
		err = start()
		c.started = err == nil
		return err
	}
	var rt string
	if vendor {
		rt = filepath.Dir(filepath.Clean(c.launch.VendorDir))
	} else if rt, err = runtimeSnapshotRoot(c.launch.NodeDir, c.launch.DSHDir); err != nil {
		return err
	}
	lock, err := lockRuntimeFile(c.ctx, filepath.Join(rt, ".lock"), false, true)
	if err != nil {
		return fmt.Errorf("%w: %w", errRuntimeMarkerFailed, err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if vendor {
		c.marker, err = writeVendorPending(rt, c.launch.VendorDir)
	} else {
		c.marker, err = writeRuntimePending(rt, c.launch.PairID, runtimeInUseRecord{NodeDir: c.launch.NodeDir, DSHDir: c.launch.DSHDir})
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errRuntimeMarkerFailed, err)
	}
	if err = start(); err != nil {
		return errors.Join(err, c.removeMarker())
	}
	c.started = true
	stamp, err := c.processCTime(c.Cmd.Process.Pid)
	if err == nil {
		next := filepath.Join(filepath.Dir(c.marker), fmt.Sprintf("%d-%d", c.Cmd.Process.Pid, stamp))
		err = c.rename(c.marker, next)
		if err == nil && vendor {
			c.marker = next
			// 与 DSH 同理：放锁之前读回提升后的标记，确认身份对得上，GC 用的是同一套读取与存活判定。
			var marker vendorMarker
			var live bool
			if marker, err = readVendorMarker(rt, next); err == nil {
				if live, err = marker.Live(time.Now(), runtimeProcessCTime); err == nil && !live {
					err = errors.New("runtime marker process identity changed")
				}
			}
			if err == nil {
				return nil
			}
		} else if err == nil {
			c.marker = next
			// Verify the persisted generation snapshot and PID identity before
			// releasing the launch lock. GC uses the same reader/liveness primitive.
			var markers []runtimeMarker
			markers, err = readRuntimeMarkers(rt, next)
			found := false
			if err == nil {
				for _, marker := range markers {
					if marker.Path != next {
						continue
					}
					found = true
					if marker.Record.NodeDir != c.launch.NodeDir || marker.Record.DSHDir != c.launch.DSHDir {
						err = errors.New("runtime marker snapshot changed")
						break
					}
					var live bool
					live, err = marker.Live(time.Now(), runtimeProcessCTime)
					if err == nil && !live {
						err = errors.New("runtime marker process identity changed")
					}
					break
				}
				if !found {
					err = errors.New("runtime marker missing after promotion")
				}
			}
			if err == nil {
				return nil
			}
		}
	}
	// A failed promotion must never release an unmarked live process. Keep the
	// shared lock while killing/reaping, then remove pending and report the code.
	killErr := c.Cmd.Process.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	_ = c.Cmd.Wait()
	c.waited = true
	return errors.Join(fmt.Errorf("%w: %w", errRuntimeMarkerFailed, err), killErr, c.removeMarker())
}

func (c *managedCmd) removeMarker() error {
	if c.marker == "" {
		return nil
	}
	err := os.Remove(c.marker)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil {
		c.marker = ""
		return nil
	}
	return fmt.Errorf("%w: %w", errRuntimeMarkerFailed, err)
}

func (c *managedCmd) Wait() error {
	if !c.started {
		return errors.New("exec: not started")
	}
	if c.waited {
		return errors.New("exec: Wait was already called")
	}
	c.waited = true
	waitErr := c.Cmd.Wait()
	runtimeProcessExited(c.launch, c.launchedAt, waitErr)
	if cleanupErr := c.removeMarker(); cleanupErr != nil {
		return errors.Join(waitErr, cleanupErr)
	}
	return waitErr
}

func (c *managedCmd) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}

func (c *managedCmd) Output() ([]byte, error) {
	if c.Cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var stdout bytes.Buffer
	var bounded *limitedBuffer
	if c.outputLimit > 0 {
		bounded = &limitedBuffer{limit: c.outputLimit}
		c.Cmd.Stdout = bounded
	} else {
		c.Cmd.Stdout = &stdout
	}
	captureStderr := c.Cmd.Stderr == nil
	if captureStderr {
		c.Cmd.Stderr = new(bytes.Buffer)
	}
	err := c.Run()
	var exitErr *exec.ExitError
	if captureStderr && errors.As(err, &exitErr) {
		exitErr.Stderr = append([]byte(nil), c.Cmd.Stderr.(*bytes.Buffer).Bytes()...)
	}
	if bounded != nil {
		if bounded.over {
			err = errors.Join(err, errors.New("runtime output limit exceeded"))
		}
		return bounded.Bytes(), err
	}
	return stdout.Bytes(), err
}

// envVarNames 取环境变量名（去掉值），排好序；只用于诊断日志。
func envVarNames(env []string) []string {
	names := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}
