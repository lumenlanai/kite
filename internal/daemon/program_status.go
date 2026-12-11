package daemon

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/mod/semver"

	"github.com/lumenlanai/kite/wire"
)

const (
	programStatusSource      = "program-status"
	programStatusHookSilence = 2 * time.Minute
	maxProgramStatusSequence = 4096
)

type programStatusSpec struct {
	query      bool
	minVersion string
	app        string
	states     []string
	kinds      []string
}

func (spec programStatusSpec) enabled(version string) bool {
	if len(spec.states) == 0 || !envBool("KITE_DAEMON_PROGRAM_STATUS", true) {
		return false
	}
	return spec.minVersion == "" || version != "" && semver.Compare(version, "v"+spec.minVersion) >= 0
}

type programStatusReport struct {
	state, kind, app, id, message string
	query, reset                  bool
}

type programStatusScanner struct {
	parser   uint8
	body     []byte
	overflow bool
}

const (
	programStatusText uint8 = iota
	programStatusEsc
	programStatusOSC
	programStatusOSCEsc
)

// feed handles one PTY chunk. OSC sequences may span any number of reads.
func (s *programStatusScanner) feed(chunk []byte, emit func(programStatusReport)) {
	finishOSC := func(terminatorBytes int) {
		if !s.overflow && 2+len(s.body)+terminatorBytes <= maxProgramStatusSequence {
			if r, ok := parseProgramStatus(string(s.body)); ok {
				emit(r)
			}
		}
		s.body = s.body[:0]
		s.overflow = false
		s.parser = programStatusText
	}
	for _, b := range chunk {
		if b == '\x18' || b == '\x1a' {
			s.body = s.body[:0]
			s.overflow = false
			s.parser = programStatusText
			continue
		}
		switch s.parser {
		case programStatusText:
			if b == '\x1b' {
				s.parser = programStatusEsc
			}
		case programStatusEsc:
			switch b {
			case ']':
				s.parser = programStatusOSC
			case 'c':
				emit(programStatusReport{reset: true})
				s.parser = programStatusText
			case '\x1b':
			default:
				s.parser = programStatusText
			}
		case programStatusOSC:
			switch b {
			case '\a':
				finishOSC(1)
			case '\x1b':
				s.parser = programStatusOSCEsc
			default:
				if len(s.body) < maxProgramStatusSequence-3 {
					s.body = append(s.body, b)
				} else {
					s.overflow = true
				}
			}
		case programStatusOSCEsc:
			if b == '\\' {
				finishOSC(2)
			} else {
				s.body = s.body[:0]
				s.overflow = false
				s.parser = programStatusText
				switch b {
				case ']':
					s.parser = programStatusOSC
				case 'c':
					emit(programStatusReport{reset: true})
				case '\x1b':
					s.parser = programStatusEsc
				}
			}
		}
	}
}

var (
	programStatusValue = regexp.MustCompile(`^[A-Za-z0-9_.,+/=\-]*$`)
	programStatusID    = regexp.MustCompile(`^[A-Za-z0-9_.+\-]{1,32}(/[A-Za-z0-9_.+\-]{1,32})*$`)
	programStatusApp   = regexp.MustCompile(`^[A-Za-z0-9_.+\-]{1,32}$`)
)

