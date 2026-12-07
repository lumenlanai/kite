package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

type reviewError struct {
	Code   string
	Status int
	Extra  map[string]any
}

func (e *reviewError) Error() string { return e.Code }
func reviewErr(code string, status int, extra ...map[string]any) error {
	e := &reviewError{Code: "review." + code, Status: status}
	if len(extra) > 0 {
		e.Extra = extra[0]
	}
	return e
}

type reviewService struct {
	app    *App
	store  *reviewRepository
	now    func() time.Time
	proxy  *captureProxy
	shot   *shotClient
	queued chan struct{}
	worker chan struct{}
	owners sync.Map
}

func newReviewService(a *App, store *reviewRepository) *reviewService {
	s := &reviewService{app: a, store: store, now: func() time.Time { return time.Now().UTC() }, queued: make(chan struct{}, 20), worker: make(chan struct{}, 1)}
	s.proxy = &captureProxy{streams: a.tunnelStreams}
	s.shot = &shotClient{url: a.cfg.ShotURL, proxy: s.proxy, proxyAddress: a.cfg.ShotProxyListen, store: a.archiveStore}
	return s
}
func reviewItems(v AgentView) []reviewItem {
	out := []reviewItem{}
	if v.ReviewFocus != nil {
		for i, it := range v.ReviewFocus.Items {
			path := it.Path
			if path == "" {
				path = v.Path
			}
			if path == "" {
				path = "/"
			}
			out = append(out, reviewItem{Index: i, Text: it.Text, Path: path})
		}
	}
	if len(out) == 0 {
		text := v.Note
		if text == "" {
			text = v.Title
		}
		path := v.Path
		if path == "" {
			path = "/"
		}
		out = append(out, reviewItem{Text: text, Path: path})
	}
	return out
}
func reviewPlanned(items []reviewItem, spec *wire.ReviewShotsSpec) int {
	paths := map[string]bool{}
	for _, it := range items {
		paths[it.Path] = true
	}
	if spec == nil {
		return 0
	}
	return len(paths) * len(spec.Viewports)
}
func (s *reviewService) onAsk(ctx context.Context, v AgentView, spec *wire.ReviewShotsSpec) (*wire.ReviewShotsAccepted, error) {
	if spec == nil {
		return nil, nil
	}
	items := reviewItems(v)
	out := &wire.ReviewShotsAccepted{State: "unsupported", Items: len(items), Planned: reviewPlanned(items, spec)}
	if v.DelegateTaskID != "" {
		out.Code = "delegate_task"
		return out, nil
	}
	if s.app.cfg.ShotURL == "" || s.app.cfg.ShotProxyListen == "" {
		out.Code = "capture_unavailable"
		return out, nil
	}
	now := s.now()
	r := reviewRecord{ID: v.ID, Owner: v.Owner, State: "waiting", ExpiresAt: v.ExpiresAt, Items: items, Spec: spec, Planned: out.Planned, CreatedAt: now, UpdatedAt: now}
	if e := s.store.create(ctx, r); e != nil {
		return nil, e
	}
	notifyOnce := false
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if r.terminal() {
			return reviewErr("gone", 410)
		}
		if r.TargetTasks == nil {
			r.TargetTasks = map[string]string{}
		}
		for _, p := range v.Participants {
			if sess, ok := s.app.sessions.Get(p.SessionID); ok && sess.TaskID != "" {
				r.TargetTasks[p.SessionID] = sess.TaskID
			}
		}
		r.Spec = spec
		if r.CapturedAt == nil {
			r.Items = items
			r.Planned = out.Planned
		}
		out.State = "awaiting_open"
		if r.Draft != nil {
			r.UpdateOffered = true
			out.State = "pending_update"
		}
		if r.NotifiedAt == nil {
			r.NotifiedAt = &now
			notifyOnce = true
		}
		r.UpdatedAt = now
		return nil
	})
	if e == nil && notifyOnce {
		s.notifyRequested(v)
	}
	return out, e
}
func (s *reviewService) notifyRequested(v AgentView) {
	a := s.app
	s.event(v, sessiontools.EventDecisionRequested, map[string]any{"status": "pending", "question": v.Title}, "review-request:"+v.ID)
	if a.notifyEnabled() && !isDevEscapeActor(v.Owner) {
		_, _, e := a.notify.Emit(context.Background(), notify.EmitInput{AccountID: v.Owner, Type: notify.TypeDecisionRequested, Category: notify.CategorySession, Title: v.Agent + agenttext.T(agenttext.ZH, "review.view_review.1", nil), Body: v.Title, Payload: jsonx.Must(map[string]string{"decisionId": v.ID, "sessionId": v.SessionID}), DedupeKey: "review-request:" + v.ID})
		if e != nil {
			a.log.Warn("review notification unavailable")
		}
	}
	if a.pushNotifier != nil && !isDevEscapeActor(v.Owner) {
		target := notify.Target{Kind: "decision", DecisionID: v.ID}
		a.pushNotifier.Dispatch(pushEvent{UserID: v.Owner, Product: "kite", NotifType: notify.TypeDecisionRequested, Title: attentionAgentLabel(v.Agent) + agenttext.T(agenttext.ZH, "review.view_review.1", nil), Body: v.Title, Target: wire.NotificationTarget(target), Deeplink: target.AppRoute(), DedupeKey: "review-request:" + v.ID, ThreadID: v.ID, BadgeDelta: 1, TS: s.now().Unix()})
	}

}
func (s *reviewService) event(v AgentView, kind string, detail map[string]any, key string) {
	var sess *Session
	if x, ok := s.app.sessions.Get(v.SessionID); ok {
		sess = &x
	}
	s.app.emitLoopEvent(v.Owner, kind, sess, v.ID, v.AskerCredential, detail, key)
}
func (s *reviewService) get(ctx context.Context, owner, id string) (AgentView, reviewRecord, error) {
	v, ok, e := s.app.views.Get(ctx, owner, id)
	if e != nil {
		return v, reviewRecord{}, reviewErr("store_unavailable", 503)
	}
	if !ok {
		return v, reviewRecord{}, reviewErr("not_found", 404)
	}
	r, ok, e := s.store.get(ctx, owner, id)
	if e != nil {
		return v, r, reviewErr("store_unavailable", 503)
	}
	if !ok {
		return v, r, reviewErr("not_found", 404)
	}
	return v, r, nil
}
func (s *reviewService) live(v AgentView, r *reviewRecord) error {
	if r.State == "closed" || v.EffectiveStatus() == decisionExpired || v.EffectiveStatus() == decisionWithdrawn || !s.now().Before(v.ExpiresAt) {
		reason := "withdrawn"
		if !s.now().Before(v.ExpiresAt) || v.EffectiveStatus() == decisionExpired {
			reason = "expired"
		}
		return reviewErr("gone", 410, map[string]any{"reason": reason})
	}
	return nil
}
func (s *reviewService) capture(ctx context.Context, v AgentView, key string, force, discard bool) (decisionViewReview, error) {
	if !kitids.ValidIdemKey(key) || len(key) > 64 {
		return decisionViewReview{}, reviewErr("invalid_arguments", 400)
	}
	var work reviewRecord
	launch := false
	emitBlocked := false
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if e := s.live(v, r); e != nil {
			return e
		}
		if r.State == "submitted" {
			return reviewErr("already_submitted", 409, map[string]any{"feedback": r.Feedback})
		}
		now := s.now()
		if r.Attempt != nil && r.Attempt.State == "capturing" && now.Sub(r.Attempt.StartedAt) > 130*time.Second {
			r.Attempt.State = "failed"
			r.Attempt.Code = "capture_unavailable"
			if r.CapturedAt == nil {
				r.State = "failed"
			}
			r.CaptureIdem = ""
		}
		if r.CaptureIdem == key || (r.Attempt != nil && r.Attempt.State == "capturing") {
			work = *r
			return nil
		}
		if !force && r.CapturedAt != nil {
			if r.stale(v, now) == "" {
				work = *r
				return nil
			}
			if r.Draft != nil {
				if r.stale(v, now) == "page_updated" {
					r.UpdateOffered = true
				}
				work = *r
				return nil
			}
		}
		if r.Attempt != nil && now.Sub(r.Attempt.StartedAt) < 30*time.Second {
			if force {
				return reviewErr("recapture_too_soon", 429, map[string]any{"retryAfter": int((30*time.Second - now.Sub(r.Attempt.StartedAt)).Seconds()) + 1})
			}
			if r.Attempt.State == "failed" || r.Attempt.State == "blocked" {
				work = *r
				return nil
			}
		}
		if force && r.Draft != nil && !discard {
			for _, it := range r.Draft.Body.Items {
				if len(it.Marks) > 0 {
					return reviewErr("marks_present", 409)
				}
			}
		}
		code := ""
		if !s.app.hub.DaemonOnline(v.MachineID) {
			code = "machine_offline"
		} else if !s.app.hub.DaemonSupportsDebugTunnel(v.MachineID) {
			code = "machine_upgrade_required"
		} else if _, ok := portAllowedForTunnel(v.Port, s.app.cfg.TunnelBlockedPorts); !ok {
			code = "port_blocked"
		} else if allowed, c, _ := s.app.evaluateGate(ext.GateTunnelOpen, v.Owner, ""); !allowed {
			code = c
		}
		if s.app.cfg.ShotURL == "" || s.app.cfg.ShotProxyListen == "" {
			code = "capture_unavailable"
		}
		if code != "" {
			emitBlocked = r.Attempt == nil || r.Attempt.State != "blocked" || r.Attempt.Code != code
			r.CaptureIdem = key
			r.Attempt = &reviewAttempt{Round: r.Round, State: "blocked", Code: code, Planned: r.Planned, StartedAt: now}
			if r.CapturedAt == nil {
				r.State = "failed"
			}
			work = *r
			return nil
		}
		busyReply := func() {
			emitBlocked = r.Attempt == nil || r.Attempt.State != "blocked" || r.Attempt.Code != "capture_busy"
			r.Attempt = &reviewAttempt{Round: r.Round, State: "blocked", Code: "capture_busy", Planned: r.Planned, StartedAt: now}
			if r.CapturedAt == nil {
				r.State = "failed"
			}
			work = *r
		}
		if _, busy := s.owners.LoadOrStore(v.Owner, true); busy {
			busyReply()
			return nil
		}
		select {
		case s.queued <- struct{}{}:
		default:
			s.owners.Delete(v.Owner)
			busyReply()
			return nil
		}
		next := r.Round + 1
		if r.Attempt != nil && r.Attempt.Round >= next {
			next = r.Attempt.Round + 1
		}
		r.CaptureIdem = key
		r.Planned = reviewPlanned(reviewItems(v), r.Spec)
		r.Attempt = &reviewAttempt{Round: next, State: "capturing", Planned: r.Planned, StartedAt: now}
		if r.CapturedAt == nil {
			r.State = "capturing"
		}
		r.UpdatedAt = now
		work = cloneReview(*r)
		work.Items = reviewItems(v)
		work.Planned = r.Attempt.Planned
		launch = true
		return nil
	})
	if e != nil {
		if launch {
			<-s.queued
			s.owners.Delete(v.Owner)
		}
		return decisionViewReview{}, e
	}
	s.app.broadcastView(v.Owner, v)
	if emitBlocked {
		s.event(v, sessiontools.EventReviewShots, map[string]any{"decisionId": v.ID, "round": work.Round, "state": "blocked", "code": work.Attempt.Code}, fmt.Sprintf("review-blocked:%s:%d:%s", v.ID, work.Round, work.Attempt.Code))
	}
	if launch {
		go func() {
			defer func() { <-s.queued; s.owners.Delete(v.Owner) }()
			s.worker <- struct{}{}
			defer func() { <-s.worker }()
			shots, code := s.shot.render(context.Background(), v, work)
			s.finishRound(v, work, shots, code, force)
		}()
	}
	return work.summary(v, s.now()), nil
}
func (s *reviewService) finishRound(v AgentView, work reviewRecord, shots []reviewShot, code string, force bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	state := "failed"
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if r.terminal() || r.Attempt == nil || r.Attempt.Round != work.Attempt.Round {
			return reviewErr("gone", 410)
		}
		n := 0
		for _, sh := range shots {
			if sh.State == "ok" {
				n++
			}
		}
		r.Shots = append(r.Shots, shots...)
		r.Attempt.Done = len(shots)
		r.Attempt.Code = code
		r.Attempt.State = "failed"
		if n > 0 {
			r.Attempt.State = "done"
			if r.Draft == nil || (force && r.DraftVersion == work.DraftVersion) {
				r.Round = work.Attempt.Round
				r.Items = work.Items
				r.Planned = work.Planned
				r.ShownRevision = v.Revision
				now := s.now()
				r.CapturedAt = &now
				r.State = "ready"
				if n < work.Planned {
					r.State = "partial"
				}
				state = r.State
				r.UpdateOffered = false
				if force && r.Draft != nil {
					for i := range r.Draft.Body.Items {
						r.Draft.Body.Items[i].Marks = nil
						r.Draft.Body.Items[i].Annotated = nil
					}
					r.Draft.Round = r.Round
					r.Draft.Version++
					r.DraftVersion = r.Draft.Version
				}
			} else {
				r.UpdateOffered = true
				state = "ready"
			}
		} else if r.CapturedAt == nil {
			r.State = "failed"
		}
		r.UpdatedAt = s.now()
		return nil
	})
	if e != nil {
		for _, sh := range shots {
			if cleanupErr := s.deleteShot(ctx, sh); cleanupErr != nil {
				s.app.log.Warn("review cleanup failed", zap.Error(cleanupErr))
			}
		}
		return
	}
	if fresh, ok, e := s.app.views.Get(ctx, v.Owner, v.ID); e == nil && ok {
		v = fresh
	}
	s.app.broadcastView(v.Owner, v)
	s.event(v, sessiontools.EventReviewShots, map[string]any{"decisionId": v.ID, "round": work.Attempt.Round, "state": state, "code": code}, fmt.Sprintf("review-shots:%s:%d", v.ID, work.Attempt.Round))
}
func (s *reviewService) saveDraft(ctx context.Context, v AgentView, round int, base int64, body reviewBody) (*reviewDraft, error) {
	var out *reviewDraft
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if e := s.live(v, r); e != nil {
			return e
		}
		if r.terminal() {
			return reviewErr("gone", 410)
		}
		if r.Round == 0 {
			return reviewErr("capturing", 409)
		}
		if r.Round != round {
			return reviewErr("round_stale", 409, map[string]any{"round": r.Round})
		}
		if base != r.DraftVersion {
			return reviewErr("draft_conflict", 409, map[string]any{"draft": r.Draft})
		}
		if e := validateReviewBody(*r, body, false); e != nil {
			return e
		}
		r.DraftVersion++
		r.Draft = &reviewDraft{Version: r.DraftVersion, Round: round, UpdatedAt: s.now(), Body: body}
		out = r.Draft
		return nil
	})
	if e == nil {
		s.app.broadcastView(v.Owner, v)
	}
	return out, e
}
func (s *reviewService) submit(ctx context.Context, v AgentView, key string, round int, body reviewBody, via string) error {
	if !kitids.ValidIdemKey(key) || len(key) > 64 {
		return reviewErr("invalid_arguments", 400)
	}
	changed := false
	e := s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if r.State == "submitted" {
			if r.SubmitIdem == key {
				return nil
			}
			return reviewErr("already_submitted", 409, map[string]any{"feedback": r.Feedback})
		}
		if e := s.live(v, r); e != nil {
			return e
		}
		if r.CapturedAt == nil {
			return reviewErr("capturing", 409)
		}
		if round != r.Round {
			return reviewErr("round_stale", 409, map[string]any{"round": r.Round})
		}
		if e := validateReviewBody(*r, body, true); e != nil {
			return e
		}
		for i := range body.Items {
			for j := range body.Items[i].Annotated {
				an := &body.Items[i].Annotated[j]
				var found *reviewImage
				for k := range r.Images {
					if r.Images[k].ID == an.UploadRef {
						found = &r.Images[k]
						break
					}
				}
				if found == nil {
					return reviewErr("upload_missing", 422)
				}
				if e := s.verifyUpload(ctx, found, *an, *r); e != nil {
					return e
				}
				found.State = "attached"
				an.ImageID = found.ID
				an.UploadRef = ""
				for _, sh := range r.Shots {
					if sh.ID == an.ShotID {
						an.Width, an.Height = sh.Width, sh.Height
					}
				}
			}
		}
		now := s.now()
		r.Verdict = "approved"
		for _, it := range body.Items {
			if it.Verdict == "change" {
				r.Verdict = "changes"
			}
		}
		r.State = "submitted"
		r.SubmitIdem = key
		r.SubmittedAt = &now
		r.SubmittedVia = via
		r.Feedback = &reviewFeedback{reviewBody: body, Verdict: r.Verdict, Round: round, SubmittedAt: now, SubmittedVia: via}
		r.Draft = nil
		r.DeliveryNextAt = &now
		purge := now.Add(7 * 24 * time.Hour)
		r.PurgeAfter = &purge
		r.UpdatedAt = now
		changed = true
		return nil
	})
	if e != nil {
		return e
	}
	if changed {
		s.event(v, sessiontools.EventDecisionAnswered, map[string]any{"answer": "reviewed", "verdict": func() string { r, _, _ := s.store.get(ctx, v.Owner, v.ID); return r.Verdict }()}, "review-submitted:"+v.ID)
		s.deliverFeedback(ctx, v)
		s.app.broadcastView(v.Owner, v)
	}
	return nil
}
func (s *reviewService) close(ctx context.Context, v AgentView) error {
	return s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		if r.terminal() {
			return nil
		}
		now := s.now()
		purge := now.Add(7 * 24 * time.Hour)
		r.State = "closed"
		r.PurgeAfter = &purge
		r.UpdatedAt = now
		return nil
	})
}
func (s *reviewService) deleteShot(ctx context.Context, sh reviewShot) error {
	var failures []error
	for _, key := range []string{sh.ObjectKey, sh.ThumbKey} {
		if key != "" {
			if e := s.app.archiveStore.Delete(ctx, key); e != nil {
				failures = append(failures, e)
			}
		}
	}
	return errors.Join(failures...)
}

