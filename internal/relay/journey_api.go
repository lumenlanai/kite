package relay

import (
	"context"
	"errors"
	"time"

	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) installJourney() {
	a.journey = newJourneyRepository(a.DB().SqlDB(), a.box)
	for _, plugin := range a.plugins {
		if p, ok := plugin.(journey.VocabularyProvider); ok {
			a.journey.vocabulary = p.JourneyVocabulary()
			break
		}
	}
}

func (a *App) handleJourneyEvents(machineID string, frame wire.Frame) {
	if a.journey == nil {
		return
	}
	var batch wire.JourneyEvents
	if frame.Decode(&batch) != nil || len(batch.Events) > 20 {
		return
	}
	owner, owned, err := lookupMachineOwner(a.authn, machineID)
	if err != nil || !owned || owner == "" {
		return
	}
	ack := wire.JourneyAck{IDs: []string{}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, e := range batch.Events {
		// No caller may manufacture a visit, attribution, web action or another owner.
		switch e.Kind {
		case "scan_started", "scan_finished", "daemon_received", "process_started", "delivery_gap":
		default:
			ack.RejectedIDs = append(ack.RejectedIDs, e.ID)
			continue
		}
		e.Source, e.UserID, e.MachineID = "daemon", owner, machineID
		e.Attribution, e.VisitID, e.VisitorID, e.Page = nil, "", "", ""
		if e.SessionID != "" {
			session, ok := a.sessions.Get(e.SessionID)
			if ok {
				if session.MachineID != machineID {
					ack.RejectedIDs = append(ack.RejectedIDs, e.ID)
					continue
				}
				if session.StartedBy != "" {
					e.UserID = session.StartedBy
				}
			} else {
				user, found, lookupErr := a.journey.sessionUser(ctx, machineID, e.SessionID)
				if lookupErr != nil {
					continue
				}
				if !found {
					ack.RejectedIDs = append(ack.RejectedIDs, e.ID)
					continue
				}
				e.UserID = user
			}
		}
		if err = a.journey.Record(ctx, e); err == nil {
			ack.IDs = append(ack.IDs, e.ID)
		} else if errors.Is(err, journey.ErrInvalid) || errors.Is(err, journey.ErrConflict) || errors.Is(err, journey.ErrAccountDeleted) {
			ack.RejectedIDs = append(ack.RejectedIDs, e.ID)
		}
	}
	if len(ack.IDs)+len(ack.RejectedIDs) > 0 {
		response, err := wire.NewFrame(wire.TypeJourneyAck, ack)
		if err == nil {
			a.hub.SendToDaemon(machineID, response)
		}
	}
}
