package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

const (
	opsApprovalTTL = 24 * time.Hour
	opsRunTTL      = 2 * time.Minute
	opsRetention   = 180 * 24 * time.Hour
	opsPageSize    = 50
)

func init() {
	dbpolicy.Register(dbpolicy.Table{
		Name: "ops_calls", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine,
		Retention: "Kept for 180 days.", Note: "Durable operation history and concurrent approval state.",
		CrossCut: []dbpolicy.CrossRef{{File: "bot_http.go", Kind: dbpolicy.CrossRead, Note: "Automation run detail and deletion preview read the run's ops confirmations."}},
	})
	dbpolicy.Register(dbpolicy.Table{
		Name: "ops_call_decisions", Class: dbpolicy.Direct, Home: "mcp", Reason: dbpolicy.StateMachine,
		Retention: "Deleted with the operation.", Note: "One durable operation links the cards for all approvers.",
		CrossCut: []dbpolicy.CrossRef{{File: "bot_http.go", Kind: dbpolicy.CrossRead, Note: "Automation run detail reads the owner's card for each ops confirmation."}},
	})
}

type opsCallStore struct{ db *sql.DB }

type opsCall struct {
	ID, Owner, Member, ScopeID, ServiceID, Tool, Risk string
	Scope                                             wire.MCPSource
	SessionID, ActionID, Via, ArgsSHA, IdemKey        string
	AskerCredential                                   string
	PreviewHash, ApproverKind, Status, Code           string
	DecidedBy                                         string
	Preview, Result                                   json.RawMessage
	ArgsCT                                            []byte
	CreatedAt, DecidedAt, FinishedAt, ExpiresAt       int64
}

const opsCallColumns = "id,owner,member,scope,scope_id,service_id,tool,risk,session_id,action_id,via,args_sha,idem_key,preview_hash,preview_json,approver_kind,status,code,result_json,args_ct,created_at_ms,decided_at_ms,decided_by,finished_at_ms,expires_at_ms"

func scanOpsCall(row interface{ Scan(...any) error }) (opsCall, error) {
	var call opsCall
	var session, action, idem, hash, kind, code, decider sql.NullString
	var decided, finished, expires sql.NullInt64
	var preview, result []byte
	err := row.Scan(&call.ID, &call.Owner, &call.Member, &call.Scope, &call.ScopeID, &call.ServiceID, &call.Tool, &call.Risk,
		&session, &action, &call.Via, &call.ArgsSHA, &idem, &hash, &preview, &kind, &call.Status, &code, &result, &call.ArgsCT,
		&call.CreatedAt, &decided, &decider, &finished, &expires)
	call.SessionID, call.ActionID, call.IdemKey, call.PreviewHash = session.String, action.String, idem.String, hash.String
	call.ApproverKind, call.Code, call.DecidedBy = kind.String, code.String, decider.String
	call.DecidedAt, call.FinishedAt, call.ExpiresAt = decided.Int64, finished.Int64, expires.Int64
	call.Preview, call.Result = preview, result
	return call, err
}

func (s opsCallStore) get(ctx context.Context, id string) (opsCall, error) {
	return scanOpsCall(s.db.QueryRowContext(ctx, "SELECT "+opsCallColumns+" FROM ops_calls WHERE id=?", id))
}

func lockOpsCallTx(ctx context.Context, tx *sql.Tx, id string) (opsCall, error) {
	return scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+" FROM ops_calls WHERE id=? FOR UPDATE", id))
}

func opsCallForDecisionTx(ctx context.Context, tx *sql.Tx, decisionID string) (string, error) {
	var callID string
	err := tx.QueryRowContext(ctx, "SELECT call_id FROM ops_call_decisions WHERE decision_id=?", decisionID).Scan(&callID)
	return callID, err
}

const opsLinkedDecisionIDsSQL = "SELECT decision_id FROM ops_call_decisions WHERE call_id=ops_calls.id"

func (s mcpStore) deleteOpsCalls(ctx context.Context, selectIDs string, args ...any) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectIDs, args...)
		ids, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (any, error) {
			var id string
			err := row.Scan(&id)
			return id, err
		})
		if err != nil || len(ids) == 0 {
			return err
		}
		whereIDs := " IN (" + mcpSQLSlots(len(ids)) + ")"
		if _, err := tx.ExecContext(ctx, "DELETE FROM ops_call_decisions WHERE call_id"+whereIDs, ids...); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM ops_calls WHERE id"+whereIDs, ids...)
		return err
	})
}

