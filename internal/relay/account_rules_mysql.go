package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

// mysqlRuleRepo 是守则的持久实现（迁移 0208）。
//
// 并发：每个账号一行 account_rule_meta 当锁行，所有写入先 SELECT … FOR UPDATE 它——
// 「在用 ≤20」「相近度冲突」「seq 只增」这几条都是读全量再写的不变量，必须串行化（设计 I1）。
type mysqlRuleRepo struct {
	ca2RuleBinding
	db *sql.DB
}

func newMysqlRuleRepo(db *sql.DB) *mysqlRuleRepo {
	r := &mysqlRuleRepo{db: db}
	r.bindRulesCA2(cache.NewRegistry(nil, nil))
	return r
}

var _ ruleRepo = (*mysqlRuleRepo)(nil)

func (r *mysqlRuleRepo) DeleteOwner(string) {}

const ruleSelectColumns = `id, seq, one_line, detail, scenes_json, sources_json, state, gate_json, merged_into,
	retired_reason, derived_from_json, version, writer_kind, writer_id, created_at, updated_at`

func scanRule(row interface{ Scan(...any) error }, owner string) (AccountRule, error) {
	var (
		rule                          AccountRule
		scenes, sources, gate, derive []byte
	)
	if err := row.Scan(&rule.ID, &rule.Seq, &rule.OneLine, &rule.Detail, &scenes, &sources, &rule.State, &gate,
		&rule.MergedInto, &rule.RetiredReason, &derive, &rule.Version, &rule.Writer.Kind, &rule.Writer.ID,
		&rule.CreatedAt, &rule.UpdatedAt); err != nil {
		return AccountRule{}, err
	}
	rule.Owner = owner
	if err := json.Unmarshal(scenes, &rule.Scenes); err != nil {
		return AccountRule{}, err
	}
	if err := json.Unmarshal(sources, &rule.Sources); err != nil {
		return AccountRule{}, err
	}
	if len(gate) > 0 && string(gate) != "null" {
		rule.Gate = &ruleGate{}
		if err := json.Unmarshal(gate, rule.Gate); err != nil {
			return AccountRule{}, err
		}
	}
	if len(derive) > 0 && string(derive) != "null" {
		if err := json.Unmarshal(derive, &rule.DerivedFrom); err != nil {
			return AccountRule{}, err
		}
	}
	rule.CreatedAt, rule.UpdatedAt = rule.CreatedAt.UTC(), rule.UpdatedAt.UTC()
	return rule, nil
}

func (r *mysqlRuleRepo) Snapshot(ctx context.Context, owner string) (*ruleSnapshot, error) {
	return r.snapshotRulesCA2(ctx, owner)
}

func (r *mysqlRuleRepo) Replay(ctx context.Context, owner string, idem *ruleIdem) (json.RawMessage, bool, error) {
	var (
		op, sha string
		result  []byte
	)
	cutoff := time.Now().UTC().Add(-ruleIdemRetention)
	switch err := r.db.QueryRowContext(ctx, `SELECT op, args_sha, result_json FROM account_rule_idem WHERE owner=? AND idem_key=? AND created_at>=?`, owner, idem.Key, cutoff).Scan(&op, &sha, &result); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	if op != idem.Op || sha != idem.ArgsSHA {
		return nil, false, &ruleError{code: ruleCodeIdemReused}
	}
	return json.RawMessage(result), true, nil
}

func (r *mysqlRuleRepo) Tx(ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error)) (json.RawMessage, bool, error) {
	return r.ruleTxCA2(ctx, owner, idem, fn)
}

func (r *mysqlRuleRepo) Events(ctx context.Context, owner, kind string) ([]ruleEvent, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT rule_id, rule_version, kind, action_id, lane_key, session_id, brief_path,
		brief_version, detail_json, created_at FROM account_rule_events WHERE owner=? AND (?='' OR kind=?) ORDER BY id`, owner, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ruleEvent{}
	for rows.Next() {
		var (
			e      ruleEvent
			detail []byte
		)
		if err := rows.Scan(&e.RuleID, &e.RuleVersion, &e.Kind, &e.ActionID, &e.LaneKey, &e.SessionID, &e.BriefPath, &e.BriefVer, &detail, &e.At); err != nil {
			return nil, err
		}
		e.Detail, e.At = detail, e.At.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}
