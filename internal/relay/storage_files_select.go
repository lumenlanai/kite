package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Selections freeze concrete source rows. Repeating this at confirmation catches
// new file versions, namespace edits, changed references and changed object metadata.
func (p *trashStore) selectStorageTx(ctx context.Context, tx *sql.Tx, owner string, selections []storageSelection, mode string) ([]storageFileItem, error) {
	if len(selections) == 0 || len(selections) > 2000 || (mode != "trash" && mode != "purge") {
		return nil, storageErr("storage_invalid_request")
	}
	archiveIDs := []any{}
	archiveSeen := map[string]bool{}
	for _, selection := range selections {
		if selection.Kind == "archive" || selection.Kind == "trash" && selection.ActionID == "" && !strings.HasPrefix(selection.ID, "sf_") {
			if !archiveSeen[selection.ID] {
				archiveSeen[selection.ID] = true
				archiveIDs = append(archiveIDs, selection.ID)
			}
		}
	}
	archives := map[string]storageFileItem{}
	if len(archiveIDs) > 0 {
		items, err := p.storageArchiveItems(ctx, tx, owner, "state<>'purged' AND status<>'deleted' AND id IN ("+strings.TrimSuffix(strings.Repeat("?,", len(archiveIDs)), ",")+") ORDER BY id FOR UPDATE", archiveIDs...)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			archives[item.ID] = item
		}
	}
	uploads := map[string]storageFileItem{}
	for _, selection := range selections {
		if selection.Kind == "deerlight_upload" {
			if mode != "purge" {
				return nil, storageErr("storage_permanent_only")
			}
			if p.kinds == nil {
				return nil, storageErr("storage_invalid_request")
			}
			items, err := p.kinds.DeerlightUploads(ctx, owner)
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				uploads[item.ID] = item
			}
			break
		}
	}
	out := []storageFileItem{}
	seen := map[string]bool{}
	for _, s := range selections {
		var items []storageFileItem
		var err error
		switch s.Kind {
		case "action_file", "action_folder", "action_file_versions":
			if s.ActionID == "" || !validDocPath(s.Path) {
				return nil, storageErr("storage_invalid_request")
			}
			// Same parent lock as PutDoc; no new version can race this snapshot.
			taskOwner, readErr := lockedTaskOwnerCA2(ctx, tx, s.ActionID)
			if err = readErr; err != nil || taskOwner != owner {
				return nil, storageErr("storage_item_not_found")
			}
			if err = storageReferenceReadyTx(ctx, tx, owner, s.ActionID); err != nil {
				return nil, err
			}
			clause := "path=?"
			arg := s.Path
			if s.Kind == "action_folder" {
				arg = strings.TrimSuffix(s.Path, "/") + "/"
				clause = "LEFT(path,CHAR_LENGTH(?))=?"
			}
			args := []any{owner, s.ActionID, arg}
			if s.Kind == "action_folder" {
				args = append(args, arg)
			}
			rows, e := tx.QueryContext(ctx, "SELECT path,version,size,sha256,state,purge_after FROM agent_task_docs WHERE owner=? AND task_id=? AND "+clause+" AND state<>'purged' ORDER BY path,version FOR UPDATE", args...)
			if e != nil {
				return nil, e
			}
			for rows.Next() {
				i := storageFileItem{Kind: "action_file", ID: s.ActionID, ActionID: s.ActionID, Refs: []storageFileRef{}}
				var until sql.NullTime
				if err = rows.Scan(&i.Path, &i.Version, &i.Bytes, &i.SHA256, &i.State, &until); err != nil {
					break
				}
				if until.Valid {
					i.PurgeAfter = &until.Time
				}
				items = append(items, i)
			}
			err = errors.Join(err, rows.Err())
			_ = rows.Close()
			if err != nil {
				return nil, err
			}
			if s.Kind == "action_file_versions" {
				if len(s.Versions) == 0 || len(s.Versions) > 100 {
					return nil, storageErr("storage_invalid_request")
				}
				var latest int
				if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(version),0) FROM agent_task_docs WHERE owner=? AND task_id=? AND path=?", owner, s.ActionID, s.Path).Scan(&latest); err != nil {
					return nil, err
				}
				wanted := map[int]bool{}
				for _, v := range s.Versions {
					if v <= 0 || v >= latest {
						return nil, storageErr("storage_latest_version_protected")
					}
					wanted[v] = true
				}
				chosen := []storageFileItem{}

				for _, i := range items {
					if wanted[i.Version] {
						i.Kind = "action_file_versions"
						chosen = append(chosen, i)
						delete(wanted, i.Version)
					}
				}
				if len(wanted) > 0 {
					return nil, storageErr("storage_item_not_found")
				}
				items = chosen
			}
			for n := range items {
				refs, e := storageRefsTx(ctx, tx, owner, s.ActionID, items[n].Path, items[n].Version)
				if e != nil {
					return nil, e
				}
				items[n].Refs = refs
				if s.Kind == "action_file_versions" && len(refs) > 0 {
					return nil, storageErr("storage_version_referenced")
				}
			}
		case "archive":
			i, ok := archives[s.ID]
			if !ok {
				return nil, storageErr("storage_item_not_found")
			}
			items = append(items, i)
		case "trash":
			original := s
			switch {
			case s.ActionID != "":
				s.Kind = "action_file"
			case strings.HasPrefix(s.ID, "sf_"):
				s.Kind = "custom"
			default:
				s.Kind = "archive"
			}
			if s.Kind == "archive" {
				item, ok := archives[s.ID]
				if !ok {
					return nil, storageErr("storage_item_not_found")
				}
				items = []storageFileItem{item}
			} else {
				items, err = p.selectStorageTx(ctx, tx, owner, []storageSelection{s}, mode)
			}
			if err == nil {
				filtered := []storageFileItem{}
				for _, i := range items {
					include := len(original.Versions) == 0
					for _, v := range original.Versions {
						if i.Version == v {
							include = true
						}
					}
					if i.State == "trashed" && include {
						filtered = append(filtered, i)
					}
				}
				items = filtered
			}
		default:
			kind, ok := p.handlers[s.Kind]
			if !ok {
				return nil, storageErr("storage_invalid_request")
			}
			items, err = kind.SelectItems(ctx, tx, owner, s, mode, uploads)
		}
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, storageErr("storage_item_not_found")
		}
		for _, i := range items {
			if i.State != "active" && i.State != "trashed" {
				return nil, storageErr("storage_preview_stale")
			}
			if mode == "trash" && i.State != "active" {
				return nil, storageErr("storage_preview_stale")
			}
			key := fmt.Sprintf("%s|%s|%s|%d", i.Kind, i.ID, i.Path, i.Version)
			if !seen[key] {
				seen[key] = true
				out = append(out, i)
			}
			if len(out) > 2000 {
				return nil, storageErr("storage_selection_too_large")
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return storageItemKey(out[i]) < storageItemKey(out[j]) })
	return out, nil
}
func storageItemKey(i storageFileItem) string {
	return i.Kind + "|" + i.ID + "|" + i.Path + "|" + strconv.Itoa(i.Version)
}
func storageRefsTx(ctx context.Context, tx *sql.Tx, owner, task, path string, version int) ([]storageFileRef, error) {
	rows, err := tx.QueryContext(ctx, "SELECT source_kind,source_id,target_version FROM action_file_refs WHERE owner=? AND task_id=? AND target_path=? AND (?=0 OR target_version IN (0,?)) ORDER BY source_kind,source_id,target_version", owner, task, path, version, version)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []storageFileRef{}
	for rows.Next() {
		var r storageFileRef
		if err = rows.Scan(&r.Kind, &r.ID, &r.Version); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
