package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
)

// view_store_mysql.go —— AgentViewStore 的 MySQL 实现（表 agent_view_requests，迁移 0155）。
// 一切到期 / 租约判断都用 UTC_TIMESTAMP(6)，不信 relay 进程的时钟。

type mysqlAgentViewStore struct {
	pg    *MySQLStore
	newID func() string
	// afterOccupy 是测试接缝：占位 CAS 已提交、冻结快照还没读的那一刻（用屏障模拟合并插在两条语句之间）。
	afterOccupy func()
	// beforeConflictLock 是测试接缝：INSERT 撞键之后、进事务加行锁之前（用屏障模拟赢家在这中间被结算）。
	beforeConflictLock func()
}

// NewMysqlAgentViewStore 构建 MySQL 待看记录仓。
func NewMysqlAgentViewStore(pg *MySQLStore) *mysqlAgentViewStore {
	return &mysqlAgentViewStore{pg: pg, newID: newViewID}
}

// viewColumns 的最后两列是按库时钟现算的：lapsed（pending 但已过期）、occupied（打开占位仍有效）。
const viewColumns = `id, owner, machine_id, port, path, title, note, review_focus, agent, session_id, asker_credential,
	delegate_task_id, delegate_app_id, participants, status, revision, resolved_by, resolved_via,
	created_at, expires_at, resolved_at, surfaced_at, open_attempt, open_attempt_until, open_revision,
	opened_idem, opened_tunnel,
	(status = 'pending' AND expires_at <= UTC_TIMESTAMP(6)),
	COALESCE(open_attempt IS NOT NULL AND open_attempt_until >= UTC_TIMESTAMP(6), 0)`

type viewRowScanner interface{ Scan(dest ...any) error }

func scanAgentView(row viewRowScanner) (AgentView, error) {
	var (
		v                  AgentView
		participants       []byte
		reviewFocus        []byte
		resolvedAt         sql.NullTime
		surfacedAt         sql.NullTime
		openAttempt        sql.NullString
		openAttemptUntil   sql.NullTime
		openRevision       sql.NullInt64
		openedIdem, tunnel sql.NullString
		port               int64
		revision           int64
	)
	if err := row.Scan(&v.ID, &v.Owner, &v.MachineID, &port, &v.Path, &v.Title, &v.Note, &reviewFocus, &v.Agent,
		&v.SessionID, &v.AskerCredential, &v.DelegateTaskID, &v.DelegateAppID, &participants, &v.Status,
		&revision, &v.ResolvedBy, &v.ResolvedVia, &v.CreatedAt, &v.ExpiresAt, &resolvedAt, &surfacedAt,
		&openAttempt, &openAttemptUntil, &openRevision, &openedIdem, &tunnel, &v.Lapsed, &v.Occupied); err != nil {
		return AgentView{}, err
	}
	v.Port, v.Revision = int(port), uint32(revision)
	v.ReviewFocus = decodeReviewFocus(reviewFocus)
	v.CreatedAt, v.ExpiresAt = v.CreatedAt.UTC(), v.ExpiresAt.UTC()
	if len(participants) > 0 {
		_ = json.Unmarshal(participants, &v.Participants)
	}
	if resolvedAt.Valid {
		t := resolvedAt.Time.UTC()
		v.ResolvedAt = &t
	}
	if surfacedAt.Valid {
		t := surfacedAt.Time.UTC()
		v.SurfacedAt = &t
	}
	v.OpenAttempt = openAttempt.String
	if openAttemptUntil.Valid {
		t := openAttemptUntil.Time.UTC()
		v.OpenAttemptTill = &t
	}
	if openRevision.Valid {
		r := uint32(openRevision.Int64)
		v.OpenRevision = &r
	}
	v.OpenedIdem, v.OpenedTunnel = openedIdem.String, tunnel.String
	return v, nil
}

func encodeParticipants(ps []ViewParticipant) string {
	if len(ps) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(ps)
	return string(raw)
}

func mysqlRetryable(err error) bool {
	var me *mysqldriver.MySQLError
	return errors.As(err, &me) && (me.Number == 1213 || me.Number == 1205)
}

