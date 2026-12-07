package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/ext"
)

// A directory describes where to look. It contains no memory body or inferred facts.
// Folder is its stable path; renaming Name never moves or rewrites an entry.
type MemoryDirectory = ext.MemoryDirectory

// renameMemoryDirectoryField 把区域用到的 library 校验错误指回区域自己的字段名（区域没有 library 这个说法）。
func renameMemoryDirectoryField(err error) error {
	var me *memoryError
	if !errors.As(err, &me) {
		return err
	}
	renamed := *me
	switch me.field {
	case "library.title":
		renamed.field = "name"
	case "library.tags":
		renamed.field = "keywords"
	case "library.scene":
		renamed.field = "scenes"
	default:
		renamed.field = strings.TrimPrefix(me.field, "library.")
	}
	return &renamed
}

func normalizeMemoryDirectory(dir MemoryDirectory) (MemoryDirectory, error) {
	lib, err := normalizeMemoryLibrary(MemoryLibrary{Folder: dir.Folder, Title: dir.Name, Purpose: dir.Purpose, Tags: dir.Keywords}, MemoryHabit)
	if err != nil {
		return dir, renameMemoryDirectoryField(err)
	}
	if strings.TrimSpace(dir.Folder) == "" {
		return dir, memoryFieldInvalid("folder", memReasonEmpty)
	}
	if len(dir.Scenes) > 16 {
		return dir, memoryTooMany("scenes", 16, len(dir.Scenes))
	}
	dir.Folder, dir.Name, dir.Purpose, dir.Keywords = lib.Folder, lib.Title, lib.Purpose, lib.Tags
	if dir.Name == "" {
		dir.Name = strings.Split(dir.Folder, "/")[len(strings.Split(dir.Folder, "/"))-1]
	}
	scenes := []string{}
	for _, scene := range dir.Scenes {
		scene = strings.TrimSpace(scene)
		if scene == "" {
			continue
		}
		normalized, e := normalizeMemoryLibrary(MemoryLibrary{Scene: scene}, MemoryHabit)
		if e != nil {
			return dir, renameMemoryDirectoryField(e)
		}
		if !slices.Contains(scenes, normalized.Scene) {
			scenes = append(scenes, normalized.Scene)
		}
	}
	dir.Scenes = scenes
	return dir, nil
}

