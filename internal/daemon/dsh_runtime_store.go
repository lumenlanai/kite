package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

var agentStoreEnabled atomic.Bool

func (r *dshRuntime) storeRoot() string {
	return filepath.Join(filepath.Dir(r.rt), ".store")
}

func (r *dshRuntime) store() (runtimeStore, error) {
	source, err := r.manager.lock.SourceURL(daemonUpdateChannel().RuntimeMirror)
	if err != nil {
		return runtimeStore{}, dshFail(err.Error(), err)
	}
	return runtimeStore{root: r.storeRoot(), source: source, newDownload: r.newDownload, now: r.now, retry: r.downloadRetry}, nil
}
func (r *dshRuntime) index(ctx context.Context) (runtimeIndex, error) {
	l := r.manager.lock
	a, ok := l.BundleIndex[r.platform]
	if !agentStoreEnabled.Load() || !ok {
		return runtimeIndex{}, os.ErrNotExist
	}
	if a.Size <= 0 || a.Size > 16<<20 {
		return runtimeIndex{}, errors.New("invalid index size")
	}
	dl, err := r.client()
	if err != nil {
		return runtimeIndex{}, err
	}
	name, err := dl.Download(ctx, runtimedl.Artifact{Path: strings.TrimSuffix(l.BundlePath(r.platform), l.Bundle.Platforms[r.platform].File) + a.File, SHA256: a.SHA256, Size: a.Size})
	if err != nil {
		return runtimeIndex{}, err
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return runtimeIndex{}, err
	}
	idx, err := runtimeReadIndex(raw)
	b := l.Bundle.Platforms[r.platform]
	if err == nil && (idx.BundleSHA256 != b.SHA256 || idx.ManifestSHA256 != b.ManifestSHA256) {
		err = errors.New("index differs from locked bundle")
	}
	return idx, err
}
func (r *dshRuntime) storePlan(ctx context.Context) (int64, bool) {
	if !agentStoreEnabled.Load() || runtimeRemoteBlocked() != nil {
		return 0, false
	}
	if _, ok := r.manager.lock.BundleIndex[r.platform]; !ok {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	idx, err := r.index(ctx)
	if err != nil {
		return 0, false
	}
	store, err := r.store()
	if err != nil {
		return 0, false
	}
	lock, err := store.lock(ctx)
	if err != nil {
		return 0, false
	}
	defer lock.Close()
	pair, _, usable, _ := r.selected(false)
	complete, _ := readRuntimeComplete(pair.DSHDir)
	var missing int64
	for _, obj := range runtimeIndexObjects(idx, 0, 0) {
		if _, err := store.object(obj); err == nil {
			continue
		}
		if usable && obj.Path != "." {
			if digest, err := runtimeStoreSeedDigest(pair.DSHDir, obj.Path, complete.Files); err == nil && digest == obj.TreeDigest {
				continue
			}
		}
		missing += obj.Size
	}
	return missing, true
}
func (r *dshRuntime) installFromStore(ctx context.Context, stage string, idx runtimeIndex, a agents.BundleArtifact) error {
	store, err := r.store()
	if err != nil {
		return err
	}
	lock, err := store.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	objs := runtimeIndexObjects(idx, a.UnpackedSize+(16<<20), a.Files+1)
	pair, _, usable, _ := r.selected(false)
	if usable {
		complete, err := readRuntimeComplete(pair.DSHDir)
		if err == nil {
			for _, obj := range objs {
				if obj.Path == "." {
					continue
				}
				if _, err := store.object(obj); err == nil {
					continue
				}
				if err := store.seedPackage(obj, pair.DSHDir, complete.Files); err != nil {
					zap.L().Debug("runtime store seed skipped", zap.String("package", obj.Path), zap.Error(err))
				}
			}
		}
	}
	if _, err := store.ensureObjects(ctx, objs, nil); err != nil {
		return err
	}
	if err := os.MkdirAll(stage, 0700); err != nil {
		return err
	}
	if err := store.assembleObjects(stage, objs); err != nil {
		return err
	}
	_, err = verifyRuntimeBundle(stage, a)
	return err
}

// Refresh the preview after negotiation: the constructor already derives the plan
// from the selected pair, and this adds the store-backed delta once agent.store.v1
// is negotiated. Serialize with installation.
func setAgentStoreCapability(enabled bool) {
	if agentStoreEnabled.Swap(enabled) == enabled {
		return
	}
	dshManagerMu.Lock()
	manager := dshManagerInst
	dshManagerMu.Unlock()
	if manager == nil || manager.runtime == nil {
		return
	}
	go manager.runtime.refreshStorePlan()
}

func (r *dshRuntime) planForPair(pair runtimePairRecord, usable bool) *wire.AgentInstallPlan {
	l := r.manager.lock
	node, dsh := "", ""
	if usable {
		if checkRuntimeComplete(pair.NodeDir, l.Node.Platforms[r.platform].SHA256, false) {
			node = pair.NodeDir
		}
		if pair.PairID == l.PairID(r.platform) && pair.LockDigest == l.LockDigest() {
			dsh = pair.DSHDir
		}
	}
	return r.plan(node, dsh)
}

func (r *dshRuntime) refreshStorePlan() {
	r.single.Lock()
	defer r.single.Unlock()
	pair, _, usable, _ := r.selected(false)
	plan := r.planForPair(pair, usable)
	r.manager.mu.Lock()
	r.snapshot.Plan = plan
	r.manager.mu.Unlock()
	r.manager.notify()
}
