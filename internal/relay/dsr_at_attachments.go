package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/wire"
)

type atFile struct {
	ID, Name, MIME, Ref string
	Size                int64
	Expires             time.Time
}

func (a *App) registerATAttachmentRoutes(web *gin.RouterGroup) {
	web.POST("/attachments/staged", a.denyDemo("session.message"), a.postATAttachmentStage)
	web.POST("/sessions/:id/attachments", a.denyDemo("session.message"), a.postATSessionAttachments)
}

func atName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r < 32 || r == 127 {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		return "upload"
	}
	if len(name) > 200 {
		return "upload"
	}
	return name
}

type atPart struct {
	name, mime string
	data       []byte
}

// Process one part at a time, keeping the batch bounded to one file in memory.
func visitATFiles(c *gin.Context, visit func(atPart) error) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, wire.AttachmentMaxBytes*wire.AttachmentMaxCount+2*1024*1024)
	reader, err := c.Request.MultipartReader()
	if err != nil {
		return err
	}
	count := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		_, params, dispositionErr := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		_, hasFilename := params["filename"]
		if part.FormName() != "files" || dispositionErr != nil || !hasFilename || count >= wire.AttachmentMaxCount {
			_ = part.Close()
			return errors.New("invalid_files")
		}
		data, err := io.ReadAll(io.LimitReader(part, wire.AttachmentMaxBytes+1))
		_ = part.Close()
		if err != nil || int64(len(data)) > wire.AttachmentMaxBytes {
			return errors.New("invalid_files")
		}
		count++
		if err := visit(atPart{atName(part.FileName()), part.Header.Get("Content-Type"), data}); err != nil {
			return err
		}
	}
	if count == 0 {
		return errors.New("invalid_files")
	}
	return nil
}

// Read staged objects with a hard bound even if an upload exceeds its declared size.
func (a *App) atReadBounded(ctx context.Context, key string) ([]byte, error) {
	store, ok := a.archiveStore.(archiveStreamStore)
	if !ok {
		return nil, errors.New("file_transfer_unavailable")
	}
	reader, err := store.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, wire.AttachmentMaxBytes+1))
	if err != nil || int64(len(data)) > wire.AttachmentMaxBytes {
		return nil, errors.New("file_transfer_unavailable")
	}
	return data, nil
}

func (a *App) atStage(ctx context.Context, actor, name, mime string, data []byte) (atFile, error) {
	if a.deliveries == nil || a.deliveries.db == nil || a.archiveStore == nil {
		return atFile{}, errors.New("unavailable")
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	if !a.fileRateOK(actor, int64(len(data))) {
		return atFile{}, errors.New("rate_limited")
	}
	expires := time.Now().UTC().Add(time.Hour)
	mode, ref, _ := a.mintFileReadXferSlot(actor, mime, "", true, ext.TeamFileWorkspace)
	if mode != wire.FileModePresigned {
		return atFile{}, errors.New(a.fileXferFailure())
	}
	key := fileXferKey(archiveUserID(actor), ref)
	if err := a.archiveStore.Put(ctx, key, data, mime); err != nil {
		return atFile{}, err
	}
	if err := a.completeFileTransfer(ctx, key, ref); err != nil {
		return atFile{}, errors.Join(err, a.archiveStore.Delete(ctx, key))
	}
	item := atFile{ID: "at_" + uuid.NewString(), Name: name, MIME: mime, Ref: ref, Size: int64(len(data)), Expires: expires}
	_, err := a.deliveries.db.ExecContext(ctx, `INSERT INTO staged_attachments(id,owner,object_key,name,mime,size,expires_at) VALUES(?,?,?,?,?,?,?)`, item.ID, actor, key, item.Name, item.MIME, item.Size, item.Expires)
	if err != nil {
		return atFile{}, errors.Join(err, a.archiveStore.Delete(ctx, key))
	}
	return item, nil
}

// attachmentFailureCode names the one failure that trying again cannot fix.
func attachmentFailureCode(err error, other string) string {
	if err.Error() == wire.FileErrorStorageNotConfigured {
		return wire.FileErrorStorageNotConfigured
	}
	return other
}

func (a *App) postATAttachmentStage(c *gin.Context) {
	actor := webActor(c)
	result := make([]wire.StagedAttachmentResponse, 0)
	var staged []atFile
	failedName := ""
	ctx, cancel := context.WithTimeout(c.Request.Context(), wire.FileTransferTimeout*wire.AttachmentMaxCount)
	defer cancel()
	err := visitATFiles(c, func(f atPart) error {
		fileCtx, fileCancel := context.WithTimeout(ctx, wire.FileTransferTimeout)
		item, err := a.atStage(fileCtx, actor, f.name, f.mime, f.data)
		fileCancel()
		if err != nil {
			failedName = f.name
			return err
		}
		staged = append(staged, item)
		result = append(result, wire.StagedAttachmentResponse{StagedID: item.ID, Name: item.Name, ExpiresAt: item.Expires.UnixMilli()})
		return nil
	})
	if err != nil {
		for _, old := range staged {
			if cleanupErr := a.atDelete(context.Background(), actor, old); cleanupErr != nil {
				a.log.Warn("attachment cleanup failed", zap.Error(cleanupErr))
			}
		}
		if failedName != "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": attachmentFailureCode(err, "file_transfer_unavailable"), "name": failedName})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_files"})
		}
		return
	}
	c.JSON(http.StatusOK, wire.StagedAttachmentsResponse{Attachments: result})
}

