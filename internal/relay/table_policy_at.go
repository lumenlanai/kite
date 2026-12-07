package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

func init() {
	dbpolicy.Register(dbpolicy.Table{Name: "staged_attachments", Class: dbpolicy.Direct, Home: "at", Note: "账号隔离的附件暂存", Retention: "一小时后过期", Reason: dbpolicy.Reason("queue"), CrossCut: []dbpolicy.CrossRef{{File: "owner_purge_sql.go", Kind: dbpolicy.CrossPurge, Note: "注销时按 owner 删除暂存行"}}})
}
