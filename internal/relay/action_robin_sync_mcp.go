package relay

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func (a *App) actionSyncTool(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		After              string `json:"after,omitempty"`
		Limit              int    `json:"limit,omitempty"`
		SyncID             string `json:"syncId,omitempty"`
		ExpectedGeneration int    `json:"expectedGeneration,omitempty"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	q, ok := a.robinSyncSQL()
	if !ok {
		return nil, errors.New("sync_store_unavailable")
	}
	if tool == sessiontools.RetryActionSync {
		if callerSessionOf(c) != t.MainSessionID || t.MainSessionID == "" {
			return nil, errNotActionHost
		}
		if len(p.SyncID) != 64 || p.ExpectedGeneration < 1 || p.After != "" || p.Limit != 0 {
			return nil, errInvalidArguments
		}
		if err = q.Retry(ctx, c.Owner, t.ID, p.SyncID, callerSessionOf(c), p.ExpectedGeneration, time.Now()); err != nil {
			return nil, err
		}
		a.wakeRobinSync()
		return map[string]any{"status": "queued"}, nil
	}
	if p.SyncID != "" || p.ExpectedGeneration != 0 || len(p.After) > 64 || p.Limit < 0 || p.Limit > 100 {
		return nil, errInvalidArguments
	}
	if p.Limit == 0 {
		p.Limit = 50
	}
	jobs, err := q.List(ctx, c.Owner, t.ID, p.After, p.Limit+1)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(jobs) > p.Limit {
		jobs = jobs[:p.Limit]
		next = jobs[len(jobs)-1].ID
	}
	return map[string]any{"items": jobs, "nextAfter": next}, nil
}
