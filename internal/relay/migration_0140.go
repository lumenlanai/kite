package relay

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/zap"
)

const (
	agentEventsSessionIndexMigrationName = "0140_agent_events_session_index.sql"
	agentEventsSessionIndexName          = "idx_agent_events_session"
)

var agentEventsSessionIndexColumns = []string{"owner", "session_id", "cursor_id"}

// agentEventsSessionIndexDefinition 读 agent_events 上这个索引的物理形态：present=有这个名字的索引，
// exact=列顺序、类型、非唯一、无前缀都与迁移一致。
func (p *MySQLStore) agentEventsSessionIndexDefinition(ctx context.Context) (present, exact bool, got string, err error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT COLUMN_NAME, SEQ_IN_INDEX, NON_UNIQUE, SUB_PART, INDEX_TYPE
		FROM information_schema.statistics
		WHERE table_schema=DATABASE() AND table_name='agent_events' AND index_name=?
		ORDER BY SEQ_IN_INDEX`, agentEventsSessionIndexName)
	if err != nil {
		return false, false, "", fmt.Errorf("inspect index %s: %w", agentEventsSessionIndexName, err)
	}
	defer rows.Close()
	var parts []mysqlIndexPart
	for rows.Next() {
		var part mysqlIndexPart
		if err := rows.Scan(&part.column, &part.seq, &part.nonUnique, &part.subPart, &part.indexType); err != nil {
			return false, false, "", fmt.Errorf("inspect index %s row: %w", agentEventsSessionIndexName, err)
		}
		parts = append(parts, part)
	}
	if err := rows.Err(); err != nil {
		return false, false, "", fmt.Errorf("inspect index %s rows: %w", agentEventsSessionIndexName, err)
	}
	if len(parts) == 0 {
		return false, false, "missing", nil
	}
	exact = len(parts) == len(agentEventsSessionIndexColumns)
	desc := make([]string, 0, len(parts))
	for i, part := range parts {
		column := "<expression>"
		if part.column.Valid {
			column = part.column.String
		}
		desc = append(desc, fmt.Sprintf("%d:%s/%s/non_unique=%d/sub=%v", part.seq, column, part.indexType, part.nonUnique, part.subPart.Valid))
		if i >= len(agentEventsSessionIndexColumns) || !part.column.Valid || part.column.String != agentEventsSessionIndexColumns[i] ||
			part.seq != i+1 || part.nonUnique != 1 || part.subPart.Valid || !strings.EqualFold(part.indexType, "BTREE") {
			exact = false
		}
	}
	return true, exact, strings.Join(desc, ", "), nil
}

func agentEventsSessionIndexError(name, got string) error {
	return fmt.Errorf("migration %s: agent_events.%s is %s, want (owner, session_id, cursor_id) BTREE non-unique; repair after backup, do not delete the ledger", name, agentEventsSessionIndexName, got)
}

// 0140 是单条 ALTER ... ADD INDEX。DDL 会隐式提交：在大表上建索引要一段时间，进程可能在索引建成之后、
// 账本写入之前退出（例如被发布守护按 readyz 超时杀掉），再重试同一条 ALTER 会报 1061 让 relay 每次都起不来。
// 与 0041、0066 同做法：核对物理形态——未记账而索引已是要求的样子就补账；记账了却缺或不对则 fail closed。
func (p *MySQLStore) migrateAgentEventsSessionIndex(ctx context.Context, name, body string, recorded bool) error {
	present, exact, got, err := p.agentEventsSessionIndexDefinition(ctx)
	if err != nil {
		return fmt.Errorf("validate migration %s: %w", name, err)
	}
	if recorded {
		if !present || !exact {
			return agentEventsSessionIndexError(name, got)
		}
		return nil
	}
	if present {
		if !exact {
			return agentEventsSessionIndexError(name, got)
		}
		if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
			return err
		}
		p.log.Info("kite-relay: 迁移账本已从物理 schema 自愈", zap.String("version", name))
		return nil
	}
	stmts := splitSQLStatements(body)
	if len(stmts) != 1 {
		return fmt.Errorf("migration %s must contain exactly one ALTER statement, got %d", name, len(stmts))
	}
	if _, err := p.db.ExecContext(ctx, stmts[0]); err != nil {
		// 另一个 relay 同时在建：等它建好，形态对就算数。
		if !isMySQLErrorNumber(err, 1061) {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	if _, exact, got, err := p.agentEventsSessionIndexDefinition(ctx); err != nil {
		return fmt.Errorf("validate migration %s: %w", name, err)
	} else if !exact {
		return agentEventsSessionIndexError(name, got)
	}
	if err := p.recordMigrationConcurrentSafe(ctx, name); err != nil {
		return err
	}
	p.log.Info("kite-relay: 迁移已应用", zap.String("version", name))
	return nil
}
