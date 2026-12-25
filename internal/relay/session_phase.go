package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

var phaseFrameRegistry = wire.DSRFrames()

var errNativeUnderRelayTurn = errors.New("relay turn already running")

var phaseErrorCodes = func() map[string]struct{} {
	out := make(map[string]struct{})
	for _, code := range wire.DSRErrorCodes() {
		out[code] = struct{}{}
	}
	return out
}()

// phaseEvent describes facts and commands at the relay lifecycle boundary.
type phaseEvent uint8

const (
	phaseAccepted phaseEvent = iota
	phaseStarted
	phaseStartFailed
	phaseInputAccepted
	phaseTurnStarted
	phaseTurnSucceeded
	phaseTurnFailed
	phaseProcessExited
	phaseUpgrade
	phaseResume
	phaseRevive
	phaseCancel
	phaseClose
)

// phaseTransition determines the lifecycle state only. Delivery, cancellation,
// upgrade drain and notifications are performed by the event's caller.
// The violation flag distinguishes an invalid turn fact from an idempotent event.
func phaseTransition(current wire.SessionPhaseValue, event phaseEvent) (next wire.SessionPhaseValue, violation bool) {
	next = current
	switch current {
	case "":
		if event == phaseAccepted {
			next = wire.PhasePreparing
		}
	case wire.PhasePreparing:
		switch event {
		case phaseStarted:
			next = wire.PhaseReady
		case phaseStartFailed, phaseProcessExited, phaseClose:
			next = wire.PhaseEnded
		case phaseTurnStarted, phaseTurnSucceeded, phaseTurnFailed:
			violation = true
		}
	case wire.PhaseReady:
		switch event {
		case phaseTurnStarted:
			next = wire.PhaseTurnRunning
		case phaseTurnSucceeded, phaseTurnFailed:
			violation = true
		case phaseProcessExited, phaseClose:
			next = wire.PhaseEnded
		}
	case wire.PhaseTurnRunning:
		switch event {
		case phaseTurnSucceeded:
			next = wire.PhaseReady
		case phaseTurnFailed:
			next = wire.PhaseTurnFailed
		case phaseProcessExited, phaseClose:
			next = wire.PhaseEnded
		}
	case wire.PhaseTurnFailed:
		switch event {
		case phaseTurnStarted:
			next = wire.PhaseTurnRunning
		case phaseTurnSucceeded, phaseTurnFailed:
			violation = true
		case phaseProcessExited, phaseClose:
			next = wire.PhaseEnded
		}
	case wire.PhaseEnded:
		if event == phaseResume || event == phaseRevive {
			next = wire.PhasePreparing
		}
	}
	return next, violation
}

// applyPhase is the only writer of the authoritative phase and its transitional
// running mirror. Connectivity is represented independently by SuspendedAt.
func applyPhase(s *Session, event phaseEvent) bool {
	if s.Phase == "" && event != phaseAccepted {
		phase, _ := phaseTransition("", phaseAccepted)
		if s.EndedAt != nil {
			phase, _ = phaseTransition(phase, phaseProcessExited)
		} else {
			phase, _ = phaseTransition(phase, phaseStarted)
		}
		s.Phase = phase
	}
	phase, violation := phaseTransition(s.Phase, event)
	if violation {
		return false
	}
	if s.Phase == wire.PhaseEnded && phase == wire.PhasePreparing {
		s.ResumeFailure = ""
		s.PhaseGeneration = ""
		if event == phaseResume {
			s.RunID = uuid.NewString()
		}
	}
	s.Phase = phase
	if phase == wire.PhaseEnded {
		s.BackgroundShells = 0
	}
	s.Running = phase.Running()
	if phase != wire.PhaseTurnRunning {
		s.PhaseWaitStartedAt, s.PhaseWaitNotifiedAt = nil, nil
	}
	if phase != wire.PhaseTurnFailed {
		s.PhaseFailure = nil
	}
	s.PhaseWaiting = phase == wire.PhaseTurnRunning && s.PhaseWaitStartedAt != nil
	return true
}

