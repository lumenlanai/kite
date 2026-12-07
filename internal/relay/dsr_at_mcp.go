package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) handleATAttachmentAction(machine string, request wire.ActionToolRequest) bool {
	if request.Method != "at_prepare_attachment" && request.Method != "at_finish_attachment" {
		return false
	}
	if len(request.Arguments) > 4096 {
		a.finishActionToolRequest(machine, request, nil, errors.New("invalid_arguments"))
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), wire.FileTransferTimeout)
	defer cancel()
	if sess, ok := a.sessions.Get(request.SessionID); !ok || !sess.Running || sess.MachineID != machine {
		a.finishActionToolRequest(machine, request, nil, errors.New("session_identity_denied"))
		return true
	}
	owner, err := a.actionTrackingOwnerFor(machine, request.SessionID)
	if err != nil {
		identity, identityErr := a.actionIdentityFor(ctx, machine, request.SessionID)
		if identityErr != nil {
			a.finishActionToolRequest(machine, request, nil, errors.New("session_identity_denied"))
			return true
		}
		owner = identity.owner
	}
	result, err := a.atAttachmentAction(ctx, owner, request.SessionID, request.Method, request.Arguments)
	a.finishActionToolRequest(machine, request, result, err)
	return true
}

func (a *App) atAttachmentAction(ctx context.Context, owner, caller, method string, raw json.RawMessage) (any, error) {
	if a.deliveries == nil || a.deliveries.db == nil || a.archiveStore == nil {
		return nil, errors.New("file_transfer_unavailable")
	}
	switch method {
	case "at_prepare_attachment":
		var p struct {
			Name   string `json:"name"`
			MIME   string `json:"mime"`
			Size   int64  `json:"size"`
			Digest string `json:"digest"`
			Target string `json:"targetSessionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || p.Name == "" || len(p.Name) > 200 || p.Size < 0 || p.Size > wire.AttachmentMaxBytes || len(p.Digest) != 64 || len(p.MIME) > 255 {
			return nil, errors.New("invalid_arguments")
		}
		if _, err := hex.DecodeString(p.Digest); err != nil {
			return nil, errors.New("invalid_arguments")
		}
		if p.Target != "" && !a.attachmentScopeOK(owner, caller, p.Target) {
			return nil, errors.New("not_found")
		}
		if p.Target == "" {
			if s, ok := a.sessions.Get(caller); ok && s.ActionRole == wire.ActionRoleWorker {
				return nil, errors.New("not_found")
			}
		}
		if !a.fileRateOK(owner, p.Size) {
			return nil, errors.New("rate_limited")
		}
		if p.MIME == "" {
			p.MIME = "application/octet-stream"
		}
		mode, ref, url := a.mintFileReadXferSlot(owner, p.MIME, "", true, ext.TeamFileWorkspace)
		if mode != wire.FileModePresigned || url == "" {
			return nil, errors.New("file_transfer_unavailable")
		}
		id := "at_" + uuid.NewString()
		expires := time.Now().UTC().Add(time.Hour)
		_, err := a.deliveries.db.ExecContext(ctx, `INSERT INTO staged_attachments(id,owner,object_key,name,mime,size,expires_at,digest,caller_session_id,target_session_id,ready) VALUES(?,?,?,?,?,?,?,?,?,?,FALSE)`, id, owner, fileXferKey(archiveUserID(owner), ref), atName(p.Name), p.MIME, p.Size, expires, p.Digest, caller, p.Target)
		if err != nil {
			return nil, err
		}
		return map[string]any{"stagedId": id, "putUrl": url}, nil
	case "at_finish_attachment":
		var p struct {
			ID     string `json:"stagedId"`
			Target string `json:"targetSessionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || !atValidIDs([]string{p.ID}) {
			return nil, errors.New("invalid_arguments")
		}
		var item atFile
		var key, digest, target string
		item.ID = p.ID
		err := a.deliveries.db.QueryRowContext(ctx, `SELECT object_key,name,mime,size,expires_at,digest,target_session_id FROM staged_attachments WHERE id=? AND owner=? AND caller_session_id=? AND ready=FALSE AND expires_at>?`, p.ID, owner, caller, time.Now().UTC()).Scan(&key, &item.Name, &item.MIME, &item.Size, &item.Expires, &digest, &target)
		prefix := fileXferKey(archiveUserID(owner), "") + "/"
		if err != nil || target != p.Target || !strings.HasPrefix(key, prefix) {
			return nil, errors.New("not_found")
		}
		if target != "" && !a.attachmentScopeOK(owner, caller, target) {
			return nil, errors.New("not_found")
		}
		body, err := a.atReadBounded(ctx, key)
		sum := sha256.Sum256(body)
		if err != nil || int64(len(body)) != item.Size || hex.EncodeToString(sum[:]) != digest {
			return nil, errors.New("file_transfer_unavailable")
		}
		item.Ref = strings.TrimPrefix(key, prefix)
		if err := a.completeFileTransfer(ctx, key, item.Ref); err != nil {
			return nil, errors.New("file_transfer_unavailable")
		}
		if target == "" {
			res, e := a.deliveries.db.ExecContext(ctx, `UPDATE staged_attachments SET ready=TRUE WHERE id=? AND owner=? AND caller_session_id=? AND ready=FALSE`, p.ID, owner, caller)
			if e != nil {
				return nil, e
			}
			rows, e := res.RowsAffected()
			if e != nil || rows != 1 {
				return nil, errors.New("file_transfer_unavailable")
			}
			return wire.StagedAttachmentResponse{StagedID: item.ID, Name: item.Name, ExpiresAt: item.Expires.UnixMilli()}, nil
		}
		session, ok := a.sessions.Get(target)
		if !ok {
			return nil, errors.New("not_found")
		}
		result, err := a.atPut(ctx, owner, session, item.Name, item.MIME, body)
		if err != nil {
			return nil, err
		}
		if cleanupErr := a.atDelete(ctx, owner, item); cleanupErr != nil {
			a.log.Warn("attachment cleanup failed", zap.Error(cleanupErr))
		}
		return result, nil
	}
	return nil, errors.New("invalid_arguments")
}
