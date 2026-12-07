package wire

// send_now_unavailable is accepted only for reading old queued delivery rows.
func IsNativeQueuedReason(reason string) bool {
	return reason == "native_queued" || reason == "send_now_unavailable" || reason == DeliverReasonForceNotStopped
}
