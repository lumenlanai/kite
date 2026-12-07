package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// runtimeLock owns one OS file description. Never unlink a lock file: another
// process may still hold its inode. Installers take install.lock before .lock.
type runtimeLock struct {
	file *os.File
	once sync.Once
	err  error
}

func (l *runtimeLock) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() { l.err = l.file.Close() })
	return l.err
}

// lockRuntimeFile supports both rt/.lock (shared launches, exclusive mutation)
// and rt/install.lock (exclusive installation). A nonblocking busy result is
// (nil, nil); all filesystem and OS locking failures remain errors.
func lockRuntimeFile(ctx context.Context, path string, exclusive, wait bool) (*runtimeLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, f.Close())
		}
		acquired, err := tryRuntimeFileLock(f, exclusive)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		if acquired {
			return &runtimeLock{file: f}, nil
		}
		if !wait {
			return nil, f.Close()
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-timer.C:
		}
	}
}
