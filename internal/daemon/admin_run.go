package daemon

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/wire"
)

const (
	adminPasswordTimeout = 180 * time.Second
	adminStopTimeout     = 10 * time.Second
	adminOutputLimit     = 64 << 10
	adminTailLimit       = 8 << 10
	adminTailRetention   = 10 * time.Minute
	adminResyncRetention = 30 * time.Minute
	adminReplayRetention = 24 * time.Hour
	// adminInputQueue bounds keystroke frames waiting for the terminal's own writer.
	adminInputQueue = 64
)

type adminRunner struct {
	mu            sync.Mutex
	cfg           *Config
	bootID        string
	emit          func(wire.Frame)
	sudoPath      string
	shellPath     string
	pamDir        string
	inspect       func(*Config, string, string, string) wire.AdminRunAvailability
	now           func() time.Time
	afterFunc     func(time.Duration, func()) *time.Timer
	linked        bool
	active        *adminProc
	pendingStart  *wire.AdminRunStart
	startedRunIDs map[string]time.Time
	finished      map[string]*adminFinished
}

type adminFinished struct {
	state wire.AdminRunState
	ended time.Time
}

type adminProc struct {
	request    wire.AdminRunRequest
	id         string
	trial      bool
	master     *os.File
	in         io.Writer   // keystroke sink, written only by writeInput
	inputQ     chan []byte // keystrokes handed from the link reader to writeInput
	timeout    time.Duration
	prompt     string
	marker     []byte
	promptTail []byte
	markerTail []byte
	output     []byte
	afterBytes int
	seq        int64
	promptSeen bool
	inputOpen  bool
	running    bool
	stopState  wire.AdminRunStateName
	stopPhase  string
	stopReason string
	timer      *time.Timer
	done       chan struct{}
}

func newAdminRunner(cfg *Config, bootID string, emit func(wire.Frame)) *adminRunner {
	return &adminRunner{
		cfg: cfg, bootID: bootID, emit: emit, sudoPath: adminSudo, shellPath: adminShell, pamDir: "/etc/pam.d",
		inspect: adminAvailability, now: time.Now, afterFunc: time.AfterFunc,
		startedRunIDs: map[string]time.Time{}, finished: map[string]*adminFinished{},
	}
}

func (r *adminRunner) availability() *wire.AdminRunAvailability {
	v := r.inspect(r.cfg, r.sudoPath, r.shellPath, r.pamDir)
	return &v
}

func adminPrompt(locale string) string {
	return agenttext.T(agenttext.Normalize(locale), "admin_run.prompt", nil)
}

func (r *adminRunner) prepare(req wire.AdminRunPrepare) {
	if !wire.ValidAdminRunID(req.RunID) || req.Initiator != "agent" && req.Initiator != "web" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.linked {
		return
	}
	if r.active != nil {
		r.sendState(wire.AdminRunState{RunID: req.RunID, State: wire.AdminRunFailed, Reason: "daemon_busy"})
		return
	}
	if available := r.availability(); !available.Available {
		r.complete(req.RunID, req.Request, wire.AdminRunState{State: wire.AdminRunFailed, Reason: available.Reason})
		return
	}
	t, derived, err := deriveAdminTemplate(req.Request, req.Initiator)
	if err != nil {
		r.complete(req.RunID, req.Request, wire.AdminRunState{State: wire.AdminRunFailed, Reason: adminTemplateReason(err)})
		return
	}
	r.send(wire.TypeAdminRunPrepared, wire.AdminRunPrepared{
		RunID: req.RunID, Display: adminDisplay(t, derived, adminPrompt(req.Locale)),
		Fingerprint: adminArgvFingerprint(t, derived), TimeoutSeconds: int(t.timeout / time.Second),
		NoPasswordTrial: t.noPasswordTrial,
	})
}

