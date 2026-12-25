package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/stagedq"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

const deliverySourceAutoContinue = "auto_continue"

// Only wake identities and keyboard timestamps live here. Durable policy facts
// are owned by modelStopStore. Empty sweeps perform no database access.
type modelStopRuntime struct {
	mu       sync.Mutex
	policy   sync.Mutex
	due      map[string]time.Time
	keyboard map[string]time.Time
	held     map[string]string
	// stopped：会话 → 最近一次被叫停的那一轮代际。
	stopped map[string]string
	// quotaRefresh is guarded by policy. A newer stop can replace a queued request.
	quotaRefresh map[string]*modelStopQuotaRequest
	handle       *schedule.Handle
	now          func() time.Time
}

type modelStopQuotaRequest struct {
	target                ActionResourceTargetSnapshot
	owner, generation, at string
}

func (a *App) modelStopNow() time.Time {
	if a.modelStopRuntime.now != nil {
		return a.modelStopRuntime.now().UTC()
	}
	return time.Now().UTC()
}
func (a *App) modelStopWake(sid string, at time.Time) {
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	if rt.due == nil {
		rt.due = map[string]time.Time{}
	}
	rt.due[sid] = at
	h := rt.handle
	rt.mu.Unlock()
	if h != nil {
		h.WakeAt(at)
	}
}
func (a *App) modelStopForgetWake(sid string) {
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	delete(rt.due, sid)
	rt.mu.Unlock()
}
func (a *App) modelStopKeyboard(sid string) time.Time {
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.keyboard[sid]
}
func (a *App) noteModelStopKeyboard(sid string) {
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	if rt.keyboard == nil {
		rt.keyboard = map[string]time.Time{}
	}
	rt.keyboard[sid] = a.modelStopNow()
	rt.mu.Unlock()
}
func (a *App) modelStopBackoff(n int) time.Duration {
	d := a.cfg.ModelStopRetryBase
	if d <= 0 {
		d = time.Minute
	}
	capDelay := a.cfg.ModelStopRetryMaxDelay
	if capDelay <= 0 {
		capDelay = 10 * time.Minute
	}
	for i := 1; i < n && d < capDelay; i++ {
		if d > capDelay/2 {
			d = capDelay
			break
		}
		d *= 2
	}
	d = time.Duration(float64(d) * (.8 + rand.Float64()*.4))
	return min(d, capDelay)
}
func (a *App) modelStopWindow() time.Duration {
	if a.cfg.ModelStopWatchedWindow > 0 {
		return a.cfg.ModelStopWatchedWindow
	}
	return 15 * time.Minute
}
func normalizeRelayModelStop(m wire.ModelStop, s Session) wire.ModelStop {
	// A buggy/old daemon cannot opt another vendor into auto continuing.
	if m.Vendor != s.Vendor {
		m.Class, m.Code = wire.ModelStopClassUnknown, wire.ModelStopCodeUnknown
	}
	switch m.Class {
	case wire.ModelStopClassTransient:
		if m.Code != wire.ModelStopCodeStream {
			m.Class, m.Code = wire.ModelStopClassUnknown, wire.ModelStopCodeUnknown
		}
	case wire.ModelStopClassGeneral, wire.ModelStopClassNeedsAction, wire.ModelStopClassUnknown:
	default:
		m.Class, m.Code = wire.ModelStopClassUnknown, wire.ModelStopCodeUnknown
	}
	m.Vendor = s.Vendor
	m.Excerpt = textx.SanitizeForNotify(m.Excerpt, 200)
	return m
}
func (a *App) countModelBreaker(b modelBreaker, now time.Time) modelBreaker {
	window := a.cfg.ModelStopBreakerWindow
	if window <= 0 {
		window = 30 * time.Minute
	}
	cooldown := a.cfg.ModelStopBreakerCooldown
	if cooldown <= 0 {
		cooldown = 30 * time.Minute
	}
	threshold := a.cfg.ModelStopBreakerThreshold
	if threshold <= 0 {
		threshold = 2
	}
	hits := []time.Time{}
	for _, at := range b.Hits {
		if !at.Before(now.Add(-window)) {
			hits = append(hits, at)
		}
	}
	hits = append(hits, now)
	// Counts above the threshold add no information, and cannot grow unbounded.
	if len(hits) > threshold {
		hits = hits[len(hits)-threshold:]
	}
	b.Hits = hits
	if b.Open || len(hits) >= threshold {
		until := now.Add(cooldown)
		b.Open = true
		b.Until = &until
	}
	return b
}
func (a *App) modelStopSuppression(ctx context.Context, s Session, r modelStopRecord, b modelBreaker) (string, error) {
	if r.Vendor != "codex" {
		return "vendor", nil
	}
	if r.Class != wire.ModelStopClassTransient || r.Code != wire.ModelStopCodeStream {
		return "class", nil
	}
	if _, code := a.deliverySession(r.Owner, s.ID, true); code != "" {
		return "unavailable", nil
	}
	if !s.Running || s.EndedAt != nil || s.MachineID != r.MachineID {
		return "ended", nil
	}
	if s.StartedVia != "mcp" || (s.DispatchedBySession == "" && s.DispatchedByCredential == "") {
		return "watched", nil
	}
	now := a.modelStopNow()
	// Keyboard history is process-local. After restart, an older session must
	// pass a full watched window before absence of user input is knowable again.
	if !a.bootAt.IsZero() && s.StartedAt.Before(a.bootAt) && now.Sub(a.bootAt) < a.modelStopWindow() {
		return "watched", nil
	}
	if at := a.modelStopKeyboard(s.ID); !at.IsZero() && now.Sub(at) < a.modelStopWindow() {
		return "watched", nil
	}
	rows, err := a.deliveries.list(ctx, "", s.ID, false)
	if err != nil {
		return "", err
	}
	stopAt, _ := time.Parse(time.RFC3339Nano, r.At)
	for _, d := range rows {
		if d.Source == deliverySourceAutoContinue {
			continue
		}
		if deliveryPending(d) {
			return "input", nil
		}
		if deliveryClassOf(d.Source) == "user" && now.Sub(d.CreatedAt) < a.modelStopWindow() {
			return "watched", nil
		}
		if !stopAt.IsZero() && d.CreatedAt.After(stopAt) {
			return "input", nil
		}
	}
	if !a.modelStopKeyboard(s.ID).Equal(r.InputAt) {
		return "input", nil
	}
	if b.Open {
		return "breaker", nil
	}
	if r.AutoContinue.Count >= r.AutoContinue.Max {
		return "limit", nil
	}
	if !a.hub.DaemonSupportsTermDeliverGuard(s.MachineID) {
		return "unsupported", nil
	}
	if r.NativeTurn == "" {
		return "unsupported", nil
	}
	latest, complete := a.sessions.LatestTurnGeneration(s.ID)
	if !complete || latest != r.Generation {
		return "generation", nil
	}
	if s.Model != r.Model || s.SwitchSlot != nil && s.SwitchSlot.Pending != nil {
		return "model", nil
	}
	draft, err := a.deliveries.draft(ctx, r.Owner, s.ID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(draft.Text) != "" {
		return "draft", nil
	}
	if s.Blocked {
		return "waiting", nil
	}
	if _, ok := a.currentSessionMenu(s.ID); ok {
		return "waiting", nil
	}
	if _, ok := a.currentSessionQuestions(s.ID); ok {
		return "waiting", nil
	}
	return "", nil
}

// routeStop 记下叫停的是哪一轮（这一轮以什么方式收尾都不算报错停下），再下发停止；没下发成功就撤掉记录。
// 先记后发：收尾可能比下发返回得还早。
func (a *App) routeStop(machineID, sid string, f wire.Frame) bool {
	var generation string
	if s, ok := a.sessions.Get(sid); ok {
		generation = s.PhaseGeneration
	}
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	if rt.stopped == nil {
		rt.stopped = map[string]string{}
	}
	previous := rt.stopped[sid]
	if generation != "" {
		rt.stopped[sid] = generation
	}
	rt.mu.Unlock()
	if a.routeToDaemon(machineID, f) {
		return true
	}
	rt.mu.Lock()
	if rt.stopped[sid] == generation && previous != generation {
		delete(rt.stopped, sid)
	}
	rt.mu.Unlock()
	return false
}

func (a *App) stopWasRequested(sid, generation string) bool {
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return generation != "" && rt.stopped[sid] == generation
}

// storeLoopTurnDone 落一轮结束。g 是这一轮的标识（旧电脑端没有代际时由调用方给投递编号）。
func (a *App) storeLoopTurnDone(ctx context.Context, s Session, g string, ev wire.TurnDone) error {
	if ev.ModelStop != nil {
		return a.storeLoopModelStop(ctx, s, g, *ev.ModelStop)
	}
	if err := a.finishModelStop(ctx, s, g, turnDoneSucceeded(ev)); err != nil {
		return err
	}
	// 自动化运行靠 session.idle 收尾，保持原样。
	if s.Purpose != wire.SessionPurposeAutomation && a.turnDoneErrored(ev) {
		return a.storeLoopTurnFailed(s, g, ev)
	}
	return a.storeLoopSessionIdle(s, g, ev.Message, ev.Background...)
}

// turnDoneErrored：这一轮是自己报错停下的。用户或派发者叫停的不算，哪怕智能体是以报错应答叫停。
func (a *App) turnDoneErrored(ev wire.TurnDone) bool {
	if ev.Code == wire.TurnDoneCodeNoAgentTurn || ev.Code == wire.DSRErrorCancelled {
		return false
	}
	if a.stopWasRequested(ev.SessionID, ev.Generation) {
		return false
	}
	return !turnDoneSucceeded(ev)
}

// storeLoopTurnFailed 把报错停下记成失败状态。去重键与「这一轮做完」相同：同一轮只有一条。
func (a *App) storeLoopTurnFailed(s Session, generation string, ev wire.TurnDone) error {
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	detail := map[string]any{"state": sessiontools.StatusFailed, "source": turnErrorSource}
	if ev.Code != "" {
		detail["code"] = ev.Code
	}
	// 只取第一行：后面是堆栈。
	var raw string
	if ev.Failure != nil {
		raw = firstNonEmptyStr(ev.Failure.Message, ev.Failure.Detail)
		// 电脑端把原话放在 Data 里（与顶层同形的一层）；只带结构化失败时这里取不到文字，按结束码说。
		var inner struct {
			Message string `json:"message"`
		}
		if raw == "" && json.Unmarshal(ev.Failure.Data, &inner) == nil {
			raw = inner.Message
		}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(firstNonEmptyStr(raw, ev.Detail)), "\n")
	if summary := textx.SanitizeForNotify(line, 120); summary != "" {
		detail["summary"] = summary
	}
	dedupe := ""
	if generation != "" {
		dedupe = "idle:" + s.ID + ":" + generation
		detail["generation"] = generation
	}
	a.takeDeclaredStatus(s.ID) // 这一轮的自述标记到此为止，不带进下一轮
	return a.storeLoopEvent(owner, sessiontools.EventSessionStatus, &s, "", "", detail, dedupe)
}

const turnErrorSource = "turn_error"

// turnErrorReason 是提醒里的简短原因：优先智能体给的原话，其次按结束码给一句人话；都没有就不写。
func turnErrorReason(loc agenttext.Locale, summary, code string) string {
	if summary != "" {
		return strings.TrimRight(summary, "。.")
	}
	key := map[string]string{
		wire.DSRErrorAgentQuotaExhausted:     "bot.reason.agent_quota_exhausted",
		wire.DSRErrorAgentAuthFailed:         "bot.reason.agent_login_required",
		wire.DSRErrorAgentNetworkError:       "bot.reason.agent_unreachable",
		wire.DSRErrorAgentServiceUnavailable: "bot.reason.agent_unreachable",
		wire.DSRErrorAgentRateLimited:        "notice.model_stop.reason.quota",
		wire.DSRErrorAgentContextFull:        "notice.member.turn_error.context_full",
		wire.DSRErrorAgentKeyMissing:         "notice.member.turn_error.key_missing",
		wire.DeliverReasonKeyMissing:         "notice.member.turn_error.key_missing",
		wire.DSRErrorAgentRequestRejected:    "notice.member.turn_error.request_rejected",
		wire.DSRErrorAgentEmptyResponse:      "notice.member.turn_error.empty_response",
		"max_tokens":                         "notice.member.turn_error.output_limit",
		"refusal":                            "notice.member.turn_error.refusal",
	}[code]
	if key == "" {
		return ""
	}
	return agenttext.T(loc, key, nil)
}
func (a *App) storeLoopModelStop(ctx context.Context, s Session, g string, m wire.ModelStop) error {
	a.modelStopRuntime.policy.Lock()
	var releaseHeld string
	defer func() {
		a.modelStopRuntime.policy.Unlock()
		if releaseHeld != "" {
			a.modelStopReleaseQueue(s.ID, releaseHeld)
		}
	}()
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	m = normalizeRelayModelStop(m, s)
	turn := m.TurnRef
	if turn == "" {
		turn = g
	}
	if turn == "" {
		turn = "legacy:" + m.At
	}
	key := deliveryHash("stop:" + turn)
	old, seen, err := a.modelStops.observation(ctx, owner, s.ID, key)
	if err != nil {
		return err
	}
	if seen {
		return a.emitModelStop(ctx, s, old, "stopped:"+turn)
	}
	now := a.modelStopNow()
	at, err := time.Parse(time.RFC3339Nano, m.At)
	validAt := err == nil && !at.After(now.Add(time.Minute))
	if !validAt {
		m.At = now.Format(time.RFC3339Nano)
	}
	previous, _, err := a.modelStops.get(ctx, owner, s.ID)
	if err != nil {
		return err
	}
	b, err := a.modelStops.breaker(ctx, owner, s.MachineID, s.Vendor, now)
	if err != nil {
		return err
	}
	if m.Class == wire.ModelStopClassGeneral && (m.Code == wire.ModelStopCodeCapacity || m.Code == wire.ModelStopCodeQuota) {
		b = a.countModelBreaker(b, now)
	}
	generation := g
	if generation == "" {
		generation, _ = a.sessions.LatestTurnGeneration(s.ID)
	}
	r := modelStopRecord{
		Owner: owner, SessionID: s.ID, MachineID: s.MachineID, Generation: generation, Model: s.Model,
		InputAt: a.modelStopKeyboard(s.ID), NativeTurn: m.TurnRef, Excerpt: m.Excerpt, Recent: previous.Recent,
		ModelStopView: wire.ModelStopView{
			At: m.At, Vendor: m.Vendor, Class: m.Class, Code: m.Code, Breaker: &b.ModelStopBreaker,
			AutoContinue: wire.ModelStopAutoContinue{State: "parked", Max: max(0, a.cfg.ModelStopCodexTransientMax)},
		},
	}
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	if held := rt.held[s.ID]; held == g {
		r.QueueHeld = held
	}
	rt.mu.Unlock()
	var refresh *modelStopQuotaRequest
	if r.Code == wire.ModelStopCodeQuota {
		refresh = a.modelStopQuotaLimit(s, &r)
	}
	if previous.AutoContinue.Count > 0 && (generation == previous.ContinueGeneration || generation == previous.Generation) {
		r.AutoContinue.Count = previous.AutoContinue.Count
	}
	suppressed, err := a.modelStopSuppression(ctx, s, r, b)
	if err != nil {
		return err
	}
	if !validAt {
		suppressed = "unsupported"
	}
	if suppressed == "" {
		next := now.Add(a.modelStopBackoff(r.AutoContinue.Count + 1))
		r.AutoContinue.State = "scheduled"
		r.AutoContinue.NextAt = &next
	} else {
		r.AutoContinue.Suppressed = suppressed
	}
	if err = a.modelStops.commitObservation(ctx, key, r, b); err != nil {
		return err
	}
	a.mirrorModelStop(s, r)
	rt.mu.Lock()
	if rt.held[s.ID] == r.QueueHeld {
		delete(rt.held, s.ID)
	}
	rt.mu.Unlock()
	if r.AutoContinue.State == "scheduled" {
		a.modelStopWake(s.ID, *r.AutoContinue.NextAt)
	} else if resumeAt, err := time.Parse(time.RFC3339, r.ResumeAt); r.QueueHeld != "" && err == nil {
		a.modelStopWake(s.ID, resumeAt)
	} else {
		a.modelStopForgetWake(s.ID)
	}
	if r.Limit == "rate" {
		releaseHeld = r.QueueHeld // A quota probe can warm the cache between the hold and this write.
	}
	if refresh != nil {
		requests := a.modelStopRuntime.quotaRefresh
		if requests == nil {
			requests = make(map[string]*modelStopQuotaRequest)
			a.modelStopRuntime.quotaRefresh = requests
		}
		inFlight := requests[s.ID] != nil
		requests[s.ID] = refresh
		if !inFlight {
			go a.refreshModelStopQuota(s.ID, refresh)
		}
	}
	return a.emitModelStop(ctx, s, r, "stopped:"+turn)
}

func (a *App) modelStopCachedLimit(s Session) (target ActionResourceTargetSnapshot, limit, resumeAt string) {
	target = ActionResourceTargetSnapshot{
		MachineID: s.MachineID, Agent: s.Agent, Vendor: s.Vendor, Online: a.hub.DaemonOnline(s.MachineID),
	}
	target = a.lookupActionQuota(a.loopOwnerOf(s), target, sessionQuotaStaleAfter)
	limit, resumeAt = modelStopQuotaFields(target, a.modelStopNow())
	return target, limit, resumeAt
}

func (a *App) modelStopQuotaLimit(s Session, r *modelStopRecord) *modelStopQuotaRequest {
	target, limit, resumeAt := a.modelStopCachedLimit(s)
	r.Limit, r.ResumeAt = limit, resumeAt
	if limit != "" || !target.Online || target.QuotaStatus == ActionQuotaUnsupported {
		return nil
	}
	return &modelStopQuotaRequest{target: target, owner: r.Owner, generation: r.Generation, at: r.At}
}

func modelStopQuotaFields(target ActionResourceTargetSnapshot, now time.Time) (limit, resumeAt string) {
	if target.QuotaStatus != ActionQuotaFresh {
		return "", ""
	}
	until, exhausted, known := actionQuotaExhaustedUntil(target.QuotaBuckets, now)
	if known {
		return "usage", until.Format(time.RFC3339)
	}
	if exhausted {
		return "usage", ""
	}
	for _, bucket := range target.QuotaBuckets {
		if len(bucket.Windows) > 0 {
			return "rate", ""
		}
	}
	return "", ""
}

func modelStopHoldsQueue(code, limit string) bool {
	return code == wire.ModelStopCodeLogin || (code == wire.ModelStopCodeQuota && limit != "rate")
}

func (a *App) modelStopHoldTurn(ev wire.TurnDone) bool {
	s, ok := a.sessions.Get(ev.SessionID)
	if !ok {
		return false
	}
	code := normalizeRelayModelStop(*ev.ModelStop, s).Code
	limit := ""
	if code == wire.ModelStopCodeQuota {
		_, limit, _ = a.modelStopCachedLimit(s)
	}
	if !modelStopHoldsQueue(code, limit) {
		return false
	}
	rt := &a.modelStopRuntime
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.held == nil {
		rt.held = make(map[string]string)
	}
	rt.held[s.ID] = ev.Generation
	return true
}

func (a *App) mirrorModelStop(s Session, r modelStopRecord) {
	var view *wire.ModelStopView
	if r.Class != "" {
		v := r.ModelStopView
		v.Breaker = nil
		view = &v
	}
	if a.sessions.SetModelStop(s.ID, view) {
		a.broadcastFleet()
	}
}

func (a *App) restoreModelStops(ctx context.Context) {
	records, err := a.modelStops.stopped(ctx)
	if err != nil {
		a.log.Warn("could not restore model stops", zap.Error(err))
		return
	}
	for _, r := range records {
		s, ok := a.sessions.Get(r.SessionID)
		if !ok || s.MachineID != r.MachineID || a.loopOwnerOf(s) != r.Owner {
			continue
		}
		a.mirrorModelStop(s, r)
		if resumeAt, err := time.Parse(time.RFC3339, r.ResumeAt); r.QueueHeld != "" && r.Code == wire.ModelStopCodeQuota && err == nil {
			if now := a.modelStopNow(); resumeAt.Before(now) {
				resumeAt = now
			}
			a.modelStopWake(s.ID, resumeAt)
		}
	}
}

func (a *App) modelStopReleaseQueue(sid, held string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	unlock := a.stagedGate(sid)
	defer unlock()
	s, ok := a.sessions.Get(sid)
	if !ok {
		return
	}
	owner := a.loopOwnerOf(s)
	rt := &a.modelStopRuntime
	rt.policy.Lock()
	r, exists, err := a.modelStops.get(ctx, owner, sid)
	if err == nil && exists && r.QueueHeld == held && s.SuspendedAt != nil {
		// The daemon has not confirmed this session is alive after reconnecting.
		a.modelStopWake(sid, a.modelStopNow().Add(time.Minute))
		rt.policy.Unlock()
		return
	}
	rt.policy.Unlock()
	if err != nil || !exists || r.QueueHeld != held {
		return
	}
	if s.Phase != wire.PhaseTurnRunning {
		if _, err := a.stagedDo(ctx, sid, stagedq.Op{Kind: stagedq.OpTurnEnded, TurnKey: "modelstop-release:" + held}, nil); err != nil {
			return
		}
	}
	rt.policy.Lock()
	defer rt.policy.Unlock()
	r, exists, err = a.modelStops.get(ctx, owner, sid)
	if err != nil || !exists || r.QueueHeld != held {
		return
	}
	r.QueueHeld = ""
	if err := a.modelStops.save(ctx, r); err != nil {
		a.log.Warn("could not clear model stop queue hold", zap.Error(err))
		return
	}
	a.mirrorModelStop(s, r)
}

func (a *App) refreshModelStopQuota(sid string, req *modelStopQuotaRequest) {
	rt := &a.modelStopRuntime
	for req != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		target := a.queryActionQuotaWithRefresh(ctx, req.owner, sid, req.target, sessionQuotaStaleAfter, sessionQuotaRefreshAfter)
		limit, resumeAt := modelStopQuotaFields(target, a.modelStopNow())
		rt.policy.Lock()
		next := rt.quotaRefresh[sid]
		if next == req {
			delete(rt.quotaRefresh, sid)
			next = nil
		}
		var held string
		if limit != "" {
			r, ok, err := a.modelStops.get(ctx, req.owner, sid)
			if err == nil && ok && r.Code == wire.ModelStopCodeQuota && r.Generation == req.generation && r.At == req.at {
				r.Limit, r.ResumeAt = limit, resumeAt
				if err = a.modelStops.save(ctx, r); err == nil {
					if s, ok := a.sessions.Get(sid); ok {
						a.mirrorModelStop(s, r)
					}
					if at, err := time.Parse(time.RFC3339, resumeAt); r.QueueHeld != "" && err == nil {
						a.modelStopWake(sid, at)
					}
					if limit == "rate" {
						held = r.QueueHeld
					}
				}
			}
			if err != nil {
				a.log.Warn("model stop quota persistence failed", zap.Error(err))
			}
		}
		rt.policy.Unlock()
		cancel()
		if held != "" {
			a.modelStopReleaseQueue(sid, held)
		}
		req = next
	}
}
func (a *App) emitModelStop(ctx context.Context, s Session, r modelStopRecord, key string) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	detail := map[string]any{}
	if err = json.Unmarshal(raw, &detail); err != nil {
		return err
	}
	delete(detail, "queueHeld")
	if r.Class == wire.ModelStopClassGeneral && (r.Code == wire.ModelStopCodeLogin || r.Code == wire.ModelStopCodeQuota) {
		detail["title"] = firstNonEmptyStr(a.sessionDisplayTitle(s), s.Agent, s.Vendor)
		loc := a.agentLocaleOf(firstNonEmptyStr(s.DispatchedBySession, s.ID))
		detail["text"] = modelStopNoticeText(loc, detail)
	}
	// CAP detail.class is the error category; ClassifyEvent derives the
	// envelope priority without overwriting that category.
	return a.storeLoopEventContext(ctx, r.Owner, sessiontools.EventSessionStalledByModel, &s, "", "", detail, "model-stop:"+s.ID+":"+key)
}
func (a *App) noteSessionModelSignal(ctx context.Context, s Session, signal wire.SessionModelSignal) error {
	switch signal.Signal {
	case wire.ModelSignalReviewCapacity, wire.ModelSignalReviewDeadline, wire.ModelSignalLoginOK:
	default:
		return nil
	}
	if signal.Vendor != s.Vendor {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, signal.At)
	if err != nil {
		return nil
	}
	a.modelStopRuntime.policy.Lock()
	var held string
	defer func() {
		a.modelStopRuntime.policy.Unlock()
		if held != "" {
			a.modelStopReleaseQueue(s.ID, held)
		}
	}()
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	key := deliveryHash("signal:" + signal.Vendor + ":" + signal.Signal + ":" + signal.At)
	if _, seen, err := a.modelStops.observation(ctx, owner, s.ID, key); err != nil || seen {
		return err
	}
	now := a.modelStopNow()
	r, _, err := a.modelStops.get(ctx, owner, s.ID)
	if err != nil {
		return err
	}
	b, err := a.modelStops.breaker(ctx, owner, s.MachineID, s.Vendor, now)
	if err != nil {
		return err
	}
	if signal.Signal == wire.ModelSignalReviewCapacity {
		b = a.countModelBreaker(b, now)
	}
	r.Owner, r.SessionID, r.MachineID, r.Vendor = owner, s.ID, s.MachineID, s.Vendor
	r.Recent = append(r.Recent, modelSignal{signal.At, signal.Signal})
	if len(r.Recent) > 10 {
		r.Recent = r.Recent[len(r.Recent)-10:]
	}
	r.Breaker = &b.ModelStopBreaker
	recovered := false
	if signal.Signal == wire.ModelSignalLoginOK && r.Code == wire.ModelStopCodeLogin {
		stoppedAt, _ := time.Parse(time.RFC3339Nano, r.At)
		recoveredAt, _ := time.Parse(time.RFC3339Nano, r.RecoveredAt)
		if !at.Before(stoppedAt) && at.After(recoveredAt) {
			r.RecoveredAt = signal.At
			recovered = true
		}
	}
	if err := a.modelStops.commitObservation(ctx, key, r, b); err != nil {
		return err
	}
	a.mirrorModelStop(s, r)
	if recovered {
		held = r.QueueHeld
	}
	return nil
}
func (a *App) modelStopView(ctx context.Context, s Session) (*modelStopRecord, error) {
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil, nil
	}
	r, ok, err := a.modelStops.get(ctx, owner, s.ID)
	if err != nil || !ok {
		return nil, err
	}
	if r.Class == "" && len(r.Recent) == 0 {
		return nil, nil
	}
	b, err := a.modelStops.breaker(ctx, owner, s.MachineID, r.Vendor, a.modelStopNow())
	if err != nil {
		return nil, err
	}
	r.Breaker = &b.ModelStopBreaker
	r.QueueHeld = "" // Private queue state is only needed in the stored record.
	return &r, nil
}
func (a *App) finishModelStop(ctx context.Context, s Session, g string, succeeded bool) error {
	a.modelStopRuntime.policy.Lock()
	defer a.modelStopRuntime.policy.Unlock()
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	r, ok, err := a.modelStops.get(ctx, owner, s.ID)
	if err != nil || !ok {
		return err
	}
	if !succeeded && (r.Code == wire.ModelStopCodeLogin || r.Code == wire.ModelStopCodeQuota) {
		return nil
	}
	if latest, complete := a.sessions.LatestTurnGeneration(s.ID); !complete || latest != g {
		return nil
	}
	if r.ContinueGeneration != "" && r.ContinueGeneration == g {
		if err = a.storeLoopEventContext(ctx, owner, sessiontools.EventSessionResumed, &s, "", "", map[string]any{"reason": deliverySourceAutoContinue}, "model-resumed:"+s.ID+":"+g); err != nil {
			return err
		}
	}
	if r.Class == "" && r.AutoContinue.Count == 0 {
		return nil
	}
	r.Class, r.Code, r.Excerpt, r.At, r.NativeTurn, r.DeliveryID, r.ContinueGeneration = "", "", "", "", "", "", ""
	r.Limit, r.ResumeAt, r.RecoveredAt, r.QueueHeld = "", "", "", ""
	r.AutoContinue = wire.ModelStopAutoContinue{}
	if err = a.modelStops.save(ctx, r); err != nil {
		return err
	}
	a.mirrorModelStop(s, r)
	a.modelStopForgetWake(s.ID)
	return nil
}
func (a *App) parkModelStop(ctx context.Context, s Session, r modelStopRecord, reason string) error {
	// A parked attempt must release the shared delivery FIFO as well. In
	// particular, SendToDaemon=false cannot leave an immortal inflight row that
	// blocks the user's next message while generic retries deliberately skip it.
	if r.DeliveryID != "" {
		rows, err := a.deliveries.list(ctx, r.Owner, s.ID, true)
		if err != nil {
			return err
		}
		for _, d := range rows {
			if d.DeliveryID != r.DeliveryID || d.Source != deliverySourceAutoContinue {
				continue
			}
			d.State = "failed"
			d.Outcome = wire.DeliverFailed
			d.Reason = reason
			d.Revision++
			if reason == wire.DeliverNotConfirmed {
				d.Outcome = wire.DeliverNotConfirmed
			}
			if err = a.deliveries.update(ctx, d); err != nil {
				return err
			}
			a.broadcastDeliveryResult(d, wire.TermDelivered{SessionID: s.ID, Outcome: d.Outcome, Reason: d.Reason})
			a.emitDeliveryEvent(d)
		}
	}

	r.AutoContinue.State = "parked"
	r.AutoContinue.NextAt = nil
	r.AutoContinue.Suppressed = reason
	if err := a.modelStops.save(ctx, r); err != nil {
		return err
	}
	a.mirrorModelStop(s, r)
	a.modelStopForgetWake(s.ID)
	if reason == "input" || reason == "generation" || reason == "watched" {
		return nil
	}
	// Preserve the one stalled_by_model fact. A failed attempt is an outcome
	// follow-up through the existing session.notice mechanism.
	// 这条提醒是给派出它的那个对话读的：用那个对话的语言（没人派出时退回它自己记下的语言）。
	loc := a.agentLocaleOf(firstNonEmptyStr(s.DispatchedBySession, s.ID))
	return a.storeLoopEventContext(ctx, r.Owner, sessiontools.EventSessionNotice, &s, "", "", map[string]any{"class": sessiontools.ClassOutcome, "severity": sessiontools.SeverityWarn, "noticeKind": sessiontools.NotifyKindBlocked, "text": modelStopNoticeText(loc, map[string]any{"class": r.Class, "autoContinue": map[string]any{"state": "parked", "suppressed": reason}})}, "model-stop-result:"+s.ID+":"+r.NativeTurn)
}
func (a *App) runModelStops(ctx context.Context) (schedule.Outcome, error) {
	rt := &a.modelStopRuntime
	now := a.modelStopNow()
	ids := []string{}
	rt.mu.Lock()
	for sid, at := range rt.due {
		if !now.Before(at) {
			ids = append(ids, sid)
		}
	}
	rt.mu.Unlock()
	if len(ids) == 0 {
		return schedule.Idle, nil
	}
	type queueRelease struct{ sid, held string }
	var release []queueRelease
	rt.policy.Lock()
	defer func() {
		rt.policy.Unlock()
		for _, item := range release {
			a.modelStopReleaseQueue(item.sid, item.held)
		}
	}()
	for _, sid := range ids {
		s, ok := a.sessions.Get(sid)
		if !ok {
			a.modelStopForgetWake(sid)
			continue
		}
		owner := a.loopOwnerOf(s)
		r, exists, err := a.modelStops.get(ctx, owner, sid)
		if err != nil {
			return schedule.Failed, err
		}
		if !exists {
			a.modelStopForgetWake(sid)
			continue
		}
		resumeAt, parseErr := time.Parse(time.RFC3339, r.ResumeAt)
		ready := r.Code == wire.ModelStopCodeLogin && r.RecoveredAt != "" ||
			r.Code == wire.ModelStopCodeQuota && (r.Limit == "rate" || parseErr == nil)
		if r.QueueHeld != "" && ready {
			if now.Before(resumeAt) {
				a.modelStopWake(sid, resumeAt)
			} else {
				release = append(release, queueRelease{sid, r.QueueHeld})
				a.modelStopForgetWake(sid)
			}
			continue
		}
		if r.AutoContinue.State == "continuing" {
			if err = a.reconcileModelContinue(ctx, s, r); err != nil {
				return schedule.Failed, err
			}
			continue
		}
		if r.AutoContinue.State != "scheduled" {
			a.modelStopForgetWake(sid)
			continue
		}
		b, err := a.modelStops.breaker(ctx, owner, s.MachineID, r.Vendor, now)
		if err != nil {
			return schedule.Failed, err
		}
		reason, err := a.modelStopSuppression(ctx, s, r, b)
		if err != nil {
			return schedule.Failed, err
		}
		if reason != "" {
			if err = a.parkModelStop(ctx, s, r, reason); err != nil {
				return schedule.Failed, err
			}
			continue
		}
		r.AutoContinue.State = "continuing"
		r.AutoContinue.Count++
		r.AutoContinue.NextAt = nil
		r.DeliveryID = "autocontinue:" + sid + ":" + r.NativeTurn
		// Crash barrier: once this is durable, no recovery path is permitted to send.
		if err = a.modelStops.save(ctx, r); err != nil {
			return schedule.Failed, err
		}
		a.mirrorModelStop(s, r)
		if err = a.startModelContinue(ctx, s, r); err != nil {
			return schedule.Failed, err
		}
	}
	return schedule.Worked, nil
}
func (a *App) startModelContinue(ctx context.Context, s Session, r modelStopRecord) error {
	text := fmt.Sprintf("上一轮因模型服务连接中断而停下，请从停下的地方继续（云鸢自动续上，第 %d 次）。", r.AutoContinue.Count)
	d, err := a.deliveries.create(ctx, sessionDelivery{Owner: r.Owner, Recipient: r.Owner, SessionID: s.ID, DeliveryID: r.DeliveryID, Source: deliverySourceAutoContinue, Text: text, Origin: &wire.DeliveryOrigin{Kind: wire.OriginSystem}})
	if err != nil {
		return a.parkModelStop(ctx, s, r, "failed")
	}
	if d.Attempts != 0 || !deliveryPending(d) {
		return a.reconcileModelContinue(ctx, s, r)
	}
	// Guarded handshake uses the existing ready->new-generation transaction.
	// The stopped generation is kept in r for the pre-submit compare.
	d.State = "inflight"
	d.Attempts = 1
	if err = a.deliveries.update(ctx, d); err != nil {
		return err
	}
	if !a.sendGuardedModelContinue(s, d, r) {
		return a.parkModelStop(ctx, s, r, "failed")
	}
	a.modelStopWake(s.ID, a.modelStopNow().Add(wire.DeliverPairTimeout))
	return nil
}
func (a *App) sendGuardedModelContinue(s Session, d sessionDelivery, r modelStopRecord) bool {
	if !a.hub.DaemonSupportsTermDeliverGuard(s.MachineID) {
		return false
	}
	f, err := wire.NewFrame(wire.TypeTermDeliver, wire.TermDeliver{SessionID: s.ID, DeliveryID: daemonDeliveryID(d), Text: d.Text, Source: deliverySourceAutoContinue, Generation: d.Generation, QueuePolicy: "wait", DeadlineInMs: a.deliveryDeadline(d, s), Guard: &wire.DeliverGuard{NoWait: true, NoInputAfter: r.At}})
	if err != nil {
		return false
	}
	f.MachineID = s.MachineID
	return a.hub.SendToDaemon(s.MachineID, f)
}
func (a *App) reconcileModelContinue(ctx context.Context, s Session, r modelStopRecord) error {
	rows, err := a.deliveries.list(ctx, r.Owner, s.ID, false)
	if err != nil {
		return err
	}
	for _, d := range rows {
		if d.DeliveryID == r.DeliveryID {
			if d.Outcome == wire.DeliverWritten || d.Outcome == wire.DeliverDelivered {
				a.modelStopForgetWake(s.ID)
				return nil
			}
			reason := d.Outcome
			if deliveryPending(d) {
				reason = wire.DeliverNotConfirmed
				d.State = "failed"
				d.Outcome = wire.DeliverNotConfirmed
				d.Reason = "not_confirmed"
				if err = a.deliveries.update(ctx, d); err != nil {
					return err
				}
			}
			return a.parkModelStop(ctx, s, r, reason)
		}
	}
	return a.parkModelStop(ctx, s, r, wire.DeliverNotConfirmed)
}

