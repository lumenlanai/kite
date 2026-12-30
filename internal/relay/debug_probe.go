package relay

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/wire"
)

const debugProbeInterval = 25 * time.Second // leave room for jitter in the 30s sweep

type debugProbeState struct {
	mu              sync.Mutex
	failures        int
	firstFailure    time.Time
	lastObservation time.Time
	status          string
	generation      time.Time // high-water mark fencing older in-flight port observations
}

type debugPortsResult struct {
	response wire.DebugPortsResponse
	status   string // ok: complete inventory; unknown: unavailable capability; connecting: network uncertainty
	at       time.Time
}

type debugPortsFlight struct {
	done   chan struct{}
	result debugPortsResult
}

// Missing ports are evidence only when the daemon completed its inventory without
// warnings. Capability failures are unknown; network uncertainty is connecting.
func (a *App) probeDebugPorts(ctx context.Context, machine string) debugPortsResult {
	if ctx.Err() != nil {
		return debugPortsResult{status: "connecting", at: time.Now()}
	}
	flight := &debugPortsFlight{done: make(chan struct{})}
	p, loaded := a.debugProbeFlights.LoadOrStore(machine, flight)
	if loaded {
		flight = p.(*debugPortsFlight)
		select {
		case <-flight.done:
			return flight.result
		case <-ctx.Done():
			return debugPortsResult{status: "connecting", at: time.Now()}
		}
	}
	defer a.debugProbeFlights.CompareAndDelete(machine, flight)
	flight.result = a.probeDebugPortsOnce(ctx, machine)
	close(flight.done)
	return flight.result
}

func (a *App) probeDebugPortsOnce(ctx context.Context, machine string) debugPortsResult {
	result := debugPortsResult{status: "connecting", at: time.Now()}
	if !a.hub.DaemonOnline(machine) {
		return result
	}
	if !a.hub.DaemonSupportsDebugPorts(machine) {
		result.status = "unknown"
		return result
	}
	timeout := a.cfg.DebugProbeTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id := uuid.NewString()
	ch := a.debugPorts.awaitMachine(id, machine)
	defer a.debugPorts.cancel(id)
	f, err := wire.NewFrame(wire.TypeDebugPortsRequest, wire.DebugPortsRequest{ReqID: id})
	if err != nil || !a.hub.SendToDaemon(machine, f) {
		return result
	}
	select {
	case r := <-ch:
		result.response = r
		if a.hub.DaemonOnline(machine) {
			result.status = "unknown"
			if r.Status == wire.DebugPortsStatusOK && r.Note == "" {
				result.status = "ok"
			}
		}
		return result
	case <-ctx.Done():
		return result
	}
}

func (a *App) beginDebugPort(machine string, port int, views []AgentView, tunnels []tunnelRecord) time.Time {
	var generation time.Time
	for _, v := range views {
		if v.CreatedAt.After(generation) {
			generation = v.CreatedAt
		}
	}
	for _, rec := range tunnels {
		if rec.MachineID == machine && int(rec.Port) == port && rec.CreatedAt.After(generation) {
			generation = rec.CreatedAt
		}
	}
	s := a.debugPortState(machine, port)
	s.mu.Lock()
	defer s.mu.Unlock()
	if generation.After(s.generation) {
		s.generation = generation
		s.failures, s.firstFailure, s.status = 0, time.Time{}, "connecting"
		s.lastObservation = generation
	}
	// A new observation joins the current episode even when its newest pending
	// card has expired or been dismissed. Only an already in-flight observation
	// carries an older token; do not reset grace or strand the remaining pages.
	return s.generation
}

func (a *App) debugPortState(machine string, port int) *debugProbeState {
	p, _ := a.debugProbes.LoadOrStore(liveKey(machine, port), &debugProbeState{})
	return p.(*debugProbeState)
}

