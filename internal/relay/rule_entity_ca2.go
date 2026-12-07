package relay

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/relay/cache"
)

func (r *mysqlRuleRepo) rawRuleTxCA2(
	ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error),
) (json.RawMessage, bool, error) {
	now := time.Now().UTC()
	// 锁行先单独建好再锁：INSERT IGNORE 在重复键上会持共享锁，留在同一事务里再升级成 FOR UPDATE，
	// 两个并发写入会在锁升级上互相死锁。
	if _, err := r.db.ExecContext(ctx, `INSERT IGNORE INTO account_rule_meta (owner, revision, next_seq, updated_at) VALUES (?,0,1,?)`, owner, now); err != nil {
		return nil, false, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	snap := newRuleSnapshot(owner)
	meta, _, err := readLockedCA2(ctx, r.ruleMeta, &ca2RuleRead{Tx: tx, Owner: owner, Lock: true}, lockedRuleMetaCA2)
	if err != nil {
		return nil, false, err
	}
	snap.Revision, snap.NextSeq = meta.Revision, meta.NextSeq
	if idem != nil {
		// 先清过期记录再查重：同一把锁下做，过期的键不会被当成重放，也不会和新写入撞主键。
		cutoff := now.Add(-ruleIdemRetention)
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_rule_idem WHERE owner=? AND idem_key=? AND created_at<?`, owner, idem.Key, cutoff); err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_rule_idem WHERE owner=? AND created_at<? LIMIT `+strconv.Itoa(ruleIdemPruneBatch), owner, cutoff); err != nil {
			return nil, false, err
		}
		var (
			op, sha string
			result  []byte
		)
		switch err := tx.QueryRowContext(ctx, `SELECT op, args_sha, result_json FROM account_rule_idem WHERE owner=? AND idem_key=?`, owner, idem.Key).Scan(&op, &sha, &result); {
		case err == nil:
			if op != idem.Op || sha != idem.ArgsSHA {
				return nil, false, &ruleError{code: ruleCodeIdemReused}
			}
			return json.RawMessage(result), true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return nil, false, err
		}
	}
	loaded, _, err := r.ruleRowsRead.Get(ctx, &ca2RuleRead{Tx: tx, Owner: owner})
	if err != nil {
		return nil, false, err
	}
	snap.Rules, snap.acks = loaded.Rules, loaded.acks
	out, err := fn(snap)
	if err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, false, err
	}
	if snap.dirty {
		for _, rule := range snap.changed {
			if err := r.upsert(ctx, tx, owner, rule); err != nil {
				return nil, false, err
			}
		}
		for _, e := range snap.events {
			if err := r.insertEvent(ctx, tx, owner, e); err != nil {
				return nil, false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE account_rule_meta SET revision=?, next_seq=?, updated_at=? WHERE owner=?`, snap.Revision, snap.NextSeq, now, owner); err != nil {
			return nil, false, err
		}
	}
	if idem != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_rule_idem (owner, idem_key, op, args_sha, result_json, created_at) VALUES (?,?,?,?,?,?)`, owner, idem.Key, idem.Op, idem.ArgsSHA, raw, cmp.Or(idem.At, now)); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return raw, false, nil
}
func (r *mysqlRuleRepo) load(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, owner string, snap *ruleSnapshot) error {
	rows, err := q.QueryContext(ctx, `SELECT `+ruleSelectColumns+` FROM account_rules WHERE owner=? ORDER BY seq`, owner)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		rule, err := scanRule(rows, owner)
		if err != nil {
			return err
		}
		snap.Rules = append(snap.Rules, rule)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	ev, err := q.QueryContext(ctx, `SELECT rule_id, detail_json FROM account_rule_events WHERE owner=? AND kind=? ORDER BY id`, owner, ruleEventConflictAck)
	if err != nil {
		return err
	}
	defer ev.Close()
	for ev.Next() {
		var (
			id     string
			detail []byte
		)
		if err := ev.Scan(&id, &detail); err != nil {
			return err
		}
		var ack ruleAck
		if json.Unmarshal(detail, &ack) == nil {
			snap.acks[id] = append(snap.acks[id], ack)
		}
	}
	return ev.Err()
}

func (r *mysqlRuleRepo) upsert(ctx context.Context, tx *sql.Tx, owner string, rule AccountRule) error {
	scenes, _ := json.Marshal(rule.Scenes)
	sources, _ := json.Marshal(rule.Sources)
	var gate, derive any
	if rule.Gate != nil {
		raw, _ := json.Marshal(rule.Gate)
		gate = raw
	}
	if len(rule.DerivedFrom) > 0 {
		raw, _ := json.Marshal(rule.DerivedFrom)
		derive = raw
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO account_rules (id, owner, seq, one_line, detail, scenes_json, sources_json, state,
		gate_json, merged_into, retired_reason, derived_from_json, version, writer_kind, writer_id, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE one_line=VALUES(one_line), detail=VALUES(detail), scenes_json=VALUES(scenes_json),
		  sources_json=VALUES(sources_json), state=VALUES(state), gate_json=VALUES(gate_json), merged_into=VALUES(merged_into),
		  retired_reason=VALUES(retired_reason), derived_from_json=VALUES(derived_from_json), version=VALUES(version),
		  writer_kind=VALUES(writer_kind), writer_id=VALUES(writer_id), updated_at=VALUES(updated_at)`,
		rule.ID, owner, rule.Seq, rule.OneLine, rule.Detail, scenes, sources, rule.State, gate, rule.MergedInto,
		rule.RetiredReason, derive, rule.Version, rule.Writer.Kind, rule.Writer.ID, rule.CreatedAt.UTC(), rule.UpdatedAt.UTC())
	return err
}
func (r *memRuleRepo) rawRuleTxCA2(
	_ context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error),
) (json.RawMessage, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o := r.ownerLocked(owner)
	now := time.Now().UTC()
	if idem != nil {
		// 与 MySQL 实现同一口径：先清该账号过期的幂等记录，再查重。
		cutoff, pruned := now.Add(-ruleIdemRetention), 0
		for k, v := range o.idem {
			if v.at.Before(cutoff) && (k == idem.Key || pruned < ruleIdemPruneBatch) {
				delete(o.idem, k)
				pruned++
			}
		}
		if prev, ok := o.idem[idem.Key]; ok {
			if prev.op != idem.Op || prev.argsSHA != idem.ArgsSHA {
				return nil, false, &ruleError{code: ruleCodeIdemReused}
			}
			return prev.result, true, nil
		}
	}
	snap := o.snapshot(owner)
	out, err := fn(snap)
	if err != nil {
		return nil, false, err
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, false, err
	}
	if snap.dirty {
		for _, rule := range snap.changed {
			o.rules[rule.ID] = cloneRule(rule)
		}
		o.revision, o.nextSeq = snap.Revision, snap.NextSeq
		seen := map[string]bool{}
		for _, e := range o.events {
			if e.Dedupe != "" {
				seen[e.Dedupe] = true
			}
		}
		for _, e := range snap.events {
			if e.Dedupe != "" && seen[e.Dedupe] {
				continue
			}
			o.events = append(o.events, e)
			if e.Dedupe != "" {
				seen[e.Dedupe] = true
			}
		}
	}
	if idem != nil {
		o.idem[idem.Key] = memRuleIdem{op: idem.Op, argsSHA: idem.ArgsSHA, result: raw, at: cmp.Or(idem.At, now)}
	}
	return raw, false, nil
}
func (r *memRuleRepo) rawDeleteRuleOwnerCA2(owner string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.owners, owner)
}

type ca2RuleRead struct {
	Tx                 *sql.Tx
	Owner              string
	Lock, MemoryLocked bool
}
type ca2RuleMeta struct {
	Revision uint64
	NextSeq  int
}
type ca2RuleBinding struct {
	rulesEntity  *cache.Entity[string, *ruleSnapshot]
	ruleMeta     *cache.Entity[*ca2RuleRead, ca2RuleMeta]
	ruleRowsRead *cache.Entity[*ca2RuleRead, *ruleSnapshot]
}

func (b *ca2RuleBinding) bindRuleEntitiesCA2(registry *cache.Registry, meta func(context.Context, *ca2RuleRead) (ca2RuleMeta, bool, error), rows func(context.Context, *ca2RuleRead) (*ruleSnapshot, bool, error), load func(context.Context, string) (*ruleSnapshot, bool, error), ttl time.Duration) {
	b.ruleMeta = cache.NewEntity(registry, cache.EntitySpec[*ca2RuleRead, ca2RuleMeta]{
		Name: "ca2.rules.meta", Table: "account_rule_meta", MaxEntries: 1, NoStore: true, TTL: 30 * time.Second,
		Owner: func(k *ca2RuleRead) string { return k.Owner }, Load: meta,
	})
	b.ruleRowsRead = cache.NewEntity(registry, cache.EntitySpec[*ca2RuleRead, *ruleSnapshot]{
		Name: "ca2.rules.source", Table: "account_rules", MaxEntries: 1, NoStore: true, TTL: 30 * time.Second,
		Owner: func(k *ca2RuleRead) string { return k.Owner }, Load: rows,
	})
	b.rulesEntity = cache.NewEntity(registry, cache.EntitySpec[string, *ruleSnapshot]{
		Name: "ca2.rules", Table: "account_rules", MaxEntries: 2048, TTL: ttl, NegativeTTL: ttl,
		Owner: func(owner string) string { return owner }, Load: load,
	})
}
func (r *mysqlRuleRepo) bindRulesCA2(registry *cache.Registry) {
	r.bindRuleEntitiesCA2(registry, r.loadRuleMetaCA2, r.loadRuleRowsCA2, func(ctx context.Context, owner string) (*ruleSnapshot, bool, error) {
		return r.loadRuleSourceCA2(ctx, &ca2RuleRead{Owner: owner})
	}, 30*time.Second)
}
func (r *memRuleRepo) bindRulesCA2(registry *cache.Registry) {
	r.bindRulesTTLCA2(registry, 30*time.Second)
}
func (r *memRuleRepo) bindRulesTTLCA2(registry *cache.Registry, ttl time.Duration) {
	r.bindRuleEntitiesCA2(registry, r.loadRuleMetaCA2, r.loadRuleRowsCA2, func(ctx context.Context, owner string) (*ruleSnapshot, bool, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.loadRuleSourceCA2(ctx, &ca2RuleRead{Owner: owner, MemoryLocked: true})
	}, ttl)
}
func bindRuleRepoCA2(repo ruleRepo, registry *cache.Registry) {
	switch r := repo.(type) {
	case *mysqlRuleRepo:
		r.bindRulesCA2(registry)
	case *memRuleRepo:
		r.bindRulesCA2(registry)
	}
}
func (b *ca2RuleBinding) loadRuleSourceCA2(ctx context.Context, k *ca2RuleRead) (*ruleSnapshot, bool, error) {
	meta, _, err := b.ruleMeta.Get(ctx, k)
	if err != nil {
		return nil, false, err
	}
	rows, _, err := b.ruleRowsRead.Get(ctx, k)
	if err != nil {
		return nil, false, err
	}
	rows.Revision, rows.NextSeq = meta.Revision, meta.NextSeq
	return rows, true, nil
}
func (r *mysqlRuleRepo) loadRuleMetaCA2(ctx context.Context, k *ca2RuleRead) (ca2RuleMeta, bool, error) {
	meta := ca2RuleMeta{NextSeq: 1}
	var err error
	if k.Tx != nil {
		err = k.Tx.QueryRowContext(ctx, `SELECT revision, next_seq FROM account_rule_meta WHERE owner=?`, k.Owner).Scan(&meta.Revision, &meta.NextSeq)
	} else {
		err = r.db.QueryRowContext(ctx, `SELECT revision, next_seq FROM account_rule_meta WHERE owner=?`, k.Owner).Scan(&meta.Revision, &meta.NextSeq)
	}
	if errors.Is(err, sql.ErrNoRows) && !k.Lock {
		return meta, false, nil
	}
	return meta, err == nil, err
}
func (r *mysqlRuleRepo) loadRuleRowsCA2(ctx context.Context, k *ca2RuleRead) (*ruleSnapshot, bool, error) {
	snap := newRuleSnapshot(k.Owner)
	if k.Tx != nil {
		err := r.load(ctx, k.Tx, k.Owner, snap)
		return snap, true, err
	}
	err := r.load(ctx, r.db, k.Owner, snap)
	return snap, true, err
}
func (r *memRuleRepo) loadRuleMetaCA2(_ context.Context, k *ca2RuleRead) (ca2RuleMeta, bool, error) {
	if !k.MemoryLocked {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	o := r.owners[k.Owner]
	if o == nil {
		return ca2RuleMeta{NextSeq: 1}, false, nil
	}
	return ca2RuleMeta{Revision: o.revision, NextSeq: o.nextSeq}, true, nil
}
func (r *memRuleRepo) loadRuleRowsCA2(_ context.Context, k *ca2RuleRead) (*ruleSnapshot, bool, error) {
	if !k.MemoryLocked {
		r.mu.Lock()
		defer r.mu.Unlock()
	}
	o := r.owners[k.Owner]
	if o == nil {
		return newRuleSnapshot(k.Owner), true, nil
	}
	return o.snapshot(k.Owner), true, nil
}
func cloneRuleSnapshotCA2(s *ruleSnapshot) *ruleSnapshot {
	if s == nil {
		return nil
	}
	out := *s
	out.Rules = make([]AccountRule, len(s.Rules))
	for i, row := range s.Rules {
		out.Rules[i] = cloneRule(row)
		if g := out.Rules[i].Gate; g != nil && g.LapsedAt != nil {
			at := *g.LapsedAt
			g.LapsedAt = &at
		}
	}
	out.acks = make(map[string][]ruleAck, len(s.acks))
	for id, acks := range s.acks {
		out.acks[id] = append([]ruleAck(nil), acks...)
	}
	return &out
}
func (b *ca2RuleBinding) snapshotRulesCA2(ctx context.Context, owner string) (*ruleSnapshot, error) {
	snap, _, err := b.rulesEntity.Get(ctx, owner)
	return cloneRuleSnapshotCA2(snap), err
}
func (b *ca2RuleBinding) writeRulesCA2(ctx context.Context, owner string, fn func(context.Context) error) error {
	return b.rulesEntity.Write(ctx, owner, func(ctx context.Context) error { return b.ruleMeta.Write(ctx, &ca2RuleRead{Owner: owner}, fn) })
}
func (r *mysqlRuleRepo) ruleTxCA2(ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error)) (raw json.RawMessage, replayed bool, err error) {
	err = r.writeRulesCA2(ctx, owner, func(ctx context.Context) error { raw, replayed, err = r.rawRuleTxCA2(ctx, owner, idem, fn); return err })
	return
}
func (r *memRuleRepo) ruleTxCA2(ctx context.Context, owner string, idem *ruleIdem, fn func(*ruleSnapshot) (any, error)) (raw json.RawMessage, replayed bool, err error) {
	err = r.writeRulesCA2(ctx, owner, func(ctx context.Context) error { raw, replayed, err = r.rawRuleTxCA2(ctx, owner, idem, fn); return err })
	return
}
func (r *memRuleRepo) deleteRuleOwnerCA2(owner string) {
	if err := r.writeRulesCA2(context.Background(), owner, func(context.Context) error { r.rawDeleteRuleOwnerCA2(owner); return nil }); err != nil {
		zap.L().Error("rule owner invalidation failed", zap.Error(err))
	}
}

func lockedRuleMetaCA2(ctx context.Context, k *ca2RuleRead) (ca2RuleMeta, bool, error) {
	var meta ca2RuleMeta
	err := k.Tx.QueryRowContext(ctx, `SELECT revision, next_seq FROM account_rule_meta WHERE owner=? FOR UPDATE`, k.Owner).Scan(&meta.Revision, &meta.NextSeq)
	return meta, err == nil, err
}

func (r *mysqlRuleRepo) AppendEvents(ctx context.Context, owner string, events []ruleEvent) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range events {
		var detail, dedupe any
		if len(e.Detail) > 0 {
			detail = []byte(e.Detail)
		}
		if e.Dedupe != "" {
			dedupe = e.Dedupe
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO account_rule_events (owner,rule_id,rule_version,kind,action_id,lane_key,session_id,brief_path,brief_version,detail_json,dedupe,created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, owner, e.RuleID, e.RuleVersion, e.Kind, e.ActionID, e.LaneKey, e.SessionID, e.BriefPath, e.BriefVer, detail, dedupe, e.At.UTC()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *mysqlRuleRepo) insertEvent(ctx context.Context, tx *sql.Tx, owner string, e ruleEvent) error {
	var detail, dedupe any
	if len(e.Detail) > 0 {
		detail = []byte(e.Detail)
	}
	if e.Dedupe != "" {
		dedupe = e.Dedupe
	}
	_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO account_rule_events (owner, rule_id, rule_version, kind, action_id, lane_key,
		session_id, brief_path, brief_version, detail_json, dedupe, created_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		owner, e.RuleID, e.RuleVersion, e.Kind, e.ActionID, e.LaneKey, e.SessionID, e.BriefPath, e.BriefVer, detail, dedupe, e.At.UTC())
	return err
}
