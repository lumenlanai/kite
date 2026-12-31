package relay

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/audithash"
)

// recoveringAuditChain adds the commit-uncertainty state that ChainWriter cannot infer
// from AuditStore.AppendRow's error alone. A database can commit the INSERT and lose the
// response; in that case ChainWriter correctly leaves its in-memory tail unchanged, but
// the next append must RecoverTail before deriving seq/prev or it will fork the chain.
// The outer mutex also keeps append→readback→tail recovery atomic with every other
// append in this relay process.
type recoveringAuditChain struct {
	mu        sync.Mutex
	writer    *audithash.ChainWriter
	store     *mysqlAuditStore // protected by mu for the duration of a chain operation
	uncertain bool
}

func (c *recoveringAuditChain) recoverLocked() error {
	if !c.uncertain {
		return nil
	}
	if err := c.writer.RecoverTail(); err != nil {
		return err
	}
	c.uncertain = false
	return nil
}

func (c *recoveringAuditChain) appendContext(ctx context.Context, timeMicro int64, fields []string,
	confirm func() (bool, error),
) (audithash.Row, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != nil {
		c.store.operationCtx = ctx
		defer func() { c.store.operationCtx = nil }()
	}
	if err := c.recoverLocked(); err != nil {
		return audithash.Row{}, fmt.Errorf("recover uncertain audit tail before append: %w", err)
	}
	row, appendErr := c.writer.Append(timeMicro, fields)
	if appendErr != nil {
		c.uncertain = true
	}
	if confirm == nil {
		return row, appendErr
	}
	confirmed, confirmErr := confirm()
	if confirmErr != nil {
		return row, errors.Join(appendErr, fmt.Errorf("confirm audit append: %w", confirmErr))
	}
	if !confirmed {
		if appendErr != nil {
			return row, appendErr
		}
		return row, errors.New("audit append was not confirmed")
	}
	// A confirmed row after Append returned an error proves the durable tail moved.
	// Do not let the caller settle its outbox until our in-memory writer agrees.
	if err := c.recoverLocked(); err != nil {
		return row, fmt.Errorf("recover confirmed audit tail: %w", err)
	}
	return row, nil
}

// mysqlAudit 是 AuditSink 的 MySQL 实现，平替 NewMemAudit（[architecture ] /）。
// relay 重启后审计流水不丢（红线：全链路 audit from day0）。
//
// 扩 source_ip/ua/target/result 字段 + HMAC 哈希链（chain_seq/prev_hash/entry_hash）
// append-only 防篡改。
//
// [任务8]：链算法（canonical/entry_hash）、串行追加、VerifyChain、裁剪重锚全部迁到公共库
// github.com/lumenlanai/kite/lib/audithash（ChainWriter），本文件只留 kite 侧 MySQL 后端
// mysqlAuditStore（映射 audit_log 13 列 + audit_chain_anchor 单行表）与业务语义（AuditKind/Query/Export）。
// canonical 字段序、timeMicro、entry_hash 公式与迁移前逐字节一致（见 auditFields），故现网旧链仍可 VerifyChain。
//
// 单写者约束（single-writer constraint，等保 E12 取证前提）：HMAC 哈希链的防篡改性依赖 prev→entry 严格
// 串行追加。ChainWriter 以进程内 mutex 串行化所有 Append，故前提是该 audit_log 表同一时刻只有一个 relay
// 实例写入（当前部署为单实例）。若未来水平扩展多实例并发写，进程内 mutex 不再足够，须升级为 DB 层串行化
// （见 audithash 包注释）。VerifyChain 能检出断链但不能事后修复。
type mysqlAudit struct {
	pg  *MySQLStore
	now func() time.Time

	// auditHMACKey —— 审计哈希链 HMAC 密钥（KITE_RELAY_AUDIT_HMAC_KEY；env 注入、不入库）。
	// nil（dev 未配）→ 确定性 SHA256-HMAC（防改不防伪）。main.go 在构造后注入，故 writer() 惰性绑定 key
	// （首个 Log/VerifyChain/Prune 时建 ChainWriter，此时 key 已注入）。
	auditHMACKey []byte

	store     audithash.AuditStore // audit_log / audit_chain_anchor 的持久化后端
	chainOnce sync.Once            // 惰性建 chain（等 key 注入后）
	chain     *recoveringAuditChain

	maintMu       sync.Mutex         // 裁剪与验链互斥；与 chain.mu 永不嵌套
	testHookMaint func(stage string) // 测试缝：stage ∈ {"prune.anchored","prune.batch","verify.page"}
}

