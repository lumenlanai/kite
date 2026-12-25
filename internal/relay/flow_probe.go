package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

// What a preview reads from outside the plugins: public addresses and the
// scripts registered on a computer.

const (
	flowProbePrefix = "flow_probe_"
	flowProbeWait   = 20 * time.Second
)

// flowHTTP reaches public addresses only. Every connection is checked after the
// name is resolved, and a redirect is not followed.
var flowHTTP = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: (&net.Dialer{Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil || !dialpolicy.AllowedUpstream(target.Addr(), false, nil) {
				return errMCPUpstreamDenied
			}
			return nil
		}}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func flowFetch(ctx context.Context, address string) ([]byte, error) {
	if !flowPublicURL(address) {
		return nil, errMCPUpstreamDenied
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := flowHTTP.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("flow check: " + response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, 256<<10))
}

// flowPath reads "a.b.0.c" from a JSON document.
func flowPath(raw []byte, path string) (any, bool) {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil, false
	}
	for _, segment := range strings.Split(path, ".") {
		switch node := value.(type) {
		case map[string]any:
			var ok bool
			if value, ok = node[segment]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(segment)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			value = node[i]
		default:
			return nil, false
		}
	}
	return value, true
}

// preflight runs one read-only check before anything is confirmed.
func (p *flowPreview) preflight(check wire.FlowPreflight) error {
	var body []byte
	if ref := check.Check.Tool; ref != nil {
		frozen := flowFrozenStep{Group: "preflight", StepID: check.ID, Risk: "read"}
		target, ok, err := p.reading(check.Label, *ref, &frozen)
		p.out.Preflight = append(p.out.Preflight, frozen)
		if !ok || err != nil {
			return err
		}
		args, ready := flowArgs(ref.Args, p.inputs, "")
		call := newOpsCall(p.owner, "", "", "flow", args)
		call.setTool(target.at.service, target.tool, args)
		var result json.RawMessage
		if ready {
			result, err = p.a.executeOpsTool(p.a.opsCredentialContext(p.ctx, target.at.service, call.ID), call, target.at.service, target.tool, args, false)
		}
		var envelope struct {
			Content json.RawMessage `json:"structuredContent"`
		}
		if err == nil && json.Unmarshal(result, &envelope) == nil {
			body = envelope.Content
		}
	} else {
		body, _ = flowFetch(p.ctx, check.Check.URL)
	}
	want, ready := flowArgs(check.Check.Equals, p.inputs, "")
	var expected any
	found, ok := flowPath(body, check.Check.Path)
	if ready && ok && json.Unmarshal(want, &expected) == nil && reflect.DeepEqual(found, expected) {
		return nil
	}
	p.block(check.ID, "preflight_failed", flowSentence("flow.blocker.preflight_failed", check.Label), flowNext("retry_later"))
	return nil
}

