package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

func init() {
	for _, table := range []struct{ name, note string }{
		{"kite_groups", "Group configuration and per-group sequence allocation."},
		{"kite_group_topics", "Topic state and cumulative usage."},
		{"kite_group_messages", "Append-only group message history."},
		{"kite_group_files", "Versioned group file metadata."},
		{"kite_group_asks", "Durable state of group ask delivery."},
		{"kite_project_plans", "Versioned project plan metadata."},
	} {
		dbpolicy.Register(dbpolicy.Table{Name: table.name, Class: dbpolicy.Direct, Home: "gr",
			Reason: dbpolicy.StateMachine, Note: table.note, Retention: "Deleted with the account."})
	}
	dbpolicy.Register(dbpolicy.Table{Name: "kite_group_members", Class: dbpolicy.Direct, Home: "gr",
		Reason: dbpolicy.StateMachine, Note: "Group membership and ask cursor.", Retention: "Deleted with the account.",
		CrossCut: []dbpolicy.CrossRef{
			{File: "model_keys_cli.go", Kind: dbpolicy.CrossMigration, Note: "Downgrade subcommand converts canonical model keys in member start settings back to the legacy native values."},
		}})
	for _, table := range []struct {
		name, note, retention string
		cross                 []dbpolicy.CrossRef
	}{
		{"kite_bots", "Automation configuration and active run.", "Deleted with the account or 30 days after soft deletion.", []dbpolicy.CrossRef{
			{File: "model_keys_cli.go", Kind: dbpolicy.CrossMigration, Note: "Downgrade subcommand converts canonical model keys in automation settings back to the legacy native values."},
		}},
		{"kite_bot_runs", "Automation run states and delivery receipts.", "90 天", []dbpolicy.CrossRef{
			{File: "ops_calls.go", Kind: dbpolicy.CrossRead, Note: "Ops confirmation locks the automation run row to count its pending cards."},
		}},
		{"kite_bot_months", "Automation monthly usage.", "Deleted with the account.", nil},
		{"kite_bot_event_cursors", "Automation event scan progress.", "Deleted with the account.", nil},
		{"kite_account_timezones", "Account timezone for automation schedules.", "Deleted with the account.", nil},
	} {
		dbpolicy.Register(dbpolicy.Table{Name: table.name, Class: dbpolicy.Direct, Home: "gr",
			Reason: dbpolicy.StateMachine, Note: table.note, Retention: table.retention, CrossCut: table.cross})
	}
}
