package daemon

import (
	"context"
	"sort"
	"time"
)

var daemonStartedAt = time.Now().UTC()

// Uses the same durable record, vendor truth and workspace checks as reopen.
// Unverified or unavailable context is never advertised as restorable after a kill.
func (p *ProcSupervisor) probeRestartResumable(ctx context.Context) []string {
	out := []string{}
	if p == nil || p.state == nil || p.cfg == nil || !p.cfg.TUIResume {
		return out
	}
	for _, id := range p.RunningSessionIDs() {
		if ctx.Err() != nil {
			return []string{}
		}
		r, ok := p.state.get(id)
		if !ok || r.Ended || r.ResumeKey == "" || !ttySpecFor(r.Vendor).resumeRestoresContext || p.cfg.AgentSpecFor(r.Vendor).Bin == "" && !isManagedAgentVendor(r.Vendor) {
			continue
		}
		if validateWorkspace(r.Workspace) != nil {
			continue
		}
		if !recordResumable(r) {
			continue
		}
		if st := probeVendorLogin(r.Vendor, r.Workspace); !st.loggedIn {
			continue
		}
		if preflightPermissionMode(ctx, p.cfg.AgentSpecFor(r.Vendor), r.Vendor, r.PermissionMode, r.Workspace) != nil {
			continue
		}
		if ctx.Err() != nil {
			return []string{}
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

const restartHelloProbeBudget = 500 * time.Millisecond

type restartProbeFlight struct {
	done   chan struct{}
	result []string
}

func (p *ProcSupervisor) restartResumableSessions() []string {
	if p == nil || p.state == nil || p.cfg == nil || !p.cfg.TUIResume {
		return []string{}
	}
	probe := p.restartResumableProbe
	if probe == nil {
		probe = p.probeRestartResumable
	}
	return p.restartResumableWithin(restartHelloProbeBudget, probe)
}

// One worker per supervisor bounds both handshake latency and goroutine growth
// when an OS login/file probe cannot honor cancellation. No late result is cached.
func (p *ProcSupervisor) restartResumableWithin(budget time.Duration, probe func(context.Context) []string) []string {
	parent := p.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	p.restartProbeMu.Lock()
	flight := p.restartProbeFlight
	if flight == nil {
		flight = &restartProbeFlight{done: make(chan struct{})}
		p.restartProbeFlight = flight
		go func() {
			result := probe(ctx)
			if ctx.Err() == nil {
				flight.result = append([]string(nil), result...)
			}
			p.restartProbeMu.Lock()
			if p.restartProbeFlight == flight {
				p.restartProbeFlight = nil
			}
			close(flight.done)
			p.restartProbeMu.Unlock()
		}()
	}
	p.restartProbeMu.Unlock()
	select {
	case <-ctx.Done():
		return []string{}
	case <-flight.done:
		if ctx.Err() != nil {
			return []string{}
		}
		return append([]string{}, flight.result...)
	}
}
