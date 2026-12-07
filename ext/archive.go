package ext

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// ArchiveStore is the object-store service a relay plugin can wrap.
type ArchiveStore interface {
	Put(context.Context, string, []byte, string) error
	Get(context.Context, string) ([]byte, error)
	URL(context.Context, string) (string, error)
	Delete(context.Context, string) error
	SignPut(context.Context, string, string, bool) (string, error)
	Backend() string
}

// ReviewURLSigner signs review links with their own deadline.
type ReviewURLSigner interface {
	ReviewReadURL(ctx context.Context, key string, until time.Time) (string, error)
	ReviewWriteURL(ctx context.Context, key, contentType string, until time.Time) (string, error)
}

type ArchiveWrapper interface {
	WrapArchive(ArchiveStore, *zap.Logger) ArchiveStore
}

type ArchiveOpener func(*CoreEnv, *zap.Logger) (ArchiveStore, error)

type ArchiveProvider interface {
	OSSArchive() ArchiveOpener
}

type OSSArchiveConfig struct {
	ObjectSignerConfig
	CustomDomain string
}
