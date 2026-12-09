package relay

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/ext"
)

type serverCodeStore struct {
	db       *sql.DB
	now      func() time.Time
	progress enrollProgressLookup
}

func (s *serverCodeStore) millis() int64 {
	if s.now != nil {
		return s.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

type issuedServerCode = ext.IssuedDeviceCode
type claimedServerCode = ext.DeviceCodeTarget

func serverCodeHash(code string) string {
	digest := sha256.Sum256([]byte(code))
	return hex.EncodeToString(digest[:])
}

func validServerCode(code string) bool {
	if len(code) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(code)
	if err != nil {
		return false
	}
	defer clear(decoded)
	return len(decoded) == 32
}

// issueServerCode invalidates the preceding generation and creates a new one.
func (s *serverCodeStore) Issue(ctx context.Context, id, owner, target, kind string) (issuedServerCode, error) {
	return s.issueServerCodeUntil(ctx, id, owner, target, kind, 0)
}

// A nonzero deadline preserves the original check-in window on replay.
func (s *serverCodeStore) issueServerCodeUntil(ctx context.Context, id, owner, target, kind string, deadline int64) (issuedServerCode, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return issuedServerCode{}, err
	}
	defer rollbackServerTx(tx)
	issued, err := s.issueInTx(ctx, tx, id, owner, target, kind, deadline)
	if err != nil {
		return issuedServerCode{}, err
	}
	if err = tx.Commit(); err != nil {
		return issuedServerCode{}, err
	}
	return issued, nil
}

// IssueCheckinInTx writes to the same database and transaction as the caller's server update.
func (s *serverCodeStore) IssueCheckinInTx(ctx context.Context, db *sql.DB, tx *sql.Tx, id, owner, target string, deadline int64) (issuedServerCode, error) {
	if s.db != db {
		return issuedServerCode{}, errors.New("invalid checkin transaction")
	}
	return s.issueInTx(ctx, tx, id, owner, target, "checkin", deadline)
}

func (s *serverCodeStore) ExtendCheckinInTx(ctx context.Context, db *sql.DB, tx *sql.Tx, owner, target string) error {
	if s.db != db || owner == "" || target == "" {
		return errors.New("invalid checkin transaction")
	}
	result, err := tx.ExecContext(ctx, `UPDATE server_codes SET expires_at_ms=?
		WHERE owner=? AND target_id=? AND kind='checkin' AND claimed_at_ms IS NULL AND failures<5`,
		s.millis()+(3*time.Hour).Milliseconds(), owner, target)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return errors.New("ops_call_settled")
	}
	return nil
}

func (s *serverCodeStore) issueInTx(ctx context.Context, tx *sql.Tx, id, owner, target, kind string, deadline int64, derived ...string) (issuedServerCode, error) {
	var duration int64
	switch kind {
	case "checkin":
		duration = 3 * 60 * 60 * 1000
	case "enroll":
		duration = 15 * 60 * 1000
	default:
		return issuedServerCode{}, errors.New("invalid server code kind")
	}
	if id == "" || owner == "" || target == "" || utf8.RuneCountInString(id) > 64 || utf8.RuneCountInString(owner) > 255 || utf8.RuneCountInString(target) > 258 {
		return issuedServerCode{}, errors.New("invalid server code")
	}
	var code string
	if len(derived) == 1 && validServerCode(derived[0]) {
		code = derived[0]
	} else {
		bytes := make([]byte, 32)
		if _, err := rand.Read(bytes); err != nil {
			return issuedServerCode{}, err
		}
		code = base64.RawURLEncoding.EncodeToString(bytes)
		clear(bytes)
	}
	now := s.millis()
	expiry := now + duration
	if deadline != 0 {
		if deadline <= now || deadline > expiry {
			return issuedServerCode{}, errors.New("invalid code deadline")
		}
		expiry = deadline
	}
	var prior int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(gen),0) FROM server_codes WHERE owner=? AND target_id=? AND kind=? FOR UPDATE`, owner, target, kind).Scan(&prior); err != nil {
		return issuedServerCode{}, err
	}
	if prior == int64(^uint64(0)>>1) {
		return issuedServerCode{}, errors.New("server code generation exhausted")
	}
	gen := prior + 1
	if _, err := tx.ExecContext(ctx, `UPDATE server_codes SET claimed_at_ms=?,ended_reason='replaced' WHERE owner=? AND target_id=? AND kind=? AND claimed_at_ms IS NULL`, now, owner, target, kind); err != nil {
		return issuedServerCode{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_codes (id,owner,target_id,kind,code_hash,gen,expires_at_ms,failures,script_fetches) VALUES (?,?,?,?,?,?,?,?,?)`, id, owner, target, kind, serverCodeHash(code), gen, expiry, 0, 0); err != nil {
		return issuedServerCode{}, err
	}
	return issuedServerCode{Code: code, ExpiresAtMS: expiry}, nil
}

