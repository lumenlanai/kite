package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

const fileDownloadCacheTTL = time.Hour
const fileXferSweepInterval = time.Minute

type fileXferObject struct {
	Ref             string
	Key             string
	Scope           string
	Digest          string
	Size            int64
	ExpiresAt       time.Time
	SessionOwner    string
	SessionID       string
	UploadExpiresAt time.Time
}

// The cleanup queue is durable in production; the content cache is dispensable.
// Rows exist before any upload URL leaves relay, so lost responses/restarts cannot
// orphan newly issued objects. Reusing a completed object never extends its age.
type fileXferObjectRepo interface {
	Save(context.Context, fileXferObject) error
	Get(context.Context, string) (fileXferObject, bool, error)
	Expired(context.Context, time.Time, int) ([]fileXferObject, error)
	ExpiredPage(context.Context, time.Time, time.Time, string, int) ([]fileXferObject, error)
	Delete(context.Context, string) error
	SessionPage(context.Context, string, string, string, int) ([]fileXferObject, error)
}

type memFileXferObjects struct {
	mu   sync.Mutex
	rows map[string]fileXferObject
}

func newMemFileXferObjects() *memFileXferObjects {
	return &memFileXferObjects{rows: make(map[string]fileXferObject)}
}
func (r *memFileXferObjects) Save(_ context.Context, e fileXferObject) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[e.Ref] = e
	return nil
}
func (r *memFileXferObjects) Get(_ context.Context, ref string) (fileXferObject, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.rows[ref]
	return e, ok, nil
}
func (r *memFileXferObjects) Expired(ctx context.Context, now time.Time, limit int) ([]fileXferObject, error) {
	return r.ExpiredPage(ctx, now, time.Time{}, "", limit)
}
func (r *memFileXferObjects) ExpiredPage(_ context.Context, now, after time.Time, ref string, limit int) ([]fileXferObject, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []fileXferObject
	for _, e := range r.rows {
		if !now.Before(e.ExpiresAt) && (e.ExpiresAt.After(after) || (e.ExpiresAt.Equal(after) && e.Ref > ref)) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ExpiresAt.Equal(out[j].ExpiresAt) {
			return out[i].Ref < out[j].Ref
		}
		return out[i].ExpiresAt.Before(out[j].ExpiresAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
func (r *memFileXferObjects) Delete(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, ref)
	return nil
}

// SessionPage pages by ref, including future retries; purge never consumes the row
// before OSS deletion and a still-valid PUT cannot escape a final cleanup pass.
func (r *memFileXferObjects) SessionPage(_ context.Context, owner, session, after string, limit int) ([]fileXferObject, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []fileXferObject
	for _, e := range r.rows {
		if e.SessionID == session && e.SessionOwner == owner && e.Ref > after {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func fileDownloadScope(actor, owner, machine string) string {
	sum := sha256.Sum256([]byte(actor + "\x00" + owner + "\x00" + machine))
	return hex.EncodeToString(sum[:])
}
func validFileDigest(digest string) bool {
	b, err := hex.DecodeString(digest)
	return err == nil && len(b) == sha256.Size
}

// 在线预览复用的两道时限。播放不像下载那样拿到地址就完事：一部片子可能要看、拖进度条几十分钟，
// 对象在看的中途被清掉，片子就断了。对象固定在完成后 fileDownloadCacheTTL 到期、复用不续期，所以
// daemon 只复用 filePreviewReuseTTL 以内传上去的对象；relay 再兜一道：交出去的旧对象至少还剩
// filePreviewMinRemaining。不变量 fileDownloadCacheTTL-filePreviewReuseTTL > filePreviewMinRemaining
// 保证诚实的 daemon 命中时这道闸不误拒（差出来的是报文往返余量），见 TestPreviewReuseWindowsInvariant。
const (
	filePreviewReuseTTL     = 30 * time.Minute
	filePreviewMinRemaining = 25 * time.Minute
)

// filePreviewScope 在线预览的复用范围：请求账号、机器归属、机器，外加对象头。与下载的范围分开签——
// 下载对象是附件、预览对象按类型内联，对象头跟着对象存下来，两边不能互相拿来用。
func filePreviewScope(actor, owner, machine, contentType string) string {
	sum := sha256.Sum256([]byte("preview\x00" + contentType + "\x00" + actor + "\x00" + owner + "\x00" + machine))
	return hex.EncodeToString(sum[:])
}

// verifyTrackedTransfer 核对 daemon 回报的旁路对象能不能交给这一次请求（下载与在线预览同一把尺）：
// 必须是这次请求的复用范围里登记过的、键名对得上、没有到期；记过摘要的，摘要与大小都要一致；
// 复用上次的对象（ref 不是这一趟预铸的）时，剩余寿命不能少于 minRemaining。首次完成时记下摘要与大小，
// 到期定为完成后 fileDownloadCacheTTL，之后复用不续期。
//
// 不通过回 code：file_transfer_expired（retry=true 表示库是好的，网页可强制重传一次）或 file_transfer_unavailable。
func (a *App) verifyTrackedTransfer(ctx context.Context, origin fileReqOrigin, scope, ref, digest string, size int64, minRemaining time.Duration) (hit bool, code string, retry bool) {
	e, ok, err := a.fileXferObjects.Get(ctx, ref)
	now := time.Now()
	if err != nil || !ok || e.Scope != scope || e.Key != fileXferKey(archiveUserID(origin.actor), ref) || !now.Before(e.ExpiresAt) ||
		(e.Digest != "" && (!validFileDigest(e.Digest) || e.Digest != digest || e.Size != size)) {
		return false, "file_transfer_expired", err == nil
	}
	hit = origin.transferRef != "" && ref != origin.transferRef
	if hit && e.ExpiresAt.Sub(now) < minRemaining {
		return false, "file_transfer_expired", true
	}
	if e.Digest == "" {
		e.Digest, e.Size, e.ExpiresAt = digest, size, now.Add(fileDownloadCacheTTL)
		if err := a.fileXferObjects.Save(ctx, e); err != nil {
			return false, "file_transfer_unavailable", false
		}
	}
	return hit, "", false
}

func (a *App) runFileXferSweeper(ctx context.Context) {
	a.startSBJob(ctx, "sb.file.expiry", nil)
}

type fileXferSweepCursor struct {
	mu     sync.Mutex
	expiry time.Time
	ref    string
}

func (a *App) sweepFileXferObjects(parent context.Context, now time.Time) int {
	a.fileXferSweep.mu.Lock()
	defer a.fileXferSweep.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()
	a.sweepATAttachments(ctx, now)
	rows, err := a.fileXferObjects.ExpiredPage(ctx, now, a.fileXferSweep.expiry, a.fileXferSweep.ref, 256)
	if err != nil {
		a.log.Warn("file transfer cleanup lookup failed", zap.Error(err))
		return 0
	}
	if len(rows) < 256 {
		a.fileXferSweep.expiry = time.Time{}
		a.fileXferSweep.ref = ""
	} else {
		a.fileXferSweep.expiry = rows[len(rows)-1].ExpiresAt
		a.fileXferSweep.ref = rows[len(rows)-1].Ref
	}
	n := 0
	for _, e := range rows {
		if ctx.Err() != nil {
			break
		}

		if e.SessionID != "" {
			if !validTrackedSessionFile(e) {
				a.log.Error("invalid session file cleanup key")
				continue
			}
			sess, exists := a.sessions.Get(e.SessionID)
			// An incomplete census is not proof that a missing session ended.
			issuedAt := e.UploadExpiresAt.Add(-cachePutURLTTL)
			if now.Before(issuedAt.Add(sessionFileHardLifetime)) && ((exists && sess.EndedAt == nil) || (!exists && (!a.sessions.HydrationReady() || now.Before(issuedAt.Add(sessionFileMaxAge))))) {
				continue
			}
		} else if !validFileXferObjectKey(e.Key, e.Ref) {
			a.log.Error("invalid file transfer cleanup key")
			continue
		}
		// Ordinary transfers also use ExpiresAt as their cache authorization deadline.
		// Wait out possible in-flight PUTs without extending that deadline or deleting
		// their retry registration while a late upload can still finish.
		if e.SessionID == "" && !e.UploadExpiresAt.IsZero() && now.Before(e.UploadExpiresAt.Add(wire.FileTransferTimeout)) {
			continue
		}
		if !a.deleteTrackedCacheObject(ctx, e, now) {
			continue
		}

		n++
	}
	if n > 0 {
		a.log.Info("expired file transfers deleted", zap.Int("count", n))
	}
	return n
}

func (a *App) deleteTrackedCacheObject(ctx context.Context, e fileXferObject, now time.Time) bool {
	if err := a.archiveStore.Delete(ctx, e.Key); err != nil {
		a.log.Warn("cache cleanup will retry", zap.Error(err))
		return false
	}
	// A PUT accepted just before URL expiry can run for the transfer budget.
	if e.SessionID != "" && now.Before(e.UploadExpiresAt.Add(wire.FileTransferTimeout)) {
		deadline := e.UploadExpiresAt.Add(wire.FileTransferTimeout)
		if e.ExpiresAt.Before(deadline) {
			e.ExpiresAt = deadline
			if err := a.fileXferObjects.Save(ctx, e); err != nil {
				a.log.Warn("cache final cleanup scheduling failed", zap.Error(err))
				return false
			}
		}
	} else if err := a.fileXferObjects.Delete(ctx, e.Ref); err != nil {
		a.log.Warn("cache cleanup completion will retry", zap.Error(err))
		return false
	}
	return true
}

func validFileXferObjectKey(key, ref string) bool { return archivestore.ValidFileTransferKey(key, ref) }

func (a *App) signTrackedFilePut(ctx context.Context, key, ref, scope, contentType string, cacheTagging bool, audience teamFileAudience) (string, error) {
	url, err := a.fileXferPutURL(ctx, key, contentType, audience, cacheTagging)
	if err != nil {
		return "", err
	}
	now := time.Now()
	e := fileXferObject{Ref: ref, Key: key, Scope: scope, ExpiresAt: now.Add(fileDownloadCacheTTL + fileReqTTL), UploadExpiresAt: now.Add(cachePutURLTTL)}
	if err := a.fileXferObjects.Save(ctx, e); err != nil {
		return "", err
	}
	return url, nil
}

// Completes an ordinary (non-cache) upload once. Unknown refs from an older
// release keep their legacy lifecycle; no new row is created from caller input.
func (a *App) completeFileTransfer(ctx context.Context, key, ref string) error {
	e, ok, err := a.fileXferObjects.Get(ctx, ref)
	if err != nil || !ok {
		return err
	}
	if e.Key != key || e.Digest != "" {
		return nil
	}
	e.Digest = "completed"
	e.ExpiresAt = time.Now().Add(fileDownloadCacheTTL)
	return a.fileXferObjects.Save(ctx, e)
}
