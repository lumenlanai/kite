package ext

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// NoticeStore is the transactional notification storage used by plugins.
type NoticeStore interface {
	BusinessGet(ctx context.Context, owner, id string) (*wire.NotificationRecord, bool, error)
	BusinessByDedupe(ctx context.Context, owner, key string) (*wire.NotificationRecord, bool, error)
	InsertBusiness(ctx context.Context, tx *sql.Tx, notice *wire.NotificationRecord) (bool, error)
}

type NoticeAudience struct {
	Kind     string
	Value    string
	Accounts []string
}

type AnnouncementPublication struct {
	Title, Body, CreatedBy string
	Audience               NoticeAudience
	StartsAt, EndsAt       *time.Time
}

type NoticeAnnouncement struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Body      string     `json:"body,omitempty"`
	StartsAt  *time.Time `json:"startsAt,omitempty"`
	EndsAt    *time.Time `json:"endsAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	Read      bool       `json:"read"`
}
