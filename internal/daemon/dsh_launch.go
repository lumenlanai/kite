package daemon

import (
	"context"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

const (
	dshSourceStaging = "staging"
	// dshSourceVendor 是安装表里非 DSH 那几家的受管前缀：入口在 VendorDir 这一个版本目录里，
	// 没有 node/bundle 配对；启动时在 <root>/.inuse/ 下写存活标记，回收只删没人引用的版本目录。
	dshSourceVendor = "vendor"
)

// managedLaunch describes a launch snapshot, not a request to re-resolve current.
// NodeDir and DSHDir are absolute generation directories; markers must retain
// these exact directories even after repair changes a pair's on-disk record.
// Source is locked | retained | staging | override. N3 wires L1–L7 to this API.
type managedLaunch struct {
	RuntimeVersion string
	NodeVersion    string

	Exe     string
	Prefix  []string
	PairID  string
	NodeDir string
	DSHDir  string
	Source  string
	// VendorDir 是 vendor 来源的版本目录快照（绝对路径）；存活标记引用的就是它。
	VendorDir string
}

// resolveManagedLaunch reads a runtime snapshot. Callers hold rt/.lock shared
// before entering this function and transfer that lock to the managed command.
func resolveManagedLaunch(vendor string) (managedLaunch, error) {
	if !isManagedAgentVendor(vendor) {
		return managedLaunch{}, errRuntimeUnavailable
	}
	if wire.VendorOf(vendor) != agents.SelfVendor {
		return resolveVendorManagedLaunch(vendor)
	}
	m := dshManaged()
	if m == nil {
		return managedLaunch{}, errRuntimeUnavailable
	}
	if m.beforeRuntimeResolve != nil {
		m.beforeRuntimeResolve()
	}
	if override := m.env(dshBinEnv); override != "" {
		r, err := m.resolveOverride(override)
		if err != nil {
			return managedLaunch{}, err
		}
		return managedLaunch{Exe: r.Path, Source: r.Source}, nil
	}
	if m.runtime != nil {
		r := m.runtime
		record, source, ok, err := r.selected(false)
		if err != nil || !ok {
			if err == nil {
				r.queueRepair(context.Background())
			}
			return managedLaunch{}, errRuntimeUnavailable
		}
		launch := managedLaunch{Exe: runtimeNodeExe(record.NodeDir, m.goos), Prefix: []string{runtimeDSHEntry(record.DSHDir)}, RuntimeVersion: record.DSHVersion, NodeVersion: record.NodeVersion, PairID: record.PairID, NodeDir: record.NodeDir, DSHDir: record.DSHDir, Source: source}
		if launch.validate() != nil {
			return managedLaunch{}, errRuntimeUnavailable
		}
		return launch, nil
	}
	rt := filepath.Join(filepath.Dir(m.root), "rt")
	// N1/N2 will supply the locked PairID/LockDigest. Until that provider lands,
	// existing complete runtime pairs are explicitly classified as retained.
	policy := runtimePairPolicy{MinVersion: m.lock.MinVersion, Version: m.lock.Version}
	record, source, ok, err := selectRuntimePair(rt, policy, func(r runtimePairRecord) bool { return runtimePairComplete(r, m.goos) })
	if err != nil || !ok {
		return managedLaunch{}, errRuntimeUnavailable
	}
	l := managedLaunch{Exe: runtimeNodeExe(record.NodeDir, m.goos), Prefix: []string{runtimeDSHEntry(record.DSHDir)}, RuntimeVersion: record.DSHVersion, NodeVersion: record.NodeVersion, PairID: record.PairID, NodeDir: record.NodeDir, DSHDir: record.DSHDir, Source: source}
	if l.validate() != nil {
		return managedLaunch{}, errRuntimeUnavailable
	}
	return l, nil
}

// runtimePairRecord describes a persisted pair in pairs/<pairId>.json.
type runtimePairRecord struct {
	PairID      string    `json:"pairId"`
	NodeDir     string    `json:"nodeDir"`
	DSHDir      string    `json:"dshDir"`
	NodeVersion string    `json:"nodeVersion"`
	DSHVersion  string    `json:"dshVersion"`
	LockDigest  string    `json:"lockDigest"`
	InstalledAt time.Time `json:"installedAt"`
}

// runtimeInUseRecord is shared by pending and PID-ctime markers. Directory
// retention uses these snapshot values, never the pair record's current values.
type runtimeInUseRecord struct {
	NodeDir string `json:"nodeDir"`
	DSHDir  string `json:"dshDir"`
}

// managedCmd reserves command configuration for N3; N0 supplies no lifecycle
// implementation. Future callers configure stdin/stdout/Dir/Env through Cmd
// but must use the marker-owning lifecycle methods defined below.
type managedCmd struct {
	launchedAt time.Time
	Cmd        *exec.Cmd
	launch     managedLaunch
	ctx        context.Context
	marker     string
	started    bool
	waited     bool
	// File operation injection is per command, never process-global.
	rename         func(string, string) error
	processCTime   func(int) (int64, error)
	resolutionLock *runtimeLock
	outputLimit    int
	ephemeralEnv   []string
	startProcess   func() error
	// envNames 是交给子进程的环境变量名（不含值），Start 时记下，供进程退出诊断用（rc6 P57）。
	envNames []string
}
