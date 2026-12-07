package relay

import (
	"context"
	"sort"
	"strings"
	"time"
)

// 文档应用 outbox 的内存实现。

func (r *memLifecycleRepo) EnqueueSSOTSync(
	_ context.Context,
	item writebackObligation,
) (writebackObligation, bool, error) {
	normalizeSSOTSyncObligation(&item)
	if item.State == "" {
		item.State = SSOTSyncPending
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = item.CreatedAt
	}
	if item.AvailableAt.IsZero() {
		item.AvailableAt = item.CreatedAt
	}
	item.Revision = 1
	if item.State != SSOTSyncPending {
		return writebackObligation{}, false, errSSOTSyncInvalid
	}
	if !validSSOTSyncObligation(item) {
		return writebackObligation{}, false, errSSOTSyncInvalid
	}
	key := lifecycleOwnerKey(item.Owner, item.EventID)

	r.mu.Lock()
	defer r.mu.Unlock()
	if existingID, ok := r.ssotByEvent[key]; ok {
		return cloneJSON(r.ssot[existingID]), false, nil
	}
	if _, exists := r.ssot[item.ID]; exists {
		return writebackObligation{}, false, errSSOTSyncConflict
	}
	r.nextSSOTSeq++
	item.Seq = r.nextSSOTSeq
	r.ssot[item.ID] = item
	r.ssotByEvent[key] = item.ID
	return cloneJSON(item), true, nil
}

func (r *memLifecycleRepo) LeaseSSOTSync(
	_ context.Context,
	limit int,
	now time.Time,
) ([]writebackObligation, error) {
	if limit <= 0 {
		return nil, errSSOTSyncInvalid
	}
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	candidates := make([]writebackObligation, 0, len(r.ssot))
	for _, item := range r.ssot {
		if item.State != SSOTSyncPending || item.AvailableAt.After(now) {
			continue
		}
		candidates = append(candidates, item)
	}
	// 按 seq 排：正式事实的写回顺序要与它们发生的顺序一致，否则文档应用上会看到"结论先于依据"。
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Seq < candidates[j].Seq })
	out := make([]writebackObligation, 0, limit)
	for _, candidate := range candidates {
		if len(out) >= limit {
			break
		}
		item := r.ssot[candidate.ID]
		item.State = SSOTSyncSyncing
		item.Attempt++
		item.Revision++
		item.UpdatedAt = now
		r.ssot[item.ID] = item
		out = append(out, cloneJSON(item))
	}
	return out, nil
}

func (r *memLifecycleRepo) CompleteSSOTSync(
	_ context.Context,
	owner, id string,
	receiptVersion uint64,
	now time.Time,
) (writebackObligation, error) {
	// 没有版本回执就不算写进去了：文档应用返回的新版本号是唯一能证明"这次写入落地"的东西。
	if receiptVersion == 0 {
		return writebackObligation{}, errSSOTSyncInvalid
	}
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.ssot[strings.TrimSpace(id)]
	if !ok || item.Owner != strings.TrimSpace(owner) {
		return writebackObligation{}, errSSOTSyncNotFound
	}
	if !ssotSyncTransitionAllowed(item.State, SSOTSyncSynced) {
		return writebackObligation{}, errSSOTSyncConflict
	}
	item.State = SSOTSyncSynced
	item.ReceiptVersion = receiptVersion
	item.LastError = ""
	item.Revision++
	item.UpdatedAt = now
	r.ssot[item.ID] = item
	return cloneJSON(item), nil
}

func (r *memLifecycleRepo) FailSSOTSync(
	_ context.Context,
	owner, id, nextState, reason string,
	now time.Time,
) (writebackObligation, error) {
	now = now.UTC()
	nextState = strings.TrimSpace(nextState)
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.ssot[strings.TrimSpace(id)]
	if !ok || item.Owner != strings.TrimSpace(owner) {
		return writebackObligation{}, errSSOTSyncNotFound
	}
	switch nextState {
	case SSOTSyncConflict, SSOTSyncNeedsReview:
		// 冲突与需人工是终局判断，不做重试计数：再试一次只会再冲突一次。
	case SSOTSyncPending, "":
		// 可重试的失败：到上限转 failed，否则退避后回队列。
		if item.Attempt >= maxSSOTAttempts {
			nextState = SSOTSyncFailed
		} else {
			nextState = SSOTSyncPending
			item.AvailableAt = now.Add(lifecycleBackoffFor(5, item.Attempt))
		}
	case SSOTSyncFailed:
	default:
		return writebackObligation{}, errSSOTSyncInvalid
	}
	if !ssotSyncTransitionAllowed(item.State, nextState) {
		return writebackObligation{}, errSSOTSyncConflict
	}
	item.State = nextState
	item.LastError = truncateLifecycleReason(reason)
	item.Revision++
	item.UpdatedAt = now
	r.ssot[item.ID] = item
	return cloneJSON(item), nil
}

func (r *memLifecycleRepo) RequeueSSOTSync(
	_ context.Context,
	owner, id string,
	expectedVersion uint64,
	now time.Time,
) (writebackObligation, error) {
	now = now.UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	item, ok := r.ssot[strings.TrimSpace(id)]
	if !ok || item.Owner != strings.TrimSpace(owner) {
		return writebackObligation{}, errSSOTSyncNotFound
	}
	if !ssotSyncTransitionAllowed(item.State, SSOTSyncPending) {
		return writebackObligation{}, errSSOTSyncConflict
	}
	item.State = SSOTSyncPending
	item.ExpectedVersion = expectedVersion
	// 重新排队要把尝试计数清零：人已经看过并给了新的基准版本，不该继承上一轮的失败额度。
	item.Attempt = 0
	item.AvailableAt = now
	item.LastError = ""
	item.Revision++
	item.UpdatedAt = now
	r.ssot[item.ID] = item
	return cloneJSON(item), nil
}

func (r *memLifecycleRepo) ListSSOTSync(
	_ context.Context,
	owner, projectID string,
	states []string,
	limit int,
) ([]writebackObligation, error) {
	owner = strings.TrimSpace(owner)
	projectID = strings.TrimSpace(projectID)
	filter := make(map[string]struct{}, len(states))
	for _, state := range states {
		filter[strings.TrimSpace(state)] = struct{}{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]writebackObligation, 0, len(r.ssot))
	for _, item := range r.ssot {
		if item.Owner != owner {
			continue
		}
		if projectID != "" && item.ProjectID != projectID {
			continue
		}
		if len(filter) > 0 {
			if _, ok := filter[item.State]; !ok {
				continue
			}
		}
		out = append(out, cloneJSON(item))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *memLifecycleRepo) CountUnsyncedSSOT(
	_ context.Context,
	owner, projectID string,
) (int, error) {
	owner = strings.TrimSpace(owner)
	projectID = strings.TrimSpace(projectID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	count := 0
	for _, item := range r.ssot {
		if item.Owner != owner {
			continue
		}
		if projectID != "" && item.ProjectID != projectID {
			continue
		}
		if !ssotSyncTerminalState(item.State) {
			count++
		}
	}
	return count, nil
}

func (r *memLifecycleRepo) DeleteAccountSSOTSync(_ context.Context, owner string) error {
	owner = strings.TrimSpace(owner)
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, item := range r.ssot {
		if item.Owner != owner {
			continue
		}
		delete(r.ssot, id)
		delete(r.ssotByEvent, lifecycleOwnerKey(owner, item.EventID))
	}
	return nil
}
