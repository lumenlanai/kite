package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type MemoryLayer = ext.MemoryLayer

const (
	MemoryLayerPersonal MemoryLayer = ext.MemoryLayerPersonal
	MemoryLayerTeam     MemoryLayer = ext.MemoryLayerTeam
	MemoryLayerOrg      MemoryLayer = ext.MemoryLayerOrg
)

type TeamMemoryLayerRef = ext.TeamMemoryLayerRef

const teamMemoryOwnerPrefix = ext.TeamMemoryOwnerPrefix

func teamMemoryOwner(layer MemoryLayer, teamID string) string {
	switch layer {
	case MemoryLayerOrg:
		return teamMemoryOwnerPrefix + "*"
	case MemoryLayerTeam:
		if teamID != "" && teamID != "*" && !strings.Contains(teamID, ":") {
			return teamMemoryOwnerPrefix + teamID
		}
	}
	return ""
}

func memoryLayerOfOwner(owner string) MemoryLayer {
	return ext.MemoryLayerOfOwner(owner)
}

// Library location is user/agent supplied context, never an execution permission.
// Folders are paths: moving a memory preserves its identity, evidence and statistics.
type MemoryLibrary = ext.MemoryLibrary

func normalizeMemoryLibrary(lib MemoryLibrary, category MemoryCategory) (MemoryLibrary, error) {
	return normalizeMemoryLibraryInLayer(lib, category, MemoryLayerPersonal)
}

func normalizeMemoryLibraryInLayer(lib MemoryLibrary, category MemoryCategory, layer MemoryLayer) (MemoryLibrary, error) {
	lib.Title = strings.TrimSpace(lib.Title)
	lib.Purpose = strings.TrimSpace(lib.Purpose)
	lib.Folder = strings.TrimSpace(lib.Folder)
	lib.Scene = strings.TrimSpace(lib.Scene)
	if lib.Folder == "" {
		lib.Folder = "inbox"
	}
	if lib.Scene == "" {
		lib.Scene = "unclassified"
		if category == MemoryAlias || category == MemoryPortrait {
			lib.Scene = "general"
		}
	}
	if lib.Kind == "" {
		lib.Kind = "note"
	}
	if layer == MemoryLayerPersonal {
		if lib.Kind != "note" && lib.Kind != "project" && lib.Kind != "workspace" {
			return lib, memoryNotAllowed("library.kind", "note", "project", "workspace")
		}
		if lib.Repos != nil || lib.SharedFields&ext.MemoryHasRepos != 0 {
			return lib, memoryNotAllowed("library.repos")
		}
		if lib.Pinned || lib.SharedFields&ext.MemoryHasPinned != 0 {
			return lib, memoryNotAllowed("library.pinned")
		}
	} else {
		if lib.Kind != "note" && lib.Kind != "norm" {
			return lib, memoryNotAllowed("library.kind", "note", "norm")
		}
		if lib.Kind == "norm" {
			if lib.Title == "" {
				return lib, memoryFieldInvalid("library.title", memReasonEmpty)
			}
			if lib.Purpose == "" {
				return lib, memoryFieldInvalid("library.purpose", memReasonEmpty)
			}
			if lib.Pinned {
				return lib, memoryNotAllowed("library.pinned", "false")
			}
		}
		lib.Repos = slices.Clone(lib.Repos)
		for i := range lib.Repos {
			lib.Repos[i] = strings.TrimSpace(lib.Repos[i])
		}
		slices.Sort(lib.Repos)
		lib.Repos = slices.Compact(lib.Repos)
	}
	if layer != MemoryLayerOrg && (lib.Mandatory || lib.SharedFields&ext.MemoryHasMandatory != 0) {
		return lib, memoryNotAllowed("library.mandatory")
	}
	lib.SharedFields = 0
	for _, check := range []struct {
		field, value string
		limit        int
	}{
		{"library.title", lib.Title, sessiontools.MemoryTitleMaxRunes},
		{"library.purpose", lib.Purpose, sessiontools.MemoryPurposeMaxRunes},
		{"library.folder", lib.Folder, sessiontools.MemoryFolderMaxRunes},
		{"library.scene", lib.Scene, sessiontools.MemorySceneMaxRunes},
	} {
		if n := utf8.RuneCountInString(check.value); n > check.limit {
			return lib, memoryTooLong(check.field, check.limit, n)
		}
	}
	if len(lib.Tags) > sessiontools.MemoryTagsMax {
		return lib, memoryTooMany("library.tags", sessiontools.MemoryTagsMax, len(lib.Tags))
	}
	parts := strings.Split(lib.Folder, "/")
	if len(parts) > sessiontools.MemoryFolderMaxDepth {
		e := memoryFieldInvalid("library.folder", memReasonTooDeep)
		e.limit, e.length = sessiontools.MemoryFolderMaxDepth, len(parts)
		return lib, e
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.Contains(part, "\\") {
			return lib, memoryFieldInvalid("library.folder", memReasonBadSegment)
		}
	}
	for _, check := range []struct{ field, value string }{
		{"library.title", lib.Title}, {"library.purpose", lib.Purpose}, {"library.folder", lib.Folder}, {"library.scene", lib.Scene},
	} {
		if strings.IndexFunc(check.value, unicode.IsControl) >= 0 {
			return lib, memoryFieldInvalid(check.field, memReasonControl)
		}
	}
	seen := map[string]bool{}
	tags := []string{}
	for _, tag := range lib.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if n := utf8.RuneCountInString(tag); n > sessiontools.MemoryTagMaxRunes {
			return lib, memoryTooLong("library.tags", sessiontools.MemoryTagMaxRunes, n)
		}
		if strings.IndexFunc(tag, unicode.IsControl) >= 0 {
			return lib, memoryFieldInvalid("library.tags", memReasonControl)
		}
		if !seen[tag] {
			tags = append(tags, tag)
			seen[tag] = true
		}
	}
	lib.Tags = tags
	return lib, nil
}