// lockViewRow 在事务里先把行锁拿到手，期限 / 租约的判断留给**之后**的语句。
// MySQL 的 UTC_TIMESTAMP(6) 取的是语句开始的时刻：把「等行锁」和「按库时钟比期限」写在同一条语句里，
// 等锁的这段时间就被偷偷算进了期限之内（锁等待跨过期限后条件仍成立）。所以锁一条、判一条。
func lockViewRow(ctx context.Context, tx *sql.Tx, where string, args ...any) (string, bool, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM agent_view_requests WHERE `+where+` FOR UPDATE`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

func (s *mysqlAgentViewStore) get(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, where string, args ...any) (AgentView, bool, error) {
	v, err := scanAgentView(q.QueryRowContext(ctx, `SELECT `+viewColumns+` FROM agent_view_requests WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return AgentView{}, false, nil
	}
	if err != nil {
		return AgentView{}, false, err
	}
	return v, true, nil
}

func (s *mysqlAgentViewStore) Get(ctx context.Context, owner, id string) (AgentView, bool, error) {
	return s.get(ctx, s.pg.db, `id=? AND owner=?`, id, owner)
}

func (s *mysqlAgentViewStore) ProbePending(ctx context.Context) ([]AgentView, error) {
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+viewColumns+` FROM agent_view_requests WHERE status='pending' AND expires_at > UTC_TIMESTAMP(6)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AgentView{}
	for rows.Next() {
		v, err := scanAgentView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *mysqlAgentViewStore) EndUnavailable(ctx context.Context, owner, id string, revision uint32) (AgentView, bool, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return AgentView{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, found, err := lockViewRow(ctx, tx, `id=? AND owner=?`, id, owner); err != nil || !found {
		return AgentView{}, false, err
	}
	r, err := tx.ExecContext(ctx, `UPDATE agent_view_requests SET status='withdrawn', resolved_by=?, resolved_via='port_closed', resolved_at=UTC_TIMESTAMP(6)
 WHERE id=? AND owner=? AND revision=? AND status IN ('pending','answered') AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))`, decisionByRelay, id, owner, revision)
	if err != nil {
		return AgentView{}, false, err
	}
	v, _, err := s.get(ctx, tx, `id=? AND owner=?`, id, owner)
	if err != nil {
		return AgentView{}, false, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return AgentView{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return AgentView{}, false, err
	}
	return v, n == 1, nil
}

func (s *mysqlAgentViewStore) CreateOrMerge(ctx context.Context, in ViewCreate) (ViewCreateResult, error) {
	if in.Owner == "" || in.MachineID == "" || in.Port <= 0 || in.Port > 65535 {
		return ViewCreateResult{}, errViewInvalid
	}
	res := ViewCreateResult{}
	var participants []ViewParticipant
	now := time.Now().UTC()
	if in.Asker.key() != "" {
		p := in.Asker
		p.FirstAt = now
		participants = []ViewParticipant{p}
	}
	for try := 0; try < 3; try++ {
		id := s.newID()
		_, err := s.pg.db.ExecContext(ctx, `INSERT INTO agent_view_requests
			(id, owner, machine_id, port, path, title, note, review_focus, agent, session_id, asker_credential,
			 delegate_task_id, delegate_app_id, participants, status, revision, created_at, expires_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,UTC_TIMESTAMP(6),DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND))`,
			id, in.Owner, in.MachineID, in.Port, in.Path, in.Title, in.Note, encodeReviewFocus(in.ReviewFocus), in.Agent, in.Asker.SessionID,
			in.Asker.Credential, in.DelegateTaskID, in.DelegateAppID, encodeParticipants(participants),
			decisionPending, int64(viewTTL/time.Second))
		if err == nil {
			v, ok, gerr := s.get(ctx, s.pg.db, `id=?`, id)
			if gerr != nil || !ok {
				return res, errors.Join(errors.New("read back created view"), gerr)
			}
			res.Kind, res.View = viewCreated, v
			return res, nil
		}
		if !actionRuntimeDuplicate(err) {
			return res, err
		}
		if s.beforeConflictLock != nil {
			s.beforeConflictLock()
		}
		out, err := s.resolveConflict(ctx, in)
		if err != nil {
			if mysqlRetryable(err) {
				continue
			}
			return res, err
		}
		res.Expired = append(res.Expired, out.Expired...)
		switch out.Kind {
		case viewMerged, viewRetryLater:
			out.Expired = res.Expired
			return out, nil
		}
		// 赢家刚被结算 / 刚被落成 expired：换新 ID 重试。
	}
	res.Kind = viewRetryLater
	return res, nil
}

// resolveConflict 是业务键撞上已有 pending 之后的冲突协议：事务内 SELECT … FOR UPDATE 锁住赢家，
// 然后在行锁内按数据库时钟核验期限。Kind 为空表示应当换新 ID 重试。
func (s *mysqlAgentViewStore) resolveConflict(ctx context.Context, in ViewCreate) (ViewCreateResult, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ViewCreateResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	key := viewPendingKey(in.MachineID, in.Port, in.DelegateTaskID, in.Path)
	winID, found, err := lockViewRow(ctx, tx, `owner=? AND pending_key=?`, in.Owner, key)
	if err != nil {
		return ViewCreateResult{}, err
	}
	if !found {
		return ViewCreateResult{}, nil // 赢家刚被结算：换新 ID 重试
	}
	// 锁到手之后再读：Lapsed / Occupied 按这一刻的库时钟算，不沿用等锁之前的时刻。
	win, _, err := s.get(ctx, tx, `id=?`, winID)
	if err != nil {
		return ViewCreateResult{}, err
	}
	switch {
	case !win.Lapsed:
		changed := win.Title != in.Title || win.Note != in.Note || win.Path != in.Path || win.Agent != in.Agent || !sameReviewFocus(win.ReviewFocus, in.ReviewFocus)
		participants := append([]ViewParticipant(nil), win.Participants...)
		if k := in.Asker.key(); k != "" {
			found := false
			for i := range participants {
				if participants[i].key() == k {
					participants[i].WithdrawnAt = nil
					found = true
				}
			}
			if !found {
				p := in.Asker
				p.FirstAt, p.WithdrawnAt = time.Now().UTC(), nil
				participants = append(participants, p)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agent_view_requests
			SET title=?, note=?, review_focus=?, path=?, agent=?, participants=?, revision=revision+1 WHERE id=?`,
			in.Title, in.Note, encodeReviewFocus(in.ReviewFocus), in.Path, in.Agent, encodeParticipants(participants), win.ID); err != nil {
			return ViewCreateResult{}, err
		}
		v, _, err := s.get(ctx, tx, `id=?`, win.ID)
		if err != nil {
			return ViewCreateResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return ViewCreateResult{}, err
		}
		return ViewCreateResult{Kind: viewMerged, View: v, ContentChanged: changed}, nil
	case !win.Occupied:
		r, err := tx.ExecContext(ctx, `UPDATE agent_view_requests
			SET status='expired', resolved_by=?, resolved_via=?, resolved_at=UTC_TIMESTAMP(6)
			WHERE id=? AND status='pending' AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))`,
			decisionByRelay, viewViaDeadline, win.ID)
		if err != nil {
			return ViewCreateResult{}, err
		}
		n, _ := r.RowsAffected()
		var expired []AgentView
		if n == 1 {
			if v, ok, err := s.get(ctx, tx, `id=?`, win.ID); err == nil && ok {
				expired = append(expired, v)
			}
		}
		if err := tx.Commit(); err != nil {
			return ViewCreateResult{}, err
		}
		return ViewCreateResult{Expired: expired}, nil
	default:
		return ViewCreateResult{Kind: viewRetryLater, View: win}, nil
	}
}

