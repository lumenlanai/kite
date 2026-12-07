package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lumenlanai/kite/relay/dbpolicy"
	"github.com/lumenlanai/kite/wire"
)

type reviewSQLReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// The spec envelope freezes item/path associations; image bytes and signed URLs never enter it.
type reviewSpecEnvelope struct {
	ExpiresAt   time.Time
	TargetTasks map[string]string
	Spec        *wire.ReviewShotsSpec
	Items       []reviewItem
}

const reviewColumns = `view_id,owner,state,round,shown_revision,spec_json,planned,attempt_round,attempt_state,attempt_code,attempt_done,attempt_started_at,capture_idem,update_offered,captured_at,notified_at,draft_json,draft_version,feedback_json,verdict,submit_idem,submitted_at,submitted_via,delivery_attempts,delivery_next_at,undeliverable,purge_after,images_purged,created_at,updated_at`

func (s *reviewRepository) loadSQL(ctx context.Context, q reviewSQLReader, k reviewKey, lock bool) (reviewRecord, bool, error) {
	var r reviewRecord
	var spec, draft, feedback []byte
	var ar, done int
	var as, ac string
	var started *time.Time
	var idem sql.NullString
	query := `SELECT ` + reviewColumns + ` FROM view_reviews WHERE owner=? AND view_id=?`
	if lock {
		query += ` FOR UPDATE`
	}
	e := q.QueryRowContext(ctx, query, k.Owner, k.ID).Scan(&r.ID, &r.Owner, &r.State, &r.Round, &r.ShownRevision, &spec, &r.Planned, &ar, &as, &ac, &done, &started, &r.CaptureIdem, &r.UpdateOffered, &r.CapturedAt, &r.NotifiedAt, &draft, &r.DraftVersion, &feedback, &r.Verdict, &idem, &r.SubmittedAt, &r.SubmittedVia, &r.DeliveryAttempts, &r.DeliveryNextAt, &r.Undeliverable, &r.PurgeAfter, &r.ImagesPurged, &r.CreatedAt, &r.UpdatedAt)
	if errors.Is(e, sql.ErrNoRows) {
		return r, false, nil
	}
	if e != nil {
		return r, false, e
	}
	var env reviewSpecEnvelope
	if e = json.Unmarshal(spec, &env); e != nil {
		return r, false, e
	}
	r.Spec, r.Items = env.Spec, env.Items
	r.ExpiresAt, r.TargetTasks = env.ExpiresAt, env.TargetTasks
	if len(draft) > 0 {
		if e = json.Unmarshal(draft, &r.Draft); e != nil {
			return r, false, e
		}
	}
	if len(feedback) > 0 {
		if e = json.Unmarshal(feedback, &r.Feedback); e != nil {
			return r, false, e
		}
	}
	r.SubmitIdem = idem.String
	if started != nil {
		r.Attempt = &reviewAttempt{Round: ar, State: as, Code: ac, Done: done, Planned: r.Planned, StartedAt: *started}
	}
	if lock {
		r.Shots, _, e = s.loadShotsSQL(ctx, q, k)
	} else {
		r.Shots, _, e = s.shots.Get(ctx, k)
	}
	if e != nil {
		return r, false, e
	}
	if lock {
		r.Images, _, e = s.loadImagesSQL(ctx, q, k)
	} else {
		r.Images, _, e = s.images.Get(ctx, k)
	}
	return r, e == nil, e
}
func (s *reviewRepository) loadShotsSQL(ctx context.Context, q reviewSQLReader, k reviewKey) ([]reviewShot, bool, error) {
	var shots []reviewShot
	rows, e := q.QueryContext(dbpolicy.WithCacheFill(ctx, "view_review_shots"), `SELECT id,round,items_json,path,viewport,state,code,http_status,redirected_to,width,height,dpr,css_width,truncated,object_key,thumb_key,mime,size_bytes,sha256,captured_at FROM view_review_shots WHERE owner=? AND view_id=? ORDER BY round,id`, k.Owner, k.ID)
	if e != nil {
		return nil, false, e
	}
	for rows.Next() {
		var sh reviewShot
		var items []byte
		e = rows.Scan(&sh.ID, &sh.Round, &items, &sh.Path, &sh.Viewport, &sh.State, &sh.Code, &sh.HTTPStatus, &sh.RedirectedTo, &sh.Width, &sh.Height, &sh.DPR, &sh.CSSWidth, &sh.Truncated, &sh.ObjectKey, &sh.ThumbKey, &sh.Mime, &sh.Bytes, &sh.SHA256, &sh.CapturedAt)
		if e == nil {
			e = json.Unmarshal(items, &sh.Items)
		}
		if e != nil {
			_ = rows.Close()
			return nil, false, e
		}
		shots = append(shots, sh)
	}
	e = rows.Err()
	_ = rows.Close()
	if e != nil {
		return nil, false, e
	}
	return shots, e == nil, e
}
func (s *reviewRepository) loadImagesSQL(ctx context.Context, q reviewSQLReader, k reviewKey) ([]reviewImage, bool, error) {
	var images []reviewImage
	rows, e := q.QueryContext(dbpolicy.WithCacheFill(ctx, "view_review_images"), `SELECT id,sha256,size_bytes,mime,object_key,state,upload_expires_at,created_at FROM view_review_images WHERE owner=? AND view_id=?`, k.Owner, k.ID)
	if e != nil {
		return nil, false, e
	}
	defer rows.Close()
	for rows.Next() {
		var im reviewImage
		if e = rows.Scan(&im.ID, &im.SHA256, &im.Bytes, &im.Mime, &im.ObjectKey, &im.State, &im.ExpiresAt, &im.CreatedAt); e != nil {
			return nil, false, e
		}
		images = append(images, im)
	}
	return images, true, rows.Err()
}
func (s *reviewRepository) createSQL(ctx context.Context, r reviewRecord) error {
	raw, e := json.Marshal(reviewSpecEnvelope{Spec: r.Spec, Items: r.Items, ExpiresAt: r.ExpiresAt, TargetTasks: r.TargetTasks})
	if e != nil {
		return e
	}
	_, e = s.db.ExecContext(ctx, `INSERT INTO view_reviews(view_id,owner,state,spec_json,item_count,planned,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE view_id=view_id`, r.ID, r.Owner, r.State, raw, len(r.Items), r.Planned, r.CreatedAt, r.UpdatedAt)
	return e
}
func (s *reviewRepository) changeSQL(ctx context.Context, k reviewKey, fn func(*reviewRecord) error) error {
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer func() { _ = tx.Rollback() }()
	r, ok, e := s.loadSQL(ctx, tx, k, true)
	if e != nil {
		return e
	}
	if !ok {
		return errors.New("review.not_found")
	}
	wasSubmitted := r.State == "submitted"
	if e = fn(&r); e != nil {
		return e
	}
	if !wasSubmitted && r.State == "submitted" {
		var status string
		var expired bool
		vc := dbpolicy.WithCrossCut(ctx, "view_review_store_mysql.go", dbpolicy.CrossRead)
		if e = tx.QueryRowContext(vc, `SELECT status,expires_at<=UTC_TIMESTAMP(6) FROM agent_view_requests WHERE owner=? AND id=? FOR UPDATE`, r.Owner, r.ID).Scan(&status, &expired); e != nil {
			return e
		}
		if expired || (status != "pending" && status != "answered") {
			return reviewErr("gone", 410)
		}
		if status == "pending" {
			if _, e = tx.ExecContext(ctx, `UPDATE agent_view_requests SET status='answered',resolved_by='user',resolved_via=?,resolved_at=UTC_TIMESTAMP(6),open_attempt=NULL,open_attempt_until=NULL WHERE owner=? AND id=? AND status='pending'`, r.SubmittedVia, r.Owner, r.ID); e != nil {
				return e
			}
		}
	}
	spec, e := json.Marshal(reviewSpecEnvelope{Spec: r.Spec, Items: r.Items, ExpiresAt: r.ExpiresAt, TargetTasks: r.TargetTasks})
	if e != nil {
		return e
	}
	var draft, feedback any
	if r.Draft != nil {
		b, err := json.Marshal(r.Draft)
		if err != nil {
			return err
		}
		draft = b
	}
	if r.Feedback != nil {
		b, err := json.Marshal(r.Feedback)
		if err != nil {
			return err
		}
		feedback = b
	}
	var ar, ad int
	var as, ac string
	var at *time.Time
	if r.Attempt != nil {
		ar, ad, as, ac, at = r.Attempt.Round, r.Attempt.Done, r.Attempt.State, r.Attempt.Code, &r.Attempt.StartedAt
	}
	var idem any
	if r.SubmitIdem != "" {
		idem = r.SubmitIdem
	}
	_, e = tx.ExecContext(ctx, `UPDATE view_reviews SET state=?,round=?,shown_revision=?,spec_json=?,item_count=?,planned=?,attempt_round=?,attempt_state=?,attempt_code=?,attempt_done=?,attempt_started_at=?,capture_idem=?,update_offered=?,captured_at=?,notified_at=?,draft_json=?,draft_version=?,draft_updated_at=?,feedback_json=?,verdict=?,submit_idem=?,submitted_at=?,submitted_via=?,delivery_attempts=?,delivery_next_at=?,undeliverable=?,purge_after=?,images_purged=?,updated_at=? WHERE owner=? AND view_id=?`, r.State, r.Round, r.ShownRevision, spec, len(r.Items), r.Planned, ar, as, ac, ad, at, r.CaptureIdem, r.UpdateOffered, r.CapturedAt, r.NotifiedAt, draft, r.DraftVersion, reviewDraftTime(r.Draft), feedback, r.Verdict, idem, r.SubmittedAt, r.SubmittedVia, r.DeliveryAttempts, r.DeliveryNextAt, r.Undeliverable, r.PurgeAfter, r.ImagesPurged, r.UpdatedAt, k.Owner, k.ID)
	if e != nil {
		return e
	}
	for _, sh := range r.Shots {
		items, _ := json.Marshal(sh.Items)
		_, e = tx.ExecContext(ctx, `INSERT INTO view_review_shots(id,view_id,owner,round,items_json,path,viewport,state,code,http_status,redirected_to,width,height,dpr,css_width,truncated,object_key,thumb_key,mime,size_bytes,sha256,captured_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE object_key=VALUES(object_key),thumb_key=VALUES(thumb_key)`, sh.ID, r.ID, r.Owner, sh.Round, items, sh.Path, sh.Viewport, sh.State, sh.Code, sh.HTTPStatus, sh.RedirectedTo, sh.Width, sh.Height, sh.DPR, sh.CSSWidth, sh.Truncated, sh.ObjectKey, sh.ThumbKey, sh.Mime, sh.Bytes, sh.SHA256, sh.CapturedAt)
		if e != nil {
			return e
		}
	}
	for _, im := range r.Images {
		_, e = tx.ExecContext(ctx, `INSERT INTO view_review_images(id,view_id,owner,sha256,size_bytes,mime,object_key,state,upload_expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE state=VALUES(state),object_key=VALUES(object_key),upload_expires_at=VALUES(upload_expires_at)`, im.ID, r.ID, r.Owner, im.SHA256, im.Bytes, im.Mime, im.ObjectKey, im.State, im.ExpiresAt, im.CreatedAt)
		if e != nil {
			return e
		}
	}
	return tx.Commit()
}
func reviewDraftTime(d *reviewDraft) *time.Time {
	if d == nil {
		return nil
	}
	return &d.UpdatedAt
}
func (s *reviewRepository) dueSQL(ctx context.Context, now time.Time) ([]reviewKey, error) {
	// Both tables belong to SA. The caller supplies the cache-fill scope for view_reviews.
	rows, e := s.db.QueryContext(ctx, `SELECT owner,view_id FROM view_reviews WHERE (images_purged=0 AND purge_after<=?) OR delivery_next_at<=? OR (state NOT IN ('submitted','closed') AND view_id IN (SELECT id FROM agent_view_requests WHERE expires_at<=?)) LIMIT 200`, now, now, now)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []reviewKey{}
	for rows.Next() {
		var k reviewKey
		if e = rows.Scan(&k.Owner, &k.ID); e != nil {
			return nil, e
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
