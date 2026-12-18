package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

type ca2ApprovalPage struct {
	Older, After time.Time
	ID           string
	Limit        int
}
type ca2ApprovalBinding struct {
	approvalOwnerIDs *cache.Entity[string, []string]
	approvalEntity   *cache.Entity[string, actionApproval]
	approvalScan     *cache.Entity[ca2ApprovalPage, []actionApproval]
}

func (s *actionGrantStore) bindApprovalsCA2(r *cache.Registry) {
	if s == nil {
		return
	}
	s.approvalOwnerIDs = cache.NewEntity(r, cache.EntitySpec[string, []string]{Name: "ca2.approvals.owner-ids", Table: "action_approvals", MaxEntries: 1, NoStore: true, Owner: func(owner string) string { return owner }, Load: s.ownerApprovalIDsCA2})
	s.approvalEntity = cache.NewEntity(r, cache.EntitySpec[string, actionApproval]{Name: "ca2.approvals", Table: "action_approvals", MaxEntries: 4096, Owner: ca2OwnerLookup(r, "ca2.approvals.owner", "action_approvals", s.rawGetApprovalCA2, func(ap actionApproval) string { return ap.Owner }), Load: s.rawGetApprovalCA2})
	// Cursor scans are fresh queue probes, not memoized account projections.
	s.approvalScan = cache.NewEntity(r, cache.EntitySpec[ca2ApprovalPage, []actionApproval]{Name: "ca2.approvals.scan", Table: "action_approvals", MaxEntries: 1, NoStore: true, Owner: func(ca2ApprovalPage) string { return "" }, Load: func(ctx context.Context, key ca2ApprovalPage) ([]actionApproval, bool, error) {
		rows, err := s.rawUnsettledApprovalsCA2(ctx, key.Older, key.After, key.ID, key.Limit)
		return rows, true, err
	}})
}
func (s *actionGrantStore) invalidateApprovalCA2(id string) {
	if s != nil && s.approvalEntity != nil {
		s.approvalEntity.Invalidate(id)
	}
}
func (s *actionGrantStore) putApprovalCA2(ctx context.Context, ap actionApproval) error {
	if s == nil || s.approvalEntity == nil {
		return s.rawPutApprovalCA2(ctx, ap)
	}
	return s.approvalEntity.Write(ctx, ap.DecisionID, func(ctx context.Context) error { return s.rawPutApprovalCA2(ctx, ap) })
}
func (s *actionGrantStore) settleApprovalCA2(ctx context.Context, id string, o actionApprovalOutcome) (changed bool, err error) {
	if s == nil || s.approvalEntity == nil {
		return s.rawSettleApprovalCA2(ctx, id, o)
	}
	err = s.approvalEntity.Write(ctx, id, func(ctx context.Context) error { changed, err = s.rawSettleApprovalCA2(ctx, id, o); return err })
	return
}
func (s *actionGrantStore) scanApprovalsCA2(ctx context.Context, older, after time.Time, id string, limit int) ([]actionApproval, error) {
	if s == nil || s.approvalScan == nil {
		return s.rawUnsettledApprovalsCA2(ctx, older, after, id, limit)
	}
	rows, _, err := s.approvalScan.Get(ctx, ca2ApprovalPage{older, after, id, limit})
	return rows, err
}
func (s *actionGrantStore) rawPutApprovalCA2(ctx context.Context, ap actionApproval) error {
	if s == nil {
		return errors.New("request_unavailable")
	}
	if len(ap.DecisionID) > 64 {
		return errors.New("invalid_approval")
	}
	if s.db != nil {
		payload, _ := json.Marshal(ap.Payload)
		// 不再用 INSERT IGNORE：任何约束错误都要报出来，不能被吞成静默的空行（EF §E1 缺陷 2）。
		_, err := s.db.ExecContext(ctx, `INSERT INTO action_approvals(decision_id, owner, task_id, kind, payload_json, created_at) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE decision_id=decision_id`,
			ap.DecisionID, ap.Owner, ap.TaskID, ap.Kind, payload, ap.CreatedAt.UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.approvals == nil {
		s.approvals = map[string]actionApproval{}
	}
	if _, exists := s.approvals[ap.DecisionID]; !exists {
		s.approvals[ap.DecisionID] = ap
	}
	return nil
}

func (s *actionGrantStore) insertApprovalDecision(ctx context.Context, d AgentDecision, ap actionApproval) (AgentDecision, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentDecision{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertAgentDecision(ctx, tx, d); err != nil {
		if !actionRuntimeDuplicate(err) {
			return AgentDecision{}, false, err
		}
		if err := tx.Rollback(); err != nil {
			return AgentDecision{}, false, err
		}
		prior, found, err := s.rawGetApprovalCA2(ctx, d.ID)
		if err != nil {
			return AgentDecision{}, false, err
		}
		if err := checkApprovalReplay(d.Owner, ap, prior, found); err != nil {
			return AgentDecision{}, false, err
		}
		old, err := scanAgentDecision(s.db.QueryRowContext(ctx, `SELECT `+agentDecisionColumns+` FROM agent_decisions WHERE id=? AND owner=?`, d.ID, d.Owner))
		return old, false, err
	}
	payload, err := json.Marshal(ap.Payload)
	if err != nil {
		return AgentDecision{}, false, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO action_approvals(decision_id, owner, task_id, kind, payload_json, created_at) VALUES(?,?,?,?,?,?)`,
		ap.DecisionID, ap.Owner, ap.TaskID, ap.Kind, payload, ap.CreatedAt.UTC())
	if err != nil {
		return AgentDecision{}, false, err
	}
	return d, true, tx.Commit()
}

func (s *actionGrantStore) rawGetApprovalCA2(ctx context.Context, id string) (actionApproval, bool, error) {
	if s == nil {
		return actionApproval{}, false, nil
	}
	if s.db != nil {
		var (
			ap               actionApproval
			payload, outcome []byte
			settled          sql.NullTime
		)
		err := s.db.QueryRowContext(ctx, `SELECT decision_id, owner, task_id, kind, payload_json, outcome_json, created_at, settled_at FROM action_approvals WHERE decision_id=?`, id).
			Scan(&ap.DecisionID, &ap.Owner, &ap.TaskID, &ap.Kind, &payload, &outcome, &ap.CreatedAt, &settled)
		if errors.Is(err, sql.ErrNoRows) {
			return actionApproval{}, false, nil
		}
		if err != nil {
			return actionApproval{}, false, err
		}
		_ = json.Unmarshal(payload, &ap.Payload)
		if len(outcome) > 0 {
			var o actionApprovalOutcome
			if json.Unmarshal(outcome, &o) == nil {
				ap.Outcome = &o
			}
		}
		ap.CreatedAt = ap.CreatedAt.UTC()
		if settled.Valid {
			at := settled.Time.UTC()
			ap.SettledAt = &at
		}
		return ap, true, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ap, ok := s.approvals[id]
	return ap, ok, nil
}

func (s *actionGrantStore) rawSettleApprovalCA2(ctx context.Context, id string, o actionApprovalOutcome) (bool, error) {
	if s == nil {
		return false, errors.New("request_unavailable")
	}
	o.At = o.At.UTC()
	if s.db != nil {
		raw, _ := json.Marshal(o)
		res, err := s.db.ExecContext(ctx, `UPDATE action_approvals SET outcome_json=?, settled_at=? WHERE decision_id=? AND settled_at IS NULL`, raw, o.At, id)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n == 1, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ap, ok := s.approvals[id]
	if !ok || ap.SettledAt != nil {
		return false, nil
	}
	ap.Outcome, ap.SettledAt = &o, &o.At
	s.approvals[id] = ap
	return true, nil
}

func (s *actionGrantStore) rawUnsettledApprovalsCA2(ctx context.Context, olderThan, afterAt time.Time, afterID string, limit int) ([]actionApproval, error) {
	if s == nil {
		return nil, nil
	}
	var ids []string
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT ap.decision_id FROM action_approvals ap
			WHERE (ap.settled_at IS NULL OR JSON_UNQUOTE(JSON_EXTRACT(ap.outcome_json,'$.status'))='applying'
			  OR (ap.settled_at >= ? AND EXISTS (SELECT 1 FROM agent_decisions d
			        WHERE d.id=ap.decision_id AND d.owner=ap.owner AND d.resolved_by<>'asker')
			    AND NOT EXISTS (SELECT 1 FROM agent_events e WHERE e.owner=ap.owner AND
			        e.dedupe_key=CONCAT('decision.settled:',ap.decision_id,':',COALESCE(JSON_EXTRACT(ap.outcome_json,'$.attempt')+0,0)))))
			  AND ap.created_at < ? AND (ap.created_at > ? OR (ap.created_at = ? AND ap.decision_id > ?))
			ORDER BY ap.created_at, ap.decision_id LIMIT ?`,
			olderThan.Add(-approvalTTL).UTC(), olderThan.UTC(), afterAt.UTC(), afterAt.UTC(), afterID, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		s.mu.Lock()
		var all []actionApproval
		for _, ap := range s.approvals {
			if (ap.SettledAt == nil || ap.SettledAt.After(olderThan.Add(-approvalTTL)) ||
				ap.Outcome != nil && ap.Outcome.Status == "applying") &&
				ap.CreatedAt.Before(olderThan) && (ap.CreatedAt.After(afterAt) || (ap.CreatedAt.Equal(afterAt) && ap.DecisionID > afterID)) {
				all = append(all, ap)
			}
		}
		s.mu.Unlock()
		sort.Slice(all, func(i, j int) bool {
			if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
				return all[i].CreatedAt.Before(all[j].CreatedAt)
			}
			return all[i].DecisionID < all[j].DecisionID
		})
		for i := 0; i < len(all) && i < limit; i++ {
			ids = append(ids, all[i].DecisionID)
		}
	}
	out := make([]actionApproval, 0, len(ids))
	for _, id := range ids {
		if ap, ok, err := s.getApproval(ctx, id); err == nil && ok {
			out = append(out, ap)
		}
	}
	return out, nil
}

func (s *actionGrantStore) ownerApprovalIDsCA2(ctx context.Context, owner string) ([]string, bool, error) {
	ids := make([]string, 0)
	if s.db != nil {
		rows, err := s.db.QueryContext(ctx, `SELECT decision_id FROM action_approvals WHERE owner=?`, owner)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, false, err
			}
			ids = append(ids, id)
		}
		return ids, true, rows.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, row := range s.approvals {
		if row.Owner == owner {
			ids = append(ids, id)
		}
	}
	return ids, true, nil
}