func (a *App) observeDebugPort(machine string, port int, r wire.DebugPortsResponse, availability string, ended bool, now, generation time.Time) string {
	s := a.debugPortState(machine, port)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !generation.IsZero() && !generation.Equal(s.generation) {
		return "connecting"
	}
	if now.Before(s.lastObservation) {
		return s.status
	}
	found := false
	for _, p := range r.Ports {
		if p.Port == port {
			found = true
			break
		}
	}
	if availability == "ok" && found {
		s.failures, s.firstFailure, s.status = 0, time.Time{}, "ok"
		s.lastObservation = now
		return s.status
	}
	if s.status == "ended" {
		return s.status
	}
	if availability != "ok" {
		s.failures, s.firstFailure, s.status = 0, time.Time{}, availability
		s.lastObservation = now
		return s.status
	}
	// A fully ended publisher plus a completed inventory missing its port is certain.
	// Ending an agent alone never removes a page that is still listening.
	if ended {
		s.status = "ended"
		s.lastObservation = now
		return s.status
	}
	// Clicks do not manufacture several observations in the same sweep interval.
	if s.firstFailure.IsZero() || now.Sub(s.lastObservation) >= debugProbeInterval {
		if s.failures == 0 {
			s.firstFailure = now
		}
		s.failures++
		s.lastObservation = now
	}
	failures := a.cfg.DebugProbeFailures
	if failures < 3 {
		failures = 3
	}
	grace := a.cfg.DebugProbeGrace
	if grace < 60*time.Second {
		grace = 60 * time.Second
	}
	s.status = "connecting"
	if s.failures >= failures && now.Sub(s.firstFailure) >= grace {
		s.status = "ended"
	}
	return s.status
}

func (a *App) debugPublisherEnded(views []AgentView, generation time.Time) bool {
	found := false
	for _, v := range views {
		ids := []string{v.SessionID}
		for _, p := range v.Participants {
			if p.WithdrawnAt == nil {
				ids = append(ids, p.SessionID)
			}
		}
		for _, id := range ids {
			if id == "" {
				return false
			}
			s, ok := a.sessions.Get(id)
			// Missing sessions are not proof of a clean end, especially after relay restart.
			if !ok || s.EndedAt == nil || s.EndedAt.Before(generation) {
				return false
			}
			found = true
		}
	}
	return found
}

func (a *App) debugViewsForPort(ctx context.Context, owner, machine string, port int) []AgentView {
	list, err := a.views.List(ctx, owner, viewFilterAll, 200)
	if err != nil {
		return nil
	}
	return filterDebugViews(list, machine, port)
}

func filterDebugViews(list []AgentView, machine string, port int) []AgentView {
	out := []AgentView{}
	for _, v := range list {
		if v.MachineID == machine && v.Port == port && (v.Live() || v.Status == decisionAnswered) {
			out = append(out, v)
		}
	}
	return out
}

func (a *App) endDebugPort(ctx context.Context, owner, machine string, port int, views []AgentView, generation time.Time) {
	state := a.debugPortState(machine, port)
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.status != "ended" || (!generation.IsZero() && !generation.Equal(state.generation)) {
		return
	}
	for _, v := range views {
		done, changed, err := a.views.EndUnavailable(ctx, owner, v.ID, v.Revision)
		if err == nil && changed {
			a.broadcastView(owner, done)
		}
	}
	for _, rec := range a.tunnelStore.ListByOwner(owner) {
		if rec.MachineID == machine && int(rec.Port) == port {
			// A newer registration must not be closed by an older in-flight sweep.
			if !state.generation.IsZero() && rec.CreatedAt.After(state.generation) {
				continue
			}
			a.closeDebugTunnel(rec.ID, "port_closed")
		}
	}
}

func (a *App) checkDebugPort(ctx context.Context, owner, machine string, port int) string {
	views := a.debugViewsForPort(ctx, owner, machine, port)
	generation := a.beginDebugPort(machine, port, views, a.tunnelStore.ListByOwner(owner))
	r := a.probeDebugPorts(ctx, machine)
	status := a.observeDebugPort(machine, port, r.response, r.status, a.debugPublisherEnded(views, generation), r.at, generation)
	if status == "ended" {
		a.endDebugPort(ctx, owner, machine, port, views, generation)
	}
	return status
}

