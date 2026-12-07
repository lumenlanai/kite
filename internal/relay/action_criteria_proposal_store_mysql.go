package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// action_criteria_proposal_store_mysql.go —— 申请改达成条件的 MySQL 实现（迁移 0160）。
//
// 并发：创建与处理都先 `SELECT … FROM agent_tasks WHERE id=? FOR UPDATE` 锁住这条行动的任务行（与 ApplyCriteria、
// 用户亲手改条件同一把锁），所以「同意并应用」与「用户同时改条件」必然串行：后到的那一个看到的 criteria_rev 已经是新的。

const proposalColumns = `id, owner, task_id, proposer_session, proposer_credential, proposer_name, machine_id, reason, changes_json, criteria_rev_at, status, outcome, answer, created_at, expires_at, resolved_at, resolved_by, resolved_via`

func scanProposal(row rowScanner) (CriteriaProposal, error) {
	var p CriteriaProposal
	var changes string
	var answer sql.NullString
	var resolvedAt sql.NullTime
	if err := row.Scan(&p.ID, &p.Owner, &p.TaskID, &p.ProposerSession, &p.ProposerCredential, &p.ProposerName, &p.MachineID, &p.Reason, &changes, &p.CriteriaRevAt, &p.Status, &p.Outcome, &answer, &p.CreatedAt, &p.ExpiresAt, &resolvedAt, &p.ResolvedBy, &p.ResolvedVia); err != nil {
		return CriteriaProposal{}, err
	}
	_ = json.Unmarshal([]byte(changes), &p.Changes)
	p.Answer = answer.String
	p.CreatedAt, p.ExpiresAt = p.CreatedAt.UTC(), p.ExpiresAt.UTC()
	if resolvedAt.Valid {
		v := resolvedAt.Time.UTC()
		p.ResolvedAt = &v
	}
	return p, nil
}

func (s *mysqlActionDossierStore) CreateCriteriaProposal(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error) {
	return s.createCriteriaProposalWriteCA2(ctx, in)
}

func (s *mysqlActionDossierStore) rawCreateCriteriaProposalCA2(ctx context.Context, in CriteriaProposalCreate) (CriteriaProposalCreateResult, error) {
	tx, err := s.lockTaskTx(ctx, in.Owner, in.TaskID, in.Guard)
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if prev, found, err := claimKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, in.Now); err != nil {
		return CriteriaProposalCreateResult{}, err
	} else if found {
		var res CriteriaProposalCreateResult
		_ = json.Unmarshal(prev, &res)
		res.Replayed = true
		return res, nil
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT criteria_rev FROM agent_task_overview_meta WHERE task_id=? AND owner=?`, in.TaskID, in.Owner).Scan(&rev); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CriteriaProposalCreateResult{}, err
	}
	cur, err := listCriteriaQ(ctx, tx, in.Owner, in.TaskID, ``)
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_criteria_proposals WHERE owner=? AND task_id=? AND status='pending' AND expires_at>?`, in.Owner, in.TaskID, in.Now.UTC()).Scan(&pending); err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	if pending >= proposalPendingMax {
		return CriteriaProposalCreateResult{}, errProposalLimit
	}
	p, err := buildProposal(in, cur, rev, newProposalID())
	if err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	changes, _ := json.Marshal(p.Changes)
	if _, err := tx.ExecContext(ctx, `INSERT INTO agent_criteria_proposals (`+proposalColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Owner, p.TaskID, p.ProposerSession, p.ProposerCredential, p.ProposerName, p.MachineID, p.Reason, string(changes), p.CriteriaRevAt, p.Status, p.Outcome, nil, p.CreatedAt, p.ExpiresAt, nil, "", ""); err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	res := CriteriaProposalCreateResult{Proposal: p}
	if err := rememberKeyTx(ctx, tx, in.Owner, in.TaskID, in.Idem, res, in.Now); err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	if _, err := advanceDossierCursorTx(ctx, tx, in.Owner, in.TaskID, "relay", in.Now); err != nil {
		return CriteriaProposalCreateResult{}, err
	}
	return res, tx.Commit()
}