func parseProgramStatus(osc string) (programStatusReport, bool) {
	if osc == "133;A" || strings.HasPrefix(osc, "133;A;") {
		return programStatusReport{reset: true}, true
	}
	body, ok := strings.CutPrefix(osc, "7501;")
	if !ok {
		return programStatusReport{}, false
	}
	if body == "?" {
		return programStatusReport{query: true}, true
	}
	fields := map[string]string{}
	for pair := range strings.SplitSeq(body, ":") {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if len(key) > 16 {
			return programStatusReport{}, false
		}
		switch key {
		case "state", "kind", "app", "id", "msg", "title":
			if programStatusValue.MatchString(value) {
				fields[key] = value
			} else if key == "id" {
				// A malformed child ID must never be mistaken for a root report.
				return programStatusReport{}, false
			}
		}
	}
	report := programStatusReport{state: fields["state"], kind: fields["kind"], app: fields["app"], id: fields["id"]}
	if _, hasID := fields["id"]; hasID && (len(report.id) > 128 || strings.Count(report.id, "/") >= 8 ||
		!programStatusID.MatchString(report.id)) {
		return programStatusReport{}, false
	}
	switch report.state {
	case "idle", "working", "blocked", "done", "error", "clear":
	default:
		return programStatusReport{}, false
	}
	if !programStatusApp.MatchString(report.app) {
		report.app = ""
	}
	if report.state != "blocked" || !slices.Contains([]string{"permission", "question", "auth"}, report.kind) {
		report.kind = ""
	}
	for _, field := range []struct {
		key                    string
		encodedMax, decodedMax int
	}{
		{"msg", 2732, 2048},
		{"title", 256, 192},
	} {
		value := fields[field.key]
		if len(value) > field.encodedMax {
			return programStatusReport{}, false
		}
		encoding := base64.RawStdEncoding
		if strings.HasSuffix(value, "=") {
			encoding = base64.StdEncoding
		}
		data, err := encoding.DecodeString(value)
		if err != nil || len(data) > field.decodedMax || !utf8.Valid(data) || strings.ContainsFunc(string(data), unicode.IsControl) {
			return programStatusReport{}, false
		}
		if field.key == "msg" {
			report.message = strings.Map(func(r rune) rune {
				if unicode.Is(unicode.Bidi_Control, r) {
					return -1
				}
				return r
			}, string(data))
		}
	}
	return report, true
}

type statusTransition uint8

const (
	statusOpen statusTransition = 1 << iota
	statusClose
	statusBlock
	statusUnblock
	statusFail
)

type statusArbiter struct {
	mu                           sync.Mutex
	lastHookAt, hookTurnClosedAt time.Time
	rootState, rootKind          string
	sawRoot                      bool
	localTurns                   uint64
}

func (a *statusArbiter) noteHook(now time.Time, closed bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastHookAt = now
	if closed {
		a.hookTurnClosedAt = now
	}
}

func (a *statusArbiter) covers(spec programStatusSpec, state, kind string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sawRoot && slices.Contains(spec.states, state) &&
		(state != "blocked" || slices.Contains(spec.kinds, kind))
}

