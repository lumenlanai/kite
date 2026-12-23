package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// These additive migrations have auto-commit windows before the ledger
// write. Keep their exact contract separate from historical/data migrations.
// Each column/index is its own resumable DDL. 8.0.13 supports INSTANT for the
// appended ordinary columns and INPLACE/LOCK=NONE for virtual columns/indexes.
type closureDDLStep struct {
	table, name, columnType, expression, clause string
	nullable, unique                            bool
	defaultVal                                  sql.NullString
	indexColumns                                []string
}

// ddlExec's production backoff is 1,2,3,4,5,... seconds. Include all retries
// before choosing the outer startup execution timeout. A caller may still
// cancel earlier; cancellation must not make a fresh short-context opener fail
// before it has attempted any DDL.
func closureDDLLockBudget(wait int32, attempts int) time.Duration {
	budget := time.Duration(wait) * time.Second * time.Duration(attempts)
	for i := 1; i < attempts; i++ {
		budget += min(time.Duration(i)*time.Second, 5*time.Second)
	}
	return budget
}

func (p *MySQLStore) migrateClosureDDL(ctx context.Context, name string, steps []closureDDLStep, recorded bool) error {
	// Check every existing component before changing anything. A wrong same-name
	// object is never treated as an already-applied DDL (including 1060/1061).
	missing := make([]bool, len(steps))
	lastOrdinal := map[string]int{}
	missingColumn := map[string]bool{}
	for i, step := range steps {
		present, ordinal, err := p.inspectClosureDDL(ctx, step)
		if err != nil {
			return fmt.Errorf("migration %s schema mismatch at %s.%s: %w", name, step.table, step.name, err)
		}
		if !present && recorded {
			return fmt.Errorf("migration %s physical schema mismatch at %s.%s: missing", name, step.table, step.name)
		}
		missing[i] = !present
		if len(step.indexColumns) == 0 {
			if !present {
				missingColumn[step.table] = true
				continue
			}
			if missingColumn[step.table] || (lastOrdinal[step.table] != 0 && ordinal != lastOrdinal[step.table]+1) {
				return fmt.Errorf("migration %s schema mismatch at %s.%s: column order", name, step.table, step.name)
			}
			lastOrdinal[step.table] = ordinal
		}
	}
	missingCount := 0
	for _, absent := range missing {
		if absent {
			missingCount++
		}
	}
	// A recorded/fully-applied migration only validates shape (and possibly
	// repairs its ledger). It needs no DDL lock budget or startup deadline.
	if missingCount == 0 {
		return nil
	}
	wait, attempts := migrateDDLLockWaitSeconds(), migrateDDLRetryAttempts()
	lockBudget := closureDDLLockBudget(wait, attempts)
	// Index construction is allowed 30 minutes per step beyond its lock budget.
	// This bounds startup without confusing execution time with MDL wait time.
	outer := time.Duration(missingCount)*(lockBudget+30*time.Minute) + time.Minute
	if outer <= lockBudget {
		return fmt.Errorf("migration %s: startup timeout must exceed DDL lock/retry/backoff budget %s", name, lockBudget)
	}
	ctx, cancel := context.WithTimeout(ctx, outer)
	defer cancel()
	p.ddlLockWaitSeconds.Store(wait)
	defer p.ddlLockWaitSeconds.Store(0)
	for i, step := range steps {
		if !missing[i] {
			continue
		}
		if _, err := p.ddlExec(ctx, step.statement()); err != nil {
			return fmt.Errorf("exec migration %s %s.%s: %w", name, step.table, step.name, err)
		}
		present, ordinal, err := p.inspectClosureDDL(ctx, step)
		if err != nil || !present {
			return fmt.Errorf("validate migration %s %s.%s: present=%t error=%v", name, step.table, step.name, present, err)
		}
		if len(step.indexColumns) == 0 {
			if lastOrdinal[step.table] != 0 && ordinal != lastOrdinal[step.table]+1 {
				return fmt.Errorf("migration %s schema mismatch at %s.%s: column order", name, step.table, step.name)
			}
			lastOrdinal[step.table] = ordinal
		}
	}
	return nil
}