// Old snapshots and test fixtures may predate phase. Normalize them at the
// repository boundary using the same rule as the migration.
func normalizeSessionPhase(s *Session) {
	if s.Phase == "" {
		wasRunning := s.Running
		applyPhase(s, phaseAccepted)
		if wasRunning && s.EndedAt == nil {
			applyPhase(s, phaseStarted)
		} else {
			applyPhase(s, phaseProcessExited)
		}
		return
	}
	s.Running = s.Phase.Running()
	s.PhaseWaiting = s.Phase == wire.PhaseTurnRunning && s.PhaseWaitStartedAt != nil
}

func phaseOnSessionStarted(s, previous *Session) {
	if previous == nil || previous.EndedAt != nil {
		s.RunID = uuid.NewString()
		s.PhaseLegacy = true
		applyPhase(s, phaseAccepted)
	} else {
		prior := *previous
		normalizeSessionPhase(&prior)
		s.Phase = prior.Phase
		s.RunID, s.PhaseLegacy = prior.RunID, prior.PhaseLegacy
		s.PhaseGeneration, s.PhaseFailure = prior.PhaseGeneration, prior.PhaseFailure
		s.PhaseWaitStartedAt, s.PhaseWaitNotifiedAt = prior.PhaseWaitStartedAt, prior.PhaseWaitNotifiedAt
		if prior.Phase == wire.PhaseTurnFailed {
			s.Code = prior.Code
		}
	}
	applyPhase(s, phaseStarted)
}

// phaseRunAccepts applies the negotiated capability at the input boundary.
// Legacy producers must not smuggle a run id into a legacy lifecycle.
func phaseRunAccepts(s Session, runID string) bool {
	if s.PhaseLegacy {
		return runID == ""
	}
	return runID != "" && runID == s.RunID
}

// Read the lifecycle identity from the raw envelope so a legacy decoder must
// not silently accept a newer frame which carries an unexpected runId.
func phaseFrameRunID(f wire.Frame) string {
	var payload struct {
		RunID json.RawMessage `json:"runId"`
	}
	if json.Unmarshal(f.Payload, &payload) != nil {
		return "\x00"
	}
	if payload.RunID == nil {
		return ""
	}
	var id string
	if json.Unmarshal(payload.RunID, &id) != nil || id == "" {
		return "\x00"
	}
	return id
}

func phaseCanStartTurn(s Session) bool {
	return s.Phase == wire.PhaseReady || s.Phase == wire.PhaseTurnFailed || (s.Phase == "" && s.Running)
}

// phaseCanSupersedeTurn：legacy 会话在一轮进行中，用户的独立回车可以起新一代际顶替当前轮。
// 只给用户亲手按下的回车用；队列投递、成员提醒这类程序化入口仍然排在本轮之后（契约 E4），不走这条。
func phaseCanSupersedeTurn(s Session) bool {
	return s.PhaseLegacy && s.Phase == wire.PhaseTurnRunning
}

func phaseTurnMatches(s Session, generation string) bool {
	if s.Phase == wire.PhaseTurnRunning && s.PhaseGeneration != "" && generation != "" && s.PhaseGeneration != generation {
		phaseRejectedEvents.WithLabelValues("generation_mismatch").Inc()
		return false
	}
	return true
}

// phaseEndedAccepts 列出 ended（吸收态，I6）之后仍要接受的两类事实。它们是 PH 之前就有的行为，
// 契约「运行模式（R1）」明确 phaseOnSessionStarted 的现状不改，丢掉它们会让老 daemon 的重启与对账细化整条失效：
//   - 旧 daemon（legacy，帧里没有 runId）用同一个会话编号重启：session.started 开启新的生命周期，
//     由 phaseOnSessionStarted 按 previous.EndedAt 另起 runId；带 runId 的运行没有这条口子；
//   - relay 合成的结束（重连对账、daemon 重启等，见 syntheticSessionEndCode）之后补到的真实 session.done，
//     用来细化 code / resumable（DoneDurable 的 refined）；真实终态之后的 done 仍按吸收态丢弃。
func phaseEndedAccepts(s Session, typ wire.Type) bool {
	switch typ {
	case wire.TypeSessionStarted:
		return s.PhaseLegacy
	case wire.TypeSessionDone:
		return syntheticSessionEndCode(s.Code)
	}
	return false
}