// auditVerifyPage 是验链每页行数（包级变量，测试可调小）。
var auditVerifyPage = 1000

// NewMysqlAudit 构建 MySQL 审计后端。链状态（chainSeq/lastHash）在首次用（writer()）时从库恢复——
// 因为 auditHMACKey 由 main.go 在构造后注入，惰性绑定确保 ChainWriter 拿到正确 key。
func NewMysqlAudit(pg *MySQLStore) *mysqlAudit {
	return &mysqlAudit{pg: pg, now: time.Now, store: &mysqlAuditStore{pg: pg}}
}

// writer 惰性构建 ChainWriter 并从库恢复链尾（重启续号、prev 接上）。只建一次（key 已注入后）。
func (a *mysqlAudit) writer(ctx context.Context) *recoveringAuditChain {
	a.chainOnce.Do(func() {
		store, _ := a.store.(*mysqlAuditStore)
		if store != nil {
			store.operationCtx = ctx
		}
		writer := audithash.NewChainWriter(a.store, a.auditHMACKey)
		err := writer.RecoverTail()
		if store != nil {
			store.operationCtx = nil
		}
		a.chain = &recoveringAuditChain{writer: writer, store: store, uncertain: err != nil}
		if err != nil {
			a.pg.log.Warn("kite-relay: 恢复审计链状态失败（空表则忽略）", zap.Error(err))
		}
	})
	return a.chain
}

const (
	auditResultMaxChars = 16
	auditDetailMaxBytes = 65535 // migration 0002：detail 为 TEXT（MySQL 上限 65535 字节）
)

func (a *mysqlAudit) normalizeEntry(e AuditEntry) AuditEntry {
	if e.At.IsZero() {
		e.At = a.now()
	}
	e.At = e.At.Truncate(time.Microsecond)
	e.Result = defaultAuditResult(e.Result)
	if runes := []rune(e.Result); len(runes) > auditResultMaxChars {
		original := e.Result
		e.Result = string(runes[:auditResultMaxChars])
		e.Detail = "result=" + original + "; " + e.Detail
		if len(e.Detail) > auditDetailMaxBytes {
			detail := []byte(e.Detail)[:auditDetailMaxBytes]
			for len(detail) > 0 && !utf8.Valid(detail) {
				detail = detail[:len(detail)-1]
			}
			e.Detail = string(detail)
		}
		if a.pg != nil && a.pg.log != nil {
			a.pg.log.Warn("kite-relay: 审计 result 超过 16 个字符，已截断并把原值写入 Detail",
				zap.String("kind", string(e.Kind)),
				zap.String("result", e.Result),
				zap.String("originalResult", original))
		}
	}
	return e
}

func (a *mysqlAudit) Log(e AuditEntry) {
	if err := a.LogChecked(e); err != nil {
		// 审计落库失败不阻断主流程，但要可见（运维据此告警）。链状态**不前进**（ChainWriter.Append 保证：
		// 下一条复用同 seq、prev 仍接上一成功条 → 链连续不留洞）。
		Metrics().eventPersistFailures.Inc()
		a.pg.log.Warn("kite-relay: 审计落库失败", zap.Error(err), zap.String("kind", string(e.Kind)))
	}
}

// LogChecked appends an ordinary audit entry and exposes the append outcome to
// decorators. Unlike LogConfirmed it has no shell-finalization dedupe contract and
// therefore accepts target-less events. An ambiguous failure leaves the recovering
// chain uncertain so the next append first reloads the durable tail.
func (a *mysqlAudit) LogChecked(e AuditEntry) error {
	e = a.normalizeEntry(e)
	ctx := e.Ctx
	if ctx == nil {
		ctx = a.pg.ctx
	}
	_, err := a.writer(ctx).appendContext(withAuditVia(ctx, e.Via), e.At.UnixMicro(), auditFields(e), nil)
	return err
}

