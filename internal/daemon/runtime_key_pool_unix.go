//go:build linux || darwin

package daemon

import (
	"errors"
	"sync"

	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/lumenlanai/kite/kit/secretmem"
)

var runtimeMemlockLog sync.Once

func newRuntimeKeyPool() (*secretmem.Pool, string, error) {
	p, err := secretmem.New(runtimeKeyPoolSize)
	if err != nil {
		if errors.Is(err, secretmem.ErrMemlockLimit) {
			runtimeMemlockLog.Do(func() {
				var limit unix.Rlimit
				fields := []zap.Field{zap.String("reason", "memlock_limit"), zap.Int("need", runtimeKeyPoolSize)}
				if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err == nil {
					fields = append(fields, zap.Uint64("limit", limit.Cur))
				}
				zap.L().Warn("runtime key pool unavailable", fields...)
			})
		}
		return nil, "guard_unavailable", err
	}
	return p, "", nil
}