func (p *MySQLStore) inspectClosureDDL(ctx context.Context, step closureDDLStep) (bool, int, error) {
	if len(step.indexColumns) > 0 {
		present, exact, detail, err := p.inspectIndex(ctx, step.table, step.name, step.indexColumns, step.unique)
		if err != nil || !present {
			return present, 0, err
		}
		if !exact {
			return true, 0, fmt.Errorf("index definition: %s", detail)
		}
		// inspectIndex checks sequence/uniqueness/prefix/type; also reject descending
		// or invisible indexes, which do not match the shipped CREATE definition.
		var drift int
		err = p.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema=DATABASE() AND table_name=? AND index_name=? AND (COLLATION <> 'A' OR IS_VISIBLE <> 'YES')`, step.table, step.name).Scan(&drift)
		if err != nil {
			return true, 0, err
		}
		if drift != 0 {
			return true, 0, fmt.Errorf("index direction or visibility")
		}
		return true, 0, nil
	}
	var def mysqlColumnDefinition
	var ordinal int
	var extra, expression string
	err := p.db.QueryRowContext(ctx, `SELECT COLUMN_NAME,COLUMN_TYPE,IS_NULLABLE,COLUMN_DEFAULT,ORDINAL_POSITION,EXTRA,GENERATION_EXPRESSION FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name=? AND column_name=?`, step.table, step.name).Scan(&def.name, &def.columnType, &def.nullable, &def.defaultVal, &ordinal, &extra, &expression)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	wantExtra := ""
	if step.expression != "" {
		wantExtra = "VIRTUAL GENERATED"
	}
	// 8.0.13 reports escaped quotes around charset-introduced JSON paths.
	// Normalize representation before the case-sensitive path check; changing
	// '$.view.at' to '$.view.AT' must still fail closed.
	expression = strings.ReplaceAll(expression, "\\'", "'")
	if !exactColumn(def, step.columnType, step.nullable) || def.defaultVal != step.defaultVal || !strings.EqualFold(extra, wantExtra) || (normalizeMySQLGenerationExpression(expression) != normalizeMySQLGenerationExpression(step.expression) || (step.expression != "" && !strings.Contains(expression, "'$.view.at'"))) {
		return true, ordinal, fmt.Errorf("column type=%s nullable=%s default=%v extra=%s generation=%s", def.columnType, def.nullable, def.defaultVal, extra, expression)
	}
	return true, ordinal, nil
}

func (s closureDDLStep) statement() string {
	return "ALTER TABLE `" + s.table + "` " + s.clause
}

func closureDDLPlan(name string) ([]closureDDLStep, bool) {
	switch name {
	case "0228_delivery_contract.sql":
		return []closureDDLStep{
			{table: "session_deliveries", name: "when_busy", columnType: "varchar(16)", nullable: false, defaultVal: sql.NullString{String: "queue", Valid: true}, expression: "", clause: "ADD COLUMN when_busy VARCHAR(16) NOT NULL DEFAULT 'queue', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "on_question", columnType: "varchar(16)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN on_question VARCHAR(16) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_delivery", columnType: "tinyint", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, expression: "", clause: "ADD COLUMN initial_delivery BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "waiting_since", columnType: "datetime(6)", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN waiting_since DATETIME(6) NULL, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "delivery_attempt", columnType: "int", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, expression: "", clause: "ADD COLUMN delivery_attempt INT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "blocked_by", columnType: "varchar(191)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN blocked_by VARCHAR(191) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "delivery_via", columnType: "varchar(16)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN delivery_via VARCHAR(16) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_seq", columnType: "int", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN initial_seq INT NULL, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_legacy", columnType: "tinyint", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, expression: "", clause: "ADD COLUMN initial_legacy BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_start_claimed", columnType: "tinyint", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, expression: "", clause: "ADD COLUMN initial_start_claimed BOOLEAN NOT NULL DEFAULT FALSE, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "withdraw_status", columnType: "varchar(32)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN withdraw_status VARCHAR(32) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "withdraw_receipt", columnType: "varchar(32)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN withdraw_receipt VARCHAR(32) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_request_id", columnType: "varchar(191)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN initial_request_id VARCHAR(191) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "initial_machine_id", columnType: "varchar(191)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN initial_machine_id VARCHAR(191) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "delivery_revision", columnType: "bigint unsigned", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, expression: "", clause: "ADD COLUMN delivery_revision BIGINT UNSIGNED NOT NULL DEFAULT 0, ALGORITHM=INSTANT"},
			{table: "session_deliveries", name: "idx_delivery_initial_seq", unique: true, indexColumns: []string{"session_id", "initial_seq"}, clause: "ADD UNIQUE KEY idx_delivery_initial_seq (session_id, initial_seq), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "session_deliveries", name: "idx_delivery_initial_wait", unique: false, indexColumns: []string{"initial_delivery", "initial_legacy", "state", "outcome", "session_id"}, clause: "ADD KEY idx_delivery_initial_wait (initial_delivery, initial_legacy, state, outcome, session_id), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "session_deliveries", name: "idx_delivery_initial_start", unique: false, indexColumns: []string{"initial_delivery", "state", "created_at"}, clause: "ADD KEY idx_delivery_initial_start (initial_delivery, state, created_at), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "session_deliveries", name: "idx_delivery_initial_request", unique: false, indexColumns: []string{"initial_machine_id", "initial_request_id", "state"}, clause: "ADD KEY idx_delivery_initial_request (initial_machine_id, initial_request_id, state), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "session_deliveries", name: "idx_delivery_native_queue", unique: false, indexColumns: []string{"state", "outcome", "reason", "created_at"}, clause: "ADD KEY idx_delivery_native_queue (state, outcome, reason, created_at), ALGORITHM=INPLACE, LOCK=NONE"},
		}, true
	case "0357_machine_upgrade_wait_reasons.sql":
		return []closureDDLStep{
			{table: "machine_upgrade_waiting", name: "wait_reasons", columnType: "json", nullable: true, clause: "ADD COLUMN wait_reasons JSON NULL, ALGORITHM=INSTANT"},
			{table: "machine_upgrade_waiting", name: "last_wait_reasons", columnType: "json", nullable: true, clause: "ADD COLUMN last_wait_reasons JSON NULL, ALGORITHM=INSTANT"},
		}, true
	case "0359_addon_links.sql":
		return []closureDDLStep{
			{table: "mcp_services", name: "addon_install_id", columnType: "char(29)", nullable: true, clause: "ADD COLUMN addon_install_id CHAR(29) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_services", name: "ix_mcp_service_addon", indexColumns: []string{"addon_install_id"}, clause: "ADD KEY ix_mcp_service_addon (addon_install_id), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "skills", name: "addon_install_id", columnType: "char(29)", nullable: true, clause: "ADD COLUMN addon_install_id CHAR(29) NULL, ALGORITHM=INSTANT"},
			{table: "skills", name: "ix_skill_addon", indexColumns: []string{"addon_install_id"}, clause: "ADD KEY ix_skill_addon (addon_install_id), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "ops_calls", name: "addon_version", columnType: "varchar(64)", nullable: true, clause: "ADD COLUMN addon_version VARCHAR(64) NULL, ALGORITHM=INSTANT"},
		}, true
	case "0361_session_initial_ready_at.sql":
		return []closureDDLStep{
			{table: "session_deliveries", name: "initial_ready_at", columnType: "datetime(6)", nullable: true, clause: "ADD COLUMN initial_ready_at DATETIME(6) NULL, ALGORITHM=INSTANT"},
		}, true
	case "0229_machine_update_state.sql":
		return []closureDDLStep{
			{table: "machine_upgrade_waiting", name: "state", columnType: "varchar(16)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN state VARCHAR(16) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "machine_upgrade_waiting", name: "state_since", columnType: "datetime(6)", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN state_since DATETIME(6) NULL, ALGORITHM=INSTANT"},
			{table: "machine_upgrade_waiting", name: "scheduled_by", columnType: "varchar(191)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN scheduled_by VARCHAR(191) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
			{table: "machine_upgrade_waiting", name: "scheduled_until", columnType: "datetime(6)", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN scheduled_until DATETIME(6) NULL, ALGORITHM=INSTANT"},
			{table: "machine_upgrade_waiting", name: "schedule_run_id", columnType: "varchar(64)", nullable: false, defaultVal: sql.NullString{String: "", Valid: true}, expression: "", clause: "ADD COLUMN schedule_run_id VARCHAR(64) NOT NULL DEFAULT '', ALGORITHM=INSTANT"},
		}, true
	case "0230_session_archive_status.sql":
		return []closureDDLStep{
			{table: "session_archives", name: "archive_status", columnType: "varchar(24)", nullable: false, defaultVal: sql.NullString{String: "stored", Valid: true}, expression: "", clause: "ADD COLUMN archive_status VARCHAR(24) NOT NULL DEFAULT 'stored', ALGORITHM=INSTANT"},
		}, true
	case "0239_devices_last_seen_at.sql":
		return []closureDDLStep{
			{table: "devices", name: "last_seen_at", columnType: "bigint", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN last_seen_at BIGINT NULL, ALGORITHM=INSTANT"},
		}, true
	case "0240_agent_credentials_last_used_at.sql":
		return []closureDDLStep{
			{table: "agent_credentials", name: "last_used_at", columnType: "bigint", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN last_used_at BIGINT NULL, ALGORITHM=INSTANT"},
		}, true
	case "0241_retention_indexes.sql":
		return []closureDDLStep{
			{table: "model_stop_observations", name: "retention_day", columnType: "varchar(10)", nullable: true, defaultVal: sql.NullString{}, expression: "LEFT(JSON_UNQUOTE(JSON_EXTRACT(body,'$.view.at')),10)", clause: "ADD COLUMN retention_day VARCHAR(10) GENERATED ALWAYS AS (LEFT(JSON_UNQUOTE(JSON_EXTRACT(body,'$.view.at')),10)) VIRTUAL, ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "model_stop_observations", name: "idx_model_stop_retention", unique: false, indexColumns: []string{"retention_day"}, clause: "ADD INDEX idx_model_stop_retention (retention_day), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "storage_maintenance_runs", name: "idx_storage_maintenance_retention", indexColumns: []string{"finished_at"}, clause: "ADD INDEX `idx_storage_maintenance_retention` (finished_at), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "device_attention_notices", name: "idx_device_attention_retention", indexColumns: []string{"noticed_at"}, clause: "ADD INDEX `idx_device_attention_retention` (noticed_at), ALGORITHM=INPLACE, LOCK=NONE"},
		}, true
	case "0244_ca2_ledger_checkpoints.sql":
		return []closureDDLStep{
			{table: "traffic_entries", name: "checkpoint_key", columnType: "varchar(64)", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN checkpoint_key VARCHAR(64) NULL, ALGORITHM=INSTANT"},
			{table: "traffic_entries", name: "idx_traffic_entries_checkpoint", unique: true, indexColumns: []string{"checkpoint_key"}, clause: "ADD UNIQUE KEY idx_traffic_entries_checkpoint (checkpoint_key), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "device_traffic", name: "ca2_checkpoint", columnType: "varchar(64)", nullable: true, defaultVal: sql.NullString{}, expression: "", clause: "ADD COLUMN ca2_checkpoint VARCHAR(64) NULL, ALGORITHM=INSTANT"},
		}, true
	case "0370_connect_accounts.sql":
		return []closureDDLStep{
			{table: "mcp_bindings", name: "auth_kind", columnType: "enum('token','oauth')", nullable: true, clause: "ADD COLUMN auth_kind ENUM('token','oauth') NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "method_id", columnType: "varchar(32)", nullable: true, clause: "ADD COLUMN method_id VARCHAR(32) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "issuer", columnType: "varchar(255)", nullable: true, clause: "ADD COLUMN issuer VARCHAR(255) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "client_id", columnType: "varchar(255)", nullable: true, clause: "ADD COLUMN client_id VARCHAR(255) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "recipient_json", columnType: "text", nullable: true, clause: "ADD COLUMN recipient_json TEXT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "auth_epoch", columnType: "bigint", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, clause: "ADD COLUMN auth_epoch BIGINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "vault_item_id", columnType: "varchar(191)", nullable: true, clause: "ADD COLUMN vault_item_id VARCHAR(191) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "rejected_generation", columnType: "bigint", nullable: true, clause: "ADD COLUMN rejected_generation BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "account_label", columnType: "varchar(255)", nullable: true, clause: "ADD COLUMN account_label VARCHAR(255) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "granted_scopes", columnType: "text", nullable: true, clause: "ADD COLUMN granted_scopes TEXT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "grant_expires_at_ms", columnType: "bigint", nullable: true, clause: "ADD COLUMN grant_expires_at_ms BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "connected_at_ms", columnType: "bigint", nullable: true, clause: "ADD COLUMN connected_at_ms BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "expiry_notified_ms", columnType: "bigint", nullable: true, clause: "ADD COLUMN expiry_notified_ms BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "refresh_attempts", columnType: "tinyint", nullable: false, defaultVal: sql.NullString{String: "0", Valid: true}, clause: "ADD COLUMN refresh_attempts TINYINT NOT NULL DEFAULT 0, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "renew_after_ms", columnType: "bigint", nullable: true, clause: "ADD COLUMN renew_after_ms BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "permission_told", columnType: "char(64)", nullable: true, clause: "ADD COLUMN permission_told CHAR(64) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_bindings", name: "ix_mcp_binding_app", indexColumns: []string{"issuer", "client_id"}, clause: "ADD KEY ix_mcp_binding_app (issuer, client_id), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "mcp_bindings", name: "ix_mcp_binding_vault", indexColumns: []string{"member", "vault_item_id"}, clause: "ADD KEY ix_mcp_binding_vault (member, vault_item_id), ALGORITHM=INPLACE, LOCK=NONE"},
			{table: "mcp_oauth_flows", name: "flow_id", columnType: "char(29)", nullable: true, clause: "ADD COLUMN flow_id CHAR(29) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "method_id", columnType: "varchar(32)", nullable: true, clause: "ADD COLUMN method_id VARCHAR(32) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "issuer", columnType: "varchar(255)", nullable: true, clause: "ADD COLUMN issuer VARCHAR(255) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "client_id", columnType: "varchar(255)", nullable: true, clause: "ADD COLUMN client_id VARCHAR(255) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "app_generation", columnType: "bigint", nullable: true, clause: "ADD COLUMN app_generation BIGINT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "redirect_uri", columnType: "text", nullable: true, clause: "ADD COLUMN redirect_uri TEXT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "recipient_json", columnType: "text", nullable: true, clause: "ADD COLUMN recipient_json TEXT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "scopes", columnType: "text", nullable: true, clause: "ADD COLUMN scopes TEXT NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "outcome", columnType: "varchar(16)", nullable: true, clause: "ADD COLUMN outcome VARCHAR(16) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "outcome_code", columnType: "varchar(64)", nullable: true, clause: "ADD COLUMN outcome_code VARCHAR(64) NULL, ALGORITHM=INSTANT"},
			{table: "mcp_oauth_flows", name: "finished_at_ms", columnType: "bigint", nullable: true, clause: "ADD COLUMN finished_at_ms BIGINT NULL, ALGORITHM=INSTANT"},
		}, true
	}
	return nil, false
}