func (s *mysqlAgentViewStore) List(ctx context.Context, owner, filter string, limit int) ([]AgentView, error) {
	limit = normalizeDecisionLimit(limit)
	where := `owner=?`
	switch filter {
	case viewFilterPending:
		where += ` AND status='pending' AND expires_at > UTC_TIMESTAMP(6)`
	case viewFilterEnded:
		where += ` AND (status<>'pending' OR expires_at <= UTC_TIMESTAMP(6))`
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT `+viewColumns+` FROM agent_view_requests
		WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AgentView{}
	for rows.Next() {
		v, err := scanAgentView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *mysqlAgentViewStore) Skip(ctx context.Context, owner, id, via string) (ViewOpResult, error) {
	for try := 0; try < 3; try++ {
		r, err := s.pg.db.ExecContext(ctx, `UPDATE agent_view_requests
			SET status='withdrawn', resolved_by=?, resolved_via=?, resolved_at=UTC_TIMESTAMP(6)
			WHERE id=? AND owner=? AND status='pending' AND expires_at > UTC_TIMESTAMP(6)
			  AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))`,
			decisionByUser, via, id, owner)
		if err != nil {
			return ViewOpResult{}, err
		}
		v, ok, err := s.Get(ctx, owner, id)
		if err != nil {
			return ViewOpResult{}, err
		}
		if !ok {
			return ViewOpResult{Kind: viewOpNotFound}, nil
		}
		if n, _ := r.RowsAffected(); n == 1 {
			return ViewOpResult{Kind: viewOpSkipped, View: v}, nil
		}
		switch {
		case !v.Live():
			return ViewOpResult{Kind: viewOpFinal, View: v}, nil
		case v.Occupied:
			return ViewOpResult{Kind: viewOpBusyOpening, View: v}, nil
		}
		// 条件在两条语句之间变了（占位刚释放）：再试一次。
	}
	return ViewOpResult{Kind: viewOpBusyOpening}, nil
}

func (s *mysqlAgentViewStore) Withdraw(ctx context.Context, owner, id string, who ViewParticipant) (ViewOpResult, error) {
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return ViewOpResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, found, err := lockViewRow(ctx, tx, `id=? AND owner=?`, id, owner); err != nil {
		return ViewOpResult{}, err
	} else if !found {
		return ViewOpResult{Kind: viewOpNotFound}, nil
	}
	v, _, err := s.get(ctx, tx, `id=?`, id)
	if err != nil {
		return ViewOpResult{}, err
	}
	if !v.Live() {
		return ViewOpResult{Kind: viewOpFinal, View: v}, nil
	}
	if v.Occupied {
		return ViewOpResult{Kind: viewOpBusyOpening, View: v}, nil
	}
	k := who.key()
	idx := -1
	for i := range v.Participants {
		if k != "" && v.Participants[i].key() == k {
			idx = i
		}
	}
	if idx < 0 {
		return ViewOpResult{Kind: viewOpNotAsker, View: v}, nil
	}
	if v.Participants[idx].WithdrawnAt == nil {
		t := time.Now().UTC()
		v.Participants[idx].WithdrawnAt = &t
	}
	if v.ActiveParticipants() == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE agent_view_requests
			SET participants=?, status='withdrawn', resolved_by=?, resolved_via=?, resolved_at=UTC_TIMESTAMP(6)
			WHERE id=? AND status='pending'`,
			encodeParticipants(v.Participants), decisionByAsker, viewViaMCP, id); err != nil {
			return ViewOpResult{}, err
		}
		got, _, err := s.get(ctx, tx, `id=?`, id)
		if err != nil {
			return ViewOpResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return ViewOpResult{}, err
		}
		return ViewOpResult{Kind: viewOpWithdrawn, View: got}, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE agent_view_requests SET participants=? WHERE id=?`,
		encodeParticipants(v.Participants), id); err != nil {
		return ViewOpResult{}, err
	}
	got, _, err := s.get(ctx, tx, `id=?`, id)
	if err != nil {
		return ViewOpResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return ViewOpResult{}, err
	}
	return ViewOpResult{Kind: viewOpWithdrawnParticipant, View: got, Remaining: got.ActiveParticipants()}, nil
}

func (s *mysqlAgentViewStore) Occupy(ctx context.Context, owner, id, attempt string) (ViewOccupy, error) {
	r, err := s.pg.db.ExecContext(ctx, `UPDATE agent_view_requests
		SET open_attempt=?, open_attempt_until=DATE_ADD(UTC_TIMESTAMP(6), INTERVAL ? SECOND), open_revision=revision
		WHERE id=? AND owner=? AND status='pending' AND expires_at > UTC_TIMESTAMP(6)
		  AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))`,
		attempt, int64(viewOpenLease/time.Second), id, owner)
	if err != nil {
		return ViewOccupy{}, err
	}
	if n, _ := r.RowsAffected(); n == 1 {
		if s.afterOccupy != nil {
			s.afterOccupy()
		}
		// 冻结快照：这一份读出的内容就是本次签票的唯一依据。
		v, ok, err := s.get(ctx, s.pg.db, `id=? AND open_attempt=?`, id, attempt)
		if err != nil {
			return ViewOccupy{}, err
		}
		if !ok {
			// 占位被别人（过期后的第二尝试）替换：按忙处理。
			return ViewOccupy{State: occupyBusy}, nil
		}
		return ViewOccupy{State: occupyOK, View: v, Consistent: v.OpenRevision != nil && *v.OpenRevision == v.Revision}, nil
	}
	v, ok, err := s.Get(ctx, owner, id)
	if err != nil {
		return ViewOccupy{}, err
	}
	if !ok {
		return ViewOccupy{State: occupyGone}, nil
	}
	if !v.Live() {
		return ViewOccupy{State: occupyFinal, View: v}, nil
	}
	return ViewOccupy{State: occupyBusy, View: v}, nil
}

func (s *mysqlAgentViewStore) ReleaseAttempt(ctx context.Context, id, attempt string) error {
	if attempt == "" {
		return nil
	}
	_, err := s.pg.db.ExecContext(ctx, `UPDATE agent_view_requests
		SET open_attempt=NULL, open_attempt_until=NULL, open_revision=NULL WHERE id=? AND open_attempt=?`, id, attempt)
	return err
}

func (s *mysqlAgentViewStore) Settle(ctx context.Context, id, attempt, by, via, idem, tunnel string) (bool, error) {
	if attempt == "" {
		return false, nil
	}
	tx, err := s.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	// 先锁行、再判期限：等行锁的时间不能把已过期的租约 / 请求期限「延长」成仍然有效。
	if _, found, err := lockViewRow(ctx, tx, `id=?`, id); err != nil || !found {
		return false, err
	}
	r, err := tx.ExecContext(ctx, `UPDATE agent_view_requests
		SET status='answered', resolved_by=?, resolved_via=?, resolved_at=UTC_TIMESTAMP(6),
		    opened_idem=?, opened_tunnel=?, open_attempt=NULL, open_attempt_until=NULL, open_revision=NULL
		WHERE id=? AND status='pending' AND open_attempt=? AND open_attempt_until > UTC_TIMESTAMP(6)
		  AND expires_at > UTC_TIMESTAMP(6) AND revision=open_revision`,
		by, via, idem, tunnel, id, attempt)
	if err != nil {
		return false, err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return false, nil // 0 行：租约 / 期限已过、被别人替换或已结算，一律按没落定返回
	}
	return true, tx.Commit()
}

func (s *mysqlAgentViewStore) MarkSurfaced(ctx context.Context, owner, id string) (AgentView, bool, error) {
	r, err := s.pg.db.ExecContext(ctx, `UPDATE agent_view_requests SET surfaced_at=UTC_TIMESTAMP(6)
		WHERE id=? AND owner=? AND status='pending' AND surfaced_at IS NULL`, id, owner)
	if err != nil {
		return AgentView{}, false, err
	}
	n, _ := r.RowsAffected()
	v, ok, err := s.Get(ctx, owner, id)
	if err != nil || !ok {
		return AgentView{}, false, err
	}
	return v, n == 1, nil
}

func (s *mysqlAgentViewStore) ExpireDue(ctx context.Context, limit int) ([]AgentView, int, error) {
	if limit <= 0 {
		limit = 200
	}
	rows, err := s.pg.db.QueryContext(ctx, `SELECT id, owner FROM agent_view_requests
		WHERE status='pending' AND expires_at <= UTC_TIMESTAMP(6)
		  AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))
		ORDER BY expires_at LIMIT ?`, limit)
	if err != nil {
		return nil, 0, err
	}
	type idOwner struct{ id, owner string }
	var due []idOwner
	for rows.Next() {
		var c idOwner
		if err := rows.Scan(&c.id, &c.owner); err != nil {
			_ = rows.Close()
			return nil, 0, err
		}
		due = append(due, c)
	}
	_ = rows.Close()
	var expired []AgentView
	for _, c := range due {
		r, err := s.pg.db.ExecContext(ctx, `UPDATE agent_view_requests
			SET status='expired', resolved_by=?, resolved_via=?, resolved_at=UTC_TIMESTAMP(6)
			WHERE id=? AND status='pending' AND expires_at <= UTC_TIMESTAMP(6)
			  AND (open_attempt IS NULL OR open_attempt_until < UTC_TIMESTAMP(6))`,
			decisionByRelay, viewViaDeadline, c.id)
		if err != nil {
			return expired, 0, err
		}
		if n, _ := r.RowsAffected(); n == 1 {
			if v, ok, err := s.Get(ctx, c.owner, c.id); err == nil && ok {
				expired = append(expired, v)
			}
		}
	}
	var backlog int
	if err := s.pg.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_view_requests
		WHERE status='pending' AND expires_at <= UTC_TIMESTAMP(6)`).Scan(&backlog); err != nil {
		return expired, 0, err
	}
	return expired, backlog, nil
}