// serverCodeFailure never exposes why a code was rejected to the caller.
// unknown identifies failures attributed to the requesting IP rather than a code.
type serverCodeFailure struct {
	kind    string
	unknown bool
}

func (e *serverCodeFailure) Error() string {
	if e.kind == "checkin" {
		return ext.ServerCheckinInvalid
	}
	return ext.EnrollCodeInvalid
}
func (e *serverCodeFailure) Is(target error) bool {
	return e.kind == "checkin" && target == ext.ErrCheckinCodeInvalid
}

func invalidServerCode(kind string) error { return &serverCodeFailure{kind: kind} }
func unknownServerCode(kind string) error { return &serverCodeFailure{kind: kind, unknown: true} }

// peekActive returns the hashed-code target even after invalidation so lifecycle
// operations can serialize a late enrollment. The boolean alone grants no claim;
// claimServerCode rechecks every field under the code row lock.
func (s *serverCodeStore) PeekActive(ctx context.Context, code string) (claimedServerCode, bool, error) {
	if !validServerCode(code) {
		return claimedServerCode{}, false, nil
	}
	var row claimedServerCode
	var expiry int64
	var failures int
	var claimed sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT owner,target_id,kind,expires_at_ms,failures,claimed_at_ms FROM server_codes WHERE code_hash=?`, serverCodeHash(code)).Scan(&row.Owner, &row.TargetID, &row.Kind, &expiry, &failures, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return claimedServerCode{}, false, nil
	}
	if err != nil {
		return claimedServerCode{}, false, err
	}
	if claimed.Valid || failures >= 5 || expiry <= s.millis() {
		return row, false, nil
	}
	return row, true, nil
}

// claimServerCode consumes an unexpired code exactly once under a row lock.
func (s *serverCodeStore) claimServerCode(ctx context.Context, code, kind string, matches func(*sql.Tx, claimedServerCode) (bool, error)) (claimedServerCode, error) {
	if !validServerCode(code) || (kind != "checkin" && kind != "enroll") {
		return claimedServerCode{}, unknownServerCode(kind)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return claimedServerCode{}, err
	}
	defer rollbackServerTx(tx)
	var result claimedServerCode
	var id string
	var expires int64
	var failures int
	var claimed sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT id,owner,target_id,kind,expires_at_ms,failures,claimed_at_ms FROM server_codes WHERE code_hash=? FOR UPDATE`, serverCodeHash(code)).Scan(&id, &result.Owner, &result.TargetID, &result.Kind, &expires, &failures, &claimed)
	result.CodeID, result.CodeExpiresAtMS = id, expires
	if errors.Is(err, sql.ErrNoRows) {
		return claimedServerCode{}, unknownServerCode(kind)
	}
	if err != nil {
		return claimedServerCode{}, err
	}
	now := s.millis()
	if claimed.Valid || failures >= 5 || expires <= now {
		return claimedServerCode{}, unknownServerCode(kind)
	}
	// A check-in request with an enrollment code is not one of the binding
	// failures that may invalidate that code. Enrollment, in contrast, does
	// count a valid code of the wrong kind as a failed binding check.
	if kind == "checkin" && result.Kind != kind {
		return claimedServerCode{}, invalidServerCode(kind)
	}
	matched := result.Kind == kind && matches != nil
	if matched {
		matched, err = matches(tx, result)
		if err != nil {
			return claimedServerCode{}, err
		}
	}
	if !matched {
		if _, err = tx.ExecContext(ctx, `UPDATE server_codes SET claimed_at_ms=CASE WHEN failures+1>=5 THEN ? ELSE claimed_at_ms END, ended_reason=CASE WHEN failures+1>=5 THEN 'exhausted' ELSE ended_reason END, failures=failures+1 WHERE id=? AND claimed_at_ms IS NULL`, now, id); err != nil {
			return claimedServerCode{}, err
		}
		if err = tx.Commit(); err != nil {
			return claimedServerCode{}, err
		}
		return claimedServerCode{}, invalidServerCode(kind)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE server_codes SET claimed_at_ms=?,ended_reason='claimed' WHERE id=? AND claimed_at_ms IS NULL`, now, id); err != nil {
		return claimedServerCode{}, err
	}
	if err = tx.Commit(); err != nil {
		return claimedServerCode{}, err
	}
	return result, nil
}

// fetchInstallCode counts script retrieval without consuming the enrollment code.
func (s *serverCodeStore) fetchInstallCode(ctx context.Context, code string) error {
	if !validServerCode(code) {
		return unknownServerCode("enroll")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollbackServerTx(tx)
	var id, kind string
	var expires int64
	var failures, fetches int
	var claimed sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT id,kind,expires_at_ms,failures,script_fetches,claimed_at_ms FROM server_codes WHERE code_hash=? FOR UPDATE`, serverCodeHash(code)).Scan(&id, &kind, &expires, &failures, &fetches, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return unknownServerCode("enroll")
	}
	if err != nil {
		return err
	}
	now := s.millis()
	if expires <= now || failures >= 5 || claimed.Valid {
		return unknownServerCode("enroll")
	}
	// Script fetches are not binding checks and must not consume the
	// five-attempt budget of an otherwise valid check-in code.
	if kind != "enroll" {
		return invalidServerCode("enroll")
	}
	if fetches >= 5 {
		if _, err = tx.ExecContext(ctx, `UPDATE server_codes SET ended_reason='exhausted' WHERE id=? AND claimed_at_ms IS NULL`, id); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return invalidServerCode("enroll")
	}
	if _, err = tx.ExecContext(ctx, `UPDATE server_codes SET script_fetches=script_fetches+1,last_fetch_at_ms=? WHERE id=? AND claimed_at_ms IS NULL`, now, id); err != nil {
		return err
	}
	return tx.Commit()
}

