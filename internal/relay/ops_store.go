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
		Retention: "Kept for 180 days, except one credential-free default-install receipt per plugin and member until account deletion.",
		Note:      "Durable operation history and concurrent approval state.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "bot_http.go", Kind: dbpolicy.CrossRead, Note: "Automation run detail and deletion preview read the run's ops confirmations."},
			{File: "addon_exec.go", Kind: dbpolicy.CrossMerge, Note: "Merge the plugin's reconciliation result and clear retained arguments after cleanup."},
		},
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
	AppInstallID                                      string
	AskerCredential, AskerName                        string
	AddonVersion                                      string
	PreviewHash, ApproverKind, Status, Code           string
	DecidedBy                                         string
	Preview, Result                                   json.RawMessage
	ArgsCT                                            []byte
	retainArgs                                        bool
	CreatedAt, DecidedAt, FinishedAt, ExpiresAt       int64
	// Set on flow calls only: the run, the lease generation that may send it and
	// when it was sent.
	FlowRunID             string
	FlowEpoch, FlowSentAt int64
}

const opsCallColumns = "id,owner,member,scope,scope_id,service_id,tool,risk,session_id,action_id,via,args_sha,idem_key,preview_hash,preview_json,approver_kind,status,code,result_json,args_ct,created_at_ms,decided_at_ms,decided_by,finished_at_ms,expires_at_ms,addon_version,app_install_id,flow_run_id,flow_epoch,flow_sent_at_ms"

func scanOpsCall(row interface{ Scan(...any) error }) (opsCall, error) {
	var call opsCall
	var session, action, idem, hash, kind, code, decider, addonVersion sql.NullString
	var appInstallID sql.NullString
	var decided, finished, expires, sent sql.NullInt64
	var preview, result []byte
	err := row.Scan(&call.ID, &call.Owner, &call.Member, &call.Scope, &call.ScopeID, &call.ServiceID, &call.Tool, &call.Risk,
		&session, &action, &call.Via, &call.ArgsSHA, &idem, &hash, &preview, &kind, &call.Status, &code, &result, &call.ArgsCT,
		&call.CreatedAt, &decided, &decider, &finished, &expires, &addonVersion, &appInstallID,
		&call.FlowRunID, &call.FlowEpoch, &sent)
	call.FlowSentAt = sent.Int64
	call.AddonVersion, call.AppInstallID = addonVersion.String, appInstallID.String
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

func lockPendingOpsCallsTx(ctx context.Context, tx *sql.Tx, serviceID string) ([]opsCall, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE service_id=? AND status='awaiting_confirmation' ORDER BY id FOR UPDATE`, serviceID)
	return mcpRows(rows, err, scanOpsCall)
}

// lockPendingAppOpsCallsTx locks the calls an application is still waiting on:
// one member's, or everyone's when member is empty.
func lockPendingAppOpsCallsTx(ctx context.Context, tx *sql.Tx, installID, member string) ([]opsCall, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE app_install_id=? AND status='awaiting_confirmation' AND (?='' OR member=?) ORDER BY id FOR UPDATE`, installID, member, member)
	return mcpRows(rows, err, scanOpsCall)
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
	_, err := db.ExecContext(ctx, "INSERT INTO ops_calls ("+opsCallColumns+") VALUES ("+mcpSQLSlots(30)+")",
		call.ID, call.Owner, call.Member, call.Scope, call.ScopeID, call.ServiceID, call.Tool, call.Risk,
		mcpNullableString(call.SessionID), mcpNullableString(call.ActionID), call.Via, call.ArgsSHA, mcpNullableString(call.IdemKey),
		mcpNullableString(call.PreviewHash), []byte(call.Preview), mcpNullableString(call.ApproverKind), call.Status, mcpNullableString(call.Code),
		[]byte(call.Result), call.ArgsCT, call.CreatedAt, nil, nil, opsTimestamp(call.FinishedAt), opsTimestamp(call.ExpiresAt), mcpNullableString(call.AddonVersion),
		call.AppInstallID, call.FlowRunID, call.FlowEpoch, opsTimestamp(call.FlowSentAt))
	return err
}

// addFlowCreatedTx merges what a result says it created into a locked flow call.
// Nothing already known is dropped and nothing is listed twice.
func addFlowCreatedTx(ctx context.Context, tx *sql.Tx, id string, created []flowCreated) error {
	if len(created) == 0 {
		return nil
	}
	var stored []byte
	if err := tx.QueryRowContext(ctx, "SELECT flow_created FROM ops_calls WHERE id=?", id).Scan(&stored); err != nil {
		return err
	}
	var all []flowCreated
	if len(stored) > 0 {
		if err := json.Unmarshal(stored, &all); err != nil {
			return err
		}
	}
	for _, item := range created {
		if !slices.Contains(all, item) {
			all = append(all, item)
		}
	}
	body, err := json.Marshal(all)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE ops_calls SET flow_created=? WHERE id=?", body, id)
	return err
}

func setFlowOutputTx(ctx context.Context, tx *sql.Tx, id string, output []byte) error {
	_, err := tx.ExecContext(ctx, "UPDATE ops_calls SET flow_output=? WHERE id=?", output, id)
	return err
}

