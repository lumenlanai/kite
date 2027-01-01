package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
)

const (
	storageUserPreviewTTL  = 30 * time.Minute
	storageAgentPreviewTTL = 24 * time.Hour
	// A machine removal's purge group waits for the owner a day: it is a card in Waiting on you.
	storageMachinePurgeTTL = 24 * time.Hour
)

func (p *trashStore) previewStorageTx(ctx context.Context, tx *sql.Tx, owner, actorKind, actorID, mode string, selections []storageSelection, unknown bool, external ...map[string][]storageFileRef) (storageCleanup, error) {
	items, err := p.selectStorageTx(ctx, tx, owner, selections, mode)
	if err != nil {
		return storageCleanup{}, err
	}
	if len(external) > 0 {
		if err = storageMergeExternal(items, external[0]); err != nil {
			return storageCleanup{}, err
		}
	}
	now := time.Now().UTC()
	t := storageCleanup{ID: storageNewID("sc_"), Mode: mode, State: "previewed", Items: items, ExternalRefsUnknown: unknown, CreatedAt: now, ExpiresAt: now.Add(storageUserPreviewTTL), Results: []storageCleanupResult{}}
	if actorKind != "user" {
		t.State = "awaiting_user"
		t.ExpiresAt = now.Add(storageAgentPreviewTTL)
		t.DecisionID = t.ID
	}
	t.Owner = owner
	t.ActorKind = actorKind
	t.ActorID = actorID
	t.Selections = selections
	t.Hash = storageHash(items)
	for _, i := range items {
		t.Bytes += i.Bytes
	}
	ss, _ := json.Marshal(selections)
	ii, _ := json.Marshal(items)
	_, err = tx.ExecContext(ctx, `INSERT INTO storage_cleanup_tickets(id,owner,actor_kind,actor_id,mode,selections,items,items_hash,refs,external_refs_unknown,state,decision_id,expires_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,JSON_ARRAY(),?,?,?,?,?,?)`, t.ID, owner, actorKind, actorID, mode, ss, ii, t.Hash, unknown, t.State, t.DecisionID, t.ExpiresAt, now, now)
	if err != nil {
		return storageCleanup{}, err
	}
	auditActor := actorID
	if actorKind == "user" && actorID == archiveDeleteActor {
		auditActor = owner
	}
	if err = p.fileAudit(ctx, tx, owner, auditActor, "preview", t.ID, t.State); err != nil {
		return storageCleanup{}, err
	}
	return t, nil
}
func (p *trashStore) previewStorage(ctx context.Context, owner, actorKind, actorID, mode string, selections []storageSelection, unknown bool, external ...map[string][]storageFileRef) (storageCleanup, error) {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return storageCleanup{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = storageFileLock(ctx, tx, owner); err != nil {
		return storageCleanup{}, err
	}
	t, err := p.previewStorageTx(ctx, tx, owner, actorKind, actorID, mode, selections, unknown, external...)
	if err != nil {
		return t, err
	}
	return t, tx.Commit()
}
func (p *trashStore) storageReadTicket(ctx context.Context, q queryRower, owner, id string, lock bool) (storageCleanup, error) {
	var t storageCleanup
	var selections, items, job []byte
	var confirmed sql.NullTime
	query := `SELECT id,decision_id,mode,state,items,external_refs_unknown,expires_at,created_at,owner,actor_kind,actor_id,items_hash,confirm_key,selections,job,confirmed_at FROM storage_cleanup_tickets WHERE owner=? AND id=?`
	if lock {
		query += " FOR UPDATE"
	}
	err := q.QueryRowContext(ctx, query, owner, id).Scan(&t.ID, &t.DecisionID, &t.Mode, &t.State, &items, &t.ExternalRefsUnknown, &t.ExpiresAt, &t.CreatedAt, &t.Owner, &t.ActorKind, &t.ActorID, &t.Hash, &t.ConfirmKey, &selections, &job, &confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return t, storageErr("storage_item_not_found")
	}
	if err != nil {
		return t, err
	}
	if err = json.Unmarshal(items, &t.Items); err != nil {
		return t, err
	}
	if err = json.Unmarshal(selections, &t.Selections); err != nil {
		return t, err
	}
	if confirmed.Valid {
		t.ConfirmedAt = &confirmed.Time
	}
	t.Results = []storageCleanupResult{}
	if len(job) > 0 {
		if err = json.Unmarshal(job, &t.Results); err != nil {
			return t, err
		}
	}
	for _, i := range t.Items {
		t.Bytes += i.Bytes
	}
	if (t.State == "awaiting_user" || t.State == "previewed") && time.Now().After(t.ExpiresAt) {
		t.State = "expired"
	}
	// Project object work has its own bounded queue. Even after metadata retries
	// stop, reconcile durable object tombstones into results before aggregating Job.
	if p.kinds != nil && t.Mode == "purge" && t.ConfirmedAt != nil {
		itemsByKey := map[string]storageFileItem{}
		for _, item := range t.Items {
			itemsByKey[storageItemKey(item)] = item
		}
		for n, r := range t.Results {
			if r.Kind != "project_purge" {
				continue
			}
			item, ok := itemsByKey[storageResultKey(r)]
			if !ok {
				continue
			}
			t.Results[n].FreedBytes, err = p.kinds.FreedBytes(ctx, q, t, item)
			if err != nil {
				return t, err
			}
		}
	}
	t.Job, err = storageCleanupJobOf(ctx, q, t)
	return t, err
}
func (p *trashStore) getStorageCleanup(ctx context.Context, owner, id string) (storageCleanup, error) {
	return p.storageReadGroupTx(ctx, p.db, owner, id)
}

// userPresent is derived exclusively from the signed web/native App identity by
// the HTTP boundary. No MCP tool accepts it or exposes a confirmation operation.
func (p *trashStore) confirmStorage(ctx context.Context, owner, id, key string, userPresent, refsAcknowledged bool, external ...map[string][]storageFileRef) (storageCleanup, error) {
	if !userPresent {
		return storageCleanup{}, storageErr("storage_confirm_requires_user", map[string]any{"decisionId": id})
	}
	if !ids.ValidIdemKey(key) {
		return storageCleanup{}, storageErr("storage_invalid_request")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return storageCleanup{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = storageFileLock(ctx, tx, owner); err != nil {
		return storageCleanup{}, err
	}
	t, err := p.storageReadTicket(ctx, tx, owner, id, true)
	if err != nil {
		return t, err
	}
	if t.ConfirmKey != "" {
		if t.ConfirmKey != key {
			return t, storageErr("storage_preview_used")
		}
		return t, nil
	}
	if t.State == "expired" {
		return t, p.storageClosePreviewTx(ctx, tx, &t, "expired", "storage_preview_expired")
	}
	if t.State != "awaiting_user" && t.State != "previewed" {
		return t, storageErr("storage_preview_stale")
	}
	if err = p.checkKinds(t); err != nil {
		return t, err
	}
	refs := false
	for _, i := range t.Items {
		refs = refs || len(i.Refs) > 0
	}
	if (refs || (t.Mode == "purge" && t.ExternalRefsUnknown)) && !refsAcknowledged {
		return t, storageErr("storage_references_ack_required")
	}
	var current map[string][]storageFileRef
	if len(external) > 0 {
		current = external[0]
	}
	items, stale, err := p.storagePreviewCurrentTx(ctx, tx, owner, t, current)
	if err != nil {
		return t, err
	}
	if stale != "" {
		return t, p.storageClosePreviewTx(ctx, tx, &t, "stale", stale)
	}
	if err = p.confirmStorageTicketTx(ctx, tx, owner, &t, items, key); err != nil {
		return t, err
	}
	if err = tx.Commit(); err != nil {
		return t, err
	}
	return p.getStorageCleanup(ctx, owner, id)
}

// confirmStorageTicketTx applies one checked preview under the caller's locks:
// trash moves its items now, purge stages them for the worker.
func (p *trashStore) confirmStorageTicketTx(ctx context.Context, tx *sql.Tx, owner string, t *storageCleanup, items []storageFileItem, key string) error {
	if t.Mode == "trash" {
		for _, i := range items {
			trash := storageTrashItemTx
			if kind, ok := p.handlers[i.Kind]; ok {
				if kind.Trash == nil {
					return storageErr("storage_permanent_only")
				}
				trash = kind.Trash
			}
			if err := trash(ctx, tx, owner, t.ID, i); err != nil {
				return err
			}
			t.Results = append(t.Results, storageCleanupResult{Kind: i.Kind, ID: i.ID, Path: i.Path, Version: i.Version, State: "trashed"})
		}
		t.State = "done"
	} else {
		for _, i := range items {
			if kind := p.handlers[i.Kind]; kind.Stage != nil {
				if err := kind.Stage(ctx, tx, owner, t.ID, i); err != nil {
					return err
				}
			} else if kind.PurgeExternal != nil {
				continue
			} else if err := storageSetPurgingTx(ctx, tx, owner, i); err != nil {
				return err
			}
		}
		t.State = "confirmed"
	}
	now := time.Now().UTC()
	t.ConfirmedAt = &now
	t.ConfirmKey = key
	b, _ := json.Marshal(t.Results)
	if _, err := tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state=?,confirm_key=?,confirmed_by=?,confirmed_at=UTC_TIMESTAMP(6),updated_at=UTC_TIMESTAMP(6),job=? WHERE owner=? AND id=?", t.State, key, owner, b, owner, t.ID); err != nil {
		return err
	}
	return p.fileAudit(ctx, tx, owner, owner, "confirm", t.ID, t.State)
}

// storagePreviewCurrentTx reselects a preview's items, adds the current
// external references and compares the result with what the user was shown.
// A non-empty stale code means confirming the preview would close it.
func (p *trashStore) storagePreviewCurrentTx(ctx context.Context, tx *sql.Tx, owner string, t storageCleanup, external map[string][]storageFileRef) ([]storageFileItem, string, error) {
	items, err := p.selectStorageTx(ctx, tx, owner, t.Selections, t.Mode)
	if err != nil {
		var domain *storageFileError
		if errors.As(err, &domain) {
			return nil, domain.Code, nil
		}
		return nil, "", err
	}
	if err = storageMergeExternal(items, external); err != nil {
		return nil, "", err
	}
	if storageHash(items) != t.Hash {
		return nil, "storage_preview_stale", nil
	}
	return items, "", nil
}
func storageItemWhere(i storageFileItem) (string, string, []any) {
	switch i.Kind {
	case "action_file", "action_file_versions":
		return "agent_task_docs", "task_id=? AND path=? AND version=?", []any{i.ActionID, i.Path, i.Version}
	case "archive":
		return "session_archives", "id=?", []any{i.ID}
	default:
		return "storage_custom_nodes", "id=?", []any{i.ID}
	}
}
func storageItemOwnerColumn(i storageFileItem) string {
	if i.Kind == "archive" {
		return "account_id"
	}
	return "owner"
}
func storageTrashItemTx(ctx context.Context, tx *sql.Tx, owner, ticket string, i storageFileItem) error {
	table, where, args := storageItemWhere(i)
	set := "state='trashed',trashed_at=UTC_TIMESTAMP(6),purge_after=UTC_TIMESTAMP(6)+INTERVAL 30 DAY,trash_ticket=?"

	values := []any{ticket, owner}
	values = append(values, args...)
	_, err := tx.ExecContext(ctx, "UPDATE "+table+" SET "+set+" WHERE "+storageItemOwnerColumn(i)+"=? AND "+where+" AND state='active'", values...)
	return err
}
func storageSetPurgingTx(ctx context.Context, tx *sql.Tx, owner string, i storageFileItem) error {
	table, where, args := storageItemWhere(i)
	values := append([]any{owner}, args...)
	_, err := tx.ExecContext(ctx, "UPDATE "+table+" SET state='purging' WHERE "+storageItemOwnerColumn(i)+"=? AND "+where+" AND state IN ('active','trashed')", values...)
	return err
}
func (p *trashStore) rejectStorage(ctx context.Context, owner, id string, userPresent bool) error {
	if !userPresent {
		return storageErr("storage_confirm_requires_user")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	t, err := p.storageReadTicket(ctx, tx, owner, id, true)
	if err != nil {
		return err
	}
	if t.State != "awaiting_user" && t.State != "previewed" {
		return storageErr("storage_preview_stale")
	}
	if _, err = tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state='rejected',updated_at=UTC_TIMESTAMP(6) WHERE owner=? AND id=?", owner, id); err != nil {
		return err
	}
	if err = p.fileAudit(ctx, tx, owner, owner, "reject", id, "rejected"); err != nil {
		return err
	}
	return tx.Commit()
}

// Closing invalid intent is committed independently of the failed confirmation;
// no source byte state has changed at this point.
func (p *trashStore) storageClosePreviewTx(ctx context.Context, tx *sql.Tx, t *storageCleanup, state, code string) error {
	if err := p.storageClosePreviewRowTx(ctx, tx, t, state); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	t.State = state
	return storageErr(code)
}

// storageClosePreviewRowTx closes one open preview without committing.
func (p *trashStore) storageClosePreviewRowTx(ctx context.Context, tx *sql.Tx, t *storageCleanup, state string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state=?,updated_at=UTC_TIMESTAMP(6) WHERE id=? AND owner=? AND state IN ('awaiting_user','previewed')", state, t.ID, t.Owner); err != nil {
		return err
	}
	return p.fileAudit(ctx, tx, t.Owner, t.Owner, "preview_close", t.ID, state)
}

// storageReadGroupTx reads a ticket. The tickets one machine removal raised for
// an account share its first ticket's id as decision_id and read as one view:
// any member's id gives the group, under the group id.
func (p *trashStore) storageReadGroupTx(ctx context.Context, q queryer, owner, id string) (storageCleanup, error) {
	t, err := p.storageReadTicket(ctx, q, owner, id, false)
	if err != nil || t.ActorKind != "user" || t.DecisionID == "" {
		return t, err
	}
	members, err := readIDList(ctx, q, `SELECT id FROM storage_cleanup_tickets WHERE owner=? AND decision_id=? ORDER BY id`, owner, t.DecisionID)
	if err != nil {
		return t, err
	}
	tickets := make([]storageCleanup, 0, len(members))
	for _, member := range members {
		m, err := p.storageReadTicket(ctx, q, owner, member, false)
		if err != nil {
			return t, err
		}
		tickets = append(tickets, m)
	}
	return storageMergeGroup(ctx, q, tickets)
}

// storageMergeGroup joins a group's tickets: items, selections and results in
// member order, summed bytes, the group state of storageGroupState, then Job.
func storageMergeGroup(ctx context.Context, q queryRower, tickets []storageCleanup) (storageCleanup, error) {
	g := tickets[0]
	for _, t := range tickets {
		if t.ID == t.DecisionID {
			g = t
		}
	}
	g.ID, g.Bytes, g.ConfirmedAt = g.DecisionID, 0, nil
	g.Items, g.Selections, g.Results = []storageFileItem{}, []storageSelection{}, []storageCleanupResult{}
	for _, t := range tickets {
		g.Items = append(g.Items, t.Items...)
		g.Selections = append(g.Selections, t.Selections...)
		g.Results = append(g.Results, t.Results...)
		g.Bytes += t.Bytes
		g.ExternalRefsUnknown = g.ExternalRefsUnknown || t.ExternalRefsUnknown
		if t.ConfirmedAt != nil && (g.ConfirmedAt == nil || t.ConfirmedAt.Before(*g.ConfirmedAt)) {
			g.ConfirmedAt = t.ConfirmedAt
		}
	}
	g.State = storageGroupState(tickets, g.Results)
	g.Group = &ext.StorageCleanupGroup{ID: g.ID, Tickets: len(tickets), Items: len(g.Items), Bytes: g.Bytes}
	var err error
	g.Job, err = storageCleanupJobOf(ctx, q, g)
	return g, err
}

// storageGroupState folds member states. Confirmation and rejection move the
// whole group, so a mix outside these cases should not occur; it reads as
// executing.
func storageGroupState(tickets []storageCleanup, results []storageCleanupResult) string {
	count := map[string]int{}
	for _, t := range tickets {
		count[t.State]++
	}
	n := len(tickets)
	switch {
	case count["previewed"]+count["expired"] == n:
		if count["expired"] > 0 {
			return "expired"
		}
		return "previewed"
	case count["rejected"] == n || count["stale"] == n:
		return tickets[0].State
	case count["confirmed"]+count["executing"] > 0:
		return "executing"
	case count["done"]+count["partially_failed"]+count["failed"] == n:
		return storageResultState(results)
	}
	return "executing"
}

// storageLockGroupTx takes the owner lock, reads the group's members without a
// lock, then locks each by primary key in order. Any member that moved, or a
// count that changed, makes the group stale.
func (p *trashStore) storageLockGroupTx(ctx context.Context, tx *sql.Tx, owner, group string) ([]storageCleanup, error) {
	if err := storageFileLock(ctx, tx, owner); err != nil {
		return nil, err
	}
	return p.storageLockGroupMembersTx(ctx, tx, owner, group)
}

// storageLockGroupMembersTx is storageLockGroupTx for a caller already holding
// the owner lock.
func (p *trashStore) storageLockGroupMembersTx(ctx context.Context, tx *sql.Tx, owner, group string) ([]storageCleanup, error) {
	members, err := readIDList(ctx, tx, `SELECT id FROM storage_cleanup_tickets WHERE owner=? AND decision_id=? ORDER BY id`, owner, group)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, storageErr("storage_item_not_found")
	}
	tickets := make([]storageCleanup, 0, len(members))
	for _, member := range members {
		t, err := p.storageReadTicket(ctx, tx, owner, member, true)
		var domain *storageFileError
		if errors.As(err, &domain) && domain.Code == "storage_item_not_found" || err == nil && t.DecisionID != group {
			return nil, storageErr("storage_preview_stale")
		}
		if err != nil {
			return nil, err
		}
		tickets = append(tickets, t)
	}
	return tickets, nil
}

