package relay

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"image"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	kitdigest "github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/lib/archivestore"
)

func reviewAPIError(c *gin.Context, e error) {
	var re *reviewError
	if errors.As(e, &re) {
		body := gin.H{"error": re.Code}
		for k, v := range re.Extra {
			body[k] = v
		}
		c.JSON(re.Status, body)
		return
	}
	if e != nil && strings.HasPrefix(e.Error(), "review.") {
		c.JSON(404, gin.H{"error": e.Error()})
		return
	}
	c.JSON(503, gin.H{"error": "review.store_unavailable"})
}
func (a *App) reviewAPI(c *gin.Context) (AgentView, reviewRecord, bool) {
	if !a.requireHumanAction(c, "scope_denied") {
		return AgentView{}, reviewRecord{}, false
	}
	if _, agent := c.Get("agentCredential"); agent {
		c.JSON(403, gin.H{"error": "scope_denied"})
		return AgentView{}, reviewRecord{}, false
	}
	owner, e := a.resolveWebActor(c)
	if e != nil {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return AgentView{}, reviewRecord{}, false
	}
	v, r, e := a.viewReviews.get(c.Request.Context(), owner, c.Param("id"))
	if e != nil {
		reviewAPIError(c, e)
		return v, r, false
	}
	return v, r, true
}
func (s *reviewService) doc(ctx context.Context, v AgentView, r reviewRecord, urls bool) (reviewDoc, error) {
	d := reviewDoc{DecisionID: v.ID, Title: v.Title, Note: v.Note, Agent: v.Agent, MachineLabel: s.app.machineLabelFor(v.MachineID), ExpiresAt: v.ExpiresAt, decisionViewReview: r.summary(v, s.now()), Items: r.Items, Shots: []reviewShot{}, Draft: r.Draft, Feedback: r.Feedback}
	until := s.now().Add(15 * time.Minute)
	for _, sh := range r.Shots {
		if sh.Round != r.Round {
			continue
		}
		if urls && sh.State == "ok" && !r.ImagesPurged {
			var e error
			sh.URL, e = reviewReadURL(ctx, s.app.archiveStore, sh.ObjectKey, until)
			if e != nil {
				return d, e
			}
			sh.ThumbURL, e = reviewReadURL(ctx, s.app.archiveStore, sh.ThumbKey, until)
			if e != nil {
				return d, e
			}
			sh.URLExpiresAt = &until
		}
		d.Shots = append(d.Shots, sh)
	}
	return d, nil
}
func (a *App) getViewReview(c *gin.Context) {
	v, r, ok := a.reviewAPI(c)
	if !ok {
		return
	}
	d, e := a.viewReviews.doc(c.Request.Context(), v, r, true)
	if e != nil {
		reviewAPIError(c, e)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, d)
}
func (a *App) putViewReviewDraft(c *gin.Context) {
	v, _, ok := a.reviewAPI(c)
	if !ok {
		return
	}
	var p struct {
		Round       int        `json:"round"`
		BaseVersion int64      `json:"baseVersion"`
		Body        reviewBody `json:"body"`
	}
	if decodeStrictJSONBody(c, 256<<10, &p) != nil {
		reviewAPIError(c, reviewErr("too_large", 413))
		return
	}
	d, e := a.viewReviews.saveDraft(c.Request.Context(), v, p.Round, p.BaseVersion, p.Body)
	if e != nil {
		reviewAPIError(c, e)
		return
	}
	c.JSON(200, gin.H{"version": d.Version, "updatedAt": d.UpdatedAt})
}
func (a *App) postViewReviewCapture(c *gin.Context) {
	v, _, ok := a.reviewAPI(c)
	if !ok {
		return
	}
	var p struct {
		Key     string `json:"idempotencyKey"`
		Force   bool   `json:"force"`
		Discard bool   `json:"discardMarks"`
	}
	if decodeStrictJSONBody(c, 4096, &p) != nil {
		reviewAPIError(c, reviewErr("invalid_arguments", 400))
		return
	}
	d, e := a.viewReviews.capture(c.Request.Context(), v, p.Key, p.Force, p.Discard)
	if e != nil {
		reviewAPIError(c, e)
		return
	}
	c.JSON(200, d)
}
func (a *App) postViewReviewSubmit(c *gin.Context) {
	v, _, ok := a.reviewAPI(c)
	if !ok {
		return
	}
	var p struct {
		Key     string               `json:"idempotencyKey"`
		Round   int                  `json:"round"`
		Comment string               `json:"comment"`
		Items   []reviewItemFeedback `json:"items"`
	}
	if decodeStrictJSONBody(c, 256<<10, &p) != nil {
		reviewAPIError(c, reviewErr("too_large", 413))
		return
	}
	via := "web"
	if delegatedTicket(c) {
		via = "app"
	}
	if e := a.viewReviews.submit(c.Request.Context(), v, p.Key, p.Round, reviewBody{Comment: p.Comment, Items: p.Items}, via); e != nil {
		reviewAPIError(c, e)
		return
	}
	a.getViewReview(c)
}

