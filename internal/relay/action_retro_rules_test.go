package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestRetroFactsFlagIdleAndRecurringRules(t *testing.T) {
	ctx := context.Background()
	a := newTestApp()
	current := seedCodenameTask(t, a, "守则复盘")
	base := time.Now().UTC().Add(-10 * 24 * time.Hour)
	for i := 1; i <= 7; i++ {
		start := base.Add(time.Duration(i) * 24 * time.Hour)
		end := start.Add(time.Hour)
		if err := a.tasks.CreateTask(ctx, AgentTask{ID: fmt.Sprintf("tk_history_%d", i), Owner: "userA", Codename: fmt.Sprintf("历史%d", i), State: actionStateEnded, CreatedAt: start, UpdatedAt: end, EndedAt: &end}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := a.rules.Tx(ctx, "userA", nil, func(s *ruleSnapshot) (any, error) {
		for i, id := range []string{"A", "B", "C"} {
			created := base
			if id == "C" {
				created = base.Add(4 * 24 * time.Hour)
			}
			s.put(AccountRule{ID: id, Owner: "userA", Seq: i + 1, OneLine: id, Scenes: []string{"member"}, State: ruleStateActive, Version: 1, CreatedAt: created})
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var events []ruleEvent
	// The first action is also idle: after action 5 is injected, five idle
	// actions remain in total but only two form the latest consecutive streak.
	events = append(events, ruleEvent{RuleID: "A", Kind: ruleEventInjected, ActionID: "tk_history_2", At: base.Add(2*24*time.Hour + time.Minute)})
	for _, i := range []int{2, 6} {
		events = append(events, ruleEvent{RuleID: "B", Kind: ruleEventRecurred, ActionID: fmt.Sprintf("tk_history_%d", i), At: base.Add(time.Duration(i)*24*time.Hour + time.Minute)})
	}
	events = append(events, ruleEvent{RuleID: "A", Kind: ruleEventInjected, ActionID: current, At: time.Now()}, ruleEvent{RuleID: "B", Kind: ruleEventInjected, ActionID: current, At: time.Now()})
	if err := a.rules.AppendEvents(ctx, "userA", events); err != nil {
		t.Fatal(err)
	}
	caller := agentCredential{ID: "rule-fixture", Owner: "userA", Scopes: agentScopes}
	read := func() *retroRuleFacts {
		t.Helper()
		args, _ := json.Marshal(map[string]any{"actionId": current})
		v, err := a.agentToolCall(ctx, caller, sessiontools.GetActionRetroFacts, args)
		if err != nil {
			t.Fatal(err)
		}
		return v.(actionRetroFacts).Rules
	}
	facts := read()
	if facts == nil || len(facts.Injected) != 2 || len(facts.Flags["A"]) != 1 || facts.Flags["A"][0].Flag != "retire_candidate" || facts.Flags["A"][0].IdleStreak != 5 {
		t.Fatalf("idle / injected: %+v", facts)
	}
	var gate *ruleFlag
	for i := range facts.Flags["B"] {
		if facts.Flags["B"][i].Flag == "gate_candidate" {
			gate = &facts.Flags["B"][i]
		}
	}
	if gate == nil || len(gate.Actions) != 2 || gate.Actions[0] != "历史6" || gate.Actions[1] != "历史2" || len(facts.Flags["C"]) != 0 {
		t.Fatalf("recurrences / recent rule: %+v", facts.Flags)
	}
	args, _ := json.Marshal(map[string]any{"actionId": current, "ruleId": "C", "evidence": []map[string]string{{"type": "doc", "ref": "报告.md@1"}}, "idempotencyKey": "not-injected"})
	if _, err := a.agentToolCall(ctx, caller, sessiontools.RecordRuleRecurrence, args); err == nil || !strings.Contains(err.Error(), "rule_not_injected_here") {
		t.Fatalf("uninjected recurrence: %v", err)
	}
	if err := a.rules.AppendEvents(ctx, "userA", []ruleEvent{{RuleID: "A", Kind: ruleEventInjected, ActionID: "tk_history_5", At: base.Add(5*24*time.Hour + time.Minute)}}); err != nil {
		t.Fatal(err)
	}
	if flags := read().Flags["A"]; len(flags) != 0 {
		t.Fatalf("interrupted streak counted as consecutive: %+v", flags)
	}
}
