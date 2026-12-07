package relay

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lumenlanai/kite/ext"
)

// identityAuditTransaction holds the audit chain lock until the business
// transaction commits. A failed or ambiguous commit marks the chain uncertain;
// the next append recovers its tail from the database before writing again.
func (a *mysqlAudit) WithTransaction(ctx context.Context, entry AuditEntry, mutate func(*sql.Tx) error) error {
	chain := a.writer(ctx)
	chain.mu.Lock()
	defer chain.mu.Unlock()
	if chain.store == nil {
		return errors.New("identity audit store unavailable")
	}
	chain.store.operationCtx = withAuditVia(ctx, entry.Via)
	defer func() { chain.store.operationCtx = nil }()
	if err := chain.recoverLocked(); err != nil {
		return err
	}
	tx, err := a.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := mutate(tx); err != nil {
		return err
	}
	entry = a.normalizeEntry(entry)
	chain.store.transaction = tx
	committed := false
	defer func() {
		chain.store.transaction = nil
		if !committed {
			chain.uncertain = true
		}
	}()
	_, err = chain.writer.Append(entry.At.UnixMicro(), auditFields(entry))
	chain.store.transaction = nil
	if err != nil {
		chain.uncertain = true
		return err
	}
	if err := tx.Commit(); err != nil {
		chain.uncertain = true
		return err
	}
	committed = true
	return nil
}

// identityAuditWithTransaction preserves the normal audit decorators while
// putting the durable chain entry into the same transaction as the mutation.
func identityAuditWithTransaction(ctx context.Context, sink AuditSink, entry AuditEntry, mutate func(*sql.Tx) error) error {
	switch a := sink.(type) {
	case *mysqlAudit:
		return a.WithTransaction(ctx, entry, mutate)
	case *alertingAudit:
		if err := identityAuditWithTransaction(ctx, a.inner, entry, mutate); err != nil {
			return err
		}
		a.observe(entry)
		return nil
	case ext.AuditCommitObserver:
		return a.AfterAuditCommit(entry, func(inner ext.AuditSink) error {
			return identityAuditWithTransaction(ctx, inner, entry, mutate)
		})
	case ext.AuditTransactionPreparer:
		inner, filtered := a.PrepareAuditTransaction(entry)
		return identityAuditWithTransaction(ctx, inner, filtered, mutate)
	default:
		return errors.New("transactional audit unavailable")
	}
}
