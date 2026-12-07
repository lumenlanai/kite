package relay

import "github.com/lumenlanai/kite/kit/keylock"

// Admission failures before any write may be retried with the original command key.
func isNothingWrittenSubmitError(code string) bool {
	switch code {
	case "submit_busy", "submit_queue_full", "draft_in_input", "delivery_unsupported", "delivery_queue_full":
		return true
	}
	return false
}

type keyedLock = keylock.Keyed
