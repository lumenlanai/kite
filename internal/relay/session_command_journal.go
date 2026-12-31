package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type sessionCommandRecord struct {
	Fingerprint string
	Result      json.RawMessage
	Error       string
	CreatedAt   time.Time
}
type sessionCommandJournal struct {
	mu      sync.Mutex
	pg      *MySQLStore
	records map[string]sessionCommandRecord
	clock   func() time.Time
}

func (j *sessionCommandJournal) now() time.Time {
	if j.clock != nil {
		return j.clock().UTC()
	}
	return time.Now().UTC()
}

func sessionCommandSessionID(owner, key string) string {
	return "s_" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(sessionCommandID(owner, key))).String()
}

func sessionCommandID(owner, key string) string {
	sum := sha256.Sum256([]byte(owner + "\x00" + key))
	return hex.EncodeToString(sum[:])
}
func (j *sessionCommandJournal) run(ctx context.Context, owner, method string, p sessionToolArgs, fn func() (any, error), initialFields ...map[string]any) (any, error) {
	id := sessionCommandID(owner, p.Key)
	fingerprint := sessionCommandFingerprint(method, p)
	initial := map[string]any{"status": "dispatch_unconfirmed", "idempotencyKey": p.Key}
	if method == sessiontools.Start {
		initial["sessionId"] = sessionCommandSessionID(owner, p.Key)
	}
	for _, fields := range initialFields {
		for k, v := range fields {
			initial[k] = v
		}
	}
	raw, _ := json.Marshal(initial)
	record := sessionCommandRecord{Fingerprint: fingerprint, Result: raw, Error: codeCommandInProgress, CreatedAt: j.now()}
	claimed := false
	if j.pg != nil {
		_, err := j.pg.db.ExecContext(ctx, `INSERT INTO session_tool_commands (command_id,fingerprint,result,error_code,owner_hash,created_at) VALUES (?,?,?,?,?,?)`, id, fingerprint, string(raw), record.Error, ownerHash(owner), record.CreatedAt)
		if err == nil {
			claimed = true
		} else if e, ok := err.(*mysql.MySQLError); !ok || e.Number != 1062 {
			return nil, fmt.Errorf("command_journal_unavailable")
		}
		if !claimed {
			if err := j.pg.db.QueryRowContext(ctx, `SELECT fingerprint,result,error_code,created_at FROM session_tool_commands WHERE command_id=?`, id).Scan(&record.Fingerprint, &record.Result, &record.Error, &record.CreatedAt); err != nil {
				return nil, fmt.Errorf("command_journal_unavailable")
			}
		}
	} else {
		j.mu.Lock()
		if j.records == nil {
			j.records = make(map[string]sessionCommandRecord)
		}
		if old, ok := j.records[id]; ok {
			record = old
		} else {
			if len(j.records) >= 10000 {
				j.mu.Unlock()
				return nil, fmt.Errorf("command_journal_full")
			}
			j.records[id] = record
			claimed = true
		}
		j.mu.Unlock()
	}
	if !claimed {
		if record.Fingerprint != fingerprint {
			return nil, fmt.Errorf("idempotency_conflict")
		}
		// A claim is not an outcome. This state is durable across relay instances;
		// even after a crash we cannot certify that the original operation ended.
		if record.Error == codeCommandInProgress {
			return nil, commandInProgressError()
		}
		markToolReplay(ctx, record.CreatedAt)
		if record.Error != "" {
			return nil, record.toolError()
		}
		return record.Result, nil
	}
	result, err := fn()
	retryableAdmission := err != nil && (err.Error() == errSessionStartRateLimited || err.Error() == codeActionConcurrencyFull || isNothingWrittenSubmitError(err.Error()))
	if err != nil && (retryableAdmission || isDerivedToolCall(ctx) && toolWroteNothing(err)) {
		// Both key kinds keep the existing admission exceptions. Additional proven
		// pre-effect failures are retryable only for derived calls. Naming never changes.
		if forgetErr := j.forget(ctx, id); forgetErr != nil && isDerivedToolCall(ctx) {
			return nil, journalToolError{code: err.Error(), text: mcpErrorText(err)}
		}
		return nil, err
	}
	if err != nil {
		record.Error = err.Error()
		payload := map[string]any{"errorText": mcpErrorText(err)}
		var plugin pluginToolError
		if errors.As(err, &plugin) {
			record.Error = actionToolErrorCode(err)
			payload["errorDetail"] = actionToolErrorDetail(err)
		}
		record.Result, _ = json.Marshal(payload)
	} else {
		record.Error = ""
		record.Result, _ = json.Marshal(result)
	}
	if j.pg != nil {
		// The claim remains unknown if final persistence fails. Never dispatch again.
		if _, e := j.pg.db.ExecContext(ctx, `UPDATE session_tool_commands SET result=?,error_code=? WHERE command_id=?`, string(record.Result), record.Error, id); e != nil {
			return initial, nil
		}
	} else {
		j.mu.Lock()
		j.records[id] = record
		j.mu.Unlock()
	}
	return result, err
}