func insertOpsCall(ctx context.Context, db mcpSQLWriter, call opsCall) error {
	_, err := db.ExecContext(ctx, "INSERT INTO ops_calls ("+opsCallColumns+") VALUES ("+mcpSQLSlots(25)+")",
		call.ID, call.Owner, call.Member, call.Scope, call.ScopeID, call.ServiceID, call.Tool, call.Risk,
		mcpNullableString(call.SessionID), mcpNullableString(call.ActionID), call.Via, call.ArgsSHA, mcpNullableString(call.IdemKey),
		mcpNullableString(call.PreviewHash), []byte(call.Preview), mcpNullableString(call.ApproverKind), call.Status, mcpNullableString(call.Code),
		[]byte(call.Result), call.ArgsCT, call.CreatedAt, nil, nil, opsTimestamp(call.FinishedAt), opsTimestamp(call.ExpiresAt))
	return err
}

func opsTimestamp(ms int64) sql.NullInt64 { return sql.NullInt64{Int64: ms, Valid: ms != 0} }

func (s opsCallStore) exactCall(ctx context.Context, call opsCall) (opsCall, error) {
	return scanOpsCall(s.db.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=? AND idem_key=?
		ORDER BY created_at_ms DESC,id DESC LIMIT 1`, call.ServiceID, call.Member, call.Tool, call.ArgsSHA, call.IdemKey))
}

// opsRepeatableWrites 是做完之后还会再做一次的写操作（开机、停机、改设置、增删记录）。
// 不在这里的写操作按「重复执行会多建一份或多花一份钱」处理：成功过的记录在确认时限内仍认回。
var opsRepeatableWrites = map[string][]string{
	"aliyun":     {"ensure_network", "stop_server", "start_server", "release_server", "sync_ingress_profile", "associate_eip"},
	"volcengine": {"ensure_network", "stop_server", "start_server", "release_server"},
	"cloudflare": {"create_dns_record", "update_dns_record", "delete_dns_record", "set_ssl_mode", "set_always_use_https",
		"set_origin_pull", "revoke_origin_certificate"},
	"postmark": {"create_domain", "verify_dkim", "verify_return_path", "delete_domain"},
}

// opsEquivalentCall 找应当认回的旧调用：同一幂等键总是认回原来那条；否则只认确认时限内同参数、仍有效的记录。
// 可以再做一次的操作结束后不再认回，只认还在等确认或正在执行的，免得出两张卡、发两次。
func opsEquivalentCall(ctx context.Context, tx *sql.Tx, catalogID string, call opsCall) (opsCall, error) {
	pendingOnly := call.Tool == opsPolicyTool || slices.Contains(opsRepeatableWrites[catalogID], call.Tool)
	return scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=? AND idem_key IS NOT NULL
		AND (idem_key=? OR (created_at_ms>=? AND status NOT IN ('stale','expired','unknown','rejected','denied')
			AND (NOT ? OR status IN ('awaiting_confirmation','confirmed','running'))))
		ORDER BY (idem_key=?) DESC, created_at_ms DESC, id DESC LIMIT 1`,
		call.ServiceID, call.Member, call.Tool, call.ArgsSHA, call.IdemKey,
		call.CreatedAt-opsApprovalTTL.Milliseconds(), pendingOnly, call.IdemKey))
}

func (s opsCallStore) priorUnknown(ctx context.Context, call opsCall) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT status='unknown' FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=?
		ORDER BY created_at_ms DESC, id DESC LIMIT 1), FALSE)`,
		call.ServiceID, call.Member, call.Tool, call.ArgsSHA).Scan(&found)
	return found, err
}

func (s opsCallStore) claim(ctx context.Context, tx *sql.Tx, call opsCall, actor string, now int64, status string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE ops_calls SET status=?, decided_at_ms=?, decided_by=?,
		args_ct=IF(?='rejected',NULL,args_ct), finished_at_ms=IF(?='rejected',?,NULL)
		WHERE id=? AND status='awaiting_confirmation' AND expires_at_ms>?`,
		status, now, actor, status, status, now, call.ID, now)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		return false, err
	}
	lockedAt := time.Now().UTC()
	if call.ExpiresAt <= lockedAt.UnixMilli() {
		return false, mcpFailure("ops_call_expired", "")
	}
	decisionID, err := opsDecisionForApprover(ctx, tx, call.ID, actor)
	if err == nil {
		pending, err := pendingOpsApprovalTx(ctx, tx, decisionID, actor, lockedAt)
		if err != nil || pending {
			return pending, err
		}
		return false, mcpFailure("ops_call_settled", "")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if call.Via == "web" && call.ApproverKind == "self" && call.Owner == actor {
		ids, err := opsDecisionIDs(ctx, tx, call.ID)
		if err != nil || len(ids) == 0 {
			return err == nil, err
		}
	}
	return false, mcpFailure("ops_call_settled", "")
}

