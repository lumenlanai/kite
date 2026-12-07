// Package archivestore defines Kite's object store contract and existing object-key layout.
package archivestore

import (
	"context"
	"io"
	"strings"
)

// Store provides the operations shared by relay archive backends.
type Store interface {
	Put(context.Context, string, []byte, string) error
	Get(context.Context, string) ([]byte, error)
	URL(context.Context, string) (string, error)
	Delete(context.Context, string) error
	SignPut(context.Context, string, string, bool) (string, error)
	Backend() string
}

// StreamStore is the optional capability for opening full or ranged reads.
type StreamStore interface {
	Open(ctx context.Context, key string, span ...ByteRange) (io.ReadCloser, error)
}

// HeadStore is the optional capability for reading object metadata.
type HeadStore interface {
	Head(ctx context.Context, key string) (Head, error)
}

// ByteRange gives the inclusive bounds of a partial read.
type ByteRange struct{ First, Last int64 }

// Head reports whether the object exists and, if present, its size and ETag.
type Head struct {
	Bytes   int64
	ETag    string
	Present bool
}

// UserKey preserves embedded slashes and dot segments in existing object names.
func UserKey(owner, kind string, parts ...string) string {
	trim := func(s string) string { return strings.Trim(strings.TrimSpace(s), "/") }
	owner, kind = trim(owner), trim(kind)
	if owner == "" {
		panic("storage: UserKey requires userID")
	}
	if kind == "" {
		panic("storage: UserKey requires kind")
	}
	var key strings.Builder
	key.WriteString("kite/u")
	for _, component := range append([]string{owner, kind}, parts...) {
		if value := trim(component); value != "" {
			key.WriteByte('/')
			key.WriteString(value)
		}
	}
	return key.String()
}
