package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/mod/semver"
)

func (r *dshRuntime) readPairs() (map[string]runtimePairRecord, error) {
	entries, err := os.ReadDir(filepath.Join(r.rt, "pairs"))
	if os.IsNotExist(err) {
		return map[string]runtimePairRecord{}, nil
	}
	if err != nil {
		return nil, err
	}
	pairs := map[string]runtimePairRecord{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.rt, "pairs", e.Name()))
		if err != nil {
			return nil, err
		}
		var p runtimePairRecord
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, err
		}
		root, err := runtimeSnapshotRoot(p.NodeDir, p.DSHDir)
		if err != nil || root != filepath.Clean(r.rt) || !runtimeRecordName(p.PairID) || e.Name() != p.PairID+".json" {
			return nil, errors.New("invalid pair directory snapshot")
		}
		pairs[p.PairID] = p
	}
	return pairs, nil
}
func (r *dshRuntime) gc(ctx context.Context) error {
	// Runtime ownership comes only from daemon-written .inuse snapshots.
	// Manual execution of rt binaries outside the daemon is unsupported.
	install, err := r.acquire(ctx, filepath.Join(r.rt, "install.lock"), true, false)
	if err != nil {
		return err
	}
	if install == nil {
		// Installation may already have committed a Node generation while its
		// DSH self-check still runs without a formal pair/marker. Defer all GC;
		// the installer releases install.lock and invokes GC when it finishes.
		return nil
	}
	defer func() { _ = install.Close() }()
	lock, err := r.acquire(ctx, filepath.Join(r.rt, ".lock"), true, true)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	pairs, err := r.readPairs()
	if err != nil {
		return err
	}
	markers, err := readRuntimeMarkers(r.rt)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	add := func(p runtimePairRecord) {
		if p.NodeDir != "" {
			keep[p.NodeDir] = true
		}
		if p.DSHDir != "" {
			keep[p.DSHDir] = true
		}
	}
	current, err := os.ReadFile(filepath.Join(r.rt, "current"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if p, ok := pairs[strings.TrimSpace(string(current))]; ok {
		add(p)
	}
	previous, err := os.ReadFile(filepath.Join(r.rt, "prev"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		var prev runtimePrevious
		if err := json.Unmarshal(previous, &prev); err != nil {
			return err
		}
		r.manager.mu.Lock()
		healthy := r.healthConfirmed
		r.manager.mu.Unlock()
		if !healthy || r.now().Sub(prev.SwitchedAt) <= r.healthWindow {
			if p, ok := pairs[prev.PairID]; ok {
				add(p)
			}
		}
	}
	if p, _, ok, err := r.selected(false); err != nil {
		return err
	} else if ok {
		add(p)
	}
	var dead []string
	for _, marker := range markers {
		live, err := marker.Live(r.now(), r.processCTime)
		if err != nil {
			return err
		}
		if live {
			keep[marker.Record.NodeDir] = true
			keep[marker.Record.DSHDir] = true
		} else {
			dead = append(dead, marker.Path)
		}
	}
	remove := func(name string) error {
		err := r.remove(name)
		if r.manager.goos == "windows" || os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, kind := range []string{"node", "dsh"} {
		entries, err := os.ReadDir(filepath.Join(r.rt, kind))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, e := range entries {
			dir := filepath.Join(r.rt, kind, e.Name())
			if !keep[dir] {
				if err := remove(dir); err != nil {
					return err
				}
			}
		}
	}
	for id, p := range pairs {
		_, nodeErr := os.Lstat(p.NodeDir)
		_, dshErr := os.Lstat(p.DSHDir)
		if os.IsNotExist(nodeErr) && os.IsNotExist(dshErr) {
			if err := remove(filepath.Join(r.rt, "pairs", id+".json")); err != nil {
				return err
			}
		}
	}
	for _, name := range dead {
		if err := remove(name); err != nil {
			return err
		}
	}
	if install != nil {
		if err := remove(filepath.Join(r.rt, ".st")); err != nil {
			return err
		}
		entries, err := os.ReadDir(filepath.Join(r.rt, ".dl"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		l := r.manager.lock
		keepSHA := map[string]bool{strings.ToLower(l.Node.Platforms[r.platform].SHA256): true, strings.ToLower(l.Bundle.Platforms[r.platform].SHA256): true}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".part") {
				continue
			}
			if !keepSHA[strings.TrimSuffix(e.Name(), ".part")] {
				name := filepath.Join(r.rt, ".dl", e.Name())
				if err := remove(name); err != nil {
					return err
				}
				if err := remove(name + ".meta"); err != nil {
					return err
				}
			}
		}
	}
	// The P5 tree has a separate prefix; only semver children belong to that installer.
	entries, err := os.ReadDir(r.manager.root)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range entries {
		if semver.IsValid("v" + e.Name()) {
			if err := remove(filepath.Join(r.manager.root, e.Name())); err != nil {
				return err
			}
		}
	}
	(runtimeStore{root: r.storeRoot()}).gc()
	return nil
}
func (r *dshRuntime) scheduleGC(ctx context.Context) {
	r.manager.mu.Lock()
	defer r.manager.mu.Unlock()
	if r.gcTimer != nil {
		r.gcTimer.Stop()
	}
	r.gcTimer = r.after(30*time.Second, func() {
		if ctx.Err() == nil {
			_ = r.gc(ctx)
		}
	})
}
func runtimeProcessExited(launch managedLaunch, started time.Time, exitErr error) {
	if launch.Source != dshSourceLocked && launch.Source != dshSourceRetained {
		return
	}
	dshManagerMu.Lock()
	m := dshManagerInst
	dshManagerMu.Unlock()
	if m == nil || m.runtime == nil {
		return
	}
	r := m.runtime
	r.scheduleGC(context.Background())
	if exitErr != nil && r.now().Sub(started) <= 10*time.Second && (!checkRuntimeComplete(launch.NodeDir, "", true) || !checkRuntimeComplete(launch.DSHDir, "", true)) {
		go func() { _ = r.install(context.Background(), "", "repair", false) }()
	}
}
