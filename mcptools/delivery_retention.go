package sessiontools

import "time"

// DeliveryReplayWindow must be strictly less than DeliveryLedgerCompactAge:
// the relay must stop replaying a body before its daemon receipt is compacted.
// Fixed wakes are exempt from this window; the original generation retained
// in their tombstones lets the relay close a replay after compaction.
const DeliveryReplayWindow = time.Hour

// DeliveryLedgerCompactAge must remain strictly greater than DeliveryReplayWindow.
const DeliveryLedgerCompactAge = 24 * time.Hour
