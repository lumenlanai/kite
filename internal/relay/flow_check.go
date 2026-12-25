package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

// Check and hold steps: reading a public address or a read-only tool until it
// says what the flow expects.

const (
	flowCheckEvery     = 10 * time.Second
	flowCheckBodyBytes = 64 << 10
	flowHoldMisses     = 3
)

var errFlowCheckAddress = errors.New("check address is not public https")

// newFlowCheckClient reaches public https addresses only, judged on the address
// actually dialled, and follows no redirect.
func newFlowCheckClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return errFlowCheckAddress
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !dialpolicy.AllowedUpstream(ip, false, nil) {
			return errFlowCheckAddress
		}
		return nil
	}}
	return &http.Client{
		Transport:     &http.Transport{Proxy: nil, DialContext: dialer.DialContext, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 5 * time.Second},
		Timeout:       20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (a *App) readFlowURL(ctx context.Context, address string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	if !flowPublicURL(address) {
		return nil, errFlowCheckAddress
	}
	a.flowStore() // makes the client
	res, err := a.flow.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("check address answered " + strconv.Itoa(res.StatusCode))
	}
	return io.ReadAll(io.LimitReader(res.Body, flowCheckBodyBytes))
}

func flowDecode(raw json.RawMessage) (any, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err := decoder.Decode(&value)
	return value, err
}

