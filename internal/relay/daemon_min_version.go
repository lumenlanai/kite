package relay

import (
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"
)

type belowMinAdmission struct {
	restricted, closeNow bool
	cause, target        string
}

type belowMinBackoff struct {
	target   string
	failures int
	until    time.Time
}

type belowMinMemo struct {
	reason wire.UpdateWaitReason
	at     time.Time
}

type restrictedDaemon struct {
	gen  uint64
	conn *wsConn
	wake chan struct{}
}

type restrictedDaemons struct {
	mu      sync.Mutex
	nextGen uint64
	live    map[string]restrictedDaemon
	backoff map[string]belowMinBackoff
	memo    map[string]belowMinMemo
}

func (a *App) belowMinDecision(machineID string, hello wire.Hello) belowMinAdmission {
	minimum := a.cfg.DaemonMinVersion
	if minimum == "" {
		return belowMinAdmission{}
	}
	cmp, err := release.Compare(hello.Version, minimum)
	if err != nil {
		return belowMinAdmission{cause: "version_incomparable"}
	}
	var latest *release.Manifest
	var viaVerified bool
	if check := a.daemonRelease; check != nil {
		check.mu.Lock()
		latest = check.latest
		viaVerified = latest != nil && check.verified[latest.DataVia] != nil
		check.mu.Unlock()
	}
	var atIntermediate bool
	var target string
	if latest != nil {
		older, _ := release.Compare(hello.Version, latest.Version)
		if older < 0 && latest.DataVia != "" {
			step, _ := release.Compare(hello.Version, latest.DataVia)
			atIntermediate = step == 0
			if step >= 0 {
				target = latest.Version
			} else if viaVerified {
				target = latest.DataVia
			}
		} else if older < 0 {
			target = latest.Version
		}
	}
	if cmp >= 0 && !atIntermediate {
		return belowMinAdmission{}
	}
	if !wire.HasCap(hello.Caps, wire.CapAutoUpdate) {
		return belowMinAdmission{restricted: true, closeNow: true, cause: "cannot_self_update", target: target}
	}
	a.restrictedDaemons.mu.Lock()
	backoff := a.restrictedDaemons.backoff[machineID]
	a.restrictedDaemons.mu.Unlock()
	if target != "" && (target == backoff.target && a.sessions.now().Before(backoff.until) || slices.Contains(hello.FailedVersions, target)) {
		return belowMinAdmission{restricted: true, closeNow: true, cause: "update_failed", target: target}
	}
	return belowMinAdmission{restricted: true, cause: "updating", target: target}
}

// replaceRestrictedDaemon runs under identityMu at admission to order replacements.
func (a *App) replaceRestrictedDaemon(id string, conn *wsConn, restricted bool) (restrictedDaemon, *wsConn) {
	s := &a.restrictedDaemons
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.live[id]
	if !restricted {
		delete(s.live, id)
		delete(s.backoff, id)
		delete(s.memo, id)
		return restrictedDaemon{}, prev.conn
	}
	if s.live == nil {
		s.live = make(map[string]restrictedDaemon)
		s.backoff = make(map[string]belowMinBackoff)
		s.memo = make(map[string]belowMinMemo)
	}
	s.nextGen++
	current := restrictedDaemon{gen: s.nextGen, conn: conn, wake: make(chan struct{}, 1)}
	s.live[id] = current
	return current, prev.conn
}

// retireLiveDaemonLocked removes the machine's normal hub connection, if any,
// before a restricted connection takes over. Caller holds identityMu and this
// machine's ingress gate (acquired outside identityMu); the returned connection
// is closed by the caller after unlocking, and its read loop's cleanup finishes
// the offline bookkeeping.
func (a *App) retireLiveDaemonLocked(machineID string) *wsConn {
	prev, ok := a.hub.DaemonConn(machineID)
	if !ok || prev == nil {
		return nil
	}
	a.hub.removeDaemonHeld(machineID, prev)
	a.registry.Disconnect(machineID)
	return prev
}

func (a *App) wakeRestrictedDaemons() {
	s := &a.restrictedDaemons
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, current := range s.live {
		select {
		case current.wake <- struct{}{}:
		default:
		}
	}
}

func (a *App) noteBelowMin(id string, gen uint64, hello wire.Hello, decision belowMinAdmission, failed bool) bool {
	now := a.sessions.now()
	reason := wire.UpdateWaitReason{Code: "below_min_version", MinVersion: a.cfg.DaemonMinVersion,
		Version: hello.Version, Cause: decision.cause, Target: decision.target}
	s := &a.restrictedDaemons
	s.mu.Lock()
	if s.live[id].gen != gen {
		s.mu.Unlock()
		return false
	}
	if failed {
		backoff := s.backoff[id]
		if backoff.target != decision.target {
			backoff = belowMinBackoff{target: decision.target}
		}
		delays := [...]time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}
		backoff.until = now.Add(delays[backoff.failures])
		backoff.failures = min(backoff.failures+1, len(delays)-1)
		s.backoff[id] = backoff
	} else if decision.target != "" && s.backoff[id].target != decision.target {
		delete(s.backoff, id)
	}
	memo := s.memo[id]
	if memo.reason == reason && now.Sub(memo.at) < 10*time.Minute {
		s.mu.Unlock()
		a.metrics.belowMinRejections.WithLabelValues(decision.cause, "hit").Inc()
		return true
	}
	s.memo[id] = belowMinMemo{reason: reason, at: now}
	changed := a.registry.SetBelowMin(id, &reason)
	s.mu.Unlock()
	a.metrics.belowMinRejections.WithLabelValues(decision.cause, "miss").Inc()
	a.log.Warn("daemon restricted by minimum version", zap.String("machine", id),
		zap.String("version", hello.Version), zap.String("target", decision.target), zap.String("cause", decision.cause))
	if changed {
		a.broadcastFleet()
	}
	return true
}

