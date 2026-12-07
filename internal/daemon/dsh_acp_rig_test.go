package daemon

import (
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type dshOut struct {
	mu     sync.Mutex
	frames []wire.Frame
}

// turnStates 是 conv.turn 帧依次带的状态（含 endReason 之外的 turnKey 无关信息）。
func (o *dshOut) turnStates() []string {
	var states []string
	for _, f := range o.ofType(wire.TypeConvTurn) {
		var t wire.ConvTurn
		if f.Decode(&t) == nil {
			states = append(states, t.State)
		}
	}
	return states
}

func (o *dshOut) ofType(t wire.Type) []wire.Frame {
	var out []wire.Frame
	for _, f := range o.snapshot() {
		if f.Type == t {
			out = append(out, f)
		}
	}
	return out
}

func (o *dshOut) last(id string) string {
	seq := o.delivered(id)
	if len(seq) == 0 {
		return ""
	}
	return seq[len(seq)-1]
}

// delivered 是某个送达编号收到的全部回报，按先后排："outcome" 或 "outcome/reason"。
func (o *dshOut) delivered(id string) []string {
	var seq []string
	for _, f := range o.snapshot() {
		if f.Type != wire.TypeTermDelivered {
			continue
		}
		var d wire.TermDelivered
		if f.Decode(&d) != nil || d.DeliveryID != id {
			continue
		}
		s := string(d.Outcome)
		if d.Reason != "" {
			s += "/" + d.Reason
		}
		seq = append(seq, s)
	}
	return seq
}

func (o *dshOut) snapshot() []wire.Frame {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]wire.Frame(nil), o.frames...)
}

func (o *dshOut) emit(f wire.Frame) {
	o.mu.Lock()
	o.frames = append(o.frames, f)
	o.mu.Unlock()
}

func eventuallyWithin(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s 内没有达到：%s", timeout, what)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	eventuallyWithin(t, 5*time.Second, what, cond)
}
