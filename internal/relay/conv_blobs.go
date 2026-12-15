package relay

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/redact"
)

const (
	convBlobMaxBytes  = 8 << 20
	convBlobQuota     = 64 << 20
	convBlobPageBytes = 64 << 10
)

var (
	errConvBlobMissing  = errors.New("not_found")
	errConvBlobInvalid  = errors.New("invalid_arguments")
	errConvBlobQuota    = errors.New("blob_quota")
	errConvBlobMismatch = errors.New("session_mismatch")
)

type convBlobPage struct {
	Content    string `json:"content"`
	NextOffset int64  `json:"nextOffset,omitempty"`
}

func validConvBlobID(id string) bool {
	if len(id) != 64 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func convBlobKey(s convStoredStream, id string) string {
	return archiveKey(archiveUserID(s.Owner), s.Machine, s.ID, "b/"+id)
}

func (a *App) putConvBlob(c *gin.Context) {
	mt, err := a.authn.Verify(bearerToken(c.Request))
	if errors.Is(err, ErrAuthUnavailable) {
		c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "retry"})
		return
	}
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "session_mismatch"})
		return
	}
	id, sid := c.Param("id"), c.Query("sessionId")
	if !validConvBlobID(id) || sid == "" || len(sid) > 191 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if a.convStore == nil {
		c.JSON(http.StatusConflict, gin.H{"error": "session_mismatch"})
		return
	}
	s, err := a.convStore.stream(c.Request.Context(), sid)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && (s.Machine != mt.MachineID || s.Owner != mt.Owner ||
		(s.State != convLive && s.State != convBackfilling)):
		c.JSON(http.StatusForbidden, gin.H{"error": "session_mismatch"})
		return
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "retry"})
		return
	}
	contentType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || contentType != "text/plain" {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "invalid_arguments"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, convBlobMaxBytes))
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "blob_too_large"})
		} else {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "retry"})
		}
		return
	}
	if !utf8.Valid(raw) || sha256Hex(raw) != id {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	if a.blobByteWindow != nil {
		actor := mt.Owner
		if actor == "" {
			actor = "machine:" + mt.MachineID
		}
		if ok, retry := a.blobByteWindow.add(actor, int64(len(raw))); !ok {
			c.Header("Retry-After", strconv.Itoa(max(1, int((retry+time.Second-1)/time.Second))))
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "retry"})
			return
		}
	}
	err = a.storeConvBlob(c.Request.Context(), s, id, redact.Bytes(raw))
	switch {
	case errors.Is(err, errConvBlobMismatch):
		c.JSON(http.StatusForbidden, gin.H{"error": "session_mismatch"})
	case errors.Is(err, errConvBlobQuota):
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "blob_quota"})
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "retry"})
	default:
		c.Status(http.StatusOK)
	}
}

func (a *App) storeConvBlob(ctx context.Context, prior convStoredStream, id string, body []byte) error {
	db := a.sqlDB()
	if db == nil || a.archiveStore == nil || a.archiveStore.Backend() == "noop" || !a.cfg.SessionArchiveEnable {
		return errConvBlobMismatch
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stream, err := lockConvStream(ctx, tx, prior.ID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (stream.Machine != prior.Machine || stream.Owner != prior.Owner ||
		(stream.State != convLive && stream.State != convBackfilling)) {
		return errConvBlobMismatch
	}
	if err != nil {
		return err
	}
	var existing int64
	err = tx.QueryRowContext(ctx, `SELECT bytes FROM conv_blobs WHERE session_id=? AND blob_id=?`, stream.ID, id).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes),0) FROM conv_blobs WHERE session_id=?`, stream.ID).Scan(&total); err != nil {
		return err
	}
	size := int64(len(body))
	if total+size > convBlobQuota {
		return errConvBlobQuota
	}
	if err := a.archiveStore.Put(ctx, convBlobKey(stream, id), body, "text/plain; charset=utf-8"); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO conv_blobs(session_id,blob_id,bytes,created_at) VALUES (?,?,?,NOW(6))`, stream.ID, id, size)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (a *App) getConvBlob(c *gin.Context) {
	offset, err := strconv.ParseInt(orDefault(c.Query("offset"), "0"), 10, 64)
	limit, limitErr := strconv.Atoi(orDefault(c.Query("limit"), strconv.Itoa(convBlobPageBytes)))
	if err != nil || limitErr != nil || limit <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	page, err := a.readConvBody(c.Request.Context(), webActor(c), c.Param("id"), c.Param("blobId"), offset, limit)
	switch {
	case errors.Is(err, errConvBlobMissing):
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
	case errors.Is(err, errConvBlobInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
	case err != nil:
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "retry"})
	default:
		c.JSON(http.StatusOK, page)
	}
}

func (a *App) readConvBody(ctx context.Context, actor, sid, id string, offset int64, limit int) (convBlobPage, error) {
	if offset < 0 || limit <= 0 || !validConvBlobID(id) {
		return convBlobPage{}, errConvBlobInvalid
	}
	if a.convStore == nil {
		return convBlobPage{}, errConvBlobMissing
	}
	s, err := a.visibleConvStream(ctx, actor, sid)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !s.readable() || err != nil && err.Error() == "session_gone" {
		return convBlobPage{}, errConvBlobMissing
	}
	if err != nil {
		return convBlobPage{}, err
	}
	if caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok && !a.agentMachineAllowed(caller, s.Machine) {
		return convBlobPage{}, errors.New("scope_denied")
	}
	db := a.sqlDB()
	if db == nil {
		return convBlobPage{}, errConvBlobMissing
	}
	var size int64
	err = db.QueryRowContext(ctx, `SELECT bytes FROM conv_blobs WHERE session_id=? AND blob_id=?`, sid, id).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return convBlobPage{}, errConvBlobMissing
	}
	if err != nil {
		return convBlobPage{}, err
	}
	if offset >= size {
		return convBlobPage{}, nil
	}
	store, ok := a.archiveStore.(archiveStreamStore)
	if !ok {
		return convBlobPage{}, errors.New("conversation storage range read unavailable")
	}
	end := min(size, offset+int64(min(limit, convBlobPageBytes)))
	r, err := store.Open(ctx, convBlobKey(s, id), archiveByteRange{First: offset, Last: end - 1})
	if err != nil {
		return convBlobPage{}, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, end-offset))
	if err != nil {
		return convBlobPage{}, err
	}
	if int64(len(data)) != end-offset {
		return convBlobPage{}, io.ErrUnexpectedEOF
	}
	if !utf8.RuneStart(data[0]) {
		return convBlobPage{}, errConvBlobInvalid
	}
	for len(data) > 0 && !utf8.Valid(data) {
		data = data[:len(data)-1]
	}
	if len(data) == 0 {
		return convBlobPage{}, errConvBlobInvalid
	}
	page := convBlobPage{Content: string(data)}
	if next := offset + int64(len(data)); next < size {
		page.NextOffset = next
	}
	return page, nil
}
