//go:build windows

package daemon

import "github.com/lumenlanai/kite/kit/secretmem"

// No Windows machine has passed the >=120s sleep gate yet. Keep injection
// closed until the host records real boot/wall/mono measurements. A working
// GetTickCount64 API alone is not evidence of the sleep gate passing.
const windowsRuntimeKeySleepVerified = false

func newRuntimeKeyPool(size int) (*secretmem.Pool, string, error) {
	pool, reason := windowsRuntimeKeyPool(size, realSecretClock{}, windowsRuntimeKeySleepVerified)
	return pool, reason, nil
}

func windowsRuntimeKeyPool(size int, clock secretClock, sleepVerified bool) (*secretmem.Pool, string) {
	if _, ok := clock.Boot(); !ok || !sleepVerified {
		return nil, "clock_unavailable"
	}
	// Windows daemon memory is not locked or protected against dumps (R7).
	// Never reuse secretManager's pool; request_secret remains unsupported.
	return secretmem.NewUnlocked(size), ""
}
