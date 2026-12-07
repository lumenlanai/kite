package relay

import (
	"errors"
	"sync"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/cache/ledgerredis"
)

type infUSState struct {
	usageLedger  *cache.Ledger
	usageRedis   *ledgerredis.Backend
	usageBackend cache.LedgerBackend
	usageSettler *usageSettlerUS
	usageMu      sync.Mutex
	usageKnown   []usageKnownUS
}

func (s *infUSState) init(a *App) error {
	s.usageSettler = &usageSettlerUS{a: a}
	if d, ok := a.dossier.(*mysqlActionDossierStore); ok {
		s.usageSettler.store = &actionUsageSummaryStoreUS{pg: d.pg}
	}
	if a.actionUsageSummaryEnabledUS() {
		if a.cfg.Inf.UsageRedisAddr == "" {
			return errors.New("KITE_RELAY_ACTION_USAGE_SUMMARY requires KITE_RELAY_USAGE_REDIS_ADDR")
		}
		b, err := ledgerredis.New(ledgerredis.Config{Addr: a.cfg.Inf.UsageRedisAddr, Username: a.cfg.Inf.UsageRedisUsername, Password: a.cfg.Inf.UsageRedisPassword, DB: a.cfg.Inf.UsageRedisDB}, nil)
		if err != nil {
			return err
		}
		s.usageRedis = b
		s.usageBackend = b
	} else {
		s.usageBackend = cache.NewMemoryBackend("us.disabled")
	}
	return nil
}
