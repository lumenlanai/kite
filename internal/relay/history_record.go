package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// archiveExtConvRecord 是会话记录对象的扩展名：与 jsonl / md / meta 同一代际、同一 sessions/ 前缀，
// 因此自动经 ledgerArchiveStore 记进 kite-sessions-v1。
const archiveExtConvRecord = "conv.json.gz"

const (
	// 与归档上传同一组上限：gzip 体 32 MB、展开 64 MB。
	maxRecordUploadBytes = maxArchiveUploadBytes
	maxRecordRawBytes    = maxArchiveRawBytesRelay
)

var errRecordNotFound = errors.New("record_not_found")

type recordDecodeError struct{}

func (recordDecodeError) Error() string { return errRecordNotFound.Error() }

func (recordDecodeError) Unwrap() error { return errRecordNotFound }

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// recordOnlyArchiveID is stable for one immutable close fact .
func recordOnlyArchiveID(owner, machine, session string, endedAt int64) string {
	return "rec_" + sha256Hex([]byte(owner + "\x00" + machine + "\x00" + session + "\x00" + strconv.FormatInt(endedAt, 10)))[:48]
}

// postSessionRecord 收 daemon 上行的会话记录。
//
// 机器令牌鉴权；归档编号必须属于这台机器的这次对话。落点与归档同一代际，
// 成功后把记录状态写回该归档行并派生检索正文。
func (a *App) postSessionRecord(c *gin.Context) {
	if !a.cfg.SessionArchiveEnable {
		c.JSON(http.StatusForbidden, gin.H{"error": "会话归档未启用"})
		return
	}
	token := bearerToken(c.Request)
	mt, err := a.authn.Verify(token)
	if err != nil {
		if errors.Is(err, ErrAuthUnavailable) {
			c.Header("Retry-After", strconv.Itoa(authUnavailableRetryAfterSecs))
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "接入校验暂不可用，请稍后重试"})
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	sessionID := strings.TrimSpace(c.Query("sessionId"))
	archiveID := strings.TrimSpace(c.Query("archiveId"))
	if sessionID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺 sessionId"})
		return
	}
	raw, err := readGzipBody(c, maxRecordUploadBytes, maxRecordRawBytes)
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": wire.ConvRecordErrTooLarge})
		return
	}
	var rec wire.ConvRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": wire.ConvRecordErrInvalid})
		return
	}
	if rec.Schema != wire.ConvRecordSchema || rec.Version != wire.ConvRecordVersion || rec.SessionID != sessionID || rec.EndedAt <= 0 || rec.EndedAt > time.Now().Add(10*time.Minute).UnixMilli() || rec.StartedAt > rec.EndedAt {
		c.JSON(http.StatusBadRequest, gin.H{"error": wire.ConvRecordErrInvalid})
		return
	}
	var row SessionArchive
	var found bool
	recordOnly := false
	recordOwner := ""
	if archiveID != "" {
		row, found, err = a.archiveRepo.Get(c.Request.Context(), archiveID)
	} else if rs, ok := a.archiveRepo.(archiveRecordStore); ok {
		// daemon 在归档成功之后才交记录，可以不回带归档编号：
		// 按 <machine, sessionId> 取最新一条归档行，归属校验与带编号时同一条。
		row, found, err = rs.LatestArchiveBySession(c.Request.Context(), sessionID)
		if found && row.MachineID != mt.MachineID {
			found = false
		}
	} else {
		c.JSON(http.StatusNotFound, gin.H{"error": wire.ConvRecordErrArchiveNotFound})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "archive_index_unavailable"})
		return
	}
	if archiveID == "" && (!found || (row.KeyJSONL == "" && row.StorageStatus != archiveSkippedTooLarge)) {
		// ACP has no file archive. Ownership comes from the authenticated
		// machine and its session, never from fields supplied in the record.
		sess, exists := a.sessions.Get(sessionID)
		owner, owned, ownerErr := lookupMachineOwner(a.authn, mt.MachineID)
		if ownerErr != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "archive_index_unavailable"})
			return
		}
		found = false
		if exists && owned && owner != "" && sess.MachineID == mt.MachineID && a.sessionAccessibleTo(owner, sessionID) {
			recordOwner = owner
			owner = archiveAccountFor(owner, sess)
			row = SessionArchive{ID: recordOnlyArchiveID(owner, mt.MachineID, sessionID, rec.EndedAt), SessionID: sessionID, AccountID: owner, MachineID: mt.MachineID, MachineName: a.machineNameOnly(mt.MachineID), Title: sess.Title, Vendor: sess.Vendor, Workspace: sess.Workspace, Status: archiveStatusArchived, StorageStatus: archiveStored, Redacted: true, ArchivedAt: time.UnixMilli(rec.EndedAt).UTC()}
			found, recordOnly = true, true
		}
	}
	if !found || row.SessionID != sessionID || row.MachineID != mt.MachineID || row.Status != archiveStatusArchived {
		c.JSON(http.StatusNotFound, gin.H{"error": wire.ConvRecordErrArchiveNotFound})
		return
	}

	if err := redactRecordText(&rec); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "record_index_unavailable"})
		return
	}
	rec.Source = wire.ConvRecordSourceNative
	ctx, finish, admissionErr := a.operationHooks().Admit(c.Request.Context(), row.AccountID)
	if admissionErr != nil {
		status, code := http.StatusUnauthorized, "unauthorized"
		if errors.Is(admissionErr, ErrAuthUnavailable) {
			status, code = http.StatusServiceUnavailable, "auth_unavailable"
		}
		c.JSON(status, gin.H{"error": code})
		return
	}
	defer finish()
	c.Request = c.Request.WithContext(ctx)

	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "record_index_unavailable"})
		return
	}
	exists := false
	state := wire.ConvRecordStateReady
	digest := ""
	write := func(ctx context.Context) error {
		var writeErr error
		exists, state, digest, writeErr = a.saveNativeRecord(ctx, rs, row, rec)
		return writeErr
	}
	err = a.withArchiveCredential(ctx, mt.MachineID, func(ctx context.Context, hold archiveCredentialHold) error {
		if recordOnly {
			return rs.WithRecordOnlyWrite(ctx, row, recordOwner, hold, write)
		}
		return rs.WithRecordWrite(ctx, row, hold, write)
	})
	if errors.Is(err, ErrAuthUnavailable) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "auth_unavailable"})
		return
	}
	if errors.Is(err, errRecordOnlyGone) || errors.Is(err, errFrozenConvRecord) || errors.Is(err, errArchiveCredentialGone) {
		c.JSON(http.StatusNotFound, gin.H{"error": wire.ConvRecordErrArchiveNotFound})
		return
	}
	if err != nil {
		a.log.Warn("会话记录保存失败", zap.String("archive", row.ID), zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "record_index_unavailable"})
		return
	}
	if exists {
		c.JSON(http.StatusOK, gin.H{"error": wire.ConvRecordErrExists, "state": state})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": row.ID, "state": state, "digest": digest})
}

