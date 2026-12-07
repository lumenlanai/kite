package relay

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
)

type actionDeviceSession struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Agent string `json:"agent"`
	Role  string `json:"role"`
}
type actionDevice struct {
	ID              string                `json:"id"`
	DisplayName     string                `json:"displayName,omitempty"`
	Hostname        string                `json:"hostname,omitempty"`
	OS              string                `json:"os,omitempty"`
	Online          bool                  `json:"online"`
	ConnectedAt     time.Time             `json:"connectedAt,omitzero"`
	OfflineSince    time.Time             `json:"offlineSince,omitzero"`
	LastSeen        time.Time             `json:"lastSeen,omitzero"`
	DaemonVersion   string                `json:"daemonVersion,omitempty"`
	DaemonStartedAt string                `json:"daemonStartedAt,omitempty"`
	Agents          []AgentInfo           `json:"agents"`
	Sessions        []actionDeviceSession `json:"sessions"`
}

func (a *App) actionDevices(ctx context.Context, owner, taskID string) (any, error) {
	if taskID == "" || len(taskID) > 160 {
		return nil, errors.New("invalid_arguments")
	}
	t, ok, err := a.tasks.GetTask(ctx, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !ok || t.Owner != owner || t.DeletedAt != nil {
		return nil, errors.New("not_found")
	}
	ids, err := a.tasks.ListDeviceIDs(ctx, owner, taskID)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	related := map[string]bool{}
	for _, id := range ids {
		related[id] = true
	}
	if launch := decodeLaunch(t.LaunchJSON); launch.MachineID != "" {
		related[launch.MachineID] = true
	}
	running := map[string][]actionDeviceSession{}
	for _, s := range a.taskSessions(taskID) {
		related[s.MachineID] = true
		if s.Running && a.sessionAccessibleTo(owner, s.ID) {
			running[s.MachineID] = append(running[s.MachineID], actionDeviceSession{ID: s.ID, Title: a.sessionDisplayTitle(s), Agent: s.Agent, Role: s.TaskRole})
		}
	}
	out := []actionDevice{}
	for _, m := range a.buildFleetSnapshotFor(owner).Machines {
		if !related[m.ID] || !machineInCredentialScope(ctx, m.ID) {
			continue
		}
		ss := running[m.ID]
		if ss == nil {
			ss = []actionDeviceSession{}
		}
		sort.Slice(ss, func(i, j int) bool { return ss[i].ID < ss[j].ID })
		out = append(out, actionDevice{ID: m.ID, DisplayName: m.DisplayName, Hostname: m.Hostname, OS: m.OS, Online: m.Online, ConnectedAt: m.ConnectedAt, OfflineSince: m.OfflineSince, LastSeen: m.LastSeen, DaemonVersion: m.DaemonVersion, DaemonStartedAt: m.DaemonStartedAt, Agents: m.Agents, Sessions: ss})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return map[string]any{"actionId": taskID, "devices": out}, nil
}
func (a *App) getActionDevices(c *gin.Context) {
	out, err := a.actionDevices(c.Request.Context(), webActor(c), c.Param("id"))
	if err != nil {
		restartHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}

// No pagination cap: an old removed member beyond the usual 500-row history
// window must still contribute its computer. Current and archived device assignments
// are queried by task identity; task ownership is verified before this method.
func (s *mysqlAgentTaskStore) ListDeviceIDs(ctx context.Context, owner, taskID string) ([]string, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT machine_id FROM sessions WHERE task_id=? UNION SELECT machine_id FROM agent_task_members WHERE owner=? AND task_id=?`, taskID, owner, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}
func (s *memAgentTaskStore) ListDeviceIDs(ctx context.Context, owner, taskID string) ([]string, error) {
	members, err := s.ListMembers(ctx, owner, taskID)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, m := range members {
		ids = append(ids, m.MachineID)
	}
	return ids, nil
}