// Only this receipt handler may advance a guarded auto delivery. Generic delivery
// retries never send it, including after process restart or a late ready frame.
func (a *App) applyModelContinueResult(ctx context.Context, s Session, d sessionDelivery, res wire.TermDelivered) {
	a.modelStopRuntime.policy.Lock()
	defer a.modelStopRuntime.policy.Unlock()
	wasPending := deliveryPending(d)
	r, ok, err := a.modelStops.get(ctx, d.Recipient, s.ID)
	if err != nil || !ok || r.DeliveryID != d.DeliveryID || r.AutoContinue.State != "continuing" {
		return
	}
	if res.Outcome == wire.DeliverReady {
		if d.Generation != "" {
			return
		} // duplicate handshake can never write twice
		b, err := a.modelStops.breaker(ctx, r.Owner, s.MachineID, r.Vendor, a.modelStopNow())
		if err != nil {
			return
		}
		check := r
		check.AutoContinue.Count-- // this attempt was already reserved before send
		reason, err := a.modelStopSuppression(ctx, s, check, b)
		if err != nil {
			return
		}
		if reason != "" {
			d.State = "failed"
			d.Outcome = wire.DeliverFailed
			d.Reason = reason
			if a.deliveries.update(ctx, d) == nil {
				_ = a.parkModelStop(ctx, s, r, reason)
			}
			return
		}
		boundary, _, started := a.prepareTurnStartedReason(s.ID, true, false, daemonDeliveryID(d))
		if !started {
			return
		}
		d.Generation = boundary.Generation
		r.ContinueGeneration = boundary.Generation
		if a.modelStops.save(ctx, r) != nil {
			a.cancelTurnStarted(boundary)
			return
		}
		a.mirrorModelStop(s, r)
		if a.deliveries.update(ctx, d) != nil {
			a.cancelTurnStarted(boundary)
			return
		}
		if !a.sendGuardedModelContinue(s, d, r) {
			a.cancelTurnStarted(boundary)
			_ = a.parkModelStop(ctx, s, r, "failed")
		}
		return
	}
	switch res.Outcome {
	case wire.DeliverWritten, wire.DeliverDelivered:
		if d.Generation == "" || res.Generation != d.Generation {
			return
		}
		d.State = "done"
	case wire.DeliverFailed, wire.DeliverWaiting, wire.DeliverNotConfirmed:
		// An advisory waiting from an old/broken daemon is terminal for this source.
		d.State = "failed"
	default:
		return
	}
	d.Outcome, d.Reason = res.Outcome, res.Reason
	d.Revision++
	if wasPending {
		if a.deliveries.update(ctx, d) != nil {
			return
		}
	} else {
		var changed bool
		if d.State == "failed" && res.Outcome == wire.DeliverFailed {
			changed, err = a.deliveries.finishWrittenFailure(ctx, d)
		} else {
			changed, err = a.deliveries.refine(ctx, d)
		}
		if err != nil || !changed {
			return
		}
	}
	a.broadcastDeliveryResult(d, res)
	a.emitDeliveryEvent(d)
	if d.State == "failed" {
		reason := res.Reason
		if res.Outcome == wire.DeliverNotConfirmed {
			reason = wire.DeliverNotConfirmed
		}
		if reason == "" {
			reason = "failed"
		}
		_ = a.parkModelStop(ctx, s, r, reason)
	} else {
		a.modelStopForgetWake(s.ID)
	}
}
func (a *App) registerModelStops(s *schedule.Scheduler) {
	h, err := s.Register(schedule.Spec{Name: "model.stop.continue", Every: time.Minute, IdleMax: 8 * time.Minute, Timeout: 30 * time.Second, Scope: schedule.Local, Budget: schedule.Budget{Reads: 600, Writes: 240, Tx: 120, RowsWritten: 480}}, a.runModelStops)
	if err != nil {
		panic(err)
	}
	a.modelStopRuntime.mu.Lock()
	a.modelStopRuntime.handle = h
	a.modelStopRuntime.mu.Unlock()
	// Recover identities once at startup; continuing rows are only reconciled.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := a.modelStops.active(ctx)
	if err != nil {
		panic(fmt.Errorf("recover model stop schedule: %w", err))
	}
	for _, r := range rows {
		at := a.modelStopNow()
		if r.AutoContinue.State == "scheduled" && r.AutoContinue.NextAt != nil {
			at = *r.AutoContinue.NextAt
		}
		a.modelStopWake(r.SessionID, at)
	}
}