func (s *mysqlActionDossierStore) GetCriteriaProposal(ctx context.Context, owner, id string) (CriteriaProposal, bool, error) {
	p, err := scanProposal(s.pg.db.QueryRowContext(ctx, `SELECT `+proposalColumns+` FROM agent_criteria_proposals WHERE id=? AND owner=?`, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return CriteriaProposal{}, false, nil
	}
	return p, err == nil, err
}

func (s *mysqlActionDossierStore) queryProposals(ctx context.Context, query string, args ...any) ([]CriteriaProposal, error) {
	rows, err := s.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CriteriaProposal{}
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *mysqlActionDossierStore) ListCriteriaProposals(ctx context.Context, owner string, pendingOnly bool, limit int) ([]CriteriaProposal, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	where := ``
	if pendingOnly {
		where = ` AND status='pending'`
	}
	return s.queryProposals(ctx, `SELECT `+proposalColumns+` FROM agent_criteria_proposals WHERE owner=?`+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, owner, limit)
}

func (s *mysqlActionDossierStore) DueCriteriaProposals(ctx context.Context, now time.Time, limit int) ([]CriteriaProposal, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	return s.queryProposals(ctx, `SELECT `+proposalColumns+` FROM agent_criteria_proposals WHERE status='pending' AND expires_at<=? ORDER BY expires_at LIMIT ?`, now.UTC(), limit)
}

func (s *mysqlActionDossierStore) ResolveCriteriaProposal(ctx context.Context, in CriteriaProposalResolve) (CriteriaProposalResolveResult, error) {
	// 先不加锁读出所属行动（锁任务行必须排在读申请行之前，与创建同一个加锁顺序，避免死锁）。
	peek, found, err := s.GetCriteriaProposal(ctx, in.Owner, in.ID)
	if err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	if !found {
		return CriteriaProposalResolveResult{}, errProposalNotFound
	}
	return s.resolveCriteriaProposalWriteCA2(ctx, in, peek)
}

func (s *mysqlActionDossierStore) rawResolveCriteriaProposalCA2(ctx context.Context, in CriteriaProposalResolve, peek CriteriaProposal) (CriteriaProposalResolveResult, error) {
	tx, view, err := s.lockTaskView(ctx, in.Owner, peek.TaskID)
	if err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := scanProposal(tx.QueryRowContext(ctx, `SELECT `+proposalColumns+` FROM agent_criteria_proposals WHERE id=? AND owner=? FOR UPDATE`, in.ID, in.Owner))
	if errors.Is(err, sql.ErrNoRows) {
		return CriteriaProposalResolveResult{}, errProposalNotFound
	}
	if err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT criteria_rev FROM agent_task_overview_meta WHERE task_id=? AND owner=?`, cur.TaskID, in.Owner).Scan(&rev); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CriteriaProposalResolveResult{}, err
	}
	next, changed, apply := decideProposal(cur, in, rev, view.Ended)
	if !changed {
		return CriteriaProposalResolveResult{Proposal: cur}, nil
	}
	res := CriteriaProposalResolveResult{Changed: true}
	if apply {
		expected := cur.CriteriaRevAt
		applied, err := applyCriteriaTx(ctx, tx, CriteriaApply{
			Owner: cur.Owner, TaskID: cur.TaskID, Ops: proposalOps(cur), ExpectedCriteriaRev: &expected,
			ByKind: writerDecision, ByID: cur.ID, Now: in.Now,
		})
		if err != nil {
			return CriteriaProposalResolveResult{}, err
		}
		res.Applied = &applied
	}
	var resolvedAt any
	if next.ResolvedAt != nil {
		resolvedAt = next.ResolvedAt.UTC()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_criteria_proposals SET status=?, outcome=?, answer=?, resolved_at=?, resolved_by=?, resolved_via=? WHERE id=? AND owner=?`,
		next.Status, next.Outcome, nullableText(next.Answer), resolvedAt, next.ResolvedBy, next.ResolvedVia, next.ID, next.Owner); err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	if res.Applied == nil || len(res.Applied.Changes) == 0 {
		if _, err := advanceDossierCursorTx(ctx, tx, cur.Owner, cur.TaskID, "relay", in.Now); err != nil {
			return CriteriaProposalResolveResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return CriteriaProposalResolveResult{}, err
	}
	res.Proposal = next
	return res, nil
}
