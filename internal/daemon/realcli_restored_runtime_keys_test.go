package daemon

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

func newRuntimeRig(t *testing.T) *runtimeRig {
	t.Helper()
	p := secretmem.NewUnlocked(runtimeKeyPoolSize)
	gp := secretmem.NewUnlocked(secretmem.DaemonPoolSize)
	g, err := secretguard.New(secretguard.Options{Pool: gp, Key: bytes.Repeat([]byte{91}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &runtimeRig{clock: &fakeSecretClock{}, pool: p, guardPool: gp, guard: g, frames: make(chan wire.Frame, 100), sealed: map[string]sealedDelivery{}}
	r.s = newRuntimeKeys(runtimeKeyDeps{Context: ctx, Clock: r.clock, MachineID: "m_fixture0001", BootID: "boot-fixture", OwnerSub: func(context.Context) (string, error) { return "user-夹具", nil }, Emit: func(f wire.Frame) bool { r.frames <- f; return true }, Pickup: func(ctx context.Context, locator, header string) (sealedDelivery, error) {
		if r.pick != nil {
			if err := r.pick(ctx); err != nil {
				return sealedDelivery{}, err
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		v, ok := r.sealed[locator]
		if !ok {
			return sealedDelivery{}, errPickupGone
		}
		return v, nil
	}}, p, g, "")
	t.Cleanup(func() {
		cancel()
		r.s.Close()
		r.s.service.mu.Lock()
		var done []chan struct{}
		for _, f := range r.s.service.flights {
			done = append(done, f.done)
		}
		r.s.service.mu.Unlock()
		for _, ch := range done {
			<-ch
		}
		g.Close()
		_ = p.Close()
		_ = gp.Close()
	})
	return r
}

type runtimeRig struct {
	s               *runtimeKeys
	clock           *fakeSecretClock
	pool, guardPool *secretmem.Pool
	guard           *secretguard.Guard
	frames          chan wire.Frame
	mu              sync.Mutex
	sealed          map[string]sealedDelivery
	pick            func(context.Context) error
}