// flowPath reads a dotted path such as "items.0.state".
func flowPath(value any, path string) (any, bool) {
	for part := range strings.SplitSeq(path, ".") {
		switch node := value.(type) {
		case map[string]any:
			next, ok := node[part]
			if !ok {
				return nil, false
			}
			value = next
		case []any:
			i, err := strconv.Atoi(part)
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

// flowResolve fills a value at any depth: {"$input": id}, {"$from": "step.path"}
// and {"$join": [...]} are replaced by the frozen inputs and by what earlier
// steps returned, and {"$releaseAt": true} by releaseAt when one is given. What
// can't be filled stays as written, and the error says so.
func flowResolve(value any, inputs map[string]string, steps []flowRunStep, releaseAt string) (any, error) {
	var missing error
	fill := func(item any) any {
		out, err := flowResolve(item, inputs, steps, releaseAt)
		if err != nil {
			missing = err
		}
		return out
	}
	if list, ok := value.([]any); ok {
		out := make([]any, len(list))
		for i, item := range list {
			out[i] = fill(item)
		}
		return out, missing
	}
	object, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	unavailable := errors.New("flow value is not available")
	if id, ok := object["$input"].(string); ok && len(object) == 1 {
		if input, found := inputs[id]; found {
			return input, nil
		}
		return value, unavailable
	}
	if _, ok := object["$releaseAt"]; ok && len(object) == 1 {
		if releaseAt == "" {
			return value, unavailable
		}
		return releaseAt, nil
	}
	if from, ok := object["$from"].(string); ok && len(object) == 1 {
		stepID, path, _ := strings.Cut(from, ".")
		for _, row := range steps {
			if row.Group != wire.FlowGroupSteps || row.StepID != stepID {
				continue
			}
			var output map[string]any
			decoder := json.NewDecoder(bytes.NewReader(row.Output))
			decoder.UseNumber()
			if decoder.Decode(&output) == nil {
				if found, ok := output[path]; ok {
					return found, nil
				}
			}
		}
		return value, unavailable
	}
	if parts, ok := object["$join"].([]any); ok && len(object) == 1 {
		var joined strings.Builder
		for _, part := range parts {
			switch part := fill(part).(type) {
			case string:
				joined.WriteString(part)
			case nil, []any, map[string]any:
				return value, unavailable
			default: // a number or a boolean written into the flow
				literal, err := json.Marshal(part)
				if err != nil {
					return value, err
				}
				joined.Write(literal)
			}
		}
		return joined.String(), missing
	}
	out := make(map[string]any, len(object))
	for key, item := range object {
		out[key] = fill(item)
	}
	return out, missing
}

func flowSame(got any, want any) bool {
	left, err1 := json.Marshal(got)
	right, err2 := json.Marshal(want)
	return err1 == nil && err2 == nil && bytes.Equal(left, right)
}

type flowReading struct {
	met    bool
	failed string // what failOn matched
	code   string // why the check cannot be run at all
}

// runFlowCheck reads once. An error means nothing was learned.
func (a *App) runFlowCheck(ctx context.Context, run flowRun, frozen flowFrozen, check wire.FlowCheck, steps []flowRunStep) (flowReading, error) {
	var raw json.RawMessage
	var err error
	switch {
	case check.Tool == nil:
		raw, err = a.readFlowURL(ctx, check.URL)
	case a.flow.tools == nil:
		return flowReading{code: wire.FlowReasonDependencyBlocked}, nil
	default:
		var code string
		if raw, code, err = a.flow.tools.read(ctx, run, frozen, *check.Tool, steps); code != "" {
			return flowReading{code: code}, nil
		}
	}
	if err != nil {
		return flowReading{}, err
	}
	body, err := flowDecode(raw)
	if err != nil {
		return flowReading{}, err
	}
	if fail := check.FailOn; fail != nil {
		if got, ok := flowPath(body, fail.Path); ok {
			for _, option := range fail.In {
				if want, err := flowDecode(option); err == nil && flowSame(got, want) {
					text, _ := json.Marshal(got)
					return flowReading{failed: flowLine(redact.String(string(text)))}, nil
				}
			}
		}
	}
	want, err := flowDecode(check.Equals)
	if err != nil {
		return flowReading{}, err
	}
	if want, err = flowResolve(want, frozen.Plan.Inputs, steps, ""); err != nil {
		return flowReading{}, err
	}
	got, ok := flowPath(body, check.Path)
	return flowReading{met: ok && flowSame(got, want)}, nil
}

func flowLine(text string) string {
	if len(text) > flowLogLineBytes {
		text = strings.ToValidUTF8(text[:flowLogLineBytes], "")
	}
	return text
}

func flowEvery(seconds int) int64 {
	if seconds <= 0 {
		return flowCheckEvery.Milliseconds()
	}
	return int64(seconds) * 1000
}

func (a *App) startFlowStep(ctx context.Context, runID string, epoch int64, seen flowRunStep, firstCheck int64) (flowWait, error) {
	return a.moveStep(ctx, runID, epoch, seen, func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		row.State, row.StartedAt, row.NextCheckAt = wire.FlowStepRunning, t.now, t.now+firstCheck
		row.Attempt++
		t.log(row.StepID, "running")
		return nil
	})
}

func flowWaitUntil(run flowRun, wake int64) flowWait {
	if run.DeadlineAt != 0 {
		wake = min(wake, run.DeadlineAt)
	}
	return flowWait{wake: wake, rev: run.Rev}
}

func (a *App) driveCheck(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, epoch int64) (flowWait, error) {
	if step.Check == nil {
		return flowWait{}, errors.New("check step without a check")
	}
	if row.State == wire.FlowStepPending {
		return a.startFlowStep(ctx, run.ID, epoch, row, 0)
	}
	move := func(change func(t *flowTx, step wire.FlowStep, row *flowRunStep) error) (flowWait, error) {
		return a.moveStep(ctx, run.ID, epoch, row, change)
	}
	now, deadline := a.flowNow(), row.StartedAt+int64(step.TimeoutSec)*1000
	if now >= deadline {
		return move(func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
			return t.failStep(step, row, wire.FlowReasonStepTimedOut)
		})
	}
	if now < row.NextCheckAt {
		return flowWaitUntil(run, min(row.NextCheckAt, deadline)), nil
	}
	reading, readErr := a.runFlowCheck(ctx, run, frozen, *step.Check, steps)
	// A failed read is tried again; the step's timeout bounds how long.
	return move(func(t *flowTx, step wire.FlowStep, row *flowRunStep) error {
		switch {
		case readErr != nil:
		case reading.code != "":
			row.State = wire.FlowStepPending
			t.pause(reading.code)
			return nil
		case reading.failed != "":
			t.events = append(t.events, wire.FlowEvent{StepID: row.StepID, Level: "info", Text: reading.failed})
			return t.failStep(step, row, wire.FlowReasonCheckMismatch)
		case reading.met:
			t.doneStep(row, "")
			return nil
		}
		row.NextCheckAt = t.now + flowEvery(step.Check.EverySec)
		return nil
	})
}

type flowHoldCount struct {
	Misses int `json:"misses"`
}

// driveHold keeps the run where it is until its time is up, or until what it
// watches has been gone three checks in a row.
func (a *App) driveHold(ctx context.Context, run flowRun, frozen flowFrozen, steps []flowRunStep,
	step wire.FlowStep, row flowRunStep, epoch int64) (flowWait, error) {
	if step.Hold == nil {
		return flowWait{}, errors.New("hold step without a hold")
	}
	watch := step.Hold.While
	if row.State == wire.FlowStepPending {
		first := int64(0)
		if watch != nil {
			first = flowEvery(watch.EverySec)
		}
		return a.startFlowStep(ctx, run.ID, epoch, row, first)
	}
	move := func(change func(t *flowTx, step wire.FlowStep, row *flowRunStep) error) (flowWait, error) {
		return a.moveStep(ctx, run.ID, epoch, row, change)
	}
	end := row.StartedAt + int64(step.TimeoutSec)*1000
	if minutes := step.Hold.MaxMinutes; minutes > 0 {
		end = min(end, row.StartedAt+int64(minutes)*time.Minute.Milliseconds())
	}
	now := a.flowNow()
	switch {
	case now >= end:
		return move(func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
			row.Output = nil
			t.doneStep(row, "")
			return nil
		})
	case watch == nil:
		return flowWaitUntil(run, end), nil
	case now < row.NextCheckAt:
		return flowWaitUntil(run, min(row.NextCheckAt, end)), nil
	}
	reading, readErr := a.runFlowCheck(ctx, run, frozen, *watch, steps)
	return move(func(t *flowTx, _ wire.FlowStep, row *flowRunStep) error {
		var count flowHoldCount
		_ = json.Unmarshal(row.Output, &count)
		switch {
		case readErr != nil:
		case reading.code != "":
			t.pause(reading.code)
			return nil
		case reading.met:
			count.Misses = 0
		default:
			count.Misses++
		}
		if count.Misses >= flowHoldMisses {
			row.Output = nil
			t.doneStep(row, wire.FlowReasonResourceLost)
			return nil
		}
		row.Output, _ = json.Marshal(count)
		row.NextCheckAt = t.now + flowEvery(watch.EverySec)
		return nil
	})
}
