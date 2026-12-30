package relay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// Avoid duplicate embedded JSON fields: wire schemas use this explicit shared shape.
type storageArgs = ext.StorageArgs

func (a *App) storageOperation(ctx context.Context, owner, actorKind, actorID, method string, in storageArgs) (any, error) {
	ctx = context.WithValue(ctx, storageFileActorKey{}, actorKind+":"+actorID)
	if err := a.storageReady(); err != nil {
		return nil, err
	}
	p := a.storage
	switch method {
	case "kite_list_storage_files", "kite_list_storage_trash":
		if method == "kite_list_storage_trash" {
			in.Group = "trash"
		}
		if in.Group == "deerlight_assets" && in.Sort == "" {
			break
		}
		return p.listStorageFiles(ctx, owner, storageListRequest{Group: in.Group, Dir: in.Dir, ActionID: in.ActionID, Query: in.Query, After: in.After, Limit: in.Limit, Sort: in.Sort})
	case "kite_read_storage_file":
		if in.Group == "action_files" && in.ID == "" {
			return a.readActionDoc(ctx, owner, in.ActionID, in.Path, in.Version, in.Offset, in.Limit)
		}
		if in.Group == "sessions" {
			key, name, err := p.archiveFile(ctx, owner, in.ID)
			if err != nil {
				return nil, err
			}
			return p.readObject(ctx, key, name, in)
		}
	case "kite_preview_storage_cleanup":
		if in.Mode == "" {
			in.Mode = "trash"
		}
		if in.SuggestionID != "" {
			var err error
			in.Items, err = p.storageSuggestionSelections(ctx, owner, in.SuggestionID)
			if err != nil {
				return nil, err
			}
			if in.SuggestionID == "empty_trash" || in.SuggestionID == "deerlight_incomplete_uploads" {
				in.Mode = "purge"
			}
		}
		external, unknown := p.references(ctx, owner, in.Items)
		t, err := p.previewStorage(ctx, owner, actorKind, actorID, in.Mode, in.Items, unknown, external)
		if err == nil && t.DecisionID != "" {
			a.broadcastStorageDecision(t)
		}
		return t, err
	case "kite_get_storage_cleanup":
		return p.getStorageCleanup(ctx, owner, in.ID)
	case "kite_restore_storage_items":
		return p.restoreStorage(ctx, owner, in.IdempotencyKey, in.Items)
	case "kite_confirm_storage_cleanup":
		return nil, storageErr("storage_confirm_requires_user")
	}
	if p.platformOperation != nil {
		return p.platformOperation(ctx, owner, method, in)
	}
	return nil, storageErr("storage_invalid_request")
}
func (a *App) agentStorageTool(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	var in storageArgs
	if jsonx.DecodeStrict(raw, &in) != nil {
		return nil, errInvalidArguments
	}
	name = sessiontools.Canonical(name)
	if err := a.appStoragePrecheck(ctx, c, name, in); err != nil {
		return nil, err
	}
	kind := "credential"
	actor := c.ID
	if sid := callerSessionOf(c); sid != "" {
		kind = "session"
		actor = sid
	}
	out, err := a.storageOperation(ctx, c.Owner, kind, actor, name, in)
	if err != nil {
		var e *storageFileError
		if c.App != nil {
			if errors.As(err, &e) {
				if e.Code == "storage_invalid_request" {
					return nil, storageErr("invalid_arguments")
				}
				if name == "kite_get_storage_cleanup" && e.Code == "storage_item_not_found" {
					return nil, storageErr("not_found")
				}
			}
		}
		if errors.As(err, &e) {
			return nil, e
		}
		return nil, storageErr(storageFileCode(err))
	}
	if c.App != nil && name == "kite_get_storage_cleanup" {
		t, ok := out.(storageCleanup)
		if !ok || !a.appStorageCleanupAllowed(ctx, c.Owner, t) {
			return nil, storageErr("not_found")
		}
	}
	return out, nil
}
func storageWriteError(c *gin.Context, err error) {
	code := storageFileCode(err)
	status := http.StatusConflict
	if code == "storage_item_not_found" {
		status = 404
	}
	if code == "storage_confirm_requires_user" {
		status = 403
	}
	if strings.HasSuffix(code, "unavailable") {
		status = 503
	}
	if strings.HasPrefix(code, "storage_invalid") {
		status = 400
	}
	result := gin.H{"error": code}
	var e *storageFileError
	if errors.As(err, &e) {
		for k, v := range e.Fields {
			result[k] = v
		}
	}
	c.JSON(status, result)
}
func (p *trashStore) archiveFile(ctx context.Context, owner, id string) (string, string, error) {
	var key, name string
	err := p.db.QueryRowContext(ctx, "SELECT key_md,session_id FROM session_archives WHERE account_id=? AND id=? AND state='active' AND status='archived'", owner, id).Scan(&key, &name)
	if err != nil {
		return "", "", storageErr("storage_item_not_found")
	}
	return key, name + ".md", nil
}
func (p *trashStore) readObject(ctx context.Context, key, name string, in storageArgs) (any, error) {
	if in.Offset < 0 || in.Offset > int(storageFileMaxBytes) {
		return nil, storageErr("storage_invalid_request")
	}
	limit := in.Limit
	if limit == 0 {
		limit = 24 << 10
	}
	if limit < 0 || limit > 24<<10 {
		return nil, storageErr("storage_invalid_request")
	}
	stream, ok := p.store.(archiveStreamStore)
	if !ok {
		return nil, storageErr("storage_usage_unavailable")
	}
	r, err := stream.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	if _, err = io.CopyN(io.Discard, r, int64(in.Offset)); err != nil && err != io.EOF {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(r, int64(limit+1)))
	if err != nil {
		return nil, err
	}
	truncated := len(b) > limit
	if truncated {
		b = b[:limit]
	}
	out := map[string]any{"name": name, "offset": in.Offset, "returned": len(b), "truncated": truncated, "downloadPath": "/v1/storage/files/" + url.PathEscape(in.ID) + "/download?group=" + url.QueryEscape(in.Group), "offsetUnit": "byte"}
	if utf8.Valid(b) {
		out["text"] = string(b)
	} else {
		out["binary"] = true
		out["encoding"] = "base64"
		out["data"] = base64.StdEncoding.EncodeToString(b)
	}
	if truncated {
		out["nextOffset"] = in.Offset + len(b)
	}
	return out, nil
}