type reviewUploadInput struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mime   string `json:"mime"`
}
type reviewUpload struct {
	Ref         string    `json:"ref"`
	PutURL      string    `json:"putUrl"`
	ContentType string    `json:"contentType"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

func (a *App) postViewReviewUploads(c *gin.Context) {
	v, _, ok := a.reviewAPI(c)
	if !ok {
		return
	}
	var p struct {
		Images []reviewUploadInput `json:"images"`
	}
	if decodeStrictJSONBody(c, 16<<10, &p) != nil {
		reviewAPIError(c, reviewErr("too_large", 413))
		return
	}
	out, e := a.viewReviews.mintUploads(c.Request.Context(), v, p.Images)
	if e != nil {
		reviewAPIError(c, e)
		return
	}
	c.JSON(200, gin.H{"uploads": out})
}
func (s *reviewService) mintUploads(ctx context.Context, v AgentView, inputs []reviewUploadInput) ([]reviewUpload, error) {
	if len(inputs) == 0 || len(inputs) > 16 {
		return nil, reviewErr("too_large", 413)
	}
	out := []reviewUpload{}
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if e := s.live(v, r); e != nil {
			return e
		}
		if r.terminal() {
			return reviewErr("gone", 410)
		}
		for _, in := range inputs {
			digest, e := hex.DecodeString(in.SHA256)
			if e != nil || len(digest) != 32 || strings.ToLower(in.SHA256) != in.SHA256 || in.Size <= 0 || in.Size > 4<<20 || (in.Mime != "image/png" && in.Mime != "image/jpeg") {
				return reviewErr("too_large", 413)
			}
			var im *reviewImage
			for i := range r.Images {
				if r.Images[i].SHA256 == in.SHA256 {
					im = &r.Images[i]
					break
				}
			}
			if im == nil {
				if len(r.Images) >= 16 {
					return reviewErr("too_large", 413)
				}
				id, e := ids.Random("ri_")
				if e != nil {
					return e
				}
				id = id[:35]
				ext := "png"
				if in.Mime == "image/jpeg" {
					ext = "jpg"
				}
				r.Images = append(r.Images, reviewImage{ID: id, SHA256: in.SHA256, Bytes: in.Size, Mime: in.Mime, ObjectKey: archivestore.UserKey(archiveUserID(v.Owner), "view-shots", v.ID, "review", id+"."+ext), State: "minted", CreatedAt: s.now()})
				im = &r.Images[len(r.Images)-1]
			}
			if im.Bytes != in.Size || im.Mime != in.Mime {
				return reviewErr("too_large", 413)
			}
			im.ExpiresAt = s.now().Add(10 * time.Minute)
			signed, e := reviewWriteURL(ctx, s.app.archiveStore, strings.Replace(im.ObjectKey, "/review/attached-", "/review/", 1), im.Mime, im.ExpiresAt)
			if e != nil {
				return e
			}
			out = append(out, reviewUpload{Ref: im.ID, PutURL: signed, ContentType: im.Mime, ExpiresAt: im.ExpiresAt})
		}
		return nil
	})
	return out, e
}
func (s *reviewService) verifyUpload(ctx context.Context, im *reviewImage, an reviewAnnotated, r reviewRecord) error {
	b, e := s.app.archiveStore.Get(ctx, im.ObjectKey)
	if e != nil || int64(len(b)) != im.Bytes || kitdigest.Bytes(b) != im.SHA256 {
		return reviewErr("upload_missing", 422)
	}
	cfg, format, e := image.DecodeConfig(bytes.NewReader(b))
	if e != nil || !((format == "png" && im.Mime == "image/png") || (format == "jpeg" && im.Mime == "image/jpeg")) {
		return reviewErr("upload_missing", 422)
	}
	for _, sh := range r.Shots {
		if sh.ID == an.ShotID && sh.Round == r.Round && sh.State == "ok" && cfg.Width == sh.Width && cfg.Height == sh.Height {
			if im.State != "attached" {
				newKey := strings.Replace(im.ObjectKey, "/review/", "/review/attached-", 1)
				if e := s.app.archiveStore.Put(ctx, newKey, b, im.Mime); e != nil {
					return reviewErr("upload_missing", 422)
				}
				im.ObjectKey = newKey
			}
			return nil
		}
	}
	return reviewErr("upload_missing", 422)
}

// Review links have their own TTL; changing the shared archive signer would widen unrelated capabilities.
func reviewReadURL(ctx context.Context, store archiveStore, key string, until time.Time) (string, error) {
	if reader, ok := store.(ext.ReviewURLSigner); ok {
		return reader.ReviewReadURL(ctx, key, until)
	}
	if s, ok := store.(interface {
		SignReviewRead(string, time.Time) (string, error)
	}); ok {
		return s.SignReviewRead(key, until)
	}
	return store.URL(ctx, key)
}
func reviewWriteURL(ctx context.Context, store archiveStore, key, ct string, until time.Time) (string, error) {
	if writer, ok := store.(ext.ReviewURLSigner); ok {
		return writer.ReviewWriteURL(ctx, key, ct, until)
	}
	if s, ok := store.(interface {
		SignReviewWrite(string, string, time.Time) (string, error)
	}); ok {
		return s.SignReviewWrite(key, ct, until)
	}
	return store.SignPut(ctx, key, ct, false)
}
