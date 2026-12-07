package relay

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"sync/atomic"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/cache"
)

func (r *mysqlPurposeRepo) rawEnsurePresetsCA2(ctx context.Context, owner string) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	return ensureOwnerPresets(ctx, r.pg.db, owner)
}
func (r *mysqlPurposeRepo) rawCreateCA2(ctx context.Context, owner string, p MachinePurpose) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	_, key, err := normalizePurposeName(p.Name)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	_, err = r.pg.db.ExecContext(ctx, `INSERT INTO machine_purposes (id, owner, name, name_key, preset, no_dispatch, created_at, updated_at)
		VALUES (?,?,?,?,NULL,?,?,?)`, p.ID, owner, p.Name, key, p.NoDispatch, now, now)
	if actionRuntimeDuplicate(err) {
		return errPurposeNameTaken
	}
	return err
}
func (r *mysqlPurposeRepo) rawUpdateCA2(ctx context.Context, owner, id string, name *string, noDispatch *bool) (MachinePurpose, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return MachinePurpose{}, err
	}
	defer func() { _ = tx.Rollback() }()
	value, found, err := readLockedCA2(ctx, r.purposeTxRows, &ca2PurposeTxKey{Tx: tx, Owner: owner, ID: id}, lockedPurposeTxRowCA2)
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	p := value.Row
	if errors.Is(err, sql.ErrNoRows) {
		return MachinePurpose{}, errPurposeNotFound
	}
	if err != nil {
		return MachinePurpose{}, err
	}
	key := ""
	if name != nil && *name != p.Name {
		if p.Preset != "" {
			return MachinePurpose{}, errPurposePresetLocked
		}
		var nerr error
		if _, key, nerr = normalizePurposeName(*name); nerr != nil {
			return MachinePurpose{}, nerr
		}
		p.Name = *name
	}
	if noDispatch != nil {
		p.NoDispatch = *noDispatch
	}
	if key != "" {
		_, err = tx.ExecContext(ctx, `UPDATE machine_purposes SET name=?, name_key=?, no_dispatch=?, updated_at=? WHERE owner=? AND id=?`, p.Name, key, p.NoDispatch, time.Now().UTC(), owner, id)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE machine_purposes SET no_dispatch=?, updated_at=? WHERE owner=? AND id=?`, p.NoDispatch, time.Now().UTC(), owner, id)
	}
	if actionRuntimeDuplicate(err) {
		return MachinePurpose{}, errPurposeNameTaken
	}
	if err != nil {
		return MachinePurpose{}, err
	}
	return p, tx.Commit()
}
func (r *mysqlPurposeRepo) rawDeleteCA2(ctx context.Context, owner, id string, check func(MachinePurpose, []string) error) (bool, []string, error) {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	value, found, err := readLockedCA2(ctx, r.purposeTxRows, &ca2PurposeTxKey{Tx: tx, Owner: owner, ID: id}, lockedPurposeTxRowCA2)
	if err == nil && !found {
		err = sql.ErrNoRows
	}
	p := value.Row
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if p.Preset != "" {
		return false, nil, errPurposePresetLocked
	}
	machines, _, err := readLockedCA2(ctx, r.purposeTxRefs, &ca2PurposeTxKey{Tx: tx, Owner: owner, ID: id}, lockedPurposeTxRefsCA2)
	if err != nil {
		return false, nil, err
	}
	sort.Strings(machines)
	if check != nil {
		if err := check(p, machines); err != nil {
			return false, nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_purpose_refs WHERE owner=? AND purpose_id=?`, owner, id); err != nil {
		return false, nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_purposes WHERE owner=? AND id=?`, owner, id); err != nil {
		return false, nil, err
	}
	return false, machines, tx.Commit()
}
func (r *mysqlPurposeRepo) rawSetMachineCA2(ctx context.Context, owner, machineID string, purposeIDs []string) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	seen := map[string]bool{}
	for _, id := range purposeIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		_, found, err := readLockedCA2(ctx, r.purposeTxRows, &ca2PurposeTxKey{Tx: tx, Owner: owner, ID: id, ExistsOnly: true}, lockedPurposeTxRowCA2)
		if err == nil && !found {
			err = sql.ErrNoRows
		}
		if errors.Is(err, sql.ErrNoRows) {
			return errPurposeNotFound
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_purpose_refs WHERE owner=? AND machine_id=?`, owner, machineID); err != nil {
		return err
	}
	for id := range seen {
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_purpose_refs (owner, machine_id, purpose_id) VALUES (?,?,?)`, owner, machineID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (r *mysqlPurposeRepo) rawForgetOwnerCA2(ctx context.Context, owner string) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_purpose_refs WHERE owner=?`, owner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM machine_purposes WHERE owner=?`, owner); err != nil {
		return err
	}
	return tx.Commit()
}
func (r *mysqlPurposeRepo) rawForgetMachineCA2(ctx context.Context, machineID string) error {
	ctx, cancel := r.queryCtx(ctx)
	defer cancel()
	_, err := r.pg.db.ExecContext(ctx, `DELETE FROM machine_purpose_refs WHERE machine_id=?`, machineID)
	return err
}
func ensureOwnerPresets(ctx context.Context, db sqlExecer, owner string) error {
	for _, p := range presetRows(owner) {
		_, key, _ := normalizePurposeName(p.Name)
		if _, err := db.ExecContext(ctx, `INSERT IGNORE INTO machine_purposes (id, owner, name, name_key, preset, no_dispatch, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?)`, p.ID, owner, p.Name, key, p.Preset, p.NoDispatch, time.Now().UTC(), time.Now().UTC()); err != nil {
			return err
		}
	}
	return nil
}
func (r *memoryPurposeRepo) rawEnsurePresetsCA2(_ context.Context, owner string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return r.failWrite
	}
	rows := r.ownerRows(owner)
	for _, p := range presetRows(owner) {
		if _, ok := rows[p.ID]; !ok {
			rows[p.ID] = p
		}
	}
	return nil
}
func (r *memoryPurposeRepo) rawCreateCA2(_ context.Context, owner string, p MachinePurpose) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return r.failWrite
	}
	_, key, err := normalizePurposeName(p.Name)
	if err != nil {
		return err
	}
	if r.nameTaken(owner, key, "") {
		return errPurposeNameTaken
	}
	r.ownerRows(owner)[p.ID] = p
	return nil
}
func (r *memoryPurposeRepo) rawUpdateCA2(_ context.Context, owner, id string, name *string, noDispatch *bool) (MachinePurpose, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return MachinePurpose{}, r.failWrite
	}
	p, ok := r.purposes[owner][id]
	if !ok {
		return MachinePurpose{}, errPurposeNotFound
	}
	if name != nil && *name != p.Name {
		if p.Preset != "" {
			return MachinePurpose{}, errPurposePresetLocked
		}
		_, key, err := normalizePurposeName(*name)
		if err != nil {
			return MachinePurpose{}, err
		}
		if r.nameTaken(owner, key, id) {
			return MachinePurpose{}, errPurposeNameTaken
		}
		p.Name = *name
	}
	if noDispatch != nil {
		p.NoDispatch = *noDispatch
	}
	r.purposes[owner][id] = p
	return p, nil
}
func (r *memoryPurposeRepo) rawDeleteCA2(_ context.Context, owner, id string, check func(MachinePurpose, []string) error) (bool, []string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return false, nil, r.failWrite
	}
	p, ok := r.purposes[owner][id]
	if !ok {
		return true, nil, nil
	}
	if p.Preset != "" {
		return false, nil, errPurposePresetLocked
	}
	machines := r.machinesOf(owner, id)
	if check != nil {
		if err := check(p, machines); err != nil {
			return false, nil, err
		}
	}
	for _, m := range machines {
		delete(r.refs[owner][m], id)
		if len(r.refs[owner][m]) == 0 {
			delete(r.refs[owner], m)
		}
	}
	delete(r.purposes[owner], id)
	return false, machines, nil
}
func (r *memoryPurposeRepo) rawSetMachineCA2(_ context.Context, owner, machineID string, purposeIDs []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return r.failWrite
	}
	set := map[string]bool{}
	for _, id := range purposeIDs {
		if _, ok := r.purposes[owner][id]; !ok {
			return errPurposeNotFound
		}
		set[id] = true
	}
	if len(set) == 0 {
		delete(r.ownerRefs(owner), machineID)
		return nil
	}
	r.ownerRefs(owner)[machineID] = set
	return nil
}
func (r *memoryPurposeRepo) rawForgetOwnerCA2(_ context.Context, owner string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return r.failWrite
	}
	delete(r.purposes, owner)
	delete(r.refs, owner)
	return nil
}
func (r *memoryPurposeRepo) rawForgetMachineCA2(_ context.Context, machineID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failWrite != nil {
		return r.failWrite
	}
	for _, byMachine := range r.refs {
		delete(byMachine, machineID)
	}
	return nil
}

type ca2PurposeKey = ext.Ca2PurposeKey
type ca2PurposeTxKey = ext.Ca2PurposeTxKey
type ca2PurposeTxValue = ext.Ca2PurposeTxValue
type ca2PurposeBinding struct {
	purposeGeneration atomic.Uint64
	purposeRows       *cache.Entity[ca2PurposeKey, []MachinePurpose]
	purposeRefs       *cache.Entity[ca2PurposeKey, map[string][]string]
	purposeTxRows     *cache.Entity[*ca2PurposeTxKey, ca2PurposeTxValue]
	purposeTxRefs     *cache.Entity[*ca2PurposeTxKey, []string]
	purposeTxCount    *cache.Entity[*ca2PurposeTxKey, int]
}

func (b *ca2PurposeBinding) keyPurposeCA2(owner string) ca2PurposeKey {
	return ca2PurposeKey{Owner: owner, Generation: b.purposeGeneration.Load()}
}
func (b *ca2PurposeBinding) bindPurposeCA2(registry *cache.Registry, rows func(context.Context, string) ([]MachinePurpose, bool, error), refs func(context.Context, string) (map[string][]string, bool, error), ttl time.Duration) {
	b.purposeRows = cache.NewEntity(registry, cache.EntitySpec[ca2PurposeKey, []MachinePurpose]{
		Name: "ca2.purposes", Table: "machine_purposes", MaxEntries: 2048, TTL: ttl, NegativeTTL: ttl,
		Owner: func(k ca2PurposeKey) string { return k.Owner }, Load: func(ctx context.Context, k ca2PurposeKey) ([]MachinePurpose, bool, error) { return rows(ctx, k.Owner) },
		OnInvalidate: func(k ca2PurposeKey) { b.invalidatePurposeOwnerCA2(k.Owner) },
	})
	b.purposeRefs = cache.NewEntity(registry, cache.EntitySpec[ca2PurposeKey, map[string][]string]{
		Name: "ca2.purpose-refs", Table: "machine_purpose_refs", MaxEntries: 2048, TTL: ttl, NegativeTTL: ttl,
		Owner: func(k ca2PurposeKey) string { return k.Owner }, Load: func(ctx context.Context, k ca2PurposeKey) (map[string][]string, bool, error) {
			return refs(ctx, k.Owner)
		},
		OnInvalidate: func(k ca2PurposeKey) { b.invalidatePurposeOwnerCA2(k.Owner) },
	})
	b.purposeTxRows = cache.NewEntity(registry, cache.EntitySpec[*ca2PurposeTxKey, ca2PurposeTxValue]{
		Name: "ca2.purposes.transaction", Table: "machine_purposes", MaxEntries: 1, NoStore: true, TTL: 30 * time.Second,
		Owner: func(k *ca2PurposeTxKey) string { return k.Owner }, Load: loadPurposeTxRowCA2,
	})
	b.purposeTxRefs = cache.NewEntity(registry, cache.EntitySpec[*ca2PurposeTxKey, []string]{
		Name: "ca2.purpose-refs.transaction", Table: "machine_purpose_refs", MaxEntries: 1, NoStore: true, TTL: 30 * time.Second,
		Owner: func(k *ca2PurposeTxKey) string { return k.Owner }, Load: loadPurposeTxRefsCA2,
	})
	b.purposeTxCount = cache.NewEntity(registry, cache.EntitySpec[*ca2PurposeTxKey, int]{
		Name: "ca2.purpose-refs.count", Table: "machine_purpose_refs", MaxEntries: 1, NoStore: true, TTL: 30 * time.Second,
		Owner: func(k *ca2PurposeTxKey) string { return k.Owner },
		Load: func(ctx context.Context, k *ca2PurposeTxKey) (int, bool, error) {
			var count int
			err := k.Tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_purpose_refs WHERE owner=? AND machine_id=?`, k.Owner, k.ID).Scan(&count)
			return count, err == nil, err
		},
	})
}
func bindPurposeRepoCA2(repo PurposeRepo, r *cache.Registry) {
	switch p := repo.(type) {
	case *mysqlPurposeRepo:
		p.bindPurposeCA2(r, p.purposeRowsCA2, p.purposeRefsCA2, 30*time.Second)
	case *memoryPurposeRepo:
		p.bindPurposeCA2(r, p.purposeRowsCA2, p.purposeRefsCA2, 30*time.Second)
	}
}
func invalidatePurposeCA2(repo PurposeRepo, owner string, all bool) {
	var b *ca2PurposeBinding
	switch r := repo.(type) {
	case *memoryPurposeRepo:
		b = &r.ca2PurposeBinding
	case *mysqlPurposeRepo:
		b = &r.ca2PurposeBinding
	}
	if b == nil {
		return
	}
	if all {
		b.purposeGeneration.Add(1)
	} else {
		b.invalidatePurposeOwnerCA2(owner)
	}
}
func (b *ca2PurposeBinding) invalidatePurposeOwnerCA2(owner string) {
	key := b.keyPurposeCA2(owner)
	if b.purposeRows != nil {
		b.purposeRows.Invalidate(key)
	}
	if b.purposeRefs != nil {
		b.purposeRefs.Invalidate(key)
	}
}
func (b *ca2PurposeBinding) writePurposeCA2(ctx context.Context, owner string, fn func(context.Context) error) error {
	if b.purposeRows == nil {
		return fn(ctx)
	}
	key := b.keyPurposeCA2(owner)
	return b.purposeRows.Write(ctx, key, func(ctx context.Context) error { return b.purposeRefs.Write(ctx, key, fn) })
}
func (b *ca2PurposeBinding) loadPurposeCA2(ctx context.Context, owner string) (purposeData, error) {
	key := b.keyPurposeCA2(owner)
	rows, _, err := b.purposeRows.Get(ctx, key)
	if err != nil {
		return purposeData{}, err
	}
	refs, _, err := b.purposeRefs.Get(ctx, key)
	if err != nil {
		return purposeData{}, err
	}
	out := purposeData{Purposes: append([]MachinePurpose(nil), rows...), Refs: map[string][]string{}}
	for machine, ids := range refs {
		out.Refs[machine] = append([]string(nil), ids...)
	}
	return out, nil
}
func (r *mysqlPurposeRepo) purposeRowsCA2(ctx context.Context, owner string) ([]MachinePurpose, bool, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT id, name, COALESCE(preset,''), no_dispatch FROM machine_purposes WHERE owner=?`, owner)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := make([]MachinePurpose, 0)
	for rows.Next() {
		var p MachinePurpose
		if err := rows.Scan(&p.ID, &p.Name, &p.Preset, &p.NoDispatch); err != nil {
			return nil, false, err
		}
		out = append(out, p)
	}
	return out, len(out) > 0, rows.Err()
}
func (r *mysqlPurposeRepo) purposeRefsCA2(ctx context.Context, owner string) (map[string][]string, bool, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT machine_id, purpose_id FROM machine_purpose_refs WHERE owner=? ORDER BY machine_id, purpose_id`, owner)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	refs := map[string][]string{}
	for rows.Next() {
		var machine, purpose string
		if err := rows.Scan(&machine, &purpose); err != nil {
			return nil, false, err
		}
		refs[machine] = append(refs[machine], purpose)
	}
	return refs, true, rows.Err()
}
func (r *memoryPurposeRepo) purposeRowsCA2(_ context.Context, owner string) ([]MachinePurpose, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failRead != nil {
		return nil, false, r.failRead
	}
	rows := make([]MachinePurpose, 0)
	for _, p := range r.purposes[owner] {
		rows = append(rows, p)
	}
	return rows, len(rows) > 0, nil
}
func (r *memoryPurposeRepo) purposeRefsCA2(_ context.Context, owner string) (map[string][]string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failRead != nil {
		return nil, false, r.failRead
	}
	refs := map[string][]string{}
	for machine, set := range r.refs[owner] {
		for id := range set {
			refs[machine] = append(refs[machine], id)
		}
		sort.Strings(refs[machine])
	}
	return refs, true, nil
}
func loadPurposeTxRowCA2(ctx context.Context, k *ca2PurposeTxKey) (ca2PurposeTxValue, bool, error) {
	return queryPurposeTxRowCA2(ctx, k, "")
}
func lockedPurposeTxRowCA2(ctx context.Context, k *ca2PurposeTxKey) (ca2PurposeTxValue, bool, error) {
	return queryPurposeTxRowCA2(ctx, k, " FOR UPDATE")
}
func queryPurposeTxRowCA2(ctx context.Context, k *ca2PurposeTxKey, lock string) (ca2PurposeTxValue, bool, error) {
	var out ca2PurposeTxValue
	var err error
	if k.ExistsOnly {
		err = k.Tx.QueryRowContext(ctx, `SELECT 1 FROM machine_purposes WHERE owner=? AND id=?`+lock, k.Owner, k.ID).Scan(&out.One)
	} else {
		p := &out.Row
		err = k.Tx.QueryRowContext(ctx, `SELECT id, name, COALESCE(preset,''), no_dispatch FROM machine_purposes WHERE owner=? AND id=?`+lock, k.Owner, k.ID).Scan(&p.ID, &p.Name, &p.Preset, &p.NoDispatch)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	return out, err == nil, err
}
func loadPurposeTxRefsCA2(ctx context.Context, k *ca2PurposeTxKey) ([]string, bool, error) {
	return queryPurposeTxRefsCA2(ctx, k, "")
}
func lockedPurposeTxRefsCA2(ctx context.Context, k *ca2PurposeTxKey) ([]string, bool, error) {
	return queryPurposeTxRefsCA2(ctx, k, " FOR UPDATE")
}
func queryPurposeTxRefsCA2(ctx context.Context, k *ca2PurposeTxKey, lock string) ([]string, bool, error) {
	rows, err := k.Tx.QueryContext(ctx, `SELECT machine_id FROM machine_purpose_refs WHERE owner=? AND purpose_id=?`+lock, k.Owner, k.ID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	machines := make([]string, 0)
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, false, err
		}
		machines = append(machines, m)
	}
	return machines, true, rows.Err()
}
func insertLegacyPurposeRefCA2(ctx context.Context, tx *sql.Tx, owner, machine, purpose string) error {
	_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO machine_purpose_refs (owner, machine_id, purpose_id) VALUES (?,?,?)`, owner, machine, purpose)
	return err
}

const machinePurposeDeleteSQLCA2 = `DELETE FROM machine_purpose_refs WHERE owner=? AND machine_id=?`
const machinePurposeMoveSQLCA2 = `UPDATE machine_purpose_refs SET machine_id=? WHERE owner=? AND machine_id=?`

func (a *App) purposeBindingCA2() *ca2PurposeBinding {
	if a.purposes != nil {
		switch r := a.purposes.repo.(type) {
		case *mysqlPurposeRepo:
			return &r.ca2PurposeBinding
		case *memoryPurposeRepo:
			return &r.ca2PurposeBinding
		}
	}
	return nil
}

// Both purpose aliases surround the original audited identity transaction. The
// existing CA1 authorization and Resident scopes retain their order and ownership.
func (a *App) identityPurposeTransactionCA2(ctx context.Context, entry AuditEntry, mutate func(context.Context, *sql.Tx) error) error {
	run := func(ctx context.Context) error { return a.identityTransactionCA1(ctx, entry, mutate) }
	if b := a.purposeBindingCA2(); b != nil {
		return b.writePurposeCA2(ctx, entry.Actor, run)
	}
	return run(ctx)
}
func (a *App) countMachinePurposesCA2(ctx context.Context, tx *sql.Tx, owner, machine string) (int, error) {
	b := a.purposeBindingCA2()
	if b == nil || b.purposeTxCount == nil {
		return 0, errMachineUnavailable
	}
	count, _, err := b.purposeTxCount.Get(ctx, &ca2PurposeTxKey{Tx: tx, Owner: owner, ID: machine})
	return count, err
}
