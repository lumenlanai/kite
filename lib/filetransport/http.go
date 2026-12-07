// Package filetransport owns bounded, progress-aware OSS HTTP transfers.
package filetransport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// CacheTagFragment marks relay-signed cache uploads that require this header.
const CacheTagFragment = "kite-cache=1"

func Do(client *http.Client, req *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(req.Context(), wire.FileTransferTimeout)
	ctx, cancelIdle := context.WithCancelCause(ctx)
	timer := time.AfterFunc(idle, func() { cancelIdle(context.DeadlineExceeded) })
	var mu sync.Mutex
	finished := false
	progress := func() {
		mu.Lock()
		defer mu.Unlock()
		if !finished {
			timer.Reset(idle)
		}
	}
	cleanup := func() {
		mu.Lock()
		finished = true
		timer.Stop()
		mu.Unlock()
		cancelIdle(context.Canceled)
		cancel()
	}
	req = req.Clone(ctx)
	if req.Method == http.MethodPut && req.URL.Fragment == CacheTagFragment {
		req.Header.Set("x-oss-tagging", CacheTagFragment)
		req.URL.Fragment = ""
	}
	if req.Body != nil {
		req.Body = &transferBody{ReadCloser: req.Body, progress: progress}
	}
	transferClient := *client
	transferClient.Timeout = 0
	resp, err := transferClient.Do(req)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		} else {
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = urlErr.Err
			}
		}
		cleanup()
		return nil, err
	}
	progress()
	resp.Body = &transferBody{ReadCloser: resp.Body, progress: progress, cleanup: cleanup, ctx: ctx}
	return resp, nil
}

type transferBody struct {
	ctx context.Context
	io.ReadCloser
	progress func()
	cleanup  func()
}

func (b *transferBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.progress()
	}
	if err != nil && b.ctx != nil {
		if cause := context.Cause(b.ctx); cause != nil {
			err = cause
		}
	}
	return n, err
}
func (b *transferBody) Close() error {
	if b.cleanup != nil {
		b.cleanup()
	}
	return b.ReadCloser.Close()
}