func (a *App) clearModelStopInput(ctx context.Context, s Session) error {
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	r, ok, err := a.modelStops.get(ctx, owner, s.ID)
	if err != nil || !ok {
		return err
	}
	if r.Code == wire.ModelStopCodeLogin || r.Code == wire.ModelStopCodeQuota {
		return nil
	}
	if r.Class == "" && r.AutoContinue.Count == 0 {
		return nil
	}
	r.Class, r.Code, r.Excerpt, r.At, r.NativeTurn, r.DeliveryID, r.ContinueGeneration = "", "", "", "", "", "", ""
	r.Limit, r.ResumeAt, r.RecoveredAt = "", "", ""
	r.AutoContinue = wire.ModelStopAutoContinue{}
	if err = a.modelStops.save(ctx, r); err != nil {
		return err
	}
	a.mirrorModelStop(s, r)
	a.modelStopForgetWake(s.ID)
	return nil
}

func (a *App) dropModelStop(ctx context.Context, s Session) error {
	a.modelStopRuntime.policy.Lock()
	defer a.modelStopRuntime.policy.Unlock()
	a.modelStopForgetWake(s.ID)
	a.modelStopRuntime.mu.Lock()
	delete(a.modelStopRuntime.keyboard, s.ID)
	delete(a.modelStopRuntime.held, s.ID)
	delete(a.modelStopRuntime.stopped, s.ID)
	a.modelStopRuntime.mu.Unlock()
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	return a.modelStops.drop(ctx, owner, s.ID)
}
