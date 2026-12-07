package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
)

type ruleEvidence struct {
	Type string `json:"type"`
	Ref  string `json:"ref"`
}
type recordRuleRecurrenceArgs struct {
	ActionID       string         `json:"actionId"`
	Codename       string         `json:"codename"`
	RuleID         string         `json:"ruleId"`
	LaneKey        string         `json:"laneKey"`
	Evidence       []ruleEvidence `json:"evidence"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

func (a *App) recordRuleRecurrence(ctx context.Context, c agentCredential, p recordRuleRecurrenceArgs, now time.Time) (any, error) {
	if len(p.Evidence) < 1 || len(p.Evidence) > 5 {
		return nil, &ruleError{code: "rule_evidence_required"}
	}
	for _, item := range p.Evidence {
		if (item.Type != "doc" && item.Type != "pr" && item.Type != "commit" && item.Type != "decision") || strings.TrimSpace(item.Ref) == "" || len(item.Ref) > 1000 {
			return nil, &ruleError{code: "rule_evidence_required"}
		}
	}
	if p.LaneKey != "" && !validLaneKey(p.LaneKey) {
		return nil, errInvalidArguments
	}
	task, err := a.resolveDossierTask(ctx, c.Owner, dossierTarget{ActionID: p.ActionID, Codename: p.Codename})
	if err != nil {
		return nil, err
	}
	if sid := callerSessionOf(c); sid != "" && (sid != task.MainSessionID || task.MainSessionID == "") {
		return nil, errors.New("not_action_host")
	}
	snap, err := a.rules.Snapshot(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if _, found := snap.find(p.RuleID); !found {
		return nil, ruleNotFound(p.RuleID)
	}
	events, err := a.rules.Events(ctx, c.Owner, ruleEventInjected)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	injected := false
	for _, event := range events {
		if event.ActionID == task.ID && event.RuleID == p.RuleID {
			injected = true
			break
		}
	}
	if !injected {
		return nil, &ruleError{code: "rule_not_injected_here"}
	}
	target := "host"
	if p.LaneKey != "" {
		target = "lane:" + p.LaneKey
	}
	if p.LaneKey != "" {
		_, found, err := a.dossier.GetLane(ctx, c.Owner, task.ID, p.LaneKey)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if !found {
			return nil, errors.New("lane_not_found")
		}
	}
	return a.ruleCommit(ctx, c, "record_rule_recurrence", p.IdempotencyKey, ruleKeyed(p), nil, func(s *ruleSnapshot, _ ruleWriter) (any, error) {
		idx, found := s.find(p.RuleID)
		if !found {
			return nil, ruleNotFound(p.RuleID)
		}
		rule := s.Rules[idx]
		detail, _ := json.Marshal(map[string]any{"evidence": p.Evidence})
		dedupe := digest.SHA256Hex(c.Owner + "\x00" + ruleEventRecurred + "\x00" + rule.ID + "\x00" + task.ID + "\x00" + target)
		s.emit(ruleEvent{RuleID: rule.ID, RuleVersion: rule.Version, Kind: ruleEventRecurred, ActionID: task.ID, LaneKey: p.LaneKey, SessionID: callerSessionOf(c), Detail: detail, Dedupe: dedupe, At: now})
		return map[string]any{"ruleId": rule.ID, "actionId": task.ID, "recorded": true}, nil
	})
}
