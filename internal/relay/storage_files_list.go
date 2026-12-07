package relay

import (
	"context"
	"database/sql"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
)

type storageListRequest = ext.StorageListRequest
type storageFolder = ext.StorageFolder
type storageListFile = ext.StorageListFile
type storageFilePage = ext.StorageFilePage

func (p *trashStore) listStorageFiles(ctx context.Context, owner string, in storageListRequest) (storageFilePage, error) {
	out := storageFilePage{Folders: []storageFolder{}, Files: []storageListFile{}}
	if in.Limit < 0 || in.Limit > 100 || len(in.Dir) > 255 || len(in.Query) > 200 || len(in.After) > 1024 {
		return out, storageErr("storage_invalid_request")
	}
	if in.Sort != "" {
		if in.Sort != "size" || in.Group != "action_files" || in.ActionID == "" {
			return out, storageErr("storage_invalid_request")
		}
		return p.listDossierBySize(ctx, owner, in, out)
	}
	if in.Limit == 0 {
		in.Limit = 50
	}
	state := "active"
	if in.Group == "trash" {
		state = "trashed"
	}
	listedState := state
	if in.Group == "trash" {
		listedState = "purging"
	}
	entries := []storageListFile{}
	if in.Group == "custom" || in.Group == "trash" && in.ActionID == "" {
		if p.kinds != nil {
			if err := p.kinds.ListCustom(ctx, owner, in, state, listedState, &out, &entries); err != nil {
				return out, err
			}
		} else if in.Group == "custom" {
			return out, storageErr("storage_invalid_request")
		}
	}
	if in.Group == "action_files" || in.Group == "trash" {
		query := `SELECT task_id,path,MAX(version),SUM(size),COUNT(*),MAX(created_at),MIN(purge_after),MAX(state) FROM agent_task_docs WHERE owner=? AND state IN (?,?)`
		args := []any{owner, state, listedState}
		if in.ActionID != "" {
			query += " AND task_id=?"
			args = append(args, in.ActionID)
		}
		if in.Query != "" {
			query += " AND LOCATE(LOWER(?),LOWER(path))>0"
			args = append(args, in.Query)
		}
		if in.Group == "trash" {
			query += " GROUP BY task_id,path,version"
		} else {
			query += " GROUP BY task_id,path"
		}
		query += " ORDER BY task_id,path LIMIT 50001"
		rows, err := p.db.QueryContext(ctx, query, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			f := storageListFile{StorageFileItem: storageFileItem{Kind: "action_file", State: state, Refs: []storageFileRef{}}}
			var until sql.NullTime
			if err = rows.Scan(&f.ActionID, &f.Path, &f.Version, &f.Bytes, &f.VersionCount, &f.UpdatedAt, &until, &f.State); err != nil {
				_ = rows.Close()
				return out, err
			}
			if until.Valid {
				f.PurgeAfter = &until.Time
			}
			f.ID = f.ActionID
			f.Name = f.Path
			if in.ActionID == "" && in.Group != "trash" {
				f.Path = f.ActionID + "/" + f.Path
			}
			f.DownloadPath = "/v1/tasks/" + url.PathEscape(f.ActionID) + "/docs/download?" + url.Values{"path": {f.Name}, "version": {strconv.Itoa(f.Version)}}.Encode()
			entries = append(entries, f)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return out, err
		}
	}
	if in.Group == "sessions" || in.Group == "trash" && in.ActionID == "" {
		rows, err := p.db.QueryContext(ctx, "SELECT id,machine_id,session_id,raw_size,archived_at,purge_after,state FROM session_archives WHERE account_id=? AND state IN (?,?) AND status='archived' ORDER BY id LIMIT 50001", owner, state, listedState)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			f := storageListFile{StorageFileItem: storageFileItem{Kind: "archive", State: state, Refs: []storageFileRef{}}, VersionCount: 1}
			var machine, session string
			var until sql.NullTime
			if err = rows.Scan(&f.ID, &machine, &session, &f.Bytes, &f.UpdatedAt, &until, &f.State); err != nil {
				_ = rows.Close()
				return out, err
			}
			f.Path = machine + "/" + session + ".md"
			f.Name = session + ".md"
			if until.Valid {
				f.PurgeAfter = &until.Time
			}
			if in.Query == "" || strings.Contains(strings.ToLower(f.Path), strings.ToLower(in.Query)) {
				f.DownloadPath = "/v1/storage/files/" + url.PathEscape(f.ID) + "/download?group=sessions"
				entries = append(entries, f)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return out, err
		}
	}
	if p.kinds != nil && in.Group == "action_files" {
		extra, err := p.kinds.ListSystemObjects(ctx, owner, in.ActionID, in.Query)
		if err != nil {
			return out, err
		}
		entries = append(entries, extra...)
	}
	if in.Group != "custom" && in.Group != "action_files" && in.Group != "sessions" && in.Group != "trash" {
		return out, storageErr("storage_invalid_request")
	}
	if in.Kinds != nil {
		entries = slices.DeleteFunc(entries, func(f storageListFile) bool {
			return !slices.Contains(in.Kinds, f.Kind)
		})
	}
	if len(entries) > 50000 {
		return out, storageErr("storage_listing_too_large")
	}
	folders := map[string]*storageFolder{}
	prefix := strings.Trim(in.Dir, "/")
	if prefix != "" {
		prefix += "/"
	}
	files := []storageListFile{}
	for _, f := range entries {
		relative := f.Path
		if in.Group != "custom" && in.Group != "trash" && in.Query == "" {
			if !strings.HasPrefix(f.Path, prefix) {
				continue
			}
			relative = strings.TrimPrefix(f.Path, prefix)
			if first, _, has := strings.Cut(relative, "/"); has {
				if folders[first] == nil {
					folders[first] = &storageFolder{Name: first, Path: prefix + first}
				}
				if f.Kind == "hosted_run_output" {
					folders[first].Kind = f.Kind
					if prefix == "hostedrun/" {
						folders[first].RunStartedAt = f.RunStartedAt
					}
				}
				folders[first].Count++
				folders[first].Bytes += f.Bytes
				continue
			}
		}
		f.Name = relative
		files = append(files, f)
	}
	for _, f := range folders {
		out.Folders = append(out.Folders, *f)
	}
	sort.Slice(out.Folders, func(i, j int) bool { return out.Folders[i].Path < out.Folders[j].Path })
	sort.Slice(files, func(i, j int) bool { return storageListKey(files[i]) < storageListKey(files[j]) })
	// Folders and files share one stable cursor, so neither list is silently truncated.
	type row struct {
		key    string
		folder *storageFolder
		file   *storageListFile
	}
	all := []row{}
	for n := range out.Folders {
		all = append(all, row{key: "d:" + out.Folders[n].Path, folder: &out.Folders[n]})
	}
	for n := range files {
		all = append(all, row{key: "f:" + storageListKey(files[n]), file: &files[n]})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].key < all[j].key })
	out.Folders = []storageFolder{}
	out.Files = []storageListFile{}
	count := 0
	last := ""
	for _, r := range all {
		if r.key <= in.After {
			continue
		}
		if count == in.Limit {
			out.NextAfter = last
			break
		}
		if r.folder != nil {
			out.Folders = append(out.Folders, *r.folder)
		} else {
			out.Files = append(out.Files, *r.file)
		}
		last = r.key
		count++
	}
	// Only hydrate the returned page; unknown historical references remain explicit.
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	if in.Group == "action_files" && in.Dir == "" && in.Query == "" {
		if err = storageFolderNames(ctx, tx, owner, out.Folders); err != nil {
			return out, err
		}
		if in.ActionID == "" {
			if err = storageDossierStates(ctx, tx, owner, out.Folders); err != nil {
				return out, err
			}
		}
	}
	for n := range out.Files {
		f := &out.Files[n]
		if f.Kind != "action_file" {
			continue
		}
		ready, err := storageReferenceIndexed(ctx, tx, owner, f.ActionID)
		if err != nil {
			return out, err
		}
		f.RefsComplete = &ready
		if !ready {
			continue
		}
		version := f.Version
		if in.Group != "trash" {
			version = 0
		}
		sourcePath := f.Path
		if in.ActionID == "" && in.Group != "trash" {
			sourcePath = strings.TrimPrefix(sourcePath, f.ActionID+"/")
		}
		refs, e := storageRefsTx(ctx, tx, owner, f.ActionID, sourcePath, version)
		if e != nil {
			return out, e
		}
		f.Refs = refs
		f.RefCount = len(refs)
	}
	return out, nil
}
func storageListKey(f storageListFile) string {
	return f.Path + "|" + f.ID + "|" + strconv.Itoa(f.Version)
}