// A machine is queried once per round; all of its pages consume that same inventory.
func (a *App) sweepDebugPorts(ctx context.Context) {
	type target struct {
		owner, machine string
		port           int
		views          []AgentView
		generation     time.Time
	}
	targets := map[string]*target{}
	tunnels := a.tunnelStore.ListAll()
	byOwner := map[string][]AgentView{}
	for _, rec := range tunnels {
		if _, loaded := byOwner[rec.Owner]; !loaded {
			list, _ := a.views.List(ctx, rec.Owner, viewFilterAll, 200)
			byOwner[rec.Owner] = list
		}
		key := liveKey(rec.MachineID, int(rec.Port))
		targets[key] = &target{owner: rec.Owner, machine: rec.MachineID, port: int(rec.Port), views: filterDebugViews(byOwner[rec.Owner], rec.MachineID, int(rec.Port))}
	}
	if pending, err := a.views.ProbePending(ctx); err == nil {
		for _, v := range pending {
			key := liveKey(v.MachineID, v.Port)
			if targets[key] == nil {
				targets[key] = &target{owner: v.Owner, machine: v.MachineID, port: v.Port}
			}
			targets[key].views = append(targets[key].views, v)
		}
	}
	a.debugProbes.Range(func(key, value any) bool {
		if targets[key.(string)] == nil {
			a.debugProbes.Delete(key)
		}
		return true
	})
	machines := map[string][]*target{}
	for _, t := range targets {
		t.generation = a.beginDebugPort(t.machine, t.port, t.views, tunnels)
		machines[t.machine] = append(machines[t.machine], t)
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for machine, list := range machines {
		wg.Add(1)
		go func(machine string, list []*target) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			r := a.probeDebugPorts(ctx, machine)
			for _, t := range list {
				status := a.observeDebugPort(t.machine, t.port, r.response, r.status, a.debugPublisherEnded(t.views, t.generation), r.at, t.generation)
				if status == "ended" {
					a.endDebugPort(ctx, t.owner, t.machine, t.port, t.views, t.generation)
				}
			}
		}(machine, list)
	}
	wg.Wait()
}

func (a *App) broadcastDebugClosed(rec tunnelRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, v := range a.debugViewsForPort(ctx, rec.Owner, rec.MachineID, int(rec.Port)) {
		dv := a.viewDecisionOf(v)
		dv.View.Availability = "ended"
		f, err := wire.NewFrame(wire.TypeDecisionUpdated, dv)
		if err == nil {
			a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return c.decisionKinds && c.actor == rec.Owner })
			a.announceAppEvent(rec.Owner, "decision", dv.ID)
		}
	}
}

func (a *App) postDebugTunnelProbe(c *gin.Context) {
	owner := webActor(c)
	rec, ok := a.tunnelStore.Get(c.Param("tunnelId"))
	if !ok || rec.Owner != owner {
		c.JSON(http.StatusNotFound, gin.H{"code": "tunnel.not_found"})
		return
	}
	if code, _ := a.checkMachineOwner(rec.MachineID, owner); code != 0 {
		c.JSON(http.StatusNotFound, gin.H{"code": "tunnel.not_found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": a.checkDebugPort(c.Request.Context(), owner, rec.MachineID, int(rec.Port))})
}

func (a *App) postDebugViewProbe(c *gin.Context) {
	owner := webActor(c)
	v, ok, err := a.views.Get(c.Request.Context(), owner, c.Param("id"))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": viewCodeStoreDown})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"code": viewCodeNotFound})
		return
	}
	if code, _ := a.checkMachineOwner(v.MachineID, owner); code != 0 {
		c.JSON(http.StatusNotFound, gin.H{"code": viewCodeNotFound})
		return
	}
	if v.Status == decisionWithdrawn || v.EffectiveStatus() == decisionExpired {
		c.JSON(http.StatusOK, gin.H{"status": "ended"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": a.checkDebugPort(c.Request.Context(), owner, v.MachineID, v.Port)})
}
