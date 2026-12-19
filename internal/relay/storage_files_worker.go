package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type storageCleanupCursor struct{ owner, ticket string }

func storageCleanupDueQuery(table, ownerCol string, wrap bool) string {
	index := map[string]string{"agent_task_docs": "p0w_docs_ticket", "session_archives": "p0w_archives_ticket", "storage_custom_nodes": "p0w_custom_ticket"}[table]
	op, tie := ">", ">"
	if wrap {
		op, tie = "<", "<="
	}
	return "SELECT n." + ownerCol + ",n.trash_ticket FROM " + table + " n FORCE INDEX(" + index + ") STRAIGHT_JOIN storage_cleanup_tickets t FORCE INDEX(PRIMARY) ON t.id=n.trash_ticket AND t.owner=n." + ownerCol + " WHERE (n." + ownerCol + op + "? OR (n." + ownerCol + "=? AND n.trash_ticket" + tie + "?)) AND n.state IN ('trashed','purging') AND n.purge_after<=? AND t.confirmed_by=t.owner AND t.mode='trash' AND t.state='done' GROUP BY n." + ownerCol + ",n.trash_ticket ORDER BY n." + ownerCol + ",n.trash_ticket LIMIT ?"
}

// Expiry can only act on rows previously trashed by a confirmed ticket. The
// original ticket is the retained authorization; age alone never authorizes deletion.
func (p *trashStore) storageFilesRound(ctx context.Context, now time.Time) error {
	_, err := p.maintenanceLock(ctx, "files", func(ctx context.Context) error {
		rows, e := p.connection(ctx).QueryContext(ctx, "SELECT owner,id FROM storage_cleanup_tickets WHERE confirmed_by=owner AND state IN ('confirmed','executing','partially_failed','failed') AND updated_at<=? ORDER BY updated_at,id LIMIT 10", now.UTC())
		if e != nil {
			return e
		}
		type ticket struct{ owner, id string }
		var tickets []ticket
		for rows.Next() {
			var t ticket
			if e = rows.Scan(&t.owner, &t.id); e != nil {
				break
			}
			tickets = append(tickets, t)
		}
		e = errors.Join(e, rows.Err())
		_ = rows.Close()
		if e != nil {
			return e
		}
		var failures error
		for _, t := range tickets {
			if e = p.executeStorageTicketAt(ctx, t.owner, t.id, now); e != nil {
				failures = errors.Join(failures, e)
			}
		}
		for _, table := range p.expiryTables() {
			ownerCol := "owner"
			if table == "session_archives" {
				ownerCol = "account_id"
			}
			// Avoid an owner-ordered scan of historical rows when nothing is due.
			var pending bool
			if e = p.connection(ctx).QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+table+" WHERE state IN ('trashed','purging') AND purge_after<=? LIMIT 1)", now.UTC()).Scan(&pending); e != nil {
				return errors.Join(failures, e)
			}
			if !pending {
				continue
			}
			if p.cleanupCursors == nil {
				p.cleanupCursors = make(map[string]storageCleanupCursor)
			}
			cursor := p.cleanupCursors[table]
			readDue := func(wrap bool, limit int) ([]ticket, error) {
				rows, e := p.connection(ctx).QueryContext(ctx, storageCleanupDueQuery(table, ownerCol, wrap), cursor.owner, cursor.owner, cursor.ticket, now.UTC(), limit)
				if e != nil {
					return nil, e
				}
				defer rows.Close()
				var due []ticket
				for rows.Next() {
					var t ticket
					if e = rows.Scan(&t.owner, &t.id); e != nil {
						return nil, e
					}
					due = append(due, t)
				}
				return due, rows.Err()
			}
			due, e := readDue(false, 10)
			if e != nil {
				return errors.Join(failures, e)
			}
			if len(due) < 10 && cursor.owner != "" {
				wrapped, err := readDue(true, 10-len(due))
				if err != nil {
					return errors.Join(failures, err)
				}
				due = append(due, wrapped...)
			}
			if len(due) > 0 {
				last := due[len(due)-1]
				p.cleanupCursors[table] = storageCleanupCursor{last.owner, last.id}
			}
			for _, t := range due {
				if e = p.expireStorageTicket(ctx, t.owner, t.id, now); e != nil {
					failures = errors.Join(failures, e)
				}
			}
		}
		return failures
	})
	return err
}
func (p *trashStore) executeStorageTicketAt(ctx context.Context, owner, id string, now time.Time) error {
	return p.storageTicketLock(ctx, owner, id, func(ctx context.Context) error {
		return p.executeStorageTicketLocked(ctx, owner, id, now)
	})
}
func (p *trashStore) executeStorageTicketLocked(ctx context.Context, owner, id string, now time.Time) error {
	t, err := p.storageReadTicket(ctx, p.connection(ctx), owner, id, false)
	if err != nil {
		return err
	}
	if err = p.checkKinds(t); err != nil {
		// Keep the whole ticket intact. Its provider may return after an edition change.
		// Moving the due time lets the next batch reach other confirmed tickets.
		_, deferErr := p.connection(ctx).ExecContext(ctx, `UPDATE storage_cleanup_tickets SET updated_at=?
            WHERE owner=? AND id=? AND confirmed_by=owner AND confirmed_at IS NOT NULL AND mode='purge'
              AND state IN ('confirmed','executing','partially_failed','failed') AND updated_at<=?`,
			now.UTC().Add(storageCleanupRetryDelay(1)), owner, id, now.UTC())
		return errors.Join(err, deferErr)
	}
	if t.ConfirmedAt == nil || t.Mode != "purge" {
		return storageErr("storage_confirm_requires_user")
	}
	prior := map[string]storageCleanupResult{}
	for _, r := range t.Results {
		prior[storageResultKey(r)] = r
	}
	results := make([]storageCleanupResult, len(t.Items))
	for n, i := range t.Items {
		r, ok := prior[storageItemKey(i)]
		if !ok {
			r = storageCleanupResult{Kind: i.Kind, ID: i.ID, Path: i.Path, Version: i.Version, State: "pending"}
		}
		results[n] = r
	}
	for n, i := range t.Items {
		r := results[n]
		// A successful external delete is durable before the next item is attempted.
		if r.State == "purged" || r.State == "trashed" || r.Exhausted || (r.NextAttemptAt != nil && now.Before(*r.NextAttemptAt)) {
			continue
		}
		r.NextAttemptAt = nil
		if run := p.handlers[i.Kind].Execute; run != nil {
			r, err = run(ctx, t, i, results, n, now)
			if err != nil {
				return err
			}
		} else {
			// Persist the attempt before any external side effect. A crash after the last
			// claim must park the item rather than grant it another uncounted attempt.
			if r.Attempts >= storageCleanupMaxAttempts {
				if err = p.recoverStorageExhaustedResult(ctx, t, i, &r, now); err != nil {
					return err
				}
				results[n] = r
				if err = p.storageSaveResults(ctx, t, results, now); err != nil {
					return err
				}
				continue
			}
			r.Attempts++
			r.State = "executing"
			r.Error = ""
			claimUntil := now.Add(storageCleanupRetryDelay(r.Attempts))
			r.NextAttemptAt = &claimUntil
			results[n] = r
			if err = p.storageSaveResults(ctx, t, results, now); err != nil {
				return err
			}
			if purge := p.handlers[i.Kind].PurgeExternal; purge != nil {
				err = purge(ctx, t, i)
			} else {
				err = p.purgeStorageItem(ctx, owner, i, false, now)
			}
			if err != nil {
				storageFailResult(&r, now, err)
			} else {
				r.State = "purged"
				r.Error = ""
				r.NextAttemptAt = nil
			}
		}
		if p.handlers[i.Kind].PurgeExternal != nil {
			if r.State == "purged" {
				r.FreedBytes = i.Bytes
			}
		} else {
			r.FreedBytes, err = p.freedBytes(ctx, p.connection(ctx), t, i, r.State)
			if err != nil {
				return err
			}
		}
		results[n] = r
		if err = p.storageSaveResults(ctx, t, results, now); err != nil {
			return err
		}
		if schedule := p.handlers[i.Kind].Schedule; schedule != nil {
			if err = schedule(ctx, owner, i.ID, id, r); err != nil {
				return err
			}
		}
	}
	return nil
}

