package daemon

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/wire"
)

var claudeShellFooterRE = regexp.MustCompile(`(?:^|\s·\s)(\d{1,2}) shells?(?:\s|$)`)

func claudeFooterShells(lines []visLine) (int, bool) {
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i].text), "❯") {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if !isHorizontalRule(lines[j].text) {
				continue
			}
			for k := j + 1; k < len(lines) && k <= j+3; k++ {
				footer := strings.TrimSpace(lines[k].text)
				if footer == "" {
					continue
				}
				if m := claudeShellFooterRE.FindStringSubmatch(footer); m != nil {
					n, _ := strconv.Atoi(m[1])
					return n, true
				}
				return 0, true
			}
			return 0, false
		}
		return 0, false
	}
	return 0, false
}

func (s *ptySession) maybeReportShells(screens ...[]byte) {
	if s.sup == nil || !s.sup.shellsEnabled.Load() || wire.VendorOf(s.convVendor) != "claude-code" {
		return
	}
	var screen []byte
	if len(screens) > 0 {
		screen = screens[0]
	} else {
		screen = s.menuScreen()
	}
	n, ok := claudeFooterShells(splitVisibleLines(screen))
	if !ok {
		return
	}
	arb := s.sup.sessionTurnArbiter(s.sessionID, "claude-code")
	arb.mu.Lock()
	run, generation, ready := arb.runID, arb.openGen, arb.openGen == ""
	arb.mu.Unlock()
	s.shellMu.Lock()
	defer s.shellMu.Unlock()
	if ready && n > s.backgroundShells {
		return
	}
	s.reportShellsLocked(n, run, generation, false)
}

func (s *ptySession) reportShellsLocked(n int, run, generation string, force bool) {
	if n > 99 {
		n = 99
	}
	changed := s.backgroundShells != n || s.shellRunID != run
	s.backgroundShells, s.shellRunID, s.shellGeneration = n, run, generation
	if !s.sup.shellsEnabled.Load() || (!changed && !force) {
		return
	}
	f, err := wire.NewFrame(wire.TypeSessionShells, wire.SessionShells{SessionID: s.sessionID, RunID: run, Generation: generation, Shells: n, At: time.Now().UnixMilli()})
	if err == nil && s.sup.emit != nil {
		s.sup.emit(f)
	}
}

func (p *ProcSupervisor) reportStoppedShells(id string, n int, run, generation string) {
	p.mu.Lock()
	sess, _ := p.sessions[id].(*ptySession)
	p.mu.Unlock()
	if sess == nil || wire.VendorOf(sess.convVendor) != "claude-code" {
		return
	}
	sess.shellMu.Lock()
	defer sess.shellMu.Unlock()
	sess.reportShellsLocked(n, run, generation, false)
}

func (p *ProcSupervisor) resendShells() {
	if p == nil || !p.shellsEnabled.Load() {
		return
	}
	p.mu.Lock()
	var sessions []*ptySession
	for _, candidate := range p.sessions {
		if s, ok := candidate.(*ptySession); ok && wire.VendorOf(s.convVendor) == "claude-code" {
			sessions = append(sessions, s)
		}
	}
	p.mu.Unlock()
	for _, s := range sessions {
		// Refresh the footer after offline output before replaying the current value.
		s.maybeReportShells()
		s.shellMu.Lock()
		s.reportShellsLocked(s.backgroundShells, s.shellRunID, s.shellGeneration, true)
		s.shellMu.Unlock()
	}
}
