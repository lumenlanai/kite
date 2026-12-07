package keylock

import (
	"context"
	"sync"
)

// Keyed 是按 key 的互斥锁（信号量实现，等待可被 ctx 打断），没人用的 key 会被回收。
type Keyed struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	sem  chan struct{}
	refs int
}

// LockCtx 取 key 的锁，返回解锁函数；等待期间 ctx 结束就放弃并返回 ctx 的错误（此时什么都没占）。
func (k *Keyed) LockCtx(ctx context.Context, key string) (func(), error) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{sem: make(chan struct{}, 1)}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	drop := func() {
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
	return func() {
		<-e.sem
		drop()
	}, nil
}
