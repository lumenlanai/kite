package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

// 托管观察、有限次定时器与待叫醒行（迁移 0369）。三张表都是状态机 / 队列，不缓存；
// 会话删除时同事务清理，已结案的行 7 天后由 watch.retain 清掉。
func init() {
	cross := []dbpolicy.CrossRef{{File: "session_repo_mysql.go", Kind: dbpolicy.CrossPurge, Note: "会话删除时同事务清理"}}
	dbpolicy.Register(dbpolicy.Table{Name: "session_watches", Class: dbpolicy.Direct, Home: "wt", Note: "托管观察", Retention: "已结案保留7天；会话删除同事务清理", Reason: dbpolicy.StateMachine, CrossCut: cross})
	dbpolicy.Register(dbpolicy.Table{Name: "session_timers", Class: dbpolicy.Direct, Home: "wt", Note: "有限次定时器", Retention: "已结案保留7天；会话删除同事务清理", Reason: dbpolicy.StateMachine, CrossCut: cross})
	dbpolicy.Register(dbpolicy.Table{Name: "session_hold_wakes", Class: dbpolicy.Direct, Home: "wt", Note: "待叫醒行：结局与叫醒同事务落库，按固定送达编号补投", Retention: "已结案保留7天；会话删除同事务清理", Reason: dbpolicy.Queue, CrossCut: cross})
}
