package ext

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

type NoticeInput struct {
	AccountID, Type, Category, Title, Body string
	Payload                                json.RawMessage
	ActionState, DedupeKey                 string
	Urgent, Read                           bool
}

type HostedNotificationCenter interface {
	ServeNotification(*gin.Context, string, string)
	AdmitStream(*gin.Context, string) bool
	PublishAdmissionCounts(*gin.Context, string) error
	WriteNotificationError(*gin.Context, error)
	ConnectWeb(string)
	DisconnectWeb(string)
	ScheduleMaterialization(string, bool)
	MaterializeAnnouncements(context.Context) error
}

type NotificationQueue interface {
	Enqueue(context.Context, *sql.Tx, *wire.NotificationRecord) error
	Wake()
	Run(context.Context)
}

type NotificationForwardStore interface {
	InsertNotify(context.Context, *wire.NotificationRecord) (bool, error)
	QueueRead(context.Context, *sql.Tx, string, []string, bool) error
	PurgeBusiness(context.Context, time.Time, time.Time) (int64, error)
	Wake()
}

type PushDispatcher interface {
	Dispatch(...PushEvent)
	DispatchSync(context.Context, ...PushEvent) error
	Readiness(context.Context) (string, error)
}

// PushEvent 对齐 platform push-gateway internal/dispatch.Event（json tag 一致）。
type PushEvent struct {
	MachineID  string                  `json:"machineId,omitempty"`
	Target     wire.NotificationTarget `json:"target"`
	UserID     string                  `json:"userId"`
	Product    string                  `json:"product"`
	NotifType  string                  `json:"notifType"`
	Title      string                  `json:"title"`
	Body       string                  `json:"body"`
	Deeplink   string                  `json:"deeplink"`
	DedupeKey  string                  `json:"dedupeKey"`
	ThreadID   string                  `json:"threadId,omitempty"`
	BadgeDelta int                     `json:"badgeDelta"`
	TS         int64                   `json:"ts"`
}