func (a *App) atDelete(ctx context.Context, actor string, item atFile) error {
	if a.deliveries == nil || a.deliveries.db == nil || a.archiveStore == nil {
		return errors.New("unavailable")
	}
	if _, err := a.deliveries.db.ExecContext(ctx, `DELETE FROM staged_attachments WHERE id=? AND owner=?`, item.ID, actor); err != nil {
		return err
	}
	return a.archiveStore.Delete(ctx, fileXferKey(archiveUserID(actor), item.Ref))
}

func (a *App) atPut(ctx context.Context, actor string, session Session, name, mime string, data []byte) (wire.SessionAttachmentResponse, error) {
	if !a.attachmentScopeOK(actor, "", session.ID) {
		return wire.SessionAttachmentResponse{}, errors.New("unavailable")
	}
	policy, code := a.fileGuardPolicy(actor, session.MachineID, session.Workspace, "file.put")
	if code != "" {
		return wire.SessionAttachmentResponse{}, errors.New("unavailable")
	}
	owner, _, ownerErr := lookupMachineOwner(a.authn, session.MachineID)
	if ownerErr != nil {
		return wire.SessionAttachmentResponse{}, ownerErr
	}
	mode, ref, _ := a.mintFileReadXferSlot(actor, fileXferDefaultContentType, "", true, ext.TeamFileWorkspace)
	if mode != wire.FileModePresigned {
		return wire.SessionAttachmentResponse{}, errors.New(a.fileXferFailure())
	}
	key := fileXferKey(archiveUserID(actor), ref)
	if err := a.archiveStore.Put(ctx, key, data, fileXferDefaultContentType); err != nil {
		return wire.SessionAttachmentResponse{}, err
	}
	if err := a.completeFileTransfer(ctx, key, ref); err != nil {
		return wire.SessionAttachmentResponse{}, err
	}
	url, err := a.fileXferGetURL(ctx, key, ext.TeamFileWorkspace)
	if err != nil || url == "" {
		return wire.SessionAttachmentResponse{}, errors.New("unavailable")
	}
	id := uuid.NewString()
	rel := ".kite-uploads/" + id + "-" + atName(name)
	request := uuid.NewString()
	responses := make(chan wire.Frame, 1)
	if !a.fileReqs.recordAgent(request, actor, session.MachineID, session.Workspace, func(f wire.Frame) {
		select {
		case responses <- f:
		default:
		}
	}) {
		return wire.SessionAttachmentResponse{}, errors.New("unavailable")
	}
	defer a.fileReqs.consume(request)
	sum := sha256.Sum256(data)
	command := wire.FilePutCommit{ReqID: request, MachineID: session.MachineID, Root: session.Workspace, RelPath: rel, Name: name, Mode: mode, Ref: ref, GetURL: url, Digest: hex.EncodeToString(sum[:]), WorkspacePolicy: policy, AttachmentSessionID: session.ID}
	a.audit.Log(AuditEntry{Kind: AuditFilePut, MachineID: session.MachineID, Actor: actor, Detail: putAuditDetail(rel, command.Digest)})
	frame, err := wire.NewFrame(wire.TypeFilePutCommit, command)
	if err != nil || !a.routeToDaemon(session.MachineID, frame) {
		return wire.SessionAttachmentResponse{}, errors.New("unavailable")
	}
	select {
	case f := <-responses:
		var out wire.FilePutResult
		if f.Decode(&out) != nil || out.Status != wire.FileStatusOK {
			return wire.SessionAttachmentResponse{}, errors.New("unavailable")
		}
	case <-ctx.Done():
		return wire.SessionAttachmentResponse{}, ctx.Err()
	}
	sep := "/"
	if strings.Contains(session.Workspace, "\\") {
		sep = "\\"
		rel = strings.ReplaceAll(rel, "/", "\\")
	}
	if owner != "" {
		a.recordOSSTraffic(owner, int64(len(data)))
	}
	return wire.SessionAttachmentResponse{AttachmentID: id, Name: name, Path: strings.TrimRight(session.Workspace, "/\\") + sep + rel}, nil
}