func (r *adminRunner) start(req wire.AdminRunStart) {
	if !wire.ValidAdminRunID(req.RunID) || req.Mode != "interactive" && req.Mode != "trial" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.linked {
		return
	}
	r.prune()
	if r.active != nil {
		if r.active.id == req.RunID && r.active.stopReason == "closed" {
			r.pendingStart = &req
		} else if r.active.id != req.RunID {
			r.sendState(wire.AdminRunState{RunID: req.RunID, State: wire.AdminRunFailed, Reason: "daemon_busy"})
		}
		return
	}
	if _, seen := r.startedRunIDs[req.RunID]; seen {
		r.sendState(wire.AdminRunState{RunID: req.RunID, State: wire.AdminRunStale})
		return
	}
	if _, seen := r.finished[req.RunID]; seen {
		r.sendState(wire.AdminRunState{RunID: req.RunID, State: wire.AdminRunStale})
		return
	}
	trial := req.Mode == "trial"
	initiator := ""
	if trial {
		initiator = "agent"
	}
	t, derived, err := deriveAdminTemplate(req.Request, initiator)
	if err != nil || trial && !t.noPasswordTrial || !r.availability().Available ||
		adminArgvFingerprint(t, derived) != req.Fingerprint {
		r.complete(req.RunID, req.Request, wire.AdminRunState{State: wire.AdminRunStale})
		return
	}
	prompt := adminPrompt(req.Locale)
	expected := ""
	if !trial {
		account, err := user.Current()
		if err != nil || account.Username == "" {
			r.complete(req.RunID, req.Request, wire.AdminRunState{State: wire.AdminRunFailed, Reason: "no_prompt"})
			return
		}
		expected = strings.ReplaceAll(prompt, "%p", account.Username)
	}
	nonce := ids.RandomHex(16)
	argv := buildAdminArgv(t, derived, prompt, nonce, trial)
	master, cmd, err := startAdminPTY(argv, r.sudoPath, req.Cols, req.Rows)
	if err != nil {
		r.complete(req.RunID, req.Request, wire.AdminRunState{State: wire.AdminRunFailed, Reason: "no_prompt"})
		return
	}
	p := &adminProc{
		id: req.RunID, request: req.Request, trial: trial, master: master, in: master, inputQ: make(chan []byte, adminInputQueue), timeout: t.timeout,
		prompt: expected, marker: []byte("\x1b]7799;kite-admin;" + nonce + "\a"), done: make(chan struct{}),
	}
	r.active = p
	if trial {
		r.arm(p, p.timeout, "run")
	} else {
		r.sendState(wire.AdminRunState{RunID: p.id, State: wire.AdminRunAwaitingPassword})
		r.arm(p, adminPasswordTimeout, "password")
	}
	go r.waitProcess(p, cmd)
	go r.writeInput(p)
}

// writeInput is the terminal's own writer. A PTY write has no deadline, so it never runs on
// the link reader, which also answers pings. A failed or short write fails the run; done is
// closed on every exit, so the writer never outlives its run.
func (r *adminRunner) writeInput(p *adminProc) {
	for {
		select {
		case data := <-p.inputQ:
			r.mu.Lock()
			in := p.in
			r.mu.Unlock()
			n, err := in.Write(data)
			if err == nil && n < len(data) {
				err = io.ErrShortWrite
			}
			clear(data)
			if err != nil {
				r.mu.Lock()
				if r.active == p {
					r.stop(p, wire.AdminRunFailed, "password", "input_write")
				}
				r.mu.Unlock()
			}
		case <-p.done:
			return
		}
	}
}

func (r *adminRunner) input(runID string, data []byte) {
	if !wire.ValidAdminRunID(runID) || len(data) == 0 || len(data) > 256 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.active
	if !r.linked || p == nil || p.id != runID || !p.inputOpen || p.running || p.stopState != "" ||
		!echoOffNow(p.master) {
		return
	}
	if idx := bytes.IndexAny(data, "\r\n"); idx >= 0 {
		data = data[:idx+1]
		p.inputOpen = false
	}
	select {
	case p.inputQ <- bytes.Clone(data):
	default:
		// The terminal stopped reading: fail the run with an explicit reason instead of
		// blocking the link reader.
		r.stop(p, wire.AdminRunFailed, "password", "input_backlog")
	}
}

func (r *adminRunner) resize(req wire.AdminResize) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.active; r.linked && p != nil && p.id == req.RunID && p.stopState == "" {
		_ = resizeAdminPTY(p.master, req.Cols, req.Rows)
	}
}

func (r *adminRunner) attach(req wire.AdminAttach) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p := r.active; r.linked && p != nil && p.id == req.RunID && p.stopState == "" {
		r.forwardOutput(p, p.output, true)
	}
}

