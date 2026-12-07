package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

func init() {
	dbpolicy.Register(dbpolicy.Table{Name: "action_usage_summaries", Class: dbpolicy.Ledger, Home: "us", Note: "(INB-D)；正常；新建", Retention: "行动结束后90天（INB-D §10.13）", CrossCut: []dbpolicy.CrossRef{{File: "owner_purge_sql.go", Kind: dbpolicy.CrossPurge, Note: "注销扩展库存中删除本 owner 用量事实，提交后 Registry.PurgeOwner 清展示及Redis"}}})
}
