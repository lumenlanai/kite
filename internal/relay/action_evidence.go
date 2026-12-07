package relay

import (
	"context"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
)

// Evidence reuses versioned dossier blobs: no temporary OSS object or second quota ledger.
// Links name an immutable version, carry no bearer capability, and are always resolved under the caller's owner.
type actionFileView struct {
	ActionDoc
	Link         string `json:"link,omitempty"`
	DownloadPath string `json:"downloadPath,omitempty"`
}

func actionFileLink(taskID, file string, version int) string {
	return "kite-action://" + taskID + "/files/" + url.PathEscape(file) + "?version=" + strconv.Itoa(version)
}

func viewActionFile(d ActionDoc) actionFileView {
	if d.WriterKind == "generated" {
		return actionFileView{ActionDoc: d}
	}
	return actionFileView{ActionDoc: d, Link: actionFileLink(d.TaskID, d.Path, d.Version), DownloadPath: "/v1/tasks/" + url.PathEscape(d.TaskID) + "/docs/download?" + url.Values{"path": {d.Path}, "version": {strconv.Itoa(d.Version)}}.Encode()}
}

// parseActionFileLink rejects ambiguous authorities, traversal, unpinned versions and extra query fields.
func parseActionFileLink(raw string) (taskID, file string, version int, err error) {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "kite-action" || u.Host == "" || u.User != nil || u.Port() != "" || u.Fragment != "" || u.Opaque != "" || !strings.HasPrefix(u.Path, "/files/") {
		return "", "", 0, errInvalidArguments
	}
	file = strings.TrimPrefix(u.Path, "/files/")
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil || len(q) != 1 || len(q["version"]) != 1 || !validDocPath(file) {
		return "", "", 0, errInvalidArguments
	}
	version, e = strconv.Atoi(q.Get("version"))
	if e != nil || version < 1 || len(u.Host) > 64 || strings.ContainsAny(u.Host, "/:@%") {
		return "", "", 0, errInvalidArguments
	}
	return u.Host, file, version, nil
}

func (a *App) validateActionFileEvidence(ctx context.Context, owner, taskID, raw string) error {
	if !strings.HasPrefix(strings.TrimSpace(raw), "kite-action:") {
		return nil
	}
	id, file, version, err := parseActionFileLink(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if id != taskID {
		return errDocNotFound
	}
	if file == legacyActionPlanPath {
		file = generatedActionPlanPath
	}
	_, ok, err := a.dossier.GetDoc(ctx, owner, id, file, version)
	if err != nil {
		return err
	}
	if !ok {
		return errDocNotFound
	}
	return nil
}

type actionFilesPage struct {
	Dossier   *ext.DossierUsage `json:"dossier,omitempty"`
	Files     []actionFileView  `json:"files"`
	Truncated bool              `json:"truncated"`
	NextAfter string            `json:"nextAfter,omitempty"`
}

func (a *App) listActionFiles(ctx context.Context, owner, taskID, after string, limit int, prefixes ...string) (actionFilesPage, error) {
	if _, err := a.loadCodenameTask(ctx, owner, taskID); err != nil {
		return actionFilesPage{}, err
	}
	if limit < 0 || (after != "" && !validDocPath(after)) {
		return actionFilesPage{}, errInvalidArguments
	}
	if limit == 0 {
		limit = 50
	}
	if limit > 100 {
		limit = 100
	}
	prefix := ""
	if len(prefixes) > 0 {
		prefix = prefixes[0]
	}
	if len(prefix) > actionDocPathMaxBytes {
		return actionFilesPage{}, errInvalidArguments
	}
	// Keep the store's bounded page reader; skip nonmatching pages before taking
	// the extra matching row that determines the public continuation cursor.
	docs := []ActionDoc{}
	cursor := after
	for len(docs) <= limit {
		page, err := a.dossier.ListDocsPage(ctx, owner, taskID, cursor, 101)
		if err != nil {
			return actionFilesPage{}, err
		}
		for _, d := range page {
			if strings.HasPrefix(d.Path, prefix) {
				docs = append(docs, d)
			}
		}
		if len(page) < 101 || len(docs) > limit {
			break
		}
		cursor = page[len(page)-1].Path
	}
	out := actionFilesPage{Files: []actionFileView{}, Truncated: len(docs) > limit}
	if out.Truncated {
		docs = docs[:limit]
	}
	for _, d := range docs {
		if d.Path == generatedActionPlanPath {
			d.Path = legacyActionPlanPath
		}
		out.Files = append(out.Files, viewActionFile(d))
	}
	if out.Truncated {
		out.NextAfter = docs[len(docs)-1].Path
	}
	return out, nil
}

// getActionFiles 是网页文件页的按页目录（智能体走 MCP list_action_files，同一份查询，形态按各自的约定）：
// 路径字典序升序，一页 50 个、最多 100；响应是全站游标分页约定的 {items,next}。
// 按名册当下生成的「计划.md」库里没有行，补在最后一页（next 为空的那一页）。
func (a *App) getActionFiles(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	limit, after, ok := parsePathCursorQuery(c, 50, 100)
	if !ok {
		return
	}
	if dir, present := c.GetQuery("dir"); present {
		out, err := a.listActionFilesLayer(c.Request.Context(), owner, c.Param("id"), dir, after, limit, c.Query("kinds"))
		if errors.Is(err, errActionNotFound) {
			a.writeDossierError(c, err)
			return
		}
		if err != nil {
			storageWriteError(c, err)
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(200, out)
		return
	}
	out, err := a.listActionFiles(c.Request.Context(), owner, c.Param("id"), after, limit)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	page := CursorPage[actionFileView]{Items: out.Files}
	if out.NextAfter != "" {
		page.Next = encodePathCursor(out.NextAfter)
	} else {
		page.Items = append(page.Items, viewActionFile(generatedPlanDoc(owner, c.Param("id"))))
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, page)
}

func (a *App) downloadActionFile(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	file := c.Query("path")
	version, err := strconv.Atoi(c.Query("version"))
	if err != nil || version < 1 || !validDocPath(file) {
		a.writeDossierError(c, errInvalidArguments)
		return
	}
	if _, err = a.loadCodenameTask(c.Request.Context(), owner, c.Param("id")); err != nil {
		a.writeDossierError(c, err)
		return
	}
	// 与 read_action_doc 同源：计划.md 给按名册当下生成的那一份，不给存在同一路径下的旧手写原件。
	doc, ok, err := a.actionDocAt(c.Request.Context(), owner, c.Param("id"), file, version)
	if err != nil {
		a.writeDossierError(c, err)
		return
	}
	if !ok {
		a.writeDossierError(c, errDocNotFound)
		return
	}
	// Force attachment/octet-stream: an uploaded SVG/HTML must never execute in the console origin.
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(file)}))
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "sandbox; default-src 'none'")
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "application/octet-stream", doc.Content)
}

