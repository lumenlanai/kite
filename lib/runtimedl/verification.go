package runtimedl

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
)

// FetchForVerification is only for the publishing gate. It shares the device
// downloader's transport, partials and digest checks, but has no device retry
// ledger and never downloads again after a digest mismatch. The gate owns retries.
// Client, Constructor and device Download behavior remain unchanged.
func (c *client) FetchForVerification(ctx context.Context, a Artifact) (string, error) {
	return c.download(ctx, a, false)
}

// VerificationTransportError recognizes only interrupted transfers, including
// the shared transport's phase deadlines. HTTP/policy/integrity errors stay fatal.
func (c *client) VerificationTransportError(err error) bool {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	for _, cause := range []error{io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE, errIdle, errConnect, errTLS, errHeaders, errTotal} {
		if errors.Is(err, cause) {
			return true
		}
	}
	var network net.Error
	return errors.As(err, &network) && network.Timeout()
}
