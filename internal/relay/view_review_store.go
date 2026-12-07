package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
	"github.com/lumenlanai/kite/relay/dbpolicy"
)

type reviewKey struct{ Owner, ID string }
type reviewRepository struct {
	views  AgentViewStore
	db     *sql.DB
	mu     sync.Mutex
	memory map[reviewKey]reviewRecord
	entity *cache.Entity[reviewKey, reviewRecord]
	shots  *cache.Entity[reviewKey, []reviewShot]
	images *cache.Entity[reviewKey, []reviewImage]
}

func newReviewStore(db *sql.DB, registry *cache.Registry) *reviewRepository {
	s := &reviewRepository{db: db, memory: map[reviewKey]reviewRecord{}}
	s.entity = cache.NewEntity(registry, cache.EntitySpec[reviewKey, reviewRecord]{Name: "view-reviews", Table: "view_reviews", Owner: func(k reviewKey) string { return k.Owner }, MaxEntries: 4096, TTL: time.Second, NegativeTTL: time.Second, Load: s.load})
	s.shots = cache.NewEntity(registry, cache.EntitySpec[reviewKey, []reviewShot]{Name: "view-review-shots", Table: "view_review_shots", Owner: func(k reviewKey) string { return k.Owner }, MaxEntries: 1, TTL: time.Second, NoStore: true, Load: s.loadShots})
	s.images = cache.NewEntity(registry, cache.EntitySpec[reviewKey, []reviewImage]{Name: "view-review-images", Table: "view_review_images", Owner: func(k reviewKey) string { return k.Owner }, MaxEntries: 1, TTL: time.Second, NoStore: true, Load: s.loadImages})
	return s
}

// Values crossing the repository boundary never alias mutable state.
func cloneReview(r reviewRecord) reviewRecord {
	b, _ := json.Marshal(r)
	var v reviewRecord
	_ = json.Unmarshal(b, &v)
	v.Shots = append([]reviewShot(nil), r.Shots...)
	for i := range v.Shots {
		v.Shots[i].Items = append([]int(nil), r.Shots[i].Items...)
	}
	return v
}
func (s *reviewRepository) get(ctx context.Context, owner, id string) (reviewRecord, bool, error) {
	v, ok, e := s.entity.Get(ctx, reviewKey{owner, id})
	return cloneReview(v), ok, e
}
func (s *reviewRepository) load(ctx context.Context, k reviewKey) (reviewRecord, bool, error) {
	if s.db != nil {
		return s.loadSQL(ctx, s.db, k, false)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.memory[k]
	return cloneReview(v), ok, nil
}
func (s *reviewRepository) create(ctx context.Context, r reviewRecord) error {
	k := reviewKey{r.Owner, r.ID}
	return s.write(ctx, k, func(ctx context.Context) error {
		if s.db != nil {
			return s.createSQL(ctx, r)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.memory[k]; !ok {
			s.memory[k] = cloneReview(r)
		}
		return nil
	})
}
func (s *reviewRepository) change(ctx context.Context, owner, id string, fn func(*reviewRecord) error) error {
	k := reviewKey{owner, id}
	return s.write(ctx, k, func(ctx context.Context) error {
		if s.db != nil {
			return s.changeSQL(ctx, k, fn)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		v, ok := s.memory[k]
		if !ok {
			return errors.New("review.not_found")
		}
		v = cloneReview(v)
		wasSubmitted := v.State == "submitted"
		if e := fn(&v); e != nil {
			return e
		}
		if !wasSubmitted && v.State == "submitted" {
			if views, ok := s.views.(*memAgentViewStore); ok {
				views.mu.Lock()
				defer views.mu.Unlock()
				av, found := views.rows[id]
				now := views.clock()
				if !found || av.Owner != owner || !now.Before(av.ExpiresAt) || (av.Status != decisionPending && av.Status != decisionAnswered) {
					return reviewErr("gone", 410)
				}
				if av.Status == decisionPending {
					av.Status = decisionAnswered
					av.ResolvedBy = decisionByUser
					av.ResolvedVia = v.SubmittedVia
					av.ResolvedAt = &now
					delete(views.pending, views.pendingIndexKey(av))
				}
			}
		}
		s.memory[k] = cloneReview(v)
		return nil
	})
}
func (s *reviewRepository) due(ctx context.Context, now time.Time) ([]reviewKey, error) {
	if s.db != nil {
		return s.dueSQL(dbpolicy.WithCacheFill(ctx, "view_reviews"), now)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []reviewKey{}
	for k, v := range s.memory {
		if (!v.terminal() && !v.ExpiresAt.IsZero() && !now.Before(v.ExpiresAt)) || (v.PurgeAfter != nil && !v.ImagesPurged && !now.Before(*v.PurgeAfter)) || (v.DeliveryNextAt != nil && !now.Before(*v.DeliveryNextAt)) {
			out = append(out, k)
		}
	}
	return out, nil
}

// Child rows share the aggregate write boundary. Only the parent retains values,
// so a fresh aggregate load cannot reuse child rows from an earlier revision.
func (s *reviewRepository) write(ctx context.Context, k reviewKey, fn func(context.Context) error) error {
	return s.entity.Write(ctx, k, func(ctx context.Context) error {
		return s.shots.Write(ctx, k, func(ctx context.Context) error {
			return s.images.Write(ctx, k, fn)
		})
	})
}
func (s *reviewRepository) loadShots(ctx context.Context, k reviewKey) ([]reviewShot, bool, error) {
	if s.db != nil {
		return s.loadShotsSQL(ctx, s.db, k)
	}
	r, ok, err := s.load(ctx, k)
	return r.Shots, ok, err
}
func (s *reviewRepository) loadImages(ctx context.Context, k reviewKey) ([]reviewImage, bool, error) {
	if s.db != nil {
		return s.loadImagesSQL(ctx, s.db, k)
	}
	r, ok, err := s.load(ctx, k)
	return r.Images, ok, err
}
