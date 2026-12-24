package daemon

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/wire"
)

func (l *RelayLink) initRuntimeKeys(ctx context.Context) {
	pool, reason, poolFailure := newRuntimeKeyPool()
	guard := secretEgressGuard()
	if guard == nil && reason == "" {
		reason = "guard_unavailable"
	}
	deps := runtimeKeyDeps{Context: ctx, Clock: realSecretClock{}, MachineID: l.cfg.MachineID, Emit: l.emitSecretFrame,
		OwnerSub: l.secretOwner.get, Pickup: (&secretPickupClient{}).pickup,
		Changed: l.emitRuntimeKeyFacts,
		BootID:  l.bootID,
	}
	l.runtimeKeys = newRuntimeKeys(deps, pool, guard, reason)
	l.runtimeKeys.poolFailure = poolFailure
	l.runtimeKeys.containerMode = l.cfg.ContainerMode
	l.runtimeKeys.containerChannel = l.cfg.ContainerChannel
	l.runtimeKeys.reportGatewayEvent = l.reportContainerGatewayEvent
	l.sup.runtimeKeys = l.runtimeKeys
	l.runtimeKeys.Start(ctx)
}

func (s *runtimeKeys) HandleFrame(f wire.Frame) {
	switch f.Type {
	case wire.TypeAgentKeyReady:
		var p wire.AgentKeyReady
		if f.Decode(&p) == nil {
			s.OnReady(p)
		}
	case wire.TypeAgentKeyFailed:
		var p wire.AgentKeyFailed
		if f.Decode(&p) == nil {
			s.OnFailed(p)
		}
	case wire.TypeAgentKeyConfirmed:
		var p wire.AgentKeyConfirmed
		if f.Decode(&p) == nil {
			s.OnConfirmed(p)
		}
	}
}

type runtimeKeyUnavailable struct {
	Reason            string
	RetryAfterSeconds *int
}

// sessionErrorCode keeps per-start failures on the existing web vocabulary.
func (e *runtimeKeyUnavailable) sessionErrorCode() string {
	switch e.Reason {
	case "rate_limited":
		return e.Reason
	default:
		return runtimeUnavailable(e.Reason).Code
	}
}

func (e *runtimeKeyUnavailable) Error() string {
	return fmt.Sprintf("dsh_key_unavailable: %s", e.Reason)
}

// runtimeGuardWriter masks BEFORE capping, line parsing, progress, or result extraction.
// Every stdout/stderr stream has its own carry, so split echoes cannot be reassembled.
type runtimeGuardWriter struct {
	mu     sync.Mutex
	stream *secretguard.Stream
	dst    io.Writer
}

func newRuntimeGuardWriter(dst io.Writer) *runtimeGuardWriter {
	return &runtimeGuardWriter{stream: secretguard.NewStream(secretEgressGuard()), dst: dst}
}
func (w *runtimeGuardWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.dst.Write(w.stream.Write(p))
	return len(p), err
}
func (w *runtimeGuardWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.dst.Write(w.stream.Close())
}

func startDeadline(ctx context.Context) time.Time { d, _ := ctx.Deadline(); return d }