func (s opsCallStore) addonDefaultInstalled(ctx context.Context, member, service string) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ops_calls WHERE service_id=? AND member=? AND tool=?)`,
		service, member, addonDefaultInstallOp).Scan(&found)
	return found, err
}

func opsTimestamp(ms int64) sql.NullInt64 { return sql.NullInt64{Int64: ms, Valid: ms != 0} }

func (s opsCallStore) exactCall(ctx context.Context, call opsCall) (opsCall, error) {
	return scanOpsCall(s.db.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=? AND idem_key=? AND app_install_id=?
		ORDER BY created_at_ms DESC,id DESC LIMIT 1`, call.ServiceID, call.Member, call.Tool, call.ArgsSHA, call.IdemKey, call.AppInstallID))
}

// appCallByKey is the application idempotency scope: account, initiating
// installation and a non-empty key. It deliberately ignores tool and arguments
// so the same key with a different payload is detected instead of opening a
// second call.
func (s opsCallStore) appCallByKey(ctx context.Context, call opsCall) (opsCall, error) {
	return scanOpsCall(s.db.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE member=? AND app_install_id=? AND idem_key=?
		ORDER BY created_at_ms DESC,id DESC LIMIT 1`, call.Member, call.AppInstallID, call.IdemKey))
}

func appCallByKeyTx(ctx context.Context, tx *sql.Tx, call opsCall) (opsCall, error) {
	return scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE member=? AND app_install_id=? AND idem_key=?
		ORDER BY created_at_ms DESC,id DESC LIMIT 1`, call.Member, call.AppInstallID, call.IdemKey))
}

func opsAppCallMatches(existing, call opsCall) bool {
	return existing.ServiceID == call.ServiceID && existing.Tool == call.Tool && existing.ArgsSHA == call.ArgsSHA
}

// opsEquivalentCall answers a replay of the same key with its call, settled or
// not for non-application sources. A different key only joins a call still in
// flight: a settled call is never handed back as the result of a new request.
// Application calls never join cards across keys and never share cards with
// agent or web calls, so this query excludes application rows. Nothing joins a
// flow call either: the run that sends it owns it.
func opsEquivalentCall(ctx context.Context, tx *sql.Tx, call opsCall) (opsCall, error) {
	return scanOpsCall(tx.QueryRowContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=? AND idem_key IS NOT NULL AND app_install_id='' AND via<>'flow'
		AND (idem_key=? OR (created_at_ms>=? AND status IN ('awaiting_confirmation','confirmed','running')
			AND (tool<>'kite.set_policy' OR status='awaiting_confirmation')))
		ORDER BY (idem_key=?) DESC, created_at_ms DESC, id DESC LIMIT 1`,
		call.ServiceID, call.Member, call.Tool, call.ArgsSHA, call.IdemKey,
		call.CreatedAt-opsApprovalTTL.Milliseconds(), call.IdemKey))
}

// priorUnknown 看同参数最近一次下发过的调用是不是结果未知；没下发过的记录不能盖掉它。
func (s opsCallStore) priorUnknown(ctx context.Context, call opsCall) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT status='unknown' FROM ops_calls
		WHERE service_id=? AND member=? AND tool=? AND args_sha=? AND app_install_id=?
		AND status NOT IN ('awaiting_confirmation','rejected','expired','stale','denied')
		AND (via<>'flow' OR flow_sent_at_ms IS NOT NULL)
		ORDER BY created_at_ms DESC, id DESC LIMIT 1), FALSE)`,
		call.ServiceID, call.Member, call.Tool, call.ArgsSHA, call.AppInstallID).Scan(&found)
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
	result, err := writer.ExecContext(ctx, `UPDATE ops_calls SET status=?,code=?,result_json=?,args_ct=IF(?,args_ct,NULL),finished_at_ms=?
		WHERE id=? AND status=?`, call.Status, mcpNullableString(call.Code), []byte(call.Result), call.retainArgs, call.FinishedAt, call.ID, from)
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
	InstallID string `json:"installId"`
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

// flowRunCreated lists what a run's calls on one connection say they created,
// by the tool that said so.
func (s opsCallStore) flowRunCreated(ctx context.Context, runID, serviceID string) (map[string][]flowCreated, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tool,flow_created FROM ops_calls
		WHERE flow_run_id=? AND service_id=? AND via='flow' AND flow_created IS NOT NULL`, runID, serviceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string][]flowCreated{}
	for rows.Next() {
		var tool string
		var raw []byte
		var created []flowCreated
		if err := rows.Scan(&tool, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			return nil, err
		}
		out[tool] = append(out[tool], created...)
	}
	return out, rows.Err()
}

// flowRunSpent adds up the quoted worst case of a run's cost calls that may have
// made something: all that left, but those known to have created nothing.
func (s opsCallStore) flowRunSpent(ctx context.Context, runID string) (spent int64, unknown map[string]bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status,COALESCE(idem_key,''),preview_json FROM ops_calls
		WHERE flow_run_id=? AND via='flow' AND risk='cost' AND status IN ('running','unknown','succeeded')`, runID)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = rows.Close() }()
	unknown = map[string]bool{}
	for rows.Next() {
		var status, key string
		var raw []byte
		var preview opsStoredPreview
		if err := rows.Scan(&status, &key, &raw); err != nil {
			return 0, nil, err
		}
		if err := json.Unmarshal(raw, &preview); err != nil {
			return 0, nil, err
		}
		spent += preview.FlowWorst
		unknown[key] = status == "unknown"
	}
	return spent, unknown, rows.Err()
}
