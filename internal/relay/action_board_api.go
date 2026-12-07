package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

// 本批进度看板：HTTP `GET /v1/actions/{id}/batch-board?coordinator=<laneKey>`。
// 与 MCP 工具 `get_batch_board` 共用同一个服务函数、同一份结构（internal/wire/action_board.go），
// 界面与智能体读同一份状态。
//
// 前端按 wire.BatchBoard 的字段对 mock 开工；观测数据来自 relay 的 lane.git.poll（agent_lane_git）。

type batchBoardRefreshState struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var batchBoardRefresh = batchBoardRefreshState{last: map[string]time.Time{}}

// batchBoard 读一路或多路的观测。callerSession 为空 = 网页用户（owner 级，看全部）；否则按会话角色收窄。
func (a *App) batchBoard(ctx context.Context, t AgentTask, callerSession, coordinator string, refresh bool) (wire.BatchBoard, error) {
	out := wire.BatchBoard{ActionID: t.ID, Lanes: []wire.BatchBoardLane{}, ReadAt: time.Now().UnixMilli()}
	lanes, err := a.dossier.ListLanes(ctx, t.Owner, t.ID)
	if err != nil {
		return out, err
	}
	coord := coordinator
	if callerSession != "" {
		s, ok := a.sessions.Get(callerSession)
		if !ok || s.TaskID != t.ID {
			return out, errBatchBoardNotHost
		}
		switch taskRoleOf(t, s) {
		case taskRoleMain:
		default:
			if s.TaskLane == "" {
				return out, errBatchBoardNotHost
			}
			l, found, lerr := a.dossier.GetLane(ctx, t.Owner, t.ID, s.TaskLane)
			if lerr != nil || !found || l.Role != "coordinator" {
				return out, errBatchBoardNotHost
			}
			if coord != "" && coord != s.TaskLane {
				return out, errBatchBoardNotHost
			}
			coord = s.TaskLane
		}
	}
	if coord != "" {
		c, found, err := a.dossier.GetLane(ctx, t.Owner, t.ID, coord)
		if err != nil {
			return out, err
		}
		if !found || c.Role != "coordinator" {
			return out, errBatchBoardCoordinator
		}
	}
	if refresh {
		a.refreshBatchBoard(ctx, t, lanes)
	}
	byKey := map[string]ActionLane{}
	for _, l := range lanes {
		byKey[l.LaneKey] = l
	}
	if coord != "" {
		cl := byKey[coord]
		v := &wire.BatchBoardCoordinator{LaneKey: cl.LaneKey, SessionID: cl.SessionID, Branch: gitBranchOf(cl)}
		if row, ok, _ := a.laneGit.Get(ctx, t.ID, cl.LaneKey); ok {
			v.Head = row.HeadSHA
			v.PR = batchBoardPR(row)
			v.CI = batchBoardCI(row)
		}
		v.PR = nonNilPR(v.PR)
		v.CI = nilIfEmptyCI(v.CI)
		out.Coordinator = v
	}
	stale := false
	for _, l := range lanes {
		if coord != "" && l.LaneKey != coord && l.Coordinator != coord {
			continue
		}
		v := wire.BatchBoardLane{
			LaneKey:             l.LaneKey,
			Title:               l.Title,
			Status:              l.Status,
			SessionID:           l.SessionID,
			Repo:                gitRepoOf(l),
			Branch:              gitBranchOf(l),
			PR:                  nil,
			InBatch:             laneGitInBatchNA,
			PushedSinceDispatch: false,
		}
		switch {
		case l.SessionID == "":
			v.SessionState = wire.BatchSessionNone
		default:
			s, ok := a.sessions.Get(l.SessionID)
			switch {
			case !ok:
				v.SessionState = wire.BatchSessionNone
			case s.EndedAt != nil:
				v.SessionState = wire.BatchSessionEnded
			case s.PhaseWaiting:
				v.SessionState = wire.BatchSessionWaiting
			default:
				v.SessionState = wire.BatchSessionRunning
			}
		}
		if l.Contract != nil && l.Contract.Git != nil {
			if row, ok, err := a.laneGit.Get(ctx, t.ID, l.LaneKey); err == nil && ok {
				v.Head, v.RevertCheck, v.InBatch, v.Error = row.HeadSHA, row.RevertCheck, row.InBatch, row.LastError
				if !row.HeadSeen.IsZero() {
					v.HeadAt = row.HeadSeen.UnixMilli()
				}
				v.PR = batchBoardPR(row)
				v.CI = batchBoardCI(row)
				if !row.LastPollAt.IsZero() {
					v.PolledAt = row.LastPollAt.UnixMilli()
					if time.Since(row.LastPollAt) > time.Minute {
						stale = true
					}
				} else {
					stale = true
				}
				if v.InBatch == "" {
					v.InBatch = laneGitInBatchUnknown
				}
				if l.Contract.DispatchedAt != nil && row.HeadSHA != "" && row.HeadSeen.After(*l.Contract.DispatchedAt) {
					v.PushedSinceDispatch = true
				}
			}
		} else if l.Coordinator == "" && l.Role != "coordinator" {
			v.InBatch = wire.BatchInBatchNA
		}
		if l.Role == "coordinator" && coord == "" {
			v.InBatch = wire.BatchInBatchNA
		}
		v.PR = nonNilPR(v.PR)
		v.CI = nilIfEmptyCI(v.CI)
		v.ReadyToMerge = v.Head != "" && !v.RevertCheck && v.InBatch != laneGitInBatchYes &&
			(l.Status == laneStatusDelivered || l.Status == laneStatusInReview || l.Status == laneStatusDone)
		out.Lanes = append(out.Lanes, v)
	}
	out.Stale = stale
	return out, nil
}

