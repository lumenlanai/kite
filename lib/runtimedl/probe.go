package runtimedl

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// Do exposes response metadata to U6 through the installation client's own
// transport, redirect policy and phase deadlines. It does not alter Client.
func (c *client) Do(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil || req.URL.Scheme != "https" || req.URL.Host != c.base.Host || req.URL.User != nil {
		return nil, errors.New("runtime probe outside HTTPS source host")
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	total := c.clock.after(4*time.Hour, func() { cancel(errTotal) })
	resp, err := c.do(req.WithContext(ctx))
	if err != nil {
		total.Stop()
		cancel(nil)
		return nil, err
	}
	body := &probeBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, after: c.clock.after, total: total}
	body.idle = body.after(60*time.Second, func() { cancel(errIdle) })
	resp.Body = body
	return resp, nil
}

type probeBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	after  func(time.Duration, func()) timer
	mu     sync.Mutex
	idle   timer
	total  timer
	closed bool
}

func (b *probeBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	if n > 0 && !b.closed {
		b.idle.Stop()
		b.idle = b.after(60*time.Second, func() { b.cancel(errIdle) })
	}
	b.mu.Unlock()
	if err != nil && context.Cause(b.ctx) != nil {
		err = context.Cause(b.ctx)
	}
	return n, err
}

func (b *probeBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.idle.Stop()
	b.total.Stop()
	b.mu.Unlock()
	b.cancel(nil)
	return b.ReadCloser.Close()
}
