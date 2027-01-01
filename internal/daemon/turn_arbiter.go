package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

var turnTerminalDuplicates = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kite_daemon_turn_terminal_duplicate_total",
	Help: "Terminal candidates suppressed because their generation already has a terminal outcome.",
}, []string{"vendor"})

var nativeTurnOpens = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kite_daemon_native_turn_open_total",
	Help: "Native turn opening evidence by source and result.",
}, []string{"vendor", "source", "result"})

func init() { prometheus.MustRegister(turnTerminalDuplicates, nativeTurnOpens) }

// turnArbiter owns terminal publication. Its mutex spans publication and commit:
// failed durable appends remain retryable, while concurrent candidates cannot win twice.
type turnArbiter struct {
	mu                       sync.Mutex
	sessionID, vendor, runID string
	path                     string
	sequence                 uint64
	loadErr                  error
	seen                     map[string]struct{}
	pending                  map[string]wire.Frame
	pendingKinds             map[string]FactKind
	started                  map[string]struct{}
	begun                    map[string]struct{}
	nativeEvents             map[string]string
	retiredRuns              map[string]struct{}
	held                     bool // R3: an upgrade drain has the arbiter; no new turn boundary may open
	openGen, openPrompt      string
	enterGen                 string
	enterConfirmed           bool
	closedPrompts            []string
	lastTerminalAt           int64
	// closing: completions that took their generation but have not settled yet, keyed by
	// generation. Opening evidence of such a turn that arrives late must not open another one.
	closing map[string]closingTurn
	// backgroundLive: the last accepted turn ended with native background work still running
	// (Claude Code Stop background_tasks). The agent resumes on its own when that work finishes,
	// so the session is not idle for an upgrade drain even though no turn is open.
	backgroundLive bool
	onShells       func(int, string, string)
	link           turnLink // nil without a RelayLink
	stop           <-chan struct{}
	retryDelay     time.Duration
	emit           func(wire.Frame) bool
	log            *zap.Logger
}

var _ TurnArbiter = (*turnArbiter)(nil)

// turnLink is the RelayLink's record of each session's current turn. The arbiter calls it while
// holding its own lock, so the record and the open turn change together; lock order is arbiter, turnMu.
type turnLink interface {
	// keepTurnGeneration stops a late native turn.started from replacing generation until released.
	keepTurnGeneration(sessionID, generation string) func()
	dropTurnGeneration(sessionID string)
}

// turnLinkHooks is what RelayLink injects into the supervisor about a session's current turn.
type turnLinkHooks struct {
	captureTurnGeneration func(string) string
	turnLink              turnLink
}

// SetTurnLink is set once during RelayLink construction, before any session.
func (p *ProcSupervisor) SetTurnLink(link turnLink) { p.turnLink = link }

func (l *RelayLink) keepTurnGeneration(sessionID, generation string) func() {
	l.turnMu.Lock()
	defer l.turnMu.Unlock()
	if l.keptTurn == nil {
		l.keptTurn = make(map[string]string)
	}
	l.keptTurn[sessionID] = generation
	return func() {
		l.turnMu.Lock()
		defer l.turnMu.Unlock()
		delete(l.keptTurn, sessionID)
	}
}

func (l *RelayLink) dropTurnGeneration(sessionID string) {
	l.turnMu.Lock()
	defer l.turnMu.Unlock()
	delete(l.latestTurn, sessionID)
}

// closingTurn identifies a pending completion: by its prompt, or by the time it was observed
// when the completion carries no prompt identity.
type closingTurn struct {
	promptID string
	atMs     int64
}

// errArbiterHeldForUpgrade rejects every entry that would open a new turn
// boundary while an upgrade drain holds the arbiter. observe is exempt: a turn
// that already began must still be able to end.
var errArbiterHeldForUpgrade = errors.New("turn arbiter held for daemon upgrade")

func (s *acpSession) noteArbiterRPCFailure(rpcErr *acp.Error) {
	if s.turn == nil || rpcErr == nil {
		return
	}
	s.turn.rpcFailure = &wire.TurnFailure{Code: rpcErr.Code, Message: rpcErr.Message, Data: append(json.RawMessage(nil), rpcErr.Data...)}
}