func (a *statusArbiter) claimPromptID(pending, runID string) string {
	if pending != "" {
		return pending
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.localTurns++
	return fmt.Sprintf("native:osc7501:%s:%d", runID, a.localTurns)
}

func (a *statusArbiter) apply(spec programStatusSpec, report programStatusReport, hookOpen, hookClose, hookBlock bool, now time.Time) statusTransition {
	a.mu.Lock()
	defer a.mu.Unlock()
	if report.id != "" || report.query {
		return 0
	}
	if report.reset || report.state == "clear" {
		a.rootState, a.rootKind, a.sawRoot = "", "", false
		return 0
	}
	if !slices.Contains(spec.states, report.state) || (report.app != "" && report.app != spec.app) ||
		(report.state == "blocked" && !slices.Contains(spec.kinds, report.kind)) {
		return 0
	}
	before, beforeKind := a.rootState, a.rootKind
	a.rootState, a.rootKind, a.sawRoot = report.state, report.kind, true
	if before == report.state && beforeKind == report.kind {
		return 0
	}
	silent := a.lastHookAt.IsZero() || now.Sub(a.lastHookAt) >= programStatusHookSilence
	switch report.state {
	case "working":
		if !a.hookTurnClosedAt.IsZero() && !now.After(a.hookTurnClosedAt) {
			return 0
		}
		if before == "blocked" && (!hookBlock || silent) {
			return statusUnblock
		}
		if (before == "idle" || before == "done") && (!hookOpen || silent) {
			return statusOpen
		}
	case "idle", "done":
		if (!hookClose || silent) && before == "blocked" {
			return statusUnblock | statusClose
		}
		if (!hookClose || silent) && before == "working" {
			return statusClose
		}
	case "blocked":
		if (before == "working" || before == "blocked") && (!hookBlock || silent) {
			return statusBlock
		}
	case "error":
		if before == "working" && (!hookClose || silent) {
			return statusFail
		}
	}
	return 0
}

func (s *ptySession) noteProgramStatusDelivery(res wire.TermDelivered) {
	if len(s.tty.programStatus.states) != 0 && res.Generation == "" && res.Outcome == wire.DeliverDelivered &&
		res.DeliveryID != "" && !strings.HasPrefix(res.Via, "command") {
		s.programStatusPrompt.Store(&res.DeliveryID)
	}
}

func (s *ptySession) replyProgramStatusQuery() {
	spec := s.tty.programStatus
	states := strings.Join(spec.states, ",")
	kinds := strings.Join(spec.kinds, ",")
	reply := []byte("\x1b]7501;?:states=" + states + ":kinds=" + kinds + "\x1b\\")
	p := s.sup
	p.mu.Lock()
	if p.sessions[s.sessionID] != s || s.closed.Load() {
		p.mu.Unlock()
		return
	}
	latch := p.tuiOutcomeLatchLocked(s.sessionID)
	p.mu.Unlock()
	latch.mu.Lock()
	defer latch.mu.Unlock()
	if s.closed.Load() {
		return
	}
	// Use the same write boundary as user input without advancing the epoch.
	_, _ = s.backend().Write(reply)
}

func (s *ptySession) observeProgramStatus(report programStatusReport) {
	if s.codexProto.Load() != nil {
		return // the native protocol owns lifecycle and permission states
	}
	spec := s.tty.programStatus
	hooks := s.tty.hooks.events
	now := time.Now()
	hookBlock := hooks.blockedPermission != "" || hooks.blockedQuestion != "" || hooks.notification != ""
	if report.state == "blocked" {
		switch report.kind {
		case "permission":
			hookBlock = hooks.blockedPermission != "" || hooks.notification != ""
		case "question":
			hookBlock = hooks.blockedQuestion != ""
		case "auth":
			hookBlock = false
		}
	}
	transition := s.programStatus.apply(spec, report, false, hooks.stop != "", hookBlock, now)
	source, vendor := programStatusSource, s.convVendor
	if transition&statusUnblock != 0 {
		s.sup.setTUIBlocked(s.sessionID, vendor, false, "", source, "", 0)
	}
	if transition&statusOpen != 0 {
		pending := ""
		if id := s.programStatusPrompt.Swap(nil); id != nil {
			pending = *id
		}
		promptID := s.programStatus.claimPromptID(pending, s.lifecycleRunID)
		s.sup.openNativeTurn(s.sessionID, promptID, now.UnixMilli(), source)
	}
	if transition&statusBlock != 0 {
		message := tuiSummaryText(secretText(s.sessionID, report.message), 200)
		tool := report.kind
		switch report.kind {
		case "permission":
			tool = "approval"
		case "question":
			tool = "request_user_input"
		}
		s.sup.setTUIBlocked(s.sessionID, vendor, true, tool, source, message, 0)
	}
	if transition&(statusClose|statusFail) != 0 {
		code := "completed"
		if transition&statusFail != 0 {
			code = "agent_program_error"
		}
		s.sup.reportTUITurnDone(s.sessionID, vendor, tuiCompletionRecord{
			EventID:      programStatusSource + ":" + now.Format(time.RFC3339Nano),
			Code:         code,
			Source:       source,
			ObservedAtMs: now.UnixMilli(),
		})
	}
}
