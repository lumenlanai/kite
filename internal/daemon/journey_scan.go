package daemon

import (
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/journey"
	"github.com/lumenlanai/kite/wire"
)

// noteJourney 把核心记下的诊断旅程事件放进诊断队列（journey.go）；链接还没起来时不记。
func (l *RelayLink) noteJourney(e journey.Event) { l.journey.noteJourney(e) }

func (l *RelayLink) journeyScanStarted(id, trigger string, started time.Time) string {
	if !journey.ValidID(id) {
		id = uuid.NewString()
	}
	l.noteJourney(journey.Event{Kind: "scan_started", OperationID: id, OccurredAt: started, Status: "running"})
	return id
}
func (l *RelayLink) journeyScanFinished(id, trigger string, started time.Time, agents []wire.AgentInfo) {
	checks := []journey.AgentCheck{}
	for _, agent := range agents {
		// An agent someone added by hand has no name a record may carry; leaving
		// it in would have the whole scan refused.
		if agent.Diagnostic != nil && journey.KnownAgent(agent.Diagnostic.Agent) {
			checks = append(checks, *agent.Diagnostic)
		}
	}
	l.noteJourney(journey.Event{Kind: "scan_finished", OperationID: id, Status: "completed", Scan: &journey.Scan{ID: id, Trigger: trigger, StartedAt: started, FinishedAt: time.Now().UTC(), Checks: checks}})
}
