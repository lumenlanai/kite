package relay

import (
	"context"
	"database/sql"
	"errors"
)

// Standalone repositories use the same transactional storage observers as the relay.
func NewMysqlActionRuntimeRepo(pg *MySQLStore) *mysqlActionRuntimeRepo {
	r := &mysqlActionRuntimeRepo{pg: pg}
	p := &trashStore{db: pg.db}
	p.observeRuntime(r)
	return r
}

func NewMysqlActionDossierStore(pg *MySQLStore) ActionDossierStore {
	s := newMysqlDossierStoreCA2(pg)
	p := &trashStore{db: pg.db}
	p.observeDossier(s)
	return s
}

func (p *trashStore) observeRuntime(r *mysqlActionRuntimeRepo) {
	r.trash = p
	r.beforeAccountDelete = func(ctx context.Context, owner string) error {
		n, err := p.purgeDBImages(ctx, owner, "")
		return accountPurgeBatch(n, err)
	}
}
func (p *trashStore) observeDossier(s *mysqlActionDossierStore) {
	s.observePut = func(ctx context.Context, tx *sql.Tx, doc ActionDocPut, version int) error {
		return recordStorageTx(ctx, tx, storageDocEvent(doc, version))
	}
	s.beforeAccountDelete = func(ctx context.Context, owner string) error {
		n, err := p.purgeDBDocs(ctx, owner)
		return accountPurgeBatch(n, err)
	}
}
func accountPurgeBatch(n int, err error) error {
	if err == nil && n == 100 {
		return errors.New("storage_account_purge_pending")
	}
	return err
}