func isTurnArbiterEvent(typ wire.Type) bool { return typ == wire.TypeTurnStarted }

func turnArbiterEventSessionID(frame wire.Frame) (string, error) {
	var started wire.TurnStarted
	if err := frame.Decode(&started); err != nil {
		return "", err
	}
	if started.SessionID == "" || started.Generation == "" {
		return "", errors.New("turn.started requires session and generation")
	}
	return started.SessionID, nil
}

func (p *ProcSupervisor) sessionTurnArbiter(sessionID, vendor string) *turnArbiter {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.turnArbiters == nil {
		p.turnArbiters = make(map[string]*turnArbiter)
	}
	a := p.turnArbiters[sessionID]
	if a == nil {
		if vendor == "" {
			vendor = wire.VendorOf(p.sessMeta[sessionID].vendor)
		}
		a = newTurnArbiter(sessionID, vendor, p.deliveryDir(sessionID), p.emitTerminal, p.log)
		if p.ctx != nil {
			a.stop = p.ctx.Done()
		}
		a.onShells = func(n int, run, generation string) { p.reportStoppedShells(sessionID, n, run, generation) }
		a.link = p.turnLink
		p.turnArbiters[sessionID] = a
	}
	return a
}

func (a *turnArbiter) currentRun() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runID
}

// A source retry after durable success is settled even though Observe rejects
// the duplicate. This lets the existing PTY append retry loop terminate.
func (a *turnArbiter) observeOrCommitted(fact Fact, promptID ...string) turnObservation {
	prompt := ""
	if len(promptID) > 0 {
		prompt = promptID[0]
	}
	result := a.observePrompt(fact, prompt)
	if result == turnAccepted {
		return result
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, committed := a.seen[fact.RunID+"\x00"+fact.Generation]; committed {
		return turnAccepted
	}
	return result
}

func (a *turnArbiter) rejectionReason(fact Fact) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loadErr != nil {
		return "state_unavailable"
	}
	if fact.RunID != a.runID {
		return "stale_run"
	}
	if _, known := a.begun[fact.RunID+"\x00"+fact.Generation]; !known {
		return "unknown_generation"
	}
	return "invalid_terminal"
}