// phaseFrameAllowed must run before accepting a daemon lifecycle fact into
// durable history. Late facts are acknowledged and discarded by the caller.
func (a *App) phaseFrameAllowed(machineID, sessionID, runID string, typ wire.Type) bool {
	return a.phaseFrameVerdict(machineID, sessionID, runID, typ) == ""
}

func (a *App) phaseFrameVerdict(machineID, sessionID, runID string, typ wire.Type) string {
	s, exists := a.sessions.Get(sessionID)
	if !exists {
		if typ == wire.TypeSessionStarted && runID == "" {
			return ""
		}
		return "unknown_session"
	}
	reason := ""
	switch {
	case s.MachineID != machineID:
		reason = "machine_mismatch"
	case s.PhaseLegacy && runID != "":
		reason = "legacy_run_id"
	case !s.PhaseLegacy && runID == "":
		reason = "missing_run_id"
	case !phaseRunAccepts(s, runID):
		reason = "run_mismatch"
	case s.Phase == wire.PhaseEnded && !phaseEndedAccepts(s, typ):
		reason = "ended"
	}
	if reason != "" {
		phaseRejectedEvents.WithLabelValues(reason).Inc()
		// J16: 诊断丢弃只走计数器与结构化日志，不进平台审计。
		a.log.Warn("relay: 丢弃不属于当前对话生命周期的事件",
			zap.String("machine", machineID), zap.String("session", sessionID), zap.String("run", runID), zap.String("event", string(typ)), zap.String("reason", reason))
	}
	return reason
}

type sessionStartedAdmission uint8

const (
	startedAdmit sessionStartedAdmission = iota
	startedACKDrop
	startedNACK
	startedKillThenACK
)

// admitSessionStartedLocked runs with both the machine and session lifecycle locks held.
func (a *App) admitSessionStartedLocked(machineID string, ev wire.SessionStarted, runID string) sessionStartedAdmission {
	s, found := a.sessions.Get(ev.SessionID)
	if !found {
		archived, ok, err := a.sessions.GetArchived(context.Background(), ev.SessionID)
		if err != nil {
			a.log.Warn("relay: 无法核对重挂的对话是否已归档", zap.String("session", ev.SessionID), zap.Error(err))
			return startedACKDrop
		}
		if ok {
			if archived.MachineID == machineID {
				a.log.Warn("relay: 已归档的对话又报了 session.started，下发 kill", zap.String("session", ev.SessionID), zap.String("machine", machineID))
				return startedKillThenACK
			}
			return startedACKDrop
		}
	}
	reason := a.phaseFrameVerdict(machineID, ev.SessionID, runID, wire.TypeSessionStarted)
	if runID != "" && ev.AwaitReady && (reason == "ended" || reason == "run_mismatch") {
		return startedNACK
	}
	if reason != "" && reason != "ended" {
		return startedACKDrop
	}
	if found && a.endedLeftoverStarted(machineID, s) {
		a.log.Warn("relay: 已结束且没有在途继续的会话又报了 session.started，下发 kill 清掉本机残留",
			zap.String("machine", machineID), zap.String("session", ev.SessionID), zap.String("run", runID))
		return startedKillThenACK
	}
	if reason == "" {
		return startedAdmit
	}
	return startedACKDrop
}

func (a *App) endedLeftoverStarted(machineID string, s Session) bool {
	return s.MachineID == machineID && s.EndedAt != nil && s.PendingResumeRequestID == "" &&
		(a.resumeInflight == nil || !a.resumeInflight.active(s.ID))
}

