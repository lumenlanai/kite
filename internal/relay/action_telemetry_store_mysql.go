package relay

import (
	"context"
)

func (s *mysqlActionDossierStore) UpdateActionTelemetry(ctx context.Context, in ActionTelemetryWrite) (ActionWorkRecord, error) {
	return s.updateTelemetryCA2(ctx, in)
}