// refreshBatchBoard 立即补一轮观测，最多等 5 秒；同一行动 30 秒内只生效一次。
func (a *App) refreshBatchBoard(ctx context.Context, t AgentTask, lanes []ActionLane) {
	batchBoardRefresh.mu.Lock()
	if last, ok := batchBoardRefresh.last[t.ID]; ok && time.Since(last) < 30*time.Second {
		batchBoardRefresh.mu.Unlock()
		return
	}
	batchBoardRefresh.last[t.ID] = time.Now()
	batchBoardRefresh.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = a.pollLaneGitRound(rctx)
	}()
	select {
	case <-done:
	case <-rctx.Done():
	}
}

var (
	errBatchBoardNotHost     = &boardError{code: wire.BatchBoardErrNotHost}
	errBatchBoardCoordinator = &boardError{code: wire.BatchBoardErrCoordinatorNotFound}
)

type boardError struct{ code string }

func (e *boardError) Error() string { return e.code }

func gitRepoOf(l ActionLane) string {
	if l.Contract != nil && l.Contract.Git != nil {
		return l.Contract.Git.Repo
	}
	return ""
}

func gitBranchOf(l ActionLane) string {
	if l.Contract != nil && l.Contract.Git != nil {
		return l.Contract.Git.Branch
	}
	return ""
}

func batchBoardPR(row laneGitRow) *wire.BatchBoardPR {
	if row.PRNumber <= 0 || row.PRState == "" {
		return nil
	}
	return &wire.BatchBoardPR{Number: row.PRNumber, State: row.PRState, URL: laneGitPRURL(row)}
}

func batchBoardCI(row laneGitRow) *wire.BatchBoardCI {
	if row.HeadSHA == "" || row.CISHA != row.HeadSHA {
		return nil
	}
	v := &wire.BatchBoardCI{State: row.CIState, Head: row.CISHA}
	for _, c := range row.Checks {
		v.Checks = append(v.Checks, wire.BatchBoardCheck{Name: c.Name, Conclusion: c.Conclusion, URL: c.URL})
		if c.Conclusion == "failure" || c.Conclusion == "timed_out" || c.Conclusion == "action_required" || c.Conclusion == "cancelled" {
			v.Failed = append(v.Failed, c.Name)
		}
	}
	return v
}

// 看板字段的 JSON 形态要求 pr 恒为对象或 null（前端按字段存在性渲染），这里保持 nil → null。
func nonNilPR(v *wire.BatchBoardPR) *wire.BatchBoardPR { return v }

func nilIfEmptyCI(v *wire.BatchBoardCI) *wire.BatchBoardCI {
	if v == nil || v.State == "" {
		return nil
	}
	return v
}

// getBatchBoardMCP 是 MCP 工具 get_batch_board 的入口。
func (a *App) getBatchBoardMCP(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		dossierTarget
		Coordinator string `json:"coordinator"`
		Refresh     bool   `json:"refresh"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errInvalidArguments
	}
	t, err := a.resolveDossierTask(ctx, c.Owner, p.dossierTarget)
	if err != nil {
		return nil, err
	}
	if err := a.authorizeBoardRead(t, c); err != nil {
		return nil, err
	}
	out, err := a.batchBoard(ctx, t, callerSessionOf(c), strings.TrimSpace(p.Coordinator), p.Refresh)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// authorizeBoardRead 允许 owner 级凭据、本行动主持与协理读；普通成员拒。
func (a *App) authorizeBoardRead(t AgentTask, c agentCredential) error {
	caller := callerSessionOf(c)
	if caller == "" {
		return nil
	}
	s, ok := a.sessions.Get(caller)
	if !ok || s.TaskID != t.ID {
		return errBatchBoardNotHost
	}
	if taskRoleOf(t, s) == taskRoleMain {
		return nil
	}
	if s.TaskLane != "" {
		if l, found, _ := a.dossier.GetLane(context.Background(), t.Owner, t.ID, s.TaskLane); found && l.Role == "coordinator" {
			return nil
		}
	}
	return errBatchBoardNotHost
}

func (a *App) getActionBatchBoard(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	t, ok := a.taskOf(c.Param("id"))
	if !ok || t.Owner != actor || t.DeletedAt != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": wire.BatchBoardErrNotFound})
		return
	}
	refresh := c.Query("refresh") == "true" || c.Query("refresh") == "1"
	out, err := a.batchBoard(c.Request.Context(), t, "", strings.TrimSpace(c.Query("coordinator")), refresh)
	if err != nil {
		status := http.StatusBadRequest
		if be, ok := err.(*boardError); ok {
			switch be.code {
			case wire.BatchBoardErrNotFound:
				status = http.StatusNotFound
			}
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, out)
}