func (s opsCallStore) receipt(ctx context.Context, call opsCall, from string) error {
	return settleOpsCall(ctx, s.db, call, from)
}

func settleOpsCall(ctx context.Context, writer mcpSQLWriter, call opsCall, from string) error {
	result, err := writer.ExecContext(ctx, `UPDATE ops_calls SET status=?,code=?,result_json=?,args_ct=NULL,finished_at_ms=?
		WHERE id=? AND status=?`, call.Status, mcpNullableString(call.Code), []byte(call.Result), call.FinishedAt, call.ID, from)
	return mcpRequireWrite(result, err)
}

func (s opsCallStore) listDecisions(ctx context.Context, id string) ([]string, error) {
	return opsDecisionIDs(ctx, s.db, id)
}

func opsDecisionIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT decision_id FROM ops_call_decisions WHERE call_id=? ORDER BY decision_id`, id)
	return mcpRows(rows, err, func(row interface{ Scan(...any) error }) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}

func (s opsCallStore) decisionFor(ctx context.Context, callID, actor string) (string, error) {
	return opsDecisionForApprover(ctx, s.db, callID, actor)
}

func opsDecisionForApprover(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, callID, actor string) (string, error) {
	var id string
	err := q.QueryRowContext(ctx, "SELECT decision_id FROM ops_call_decisions WHERE call_id=? AND approver=?", callID, actor).Scan(&id)
	return id, err
}

func (s opsCallStore) approver(ctx context.Context, callID, actor string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ops_call_decisions WHERE call_id=? AND approver=?)`, callID, actor).Scan(&found)
	return found, err
}

// outcomeCard 是这次调用的结局该经哪张卡送：发起人自己的那张，没有就取编号最小的一张。
func (s opsCallStore) outcomeCard(ctx context.Context, callID, member string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT decision_id FROM ops_call_decisions WHERE call_id=? ORDER BY approver<>?, decision_id LIMIT 1`, callID, member).Scan(&id)
	return id, err
}

type opsFilters struct {
	ServiceID string `json:"serviceId"`
	Member    string `json:"member"`
	SessionID string `json:"sessionId"`
	ActionID  string `json:"actionId"`
	Since     string `json:"since"`
	Cursor    string `json:"cursor"`
}

func (s opsCallStore) list(ctx context.Context, access ext.AuditQuery, filters opsFilters, since int64, before opsCall) ([]opsCall, error) {
	where := []string{"1=1"}
	var args []any
	if access.Scoped {
		actors := append([]string{access.Actor}, access.AllowedActors...)
		where = append(where, "(member IN ("+mcpSQLSlots(len(actors))+") OR (scope IN ('team','org') AND scope_id IN ("+mcpSQLSlots(max(1, len(access.AllowedTargets)))+")))")
		for _, actor := range actors {
			args = append(args, actor)
		}
		if len(access.AllowedTargets) == 0 {
			args = append(args, nil)
		}
		for _, target := range access.AllowedTargets {
			args = append(args, target)
		}
	} else if access.Actor != "" {
		where = append(where, "member=?")
		args = append(args, access.Actor)
	}
	for _, filter := range []struct{ column, value string }{
		{"service_id", filters.ServiceID}, {"member", filters.Member}, {"session_id", filters.SessionID}, {"action_id", filters.ActionID},
	} {
		if filter.value != "" {
			where = append(where, filter.column+"=?")
			args = append(args, filter.value)
		}
	}
	if since != 0 {
		where = append(where, "created_at_ms>=?")
		args = append(args, since)
	}
	if before.ID != "" {
		where = append(where, "(created_at_ms<? OR (created_at_ms=? AND id<?))")
		args = append(args, before.CreatedAt, before.CreatedAt, before.ID)
	}
	args = append(args, opsPageSize+1)
	rows, err := s.db.QueryContext(ctx, "SELECT "+opsCallColumns+" FROM ops_calls WHERE "+strings.Join(where, " AND ")+" ORDER BY created_at_ms DESC,id DESC LIMIT ?", args...)
	return mcpRows(rows, err, scanOpsCall)
}
