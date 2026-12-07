package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

func wtMigrationCrossCut(table string) dbpolicy.CrossRef {
	switch table {
	case "session_events":
		return dbpolicy.CrossRef{File: "session_waits_migration.go", Kind: dbpolicy.CrossRead, Note: "0249 读取旧等待快照"}
	case "session_deliveries":
		return dbpolicy.CrossRef{File: "session_waits_migration.go", Kind: dbpolicy.CrossRead, Note: "0249 排除已送达答复"}
	case "schema_migrations":
		return dbpolicy.CrossRef{File: "session_waits_migration.go", Kind: dbpolicy.CrossMigration, Note: "0249 与回填同事务记账"}
	case "sessions":
		return dbpolicy.CrossRef{File: "session_waits_repo.go", Kind: dbpolicy.CrossPurge, Note: "删除机器时按会话清除等待项"}
	default:
		panic("unknown WT cross-cut")
	}
}

func init() {
	dbpolicy.Register(dbpolicy.Table{Name: "session_waits", Class: dbpolicy.Direct, Home: "wt", Note: "会话待答事项", Retention: "随会话或账号删除", Reason: dbpolicy.Reason("statemachine"), MaxWritesPerMin: 6000, CrossCut: []dbpolicy.CrossRef{{File: "session_repo_mysql.go", Kind: dbpolicy.CrossPurge, Note: "会话删除时同事务清理"}, {File: "owner_purge_sql.go", Kind: dbpolicy.CrossPurge, Note: "账号删除时同事务清理"}}})
	dbpolicy.Register(dbpolicy.Table{Name: "session_wait_positions", Class: dbpolicy.Direct, Home: "wt", Note: "等待项投影水位", Retention: "随会话或账号删除", Reason: dbpolicy.Reason("statemachine"), MaxWritesPerMin: 6000, CrossCut: []dbpolicy.CrossRef{{File: "session_repo_mysql.go", Kind: dbpolicy.CrossPurge, Note: "会话删除时同事务清理"}, {File: "owner_purge_sql.go", Kind: dbpolicy.CrossPurge, Note: "账号删除时同事务清理"}}})
}