func (p *trashStore) listDossierBySize(ctx context.Context, owner string, in storageListRequest, out storageFilePage) (storageFilePage, error) {
	if in.Limit == 0 {
		in.Limit = 100
	}
	if in.Kinds != nil && !slices.Contains(in.Kinds, "action_file") {
		return out, nil
	}
	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	query := `SELECT path,MAX(version),SUM(size),COUNT(*),MAX(created_at)
		FROM agent_task_docs WHERE owner=? AND task_id=? AND state='active'`
	args := []any{owner, in.ActionID}
	if dir := strings.Trim(in.Dir, "/"); dir != "" {
		prefix := dir + "/"
		query += " AND LEFT(path,CHAR_LENGTH(?))=?"
		args = append(args, prefix, prefix)
	}
	if in.Query != "" {
		query += " AND LOCATE(LOWER(?),LOWER(path))>0"
		args = append(args, in.Query)
	}
	rows, err := tx.QueryContext(ctx, query+" GROUP BY path ORDER BY SUM(size) DESC,path LIMIT ?", append(args, in.Limit)...)
	if err != nil {
		return out, err
	}
	byPath := map[string]int{}
	paths := make([]any, 0, in.Limit)
	for rows.Next() {
		file := storageListFile{StorageFileItem: storageFileItem{
			Kind: "action_file", ID: in.ActionID, ActionID: in.ActionID, State: "active", Refs: []storageFileRef{},
		}}
		if err = rows.Scan(&file.Path, &file.Version, &file.Bytes, &file.VersionCount, &file.UpdatedAt); err != nil {
			_ = rows.Close()
			return out, err
		}
		file.Name = file.Path
		file.DownloadPath = "/v1/tasks/" + url.PathEscape(file.ActionID) + "/docs/download?" +
			url.Values{"path": {file.Path}, "version": {strconv.Itoa(file.Version)}}.Encode()
		byPath[file.Path] = len(out.Files)
		paths = append(paths, file.Path)
		out.Files = append(out.Files, file)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(out.Files) == 0 {
		return out, err
	}
	ready, err := storageReferenceIndexed(ctx, tx, owner, in.ActionID)
	if err != nil || !ready {
		return out, err
	}
	selections := make([]storageSelection, 0, len(out.Files))
	for _, file := range out.Files {
		selections = append(selections, storageSelection{Kind: "action_file", ActionID: in.ActionID, Path: file.Path})
	}
	external, _ := p.references(ctx, owner, selections)
	versions, err := storageDossierOldVersions(ctx, tx, owner, in.ActionID, paths)
	if err != nil {
		return out, err
	}
	defer versions.Close()
	for versions.Next() {
		var path string
		var version int
		var size int64
		if err := versions.Scan(&path, &version, &size); err != nil {
			return out, err
		}
		if len(external[storageVersionRefKey(in.ActionID, path, version)]) > 0 {
			continue
		}
		file := &out.Files[byPath[path]]
		if len(file.OldVersions) == 100 {
			file.OldVersionsTruncated = true
			continue
		}
		file.OldVersions = append(file.OldVersions, version)
		file.OldBytes += size
	}
	return out, versions.Err()
}

func storageDossierStates(ctx context.Context, tx *sql.Tx, owner string, folders []storageFolder) error {
	args := []any{owner}
	ids := make([]string, 0, len(folders))
	for i := range folders {
		if strings.HasPrefix(folders[i].Path, "tk_") {
			ids = append(ids, folders[i].Path)
			args = append(args, folders[i].Path)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	where := " WHERE owner=? AND task_id IN (" + inPlaceholders(len(args)-1) + ")"
	rows, err := tx.QueryContext(ctx, "SELECT task_id,SUM(size) FROM agent_task_docs"+where+" AND state='active' GROUP BY task_id", args...)
	if err != nil {
		return err
	}
	used := map[string]int64{}
	for rows.Next() {
		var action string
		var bytes int64
		if err := rows.Scan(&action, &bytes); err != nil {
			_ = rows.Close()
			return err
		}
		used[action] = bytes
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	cards, err := dossierExpandCardsByTaskQ(ctx, tx, owner, ids)
	if err != nil {
		return err
	}
	set := dossierLimits()
	for i := range folders {
		id := folders[i].Path
		if strings.HasPrefix(id, "tk_") {
			folders[i].DossierState = dossierUsageState(used[id], dossierExpandStateOf(cards[id], set).Limit)
		}
	}
	return nil
}