// entry checks a script step against its computer with the read-only probe mode.
func (p *flowPreview) entry(step wire.FlowStep, frozen *flowFrozenStep) {
	e := step.Entry
	script := e.Script
	frozen.Script, frozen.Risk = &script, "write"
	if e.Mode == wire.JobModeProbe {
		frozen.Risk = "read"
	}
	frozen.Args, _ = flowArgs(e.Args, p.inputs, "")
	start := flowJobStart(e.Mode, frozen.Args, p.out.VersionLabel)
	if code, _ := wire.ValidateJobStart(start); code != "" {
		p.block(step.ID, "entry_invalid", flowSentence("flow.blocker.entry_invalid", step.Label), flowNext("edit_flow"))
		return
	}
	name := p.a.machineDisplayName(e.Machine)
	if name == "" {
		name = e.Machine
	}
	if frozen.Risk != "read" {
		p.out.Plan.Asks = append(p.out.Plan.Asks, wire.FlowAsk{StepID: step.ID, Label: step.Label, Risk: frozen.Risk, ServiceName: name, Target: name})
	}
	block := func(code, kind, next string) {
		p.block(step.ID, code, flowSentence("flow.blocker."+kind, wire.LocalText{ZH: name, EN: name}), flowNext(next, "machineId", e.Machine, "entry", e.Entry))
	}
	if owned, err := p.a.ownsMachineStrictChecked(p.owner, e.Machine); err != nil || !owned {
		p.block(step.ID, "resource_missing", flowSentence("flow.blocker.machine_missing", step.Label), flowNext("edit_flow"))
		return
	}
	if _, online := p.a.hub.DaemonConn(e.Machine); !online {
		block(wire.FlowReasonMachineOffline, "machine_offline", "bring_online")
		return
	}
	if !p.a.hub.DaemonSupportsReleaseJob(e.Machine) {
		block("machine_unsupported", "machine_unsupported", "register_entry")
		return
	}
	key := strings.Join([]string{e.Machine, e.Entry, script.Commit, script.SHA256}, "\x00")
	if p.probed[key] {
		return
	}
	p.probed[key] = true
	rc := start.RC
	start.JobID, start.Entry, start.Mode = flowProbePrefix+newOpsID(p.now)[3:], e.Entry, wire.JobModeProbe
	start.ScriptSHA256, start.SourceCommit, start.RC, start.Stage, start.ObserveMinutes = script.SHA256, script.Commit, "", "", 0
	start.ReqID = start.JobID
	// Without the candidate tag the computer never switches its checkout.
	status, err := p.a.probeFlowEntry(p.ctx, e.Machine, start)
	switch {
	case err != nil:
		block(wire.FlowReasonMachineOffline, "machine_silent", "bring_online")
	case status.State != wire.JobStateRejected || status.RejectCode == wire.JobRejectBusy:
	case status.RejectCode == wire.JobRejectNotRC && rc != "":
		// The run names the tag, and the computer switches to it then.
	case status.RejectCode == wire.JobRejectUnknownEntry:
		block("entry_unregistered", "entry_unregistered", "register_entry")
	case status.RejectCode == wire.JobRejectDigest || status.RejectCode == wire.JobRejectTreeMismatch || status.RejectCode == wire.JobRejectNotRC:
		block(wire.FlowReasonScriptMismatch, "script_mismatch", "edit_flow")
	default:
		block("machine_not_ready", "script_not_ready", "check_computer")
	}
}

// probeFlowEntry asks a computer to start a probe and waits for its answer.
func (a *App) probeFlowEntry(ctx context.Context, machine string, start wire.JobStart) (wire.JobStatus, error) {
	frame, err := wire.NewFrame(wire.TypeJobStart, start)
	if err != nil {
		return wire.JobStatus{}, err
	}
	answer := make(chan wire.JobStatus, 1)
	key := machine + "\x00" + start.JobID
	a.flowProbes.Store(key, answer)
	defer a.flowProbes.Delete(key)
	if !a.hub.SendToDaemon(machine, frame) {
		return wire.JobStatus{}, errMCPEgressOffline
	}
	ctx, cancel := context.WithTimeout(ctx, flowProbeWait)
	defer cancel()
	select {
	case status := <-answer:
		return status, nil
	case <-ctx.Done():
		return wire.JobStatus{}, ctx.Err()
	}
}

// handleJobStatus routes a computer's report on a job. Probes are answered to
// whoever is waiting; the rest go to the release receiver.
func (a *App) handleJobStatus(machineID string, f wire.Frame) {
	var status wire.JobStatus
	if f.Decode(&status) != nil {
		return
	}
	if strings.HasPrefix(status.JobID, flowProbePrefix) {
		if waiting, ok := a.flowProbes.Load(machineID + "\x00" + status.JobID); ok {
			select {
			case waiting.(chan wire.JobStatus) <- status:
			default:
			}
		}
		return
	}
	if a.onMachineJobStatus != nil {
		a.onMachineJobStatus(machineID, status)
	}
}