// Void-emitter sources must retain the candidate until its durable append succeeds.
// Rejected facts and committed duplicates settle immediately; only append failure retries.
func (a *turnArbiter) observeUntilSettled(fact Fact) bool {
	for {
		result := a.observe(fact)
		if result != turnAppendFailed {
			return result == turnAccepted || result == turnDuplicate
		}
		delay := a.retryDelay
		if delay <= 0 {
			delay = 200 * time.Millisecond
		}
		timer := time.NewTimer(delay)
		select {
		case <-a.stop:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func newTurnArbiter(sessionID, vendor, stateDir string, emit func(wire.Frame) bool, log *zap.Logger) *turnArbiter {
	a := &turnArbiter{sessionID: sessionID, vendor: vendor, emit: emit, log: log, seen: make(map[string]struct{}), pending: make(map[string]wire.Frame), pendingKinds: make(map[string]FactKind), started: make(map[string]struct{}), begun: make(map[string]struct{}), nativeEvents: make(map[string]string), closing: make(map[string]closingTurn), retiredRuns: make(map[string]struct{})}
	a.lastTerminalAt = time.Now().UnixMilli()
	if stateDir != "" {
		a.path = filepath.Join(stateDir, "turn-generation.json")
		b, err := os.ReadFile(a.path)
		if err == nil {
			a.loadErr = json.Unmarshal(b, &a.sequence)
			if a.loadErr == nil && a.sequence == 0 {
				a.loadErr = errors.New("invalid persisted native generation watermark")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			a.loadErr = err
		}
	}
	return a
}

func (a *turnArbiter) Begin(runID, generation string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held {
		return errArbiterHeldForUpgrade
	}
	if a.loadErr != nil {
		return a.loadErr
	}
	if generation == "" {
		return errors.New("turn boundary requires a generation")
	}
	if err := a.acceptRunLocked(runID); err != nil {
		return err
	}
	a.openLocked(runID, generation)
	return nil
}

// register accepts a turn the relay opened and has the link record it in the same critical section.
// Unlike Begin it also accepts during an upgrade drain: the message is already being written, and
// HoldIdle checks again. A generation that has ended is not opened again.
func (a *turnArbiter) register(runID, generation string, record func()) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.acceptRunLocked(runID); err != nil {
		return err
	}
	if _, ended := a.seen[runID+"\x00"+generation]; ended {
		return errors.New("turn boundary has already ended")
	}
	a.openLocked(runID, generation)
	record()
	return nil
}

func (a *turnArbiter) openLocked(runID, generation string) {
	// A native turn whose completion is still pending keeps its record, so it can be reported.
	if _, ending := a.closing[a.openGen]; !ending && strings.HasPrefix(a.openGen, "d:") && a.openGen != generation {
		delete(a.begun, runID+"\x00"+a.openGen)
		delete(a.started, runID+"\x00"+a.openGen)
	}
	a.openGen = generation
	a.begun[runID+"\x00"+generation] = struct{}{}
}

func (a *turnArbiter) ArmEnterTurn(runID, gen string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loadErr != nil || a.runID != runID || a.openGen != gen {
		return false
	}
	a.enterGen, a.enterConfirmed = gen, false
	return true
}

func (a *turnArbiter) ConfirmEnterTurn(runID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runID != runID {
		return ""
	}
	a.enterConfirmed = true
	return a.enterGen
}

func (a *turnArbiter) DropEnterTurn(gen string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.enterGen == gen {
		a.enterGen, a.enterConfirmed = "", false
	}
}

// OpenNative reserves a durable generation only for fresh native prompt evidence.
func (a *turnArbiter) OpenNative(runID, promptID string, atMs int64) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if atMs <= a.lastTerminalAt {
		return "", false, nil
	}
	for _, turn := range a.closing {
		if turn.promptID != "" && turn.promptID == promptID || turn.promptID == "" && atMs <= turn.atMs {
			return "", false, nil
		}
	}
	return a.openNativeLocked(runID, promptID)
}

// OpenNativeTurn 按原生轮编号开轮（codex 协议的 turn/started）：同一连接上 turn/completed 一定先于下一个
// turn/started 到达，所以不比时间，只按编号判重（规格 YN）。
func (a *turnArbiter) OpenNativeTurn(runID, turnID string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.openNativeLocked(runID, turnID)
}

// OpenStatusTurn opens from a program status report. Such a report has no identity of its own and
// may be the late "working" of the turn whose completion is still pending, so it opens nothing then;
// a genuinely new turn is opened by the prompt identity its transcript or tool evidence carries.
func (a *turnArbiter) OpenStatusTurn(runID, promptID string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.closing) > 0 {
		return "", false, nil
	}
	return a.openNativeLocked(runID, promptID)
}

func (a *turnArbiter) openNativeLocked(runID, promptID string) (string, bool, error) {
	if a.openGen != "" || promptID == "" {
		return "", false, nil
	}
	for _, closed := range a.closedPrompts {
		if closed == promptID {
			return "", false, nil
		}
	}
	generation, err := a.nativeGenerationLocked(runID)
	if err != nil {
		return "", false, err
	}
	a.openGen, a.openPrompt = generation, promptID
	frame, err := wire.NewFrame(wire.TypeTurnStarted, wire.TurnStarted{RunID: runID, SessionID: a.sessionID, Generation: generation})
	if err != nil {
		return generation, false, err
	}
	if a.emit == nil || !a.emit(frame) {
		return generation, false, errors.New("native turn start append failed")
	}
	a.started[runID+"\x00"+generation] = struct{}{}
	return generation, true, nil
}

func (a *turnArbiter) acceptRunLocked(runID string) error {
	if a.loadErr != nil {
		return a.loadErr
	}
	if a.held && a.runID != runID {
		return errArbiterHeldForUpgrade
	}
	if a.runID != "" && runID == "" {
		return errors.New("turn boundary lost run identity")
	}
	if _, retired := a.retiredRuns[runID]; retired {
		return errors.New("turn boundary belongs to a retired run")
	}
	if a.runID != "" && a.runID != runID {
		a.retiredRuns[a.runID] = struct{}{}
		a.openGen, a.openPrompt = "", ""
		a.enterGen, a.enterConfirmed = "", false
		clear(a.closing)
		a.dropLinkTurnLocked()
	}
	a.runID = runID
	return nil
}

func (a *turnArbiter) dropLinkTurnLocked() {
	if a.link != nil {
		a.link.dropTurnGeneration(a.sessionID)
	}
}

func (p *ProcSupervisor) acceptArbiterInput(in AcceptedInput, vendor string) error {
	a := p.sessionTurnArbiter(in.SessionID, vendor)
	if in.Generation != "" {
		return a.Begin(in.RunID, in.Generation)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acceptRunLocked(in.RunID)
}

func (l *RelayLink) acceptArbiterTurnStarted(started wire.TurnStarted, record func()) {
	if l.sup == nil {
		record()
		return
	}
	a := l.sup.sessionTurnArbiter(started.SessionID, "")
	runID := started.RunID
	if runID == "" {
		runID = a.currentRun()
	}
	if err := a.register(runID, started.Generation, record); err != nil && l.log != nil {
		l.log.Warn("turn boundary rejected", zap.Error(err))
	}
}

func (a *turnArbiter) NativeGeneration(runID string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nativeGenerationLocked(runID)
}

// captureNativeCompletion gives a completion its generation and marks that turn as closing in
// the same critical section; the caller releases the mark with forgetClosing once it settles.
func (a *turnArbiter) captureNativeCompletion(runID, eventID, generation string, stable bool, turn closingTurn) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := runID + "\x00" + eventID
	if stable {
		if existing, ok := a.nativeEvents[key]; ok {
			a.closing[existing] = turn
			return existing, nil
		}
	}
	if a.runID != runID {
		return "", errors.New("native completion belongs to a stale run")
	}
	if generation == "" {
		if strings.HasPrefix(a.openGen, "d:") {
			generation = a.openGen
		}
	}
	if generation == "" {
		var err error
		generation, err = a.nativeGenerationLocked(runID)
		if err != nil {
			return "", err
		}
	} else {
		a.begun[runID+"\x00"+generation] = struct{}{}
	}
	if stable {
		a.nativeEvents[key] = generation
	}
	a.closing[generation] = turn
	return generation, nil
}

func (a *turnArbiter) forgetClosing(generation string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.closing, generation)
}