// consumeConfirm 把一张确认票记为已用。只有这次真正插入成功才返回 nil：已经在账上回 ErrConfirmUsed，
// 写不进返回错误。与命令账本同表同保留期；前缀让它和账号自带的幂等键不在同一个编号空间。
func (j *sessionCommandJournal) consumeConfirm(ctx context.Context, owner, jti string) error {
	if jti == "" {
		return ext.ErrConfirmInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id := sessionCommandID("device-confirm", jti)
	record := sessionCommandRecord{Fingerprint: "device-confirm", Result: json.RawMessage("{}"), CreatedAt: j.now()}
	if j.pg != nil {
		_, err := j.pg.db.ExecContext(ctx, `INSERT INTO session_tool_commands (command_id,fingerprint,result,error_code,owner_hash,created_at) VALUES (?,?,?,?,?,?)`, id, record.Fingerprint, string(record.Result), "", ownerHash(owner), record.CreatedAt)
		if e, ok := errors.AsType[*mysql.MySQLError](err); ok && e.Number == 1062 {
			return ext.ErrConfirmUsed
		}
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if _, used := j.records[id]; used {
		return ext.ErrConfirmUsed
	}
	if j.records == nil {
		j.records = make(map[string]sessionCommandRecord)
	}
	if len(j.records) >= 10000 {
		return errors.New("command_journal_full")
	}
	j.records[id] = record
	return nil
}

// forget 撤销一条还没产生任何副作用的命令认领，让同一个命令号可以重新执行。
func (j *sessionCommandJournal) forget(ctx context.Context, id string) error {
	if j.pg != nil {
		_, err := j.pg.db.ExecContext(ctx, `DELETE FROM session_tool_commands WHERE command_id=?`, id)
		return err
	}
	j.mu.Lock()
	delete(j.records, id)
	j.mu.Unlock()
	return nil
}

// Command receipts had no finite expiry. The host selected a seven-day fallback;
// confirmed agent previews currently replay for only 24 hours (agentPreviewResultTTL).
const sessionCommandRetention = 7 * 24 * time.Hour

func (j *sessionCommandJournal) prune(ctx context.Context, now time.Time) error {
	if j == nil || j.pg == nil {
		return nil
	}
	for {
		result, err := j.pg.db.ExecContext(ctx, `DELETE FROM session_tool_commands WHERE created_at<? LIMIT 1000`, now.Add(-sessionCommandRetention))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n < 1000 {
			return nil
		}
	}
}

// lookup does not claim a new command. Restart retries consult it before loading
// an expiring preview, then verify the exact same credential-bound fingerprint.
func (j *sessionCommandJournal) lookup(ctx context.Context, id string) (sessionCommandRecord, bool, error) {
	if j.pg != nil {
		var r sessionCommandRecord
		err := j.pg.db.QueryRowContext(ctx, `SELECT fingerprint,result,error_code,created_at FROM session_tool_commands WHERE command_id=?`, id).Scan(&r.Fingerprint, &r.Result, &r.Error, &r.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return r, false, nil
		}
		return r, err == nil, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	r, ok := j.records[id]
	return r, ok, nil
}
func sessionCommandFingerprint(method string, p sessionToolArgs) string {
	canonicalArgs := p
	canonicalArgs.LaneSnapshot = nil
	canonical, _ := json.Marshal(canonicalArgs)
	sum := sha256.Sum256(append([]byte(method+"\x00"), canonical...))
	return hex.EncodeToString(sum[:])
}

const codeCommandInProgress = "command_in_progress"

func commandInProgressError() error {
	return hintedError{code: codeCommandInProgress, hint: "同样内容正在处理，请稍后重试；原调用尚未确认结束时，不要换键重复执行。"}
}

// Failure text lives in the existing JSON result, independently of its stable
// error code. Legacy rows without errorText still replay their original code.
func (r sessionCommandRecord) toolError() error {
	if r.Error == codeCommandInProgress {
		return commandInProgressError()
	}
	var payload struct {
		Text   string          `json:"errorText"`
		Detail json.RawMessage `json:"errorDetail"`
	}
	_ = json.Unmarshal(r.Result, &payload)
	if payload.Text == "" {
		payload.Text = r.Error
	}
	return journalToolError{code: r.Error, text: payload.Text, detail: payload.Detail}
}
