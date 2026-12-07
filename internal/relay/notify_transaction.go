package relay

import "github.com/lumenlanai/kite/notify"

func notifyTransactionRetry(err error) bool {
	return notify.RetryableTransaction(err)
}