func (a *turnArbiter) nativeGenerationLocked(runID string) (string, error) {
	if a.held {
		return "", errArbiterHeldForUpgrade
	}
	if a.loadErr != nil {
		return "", a.loadErr
	}
	if a.runID != "" && a.runID != runID {
		return "", errors.New("native turn belongs to a stale run")
	}
	if a.path == "" {
		return "", errors.New("native generation requires persistent state")
	}
	if a.sequence == math.MaxUint64 {
		return "", errors.New("native generation exhausted")
	}
	next := a.sequence + 1
	generation, err := wire.DaemonGeneration(a.sessionID, next)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(a.path), 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(a.path), ".turn-generation-")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	b, _ := json.Marshal(next)
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, a.path)
	}
	if err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		dir, openErr := os.Open(filepath.Dir(a.path))
		if openErr != nil {
			a.loadErr = openErr
			return "", openErr
		}
		err = dir.Sync()
		closeErr = dir.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			a.loadErr = err
			return "", err
		}
	}
	// Reserve before exposing the ID, including when a later output append fails.
	a.sequence, a.runID = next, runID
	a.begun[runID+"\x00"+generation] = struct{}{}
	return generation, nil
}

// holdIdle takes the arbiter for an upgrade drain when no turn can still be in
// flight for runID: no unpersisted terminal candidate, and no generation that
// began without a terminal outcome. The hold is a flag, never a lock kept across
// steps; release clears it.
func (a *turnArbiter) holdIdle(runID string) (release func(), idle bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.held || !a.idleLocked(runID) {
		return nil, false
	}
	a.held = true
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.held = false
			a.mu.Unlock()
		})
	}, true
}

