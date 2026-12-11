package relay

import "github.com/lumenlanai/kite/relay/dbpolicy"

func init() {
	for _, table := range []struct{ name, note string }{
		{"kite_groups", "Group configuration and per-group sequence allocation."},
		{"kite_group_members", "Group membership and ask cursor."},
		{"kite_group_topics", "Topic state and cumulative usage."},
		{"kite_group_messages", "Append-only group message history."},
		{"kite_group_files", "Versioned group file metadata."},
		{"kite_group_asks", "Durable state of group ask delivery."},
		{"kite_project_plans", "Versioned project plan metadata."},
	} {
		dbpolicy.Register(dbpolicy.Table{Name: table.name, Class: dbpolicy.Direct, Home: "gr",
			Reason: dbpolicy.StateMachine, Note: table.note, Retention: "Deleted with the account."})
	}
}
