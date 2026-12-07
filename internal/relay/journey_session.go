package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lumenlanai/kite/journey"
)

// Session attribution survives session pruning, but only a relay-authored accepted
// start establishes it. Neither a browser nor a daemon can mint start_received.
func (r *JourneyRepository) sessionUser(ctx context.Context, machine, session string) (string, bool, error) {
	if r.db == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range r.events {
			if e.Kind == "start_received" && e.Source == "relay" && e.MachineID == machine && e.SessionID == session {
				return e.UserID, true, nil
			}
		}
		return "", false, nil
	}
	var user string
	err := r.db.QueryRowContext(ctx, `SELECT user_id FROM journey_events WHERE session_id=? AND machine_id=? AND kind='start_received' LIMIT 1`, session, machine).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return user, err == nil, err
}

// Called only after the existing session admission and durable state write. The
// dispatch event cannot bind a session ID that the daemon has not allocated yet.
// Keep the admitted projection as an independent, idempotent attribution anchor.
func (a *App) recordJourneySessionStart(ctx context.Context, machine, sessionID string) error {
	if a.journey == nil {
		return nil
	}
	session, ok := a.sessions.Get(sessionID)
	if !ok || session.MachineID != machine {
		return fmt.Errorf("journey session is not admitted")
	}
	actor := session.StartedBy
	if actor == "" {
		owner, owned, err := lookupMachineOwner(a.authn, machine)
		if err != nil {
			return err
		}
		if !owned {
			return nil
		}
		actor = owner
	}
	if !journey.ValidID(actor) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	event := journey.Event{ID: "journey-session." + journey.Hash([]byte(machine+"\n"+sessionID+"\n"+actor+"\n"+session.StartedAt.UTC().Format(time.RFC3339Nano))), Schema: journey.SchemaVersion, Kind: "start_received", Source: "relay", OccurredAt: session.StartedAt, UserID: actor, MachineID: machine, SessionID: sessionID, Status: "accepted"}
	// Resuming a session older than the observation window still works. Do not
	// manufacture a new start time or make legacy identity shapes block lifecycle.
	if event.Validate() != nil || event.OccurredAt.Before(time.Now().Add(-journey.EventRetention)) {
		return nil
	}
	err := a.journey.Record(ctx, event)
	// A removed account must stay removed; its telemetry fence must not prevent
	// terminal lifecycle convergence and cleanup.
	if errors.Is(err, journey.ErrAccountDeleted) {
		return nil
	}
	return err
}
