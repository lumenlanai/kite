package relay

import (
	"context"
	"sort"
	"sync"

	"github.com/lumenlanai/kite/notify"
)

// notifySubscriptionStore keeps one owner's subscription to one installed
// notification plugin. All reads and writes are owner-scoped.
type notifySubscriptionStore interface {
	listByOwner(ctx context.Context, owner string) ([]notify.ChannelSubscription, error)
	get(ctx context.Context, owner, installID string) (notify.ChannelSubscription, bool, error)
	upsert(ctx context.Context, sub notify.ChannelSubscription) error
	recordDelivery(ctx context.Context, owner, installID string, atMS int64, errorCode string) error
	recordSkipped(ctx context.Context, owner, installID string, atMS int64) error
	delete(ctx context.Context, owner, installID string) error
	deleteByInstall(ctx context.Context, installID string) error
	deleteOwner(ctx context.Context, owner string) error
	enabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]notify.ChannelSubscription, error)
	skippedDuplicates(ctx context.Context, owner string) (int, error)
	confirmDuplicates(ctx context.Context, owner string) (int64, error)
	pendingNotifyProviders(ctx context.Context, owner string) (map[string]bool, error)
}

type memNotifySubscriptionStore struct {
	mu   sync.RWMutex
	rows map[string]notify.ChannelSubscription // owner+"\x00"+installID
}

func newMemNotifySubscriptionStore() *memNotifySubscriptionStore {
	return &memNotifySubscriptionStore{rows: map[string]notify.ChannelSubscription{}}
}

var _ notifySubscriptionStore = (*memNotifySubscriptionStore)(nil)

func notifySubscriptionKey(owner, installID string) string { return owner + "\x00" + installID }

func (s *memNotifySubscriptionStore) listByOwner(_ context.Context, owner string) ([]notify.ChannelSubscription, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]notify.ChannelSubscription, 0)
	for _, row := range s.rows {
		if row.Owner == owner {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].InstallID < out[j].InstallID })
	return out, nil
}

func (s *memNotifySubscriptionStore) get(_ context.Context, owner, installID string) (notify.ChannelSubscription, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.rows[notifySubscriptionKey(owner, installID)]
	return row, ok, nil
}

func (s *memNotifySubscriptionStore) upsert(_ context.Context, sub notify.ChannelSubscription) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := notifySubscriptionKey(sub.Owner, sub.InstallID)
	prior := s.rows[key]
	sub.Events = notify.NormalizeOutboundEvents(sub.Events)
	sub.LastDeliveredAtMS, sub.LastErrorCode, sub.LastErrorMS = prior.LastDeliveredAtMS, prior.LastErrorCode, prior.LastErrorMS
	sub.SkippedCount, sub.LastSkippedAtMS = prior.SkippedCount, prior.LastSkippedAtMS
	if prior.UpdatedAtMS >= sub.UpdatedAtMS {
		sub.UpdatedAtMS = prior.UpdatedAtMS + 1
	}
	s.rows[key] = sub
	return nil
}

func (s *memNotifySubscriptionStore) recordDelivery(_ context.Context, owner, installID string, atMS int64, errorCode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := notifySubscriptionKey(owner, installID)
	row, ok := s.rows[key]
	if !ok {
		return nil
	}
	if errorCode == "" {
		row.LastDeliveredAtMS = atMS
		row.LastErrorCode, row.LastErrorMS = "", 0
	} else {
		row.LastErrorCode, row.LastErrorMS = errorCode, atMS
	}
	row.UpdatedAtMS = max(row.UpdatedAtMS+1, atMS)
	s.rows[key] = row
	return nil
}

func (s *memNotifySubscriptionStore) recordSkipped(_ context.Context, owner, installID string, atMS int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := notifySubscriptionKey(owner, installID)
	if row, ok := s.rows[key]; ok {
		row.SkippedCount++
		row.LastSkippedAtMS = atMS
		s.rows[key] = row
	}
	return nil
}

func (s *memNotifySubscriptionStore) delete(_ context.Context, owner, installID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, notifySubscriptionKey(owner, installID))
	return nil
}

func (s *memNotifySubscriptionStore) deleteByInstall(_ context.Context, installID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.InstallID == installID {
			delete(s.rows, key)
		}
	}
	return nil
}

func (s *memNotifySubscriptionStore) deleteOwner(_ context.Context, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, row := range s.rows {
		if row.Owner == owner {
			delete(s.rows, key)
		}
	}
	return nil
}

func (s *memNotifySubscriptionStore) enabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]notify.ChannelSubscription, error) {
	rows, err := s.listByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]notify.ChannelSubscription, 0)
	for _, row := range rows {
		if row.Enabled && row.SubscribedTo(ev) {
			out = append(out, row)
		}
	}
	return out, nil
}

func (s *memNotifySubscriptionStore) skippedDuplicates(context.Context, string) (int, error) {
	return 0, nil
}

func (s *memNotifySubscriptionStore) confirmDuplicates(context.Context, string) (int64, error) {
	return 0, nil
}

func (s *memNotifySubscriptionStore) pendingNotifyProviders(context.Context, string) (map[string]bool, error) {
	return map[string]bool{}, nil
}