// stillIdle reports whether no relay turn was registered since holdIdle.
func (a *turnArbiter) stillIdle(runID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.idleLocked(runID)
}

func (a *turnArbiter) idleLocked(runID string) bool {
	if a.loadErr != nil || a.runID != runID || len(a.pending) > 0 || a.backgroundLive {
		return false
	}
	prefix := runID + "\x00"
	for key := range a.begun {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if _, terminal := a.seen[key]; !terminal {
			return false
		}
	}
	return true
}

type turnObservation uint8

const (
	turnRejected turnObservation = iota
	turnAccepted
	turnDuplicate
	turnAppendFailed
)

func (a *turnArbiter) Observe(fact Fact) bool { return a.observe(fact) == turnAccepted }

func (a *turnArbiter) observe(fact Fact) turnObservation {
	return a.observePrompt(fact, "")
}

func (a *turnArbiter) observePrompt(fact Fact, promptID string) turnObservation {
	a.mu.Lock()
	defer a.mu.Unlock()
	noAgent := fact.Code == wire.TurnDoneCodeNoAgentTurn
	if a.loadErr != nil || fact.SessionID != a.sessionID || fact.Generation == "" || fact.RunID != a.runID {
		return a.rejectTurnLocked(fact)
	}
	key := fact.RunID + "\x00" + fact.Generation
	if _, duplicate := a.seen[key]; duplicate {
		turnTerminalDuplicates.WithLabelValues(a.vendor).Inc()
		if a.log != nil {
			a.log.Info("duplicate terminal candidate", zap.String("session", a.sessionID), zap.String("generation", fact.Generation), zap.String("vendor", a.vendor))
		}
		return turnDuplicate
	}
	if _, known := a.begun[key]; !known {
		return a.rejectTurnLocked(fact)
	}
	if noAgent && !a.enterTurnCommittableLocked(fact.Generation) {
		return turnRejected
	}
	code := fact.Code
	switch fact.Kind {
	case FactTurnSucceeded:
		if code == "" {
			code = fact.StopReason
		}
		if code == "" {
			code = "completed"
		}
	case FactTurnInterrupted:
		code = "cancelled"
	case FactTurnFailed, FactExited:
		if code == "" {
			// J13: an unclassified native ACP error is a failed turn even
			// while the process remains alive. Only the arbiter supplies this code.
			if fact.Kind == FactTurnFailed && fact.Source == "vendor" {
				code = "agent_error"
			} else {
				if fact.Failure != nil || fact.Source != "process" || (fact.Exit == nil && fact.Kind != FactExited && fact.StopReason != "timeout") {
					return turnRejected
				}
				code = "agent_error"
			}
		}
	default:
		return turnRejected
	}
	unknownACP := code == "agent_error" && fact.Kind == FactTurnFailed && fact.Source == "vendor"
	if code == "agent_error" && !unknownACP && (fact.Failure != nil || fact.Source != "process" || (fact.Exit == nil && fact.Kind != FactExited && fact.StopReason != "timeout")) {
		return turnRejected
	}
	failure := terminalWireFailure(a.sessionID, fact.Failure)
	if unknownACP {
		failure = terminalUnknownFailure(a.sessionID, fact.Failure)
	}
	done := wire.TurnDone{RunID: fact.RunID, SessionID: a.sessionID, Generation: fact.Generation, Code: code, Message: fact.Text, Failure: failure, Usage: fact.Usage}
	if c := fact.Completion; c != nil {
		done.TotalCostUsd, done.ContextWindow, done.ContextUsed = c.TotalCostUsd, c.ContextWindow, c.ContextUsed
		done.Background, done.ModelStop = c.Background, c.ModelStop
		if c.WakeupPending {
			done.Background = withWakeupTask(c.Background)
		}
		done.Model, done.Detail = c.Model, c.Detail
	}
	frame, err := wire.NewFrame(wire.TypeTurnDone, done)
	if err != nil || a.emit == nil {
		return turnRejected
	}
	if first, pending := a.pending[key]; pending {
		if !bytes.Equal(first.Payload, frame.Payload) {
			turnTerminalDuplicates.WithLabelValues(a.vendor).Inc()
			if a.log != nil {
				a.log.Info("terminal candidate lost to the reserved first candidate", zap.String("session", a.sessionID), zap.String("generation", fact.Generation), zap.String("vendor", a.vendor))
			}
			return turnDuplicate
		}
		frame = first
	} else if !noAgent {
		a.pending[key] = frame
		a.pendingKinds[key] = fact.Kind
	}
	if fact.RunID != "" {
		if _, alreadyStarted := a.started[key]; !alreadyStarted {
			started, err := wire.NewFrame(wire.TypeTurnStarted, wire.TurnStarted{RunID: fact.RunID, SessionID: fact.SessionID, Generation: fact.Generation})
			if err != nil {
				return turnRejected
			}
			// A relay turn opened after this one is still open: this start is a late report.
			if open := a.openGen; open != "" && open != fact.Generation && !strings.HasPrefix(open, "d:") && a.link != nil {
				defer a.link.keepTurnGeneration(a.sessionID, open)()
			}
			if !a.emit(started) {
				return turnAppendFailed
			}
			a.started[key] = struct{}{}
		}
	}
	if fact.transport == wire.SessionTransportACP && done.Usage != nil {
		at := fact.At
		if at.IsZero() {
			at = time.Now().UTC()
		}
		usage, err := wire.NewFrame(wire.TypeSessionUsage, wire.SessionUsage{
			SessionID: a.sessionID, NativeSessionID: a.sessionID,
			EventID: "turn:" + fact.RunID + ":" + fact.Generation,
			Kind:    "message", Source: "daemon.turn", Model: fact.usageModel, Usage: done.Usage, At: at,
		})
		if err == nil {
			_ = a.emit(usage)
		}
	}
	if !a.emit(frame) {
		return turnAppendFailed
	}
	a.seen[key] = struct{}{}
	delete(a.pending, key)
	delete(a.pendingKinds, key)
	a.settleTerminalLocked(fact, noAgent)
	if a.openGen == "" || a.openGen == fact.Generation {
		for _, prompt := range []string{a.openPrompt, promptID} {
			if prompt != "" {
				known := false
				for _, closed := range a.closedPrompts {
					if closed == prompt {
						known = true
						break
					}
				}
				if !known {
					a.closedPrompts = append(a.closedPrompts, prompt)
				}
			}
		}
		if len(a.closedPrompts) > 256 {
			a.closedPrompts = a.closedPrompts[len(a.closedPrompts)-256:]
		}
		if !noAgent {
			a.noteTerminalAtLocked(fact.At)
		}
		a.openGen, a.openPrompt = "", ""
	}
	return turnAccepted
}