func (r *memMemoryRepo) ListDirectories(_ context.Context, owner string) ([]MemoryDirectory, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	dirs := []MemoryDirectory{}
	for _, dir := range r.directories[owner] {
		dir.Scenes = slices.Clone(dir.Scenes)
		dir.Keywords = slices.Clone(dir.Keywords)
		dirs = append(dirs, dir)
	}
	slices.SortFunc(dirs, func(a, b MemoryDirectory) int { return strings.Compare(a.Folder, b.Folder) })
	return dirs, nil
}
func (r *memMemoryRepo) PutDirectory(_ context.Context, owner string, dir MemoryDirectory, expected uint64) (MemoryDirectory, error) {
	dir, err := normalizeMemoryDirectory(dir)
	if err != nil {
		return dir, err
	}
	if owner == "" {
		return dir, errMemoryOwnerRequired
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.directories == nil {
		r.directories = map[string]map[string]MemoryDirectory{}
	}
	if r.directories[owner] == nil {
		r.directories[owner] = map[string]MemoryDirectory{}
	}
	if r.directories[owner][dir.Folder].Revision != expected {
		return dir, errMemoryConflict
	}
	dir.Revision = expected + 1
	dir.UpdatedAt = time.Now().UTC()
	r.directories[owner][dir.Folder] = dir
	return dir, nil
}
func (r *memMemoryRepo) DeleteDirectory(_ context.Context, owner, folder string, expected uint64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, found := r.directories[owner][folder]
	if !found {
		return errMemoryNotFound
	}
	if dir.Revision != expected {
		return errMemoryConflict
	}
	for _, entry := range r.entries {
		if entry.Owner != owner {
			continue
		}
		lib, _ := normalizeMemoryLibrary(entry.Library, entry.Category)
		if lib.Folder == folder || strings.HasPrefix(lib.Folder, folder+"/") {
			return errMemoryConflict
		}
	}
	for path := range r.directories[owner] {
		if strings.HasPrefix(path, folder+"/") {
			return errMemoryConflict
		}
	}
	delete(r.directories[owner], folder)
	return nil
}
func (r *mysqlMemoryRepo) ListDirectories(ctx context.Context, owner string) ([]MemoryDirectory, error) {
	rows, err := r.pg.db.QueryContext(ctx, `SELECT metadata_json,revision,updated_at FROM memory_directories WHERE owner=? ORDER BY folder`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dirs := []MemoryDirectory{}
	for rows.Next() {
		var dir MemoryDirectory
		var data []byte
		if err = rows.Scan(&data, &dir.Revision, &dir.UpdatedAt); err != nil {
			return nil, err
		}
		revision, updated := dir.Revision, dir.UpdatedAt
		if err = json.Unmarshal(data, &dir); err != nil {
			return nil, err
		}
		dir.Revision, dir.UpdatedAt = revision, updated
		dirs = append(dirs, dir)
	}
	return dirs, rows.Err()
}
func (r *mysqlMemoryRepo) PutDirectory(ctx context.Context, owner string, dir MemoryDirectory, expected uint64) (MemoryDirectory, error) {
	dir, err := normalizeMemoryDirectory(dir)
	if err != nil {
		return dir, err
	}
	if owner == "" {
		return dir, errMemoryOwnerRequired
	}
	dir.Revision = expected + 1
	dir.UpdatedAt = time.Now().UTC()
	data, err := json.Marshal(dir)
	if err != nil {
		return dir, err
	}
	if expected == 0 {
		_, err = r.connection().ExecContext(ctx, `INSERT INTO memory_directories(owner,folder,metadata_json,revision,updated_at) VALUES(?,?,?,?,?)`, owner, dir.Folder, data, dir.Revision, dir.UpdatedAt)
		var duplicate *mysql.MySQLError
		if errors.As(err, &duplicate) && duplicate.Number == 1062 {
			return dir, errMemoryConflict
		}
		return dir, err
	}
	result, err := r.connection().ExecContext(ctx, `UPDATE memory_directories SET metadata_json=?,revision=revision+1,updated_at=? WHERE owner=? AND folder=? AND revision=?`, data, dir.UpdatedAt, owner, dir.Folder, expected)
	if err != nil {
		return dir, err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		err = errMemoryConflict
	}
	return dir, err
}
func (r *mysqlMemoryRepo) DeleteDirectory(ctx context.Context, owner, folder string, expected uint64) error {
	tx, err := r.pg.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := deleteMemoryDirectoryTx(ctx, tx, owner, folder, expected); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteMemoryDirectoryTx(ctx context.Context, tx *sql.Tx, owner, folder string, expected uint64) error {
	var revision uint64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM memory_directories WHERE owner=? AND folder=? FOR UPDATE`, owner, folder).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return errMemoryNotFound
	}
	if err != nil {
		return err
	}
	if revision != expected {
		return errMemoryConflict
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories WHERE owner=? AND (COALESCE(JSON_UNQUOTE(JSON_EXTRACT(library_json,'$.folder')),'inbox')=? OR LEFT(JSON_UNQUOTE(JSON_EXTRACT(library_json,'$.folder')),CHAR_LENGTH(?)+1)=CONCAT(?,'/'))`, owner, folder, folder, folder).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return errMemoryConflict
	}
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_directories WHERE owner=? AND LEFT(folder,CHAR_LENGTH(?)+1)=CONCAT(?,'/')`, owner, folder, folder).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return errMemoryConflict
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM memory_directories WHERE owner=? AND folder=? AND revision=?`, owner, folder, expected); err != nil {
		return err
	}
	return nil
}

