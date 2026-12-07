package relay

import "github.com/lumenlanai/kite/relay/cache"

type ca2MemoryLedger = cache.PinnedMemoryBackend

func newMemoryLedgerCA2(name string) *ca2MemoryLedger {
	return cache.NewPinnedMemoryBackend(name)
}