// Binary reads use byte offsets and bounded base64 chunks; text keeps the existing rune contract.
func binaryDocSlice(doc ActionDoc, offset, limit int) (docSlice, error) {
	if offset < 0 {
		return docSlice{}, errInvalidArguments
	}
	if limit <= 0 {
		limit = 24 << 10
	}
	if limit > 24<<10 {
		limit = 24 << 10
	}
	start := min(offset, len(doc.Content))
	end := min(start+limit, len(doc.Content))
	f := viewActionFile(doc)
	out := docSlice{ActionDoc: doc, Binary: true, Link: f.Link, DownloadPath: f.DownloadPath, Encoding: "base64", Data: base64.StdEncoding.EncodeToString(doc.Content[start:end]), Offset: offset, Returned: end - start, Truncated: end < len(doc.Content)}
	out.Content = nil
	if out.Truncated {
		out.NextOffset = end
	}
	return out, nil
}

func dossierIsBinary(data []byte) bool {
	return !utf8.Valid(data) || strings.IndexByte(string(data), 0) >= 0
}

func (a *App) listActionFilesLayer(ctx context.Context, owner, task, dir, after string, limit int, kinds string) (storageFilePage, error) {
	if _, err := a.loadCodenameTask(ctx, owner, task); err != nil {
		return storageFilePage{}, err
	}
	if err := a.storageReady(); err != nil {
		return storageFilePage{}, err
	}
	var selected []string
	if kinds != "" {
		selected = []string{}
		for _, kind := range strings.Split(kinds, ",") {
			if strings.TrimSpace(kind) == "action_file" {
				selected = append(selected, "action_file")
				break
			}
		}
	}
	out, err := a.storage.listStorageFiles(ctx, owner, storageListRequest{
		Group: "action_files", ActionID: task, Dir: dir, After: after, Limit: limit, Kinds: selected,
	})
	if err != nil || strings.Trim(dir, "/") != "" {
		return out, err
	}
	for i := range out.Files {
		f := &out.Files[i]
		if f.Kind == "action_file" && f.Path == generatedActionPlanPath {
			f.Path, f.Name = legacyActionPlanPath, legacyActionPlanPath
			f.DownloadPath = "/v1/tasks/" + url.PathEscape(task) + "/docs/download?" +
				url.Values{"path": {f.Path}, "version": {strconv.Itoa(f.Version)}}.Encode()
		}
	}
	if out.NextAfter == "" && (selected == nil || slices.Contains(selected, "action_file")) {
		plan := generatedPlanDoc(owner, task)
		refsComplete := true
		out.Files = append(out.Files, storageListFile{
			StorageFileItem: storageFileItem{Kind: "action_file", ID: task, ActionID: task, Path: plan.Path,
				Version: plan.Version, State: "active", Refs: []storageFileRef{}},
			Name: plan.Path, VersionCount: 1, RefsComplete: &refsComplete,
			DownloadPath: "/v1/tasks/" + url.PathEscape(task) + "/docs/download?" +
				url.Values{"path": {plan.Path}, "version": {strconv.Itoa(plan.Version)}}.Encode(),
		})
	}
	return out, nil
}
