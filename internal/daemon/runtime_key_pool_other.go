//go:build !linux && !darwin && !windows

package daemon

import "github.com/lumenlanai/kite/kit/secretmem"

// W-WIN supplies the Windows pool/clock implementation in its own change.
// Until then, no runtime injection is possible on these targets.
func newRuntimeKeyPool() (*secretmem.Pool, string) { return nil, "clock_unavailable" }
