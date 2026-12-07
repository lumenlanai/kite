package daemon

import (
	"context"
	"errors"
	"time"
)

const agentToolsReadyTimeout = 60 * time.Second

var errKiteToolsNotConnected = errors.New("kite_tools_not_connected")

func awaitAgentToolsReady(ctx context.Context, processDone <-chan struct{}, identity *mcpIdentity) error {
	if identity == nil {
		return errKiteToolsNotConnected
	}
	timer := time.NewTimer(agentToolsReadyTimeout)
	defer timer.Stop()
	select {
	case <-processDone:
		return errKiteToolsNotConnected
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errKiteToolsNotConnected
	case <-identity.toolsListReady:
		// Both signals can be ready together when a bridge lists tools just
		// before its agent exits. The caller needs a live agent.
		select {
		case <-processDone:
			return errKiteToolsNotConnected
		default:
			return ctx.Err()
		}
	}
}