// LogConfirmed is the durable shell.close append boundary. It serializes the append,
// exact readback, and uncertain-tail recovery under the same outer chain mutex. Thus a
// commit-success/ACK-failure can be accepted without leaving the next audit append on a
// stale prev hash. Target is required because migration 0044 installs its UNIQUE key.
func (a *mysqlAudit) LogConfirmed(e AuditEntry) error {
	e = a.normalizeEntry(e)
	if strings.TrimSpace(e.Target) == "" {
		return errors.New("confirmed audit append requires target dedupe key")
	}
	ctx := withAuditVia(a.pg.ctx, e.Via)
	_, err := a.writer(ctx).appendContext(ctx, e.At.UnixMicro(), auditFields(e), func() (bool, error) {
		rows, queryErr := a.QueryChecked(AuditQuery{Kind: e.Kind, Target: e.Target, Limit: 2})
		if queryErr != nil {
			return false, queryErr
		}
		return auditEntriesContainExact(rows, e), nil
	})
	return err
}

type auditViaKey struct{}

func withAuditVia(ctx context.Context, via string) context.Context {
	switch via {
	case "web", "agent", "mcp", "system", "server":
		return context.WithValue(ctx, auditViaKey{}, via)
	default:
		return ctx
	}
}

// VerifyChain 从 anchor（或 genesis）逐页重算 entry_hash 比对。
// 返回首个断裂处的 chain_seq；无断裂返回 (true, 0, nil)。
func (a *mysqlAudit) VerifyChain() (bool, int64, error) {
	a.maintMu.Lock()
	defer a.maintMu.Unlock()
	store, ok := a.store.(*mysqlAuditStore)
	if !ok || store == nil {
		return false, 0, errors.New("audit store unavailable")
	}
	ctx := a.pg.ctx
	after, tip, err := store.loadAnchorCtx(ctx)
	if err != nil {
		return false, 0, err
	}
	through, _, err := store.loadTailCtx(ctx)
	if err != nil {
		return false, 0, err
	}
	for {
		if after >= through {
			return true, 0, nil
		}
		rows, err := store.scanPageCtx(ctx, after, through, auditVerifyPage)
		if err != nil {
			return false, 0, err
		}
		if len(rows) == 0 {
			return true, 0, nil
		}
		next, broken := audithash.VerifyLinks(a.auditHMACKey, tip, rows)
		if broken != 0 {
			return false, broken, nil
		}
		tip = next
		if a.testHookMaint != nil {
			a.testHookMaint("verify.page")
		}
		after = rows[len(rows)-1].Seq
		if len(rows) < auditVerifyPage {
			return true, 0, nil
		}
	}
}

func (a *mysqlAudit) pruneBatched(ctx context.Context, cutoffMicro int64) (int64, error) {
	a.maintMu.Lock()
	defer a.maintMu.Unlock()
	store, ok := a.store.(*mysqlAuditStore)
	if !ok || store == nil {
		return 0, errors.New("audit store unavailable")
	}
	afterSeq, _, err := store.loadAnchorCtx(ctx)
	if err != nil {
		return 0, err
	}
	stopSeq, hasStop, err := store.firstRetainedCtx(ctx, afterSeq, cutoffMicro)
	if err != nil {
		return 0, err
	}
	seq, hash, exists, err := store.tailBeforeCtx(ctx, cutoffMicro, afterSeq, stopSeq, hasStop)
	if err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	if err := store.upsertAnchorCtx(ctx, seq, hash); err != nil {
		return 0, err
	}
	if a.testHookMaint != nil {
		a.testHookMaint("prune.anchored")
	}
	var total int64
	for {
		n, err := store.deleteBatchCtx(ctx, cutoffMicro, seq)
		if err != nil {
			return total, err
		}
		total += n
		if a.testHookMaint != nil {
			a.testHookMaint("prune.batch")
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if n < pruneBatchLimit {
			break
		}
	}
	return total, nil
}

// Prune 删除早于 retentionDays 天的审计行。
// 委托 audithash.ChainWriter.Prune——删最旧前缀**前**先把被删段末条 (chain_seq, entry_hash)
// upsert 进 audit_chain_anchor，让余下行从锚点起仍可验链不断裂。重锚失败即中止（不删），保链可续验
// （较迁移前更保守：旧实现重锚失败仍继续删；等保「绝不回退」取向下更安全）。retentionDays<=0 表示不裁剪。
func (a *mysqlAudit) Prune(retentionDays int) (int64, error) {
	if retentionDays <= 0 {
		return 0, nil
	}
	cutoff := a.now().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	return a.pruneBatched(a.pg.ctx, cutoff.UnixMicro())
}

// pruneBatchLimit 是单批 DELETE 的行上限：共享 RDS 上分批删 + LIMIT
// 防长事务锁，每批最多删这么多行，循环到一批删不满（剩余 < limit）为止。
const pruneBatchLimit = 1000

// mysqlAuditStore maps chain rows and the anchor to MySQL. Team source metadata
// travels alongside an append, outside the frozen auditFields sequence.
type mysqlAuditStore struct {
	pg           *MySQLStore
	operationCtx context.Context // set only while the chain mutex is held, or during initialization
	transaction  *sql.Tx         // set only while the chain mutex is held
}

func (s *mysqlAuditStore) context() context.Context {
	if s.operationCtx != nil {
		return s.operationCtx
	}
	return s.pg.ctx
}

// 编译期断言：mysqlAuditStore 完整实现 audithash.AuditStore（7 方法签名对齐），防公共库接口漂移后悄悄失配。
var _ audithash.AuditStore = (*mysqlAuditStore)(nil)

// AppendRow 落一条链记录（append-only）。Row.Fields = auditFields 顺序；TimeMicro → at DATETIME(6)。
func (s *mysqlAuditStore) AppendRow(row audithash.Row) error {
	f := row.Fields // [kind, machine_id, session_id, actor, source_ip, ua, target, result, detail]
	ctx, cancel := context.WithTimeout(s.context(), 10*time.Second)
	defer cancel()
	exec := s.pg.db.ExecContext
	if s.transaction != nil {
		exec = s.transaction.ExecContext
	}
	via, _ := ctx.Value(auditViaKey{}).(string)
	_, err := exec(ctx, `
		INSERT INTO audit_log (at, kind, machine_id, session_id, actor, source_ip, ua, target, result, detail,
			chain_seq, prev_hash, entry_hash, via)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	`, time.UnixMicro(row.TimeMicro), f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7], f[8],
		row.Seq, row.PrevHash, row.EntryHash, via)
	return err
}