func (a *App) saveNativeRecord(ctx context.Context, rs archiveRecordStore, row SessionArchive, rec wire.ConvRecord) (exists bool, state, digest string, err error) {
	existing, found, err := rs.ArchiveRecordState(ctx, row.ID)
	if err != nil {
		return false, "", "", err
	}
	if found && (existing.State == wire.ConvRecordStateReady || existing.State == wire.ConvRecordStateSuperseded) && existing.Source == wire.ConvRecordSourceNative {
		return true, existing.State, "", nil
	}
	digest, err = a.putSessionRecord(ctx, row, rec)
	if err != nil {
		return false, "", "", err
	}
	st := ArchiveRecordState{State: wire.ConvRecordStateReady, Source: rec.Source, Version: rec.Version, Items: len(rec.Items), At: time.Now().UTC(), Digest: digest}
	if err = rs.SetArchiveRecord(ctx, row, st); err != nil {
		return false, "", "", err
	}
	a.indexRecordText(ctx, row, rec)
	current, _, err := rs.ArchiveRecordState(ctx, row.ID)
	return false, current.State, digest, err
}

func readGzipBody(c *gin.Context, maxBody, maxRaw int64) ([]byte, error) {
	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
	gz, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, maxRaw))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("empty")
	}
	return raw, nil
}

