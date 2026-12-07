package ext

import (
	"context"
	"time"
)

// WritebackRepository stores and leases pending writes to the product source of truth.
type WritebackRepository interface {
	EnqueueSSOTSync(ctx context.Context, item WritebackObligation) (WritebackObligation, bool, error)
	LeaseSSOTSync(ctx context.Context, limit int, now time.Time) ([]WritebackObligation, error)
	CompleteSSOTSync(ctx context.Context, owner, id string, receiptVersion uint64, now time.Time) (WritebackObligation, error)
	FailSSOTSync(ctx context.Context, owner, id, nextState, reason string, now time.Time) (WritebackObligation, error)
	RequeueSSOTSync(ctx context.Context, owner, id string, expectedVersion uint64, now time.Time) (WritebackObligation, error)
	ListSSOTSync(ctx context.Context, owner, projectID string, states []string, limit int) ([]WritebackObligation, error)
	CountUnsyncedSSOT(ctx context.Context, owner, projectID string) (int, error)
	DeleteAccountSSOTSync(ctx context.Context, owner string) error
}