func (s *mysqlAuditStore) loadTailCtx(ctx context.Context) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var seq sql.NullInt64
	var hash sql.NullString
	err := s.pg.db.QueryRowContext(ctx,
		`SELECT chain_seq, entry_hash FROM audit_log ORDER BY chain_seq DESC LIMIT 1`).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return seq.Int64, hash.String, nil
}

// LoadTail 读链尾（最大 chain_seq 行）的 (seq, entry_hash)。空表 → (0, "", nil)（genesis）。
func (s *mysqlAuditStore) LoadTail() (int64, string, error) {
	return s.loadTailCtx(s.context())
}

// ScanFrom 按 chain_seq 升序迭代所有 chain_seq > afterSeq 的行（供 VerifyChain 从锚点续验）。
func (s *mysqlAuditStore) ScanFrom(afterSeq int64, fn func(audithash.Row) error) error {
	ctx, cancel := context.WithTimeout(s.context(), 60*time.Second)
	defer cancel()
	rows, err := s.pg.db.QueryContext(ctx, `
		SELECT at, kind, machine_id, session_id, actor, source_ip, ua, target, result, detail,
			chain_seq, prev_hash, entry_hash
		FROM audit_log WHERE chain_seq > ? ORDER BY chain_seq ASC
	`, afterSeq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanAuditRow(rows)
		if err != nil {
			return err
		}
		if err := fn(auditRowFromEntry(e)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *mysqlAuditStore) loadAnchorCtx(ctx context.Context) (int64, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var seq sql.NullInt64
	var hash sql.NullString
	err := s.pg.db.QueryRowContext(ctx,
		`SELECT anchor_seq, anchor_hash FROM audit_chain_anchor WHERE id=1`).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return seq.Int64, hash.String, nil
}

// LoadAnchor 读链锚点（裁剪后从此处续验）。无锚点行 → (0, "", nil)（从 genesis 验）。
func (s *mysqlAuditStore) LoadAnchor() (int64, string, error) {
	return s.loadAnchorCtx(s.context())
}

func (s *mysqlAuditStore) upsertAnchorCtx(ctx context.Context, seq int64, hash string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// MySQL 的更新赋值从左到右执行，先用旧序号判定并更新哈希。
	_, err := s.pg.db.ExecContext(ctx, `
		INSERT INTO audit_chain_anchor (id, anchor_seq, anchor_hash, updated_at)
		VALUES (1, ?, ?, NOW(6))
		ON DUPLICATE KEY UPDATE
			anchor_hash = IF(VALUES(anchor_seq) > anchor_seq, VALUES(anchor_hash), anchor_hash),
			anchor_seq = GREATEST(anchor_seq, VALUES(anchor_seq)),
			updated_at = NOW(6)
	`, seq, hash)
	return err
}

// UpsertAnchor 写单行锚点（id=1）；**仅当传入 seq 更大时才覆盖**（IF greater 语义）。
func (s *mysqlAuditStore) UpsertAnchor(seq int64, hash string) error {
	return s.upsertAnchorCtx(s.context(), seq, hash)
}

func (s *mysqlAuditStore) firstRetainedCtx(ctx context.Context, afterSeq, cutoffMicro int64) (int64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var seq int64
	err := s.pg.db.QueryRowContext(ctx,
		`SELECT chain_seq FROM audit_log WHERE chain_seq > ? AND at >= ? ORDER BY chain_seq ASC LIMIT 1`,
		afterSeq, time.UnixMicro(cutoffMicro)).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return seq, true, nil
}

func (s *mysqlAuditStore) tailBeforeCtx(ctx context.Context, cutoffMicro, afterSeq, stopSeq int64, hasStop bool) (int64, string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	query := `SELECT chain_seq, entry_hash FROM audit_log WHERE chain_seq > ? AND at < ?`
	args := []any{afterSeq, time.UnixMicro(cutoffMicro)}
	if hasStop {
		query += ` AND chain_seq < ?`
		args = append(args, stopSeq)
	}
	query += ` ORDER BY chain_seq DESC LIMIT 1`
	var seq sql.NullInt64
	var hash sql.NullString
	err := s.pg.db.QueryRowContext(ctx, query, args...).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return seq.Int64, hash.String, true, nil
}

// TailBefore 取「早于 cutoffMicro 的最大 chain_seq 那条」的 (seq, entry_hash)；无此行 ok=false（供裁剪前重锚）。
func (s *mysqlAuditStore) TailBefore(cutoffMicro int64) (int64, string, bool, error) {
	return s.tailBeforeCtx(s.context(), cutoffMicro, 0, 0, false)
}

func (s *mysqlAuditStore) deleteBatchCtx(ctx context.Context, cutoffMicro, throughSeq int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := s.pg.db.ExecContext(ctx,
		`DELETE FROM audit_log WHERE at < ? AND chain_seq <= ? LIMIT ?`,
		time.UnixMicro(cutoffMicro), throughSeq, pruneBatchLimit)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteOlderThan 删除 at < cutoffMicro 的行（分批 DELETE ... LIMIT 防长事务锁），返回累计删除行数。
func (s *mysqlAuditStore) DeleteOlderThan(cutoffMicro int64) (int64, error) {
	cutoff := time.UnixMicro(cutoffMicro)
	var total int64
	for {
		ctx, cancel := context.WithTimeout(s.context(), 30*time.Second)
		res, err := s.pg.db.ExecContext(ctx,
			`DELETE FROM audit_log WHERE at < ? LIMIT ?`, cutoff, pruneBatchLimit)
		cancel()
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < pruneBatchLimit {
			break // 这一批没删满 → 已无更多过期行。
		}
	}
	return total, nil
}

func (s *mysqlAuditStore) scanPageCtx(ctx context.Context, afterSeq, throughSeq int64, limit int) ([]audithash.Row, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rows, err := s.pg.db.QueryContext(ctx, `
		SELECT at, kind, machine_id, session_id, actor, source_ip, ua, target, result, detail,
			chain_seq, prev_hash, entry_hash
		FROM audit_log WHERE chain_seq > ? AND chain_seq <= ? ORDER BY chain_seq ASC LIMIT ?
	`, afterSeq, throughSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]audithash.Row, 0, limit)
	for rows.Next() {
		e, err := scanAuditRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, auditRowFromEntry(e))
	}
	return out, rows.Err()
}

// auditRowFromEntry 把扫出的 AuditEntry 映射回领域无关的链 Row（字段序 = auditFields；timeMicro = At.UnixMicro）。
func auditRowFromEntry(e AuditEntry) audithash.Row {
	return audithash.Row{
		Seq:       e.ChainSeq,
		TimeMicro: e.At.UnixMicro(),
		Fields:    auditFields(e),
		PrevHash:  e.PrevHash,
		EntryHash: e.EntryHash,
	}
}

// Export 流式导出 [since,until]（+ 可选 kind）区间审计为 JSONL（含链字段），供取证。
// 按 chain_seq 升序（链顺序），逐行写一个 JSON 对象 + 换行。
func (a *mysqlAudit) Export(q AuditQuery, w io.Writer) error {
	ctx, cancel := context.WithTimeout(a.pg.ctx, 120*time.Second)
	defer cancel()
	var where []string
	var args []any
	if q.MachineID != "" {
		where = append(where, "machine_id = ?")
		args = append(args, q.MachineID)
	}
	if q.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, string(q.Kind))
	}
	if !q.Since.IsZero() {
		where = append(where, "at >= ?")
		args = append(args, q.Since)
	}
	if !q.Until.IsZero() {
		where = append(where, "at <= ?")
		args = append(args, q.Until)
	}
	sqlStr := `SELECT at, kind, machine_id, session_id, actor, source_ip, ua, target, result, detail,
		chain_seq, prev_hash, entry_hash, via FROM audit_log`
	if len(where) > 0 {
		sqlStr += " WHERE " + strings.Join(where, " AND ")
	}
	sqlStr += " ORDER BY chain_seq ASC"
	rows, err := a.pg.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(w)
	for rows.Next() {
		e, err := scanAuditRowWithVia(rows, true)
		if err != nil {
			return err
		}
		if err := enc.Encode(e); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (a *mysqlAudit) Query(q AuditQuery) []AuditEntry {
	rows, err := a.QueryChecked(q)
	if err != nil {
		a.pg.log.Warn("kite-relay: 审计查询失败", zap.Error(err))
		return nil
	}
	return rows
}

func (a *mysqlAudit) QueryChecked(q AuditQuery) ([]AuditEntry, error) {
	ctx, cancel := context.WithTimeout(a.pg.ctx, 10*time.Second)
	defer cancel()

	return a.QueryContext(ctx, q)
}

func (a *mysqlAudit) QueryContext(ctx context.Context, q AuditQuery) ([]AuditEntry, error) {
	// Stable receipt targets have a UNIQUE key and may carry audit debt older
	// than the business window. This exception cannot broaden recovery queries.
	_, receiptKeyErr := hex.DecodeString(strings.TrimPrefix(q.Target, "kite:restart:"))
	exactReceipt := q.Kind == AuditDaemonRestart && strings.HasPrefix(q.Target, "kite:restart:") && len(q.Target) == len("kite:restart:")+64 && receiptKeyErr == nil && q.Limit == 0
	if q.MachineKindTimeIndex && (q.MachineID == "" || q.Kind == "" || (q.Since.IsZero() && !exactReceipt) || (q.Limit <= 0 && !exactReceipt)) {
		return nil, errors.New("invalid_bounded_audit_query")
	}
	sqlStr, args := auditSelectSQL(q)

	rows, err := a.pg.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		e, err := scanAuditRowWithVia(rows, true)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// scanAuditRow reads the canonical columns used by chain verification and replay.
func scanAuditRow(sc ext.RowScanner) (AuditEntry, error) {
	return scanAuditRowWithVia(sc, false)
}

func scanAuditRowWithVia(sc ext.RowScanner, withVia bool) (AuditEntry, error) {
	return ext.ScanAuditRow(sc, withVia)
}

// The restart recovery selector uses the migrated composite range index even
// while MySQL 8.0.13's older per-index statistics still describe a tiny table.
// Other audit queries retain the optimizer's normal index selection.
func auditSelectSQL(q AuditQuery) (string, []any) {
	where, args := auditSQLWhere(q)

	sqlStr := `SELECT at, kind, machine_id, session_id, actor, source_ip, ua, target, result, detail,
		chain_seq, prev_hash, entry_hash, via FROM audit_log`
	if q.MachineKindTimeIndex {
		sqlStr += " FORCE INDEX (idx_audit_machine_kind_at)"
	}
	if len(where) > 0 {
		sqlStr += " WHERE " + strings.Join(where, " AND ")
	}
	sqlStr += " ORDER BY at DESC, id DESC"
	if q.Limit > 0 {
		args = append(args, q.Limit)
		sqlStr += " LIMIT ? OFFSET ?"
		args = append(args, max(0, q.Offset))
	}

	return sqlStr, args
}
