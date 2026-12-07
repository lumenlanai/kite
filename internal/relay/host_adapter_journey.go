package relay

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/journey"
)

type hostJourney struct{ repo *JourneyRepository }

func (a *App) Journey() ext.Journey {
	if a.journey == nil {
		return nil
	}
	return hostJourney{repo: a.journey}
}

func (h hostJourney) Query(ctx context.Context, q ext.JourneyQuery) (ext.JourneyPage, error) {
	page, err := h.repo.Query(ctx, q)
	out := ext.JourneyPage{HasMore: page.HasMore, CoverageStartedAt: page.CoverageStartedAt}
	if page.Events != nil {
		out.Events = make([]ext.JourneyEvent, len(page.Events))
		for i, event := range page.Events {
			out.Events[i] = publicJourneyEvent(event)
		}
	}
	return out, err
}

func (h hostJourney) People(ctx context.Context, from, to time.Time, after string, limit int) (ext.JourneyPeoplePage, error) {
	page, err := h.repo.People(ctx, from, to, after, limit)
	out := ext.JourneyPeoplePage{HasMore: page.HasMore, NextCursor: page.NextCursor, CoverageStartedAt: page.CoverageStartedAt}
	if page.People != nil {
		out.People = make([]ext.JourneyPerson, len(page.People))
		for i, person := range page.People {
			out.People[i] = ext.JourneyPerson{
				UserID: person.UserID, FirstUsedAt: person.FirstUsedAt, LastActiveAt: person.LastActiveAt,
				Attribution: ext.JourneyAttribution(person.Attribution), FirstUseQuality: person.FirstUseQuality,
			}
		}
	}
	return out, err
}

func (h hostJourney) Record(ctx context.Context, event ext.JourneyEvent) error {
	return h.repo.Record(ctx, coreJourneyEvent(event))
}

func (h hostJourney) WithAccount(ctx context.Context, user string, deleting bool, fn func(journey.AccountTx) error) error {
	return h.repo.WithAccount(ctx, user, deleting, fn)
}

func (h hostJourney) JourneyStorageCodec() journey.Codec { return h.repo.Codec }

func publicJourneyEvent(event journey.Event) ext.JourneyEvent {
	var scan *ext.JourneyScan
	if event.Scan != nil {
		var checks []ext.JourneyAgentCheck
		if event.Scan.Checks != nil {
			checks = make([]ext.JourneyAgentCheck, len(event.Scan.Checks))
			for i, check := range event.Scan.Checks {
				checks[i] = ext.JourneyAgentCheck(check)
			}
		}
		scan = &ext.JourneyScan{
			ID: event.Scan.ID, Trigger: event.Scan.Trigger, StartedAt: event.Scan.StartedAt,
			FinishedAt: event.Scan.FinishedAt, Checks: checks,
		}
	}
	return ext.JourneyEvent{
		ID:          event.ID,
		Schema:      event.Schema,
		Sequence:    event.Sequence,
		Kind:        event.Kind,
		Source:      event.Source,
		Version:     event.Version,
		OccurredAt:  event.OccurredAt,
		ReceivedAt:  event.ReceivedAt,
		UserID:      event.UserID,
		VisitorID:   event.VisitorID,
		VisitID:     event.VisitID,
		MachineID:   event.MachineID,
		SessionID:   event.SessionID,
		OperationID: event.OperationID,
		AttemptID:   event.AttemptID,
		OS:          event.OS,
		Arch:        event.Arch,
		Surface:     event.Surface,
		DeviceClass: event.DeviceClass,
		Status:      event.Status,
		Reason:      event.Reason,
		Page:        event.Page,
		Attribution: (*ext.JourneyAttribution)(event.Attribution),
		ScanSummary: (*ext.JourneyScanSummary)(event.ScanSummary),
		Scan:        scan,
		Dropped:     event.Dropped,
		ClockSkew:   event.ClockSkew,
	}
}

func coreJourneyEvent(event ext.JourneyEvent) journey.Event {
	var scan *journey.Scan
	if event.Scan != nil {
		var checks []journey.AgentCheck
		if event.Scan.Checks != nil {
			checks = make([]journey.AgentCheck, len(event.Scan.Checks))
			for i, check := range event.Scan.Checks {
				checks[i] = journey.AgentCheck(check)
			}
		}
		scan = &journey.Scan{
			ID: event.Scan.ID, Trigger: event.Scan.Trigger, StartedAt: event.Scan.StartedAt,
			FinishedAt: event.Scan.FinishedAt, Checks: checks,
		}
	}
	return journey.Event{
		ID:          event.ID,
		Schema:      event.Schema,
		Sequence:    event.Sequence,
		Kind:        event.Kind,
		Source:      event.Source,
		Version:     event.Version,
		OccurredAt:  event.OccurredAt,
		ReceivedAt:  event.ReceivedAt,
		UserID:      event.UserID,
		VisitorID:   event.VisitorID,
		VisitID:     event.VisitID,
		MachineID:   event.MachineID,
		SessionID:   event.SessionID,
		OperationID: event.OperationID,
		AttemptID:   event.AttemptID,
		OS:          event.OS,
		Arch:        event.Arch,
		Surface:     event.Surface,
		DeviceClass: event.DeviceClass,
		Status:      event.Status,
		Reason:      event.Reason,
		Page:        event.Page,
		Attribution: (*journey.Attribution)(event.Attribution),
		ScanSummary: (*journey.ScanSummary)(event.ScanSummary),
		Scan:        scan,
		Dropped:     event.Dropped,
		ClockSkew:   event.ClockSkew,
	}
}
