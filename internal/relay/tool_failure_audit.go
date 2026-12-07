package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// Reuse task.dossier and its existing audit retention/owner deletion. Only field
// names survive this boundary; no argument values or raw error messages are stored.
type toolFailureAudit struct {
	Operation           string   `json:"operation"`
	Tool                string   `json:"tool"`
	ErrorCode           string   `json:"errorCode"`
	Parameters          []string `json:"parameters"`
	ParametersTruncated bool     `json:"parametersTruncated,omitempty"`
}
type retroToolFailure struct {
	Tool                    string         `json:"tool"`
	ErrorCode               string         `json:"errorCode"`
	Count                   int            `json:"count"`
	LastAt                  time.Time      `json:"lastAt"`
	LastParameters          []string       `json:"lastParameters"`
	Sessions                map[string]int `json:"sessions"`
	LastParametersTruncated bool           `json:"lastParametersTruncated,omitempty"`
}

func toolParameterNames(raw json.RawMessage, schema map[string]any) ([]string, bool) {
	names := map[string]bool{}
	truncated := false
	var walk func(any, map[string]any, string, int)
	walk = func(v any, shape map[string]any, path string, depth int) {
		if depth > 16 || len(path) > 128 {
			truncated = true
			return
		}
		switch value := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(value))
			for key := range value {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			props, _ := shape["properties"].(map[string]any)
			for _, key := range keys {
				childShape, known := props[key].(map[string]any)
				if !known {
					// Caller-controlled keys can themselves contain private values.
					key = "<unknown>"
				}
				next := key
				if path != "" {
					next = path + "." + key
				}
				if len(next) > 128 || len(names) >= 64 {
					truncated = true
					continue
				}
				names[next] = true
				if known {
					walk(value[key], childShape, next, depth+1)
				}
			}
		case []any:
			for _, child := range value {
				itemShape, _ := shape["items"].(map[string]any)
				walk(child, itemShape, path+"[]", depth+1)
			}
		}
	}
	var value any
	if json.Unmarshal(raw, &value) == nil {
		walk(value, schema, "", 0)
	} else {
		truncated = true
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, truncated
}

func (a *App) toolFailureRecorder(ctx context.Context, owner, sid, tool string, raw json.RawMessage) func(error) {
	noop := func(error) {}
	if a.audit == nil || sid == "" || a.tasks == nil {
		return noop
	}
	s, ok := a.sessions.Get(sid)
	if !ok || s.TaskID == "" {
		return noop
	}
	// Capture the session’s task ID now, but do no DB read, schema construction or argument
	// traversal on successful calls. This observer must stay cheap for uploads.
	return func(err error) {
		if err == nil {
			return
		}
		if !a.ownsMachine(owner, s.MachineID) {
			return
		}
		var task AgentTask
		// A failed start already resolved authoritative caller facts. Reuse that
		// exact snapshot, so this observer does not add a second read or branch.
		if facts, ok := ctx.Value(startCallerFactsKey{}).(*startCallerFacts); ok && facts.task.ID == s.TaskID && facts.task.Owner == owner && facts.err == nil {
			task = facts.task
		} else {
			readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			var found bool
			var readErr error
			task, found, readErr = a.tasks.GetTask(readCtx, s.TaskID)
			if readErr != nil || !found || task.Owner != owner {
				return
			}
		}
		name := sessiontools.Canonical(tool)
		known := false
		var parameterSchema map[string]any
		for _, t := range a.actionArgumentTools(sid) {
			if sessiontools.Canonical(t.Name) == name {
				known = true
				parameterSchema = t.InputSchema
				break
			}
		}
		if !known {
			name = "unknown_tool"
		}
		parameters, truncated := toolParameterNames(raw, parameterSchema)
		code := err.Error()
		if !stableCodeShape.MatchString(code) {
			code = "request_unavailable"
		}
		fact := toolFailureAudit{Operation: "tool_failure", Tool: name, ErrorCode: code, Parameters: parameters, ParametersTruncated: truncated}
		data, marshalErr := json.Marshal(fact)
		if marshalErr != nil {
			return
		}
		a.audit.Log(AuditEntry{At: time.Now().UTC(), Kind: AuditTaskDossier, Actor: owner, Target: task.ID, SessionID: sid, MachineID: s.MachineID, Result: "error", Detail: string(data)})
	}
}

func (a *App) actionToolFailures(ctx context.Context, t AgentTask) ([]retroToolFailure, string, error) {
	out := []retroToolFailure{}
	if a.audit == nil {
		return out, "unavailable", nil
	}
	rows, err := queryAuditContext(ctx, a.audit, AuditQuery{Actor: t.Owner, Target: t.ID, Kind: AuditTaskDossier, Result: "error", Since: t.CreatedAt, Until: time.Now().UTC()})
	if err != nil {
		return nil, "unavailable", errors.New("audit_unavailable")
	}
	groups := map[string]*retroToolFailure{}
	for _, row := range rows {
		if row.Actor != t.Owner || row.Target != t.ID || row.Kind != AuditTaskDossier || row.Result != "error" {
			continue
		}
		var f toolFailureAudit
		if json.Unmarshal([]byte(row.Detail), &f) != nil || f.Operation != "tool_failure" || f.Tool == "" || !stableCodeShape.MatchString(f.ErrorCode) {
			continue
		}
		key := f.Tool + "\x00" + f.ErrorCode
		g := groups[key]
		if g == nil {
			g = &retroToolFailure{Tool: f.Tool, ErrorCode: f.ErrorCode, Sessions: map[string]int{}}
			groups[key] = g
		}
		g.Count++
		g.Sessions[row.SessionID]++
		if g.LastAt.IsZero() || row.At.After(g.LastAt) {
			g.LastAt = row.At
			g.LastParameters = f.Parameters
			g.LastParametersTruncated = f.ParametersTruncated
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, *groups[k])
	}
	return out, "retained_audit", nil
}
