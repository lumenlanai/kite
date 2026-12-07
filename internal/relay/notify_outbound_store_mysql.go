package relay

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/notify"
)

// notify_outbound_store_mysql.go —— 外发渠道配置的 MySQL 落库 backend。
// webhook URL / 加签 secret 加密落库（*_enc VARBINARY，AES-256-GCM，复用 SecretBox），
// 明文列仅 box==nil（dev 未配密钥）兜底。owner 边界由所有查询的 WHERE owner=? 保证。
type mysqlOutboundStore struct {
	pg  *MySQLStore
	box *SecretBox
}

var _ outboundStore = (*mysqlOutboundStore)(nil)

// NewMysqlOutboundStore 构建 MySQL backend。box 可为 nil（dev 明文兜底）。
func NewMysqlOutboundStore(pg *MySQLStore, box *SecretBox) *mysqlOutboundStore {
	return &mysqlOutboundStore{pg: pg, box: box}
}

func (s *mysqlOutboundStore) queryCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 10*time.Second)
}

// seal 加密敏感串：box!=nil 且非空 → 密文列有值、明文列空；否则明文列兜底。
func (s *mysqlOutboundStore) seal(plain string) (plainCol sql.NullString, encCol []byte) {
	if s.box == nil || plain == "" {
		if plain == "" {
			return sql.NullString{}, nil
		}
		return sql.NullString{String: plain, Valid: true}, nil
	}
	enc, err := s.box.Seal([]byte(plain))
	if err != nil {
		s.pg.log.Warn("kite-relay: 加密 webhook 敏感串失败，回落明文列")
		return sql.NullString{String: plain, Valid: true}, nil
	}
	return sql.NullString{}, enc
}

// open 还原敏感串：有密文列 + box → 解密；否则明文列。
func (s *mysqlOutboundStore) open(plainCol sql.NullString, enc []byte) string {
	if s.box != nil && len(enc) > 0 {
		if p, err := s.box.Open(enc); err == nil {
			defer Zero(p)
			return string(p)
		}
	}
	if plainCol.Valid {
		return plainCol.String
	}
	return ""
}

func (s *mysqlOutboundStore) scanRow(rows interface {
	Scan(...any) error
}) (OutboundChannelConfig, error) {
	var (
		c        OutboundChannelConfig
		provider string
		urlPlain sql.NullString
		urlEnc   []byte
		secPlain sql.NullString
		secEnc   []byte
		events   string
		enabled  bool
	)
	if err := rows.Scan(&c.ID, &c.Owner, &provider, &urlPlain, &urlEnc, &secPlain, &secEnc, &events, &enabled, &c.CreatedAt); err != nil {
		return OutboundChannelConfig{}, err
	}
	c.Provider = notify.OutboundProvider(provider)
	c.WebhookURL = s.open(urlPlain, urlEnc)
	c.Secret = s.open(secPlain, secEnc)
	c.Events = parseEvents(events)
	c.Enabled = enabled
	return c, nil
}

const outboundSelectCols = `id, owner, provider, webhook_url, webhook_url_enc, secret, secret_enc, events, enabled, created_at`

func (s *mysqlOutboundStore) ListByOwner(ctx context.Context, owner string) ([]OutboundChannelConfig, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	rows, err := s.pg.db.QueryContext(qctx,
		`SELECT `+outboundSelectCols+` FROM notify_outbound_channel WHERE owner=? ORDER BY created_at ASC`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboundChannelConfig
	for rows.Next() {
		c, err := s.scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *mysqlOutboundStore) Get(ctx context.Context, owner, id string) (OutboundChannelConfig, bool, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	row := s.pg.db.QueryRowContext(qctx,
		`SELECT `+outboundSelectCols+` FROM notify_outbound_channel WHERE owner=? AND id=?`, owner, id)
	c, err := s.scanRow(row)
	if err == sql.ErrNoRows {
		return OutboundChannelConfig{}, false, nil
	}
	if err != nil {
		return OutboundChannelConfig{}, false, err
	}
	return c, true, nil
}

func (s *mysqlOutboundStore) Add(ctx context.Context, cfg OutboundChannelConfig) error {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	urlPlain, urlEnc := s.seal(cfg.WebhookURL)
	secPlain, secEnc := s.seal(cfg.Secret)
	_, err := s.pg.db.ExecContext(qctx,
		`INSERT INTO notify_outbound_channel
		 (id, owner, provider, webhook_url, webhook_url_enc, secret, secret_enc, events, enabled, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?)`,
		cfg.ID, cfg.Owner, string(cfg.Provider), urlPlain, urlEnc, secPlain, secEnc,
		joinEvents(cfg.Events), cfg.Enabled, cfg.CreatedAt)
	return err
}

func (s *mysqlOutboundStore) Update(ctx context.Context, owner, id string, patch OutboundChannelPatch) (bool, error) {
	// 读-改-写（配置低频，简单可靠；owner 守门在 Get）。
	cur, ok, err := s.Get(ctx, owner, id)
	if err != nil || !ok {
		return false, err
	}
	applyOutboundPatch(&cur, patch)
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	urlPlain, urlEnc := s.seal(cur.WebhookURL)
	secPlain, secEnc := s.seal(cur.Secret)
	res, err := s.pg.db.ExecContext(qctx,
		`UPDATE notify_outbound_channel
		 SET webhook_url=?, webhook_url_enc=?, secret=?, secret_enc=?, events=?, enabled=?
		 WHERE owner=? AND id=?`,
		urlPlain, urlEnc, secPlain, secEnc, joinEvents(cur.Events), cur.Enabled, owner, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *mysqlOutboundStore) Delete(ctx context.Context, owner, id string) (bool, error) {
	qctx, cancel := s.queryCtx(ctx)
	defer cancel()
	res, err := s.pg.db.ExecContext(qctx,
		`DELETE FROM notify_outbound_channel WHERE owner=? AND id=?`, owner, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *mysqlOutboundStore) EnabledForEvent(ctx context.Context, owner string, ev notify.OutboundEvent) ([]OutboundChannelConfig, error) {
	all, err := s.ListByOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	var out []OutboundChannelConfig
	for _, c := range all {
		if c.SubscribedTo(ev) {
			out = append(out, c)
		}
	}
	return out, nil
}
