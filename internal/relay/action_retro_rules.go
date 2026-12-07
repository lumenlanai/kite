package relay

import "context"

type retroRuleFacts struct {
	Injected    []ruleEvent           `json:"injected"`
	Recurrences []ruleEvent           `json:"recurrences"`
	GateEvents  []ruleEvent           `json:"gateEvents"`
	Flags       map[string][]ruleFlag `json:"flags"`
}

func (a *App) actionRetroRules(ctx context.Context, task AgentTask) (*retroRuleFacts, error) {
	out := &retroRuleFacts{Injected: []ruleEvent{}, Recurrences: []ruleEvent{}, GateEvents: []ruleEvent{}, Flags: map[string][]ruleFlag{}}
	if a.rules == nil {
		return nil, nil
	}
	events, err := a.rules.Events(ctx, task.Owner, "")
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		switch event.Kind {
		case ruleEventInjected:
			if event.ActionID == task.ID {
				out.Injected = append(out.Injected, event)
			}
		case ruleEventRecurred:
			if event.ActionID == task.ID {
				out.Recurrences = append(out.Recurrences, event)
			}
		case ruleEventGateLapsed, ruleEventGateRestored:
			if !event.At.Before(task.CreatedAt) && (task.EndedAt == nil || !event.At.After(*task.EndedAt)) {
				out.GateEvents = append(out.GateEvents, event)
			}
		}
	}
	snap, err := a.rules.Snapshot(ctx, task.Owner)
	if err != nil {
		return nil, err
	}
	metadata, err := a.ruleListMetadata(ctx, task.Owner, snap)
	if err != nil {
		return nil, err
	}
	for id, m := range metadata {
		if len(m.Flags) > 0 {
			out.Flags[id] = m.Flags
		}
	}
	return out, nil
}