// prepareSession creates the authoritative pre-spawn state. The caller holds
// the machine admission lock, and sends the start only after this write.
func (s *SessionStore) prepareSession(start wire.SessionStart, legacy bool) (Session, bool, error) {
	id := start.RequestedSessionID
	if id == "" {
		return Session{}, false, fmt.Errorf("missing session id")
	}
	parsed, err := uuid.Parse(strings.TrimPrefix(id, "s_"))
	if !strings.HasPrefix(id, "s_") || err != nil || id != "s_"+parsed.String() {
		return Session{}, false, fmt.Errorf("invalid session id")
	}
	lock := s.sessionWriteLock(id)
	lock.Lock()
	defer lock.Unlock()
	if existing, ok := s.Get(id); ok {
		if existing.Phase == wire.PhasePreparing && existing.MachineID == start.MachineID && existing.StartedBy == start.StartedBy {
			return existing, false, nil
		}
		return Session{}, false, fmt.Errorf("session already exists")
	}
	now := s.now()
	snap := Session{
		ID: id, MachineID: start.MachineID, Agent: start.Agent, Vendor: wire.VendorOf(start.Agent),
		Workspace: start.Workspace, StartedBy: start.StartedBy, Kind: start.Kind,
		Transport: start.Transport, ActionProjectID: start.ActionProjectID,
		ActionWorkOrderID: start.ActionWorkOrderID, ActionRole: start.ActionRole,
		ActionAttempt: start.ActionAttempt, RunID: uuid.NewString(), PhaseLegacy: legacy,
		StartedAt: now, UpdatedAt: now,
	}
	applyPhase(&snap, phaseAccepted)
	if err := s.repo.SaveSession(snap); err != nil {
		return Session{}, false, err
	}
	stampPhaseAt(nil, &snap, now)
	s.mu.Lock()
	s.sessions[id] = &snap
	s.mu.Unlock()
	return snap, true, nil
}

func isDaemonGeneration(generation string) bool {
	return strings.HasPrefix(generation, wire.DaemonGenerationPrefix)
}

// transitionPhase serializes lifecycle changes with other durable writes for
// the same session. A failed repository write never publishes a new phase.
func (s *SessionStore) transitionPhase(sessionID string, event phaseEvent, code, generation string, failure *wire.TurnFailure) (Session, bool, error) {
	lock := s.sessionWriteLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	s.mu.RLock()
	current, ok := s.sessions[sessionID]
	if !ok {
		s.mu.RUnlock()
		return Session{}, false, fmt.Errorf("session not found")
	}
	snap := *current
	s.mu.RUnlock()
	// 一轮进行中又来 turn.started：同代际重复不迁移阶段；带 runId 的会话拒绝不同代际。
	// legacy 下，原生开轮不顶替带代际的 relay 轮；其余不同代际仍可顶替，例如用户在终端再次回车。
	supersede := false
	if event == phaseTurnStarted && snap.Phase == wire.PhaseTurnRunning && snap.PhaseGeneration != generation {
		if !snap.PhaseLegacy {
			phaseRejectedEvents.WithLabelValues("overlapping_turn").Inc()
			return snap, false, fmt.Errorf("turn already running")
		}
		// daemon 收到 relay 代际后会把在开的原生轮并入，以 relay 代际报结束。
		// 若送达未写入，relay 自己结束所签发的轮。
		if snap.PhaseGeneration != "" && isDaemonGeneration(generation) && !isDaemonGeneration(snap.PhaseGeneration) {
			return snap, false, errNativeUnderRelayTurn
		}
		supersede = true
	}
	previous := snap.Phase
	if !applyPhase(&snap, event) {
		phaseRejectedEvents.WithLabelValues("invalid_transition").Inc()
		if event == phaseTurnStarted {
			return snap, false, fmt.Errorf("turn cannot start in current phase")
		}
		return snap, false, nil
	}
	if snap.Phase == previous && !supersede {
		return snap, false, nil
	}
	if event == phaseTurnFailed {
		snap.Code = code
		snap.PhaseFailure = safePhaseFailure(failure)
	} else if event == phaseTurnStarted || event == phaseTurnSucceeded {
		snap.Code = ""
		snap.PhaseFailure = nil
	}
	if event == phaseTurnStarted {
		snap.PhaseGeneration = generation
		if snap.Blocked && snap.PhaseWaitStartedAt == nil {
			now := s.now()
			snap.PhaseWaitStartedAt = &now
		}
	}
	if snap.Phase != wire.PhaseTurnRunning {
		snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt = nil, nil
	}
	snap.PhaseWaiting = snap.Phase == wire.PhaseTurnRunning && snap.PhaseWaitStartedAt != nil
	snap.UpdatedAt = s.now()
	if err := s.saveSession(snap); err != nil {
		return Session{}, false, err
	}
	s.mu.Lock()
	if current := s.sessions[sessionID]; current != nil {
		if snap.Phase == wire.PhaseEnded {
			snap.BackgroundShells = 0
		}
		commitPhaseStamp(current, &snap, s.now())
		current.Phase, current.Running = snap.Phase, snap.Running
		if current.Phase == wire.PhaseEnded {
			current.BackgroundShells = 0
		}
		current.Code, current.UpdatedAt = snap.Code, snap.UpdatedAt
		current.PhaseGeneration, current.PhaseFailure = snap.PhaseGeneration, snap.PhaseFailure
		current.PhaseWaitStartedAt, current.PhaseWaitNotifiedAt = snap.PhaseWaitStartedAt, snap.PhaseWaitNotifiedAt
		current.PhaseWaiting = snap.PhaseWaiting
		if event == phaseTurnStarted && s.onWork != nil {
			s.onWork(current.MachineID, snap.UpdatedAt)
		}
	}
	s.mu.Unlock()
	return snap, true, nil
}