// storageGroupOpenTx is the state gate a group answer shares with a single
// ticket's: a group with an expired member closes as expired, committed, and
// only a group of open previews may go on.
func (p *trashStore) storageGroupOpenTx(ctx context.Context, tx *sql.Tx, tickets []storageCleanup) error {
	expired := false
	for _, t := range tickets {
		switch t.State {
		case "expired":
			expired = true
		case "previewed":
		default:
			return storageErr("storage_preview_stale")
		}
	}
	if expired {
		return p.storageCloseGroupTx(ctx, tx, tickets, "expired", "storage_preview_expired")
	}
	return nil
}

// storageCloseGroupTx closes every member in one commit.
func (p *trashStore) storageCloseGroupTx(ctx context.Context, tx *sql.Tx, tickets []storageCleanup, state, code string) error {
	for n := range tickets {
		if err := p.storageClosePreviewRowTx(ctx, tx, &tickets[n], state); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return storageErr(code)
}

// confirmStorageGroup confirms every ticket of a machine removal's group at
// once, with the single ticket's checks and state gate, under the owner lock
// and every member's row lock.
func (p *trashStore) confirmStorageGroup(ctx context.Context, owner, group, key string, userPresent, refsAcknowledged bool, external map[string][]storageFileRef) (storageCleanup, error) {
	if !userPresent {
		return storageCleanup{}, storageErr("storage_confirm_requires_user", map[string]any{"decisionId": group})
	}
	if !ids.ValidIdemKey(key) {
		return storageCleanup{}, storageErr("storage_invalid_request")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return storageCleanup{}, err
	}
	defer func() { _ = tx.Rollback() }()
	tickets, err := p.storageLockGroupTx(ctx, tx, owner, group)
	if err != nil {
		return storageCleanup{}, err
	}
	replay, used := true, true
	for _, t := range tickets {
		replay = replay && t.ConfirmKey == key
		used = used && t.ConfirmKey != ""
	}
	if replay {
		_ = tx.Rollback()
		return p.getStorageCleanup(ctx, owner, group)
	}
	if used {
		return storageCleanup{}, storageErr("storage_preview_used")
	}
	if err = p.storageGroupOpenTx(ctx, tx, tickets); err != nil {
		return storageCleanup{}, err
	}
	refs := false
	for _, t := range tickets {
		if err = p.checkKinds(t); err != nil {
			return storageCleanup{}, err
		}
		for _, i := range t.Items {
			refs = refs || len(i.Refs) > 0
		}
		refs = refs || t.Mode == "purge" && t.ExternalRefsUnknown
	}
	if refs && !refsAcknowledged {
		return storageCleanup{}, storageErr("storage_references_ack_required")
	}
	current := make([][]storageFileItem, len(tickets))
	for n, t := range tickets {
		items, stale, err := p.storagePreviewCurrentTx(ctx, tx, owner, t, external)
		if err != nil {
			return storageCleanup{}, err
		}
		if stale != "" {
			return storageCleanup{}, p.storageCloseGroupTx(ctx, tx, tickets, "stale", stale)
		}
		current[n] = items
	}
	for n := range tickets {
		if err = p.confirmStorageTicketTx(ctx, tx, owner, &tickets[n], current[n], key); err != nil {
			return storageCleanup{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return storageCleanup{}, err
	}
	return p.getStorageCleanup(ctx, owner, group)
}

// rejectStorageGroup rejects a whole group under the owner lock, the same
// order the fence uses when it rechecks a group ticket.
func (p *trashStore) rejectStorageGroup(ctx context.Context, owner, group string, userPresent bool) error {
	if !userPresent {
		return storageErr("storage_confirm_requires_user")
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	tickets, err := p.storageLockGroupTx(ctx, tx, owner, group)
	if err != nil {
		return err
	}
	if err = p.storageGroupOpenTx(ctx, tx, tickets); err != nil {
		return err
	}
	for _, t := range tickets {
		if _, err = tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state='rejected',updated_at=UTC_TIMESTAMP(6) WHERE owner=? AND id=?", owner, t.ID); err != nil {
			return err
		}
		if err = p.fileAudit(ctx, tx, owner, owner, "reject", t.ID, "rejected"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// storageGroupPreviewsTx makes one account's previews from a machine removal a
// group: every ticket takes the first ticket's id as decision_id, written once
// with the tickets, and waits storageMachinePurgeTTL.
func storageGroupPreviewsTx(ctx context.Context, tx *sql.Tx, owner string, tickets []storageCleanup) error {
	group, expires := tickets[0].ID, time.Now().UTC().Add(storageMachinePurgeTTL)
	members := make([]string, len(tickets))
	for n := range tickets {
		members[n] = tickets[n].ID
		tickets[n].DecisionID, tickets[n].ExpiresAt = group, expires
	}
	in, values := archiveIDPlaceholders(members)
	_, err := tx.ExecContext(ctx, `UPDATE storage_cleanup_tickets SET decision_id=?,expires_at=? WHERE owner=? AND id IN (`+in+`)`,
		append([]any{group, expires, owner}, values...)...)
	return err
}