func memoryDirectoryIndex(entries []MemoryEntry, dirs []MemoryDirectory, projects ...memoryFactProject) []map[string]any {
	index := memoryLibraryIndex(entries, projects...)
	nodes := map[string]map[string]any{}
	for _, node := range index {
		nodes[node["folder"].(string)] = node
	}
	for _, dir := range dirs {
		parts := strings.Split(dir.Folder, "/")
		for i, name := range parts {
			path := strings.Join(parts[:i+1], "/")
			if nodes[path] == nil {
				node := map[string]any{"folder": path, "parent": strings.Join(parts[:i], "/"), "name": name, "count": 0, "reviewCount": 0, "scenes": []string{}, "keywords": []string{}, "purposes": []string{}, "entries": []map[string]any{}, "truncated": false, "readWith": map[string]any{"folder": path}}
				nodes[path] = node
				index = append(index, node)
			}
		}
		nodes[dir.Folder]["name"] = dir.Name
		nodes[dir.Folder]["directory"] = dir
		for i := range parts {
			node := nodes[strings.Join(parts[:i+1], "/")]
			merge := func(key string, values []string) {
				existing := node[key].([]string)
				for _, value := range values {
					if !slices.Contains(existing, value) {
						existing = append(existing, value)
					}
				}
				node[key] = existing
			}
			merge("scenes", dir.Scenes)
			merge("keywords", dir.Keywords)
			if dir.Purpose != "" {
				merge("purposes", []string{dir.Purpose})
			}
		}
	}
	slices.SortFunc(index, func(a, b map[string]any) int { return strings.Compare(a["folder"].(string), b["folder"].(string)) })
	for _, node := range index {
		for key, max := range map[string]int{"scenes": 16, "keywords": 32, "purposes": 8} {
			values := node[key].([]string)
			slices.Sort(values)
			if len(values) > max {
				values = values[:max]
			}
			node[key] = values
		}
		node["indexWith"] = map[string]any{"indexOnly": true, "folder": node["folder"], "depth": 1}
	}
	return index
}

func (a *App) putMemoryDirectory(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body struct {
		MemoryDirectory
		ExpectedRevision *uint64 `json:"expectedRevision"`
	}
	if c.ShouldBindJSON(&body) != nil || body.ExpectedRevision == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	dir, err := a.memories.PutDirectory(ctx, owner, body.MemoryDirectory, *body.ExpectedRevision)
	if err != nil {
		respondMemoryEntryError(c, err)
		return
	}
	c.JSON(http.StatusOK, dir)
}
func (a *App) deleteMemoryDirectory(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body struct {
		Folder           string  `json:"folder"`
		ExpectedRevision *uint64 `json:"expectedRevision"`
	}
	if c.ShouldBindJSON(&body) != nil || body.ExpectedRevision == nil || strings.TrimSpace(body.Folder) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	if err = a.memories.DeleteDirectory(ctx, owner, body.Folder, *body.ExpectedRevision); err != nil {
		respondMemoryEntryError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Browsing the atlas is metadata-only and can be bounded to one level.
// No spatial coordinate participates in retrieval or read statistics.
func filterMemoryDirectoryIndex(index []map[string]any, args memorySearchArgs) []map[string]any {
	out := []map[string]any{}
	prefix := strings.TrimSpace(args.Folder)
	base := 0
	if prefix != "" {
		base = len(strings.Split(prefix, "/"))
	}
	terms := strings.Fields(strings.ToLower(args.Query))
	for _, node := range index {
		folder := node["folder"].(string)
		if prefix != "" && folder != prefix && !strings.HasPrefix(folder, prefix+"/") {
			continue
		}
		if args.Depth > 0 && len(strings.Split(folder, "/"))-base > args.Depth {
			continue
		}
		if args.Scene != "" && !slices.Contains(node["scenes"].([]string), args.Scene) && !(args.IncludeGlobal && slices.Contains(node["scenes"].([]string), "general")) {
			continue
		}
		words := []string{folder, node["name"].(string)}
		for _, key := range []string{"scenes", "keywords", "purposes"} {
			words = append(words, node[key].([]string)...)
		}
		for _, entry := range node["entries"].([]map[string]any) {
			words = append(words, entry["title"].(string), entry["purpose"].(string))
		}
		haystack := strings.ToLower(strings.Join(words, " "))
		match := true
		for _, term := range terms {
			if !strings.Contains(haystack, term) {
				match = false
				break
			}
		}
		if match {
			out = append(out, node)
		}
	}
	return out
}