func redactRecordText(rec *wire.ConvRecord) error {
	for i := range rec.Items {
		if err := redactConvItem(&rec.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

func redactConvItem(it *wire.ConvItem) error {
	raw, err := json.Marshal(it)
	if err != nil {
		return err
	}
	masked := redact.JSONLines(raw)
	if bytes.Equal(masked, raw) {
		return nil
	}
	var item wire.ConvItem
	if err := json.Unmarshal(masked, &item); err != nil {
		return err
	}
	if item.ID != it.ID || item.Seq != it.Seq || item.Ver != it.Ver || item.Kind != it.Kind || item.Turn != it.Turn {
		return errors.New("redaction changed conversation item identity")
	}
	*it = item
	return nil
}

// recordKeyOf 由归档的 jsonl 键推出记录键：同一代际、同一目录，只换扩展名。
func recordKeyOf(row SessionArchive) string {
	if row.KeyJSONL == "" {
		return archiveKey(archiveUserID(row.AccountID), row.MachineID, row.SessionID+"."+row.ID, archiveExtConvRecord)
	}
	base := row.KeyJSONL
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[:i+1] + strings.TrimSuffix(base[i+1:], "."+archiveExtJSONL)
	} else {
		base = strings.TrimSuffix(base, "."+archiveExtJSONL)
	}
	return base + "." + archiveExtConvRecord
}

// putSessionRecord 写记录对象，返回 gzip 前 JSON 的 sha256。记录只增不改：已存在同摘要的对象时不重写。
func (a *App) putSessionRecord(ctx context.Context, row SessionArchive, rec wire.ConvRecord) (string, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	digest := sha256Hex(raw)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	if err := a.archiveStore.Put(ctx, recordKeyOf(row), buf.Bytes(), "application/gzip"); err != nil {
		return "", err
	}
	return digest, nil
}

// loadSessionRecord 读一份记录对象。
func (a *App) loadSessionRecord(ctx context.Context, row SessionArchive) (wire.ConvRecord, error) {
	gz, err := a.archiveStore.Get(ctx, recordKeyOf(row))
	if err != nil || len(gz) == 0 {
		return wire.ConvRecord{}, errRecordNotFound
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return wire.ConvRecord{}, recordDecodeError{}
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, maxRecordRawBytes))
	if err != nil {
		return wire.ConvRecord{}, recordDecodeError{}
	}
	var rec wire.ConvRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return wire.ConvRecord{}, recordDecodeError{}
	}
	return rec, nil
}

// archiveRecordState 取一条归档行的记录状态；repo 不支持记录列时当作没有。
func (a *App) archiveRecordState(ctx context.Context, row SessionArchive) (ArchiveRecordState, bool) {
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return ArchiveRecordState{}, false
	}
	st, found, err := rs.ArchiveRecordState(ctx, row.ID)
	if err != nil || !found {
		return ArchiveRecordState{}, false
	}
	return st, true
}

// currentRecord 取某会话的当前记录与状态。ok=false 表示这条会话没有归档（或不在这个 owner 名下）。
func (a *App) currentRecord(ctx context.Context, accountID, sessionID string) (SessionArchive, ArchiveRecordState, bool) {
	rs, ok := a.archiveRepo.(archiveRecordStore)
	if !ok {
		return SessionArchive{}, ArchiveRecordState{}, false
	}
	row, st, found, err := rs.CurrentRecordArchive(ctx, accountID, sessionID)
	if err != nil {
		return SessionArchive{}, ArchiveRecordState{}, false
	}
	return row, st, found
}

// recordDenialFor 把记录状态翻成快照的否定码。
func recordDenialFor(st ArchiveRecordState, found bool) string {
	switch {
	case !found:
		return wire.ConvSnapshotDeniedRecordMissing
	case st.State == wire.ConvRecordStateReady:
		return ""
	case st.State == wire.ConvRecordStatePending || st.State == "":
		return wire.ConvSnapshotDeniedRecordPending
	default:
		return wire.ConvSnapshotDeniedRecordFailed
	}
}
