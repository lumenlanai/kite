package relay

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/wire"
)

func TestJourneyDaemonFramePersistsBeforeAck(t *testing.T) {
	deps := AppDeps{Plugins: composeSolo()}
	var pg *MySQLStore
	if testMySQLConfigured() {
		pg, _ = historyTestMySQL(t)
		deps.DB = pg
	}
	a := NewAppWithDeps(&Config{}, zap.NewNop(), deps)
	machine := "journey-" + uuid.NewString()
	dc := seedOwnedMachine(a, "journey-owner", machine, "")
	event := journey.Event{ID: uuid.NewString(), Schema: journey.SchemaVersion, Kind: "process_started", OccurredAt: time.Now().UTC(), Status: "completed"}
	frame, err := wire.NewFrame(wire.TypeJourneyEvents, wire.JourneyEvents{Events: []journey.Event{event}})
	if err != nil {
		t.Fatal(err)
	}
	a.handleDaemonFrame(machine, frame)
	frames := collectDaemonFrames(dc)
	var ack wire.JourneyAck
	if len(frames) != 1 || frames[0].Type != wire.TypeJourneyAck || frames[0].Decode(&ack) != nil || !slices.Equal(ack.IDs, []string{event.ID}) || len(ack.RejectedIDs) != 0 {
		t.Fatalf("frames=%v ack=%+v", frames, ack)
	}
	if pg != nil {
		var owner string
		if err := pg.db.QueryRowContext(context.Background(), `SELECT user_id FROM journey_events WHERE id=? AND machine_id=?`, event.ID, machine).Scan(&owner); err != nil || owner != "journey-owner" {
			t.Fatalf("stored owner=%s err=%v", owner, err)
		}
	}
}
