package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func (r *agentVendorRuntime) installTreePackages(ctx context.Context, stage string) error {
	shared := agentStoreEnabled.Load()
	source, err := r.lock.SourceURL(daemonUpdateChannel().RuntimeMirror)
	if err != nil {
		return dshFail(err.Error(), err)
	}
	store := runtimeStore{root: filepath.Join(filepath.Dir(r.root), ".store"), source: source, newDownload: r.newDownload, allowedHosts: r.lock.Hosts, now: r.now, retry: r.downloadRetry, onFailure: r.noteRetry, notify: r.notify}
	if !shared {
		root, err := os.MkdirTemp(filepath.Dir(stage), ".package-store-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(root)
		store.root, store.copyOnly, store.downloadRoot = root, true, r.root
	}
	lock, err := store.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	var objs []runtimeStoreObject
	seeds := map[string]string{}
	for _, pkg := range r.lock.TreePackages(r.platform()) {
		id, err := runtimeNPMObjectID(pkg.Integrity)
		if err != nil {
			return dshFail(wire.AgentInstallReasonIntegrity, err)
		}
		remote, ok := strings.CutPrefix(pkg.Resolved, source)
		if !ok {
			return dshFail(wire.AgentInstallReasonIntegrity, errors.New("package outside locked source"))
		}
		obj := runtimeStoreObject{Path: pkg.Path, ID: id, Remote: remote, Integrity: pkg.Integrity, NPM: true, Budget: r.lock.UnpackedBytes[r.platform()], MaxFiles: 200000}
		objs = append(objs, obj)
		if shared {
			seed := filepath.Join(r.root, ".npm", "cache", "_cacache", "content-v2", "sha512", id[:2], id[2:4], id[4:])
			if err := runtimeVerifyNPMSeed(seed, pkg.Integrity); err == nil {
				seeds[id] = seed
			} else if !errors.Is(err, os.ErrNotExist) {
				zap.L().Debug("npm cache seed skipped", zap.String("package", pkg.Path), zap.Error(err))
			}
		}
	}
	if len(objs) == 0 {
		return dshFail(wire.AgentInstallReasonIntegrity, errors.New("empty platform package tree"))
	}
	if _, err := store.ensureObjects(ctx, objs, seeds); err != nil {
		return err
	}
	if err := store.assembleObjects(stage, objs); err != nil {
		return dshFail(wire.AgentInstallReasonIntegrity, err)
	}
	return nil
}
