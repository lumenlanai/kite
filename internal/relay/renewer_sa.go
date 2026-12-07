package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
)

// saRenewUntil joins the public renewer before returning. A failed renewal is
// retained even when delivery completion cancels ctx at the same instant.
func saRenewUntil(ctx context.Context, name string, ttl time.Duration, renew func(context.Context) error) error {
	return ext.SaRenewUntil(ctx, name, ttl, renew)
}
