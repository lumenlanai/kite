package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/lumenlanai/kite/lib/filetransport"
	"github.com/lumenlanai/kite/wire"
)

// fileContext gives every byte-transfer entry point the same lifetime. Older
// wrappers without a caller context still stop when the daemon stops.
func (l *RelayLink) fileContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, wire.FileTransferTimeout)
	stop := func() bool { return false }
	if l.ctx != nil {
		stop = context.AfterFunc(l.ctx, cancel)
	}
	return ctx, func() { stop(); cancel() }
}

// doFileTransfer keeps the watchdog alive while bytes move in either direction.
// A response owns the timer until Body.Close; this covers stalled GET bodies as
// well as uploads and response headers, without a 30-second whole-request cap.
func (l *RelayLink) doFileTransfer(req *http.Request) (*http.Response, error) {
	return l.doFileTransferWithIdle(req, wire.FileTransferIdleTimeout)
}
func (l *RelayLink) doFileTransferWithIdle(req *http.Request, idle time.Duration) (*http.Response, error) {
	ctx, cancel := l.fileContext(req.Context())
	resp, err := filetransport.Do(l.xferClient(), req.WithContext(ctx), idle)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &fileResponseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type fileResponseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *fileResponseBody) Close() error { b.cancel(); return b.ReadCloser.Close() }

func readTransferBytes(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file_transfer_too_large")
	}
	return data, nil
}

// Never retain an HTTP error containing a signed URL in user-visible output.
func safeFileDownloadError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("file_download_timeout: %w", context.DeadlineExceeded)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("file_download_cancelled: %w", context.Canceled)
	}
	return errors.New("file_download_failed")
}

// Bound reads even if a source file grows between stat and read.
func readLocalTransferBytes(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readTransferBytes(f, maxFileBytes)
}