// MemoryLibraryPatch preserves the relay's structured memory errors.
type MemoryLibraryPatch ext.MemoryLibraryPatch

func (p *MemoryLibraryPatch) UnmarshalJSON(raw []byte) error {
	return normalizeMemoryLibraryPatchError((*ext.MemoryLibraryPatch)(p).UnmarshalJSON(raw))
}

func (p MemoryLibraryPatch) apply(lib MemoryLibrary) MemoryLibrary {
	return ext.MemoryLibraryPatch(p).Apply(lib)
}

func (r *memMemoryRepo) UpdateLibrary(_ context.Context, owner, id string, lib MemoryLibrary, version uint64, edited ...MemoryEntry) (MemoryEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok || entry.Owner != owner {
		return MemoryEntry{}, errMemoryNotFound
	}
	if entry.LibraryVersion != version {
		return MemoryEntry{}, errMemoryConflict
	}
	if len(edited) > 0 {
		candidate := edited[0]
		candidate.ID, candidate.Owner = entry.ID, entry.Owner
		candidate.CreatedAt, candidate.ReadCount, candidate.LastReadAt = entry.CreatedAt, entry.ReadCount, entry.LastReadAt
		candidate.ReviseCount, candidate.LibraryVersion = entry.ReviseCount, entry.LibraryVersion
		candidate.Library = lib
		candidate, err := normalizeMemoryEntry(candidate)
		if err != nil {
			return MemoryEntry{}, err
		}
		entry = candidate
	}
	normalized, err := normalizeMemoryLibraryInLayer(lib, entry.Category, memoryLayerOfOwner(owner))
	if err != nil {
		return MemoryEntry{}, err
	}
	entry.Library = normalized
	entry.LibraryVersion++
	entry.ReviseCount++
	entry.UpdatedAt = time.Now().UTC()
	r.entries[id] = entry
	return entry, nil
}
func (r *mysqlMemoryRepo) UpdateLibrary(ctx context.Context, owner, id string, lib MemoryLibrary, version uint64, edited ...MemoryEntry) (MemoryEntry, error) {
	entry, found, err := r.Get(ctx, owner, id)
	if err != nil {
		return MemoryEntry{}, err
	}
	if !found {
		return MemoryEntry{}, errMemoryNotFound
	}
	if len(edited) > 0 {
		candidate := edited[0]
		candidate.ID, candidate.Owner = entry.ID, entry.Owner
		candidate.CreatedAt, candidate.ReadCount, candidate.LastReadAt = entry.CreatedAt, entry.ReadCount, entry.LastReadAt
		candidate.ReviseCount, candidate.LibraryVersion = entry.ReviseCount, entry.LibraryVersion
		candidate.Library = lib
		candidate, err := normalizeMemoryEntry(candidate)
		if err != nil {
			return MemoryEntry{}, err
		}
		entry = candidate
	}
	normalized, err := normalizeMemoryLibraryInLayer(lib, entry.Category, memoryLayerOfOwner(owner))
	if err != nil {
		return MemoryEntry{}, err
	}
	data, err := json.Marshal(normalized)
	if err != nil {
		return MemoryEntry{}, err
	}
	evidence, err := json.Marshal(entry.Evidence)
	if err != nil {
		return MemoryEntry{}, err
	}
	result, err := r.connection().ExecContext(ctx, `UPDATE memories SET library_json=?,library_version=library_version+1,revise_count=revise_count+1,updated_at=?,content=?,state=?,category=?,project_id=?,evidence_json=?,source=?,source_ref=? WHERE owner=? AND id=? AND library_version=?`, data, time.Now().UTC(), entry.Content, entry.State, entry.Category, entry.ProjectID, evidence, entry.Source, entry.SourceRef, owner, id, version)
	if err != nil {
		return MemoryEntry{}, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return MemoryEntry{}, err
	}
	if n == 0 {
		return MemoryEntry{}, errMemoryConflict
	}
	entry, _, err = r.Get(ctx, owner, id)
	return entry, err
}

