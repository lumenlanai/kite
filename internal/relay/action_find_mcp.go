package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
)

func (a *App) agentFindAction(ctx context.Context, c agentCredential, owner string, raw json.RawMessage) (any, error) {
	var p struct {
		Query *string `json:"query"`
		Kind  string  `json:"kind,omitempty"`
		Limit *int    `json:"limit,omitempty"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	query := ""
	if p.Query != nil {
		query = strings.TrimSpace(*p.Query)
	}
	kind, err := actionKindArgument(raw, p.Kind, "codename")
	if err != nil {
		return nil, err
	}
	if p.Limit != nil && (*p.Limit < 1 || *p.Limit > 30) {
		return nil, errInvalidArguments
	}
	if query == "" {
		if kind != "codename" {
			return nil, errInvalidArguments
		}
		limit := 10
		if p.Limit != nil {
			limit = *p.Limit
		}
		recent, err := a.findRecentActions(ctx, owner, c, limit)
		if err != nil {
			return nil, err
		}
		return map[string]any{"actions": recent}, nil
	}
	var list []actionHeadView
	if len(c.Machines) == 0 {
		list, err = a.findAction(ctx, owner, query, kind)
	} else {
		list, err = a.findActionForActor(ctx, owner, a.dossierActorOf(c), query, kind)
	}
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []actionHeadView{}
	}
	return map[string]any{"actions": list}, nil
}

// findActionRecentView is one recent action row for kite_find_action without a query.
type findActionRecentView struct {
	ID       string     `json:"id"`
	Codename string     `json:"codename"`
	State    string     `json:"state"`
	EndedAt  *time.Time `json:"endedAt"`
}

// findRecentActions lists recent codename actions (in progress and ended, not
// deleted) in creation order for the empty-query branch. Machine-scoped
// credentials keep the same visibility filter as findActionForActor; filtering
// never backfills past limit.
func (a *App) findRecentActions(ctx context.Context, owner string, c agentCredential, limit int) ([]findActionRecentView, error) {
	if a.tasks == nil {
		return nil, errors.New("request_unavailable")
	}
	tasks, err := a.tasks.ListTasksByKind(ctx, owner, "codename", limit)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	restricted := c.App == nil && (len(c.Machines) > 0 || c.MachineMode == machineModeExhausted)
	var actor dossierActor
	if restricted {
		actor = a.dossierActorOf(c)
	}
	out := make([]findActionRecentView, 0, len(tasks))
	for _, task := range tasks {
		if task.Owner != owner || task.DeletedAt != nil || restricted && !actionVisibleToActor(a, actor, task) {
			continue
		}
		out = append(out, findActionRecentView{ID: task.ID, Codename: task.Codename, State: task.codenameState(), EndedAt: task.EndedAt})
	}
	return out, nil
}

func actionVisibleToActor(a *App, actor dossierActor, task AgentTask) bool {
	if actor.Kind != dossierActorCredential || actor.MachineOK == nil {
		return true
	}
	main, found := a.sessions.Get(task.MainSessionID)
	if !task.hasCodename() {
		return found && main.MachineID != "" && actor.MachineOK(main.MachineID)
	}
	return !found || main.MachineID == "" || actor.MachineOK(main.MachineID)
}