func (r *adminRunner) cancel(req wire.AdminRunCancel) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.active
	if p == nil || p.id != req.RunID {
		return
	}
	if req.Reason == "closed" && p.running {
		return
	}
	switch req.Reason {
	case "user", "initiator", "orphan", "closed":
		if p.stopReason == "closed" && req.Reason != "closed" {
			r.pendingStart = nil
			p.stopReason = req.Reason
		} else {
			r.stop(p, wire.AdminRunCancelled, "", req.Reason)
		}
	case "timeout":
		r.stop(p, wire.AdminRunTimeout, "run", "")
	}
}

func (r *adminRunner) onLinkLost() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.linked = false
	r.pendingStart = nil
	if p := r.active; p != nil && !p.running {
		r.stop(p, wire.AdminRunCancelled, "", "offline")
	}
}

func (r *adminRunner) resync() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.linked = true
	r.prune()
	if p := r.active; p != nil {
		state := wire.AdminRunAwaitingPassword
		if p.running {
			state = wire.AdminRunRunning
		}
		r.sendState(wire.AdminRunState{RunID: p.id, State: state, Resync: true, Target: p.request.Template})
	}
	for _, f := range r.finished {
		state := f.state
		state.Resync = true
		r.sendState(state)
	}
}

func (r *adminRunner) prune() {
	now := r.now()
	for id, when := range r.startedRunIDs {
		if now.Sub(when) >= adminReplayRetention {
			delete(r.startedRunIDs, id)
		}
	}
	for id, f := range r.finished {
		if now.Sub(f.ended) >= adminResyncRetention {
			delete(r.finished, id)
		}
	}
}

func (r *adminRunner) arm(p *adminProc, after time.Duration, phase string) {
	if p.timer != nil {
		p.timer.Stop()
	}
	p.timer = r.afterFunc(after, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.active != p || p.running && phase == "password" {
			return
		}
		reason := ""
		if phase == "password" && !p.promptSeen {
			reason = "no_prompt"
		}
		r.stop(p, wire.AdminRunTimeout, phase, reason)
	})
}

func (r *adminRunner) stop(p *adminProc, state wire.AdminRunStateName, phase, reason string) {
	if p.stopState != "" {
		return
	}
	p.stopState, p.stopPhase, p.stopReason = state, phase, reason
	p.inputOpen = false
	_ = p.master.Close()
	close(p.done)
}

