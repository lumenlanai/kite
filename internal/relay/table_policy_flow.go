package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

// 发布流程与一键环境（迁移 0372、0373）。流程版本只增不改，运行与步骤是状态机，都不缓存。
func init() {
	const kept = "运行保留180天，日志90天且每次最多2000行"
	dbpolicy.Register(dbpolicy.Table{Name: "app_flows", Class: dbpolicy.Direct, Home: "fl", Note: "应用的流程", Retention: "随账号保留", Reason: dbpolicy.Rare})
	dbpolicy.Register(dbpolicy.Table{Name: "app_flow_versions", Class: dbpolicy.Direct, Home: "fl", Note: "流程版本，只增不改", Retention: "随流程保留", Reason: dbpolicy.Rare})
	dbpolicy.Register(dbpolicy.Table{Name: "app_flow_runs", Class: dbpolicy.Direct, Home: "fl", Note: "运行状态与租约", Retention: kept, Reason: dbpolicy.StateMachine})
	dbpolicy.Register(dbpolicy.Table{Name: "app_flow_run_steps", Class: dbpolicy.Direct, Home: "fl", Note: "运行的步骤状态", Retention: kept, Reason: dbpolicy.StateMachine})
	dbpolicy.Register(dbpolicy.Table{Name: "app_flow_run_events", Class: dbpolicy.Direct, Home: "fl", Note: "运行日志", Retention: kept, Reason: dbpolicy.Journal})
	dbpolicy.Register(dbpolicy.Table{Name: "app_flow_grants", Class: dbpolicy.Direct, Home: "fl", Note: "允许智能体自己开始的授权", Retention: "随账号保留", Reason: dbpolicy.StateMachine})
}