func (a *App) postATSessionAttachments(c *gin.Context) {
	actor, sid := webActor(c), c.Param("id")
	if !a.attachmentScopeOK(actor, "", sid) {
		c.Status(http.StatusNotFound)
		return
	}
	session, ok := a.sessions.Get(sid)
	if !ok || session.Workspace == "" {
		c.Status(http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), wire.FileTransferTimeout*wire.AttachmentMaxCount)
	defer cancel()
	result := make([]wire.SessionAttachmentResponse, 0)
	failedName := ""
	rateLimited := false
	err := visitATFiles(c, func(f atPart) error {
		if !a.fileRateOK(actor, int64(len(f.data))) {
			failedName = f.name
			rateLimited = true
			return errors.New("rate_limited")
		}
		item, err := a.atPut(ctx, actor, session, f.name, f.mime, f.data)
		if err != nil {
			failedName = f.name
			return err
		}
		result = append(result, item)
		return nil
	})
	if err != nil {
		if rateLimited {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate_limited", "name": failedName})
		} else if failedName != "" {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": attachmentFailureCode(err, "attachment_failed"), "name": failedName})
		} else {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_files"})
		}
		return
	}
	c.JSON(http.StatusOK, wire.SessionAttachmentsResponse{Attachments: result})
}

// resolveATInitial holds the delivery lane until every staged file is on the
// session machine and the resolved paths have been stored with the delivery.
func (a *App) resolveATInitial(candidate sessionDelivery) {
	ctx := context.Background()
	cancel := func() {}
	if base, started := replayBase(candidate); started {
		ctx, cancel = context.WithDeadline(ctx, base.Add(sessionDeliveryReplayWindow))
	}
	defer cancel()
	unlock, err := a.deliveryLanes.LockCtx(ctx, candidate.SessionID)
	if err != nil {
		return
	}
	d, err := a.deliveries.lookup(ctx, candidate.Owner, candidate.SessionID, candidate.DeliveryID)
	if err != nil || !deliveryPending(d) || len(d.StagedAttachmentIDs) == 0 || d.StagedAttachmentsResolved {
		unlock()
		return
	}
	sess, exists := a.sessions.Get(d.SessionID)
	if !exists {
		unlock()
		return
	}
	if !a.attachmentScopeOK(d.Owner, "", d.SessionID) {
		d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, wire.DSRErrorAttachmentFailed
		d.FailedAttachments = make([]wire.AttachmentFailure, 0, len(d.StagedAttachmentIDs))
		for _, id := range d.StagedAttachmentIDs {
			d.FailedAttachments = append(d.FailedAttachments, wire.AttachmentFailure{ID: id, Code: wire.DSRErrorAttachmentFailed})
		}
		d.Revision++
		if a.deliveries.update(ctx, d) == nil {
			a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason, FailedAttachments: d.FailedAttachments})
			a.emitDeliveryEvent(d)
			a.deliveryWake(d)
		}
		unlock()
		return
	}
	var resolved []wire.DeliverAttachment
	var used []atFile
	seen := make(map[string]bool)
	var failure *wire.AttachmentFailure
	for _, id := range d.StagedAttachmentIDs {
		item := atFile{ID: id}
		var key string
		if seen[id] || a.deliveries.db == nil {
			failure = &wire.AttachmentFailure{ID: id, Code: wire.DSRErrorAttachmentFailed}
			break
		}
		seen[id] = true
		err = a.deliveries.db.QueryRowContext(ctx, `SELECT object_key,name,mime,size,expires_at FROM staged_attachments WHERE id=? AND owner=? AND ready=TRUE AND expires_at>?`, id, d.Owner, a.deliveries.timeNow().UTC()).Scan(&key, &item.Name, &item.MIME, &item.Size, &item.Expires)
		if err != nil || !strings.HasPrefix(key, (fileXferKey(archiveUserID(d.Owner), "")+"/")) {
			failure = &wire.AttachmentFailure{ID: id, Name: item.Name, Code: wire.DSRErrorAttachmentFailed}
			break
		}
		item.Ref = strings.TrimPrefix(key, (fileXferKey(archiveUserID(d.Owner), "") + "/"))
		body, e := a.atReadBounded(ctx, key)
		if e != nil || int64(len(body)) != item.Size {
			failure = &wire.AttachmentFailure{ID: id, Name: item.Name, Code: wire.DSRErrorAttachmentFailed}
			break
		}
		fileCtx, fileCancel := context.WithTimeout(ctx, wire.FileTransferTimeout)
		uploaded, e := a.atPut(fileCtx, d.Owner, sess, item.Name, item.MIME, body)
		fileCancel()
		if e != nil {
			failure = &wire.AttachmentFailure{ID: id, Name: item.Name, Code: wire.DSRErrorAttachmentFailed}
			break
		}
		used = append(used, item)
		resolved = append(resolved, wire.DeliverAttachment{Path: uploaded.Path, Name: item.Name, Mime: item.MIME, Size: item.Size})
	}
	if failure != nil {
		d.State, d.Outcome, d.Reason = "failed", wire.DeliverFailed, wire.DSRErrorAttachmentFailed
		d.FailedAttachments = []wire.AttachmentFailure{*failure}
		d.Revision++
		if a.deliveries.update(ctx, d) == nil {
			a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: d.SessionID, Outcome: d.Outcome, Reason: d.Reason, FailedAttachments: d.FailedAttachments})
			a.emitDeliveryEvent(d)
			a.deliveryWake(d)
		}
		unlock()
		return
	}
	if isACPSession(sess) {
		d.Attachments = append(d.Attachments, resolved...)
	} else {
		for _, attachment := range resolved {
			d.Text += "\n@" + attachment.Path
		}
	}
	now := a.deliveries.timeNow().UTC()
	d.StagedAttachmentsResolved = true
	d.StagedResolvedAt = &now
	d.Revision++
	if err := a.deliveries.update(ctx, d); err != nil {
		unlock()
		return
	}
	for _, item := range used {
		if cleanupErr := a.atDelete(ctx, d.Owner, item); cleanupErr != nil {
			a.log.Warn("attachment cleanup failed", zap.Error(cleanupErr))
		}
	}
	unlock()
	a.sendSessionDelivery(ctx, d)
}