// hasLiveBackground reports whether a turn ended with background work that has not
// finished. An entry with an unknown status counts as running: closing a session that
// is still working loses the work, waiting only delays the upgrade.
func hasLiveBackground(tasks []wire.BackgroundTask) bool {
	for _, task := range tasks {
		if backgroundFinished(task.Status) {
			continue
		}
		return true
	}
	return false
}

// The terminal writer enforces the wire boundary even when an adapter supplies
// an unfiltered diagnostic error. Only the recognized provider fields leave the machine.
func terminalWireFailure(sessionID string, failure *wire.TurnFailure) *wire.TurnFailure {
	if failure == nil {
		return nil
	}
	out := &wire.TurnFailure{Code: failure.Code}
	var data wire.FailureData
	if json.Unmarshal(failure.Data, &data) != nil || data.Failure == nil {
		return out
	}
	f := *data.Failure
	f.Code = secretText(sessionID, f.Code)
	f.RequestID = secretText(sessionID, f.RequestID)
	if f.Status < 100 || f.Status > 599 {
		f.Status = 0
	}
	if f.ProviderRetryAfterMs < 0 {
		f.ProviderRetryAfterMs = 0
	}
	out.Data, _ = json.Marshal(wire.FailureData{Failure: &f})
	return out
}

// Keep the JSON-RPC structure required by J13, after the secret egress has
// masked message and every nested string value. Never mutate the source fact.
func terminalUnknownFailure(sessionID string, failure *wire.TurnFailure) *wire.TurnFailure {
	if failure == nil {
		return nil
	}
	safe := *failure
	safe.Message = secretText(sessionID, failure.Message)
	safe.Data = terminalFailureData(sessionID, failure.Data)
	data, err := json.Marshal(&safe)
	if err != nil {
		return &wire.TurnFailure{Code: failure.Code}
	}
	return &wire.TurnFailure{Code: failure.Code, Data: data}
}

