package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lumenlanai/kite/kit/ids"
)

// storageRestoreKey replaces a key within the 160 characters the tool promises
// but too long for the request store, which counts bytes and holds far fewer.
// Anything else is returned as written, to be accepted or refused as before.
func storageRestoreKey(key string) string {
	if key == "" || ids.ValidIdemKey(key) || strings.ContainsAny(key, "\x00\r\n") || utf8.RuneCountInString(key) > 160 {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "k" + hex.EncodeToString(sum[:])[:63]
}

func (p *trashStore) restoreStorage(ctx context.Context, owner, key string, selections []storageSelection) ([]storageFileItem, error) {
	key = storageRestoreKey(key)
	// The idempotency read precedes the task locks. Read quota after those locks
	// from the latest committed state, even if a writer held a lock first.
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = storageFileLock(ctx, tx, owner); err != nil {
		return nil, err
	}
	out := []storageFileItem{}
	replay, err := storageKeyReplay(ctx, tx, owner, "restore", key, selections, &out)
	if err != nil || replay {
		return out, err
	}
	// Resolve exact versions without deletion-only latest/reference restrictions.
	normalized := make([]storageSelection, len(selections))
	copy(normalized, selections)
	for n, s := range normalized {
		if s.Kind == "action_file_versions" || s.Kind == "trash" && s.ActionID != "" {
			normalized[n].Kind = "action_file"
		}
	}
	items, err := p.selectStorageTx(ctx, tx, owner, normalized, "purge")
	if err != nil {
		return nil, err
	}
	restoreIDs := map[string]bool{}
	for _, i := range items {
		if i.Kind == "custom" && i.State == "trashed" {
			restoreIDs[i.ID] = true
		}
	}
	var restoring []storageFileItem
	for _, i := range items {
		include := false
		for _, s := range selections {
			if s.ID == i.ID || i.Kind == "custom" && (s.Kind == "custom" || s.Kind == "trash") || s.ActionID == i.ActionID && (s.Path == i.Path || s.Kind == "action_folder" && strings.HasPrefix(i.Path, strings.TrimSuffix(s.Path, "/")+"/")) {
				if len(s.Versions) == 0 {
					include = true
				}
				for _, v := range s.Versions {
					if v == i.Version {
						include = true
					}
				}
			}
		}
		if !include || i.State != "trashed" {
			continue
		}
		if i.PurgeAfter == nil || !time.Now().Before(*i.PurgeAfter) {
			return nil, storageErr("storage_restore_expired")
		}
		restoring = append(restoring, i)
	}
	if err := p.checkDossierRestoreTx(ctx, tx, owner, restoring); err != nil {
		return nil, err
	}
	for _, i := range restoring {
		if restore := p.handlers[i.Kind].Restore; restore != nil {
			err = restore(ctx, tx, owner, i.ID, restoreIDs)
		} else {
			table, where, args := storageItemWhere(i)
			values := append([]any{owner}, args...)
			_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET state='active',trashed_at=NULL,purge_after=NULL,trash_ticket='' WHERE "+storageItemOwnerColumn(i)+"=? AND "+where+" AND state='trashed'", values...)
		}
		if err != nil {
			return nil, err
		}
		i.State = "active"
		i.PurgeAfter = nil
		out = append(out, i)
		if err = p.fileAudit(ctx, tx, owner, owner, "restore", storageItemKey(i), "active"); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, storageErr("storage_restore_expired")
	}
	if err = storageKeySave(ctx, tx, owner, "restore", key, selections, out); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func (p *trashStore) checkDossierRestoreTx(ctx context.Context, tx *sql.Tx, owner string, restoring []storageFileItem) error {
	files := map[string][]storageFileItem{}
	var actions []string
	for _, file := range restoring {
		if file.Kind == "action_file" || file.Kind == "action_file_versions" {
			if len(files[file.ActionID]) == 0 {
				actions = append(actions, file.ActionID)
			}
			files[file.ActionID] = append(files[file.ActionID], file)
		}
	}
	slices.Sort(actions)
	set := dossierLimits()
	for _, action := range actions {
		lanePaths, err := dossierLanePathsQ(ctx, tx, owner, action)
		if err != nil {
			return err
		}
		cards, err := dossierExpandCardsQ(ctx, tx, owner, action)
		if err != nil {
			return err
		}
		task, err := readTaskFreshCA2(ctx, tx, owner, action, false, false)
		if err != nil {
			return err
		}
		var used int64
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size),0) FROM agent_task_docs
			WHERE owner=? AND task_id=? AND state='active'`, owner, action).Scan(&used)
		if err != nil {
			return err
		}
		var need, bulk int64
		for _, file := range files[action] {
			var content []byte
			if dossierEssentialCandidate(file.Path, int(file.Bytes), lanePaths) {
				err := tx.QueryRowContext(ctx, `SELECT content FROM agent_task_docs WHERE owner=? AND task_id=? AND path=? AND version=?`,
					owner, action, file.Path, file.Version).Scan(&content)
				if err != nil {
					return err
				}
				if file.Bytes == 0 {
					content = []byte{}
				}
			}
			need += file.Bytes
			if dossierDocClass(file.Path, int(file.Bytes), content, lanePaths, false) == dossierBulk {
				bulk += file.Bytes
			}
		}
		limit := dossierExpandStateOf(cards, set).Limit
		rejectedLimit, rejectedBytes := int64(0), int64(0)
		switch {
		case used+bulk > limit:
			rejectedLimit, rejectedBytes = limit, bulk
		case used+need > set.Ceiling:
			rejectedLimit, rejectedBytes = set.Ceiling, need
		}
		if rejectedLimit != 0 {
			return storageErr("dossier_full", map[string]any{
				"actionId": action, "codename": task.Codename, "usedBytes": used,
				"limitBytes": rejectedLimit, "needBytes": rejectedBytes,
			})
		}
	}
	return nil
}

func (p *trashStore) storageSuggestionSelections(ctx context.Context, owner, id string) ([]storageSelection, error) {
	out := []storageSelection{}
	switch id {
	case "deerlight_incomplete_uploads":
		if p.kinds == nil {
			return nil, storageErr("storage_invalid_request")
		}
		items, err := p.kinds.DeerlightUploads(ctx, owner)
		if err != nil {
			return nil, err
		}
		for _, i := range items {
			out = append(out, storageSelection{Kind: "deerlight_upload", ID: i.ID})
		}
		return out, nil
	case "older_archives":
		rows, err := p.db.QueryContext(ctx, "SELECT id FROM session_archives WHERE account_id=? AND state='active' AND status='archived' ORDER BY archived_at,id LIMIT 50", owner)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			s := storageSelection{Kind: "archive"}
			if err = rows.Scan(&s.ID); err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		return out, rows.Err()
	case "old_action_versions":
		rows, err := storageTaskVersionsCA2(ctx, p.db, owner, false)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			s := storageSelection{Kind: "action_file_versions", ActionID: row.TaskID, Path: row.Path}
			if len(out) > 0 && out[len(out)-1].ActionID == s.ActionID && out[len(out)-1].Path == s.Path {
				out[len(out)-1].Versions = append(out[len(out)-1].Versions, row.Version)
			} else {
				s.Versions = []int{row.Version}
				out = append(out, s)
			}
		}
		return out, nil
	case "empty_trash":
		query := `SELECT 'action_file',task_id,path,version FROM agent_task_docs WHERE owner=? AND state='trashed'`
		args := []any{owner}
		if p.kinds != nil {
			query += ` UNION ALL SELECT 'custom',id,'',0 FROM storage_custom_nodes WHERE owner=? AND state='trashed'`
			args = append(args, owner)
		}
		query += ` UNION ALL SELECT 'archive',id,'',0 FROM session_archives WHERE account_id=? AND state='trashed' LIMIT 2001`
		rows, err := p.db.QueryContext(ctx, query, append(args, owner)...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var kind, identity, path string
			var v int
			if err = rows.Scan(&kind, &identity, &path, &v); err != nil {
				return nil, err
			}
			s := storageSelection{Kind: "trash", ID: identity}
			if kind == "action_file" {
				s.ID = ""
				s.ActionID = identity
				s.Path = path
				s.Versions = []int{v}
			}
			out = append(out, s)
		}
		if len(out) > 2000 {
			return nil, storageErr("storage_selection_too_large")
		}
		return out, rows.Err()
	default:
		return nil, storageErr("storage_invalid_request")
	}
}
