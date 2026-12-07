package relay

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/relay/cache"
)

func (a *App) tokenMutationCA1(ctx context.Context, fn func(context.Context) error) error {
	if m := ca1UnwrapAuthn(a.authn); m != nil {
		return m.entity.Write(ctx, ca1AuthKey{Kind: "migration"}, fn)
	}
	e := cache.NewEntity(cache.NewRegistry(cache.NoopBus(), nil), cache.EntitySpec[string, bool]{Name: "ca1.token-migration", Table: "machine_tokens", Owner: func(string) string { return "" }, MaxEntries: 1, Load: func(context.Context, string) (bool, bool, error) { return false, false, nil }})
	return e.Write(ctx, "", fn)
}
func (a *App) backfillTokensCA1(ctx context.Context, pg *MySQLStore) (out int, err error) {
	err = a.tokenMutationCA1(ctx, func(ctx context.Context) error { out, err = a.backfillTokensRawCA1(ctx, pg); return err })
	return
}
func (a *App) backfillTokensRawCA1(ctx context.Context, pg *MySQLStore) (int, error) {
	total := 0
	for {
		qCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		batch, err := plaintextTokenBatchCA1(qCtx, pg.db)
		cancel()
		if err != nil {
			return total, err
		}
		if len(batch) == 0 {
			break
		}
		for _, tok := range batch {
			hmac := a.box.Lookup(tok)
			enc, err := a.box.Seal([]byte(tok))
			if err != nil {
				return total, err
			}
			upCtx, upCancel := context.WithTimeout(ctx, 30*time.Second)
			_, err = pg.db.ExecContext(upCtx,
				`UPDATE machine_tokens SET token_hmac=?, token_enc=?, token=? WHERE token=?`,
				hmac, enc, derivedTokenPK(hmac), tok)
			upCancel()
			if err != nil {
				var mysqlErr *mysqlDriver.MySQLError
				if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
					reconciled, reconcileErr := a.removeRedundantPlaintextToken(pg, tok, hmac)
					if reconcileErr != nil {
						return total, reconcileErr
					}
					if reconciled {
						total++
						continue
					}
				}
				return total, err
			}
			total++
		}
		if len(batch) < backfillBatchLimit {
			break
		}
	}
	return total, nil
}
func (a *App) removeRedundantPlaintextTokenCA1(pg *MySQLStore, token, hmac string) (out bool, err error) {
	err = a.tokenMutationCA1(pg.ctx, func(ctx context.Context) error {
		out, err = a.removeRedundantPlaintextTokenRawCA1(ctx, pg, token, hmac)
		return err
	})
	return
}
func (a *App) removeRedundantPlaintextTokenRawCA1(parent context.Context, pg *MySQLStore, token, tokenHMAC string) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	row, err := encryptedTokenCA1(ctx, pg.db, derivedTokenPK(tokenHMAC))
	if err != nil {
		return false, err
	}
	storedHMAC, tokenEnc := row.HMAC, row.Enc
	if subtle.ConstantTimeCompare([]byte(storedHMAC), []byte(tokenHMAC)) != 1 {
		return false, errors.New("encrypted token duplicate has mismatched hmac")
	}
	plain, err := a.box.Open(tokenEnc)
	if err != nil {
		return false, err
	}
	defer Zero(plain)
	if subtle.ConstantTimeCompare(plain, []byte(token)) != 1 {
		return false, errors.New("encrypted token duplicate has mismatched plaintext")
	}
	result, err := pg.db.ExecContext(ctx,
		`DELETE FROM machine_tokens WHERE token=? AND token_hmac=''`, token)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func plaintextTokenBatchCA1(ctx context.Context, db *sql.DB) ([]string, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) ([]string, error) {
		rows, err := db.QueryContext(ctx, `SELECT token FROM machine_tokens WHERE token_hmac='' AND token NOT LIKE 'h\_%' LIMIT ?`, backfillBatchLimit)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var tok string
			if err := rows.Scan(&tok); err != nil {
				return nil, err
			}
			out = append(out, tok)
		}
		return out, rows.Err()
	})
}

type encryptedTokenRowCA1 struct {
	HMAC string
	Enc  []byte
}

func encryptedTokenCA1(ctx context.Context, db *sql.DB, pk string) (encryptedTokenRowCA1, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (encryptedTokenRowCA1, error) {
		var v encryptedTokenRowCA1
		err := db.QueryRowContext(ctx, `SELECT token_hmac,token_enc FROM machine_tokens WHERE token=? LIMIT 1`, pk).Scan(&v.HMAC, &v.Enc)
		return v, err
	})
}
