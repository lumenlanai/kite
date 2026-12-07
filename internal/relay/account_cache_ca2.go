package relay

import (
	"context"

	"github.com/lumenlanai/kite/ext"
)

// Capture ID ownership before the SQL transaction removes it. Entity.Write
// remains active through Commit and also invalidates on rollback/unknown commit.
func (a *App) WriteAccountCachesCA2(ctx context.Context, owner string, ownerWriters []ext.AccountCacheWriter, fn func(context.Context) error) error {
	writers := []ext.AccountCacheWriter{}
	if tasks, ok := a.tasks.(interface {
		writeTaskOwnerCA2(context.Context, string, func(context.Context) error) error
	}); ok {
		writers = append(writers, tasks.writeTaskOwnerCA2)
	} else if db := a.DB().SqlDB(); db != nil {
		tasks := newMysqlAgentTaskStoreCA2(&MySQLStore{db: db, ctx: ctx})
		tasks.entity = a.TaskEntity()
		writers = append(writers, tasks.writeTaskOwnerCA2)
	}
	if a.actionGrants != nil {
		writers = append(writers, a.actionGrants.deleteApprovalOwnerCA2)
	}
	writers = append(writers, ownerWriters...)
	if purposes := a.Runtime().PurposeBindingCA2(); purposes != nil {
		writers = append(writers, purposes.WritePurposeCA2)
	}
	if rules, ok := a.rules.(interface {
		writeRulesCA2(context.Context, string, func(context.Context) error) error
	}); ok {
		writers = append(writers, rules.writeRulesCA2)
	}
	var write func(context.Context, int) error
	write = func(ctx context.Context, i int) error {
		if i == len(writers) {
			return a.Runtime().WriteAuthorizationCA1(ctx, owner, fn)
		}
		return writers[i](ctx, owner, func(ctx context.Context) error { return write(ctx, i+1) })
	}
	return write(ctx, 0)
}
