package runtimekeycontract

import "time"

// Sealing must finish before the relay times out, and
// daemon acquisition must allow the relay to return its result. ACP startup
// has a separate budget and is deliberately outside this invariant.
const (
	KeytailWrapBudget   = 12 * time.Second
	RelayP2Timeout      = 15 * time.Second
	DaemonAcquireBudget = 50 * time.Second
)
