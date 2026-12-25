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
			if err != nil || !dialpolicy.Allowed(target.Addr(), nil) {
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
func (p *flowPreview) preflight(check wire.FlowPreflight) {
	var body []byte
	if ref := check.Check.Tool; ref != nil {
		target, ok, err := p.target(check.ID, *ref)
		if !ok || err != nil || opsRisk(target.tool) != "read" {
			return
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
		return
	}
	p.block(check.ID, "preflight_failed", check.Label.ZH+"：没有通过", check.Label.EN+": didn’t pass", flowNext("retry_later"))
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
	name := p.a.machineDisplayName(e.Machine)
	if name == "" {
		name = e.Machine
	}
	if frozen.Risk != "read" {
		p.out.Plan.Asks = append(p.out.Plan.Asks, wire.FlowAsk{StepID: step.ID, Label: step.Label, Risk: frozen.Risk, ServiceName: name, Target: name})
	}
	block := func(code, zh, en, next string) {
		p.block(step.ID, code, name+zh, name+en, flowNext(next, "machineId", e.Machine, "entry", e.Entry))
	}
	if owned, err := p.a.ownsMachineStrictChecked(p.owner, e.Machine); err != nil || !owned {
		p.block(step.ID, "resource_missing", step.Label.ZH+"：找不到这台电脑", step.Label.EN+": this computer can’t be found", flowNext("edit_flow"))
		return
	}
	if _, online := p.a.hub.DaemonConn(e.Machine); !online {
		block(wire.FlowReasonMachineOffline, " 不在线", " is offline", "bring_online")
		return
	}
	if !p.a.hub.DaemonSupportsReleaseJob(e.Machine) {
		block("machine_unsupported", " 不能运行脚本：需要 Linux，并登记入口", " can’t run scripts: it needs Linux and a registered entry", "register_entry")
		return
	}
	key := strings.Join([]string{e.Machine, e.Entry, script.Commit, script.SHA256}, "\x00")
	if p.probed[key] {
		return
	}
	p.probed[key] = true
	var args struct {
		Version, RC, To string
	}
	_ = json.Unmarshal(frozen.Args, &args)
	version, rc := args.Version, args.RC
	if version == "" {
		version = p.out.VersionLabel
	}
	version, suffix, candidate := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	if candidate && rc == "" {
		rc = "v" + version + "-" + suffix
	}
	start := wire.JobStart{JobID: flowProbePrefix + newOpsID(p.now)[3:], Entry: e.Entry, Mode: wire.JobModeProbe,
		ScriptSHA256: script.SHA256, SourceCommit: script.Commit, Version: "v" + version, To: args.To}
	start.ReqID = start.JobID
	if code, _ := wire.ValidateJobStart(start); code != "" {
		start.Version = "v0.0.0"
	}
	// Without the candidate tag the computer never switches its checkout.
	status, err := p.a.probeFlowEntry(p.ctx, e.Machine, start)
	switch {
	case err != nil:
		block(wire.FlowReasonMachineOffline, " 没有回应", " didn’t respond", "bring_online")
	case status.State != wire.JobStateRejected || status.RejectCode == wire.JobRejectBusy:
	case status.RejectCode == wire.JobRejectNotRC && rc != "":
		// The run names the tag, and the computer switches to it then.
	case status.RejectCode == wire.JobRejectUnknownEntry:
		block("entry_unregistered", " 上没有登记这个入口", " doesn’t have this entry registered", "register_entry")
	case status.RejectCode == wire.JobRejectDigest || status.RejectCode == wire.JobRejectTreeMismatch || status.RejectCode == wire.JobRejectNotRC:
		block(wire.FlowReasonScriptMismatch, " 上的脚本与流程里的不一致", ": the script differs from the one in the flow", "edit_flow")
	default:
		block("machine_not_ready", " 上的脚本现在不能运行", ": the script can’t run right now", "check_computer")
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
