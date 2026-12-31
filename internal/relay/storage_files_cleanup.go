package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/kit/ids"
)

const (
	storageUserPreviewTTL  = 30 * time.Minute
	storageAgentPreviewTTL = 24 * time.Hour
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
	return p.storageReadTicket(ctx, p.db, owner, id, false)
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
	if t.Mode == "trash" {
		for _, i := range items {
			trash := storageTrashItemTx
			if kind, ok := p.handlers[i.Kind]; ok {
				if kind.Trash == nil {
					return t, storageErr("storage_permanent_only")
				}
				trash = kind.Trash
			}
			if err = trash(ctx, tx, owner, t.ID, i); err != nil {
				return t, err
			}
			t.Results = append(t.Results, storageCleanupResult{Kind: i.Kind, ID: i.ID, Path: i.Path, Version: i.Version, State: "trashed"})
		}
		t.State = "done"
	} else {
		for _, i := range items {
			if kind := p.handlers[i.Kind]; kind.Stage != nil {
				if err = kind.Stage(ctx, tx, owner, t.ID, i); err != nil {
					return t, err
				}
			} else if kind.PurgeExternal != nil {
				continue
			} else if err = storageSetPurgingTx(ctx, tx, owner, i); err != nil {
				return t, err
			}
		}
		t.State = "confirmed"
	}
	now := time.Now().UTC()
	t.ConfirmedAt = &now
	t.ConfirmKey = key
	b, _ := json.Marshal(t.Results)
	_, err = tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state=?,confirm_key=?,confirmed_by=?,confirmed_at=UTC_TIMESTAMP(6),updated_at=UTC_TIMESTAMP(6),job=? WHERE owner=? AND id=?", t.State, key, owner, b, owner, id)
	if err != nil {
		return t, err
	}
	if err = p.fileAudit(ctx, tx, owner, owner, "confirm", id, t.State); err != nil {
		return t, err
	}
	if err = tx.Commit(); err != nil {
		return t, err
	}
	return p.getStorageCleanup(ctx, owner, id)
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
	if _, err := tx.ExecContext(ctx, "UPDATE storage_cleanup_tickets SET state=?,updated_at=UTC_TIMESTAMP(6) WHERE id=? AND owner=? AND state IN ('awaiting_user','previewed')", state, t.ID, t.Owner); err != nil {
		return err
	}
	if err := p.fileAudit(ctx, tx, t.Owner, t.Owner, "preview_close", t.ID, state); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	t.State = state
	return storageErr(code)
}