// Never copy arbitrary provider data or diagnostic messages into the snapshot.
func safePhaseFailure(in *wire.TurnFailure) *wire.TurnFailure {
	if in == nil {
		return nil
	}
	out := &wire.TurnFailure{Code: in.Code, Model: textx.TruncRunes(redact.String(in.Model), 80), Detail: textx.TruncRunes(redact.String(in.Detail), 2000)}
	var data wire.FailureData
	if json.Unmarshal(in.Data, &data) != nil || data.Failure == nil {
		return out
	}
	data.Failure.Code = textx.TruncRunes(redact.String(data.Failure.Code), 64)
	data.Failure.RequestID = textx.TruncRunes(redact.String(data.Failure.RequestID), 160)
	encoded, err := json.Marshal(data)
	if err == nil {
		out.Data = encoded
	}
	return out
}

func (a *App) transitionAndPublish(sessionID string, event phaseEvent, code, generation string, failure *wire.TurnFailure) error {
	_, changed, err := a.sessions.transitionPhase(sessionID, event, code, generation, failure)
	if err != nil || !changed {
		return err
	}
	return a.publishCurrentPhase(sessionID)
}

func (a *App) publishCurrentPhase(sessionID string) error {
	s, ok := a.sessions.Get(sessionID)
	if !ok {
		return fmt.Errorf("session not found")
	}
	if _, registered := phaseFrameRegistry[wire.TypeSessionPhase]; !registered {
		return fmt.Errorf("session phase frame is not registered")
	}
	code := ""
	if s.Phase == wire.PhaseEnded || s.Phase == wire.PhaseTurnFailed {
		code = textx.TruncRunes(redact.String(s.Code), 64)
	}
	shells := s.BackgroundShells
	if conn, online := a.hub.DaemonConn(s.MachineID); online && !conn.sessionShellsCap {
		shells = 0
	}
	// 帧的 at = 该会话阶段最近一次变化的时刻，与快照里的 phaseAt 是同一个值。
	at := s.PhaseAt
	if at == 0 {
		at = a.sessions.now().UnixMilli()
	}
	f, err := wire.NewFrame(wire.TypeSessionPhase, wire.SessionPhase{
		SessionID: s.ID, RunID: s.RunID, Phase: s.Phase,
		Waiting:          s.PhaseWaiting,
		BackgroundShells: shells, TurnOpen: s.TurnOpen,
		Generation:       s.PhaseGeneration, Code: code, Failure: s.PhaseFailure, At: at,
	})
	if err != nil {
		return err
	}
	a.broadcastSessionEvent(s.ID, f)
	return nil
}

func turnDoneSucceeded(ev wire.TurnDone) bool {
	return ev.Failure == nil && ev.ModelStop == nil && (ev.Code == "" || ev.Code == "completed" || ev.Code == "success")
}

