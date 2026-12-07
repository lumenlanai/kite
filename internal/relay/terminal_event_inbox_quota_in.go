package relay

import (
	"database/sql"
	"runtime"
	"sync"
	"time"
	"weak"
)

type terminalInboxPruneQuota struct {
	mu   sync.Mutex
	at   time.Time
	rows int
}

// Repositories over the same live pool share the process-only prune budget.
// Weak keys and cleanup avoid retaining closed pools; receipts are never quota.
var terminalInboxPruneQuotas = struct {
	mu     sync.Mutex
	values map[weak.Pointer[sql.DB]]*terminalInboxPruneQuota
}{values: make(map[weak.Pointer[sql.DB]]*terminalInboxPruneQuota)}

func terminalInboxPruneQuotaIN(db *sql.DB) *terminalInboxPruneQuota {
	key := weak.Make(db)
	terminalInboxPruneQuotas.mu.Lock()
	quota := terminalInboxPruneQuotas.values[key]
	created := quota == nil
	if created {
		quota = &terminalInboxPruneQuota{}
		terminalInboxPruneQuotas.values[key] = quota
	}
	terminalInboxPruneQuotas.mu.Unlock()
	if created {
		runtime.AddCleanup(db, func(key weak.Pointer[sql.DB]) {
			terminalInboxPruneQuotas.mu.Lock()
			delete(terminalInboxPruneQuotas.values, key)
			terminalInboxPruneQuotas.mu.Unlock()
		}, key)
	}
	runtime.KeepAlive(db)
	return quota
}
