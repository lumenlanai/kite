package ext

import (
	"context"
	"errors"
	"time"

	"go.uber.org/zap"
)

var ErrObjectNotFound = errors.New("object not found")

type ObjectStore interface {
	Put(ctx context.Context, key string, data []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
	// List returns keys under prefix, strictly greater than after in lexical order.
	List(ctx context.Context, prefix, after string, limit int) (items []ObjectInfo, next string, err error)
	Backend() string
}

type ObjectInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

type ObjectStoreOpener func(*CoreEnv, *zap.Logger) (ObjectStore, error)

type ObjectStoreProvider interface {
	ObjectStore() ObjectStoreOpener
}
