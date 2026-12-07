package relay

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ArtifactRepo 的内存实现，与 MySQL 实现共用同一套校验。

func (r *memLifecycleRepo) PutArtifactRef(
	_ context.Context,
	ref ArtifactRef,
) (ArtifactRef, bool, error) {
	normalizeArtifactRef(&ref)
	if ref.ID == "" {
		ref.ID = "art_" + uuid.NewString()
	}
	if ref.CreatedAt.IsZero() {
		ref.CreatedAt = time.Now().UTC()
	}
	if !validArtifactRef(ref) {
		return ArtifactRef{}, false, errArtifactInvalid
	}
	key := artifactDedupKey(ref.Owner, ref.WorkOrderID, ref.Attempt, ref.SHA256)
	r.mu.Lock()
	defer r.mu.Unlock()
	if existingID, ok := r.artifactDedup[key]; ok {
		return cloneJSON(r.artifacts[existingID]), false, nil
	}
	if _, exists := r.artifacts[ref.ID]; exists {
		return ArtifactRef{}, false, errArtifactConflict
	}
	r.artifacts[ref.ID] = ref
	r.artifactDedup[key] = ref.ID
	return cloneJSON(ref), true, nil
}

func (r *memLifecycleRepo) GetArtifactRef(
	_ context.Context,
	owner, id string,
) (ArtifactRef, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ref, ok := r.artifacts[strings.TrimSpace(id)]
	if !ok || ref.Owner != strings.TrimSpace(owner) {
		return ArtifactRef{}, false, nil
	}
	return cloneJSON(ref), true, nil
}

func (r *memLifecycleRepo) ListArtifactRefs(
	_ context.Context,
	owner, workOrderID string,
	attempt uint32,
) ([]ArtifactRef, error) {
	owner = strings.TrimSpace(owner)
	workOrderID = strings.TrimSpace(workOrderID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ArtifactRef, 0, len(r.artifacts))
	for _, ref := range r.artifacts {
		if ref.Owner != owner || ref.WorkOrderID != workOrderID || ref.Attempt != attempt {
			continue
		}
		out = append(out, cloneJSON(ref))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (r *memLifecycleRepo) ListArtifactRefsBatch(
	_ context.Context,
	owner string,
	keys []ArtifactBatchKey,
) (map[string][]ArtifactRef, error) {
	owner = strings.TrimSpace(owner)
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[actionReportIndex(key.WorkOrderID, key.Attempt)] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string][]ArtifactRef, len(wanted))
	for _, ref := range r.artifacts {
		index := actionReportIndex(ref.WorkOrderID, ref.Attempt)
		if ref.Owner != owner {
			continue
		}
		if _, ok := wanted[index]; !ok {
			continue
		}
		out[index] = append(out[index], cloneJSON(ref))
	}
	for index := range out {
		sort.SliceStable(out[index], func(i, j int) bool {
			if !out[index][i].CreatedAt.Equal(out[index][j].CreatedAt) {
				return out[index][i].CreatedAt.Before(out[index][j].CreatedAt)
			}
			return out[index][i].ID < out[index][j].ID
		})
	}
	return out, nil
}