func (s *reviewService) purgeDue(ctx context.Context) {
	keys, e := s.store.due(ctx, s.now())
	if e != nil {
		return
	}
	for _, k := range keys {
		v, r, e := s.get(ctx, k.Owner, k.ID)
		if e != nil {
			continue
		}
		if !r.terminal() && !s.now().Before(v.ExpiresAt) {
			if e := s.close(ctx, v); e != nil {
				s.app.log.Warn("review expiration failed", zap.Error(e))
			}
			continue
		}
		if r.DeliveryNextAt != nil && !s.now().Before(*r.DeliveryNextAt) {
			s.deliverFeedback(ctx, v)
		}
		if r.PurgeAfter == nil || s.now().Before(*r.PurgeAfter) || r.ImagesPurged {
			continue
		}
		e = s.store.change(ctx, k.Owner, k.ID, func(r *reviewRecord) error {
			for _, sh := range r.Shots {
				for _, key := range []string{sh.ObjectKey, sh.ThumbKey} {
					if key != "" {
						if e := s.app.archiveStore.Delete(ctx, key); e != nil {
							return e
						}
					}
				}
			}
			for _, im := range r.Images {
				keys := []string{im.ObjectKey}
				original := strings.Replace(im.ObjectKey, "/review/attached-", "/review/", 1)
				if original != im.ObjectKey {
					keys = append(keys, original)
				}
				for _, key := range keys {
					if e := s.app.archiveStore.Delete(ctx, key); e != nil {
						return e
					}
				}
			}
			r.ImagesPurged = true
			r.Draft = nil
			if r.Feedback != nil {
				r.Feedback.ImagesPurged = true
			}
			return nil
		})
		if e == nil {
			s.app.broadcastView(k.Owner, v)
		}
	}
}
func (s *reviewService) deliverFeedback(ctx context.Context, v AgentView) {
	r, ok, e := s.store.get(ctx, v.Owner, v.ID)
	if e != nil || !ok || r.Feedback == nil {
		return
	}
	text := v.Title + agenttext.T(agenttext.ZH, "review.view_review.2", nil) + r.Feedback.Comment
	for _, it := range r.Feedback.Items {
		verdict := agenttext.T(agenttext.ZH, "review.view_review.3", nil)
		if it.Verdict == "change" {
			verdict = agenttext.T(agenttext.ZH, "review.view_review.4", nil)
		}
		text += fmt.Sprintf(agenttext.T(agenttext.ZH, "review.view_review.5", nil), it.Index+1, verdict, it.Comment, len(it.Marks))
	}
	text = textx.TruncRunes(text, 1250) + agenttext.T(agenttext.ZH, "review.view_review.6", nil) + v.ID + agenttext.T(agenttext.ZH, "review.view_review.7", nil)
	seen := map[string]bool{}
	var deliveryErr error
	for _, p := range v.Participants {
		if p.WithdrawnAt != nil || p.SessionID == "" {
			continue
		}
		sid := s.app.taskDecisionTarget(v.Owner, p.SessionID, r.TargetTasks[p.SessionID])
		if sid == "" {
			deliveryErr = errors.New("session_unavailable")
			continue
		}
		if seen[sid] {
			continue
		}
		seen[sid] = true
		_, e = s.app.queueNoticeDelivery(ctx, v.Owner, sid, "review:"+v.ID, noticeText{Body: text, Refs: []wire.NoticeRef{{Kind: wire.NoticeRefDecision, ID: v.ID, Label: v.Title}}}, "decision", noticeSourceDecision, deliveryOpts{WhenBusy: "interject"})
		if e != nil {
			deliveryErr = e
		}
	}
	_ = s.store.change(ctx, v.Owner, v.ID, func(r *reviewRecord) error {
		r.DeliveryAttempts++
		r.DeliveryNextAt = nil
		if deliveryErr != nil {
			delay := time.Second * time.Duration(1<<min(r.DeliveryAttempts, 10))
			next := s.now().Add(delay)
			r.DeliveryNextAt = &next
			r.Undeliverable = "delivery_failed"
		} else {
			r.Undeliverable = ""
		}
		return nil
	})
}
func (a *App) taskDecisionTarget(owner, sid string, taskID string) string {
	sess, ok := a.sessions.Get(sid)
	if ok && sess.StartedBy == owner && sess.Running {
		return sid
	}
	if ok && sess.TaskID != "" {
		taskID = sess.TaskID
	}
	if taskID != "" {
		if t, found := a.taskOf(taskID); found && t.Owner == owner {
			if main, live := a.mainLive(t); live {
				return main.ID
			}
		}
	}
	return ""
}
func validateReviewBody(r reviewRecord, b reviewBody, submit bool) error {
	raw, _ := json.Marshal(b)
	if len(raw) > 256<<10 || len([]rune(b.Comment)) > 2000 {
		return reviewErr("too_large", 413)
	}
	missing := []int{}
	seen := map[int]bool{}
	marksPerShot := map[string]int{}
	points := map[string]int{}
	for _, it := range b.Items {
		if it.Index < 0 || it.Index >= len(r.Items) || seen[it.Index] || len([]rune(it.Comment)) > 1000 {
			return reviewErr("too_large", 413)
		}
		seen[it.Index] = true
		if it.Verdict != "" && it.Verdict != "ok" && it.Verdict != "change" {
			return reviewErr("invalid_arguments", 400)
		}
		if submit && it.Verdict == "" {
			missing = append(missing, it.Index)
		}
		if submit {
			marked := map[string]bool{}
			for _, m := range it.Marks {
				marked[m.ShotID] = true
			}
			for _, an := range it.Annotated {
				if !marked[an.ShotID] || an.UploadRef == "" {
					return reviewErr("upload_missing", 422)
				}
				delete(marked, an.ShotID)
			}
			if len(marked) > 0 {
				return reviewErr("upload_missing", 422)
			}
		}
		ids := map[string]bool{}
		seq := 0
		for _, m := range it.Marks {
			var sh *reviewShot
			for i := range r.Shots {
				if r.Shots[i].ID == m.ShotID && r.Shots[i].Round == r.Round && r.Shots[i].State == "ok" {
					sh = &r.Shots[i]
					break
				}
			}
			if sh == nil || m.ID == "" || len(m.ID) > 16 || ids[m.ID] || m.Seq <= seq || m.Width < 1 || m.Width > 3 || !strings.Contains("|red|yellow|blue|", "|"+m.Color+"|") || !strings.Contains("|ellipse|arrow|pen|text|", "|"+m.Kind+"|") || len([]rune(m.Text)) > 280 {
				return reviewErr("too_large", 413)
			}
			belongs := false
			for _, i := range sh.Items {
				if i == it.Index {
					belongs = true
				}
			}
			if !belongs {
				return reviewErr("too_large", 413)
			}
			ids[m.ID] = true
			seq = m.Seq
			marksPerShot[m.ShotID]++
			points[m.ShotID] += len(m.Points)
			in := func(x, y int) bool { return x >= 0 && y >= 0 && x <= sh.Width && y <= sh.Height }
			if !in(m.X, m.Y) || m.W < 0 || m.H < 0 || !in(m.X+m.W, m.Y+m.H) || !in(m.X2, m.Y2) || marksPerShot[m.ShotID] > 200 || points[m.ShotID] > 4000 {
				return reviewErr("too_large", 413)
			}
			for _, p := range m.Points {
				if !in(p[0], p[1]) {
					return reviewErr("too_large", 413)
				}
			}
		}
	}
	if submit {
		for i := range r.Items {
			if !seen[i] {
				missing = append(missing, i)
			}
		}
		if len(missing) > 0 {
			return reviewErr("incomplete", 422, map[string]any{"missing": missing})
		}
	}
	return nil
}
