package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/lumenlanai/kite/wire"
)

const sessionWaitsMigration = "0249_session_waits.sql"

// MySQL commits DDL implicitly. Create the empty destination first; copy and
// receipt are one transaction, and a crash before commit is safely retryable.
func (p *MySQLStore) migrateSessionWaits(ctx context.Context, applied bool) error {
	body, err := migrationFS.ReadFile("migrations/" + sessionWaitsMigration)
	if err != nil {
		return err
	}
	if !applied {
		for _, stmt := range splitSQLStatements(string(body)) {
			if _, err := p.execSchemaMigrationStatement(ctx, sessionWaitsMigration, stmt); err != nil {
				return err
			}
		}
	}
	if err := p.verifySessionWaitSchema(ctx); err != nil {
		return err
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if applied {
		// Fail startup if the recorded destination has disappeared.
		if _, err = tx.ExecContext(ctx, `SELECT session_id,wait_id,kind,carrier,epoch,rev,projection_rev,payload_kind,payload,state,created_at,updated_at,answered_at FROM session_waits LIMIT 0`); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `SELECT session_id,epoch,projection_rev,rev,retired_epochs,carry_open FROM session_wait_positions LIMIT 0`); err != nil {
			return err
		}
		return tx.Commit()
	}
	type entry struct {
		sid  string
		snap dshAskSnapshot
	}
	cursor := ""
	for {
		rows, queryErr := tx.QueryContext(ctx, `SELECT e.session_id,e.payload FROM session_events e JOIN (SELECT session_id,MAX(seq) AS seq FROM session_events WHERE type=? AND session_id>? GROUP BY session_id ORDER BY session_id LIMIT 256) latest ON latest.session_id=e.session_id AND latest.seq=e.seq ORDER BY e.session_id`, dshAskStateEvent, cursor)
		if queryErr != nil {
			return queryErr
		}
		var snapshots []entry
		for rows.Next() {
			var sid string
			var raw []byte
			if err = rows.Scan(&sid, &raw); err != nil {
				break
			}
			var f wire.Frame
			var snap dshAskSnapshot
			if err = json.Unmarshal(raw, &f); err != nil {
				break
			}
			if err = f.Decode(&snap); err != nil {
				break
			}
			if f.Type != dshAskStateEvent || snap.SessionID != sid {
				err = fmt.Errorf("invalid DSH ask snapshot for %s", sid)
				break
			}
			snapshots = append(snapshots, entry{sid, snap})
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if len(snapshots) == 0 {
			break
		}
		cursor = snapshots[len(snapshots)-1].sid
		for _, e := range snapshots {
			if e.snap.Epoch == "" {
				if len(e.snap.Items) > 0 {
					return fmt.Errorf("DSH snapshot has items without an epoch: %s", e.sid)
				}
				continue
			}
			if slices.Contains(e.snap.RetiredEpochs, e.snap.Epoch) {
				continue
			}
			moved := false
			for _, item := range e.snap.Items {
				if item.Kind != "waiting" || item.State != "open" || !isDSHAskWait(item.MenuID) {
					continue
				}
				answered, answerErr := migrationWaitAnswered(ctx, tx, e.sid, item.MenuID)
				if answerErr != nil {
					return answerErr
				}
				if answered {
					continue
				}
				raw, marshalErr := json.Marshal(item)
				if marshalErr != nil {
					return marshalErr
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO session_waits (session_id,wait_id,kind,carrier,epoch,rev,projection_rev,payload_kind,payload,state,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?,?, 'open',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6))`, e.sid, item.MenuID, "question", "deepseek-harness", e.snap.Epoch, 1, e.snap.Rev, "conv_item", raw)
				if err != nil {
					return fmt.Errorf("migrate wait %s: %w", item.MenuID, err)
				}
				moved = true
			}
			if moved {
				if _, err = tx.ExecContext(ctx, `INSERT INTO session_wait_positions(session_id,epoch,projection_rev,rev,retired_epochs) VALUES(?,?,?,1,JSON_ARRAY())`, e.sid, e.snap.Epoch, e.snap.Rev); err != nil {
					return err
				}
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO schema_migrations(version) VALUES(?)`, sessionWaitsMigration); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *MySQLStore) verifySessionWaitSchema(ctx context.Context) error {
	type column struct {
		table, name, typ string
		nullable         bool
	}
	columns := []column{
		{"session_waits", "session_id", "varchar(191)", false}, {"session_waits", "wait_id", "varchar(191)", false}, {"session_waits", "kind", "varchar(32)", false},
		{"session_waits", "carrier", "varchar(64)", false}, {"session_waits", "epoch", "varchar(191)", false}, {"session_waits", "rev", "bigint", false},
		{"session_waits", "projection_rev", "bigint", false}, {"session_waits", "payload_kind", "varchar(32)", false}, {"session_waits", "payload", "json", false},
		{"session_waits", "state", "varchar(32)", false}, {"session_waits", "created_at", "datetime(6)", false}, {"session_waits", "updated_at", "datetime(6)", false}, {"session_waits", "answered_at", "datetime(6)", true},
		{"session_wait_positions", "session_id", "varchar(191)", false}, {"session_wait_positions", "epoch", "varchar(191)", false}, {"session_wait_positions", "projection_rev", "bigint", false}, {"session_wait_positions", "rev", "bigint", false}, {"session_wait_positions", "retired_epochs", "json", false}, {"session_wait_positions", "carry_open", "tinyint", false},
	}
	for _, col := range columns {
		present, def, err := p.inspectColumn(ctx, col.table, col.name)
		if err != nil {
			return err
		}
		if !present || !exactColumn(def, col.typ, col.nullable) {
			return fmt.Errorf("migration %s physical schema mismatch at %s.%s", sessionWaitsMigration, col.table, col.name)
		}
	}
	for _, idx := range []struct {
		table, name string
		columns     []string
		unique      bool
	}{
		{"session_waits", "PRIMARY", []string{"session_id", "wait_id"}, true},
		{"session_waits", "idx_session_waits_state", []string{"session_id", "state"}, false},
		{"session_waits", "idx_session_waits_approval_history", []string{"state", "kind", "carrier", "answered_at"}, false},
		{"session_wait_positions", "PRIMARY", []string{"session_id"}, true},
	} {
		present, exact, _, err := p.inspectIndex(ctx, idx.table, idx.name, idx.columns, idx.unique)
		if err != nil {
			return err
		}
		if !present || !exact {
			return fmt.Errorf("migration %s physical schema mismatch at %s.%s", sessionWaitsMigration, idx.table, idx.name)
		}
	}
	for _, table := range []string{"session_waits", "session_wait_positions"} {
		var collation string
		if err := p.db.QueryRowContext(ctx, `SELECT TABLE_COLLATION FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?`, table).Scan(&collation); err != nil {
			return err
		}
		if collation != "utf8mb4_bin" {
			return fmt.Errorf("migration %s physical schema mismatch at %s collation", sessionWaitsMigration, table)
		}
	}
	return nil
}

// Legacy snapshots precede delivery decoration. A delivered reply is already
// answered even if the stored projection has not yet received its close event.
func migrationWaitAnswered(ctx context.Context, tx *sql.Tx, sid, waitID string) (bool, error) {
	prefix := wire.ReplyDeliveryPrefix(waitID)
	rows, err := tx.QueryContext(ctx, `SELECT delivery_id,state,outcome FROM session_deliveries WHERE session_id=? AND LEFT(delivery_id,?)=? ORDER BY owner`, sid, utf8.RuneCountInString(prefix), prefix)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	latest := 0
	state, outcome := "", ""
	for rows.Next() {
		var id, st, out string
		if err := rows.Scan(&id, &st, &out); err != nil {
			return false, err
		}
		_, attempt, parseErr := wire.ParseReplyDeliveryID(id)
		if parseErr != nil || st == deliveryStateReplaced {
			continue
		}
		if attempt >= latest {
			latest = attempt
			state = st
			outcome = out
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return latest > 0 && state == "done" && outcome != wire.DeliverWritten && outcome != wire.DeliverNotConfirmed, nil
}
