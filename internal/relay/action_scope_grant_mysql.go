package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/sqlx"
)

const actionScopeGrantCols = `owner, project_id, node_id, scopes_key, scopes_json,
	decision, decided_by, decided_at, consumed_at, created_at`

func scanActionScopeGrant(scan func(...any) error) (ActionScopeGrant, error) {
	var grant ActionScopeGrant
	var scopesRaw []byte
	var consumedAt sql.NullTime
	if err := scan(
		&grant.Owner, &grant.ProjectID, &grant.NodeID, &grant.ScopesKey, &scopesRaw,
		&grant.Decision, &grant.DecidedBy, &grant.DecidedAt, &consumedAt, &grant.CreatedAt,
	); err != nil {
		return ActionScopeGrant{}, err
	}
	if len(scopesRaw) > 0 {
		_ = json.Unmarshal(scopesRaw, &grant.Scopes)
	}
	if consumedAt.Valid {
		grant.ConsumedAt = consumedAt.Time.UTC()
	}
	grant.DecidedAt = grant.DecidedAt.UTC()
	grant.CreatedAt = grant.CreatedAt.UTC()
	return grant, nil
}

func (r *mysqlActionRuntimeRepo) PutActionScopeGrant(
	ctx context.Context,
	grant ActionScopeGrant,
) (ActionScopeGrant, error) {
	if !normalizeActionScopeGrant(&grant) {
		return ActionScopeGrant{}, errActionRuntimeInvalid
	}
	if grant.CreatedAt.IsZero() {
		grant.CreatedAt = time.Now().UTC()
	}
	scopesRaw, err := json.Marshal(grant.Scopes)
	if err != nil {
		return ActionScopeGrant{}, err
	}
	// 🔴 已经表过态就不改写（INSERT IGNORE 语义）：一次批准不能被后来的一次调用悄悄翻成
	// 拒绝，反之亦然。用户改主意走的是新一轮提问，那会是另一次表态、另一把键。
	if _, err := r.pg.db.ExecContext(ctx,
		`INSERT INTO action_scope_grants (`+actionScopeGrantCols+`)
		 VALUES (?,?,?,?,?,?,?,?,?,?)
		 ON DUPLICATE KEY UPDATE owner=owner`,
		grant.Owner, grant.ProjectID, grant.NodeID, grant.ScopesKey, scopesRaw,
		grant.Decision, grant.DecidedBy, grant.DecidedAt,
		sqlx.TimeOrNull(timePointer(grant.ConsumedAt)), grant.CreatedAt,
	); err != nil {
		return ActionScopeGrant{}, err
	}
	stored, found, err := r.FindActionScopeGrant(
		ctx, grant.Owner, grant.ProjectID, grant.NodeID, grant.ScopesKey,
	)
	if err != nil {
		return ActionScopeGrant{}, err
	}
	if !found {
		return grant, nil
	}
	return stored, nil
}

func (r *mysqlActionRuntimeRepo) FindActionScopeGrant(
	ctx context.Context,
	owner, projectID, nodeID, scopesKey string,
) (ActionScopeGrant, bool, error) {
	if strings.TrimSpace(scopesKey) == "" {
		return ActionScopeGrant{}, false, nil
	}
	grant, err := scanActionScopeGrant(r.pg.db.QueryRowContext(ctx,
		`SELECT `+actionScopeGrantCols+` FROM action_scope_grants
		 WHERE owner=? AND project_id=? AND node_id=? AND scopes_key=?`,
		owner, projectID, nodeID, scopesKey,
	).Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return ActionScopeGrant{}, false, nil
		}
		return ActionScopeGrant{}, false, err
	}
	return grant, true, nil
}

func (r *mysqlActionRuntimeRepo) ConsumeActionScopeGrant(
	ctx context.Context,
	owner, projectID, nodeID, scopesKey string,
	now time.Time,
) (bool, error) {
	if strings.TrimSpace(scopesKey) == "" {
		return false, nil
	}
	// 🔴 「只能用一次」这条不变量必须由**一条带条件的 UPDATE** 兜住，不能靠调用方先查后写。
	// 先查后写在两轮推进并发时会两边都读到「还没用过」，于是同一把批准被消费两次——
	// 而它保护的恰恰是发布、生产投放这类做两遍就出事的动作。
	result, err := r.pg.db.ExecContext(ctx,
		`UPDATE action_scope_grants SET consumed_at=?
		 WHERE owner=? AND project_id=? AND node_id=? AND scopes_key=?
		   AND decision=? AND consumed_at IS NULL`,
		now.UTC(), owner, projectID, nodeID, scopesKey, ActionScopeGrantApproved,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (r *mysqlActionRuntimeRepo) ListActionScopeGrants(
	ctx context.Context,
	owner, projectID string,
	limit int,
) ([]ActionScopeGrant, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := r.pg.db.QueryContext(ctx,
		`SELECT `+actionScopeGrantCols+` FROM action_scope_grants
		 WHERE owner=? AND project_id=? ORDER BY decided_at ASC, node_id ASC LIMIT ?`,
		owner, projectID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ActionScopeGrant, 0)
	for rows.Next() {
		grant, scanErr := scanActionScopeGrant(rows.Scan)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, grant)
	}
	return out, rows.Err()
}
