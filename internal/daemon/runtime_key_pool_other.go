//go:build !linux && !darwin && !windows

package daemon

import (
	"errors"

	"github.com/lumenlanai/kite/kit/secretmem"
)

// W-WIN supplies the Windows pool/clock implementation in its own change.
// Until then, no runtime injection is possible on these targets.
func newRuntimeKeyPool(int) (*secretmem.Pool, string, error) {
	return nil, "clock_unavailable", errors.ErrUnsupported
}
