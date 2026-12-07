package relay

import (
	"context"
	"encoding/json"
	"sort"
	"time"
)

type ruleFlag struct {
	Flag       string   `json:"flag"`
	IdleStreak int      `json:"idleStreak,omitempty"`
	Actions    []string `json:"actions,omitempty"`
}
type ruleLastInjection struct {
	ActionID string    `json:"actionId"`
	Codename string    `json:"codename"`
	At       time.Time `json:"at"`
}
type ruleListInfo struct {
	Flags        []ruleFlag
	LastInjected *ruleLastInjection
}

func (a *App) ruleListMetadata(ctx context.Context, owner string, snap *ruleSnapshot) (map[string]ruleListInfo, error) {
	out := make(map[string]ruleListInfo, len(snap.Rules))
	if a.tasks == nil {
		for _, r := range snap.Rules {
			out[r.ID] = ruleListInfo{Flags: []ruleFlag{}}
		}
		return out, nil
	}
	events, err := a.rules.Events(ctx, owner, "")
	if err != nil {
		return nil, err
	}
	ended, err := a.tasks.ListEndedCodenameForRules(ctx, owner, 50)
	if err != nil {
		return nil, err
	}
	parents := map[string][]string{}
	for _, e := range events {
		if e.Kind == ruleEventMerged {
			var detail struct {
				Into string `json:"into"`
			}
			if json.Unmarshal(e.Detail, &detail) == nil && detail.Into != "" {
				parents[detail.Into] = append(parents[detail.Into], e.RuleID)
			}
		}
	}
	tasks := map[string]AgentTask{}
	for _, e := range events {
		if e.ActionID == "" {
			continue
		}
		if _, ok := tasks[e.ActionID]; ok {
			continue
		}
		t, found, err := a.tasks.GetTask(ctx, e.ActionID)
		if err != nil {
			return nil, err
		}
		if found && t.Owner == owner && t.DeletedAt == nil {
			tasks[e.ActionID] = t
		} else {
			tasks[e.ActionID] = AgentTask{}
		}
	}
	for _, rule := range snap.Rules {
		info := ruleListInfo{Flags: []ruleFlag{}}
		lineage := map[string]bool{}
		var walk func(string)
		walk = func(id string) {
			if lineage[id] {
				return
			}
			lineage[id] = true
			for _, p := range parents[id] {
				walk(p)
			}
		}
		walk(rule.ID)
		injected := map[string]bool{}
		recurred := map[string]time.Time{}
		for _, e := range events {
			if !lineage[e.RuleID] {
				continue
			}
			t := tasks[e.ActionID]
			if t.ID == "" {
				continue
			}
			switch e.Kind {
			case ruleEventInjected:
				injected[e.ActionID] = true
				if info.LastInjected == nil || e.At.After(info.LastInjected.At) {
					info.LastInjected = &ruleLastInjection{ActionID: t.ID, Codename: t.Codename, At: e.At}
				}
			case ruleEventRecurred:
				if e.At.After(recurred[e.ActionID]) {
					recurred[e.ActionID] = e.At
				}
			}
		}
		if rule.inUse() {
			streak := 0
			for _, action := range ended {
				if action.CreatedAt.Before(rule.CreatedAt) {
					continue
				}
				if injected[action.ID] {
					break
				}
				streak++
			}
			if streak >= 5 {
				info.Flags = append(info.Flags, ruleFlag{Flag: "retire_candidate", IdleStreak: streak})
			}
		}
		if len(recurred) >= 2 {
			ids := make([]string, 0, len(recurred))
			for id := range recurred {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return recurred[ids[i]].After(recurred[ids[j]]) })
			codes := make([]string, 0, len(ids))
			for _, id := range ids {
				if tasks[id].Codename != "" {
					codes = append(codes, tasks[id].Codename)
				}
			}
			if len(codes) >= 2 {
				info.Flags = append(info.Flags, ruleFlag{Flag: "gate_candidate", Actions: codes})
			}
		}
		out[rule.ID] = info
	}
	return out, nil
}
