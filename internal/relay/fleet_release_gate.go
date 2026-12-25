package relay

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

var releaseGatePoll = 5 * time.Second

type releaseGate struct {
	mu    sync.RWMutex
	value string
}

// fleetReleaseGate joins the shared rollout decision with this composition's release service.
type fleetReleaseGate struct {
	app *App
	ext.ReleaseAccess
}

func (g fleetReleaseGate) WebLiveVersion() string {
	if g.app.cfg.ReleaseGateFile == "" {
		return g.app.cfg.WebVersion
	}
	g.app.webReleaseGate.mu.RLock()
	defer g.app.webReleaseGate.mu.RUnlock()
	return g.app.webReleaseGate.value
}

func (g fleetReleaseGate) RolloutOpen() bool {
	if !g.app.cfg.DaemonAutoupdate {
		return false
	}
	if g.app.cfg.ReleaseGateFile == "" {
		return true
	}
	_, live, ok, err := parseWebVersion(g.WebLiveVersion())
	_, target, targetOK, targetErr := parseWebVersion(g.app.cfg.WebVersion)
	return ok && targetOK && err == nil && targetErr == nil && !webVersionLess(live, target)
}

func (a *App) readReleaseGate() {
	value := ""
	if b, err := os.ReadFile(a.cfg.ReleaseGateFile); err == nil {
		// The privileged deployment writer owns the marker; malformed values fail closed.
		raw := strings.TrimSpace(string(b))
		if norm, _, ok, err := parseWebVersion(raw); err == nil && ok && norm == raw {
			value = norm
		}
	}
	old := a.releaseHooks().WebLiveVersion()
	wasOpen := a.releaseHooks().RolloutOpen()
	a.webReleaseGate.mu.Lock()
	a.webReleaseGate.value = value
	a.webReleaseGate.mu.Unlock()
	if old != value {
		a.onReleaseGateChanged(wasOpen)
	}
}

func (a *App) onReleaseGateChanged(wasOpen bool) {
	a.broadcastWebVersion()
	if !wasOpen && a.releaseHooks().RolloutOpen() {
		for _, m := range a.registry.List() {
			if m.Online {
				a.wakeUpgrade(m.ID)
			}
		}
	}
	a.broadcastFleet()
}

func (a *App) runReleaseGate(ctx context.Context) {
	if a.daemonRelease != nil || a.installRelease != nil {
		checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		a.checkDaemonReleases(checkCtx)
		cancel()
		go a.startSBJob(ctx, "sb.release.daemon_check", nil)
	}
	if a.deliveries != nil {
		rows, err := a.deliveries.recentNonBlankDraftSessions(ctx, time.Now().Add(-upgradeComposingTTL))
		if err != nil {
			a.log.Warn("升级排空草稿活动回填失败", zap.Error(err))
			return
		}
		for sid, at := range rows {
			a.draftActivity.note(sid, true, at)
		}
	}
	if a.cfg.ReleaseGateFile == "" {
		return
	}
	a.readReleaseGate()
	a.log.Info(fmt.Sprintf("fleet 自更新配置 target=%s autoupdate=%t gate=%s", a.cfg.DaemonVersion, a.cfg.DaemonAutoupdate, a.releaseHooks().WebLiveVersion()))
	a.startSBJob(ctx, "sb.release.web_gate", nil)
}

// Poll through the existing scheduler: the marker is a local file; an unchanged
// value causes no broadcast, database access or per-machine reevaluation.
func (a *App) releaseGateJob(budget schedule.Budget) schedule.Job {
	job := sbSpec("sb.release.web_gate", releaseGatePoll, budget,
		func(context.Context) (bool, error) { return a.cfg.ReleaseGateFile != "", nil },
		sbWork(func(context.Context) { a.readReleaseGate() }))
	job.Spec.FixedInterval = true
	job.Spec.IdleMax = releaseGatePoll
	return job
}

func (a *App) broadcastWebVersion() {
	if p := a.webVersionPayload(); p != nil {
		if f, err := wire.NewFrame(wire.TypeWebVersion, p); err == nil {
			a.hub.BroadcastFilteredConn(f, func(*wsConn) bool { return true })
		}
	}
}
