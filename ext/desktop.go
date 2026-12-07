package ext

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// DesktopOperations provides the session reads and actions used by a desktop device.
type DesktopOperations struct {
	ListAttention    func(owner string, visible func(machineID, sessionID string) bool) []DesktopSession
	SessionNames     func(owner string) func(id string) (machine, title string, ok bool)
	PendingApprovals func() []wire.PermissionRequest
	PendingReviews   func() []wire.ReviewRequest
	Approval         func(id string) (wire.PermissionRequest, bool)
	Review           func(id string) (wire.ReviewRequest, bool)
	RunCommand       func(ctx context.Context, owner, name, key, text string, run func() (any, error)) (any, error)
	StorePreview     func(ctx context.Context, key string, preview DesktopPreview) error
	Identity         func() Identity
	PairURL          func() string
}

type DesktopSession struct {
	ID, MachineName, Title         string
	WaitingReason, BatchID, MenuID string
	UpdatedAt                      time.Time
}

type DesktopPreview struct {
	Credential, Tool string
	Expires          time.Time
	Data             json.RawMessage
}