// Reconcile durable source state before parking an interrupted final attempt.
// This reads facts only; it must never issue another external deletion.
func (p *trashStore) recoverStorageExhaustedResult(ctx context.Context, t storageCleanup, i storageFileItem, r *storageCleanupResult, now time.Time) error {
	storageFailResult(r, now, storageErr("storage_delete_failed"))
	if reconcile := p.handlers[i.Kind].ReconcileExternal; reconcile != nil {
		return reconcile(ctx, t, i, r)
	}
	table, where, args := storageItemWhere(i)
	values := append([]any{t.Owner}, args...)
	var state string
	err := p.connection(ctx).QueryRowContext(ctx, "SELECT state FROM "+table+" WHERE "+storageItemOwnerColumn(i)+"=? AND "+where, values...).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	r.FreedBytes, err = p.freedBytes(ctx, p.connection(ctx), t, i, state)
	if err != nil {
		return err
	}
	if state == "purged" {
		r.State = "purged"
		r.Error = ""
		r.Exhausted = false
		r.NextAttemptAt = nil
	}
	return nil
}

func (p *trashStore) expireStorageTicket(ctx context.Context, owner, id string, now time.Time) error {
	return p.storageTicketLock(ctx, owner, id, func(ctx context.Context) error {
		t, err := p.storageReadTicket(ctx, p.connection(ctx), owner, id, false)
		if err != nil {
			return err
		}
		if t.ConfirmedAt == nil || t.Mode != "trash" {
			return storageErr("storage_confirm_requires_user")
		}
		if err = p.checkKinds(t); err != nil {
			return err
		}
		for n, i := range t.Items {
			if n >= len(t.Results) {
				return storageErr("storage_usage_unavailable")
			}
			r := &t.Results[n]
			if r.Expiry != nil && r.Expiry.Attempts >= storageCleanupMaxAttempts && !r.Expiry.Exhausted {
				r.Expiry.Exhausted = true
				r.Expiry.NextAttemptAt = nil
				r.Expiry.Error = "storage_delete_failed"
				if err = p.storageSaveResults(ctx, t, t.Results, now); err != nil {
					return err
				}
			}
			if r.Expiry != nil && (r.Expiry.Done || r.Expiry.Exhausted || (r.Expiry.NextAttemptAt != nil && now.Before(*r.Expiry.NextAttemptAt))) {
				continue
			}
			// A restored or already purged item needs no further expiry operation.
			table, where, args := storageItemWhere(i)
			values := append([]any{owner}, args...)
			var state string
			var until sql.NullTime
			err = p.connection(ctx).QueryRowContext(ctx, "SELECT state,purge_after FROM "+table+" WHERE "+storageItemOwnerColumn(i)+"=? AND "+where, values...).Scan(&state, &until)
			if errors.Is(err, sql.ErrNoRows) || err == nil && (state == "active" || state == "purged" || !until.Valid || now.Before(until.Time)) {
				continue
			}
			if err != nil {
				return err
			}
			attempt := 1
			if r.Expiry != nil {
				attempt = r.Expiry.Attempts + 1
			}
			progress := &storageCleanupRetry{Attempts: attempt}
			claimUntil := now.Add(storageCleanupRetryDelay(attempt))
			progress.NextAttemptAt = &claimUntil
			progress.Error = "storage_delete_in_progress"
			r.Expiry = progress
			if err = p.storageSaveResults(ctx, t, t.Results, now); err != nil {
				return err
			}
			if err = p.purgeStorageItem(ctx, owner, i, true, now); err != nil {
				failed := storageCleanupResult{Attempts: attempt}
				storageFailResult(&failed, now, err)
				progress.Error = failed.Error
				progress.Exhausted = failed.Exhausted
				progress.NextAttemptAt = failed.NextAttemptAt
			} else {
				progress.NextAttemptAt = nil
				progress.Error = ""
				progress.Done = true
			}
			r.Expiry = progress
			if err = p.storageSaveResults(ctx, t, t.Results, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// storageArchivePurgePasses bounds how often one purge re-reads its references
// after deleting objects outside the transaction; a later run resumes the rest.
const storageArchivePurgePasses = 4

// purgeStorageItem purges one item. An archive's objects are deleted between
// passes, never while a pass holds its row locks: a pass that still has objects
// to delete commits its purging claim and returns them, and only a pass that
// finds nothing left to delete under its locks retires the source row.
func (p *trashStore) purgeStorageItem(ctx context.Context, owner string, i storageFileItem, expiry bool, now time.Time) error {
	deleted := map[string]bool{}
	for pass := 1; ; pass++ {
		pending, err := p.purgeStorageItemPass(ctx, owner, i, expiry, now, deleted)
		if err != nil || len(pending) == 0 {
			return err
		}
		if pass == storageArchivePurgePasses {
			return errors.New("storage_purge_references_changed")
		}
		if err := p.deleteArchiveObjects(ctx, owner, i, pending); err != nil {
			return err
		}
		for _, key := range pending {
			deleted[key] = true
		}
	}
}

func (p *trashStore) purgeStorageItemPass(ctx context.Context, owner string, i storageFileItem, expiry bool, now time.Time, deleted map[string]bool) ([]string, error) {
	table, where, args := storageItemWhere(i)
	tx, err := p.connection(ctx).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = storageFileLock(ctx, tx, owner); err != nil {
		return nil, err
	}
	var crossRefs []string
	if i.Kind == "archive" {
		// compat: T-07
		stage := v1cStagingID(i.ID)
		realID := i.Path
		if realID == "" {
			realID = stage
		}
		// A grantee's archive names a stream the machine owner holds: lock it by session.
		if _, err := readIDList(ctx, tx, `SELECT session_id FROM conv_streams WHERE session_id IN (?,?) ORDER BY session_id FOR UPDATE`,
			realID, stage); err != nil {
			return nil, err
		}
		// Other accounts' rows for the session keep its stream. They are read
		// before deleting the stage leaves gap locks, so after that this pass
		// only waits on rows of its own account.
		if i.Path != "" {
			if crossRefs, err = readIDList(ctx, tx, `SELECT id FROM session_archives WHERE session_id=? AND account_id<>? AND status<>'deleted' AND state<>'purged' ORDER BY id FOR SHARE`,
				i.Path, owner); err != nil {
				return nil, err
			}
		}
		if err := deleteConvV1Stage(ctx, tx, stage); err != nil {
			return nil, err
		}
	}
	var state, ticket string
	var until sql.NullTime
	values := append([]any{owner}, args...)
	err = tx.QueryRowContext(ctx, "SELECT state,trash_ticket,purge_after FROM "+table+" WHERE "+storageItemOwnerColumn(i)+"=? AND "+where+" FOR UPDATE", values...).Scan(&state, &ticket, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if state == "purged" {
		return nil, nil
	}
	if expiry {
		if state != "trashed" && state != "purging" {
			return nil, nil
		}
		if !until.Valid || now.Before(until.Time) {
			return nil, nil
		}
	} else if state != "purging" {
		return nil, storageErr("storage_preview_stale")
	}
	if err = storageSetPurgingTx(ctx, tx, owner, i); err != nil {
		return nil, err
	}
	if i.Kind == "action_file" || i.Kind == "action_file_versions" {
		var content []byte
		var created time.Time
		if err = tx.QueryRowContext(ctx, "SELECT content,created_at FROM agent_task_docs WHERE owner=? AND task_id=? AND path=? AND version=?", owner, i.ActionID, i.Path, i.Version).Scan(&content, &created); err != nil {
			return nil, err
		}
		if p.kinds != nil {
			if err = p.kinds.DocumentRemoved(ctx, tx, ActionDocPut{Owner: owner, TaskID: i.ActionID, Path: i.Path, Content: content, Now: now}, i.Version, created); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE agent_task_docs SET state='purged',content='',size=0 WHERE owner=? AND task_id=? AND path=? AND version=?", owner, i.ActionID, i.Path, i.Version); err != nil {
			return nil, err
		}
		if err = storageSyncRefsTx(ctx, tx, owner, i.ActionID, "doc_link", storageRefSource(i.Path, i.Version), ""); err != nil {
			return nil, err
		}
		if err = p.fileAudit(ctx, tx, owner, owner, "purge", storageItemKey(i), "purged"); err != nil {
			return nil, err
		}
		return nil, tx.Commit()
	}
	// Persist the claim before deleting any object. Failure retains its source row
	// and state; the same job resumes after restart, including delete/HEAD gaps.
	if i.Kind == "archive" {
		pending, err := p.purgeArchiveItemTx(ctx, tx, owner, ticket, i, deleted, len(crossRefs) > 0)
		if err != nil || len(pending) > 0 {
			return pending, err
		}
		if p.onArchivePurged != nil && i.Path != "" {
			p.onArchivePurged(i.Path) // For archive items, Path is the stored session_id.
		}
		return nil, nil
	}
	if purge := p.handlers[i.Kind].PurgeLocked; purge != nil {
		return nil, purge(ctx, tx, owner, ticket, i)
	}
	return nil, storageErr("storage_invalid_request")
}
