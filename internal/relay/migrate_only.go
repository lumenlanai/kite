package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
)

func runMigrateOnly(ctx context.Context, production bool, dsn string, pool DBPool, log *zap.Logger) error {
	if production {
		return errors.New(agenttext.T(agenttext.ZH, "relay.migrate_only.production_retired", nil))
	}
	if strings.TrimSpace(dsn) == "" {
		return errors.New(agenttext.T(agenttext.ZH, "relay.migrate_only.dsn_missing", nil))
	}
	store, err := OpenMySQLWithPool(ctx, dsn, log, pool)
	if err != nil {
		return fmt.Errorf("%s: %w", agenttext.T(agenttext.ZH, "relay.migrate_only.open_failed", nil), err)
	}
	store.Close()
	return nil
}

func releasePreflightGate(mode relayRunMode) error {
	if mode == relayRunModeReleasePreflightV0616 {
		return errors.New(agenttext.T(agenttext.ZH, "relay.migrate_only.preflight_retired", nil))
	}
	return nil
}
