//go:build windows

package daemon

import "github.com/lumenlanai/kite/wire"

// Windows has no RLIMIT_NOFILE-equivalent soft descriptor ceiling.
func sampleFileDescriptors() *wire.FileDescriptorUsage { return nil }