func terminalFailureData(sessionID string, data json.RawMessage) json.RawMessage {
	if len(data) == 0 || !json.Valid(data) {
		return nil
	}
	if !secretEgressActive() {
		return data
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	changed := false
	var mask func(any) any
	mask = func(v any) any {
		switch x := v.(type) {
		case string:
			masked := secretText(sessionID, x)
			changed = changed || masked != x
			return masked
		case []any:
			for i := range x {
				x[i] = mask(x[i])
			}
		case map[string]any:
			for key := range x {
				x[key] = mask(x[key])
			}
		}
		return v
	}
	value = mask(value)
	if !changed {
		return data // J17: preserve byte order, whitespace and escapes without a hit.
	}
	out, _ := json.Marshal(value)
	return out
}

func (p *ProcSupervisor) bindArbiterStart(sessionID, vendor string, cmd wire.SessionStart) error {
	return p.bindArbiterRun(sessionID, vendor, cmd.RunID, cmd.RequestID)
}

// bindArbiterRun switches the session's arbiter to the run the relay assigned.
// It takes only the arbiter locks: callers must not hold p.mu.
func (p *ProcSupervisor) bindArbiterRun(sessionID, vendor, runID, requestID string) error {
	err := p.acceptArbiterInput(AcceptedInput{SessionID: sessionID, RunID: runID}, vendor)
	if err != nil {
		p.emitSessionErrorForRequest(requestID, sessionID, "start_failed", "", "")
	}
	return err
}

func (p *ProcSupervisor) bindArbiterResume(sessionID, vendor, runID string) error {
	a := p.sessionTurnArbiter(sessionID, vendor)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loadErr != nil {
		return a.loadErr
	}
	if a.held && a.runID != runID {
		return errArbiterHeldForUpgrade
	}
	if _, retired := a.retiredRuns[runID]; retired {
		return errors.New("turn boundary belongs to a retired run")
	}
	if a.runID != "" && a.runID != runID {
		a.retiredRuns[a.runID] = struct{}{}
	}
	a.openGen, a.openPrompt, a.backgroundLive = "", "", false
	a.enterGen, a.enterConfirmed = "", false
	clear(a.pending)
	clear(a.pendingKinds)
	clear(a.closing)
	a.dropLinkTurnLocked()
	a.runID = runID
	return nil
}

// A native blocked proof can invalidate an unpersisted successful completion,
// as in the existing PTY arbitration. It cannot revoke a concrete failure winner.
func (a *turnArbiter) abandonPendingCompletion(fact Fact) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Released here, before the caller lets the barrier pass: this completion will not be reported.
	delete(a.closing, fact.Generation)
	if fact.Kind != FactTurnSucceeded {
		return
	}
	key := fact.RunID + "\x00" + fact.Generation
	if a.pendingKinds[key] == FactTurnSucceeded {
		delete(a.pending, key)
		delete(a.pendingKinds, key)
	}
}

func backgroundFinished(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done", "failed", "killed", "stopped", "cancelled", "canceled":
		return true
	}
	return false
}
func liveShellCount(tasks []wire.BackgroundTask) int {
	n := 0
	for _, task := range tasks {
		kind := strings.ToLower(strings.TrimSpace(task.Type))
		if (kind == "shell" || kind == "local_bash") && !backgroundFinished(task.Status) {
			n++
		}
	}
	if n > 99 {
		n = 99
	}
	return n
}
