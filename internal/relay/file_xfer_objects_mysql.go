package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type mysqlFileXferObjects struct{ pg *MySQLStore }

func (r *mysqlFileXferObjects) Save(ctx context.Context, e fileXferObject) error {
	_, err := r.pg.db.ExecContext(ctx, `INSERT INTO file_xfer_objects (ref,object_key,scope_hash,digest,size_bytes,expires_at,session_owner,session_id,upload_expires_at) VALUES (?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE digest=VALUES(digest),size_bytes=VALUES(size_bytes),expires_at=VALUES(expires_at)`, e.Ref, e.Key, e.Scope, e.Digest, e.Size, e.ExpiresAt.UTC(), e.SessionOwner, e.SessionID, nullableCacheTime(e.UploadExpiresAt))
	return err
}
func (r *mysqlFileXferObjects) Get(ctx context.Context, ref string) (fileXferObject, bool, error) {
	var e fileXferObject
	var uploadExpiresAt sql.NullTime
	err := r.pg.db.QueryRowContext(ctx, `SELECT ref,object_key,scope_hash,digest,size_bytes,expires_at,session_owner,session_id,upload_expires_at FROM file_xfer_objects WHERE ref=?`, ref).Scan(&e.Ref, &e.Key, &e.Scope, &e.Digest, &e.Size, &e.ExpiresAt, &e.SessionOwner, &e.SessionID, &uploadExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	e.UploadExpiresAt = uploadExpiresAt.Time
	return e, err == nil, err
}
func (r *mysqlFileXferObjects) Expired(ctx context.Context, now time.Time, limit int) ([]fileXferObject, error) {
	return r.ExpiredPage(ctx, now, time.Time{}, "", limit)
}
func (r *mysqlFileXferObjects) ExpiredPage(ctx context.Context, now, after time.Time, ref string, limit int) ([]fileXferObject, error) {
	query := `SELECT ref,object_key,scope_hash,digest,size_bytes,expires_at,session_owner,session_id,upload_expires_at FROM file_xfer_objects WHERE expires_at<=?`
	args := []any{now.UTC()}
	if !after.IsZero() {
		query += ` AND (expires_at>? OR (expires_at=? AND ref>?))`
		args = append(args, after.UTC(), after.UTC(), ref)
	}
	query += ` ORDER BY expires_at,ref LIMIT ?`
	args = append(args, limit)
	rows, err := r.pg.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fileXferObject
	for rows.Next() {
		var e fileXferObject
		var uploadExpiresAt sql.NullTime
		if err := rows.Scan(&e.Ref, &e.Key, &e.Scope, &e.Digest, &e.Size, &e.ExpiresAt, &e.SessionOwner, &e.SessionID, &uploadExpiresAt); err != nil {
			return nil, err
		}
		e.UploadExpiresAt = uploadExpiresAt.Time
		out = append(out, e)
	}
	return out, rows.Err()
}
func (r *mysqlFileXferObjects) Delete(ctx context.Context, ref string) error {
	_, err := r.pg.db.ExecContext(ctx, `DELETE FROM file_xfer_objects WHERE ref=?`, ref)
	return err
}

func nullableCacheTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

func (r *mysqlFileXferObjects) SessionPage(ctx context.Context, owner, session, after string, limit int) ([]fileXferObject, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT ref,object_key,scope_hash,digest,size_bytes,expires_at,session_owner,session_id,upload_expires_at FROM file_xfer_objects WHERE session_owner=? AND session_id=? AND ref>? ORDER BY ref LIMIT ?`, owner, session, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fileXferObject
	for rows.Next() {
		var e fileXferObject
		var uploadExpiresAt sql.NullTime
		if err := rows.Scan(&e.Ref, &e.Key, &e.Scope, &e.Digest, &e.Size, &e.ExpiresAt, &e.SessionOwner, &e.SessionID, &uploadExpiresAt); err != nil {
			return nil, err
		}
		e.UploadExpiresAt = uploadExpiresAt.Time
		out = append(out, e)
	}
	return out, rows.Err()
}
