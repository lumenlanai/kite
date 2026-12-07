package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type memberEventPrefs struct {
	TaskID          string   `json:"taskId"`
	Events          []string `json:"events"`
	IntervalSeconds int      `json:"intervalSeconds"`
	StalledSeconds  int      `json:"stalledSeconds"`
	// Version 1（保存的设置）：Events 是全部可推类型里勾上的那些；更早的设置只认识五个老类型，
	// 之后新增的类型按默认开启。
	Version int `json:"version,omitempty"`
}

func (p memberEventPrefs) explicit(string) bool { return p.Version >= 1 }

type memberPrefsStore struct {
	mu   sync.Mutex
	rows map[string]memberEventPrefs
	db   *sql.DB
}

func defaultMemberPrefs(task string) memberEventPrefs {
	return memberEventPrefs{TaskID: task, Events: []string{sessiontools.EventSessionIdle, sessiontools.EventSessionWaiting, sessiontools.EventSessionStalled, sessiontools.EventSessionStalledByModel, sessiontools.EventSessionEnded, sessiontools.EventSessionResumed, sessiontools.EventSessionStatus, sessiontools.EventSubmissionRequested, sessiontools.EventMemberWaitingHost, sessiontools.EventSessionNotice}, IntervalSeconds: 60, StalledSeconds: 600, Version: 2}
}
func (s *memberPrefsStore) get(ctx context.Context, owner, task string) (memberEventPrefs, error) {
	if s.db != nil {
		var raw []byte
		err := s.db.QueryRowContext(ctx, "SELECT prefs_json FROM agent_task_event_prefs WHERE owner=? AND task_id=?", owner, task).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return defaultMemberPrefs(task), nil
		}
		if err != nil {
			return memberEventPrefs{}, err
		}
		var p memberEventPrefs
		err = json.Unmarshal(raw, &p)
		return upgradeMemberPrefs(p), err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.rows[owner+"/"+task]
	if !ok {
		return defaultMemberPrefs(task), nil
	}
	p.Events = append([]string{}, p.Events...)
	return upgradeMemberPrefs(p), nil
}

// upgradeMemberPrefs enables the new event for settings saved before v2.
func upgradeMemberPrefs(p memberEventPrefs) memberEventPrefs {
	if p.Version < 2 {
		for _, event := range p.Events {
			if event == sessiontools.EventSessionStalledByModel {
				return p
			}
		}
		p.Events = append(p.Events, sessiontools.EventSessionStalledByModel)
	}
	return p
}

func (s *memberPrefsStore) set(ctx context.Context, owner string, p memberEventPrefs) error {
	if s.db != nil {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = s.db.ExecContext(ctx, "INSERT INTO agent_task_event_prefs (owner,task_id,prefs_json) VALUES (?,?,?) ON DUPLICATE KEY UPDATE prefs_json=VALUES(prefs_json)", owner, p.TaskID, raw)
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rows == nil {
		s.rows = map[string]memberEventPrefs{}
	}
	p.Events = append([]string{}, p.Events...)
	s.rows[owner+"/"+p.TaskID] = p
	return nil
}
func (a *App) agentSetMemberEvents(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var input struct {
		ActionID        string   `json:"actionId"`
		Events          []string `json:"events"`
		IntervalSeconds int      `json:"intervalSeconds"`
		StalledSeconds  int      `json:"stalledSeconds"`
	}
	if jsonx.DecodeStrict(raw, &input) != nil {
		return nil, errors.New("invalid_arguments")
	}
	p := memberEventPrefs{TaskID: input.ActionID, Events: input.Events, IntervalSeconds: input.IntervalSeconds, StalledSeconds: input.StalledSeconds}
	if p.TaskID == "" || len(p.TaskID) > 64 || p.Events == nil || len(p.Events) > 10 || p.IntervalSeconds < 0 || p.IntervalSeconds > 3600 || p.StalledSeconds < 120 || p.StalledSeconds > 86400 {
		return nil, errors.New("invalid_arguments")
	}
	seen := map[string]bool{}
	for _, kind := range p.Events {
		if !isMemberEvent(kind) || seen[kind] {
			return nil, errors.New("invalid_arguments")
		}
		seen[kind] = true
	}
	p.Version = 2
	task, ok := a.taskOf(p.TaskID)
	if !ok || task.Owner != c.Owner {
		return nil, errors.New("task_not_found")
	}
	caller := callerSessionOf(c)
	if caller != "" {
		if task.MainSessionID != caller {
			return nil, errors.New("not_dispatcher")
		}
	} else {
		main, found := a.sessions.Get(task.MainSessionID)
		if !found || c.ID == "" || main.DispatchedByCredential != c.ID {
			return nil, errors.New("not_dispatcher")
		}
	}
	if err := a.memberPrefs.set(ctx, c.Owner, p); err != nil {
		return nil, errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: c.Owner, SessionID: task.MainSessionID, Result: "configured", Detail: "tool=set_member_events task=" + p.TaskID})
	return p, nil
}
