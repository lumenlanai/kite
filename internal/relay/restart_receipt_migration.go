package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"
)

const restartReceiptMigration = "0198_restart_receipts.sql"

func (p *MySQLStore) restartReceiptTableSchema(ctx context.Context) (bool, bool, string, error) {
	columns := map[string]mysqlExpectedColumn{
		"receipt_key": {typ: "char(64)"}, "machine_id": {typ: "varchar(191)"}, "request_id": {typ: "char(64)"},
		"started_at": {typ: "varchar(64)"}, "phase": {typ: "varchar(16)"}, "payload": {typ: "json"},
		"actor": {typ: "varchar(191)"}, "created_at": {typ: "datetime(6)"}, "audit_payload": {typ: "json", nullable: true},
	}
	indexes := []mysqlExpectedIndex{{name: "PRIMARY", columns: []string{"receipt_key"}, unique: true},
		{name: "uq_restart_receipt_phase", columns: []string{"machine_id", "request_id", "started_at", "phase"}, unique: true},
		{name: "idx_restart_receipt_machine_time", columns: []string{"machine_id", "created_at"}}}
	// 0199 evolves this table. Validate its known components if already present,
	// including partial DDL, without treating an approved additive migration as drift.
	present, _, err := p.inspectColumn(ctx, "restart_receipts", "audit_pending")
	if err != nil {
		return false, false, "", err
	}
	if present {
		columns["audit_pending"] = mysqlExpectedColumn{typ: "tinyint", hasDefault: true, defaultValue: "0"}
	}
	for _, index := range restartPendingIndexes() {
		present, _, _, err := p.inspectIndex(ctx, "restart_receipts", index.name, index.columns, index.unique)
		if err != nil {
			return false, false, "", err
		}
		if present {
			indexes = append(indexes, index)
		}
	}
	return p.exactTerminalOutboxTableSchema(ctx, "restart_receipts", columns, indexes)
}
func (p *MySQLStore) restartReceiptColumnSchema(ctx context.Context) (bool, bool, error) {
	var typ, nullable, extra, expression string
	err := p.db.QueryRowContext(ctx, `SELECT COLUMN_TYPE,IS_NULLABLE,EXTRA,GENERATION_EXPRESSION FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='audit_log' AND column_name='restart_receipt_dedupe_key'`).Scan(&typ, &nullable, &extra, &expression)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	exact := strings.EqualFold(typ, "varchar(191)") && nullable == "YES" && strings.Contains(strings.ToUpper(extra), "VIRTUAL GENERATED") && normalizeMySQLGenerationExpression(expression) == "casewhenkind='daemon.restart'andtargetlike'kite:restart:%'thentargetelsenullend"
	return true, exact, nil
}
func (p *MySQLStore) migrateRestartReceipts(ctx context.Context, recorded bool) error {
	body, err := migrationFS.ReadFile("migrations/" + restartReceiptMigration)
	if err != nil {
		return err
	}
	statements := splitSQLStatements(string(body))
	if len(statements) != 3 {
		return errors.New("restart receipt migration must have three statements")
	}
	table, tableExact, _, err := p.restartReceiptTableSchema(ctx)
	if err != nil {
		return err
	}
	column, columnExact, err := p.restartReceiptColumnSchema(ctx)
	if err != nil {
		return err
	}
	index, indexExact, _, err := p.inspectIndex(ctx, "audit_log", "uq_audit_restart_receipt", []string{"restart_receipt_dedupe_key"}, true)
	if err != nil {
		return err
	}
	present := []bool{table, column, index}
	exact := []bool{tableExact, columnExact, indexExact}
	for i, statement := range statements {
		if present[i] && !exact[i] || recorded && !present[i] {
			return fmt.Errorf("migration %s schema mismatch at component %d", restartReceiptMigration, i)
		}
		if !present[i] {

			if i == 0 {
				_, err = p.db.ExecContext(ctx, statement)
			} else {
				err = p.auditIndexDDL(ctx, statement)
			}
			if err != nil {
				var me *mysqldriver.MySQLError
				if !errors.As(err, &me) || (me.Number != 1060 && me.Number != 1061) {
					return err
				}
			}
		}
	}
	table, tableExact, _, err = p.restartReceiptTableSchema(ctx)
	if err != nil {
		return err
	}
	column, columnExact, err = p.restartReceiptColumnSchema(ctx)
	if err != nil {
		return err
	}
	index, indexExact, _, err = p.inspectIndex(ctx, "audit_log", "uq_audit_restart_receipt", []string{"restart_receipt_dedupe_key"}, true)
	if err != nil {
		return err
	}
	if !table || !tableExact || !column || !columnExact || !index || !indexExact {
		return errors.New("restart receipt migration physical schema mismatch")
	}
	if !recorded {
		return p.recordMigrationConcurrentSafe(ctx, restartReceiptMigration)
	}
	return nil
}