// An index contains no memory body and does not count as an agent reading an entry.
func memoryLibraryIndex(entries []MemoryEntry, projects ...memoryFactProject) []map[string]any {
	type bucket struct {
		count, review           int
		scenes, words, purposes map[string]bool
		entries                 []map[string]any
	}
	nodes := map[string]*bucket{}
	entries = slices.Clone(entries)
	observed := map[string]bool{}
	for _, project := range projects {
		observed[project.ID] = true
		entries = append(entries, MemoryEntry{ID: project.ID, State: MemoryStateActive,
			Library: MemoryLibrary{Title: project.DisplayName, Folder: "projects", Scene: "general", Kind: "project", Tags: project.Aliases}})
	}
	now := time.Now().UTC()
	for _, entry := range entries {
		lib, _ := normalizeMemoryLibraryInLayer(entry.Library, entry.Category, memoryLayerOfOwner(entry.Owner))
		review := lib.Scene == "unclassified" || (lib.ExpiresAt != nil && !lib.ExpiresAt.After(now)) || (lib.ReviewAfter != nil && !lib.ReviewAfter.After(now))
		parts := strings.Split(lib.Folder, "/")
		for i := range parts {
			path := strings.Join(parts[:i+1], "/")
			node := nodes[path]
			if node == nil {
				node = &bucket{scenes: map[string]bool{}, words: map[string]bool{}, purposes: map[string]bool{}, entries: []map[string]any{}}
				nodes[path] = node
			}
			node.count++
			if review {
				node.review++
			}
			node.scenes[lib.Scene] = true
			for _, word := range lib.Tags {
				node.words[word] = true
			}
			if lib.Purpose != "" {
				node.purposes[lib.Purpose] = true
			}
			if i == len(parts)-1 {
				item := map[string]any{"id": entry.ID, "title": lib.Title, "purpose": lib.Purpose, "scene": lib.Scene, "keywords": lib.Tags, "kind": lib.Kind, "state": entry.State, "libraryVersion": entry.LibraryVersion, "reviewRequired": review,
					"source": entry.Source, "readWith": map[string]any{"ids": []string{entry.ID}}}
				if observed[entry.ID] {
					item["source"] = "recorded_workspaces"
					item["readWith"] = map[string]any{"folder": "projects", "projectId": entry.ID}
				}
				node.entries = append(node.entries, item)
			}
		}
	}
	sorted := func(values map[string]bool, max int) []string {
		out := []string{}
		for value := range values {
			out = append(out, value)
		}
		slices.Sort(out)
		if len(out) > max {
			out = out[:max]
		}
		return out
	}
	paths := []string{}
	for path := range nodes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	out := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		node := nodes[path]
		parent := ""
		name := path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			parent = path[:i]
			name = path[i+1:]
		}
		slices.SortFunc(node.entries, func(a, b map[string]any) int { return strings.Compare(a["id"].(string), b["id"].(string)) })
		truncated := len(node.entries) > 30
		if truncated {
			node.entries = node.entries[:30]
		}
		out = append(out, map[string]any{"folder": path, "parent": parent, "name": name, "count": node.count, "reviewCount": node.review, "scenes": sorted(node.scenes, 16), "keywords": sorted(node.words, 32), "purposes": sorted(node.purposes, 8), "entries": node.entries, "truncated": truncated, "readWith": map[string]any{"folder": path}})
	}
	return out
}

func (a *App) postMemoryEntry(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	var body struct {
		Category MemoryCategory `json:"category"`
		Content  string         `json:"content"`
		Library  MemoryLibrary  `json:"library"`
	}
	if c.ShouldBindJSON(&body) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), memoryAPITimeout)
	defer cancel()
	entry, err := a.memories.Put(ctx, MemoryEntry{Owner: owner, Category: body.Category, Content: body.Content, Library: body.Library, Source: MemorySourceUser})
	if err != nil {
		respondMemoryEntryError(c, err)
		return
	}
	a.auditMemoryWrite(owner, "", string(entry.Category), entry.ID, entry.Content)
	c.JSON(http.StatusCreated, entry)
}