func (a *App) serveRestrictedDaemon(id string, current restrictedDaemon, hello wire.Hello, decision belowMinAdmission) {
	conn := current.conn
	defer func() {
		conn.close()
		s := &a.restrictedDaemons
		s.mu.Lock()
		if s.live[id].gen == current.gen {
			delete(s.live, id)
		}
		s.mu.Unlock()
	}()
	closeBelowMin := func() {
		_ = conn.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4409, "below_min_version"), time.Now().Add(writeWait))
	}
	// Verification can finish between the admission decision and registration.
	if latestDecision := a.belowMinDecision(id, hello); latestDecision.restricted {
		decision = latestDecision
	}
	if !a.noteBelowMin(id, current.gen, hello, decision, false) {
		return
	}
	if decision.closeNow {
		closeBelowMin()
		return
	}
	incoming := make(chan wire.Frame)
	go func() {
		defer close(incoming)
		for {
			kind, raw, err := conn.ws.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.ws.SetReadDeadline(time.Now().Add(pongWait))
			var frame wire.Frame
			if kind != websocket.TextMessage || json.Unmarshal(raw, &frame) != nil ||
				(frame.Type != wire.TypeHeartbeat && frame.Type != wire.TypeDaemonUpgradeStatus) {
				a.metrics.restrictedFramesDropped.Inc()
				continue
			}
			select {
			case incoming <- frame:
			case <-conn.closed:
				return
			}
		}
	}()
	// This goroutine is the only application writer, including the close frame.
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	var heartbeaten, installing bool
	var sentTarget string
	for {
		if decision.closeNow {
			closeBelowMin()
			return
		}
		if heartbeaten && !installing && sentTarget == "" && decision.target != "" {
			frame, _ := wire.NewFrame(wire.TypeDaemonUpgrade, wire.DaemonUpgrade{TargetVersion: decision.target, Force: true, Reason: "below_min_version"})
			if !conn.enqueue(frame) {
				return
			}
			sentTarget = decision.target
		}
		select {
		case <-conn.closed:
			return
		case <-ticker.C:
			_ = conn.ws.SetWriteDeadline(time.Now().Add(writeWait))
			if conn.ws.WriteMessage(websocket.PingMessage, nil) != nil {
				return
			}
		case msg := <-conn.send:
			if !conn.writeOut(msg) {
				return
			}
		case <-current.wake:
			next := a.belowMinDecision(id, hello)
			if !next.restricted {
				return
			}
			if next != decision && !a.noteBelowMin(id, current.gen, hello, next, false) {
				return
			}
			decision = next
		case frame, ok := <-incoming:
			if !ok {
				return
			}
			if frame.Type == wire.TypeHeartbeat {
				var heartbeat wire.Heartbeat
				if frame.Decode(&heartbeat) == nil {
					heartbeaten, installing = true, heartbeat.UpgradeInProgress
				}
				continue
			}
			var status wire.DaemonUpgradeStatus
			if frame.Decode(&status) != nil || sentTarget == "" || status.TargetVersion != sentTarget {
				continue
			}
			mapped, _ := upgradeStatusFromEvent(status)
			if mapped == "failed" || status.Event == "failed" || status.Event == "rolled-back" {
				failure := belowMinAdmission{restricted: true, closeNow: true, cause: "update_failed", target: sentTarget}
				if a.noteBelowMin(id, current.gen, hello, failure, true) {
					closeBelowMin()
				}
				return
			}
		}
	}
}

// onMachineRemoved forgets a removed machine, including its restricted connection.
func (a *App) onMachineRemoved(machineID string) {
	a.forgetMachinePurposes(machineID)
	if _, prior := a.replaceRestrictedDaemon(machineID, nil, false); prior != nil {
		prior.close()
	}
}

// daemonReleaseVersions lists the manifests the release check verifies; a
// minimum version also needs the latest release (and its intermediate version),
// and so does a site without a pinned version, whose installers install the latest.
func daemonReleaseVersions(cfg *Config) []string {
	versions := []string{cfg.DaemonVersion, cfg.DaemonManualVersion}
	if cfg.DaemonMinVersion != "" || cfg.DaemonVersion == "" {
		versions = append(versions, latestDaemonRelease)
	}
	return versions
}