func atSameIDs(a, b []string) bool { return slices.Equal(a, b) }
func atValidIDs(ids []string) bool {
	if len(ids) > wire.AttachmentMaxCount {
		return false
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !strings.HasPrefix(id, "at_") || len(id) > 100 || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

// attachmentScopeOK preserves the existing visibility rules while limiting a
// worker to its own live session. Caller identity is supplied by the relay.
func (a *App) attachmentScopeOK(owner, callerSessionID, targetSessionID string) bool {
	target, ok := a.sessions.Get(targetSessionID)
	if !ok || !a.sessionAccessibleTo(owner, targetSessionID) {
		return false
	}
	if callerSessionID == "" {
		return true
	}
	caller, ok := a.sessions.Get(callerSessionID)
	if !ok || !caller.Running {
		return false
	}
	machineOwner, found, err := lookupMachineOwner(a.authn, caller.MachineID)
	if err != nil || !found || machineOwner != owner {
		return false
	}
	if caller.ActionRole == wire.ActionRoleWorker {
		return callerSessionID == targetSessionID && target.Running
	}
	return true
}

func (a *App) sweepATAttachments(ctx context.Context, now time.Time) {
	if a.deliveries == nil || a.deliveries.db == nil {
		return
	}
	if _, err := a.deliveries.db.ExecContext(ctx, `DELETE FROM staged_attachments WHERE expires_at<=? LIMIT 256`, now); err != nil {
		a.log.Warn("expired attachment cleanup failed", zap.Error(err))
	}
}

func (a *App) retryATInitial(d sessionDelivery) bool {
	if !d.Initial || d.StagedAttachmentsResolved || len(d.StagedAttachmentIDs) == 0 {
		return false
	}
	if base, started := replayBase(d); started && a.deliveries.timeNow().Sub(base) >= sessionDeliveryReplayWindow {
		return false
	}
	sess, ok := a.sessions.Get(d.SessionID)
	if ok && sess.Running && sess.Phase != wire.PhasePreparing {
		a.launchATInitial(d)
		return true
	}
	if ok && sess.EndedAt == nil && sess.Phase == wire.PhasePreparing {
		a.renewATInitialLease(d)
	}
	return false
}

// renewATInitialLease keeps a first message's staged attachments alive while
// its session is still starting (startup has no fixed limit). It renews only
// leases with less than 30 minutes left, to one hour from now, and never
// revives an expired one. Once the delivery settles renewal stops and the
// attachments expire within the hour.
func (a *App) renewATInitialLease(d sessionDelivery) {
	if a.deliveries.db == nil {
		return
	}
	now := a.deliveries.timeNow().UTC()
	args := []any{now.Add(time.Hour), d.Owner}
	marks := make([]string, 0, len(d.StagedAttachmentIDs))
	for _, id := range d.StagedAttachmentIDs {
		marks = append(marks, "?")
		args = append(args, id)
	}
	args = append(args, now, now.Add(30*time.Minute))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.deliveries.db.ExecContext(ctx, `UPDATE staged_attachments SET expires_at=? WHERE owner=? AND id IN (`+strings.Join(marks, ",")+`) AND expires_at>? AND expires_at<?`, args...); err != nil {
		a.log.Warn("first message attachment lease renewal failed", zap.String("session", d.SessionID), zap.Error(err))
	}
}

func (a *App) launchATInitial(d sessionDelivery) {
	key := deliveryKey(d.Owner, d.SessionID, d.DeliveryID)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		defer cancel()
		unlock, err := a.atResolving.LockCtx(ctx, key)
		if err != nil {
			return
		}
		defer unlock()
		a.resolveATInitial(d)
	}()
}