func (r *adminRunner) waitProcess(p *adminProc, cmd *exec.Cmd) {
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		buf := make([]byte, 4096)
		for {
			n, err := p.master.Read(buf)
			if n > 0 {
				r.consumeOutput(p, buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	wait := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(wait)
	}()
	confirmed := false
	select {
	case <-outputDone:
		select {
		case <-wait:
			confirmed = true
		case <-p.done:
			confirmed = r.confirmStopped(wait)
		}
	case <-p.done:
		confirmed = r.confirmStopped(wait)
	}
	r.mu.Lock()
	defer func() {
		next := r.pendingStart
		r.pendingStart = nil
		r.mu.Unlock()
		if next != nil {
			r.start(*next)
		}
	}()
	p.timer.Stop()
	_ = p.master.Close()
	if p.stopState == "" {
		close(p.done) // a normal exit releases the writer too
	}
	// Keystrokes still queued may hold a password: zero them. No new input is queued once the
	// run is stopped or no longer active.
	for drained := false; !drained; {
		select {
		case data := <-p.inputQ:
			clear(data)
		default:
			drained = true
		}
	}
	r.active = nil
	state := wire.AdminRunState{}
	switch {
	case p.stopState != "":
		if p.stopReason == "closed" && !p.running {
			r.sendState(wire.AdminRunState{RunID: p.id, State: wire.AdminRunCancelled, Reason: "closed"})
			break
		}
		state.State, state.Phase, state.Reason = p.stopState, p.stopPhase, p.stopReason
		if p.running || p.stopPhase == "run" {
			state.ExitConfirmed = &confirmed
		}
	case p.running:
		code := cmd.ProcessState.ExitCode()
		state.ExitCode = &code
		state.State = wire.AdminRunFailed
		if code == 0 {
			state.State = wire.AdminRunSucceeded
		}
	case p.trial && cmd.ProcessState.ExitCode() == 1 && bytes.Contains(p.output, []byte("a password is required")):
		r.sendState(wire.AdminRunState{RunID: p.id, State: wire.AdminRunNeedsPassword})
	case p.promptSeen:
		state.State = wire.AdminRunAuthFailed
	default:
		state.State, state.Reason = wire.AdminRunFailed, "no_prompt"
	}
	if state.State != "" {
		n := min(p.afterBytes, adminTailLimit)
		state.OutputTail = string(p.output[len(p.output)-n:])
		r.complete(p.id, p.request, state)
	}
	clear(p.output)
	clear(p.promptTail)
	clear(p.markerTail)
}

func (r *adminRunner) confirmStopped(wait <-chan struct{}) bool {
	elapsed := make(chan struct{})
	timer := r.afterFunc(adminStopTimeout, func() { close(elapsed) })
	defer timer.Stop()
	select {
	case <-wait:
		return true
	case <-elapsed:
		return false
	}
}

func (r *adminRunner) consumeOutput(p *adminProc, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active != p || p.stopState != "" {
		return
	}
	if p.running {
		r.addOutput(p, data)
		return
	}
	combined := append(p.markerTail, data...)
	p.markerTail = nil
	if index := bytes.Index(combined, p.marker); index >= 0 {
		r.addOutput(p, combined[:index])
		p.running, p.inputOpen = true, false
		r.startedRunIDs[p.id] = r.now()
		r.arm(p, p.timeout, "run")
		r.sendState(wire.AdminRunState{RunID: p.id, State: wire.AdminRunRunning})
		r.addOutput(p, combined[index+len(p.marker):])
		return
	}
	end := len(combined)
	for n := min(len(combined), len(p.marker)-1); n > 0; n-- {
		if bytes.Equal(combined[len(combined)-n:], p.marker[:n]) {
			end -= n
			p.markerTail = bytes.Clone(combined[end:])
			break
		}
	}
	safe := combined[:end]
	if p.prompt != "" {
		promptData := append(p.promptTail, safe...)
		if bytes.Contains(promptData, []byte(p.prompt)) {
			p.promptSeen, p.inputOpen = true, true
		}
		n := min(len(promptData), len(p.prompt)-1)
		p.promptTail = bytes.Clone(promptData[len(promptData)-n:])
	}
	r.addOutput(p, safe)
}

func (r *adminRunner) addOutput(p *adminProc, data []byte) {
	if len(data) == 0 {
		return
	}
	if p.running {
		p.afterBytes = min(p.afterBytes+len(data), adminOutputLimit)
	}
	if excess := len(p.output) + len(data) - adminOutputLimit; excess > 0 {
		copy(p.output, p.output[excess:])
		p.output = p.output[:len(p.output)-excess]
	}
	p.output = append(p.output, data...)
	if !p.trial {
		r.forwardOutput(p, data, false)
	}
}

func (r *adminRunner) forwardOutput(p *adminProc, data []byte, reset bool) {
	p.seq++
	r.send(wire.TypeAdminOutput, wire.AdminOutput{
		RunID: p.id, Seq: p.seq, DataB64: base64.StdEncoding.EncodeToString(data), Reset: reset,
	})
}

func (r *adminRunner) complete(id string, req wire.AdminRunRequest, state wire.AdminRunState) {
	state.RunID = id
	f := &adminFinished{state: state, ended: r.now()}
	r.finished[id] = f
	r.afterFunc(adminTailRetention, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		f.state.OutputTail = ""
	})
	r.afterFunc(adminResyncRetention, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.finished[id] == f {
			delete(r.finished, id)
		}
	})
	r.sendState(state)
	go fireAdminTemplateFinished(req.Template, req.Args, string(state.State))
}

func (r *adminRunner) sendState(state wire.AdminRunState) {
	state.BootID = r.bootID
	r.send(wire.TypeAdminRunState, state)
}

func (r *adminRunner) send(kind wire.Type, data any) {
	if !r.linked {
		return
	}
	f, err := wire.NewFrame(kind, data)
	if err == nil {
		r.emit(f)
	}
}
