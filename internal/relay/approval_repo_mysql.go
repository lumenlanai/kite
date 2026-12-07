package relay

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/wire"
)

// ApprovalRepo 持久化审批 Inbox：relay 重启后 ApprovalStore.Hydrate
// 从此回填待决 + 已处理流水。nil repo（DSN 空）退纯内存，ApprovalStore 不写穿（重启即丢）。
type ApprovalRepo interface {
	// SavePending upsert 一条待决审批（含整条 PermissionRequest payload）。
	SavePending(p PendingApproval) error
	// DeletePending 删一条待决（落定 / 机器离线丢弃时）。
	DeletePending(reqID string) error
	// ResolvePending 原子写入已处理流水并删除待决。
	ResolvePending(r ResolvedApproval) error
	// LoadPending 读全部待决（启动回填用）。
	LoadPending() ([]PendingApproval, error)
	// LoadResolved 读最近 limit 条已处理流水（按时间倒序，启动回填用）。
	LoadResolved(limit int) ([]ResolvedApproval, error)
}

// mysqlApprovalRepo 是 ApprovalRepo 的 MySQL 实现。
type mysqlApprovalRepo struct {
	pg                    *MySQLStore
	pendingCL, resolvedCL *cache.Resident
	residentMuCL          sync.Mutex
}

// NewMysqlApprovalRepo 构建 MySQL 审批仓。
func NewMysqlApprovalRepo(pg *MySQLStore) *mysqlApprovalRepo {
	return &mysqlApprovalRepo{pg: pg, pendingCL: standaloneResidentCL("approvals_pending"), resolvedCL: standaloneResidentCL("approvals_resolved")}
}

func (r *mysqlApprovalRepo) queryCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.pg.ctx, 10*time.Second)
}

func (r *mysqlApprovalRepo) SavePending(p PendingApproval) error {
	payload, err := json.Marshal(p.Req)
	if err != nil {
		return err
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.approvalResidentCL(false).Write(ctx, func(ctx context.Context) error {
		_, err := r.pg.db.ExecContext(ctx, `
		INSERT INTO approvals_pending (req_id, session_id, machine_id, agent, payload, at)
		VALUES (?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE
			session_id=VALUES(session_id),
			machine_id=VALUES(machine_id),
			agent=VALUES(agent),
			payload=VALUES(payload),
			at=VALUES(at)
	`, p.Req.ReqID, p.Req.SessionID, p.MachineID, p.Agent, payload, p.At)
		return err
	})
}

func (r *mysqlApprovalRepo) DeletePending(reqID string) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.approvalResidentCL(false).Write(ctx, func(ctx context.Context) error {
		_, err := r.pg.db.ExecContext(ctx, `DELETE FROM approvals_pending WHERE req_id=?`, reqID)
		return err
	})
}

func (r *mysqlApprovalRepo) ResolvePending(rv ResolvedApproval) error {
	ctx, cancel := r.queryCtx()
	defer cancel()
	return r.approvalResidentCL(false).Write(ctx, func(ctx context.Context) error {
		return r.approvalResidentCL(true).Write(ctx, func(ctx context.Context) error {
			tx, err := r.pg.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			_, err = tx.ExecContext(ctx, `
		INSERT INTO approvals_resolved (req_id, machine_id, agent, command, decision, at)
		VALUES (?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE decision=VALUES(decision)
	`, rv.ReqID, rv.MachineID, rv.Agent, rv.Command, string(rv.Decision), rv.At)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM approvals_pending WHERE req_id=?", rv.ReqID); err != nil {
				return err
			}
			return tx.Commit()
		})
	})
}

func (r *mysqlApprovalRepo) LoadPending() ([]PendingApproval, error) {
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT req_id, session_id, machine_id, agent, payload, at FROM approvals_pending`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingApproval
	for rows.Next() {
		var (
			reqID, sessionID, machineID, agent string
			payload                            []byte
			at                                 time.Time
		)
		if err := rows.Scan(&reqID, &sessionID, &machineID, &agent, &payload, &at); err != nil {
			return nil, err
		}
		var req wire.PermissionRequest
		if err := json.Unmarshal(payload, &req); err != nil {
			// payload 损坏：跳过该条（不让一条坏数据阻断整段回填），但保证关键字段兜底。
			req = wire.PermissionRequest{ReqID: reqID, SessionID: sessionID, MachineID: machineID}
		}
		req.ReqID = reqID
		out = append(out, PendingApproval{Req: req, MachineID: machineID, Agent: agent, At: at})
	}
	return out, rows.Err()
}

func (r *mysqlApprovalRepo) LoadResolved(limit int) ([]ResolvedApproval, error) {
	if limit <= 0 {
		limit = 200
	}
	ctx, cancel := r.queryCtx()
	defer cancel()
	rows, err := r.pg.db.QueryContext(ctx, `
		SELECT req_id, machine_id, agent, command, decision, at
		FROM approvals_resolved ORDER BY at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ResolvedApproval
	for rows.Next() {
		var rv ResolvedApproval
		var decision string
		if err := rows.Scan(&rv.ReqID, &rv.MachineID, &rv.Agent, &rv.Command, &decision, &rv.At); err != nil {
			return nil, err
		}
		rv.Decision = wire.Decision(decision)
		out = append(out, rv)
	}
	return out, rows.Err()
}