func (a *App) phaseTurnDone(event wire.TurnDone) error {
	kind, code, failure := phaseTurnSucceeded, event.Code, event.Failure
	if event.Code == wire.TurnDoneCodeNoAgentTurn {
		code, failure = "", nil
	} else {
		// 账号无法使用模型时附上原生诊断，兼容只有结束码的旧 daemon。
		if failure == nil && event.Code == wire.DSRErrorModelNotAvailableForAccount && (event.Model != "" || event.Detail != "") {
			failure = &wire.TurnFailure{Model: event.Model, Detail: event.Detail}
		}
		_, registeredError := phaseErrorCodes[event.Code]
		if event.Failure != nil || event.ModelStop != nil || (event.Code != "" && event.Code != "completed" && event.Code != "success" && event.Code != "cancelled") {
			kind = phaseTurnFailed
		}
		if event.Failure != nil && !registeredError {
			code = ""
		}
	}
	// 排着的换权限在状态迁移之前就把消息存住。
	permission := a.permissionTurnEnding(event.SessionID)
	err := a.transitionAndPublish(event.SessionID, kind, code, event.Generation, failure)
	// 等下面的出队记到占位上之后才开始换。
	defer a.permissionTurnEnded(permission, err)
	if err == nil {
		a.wakePhaseDrain(event.SessionID)
		a.wakeSessionDeliveries(event.SessionID)
		// 排队条出队只在这里（I2）：跟着会话阶段的这一轮结束走，不靠对话记录的轮边界、不靠轮询。
		// 这里不持 deliveryLanes，可以进排队锁（I3）。
		a.stagedOnTurnDone(event)
		a.groupOnTurnDone(event.SessionID, event.Generation)
	}
	return err
}

// SetBackgroundShells updates volatile telemetry used by the automatic upgrade hold, never lifecycle state.
func (s *SessionStore) SetBackgroundShells(id string, n int) bool {
	if n < 0 {
		return false
	}
	if n > 99 {
		n = 99
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil || sess.EndedAt != nil || sess.SuspendedAt != nil || sess.BackgroundShells == n {
		return false
	}
	next := *sess
	if n > sess.BackgroundShells && s.onWork != nil {
		s.onWork(sess.MachineID, s.now())
	}
	next.BackgroundShells = n
	stampPhaseAt(sess, &next, s.now())
	sess.PhaseAt = next.PhaseAt
	sess.BackgroundShells = n
	return true
}

// SetTurnOpen records, for display only, that the conversation transcript has a turn in progress
// while no turn is running in the authoritative phase. It never changes the phase.
func (s *SessionStore) SetTurnOpen(id string, open bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[id]
	if sess == nil || sess.EndedAt != nil || sess.SuspendedAt != nil {
		return false
	}
	open = open && sess.Phase != wire.PhaseTurnRunning
	if sess.TurnOpen == open {
		return false
	}
	next := *sess
	next.TurnOpen = open
	stampPhaseAt(sess, &next, s.now())
	sess.PhaseAt, sess.TurnOpen = next.PhaseAt, open
	return true
}

// commitPhaseStamp 是结束、挂起、接回、重新打开与阶段迁移共用的一处：把 snap 的阶段时刻记到 current，
// 并收掉 TurnOpen——离开过或换了阶段，先前那一轮就不能再当作还在跑。只有「准备中 → 就绪」例外：
// 启动时带的第一句话在就绪之前就开了轮。须在改写 current 的 Phase / SuspendedAt 之前调用。
func commitPhaseStamp(current, snap *Session, now time.Time) {
	snap.TurnOpen = current.TurnOpen && current.SuspendedAt == nil && snap.SuspendedAt == nil &&
		current.Phase == wire.PhasePreparing && snap.Phase == wire.PhaseReady
	stampPhaseAt(current, snap, now)
	current.PhaseAt, current.TurnOpen = snap.PhaseAt, snap.TurnOpen
}

// stampPhaseAt 在 Phase / PhaseWaiting / BackgroundShells / TurnOpen 任一与 before 不同时，给 after 记下新的 PhaseAt：
// max(now 毫秒, before.PhaseAt+1)，同一会话严格递增，同一毫秒内连变两次也分得出先后。
// 都没变就沿用 before.PhaseAt。before 为 nil 视为全新会话。
func stampPhaseAt(before, after *Session, now time.Time) {
	var prev Session
	if before != nil {
		prev = *before
	}
	if after.Phase != prev.Phase || after.PhaseWaiting != prev.PhaseWaiting || after.BackgroundShells != prev.BackgroundShells || after.TurnOpen != prev.TurnOpen {
		after.PhaseAt = max(now.UnixMilli(), prev.PhaseAt+1)
		return
	}
	after.PhaseAt = prev.PhaseAt
}