// invalidate removes the ability to claim any outstanding code for a target.
func (s *serverCodeStore) Invalidate(ctx context.Context, owner, target, kind string) error {
	if owner == "" || target == "" || (kind != "enroll" && kind != "checkin") {
		return errors.New("invalid server code target")
	}
	_, err := s.db.ExecContext(ctx, `UPDATE server_codes SET claimed_at_ms=?,ended_reason='revoked' WHERE owner=? AND target_id=? AND kind=? AND claimed_at_ms IS NULL`, s.millis(), owner, target, kind)
	return err
}

func (s *serverCodeStore) InvalidateOwnerTargets(ctx context.Context, kind, targetPrefix string, now int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE server_codes SET claimed_at_ms=?,ended_reason='revoked'
		WHERE kind=? AND target_id=CONCAT(?,owner) AND claimed_at_ms IS NULL`, now, kind, targetPrefix)
	return err
}

func noteEnrollClaim(ctx context.Context, tx *sql.Tx, code, machineID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE server_codes SET machine_id=? WHERE code_hash=? AND claimed_at_ms IS NULL`, machineID, serverCodeHash(code))
	return err
}

func (s *serverCodeStore) progressRow(ctx context.Context, hash string) (enrollProgressRow, error) {
	var row enrollProgressRow
	err := s.db.QueryRowContext(ctx, `SELECT id,owner,kind,target_id,expires_at_ms,claimed_at_ms,ended_reason,machine_id,last_fetch_at_ms
		FROM server_codes WHERE code_hash=?`, hash).Scan(&row.CodeID, &row.Owner, &row.Kind, &row.TargetID, &row.ExpiresAtMS, &row.ClaimedAtMS, &row.EndedReason, &row.MachineID, &row.LastFetchAtMS)
	return row, err
}

func (s *serverCodeStore) IssueFixed(ctx context.Context, id, owner, target, kind, code string) (issuedServerCode, bool, error) {
	if !validServerCode(code) {
		return issuedServerCode{}, false, errors.New("invalid fixed server code")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return issuedServerCode{}, false, err
	}
	defer rollbackServerTx(tx)
	var expiry int64
	err = tx.QueryRowContext(ctx, "SELECT expires_at_ms FROM server_codes WHERE id=? AND owner=? AND code_hash=?", id, owner, serverCodeHash(code)).Scan(&expiry)
	if err == nil {
		return issuedServerCode{Code: code, ExpiresAtMS: expiry}, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return issuedServerCode{}, false, err
	}
	issued, err := s.issueInTx(ctx, tx, id, owner, target, kind, 0, code)
	if err != nil {
		return issuedServerCode{}, false, err
	}
	return issued, true, tx.Commit()
}
