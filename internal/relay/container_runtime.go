package relay

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type containerPendingSession struct {
	powerResume bool
	member      *ext.ContainerMemberStart
	request     string
	run         func(context.Context) error
}
type containerDeadline struct {
	at       int64
	id, kind string
	epoch    int64 // Plugin deadline kinds define this value; retries carry it unchanged.
	attempt  int
}
type containerDeadlineHeap []containerDeadline

// containerStartDeadline bounds a start from the `start` transition until the
// conversation is up. A cold ECI start measured on 11-18 took 58 s from group
// creation to daemon online (36 s of it pulling the image); the daemon then
// gives DSH up to 100 s (runtimeACPBudget) to open its ACP session. The old
// 120 s cut that second budget to 62 s, so the deadline covers both with margin.
const containerStartDeadline = 4 * time.Minute

func (h containerDeadlineHeap) Len() int           { return len(h) }
func (h containerDeadlineHeap) Less(i, j int) bool { return h[i].at < h[j].at }
func (h containerDeadlineHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *containerDeadlineHeap) Push(value any)    { *h = append(*h, value.(containerDeadline)) }
func (h *containerDeadlineHeap) Pop() any {
	old := *h
	v := old[len(old)-1]
	*h = old[:len(old)-1]
	return v
}

// Only timer identities, pending starts and live-session facts are retained.
// No database row or operations flag is cached here.
type containerRuntime struct {
	mu             sync.Mutex
	onlineLocks    keyedLock
	pending        map[string]*containerPendingSession
	memberReleases map[string]*ext.ContainerMemberStart
	stopAfter      map[string]bool
	machines       map[string]string
	active         map[string]bool
	forgetActivity func(string)
	created        map[string]bool
	finishing      map[string]bool
	ready          map[string]bool
	deadlines      containerDeadlineHeap
	releases       map[string]containerRelease
}

// containerReleaseRetries spaces the attempts to free a container's cloud
// resources. The last interval repeats until one succeeds.
var containerReleaseRetries = [...]time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// containerRelease is how far the retries of one failed release have got.
type containerRelease struct {
	failures int
	next     int64
}

func containerReleaseDelay(failures int) int64 {
	return containerReleaseRetries[min(failures, len(containerReleaseRetries)-1)].Milliseconds()
}

// containerReleasePosition works out from the stored times how many retries are
// behind a release and when the next is due. A restarted relay continues there
// instead of starting over with the short intervals.
func containerReleasePosition(v containerRecord, now int64) (failures int, next int64) {
	next = max(v.UpdatedAtMS, v.SavedAtMS) + containerReleaseDelay(0)
	for next <= now {
		failures++
		delay := containerReleaseDelay(failures)
		if failures >= len(containerReleaseRetries) {
			next += (now - next) / delay * delay
		}
		next += delay
	}
	return failures, next
}

func (r *containerRuntime) beginRelease(v containerRecord, now int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, known := r.releases[v.ID]; !known {
		failures, _ := containerReleasePosition(v, now)
		r.releases[v.ID] = containerRelease{failures: failures}
	}
}

func (r *containerRuntime) startRelease(id string) {
	if r != nil {
		r.mu.Lock()
		r.releases[id] = containerRelease{}
		r.mu.Unlock()
	}
}

func (r *containerRuntime) releaseDone(id string) {
	if r != nil {
		r.mu.Lock()
		delete(r.releases, id)
		r.mu.Unlock()
	}
}

func (r *containerRuntime) releaseFailed(id string, now int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	release := r.releases[id]
	if release.next > now {
		return // already scheduled
	}
	r.releases[id] = containerRelease{failures: release.failures + 1, next: now + containerReleaseDelay(release.failures)}
	heap.Push(&r.deadlines, containerDeadline{at: r.releases[id].next, id: id, kind: "release"})
}

func (r *containerRuntime) resumeRelease(v containerRecord, now int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	failures, next := containerReleasePosition(v, now)
	r.releases[v.ID] = containerRelease{failures: failures + 1, next: next}
	heap.Push(&r.deadlines, containerDeadline{at: next, id: v.ID, kind: "release"})
}

func (r *containerRuntime) releaseScheduled(id string, now int64) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.releases[id].next > now
}

func (r *containerRuntime) requestStop(id string) { r.mu.Lock(); r.stopAfter[id] = true; r.mu.Unlock() }
func (r *containerRuntime) push(d containerDeadline) {
	r.mu.Lock()
	heap.Push(&r.deadlines, d)
	r.mu.Unlock()
}
func (r *containerRuntime) due(now int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.deadlines) > 0 && r.deadlines[0].at <= now
}
func (r *containerRuntime) pop(now int64) (containerDeadline, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.deadlines) == 0 || r.deadlines[0].at > now {
		return containerDeadline{}, false
	}
	return heap.Pop(&r.deadlines).(containerDeadline), true
}
func (r *containerRuntime) record(v containerRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.MachineID.Valid {
		r.machines[v.MachineID.String] = v.ID
	}
	switch v.State {
	case "starting":
		delete(r.releases, v.ID)
		heap.Push(&r.deadlines, containerDeadline{at: v.UpdatedAtMS + containerStartDeadline.Milliseconds(), id: v.ID, kind: "start", epoch: v.UpdatedAtMS})
	case "idle":
		heap.Push(&r.deadlines, containerDeadline{at: v.IdleDeadlineMS, id: v.ID, kind: "idle"})
	case "stopped", "start_failed", "out_of_stock", ext.ContainerUsageLimited, "archived", "released":
		delete(r.created, v.ID)
		delete(r.finishing, v.ID)
		delete(r.ready, v.ID)
		if r.forgetActivity != nil {
			r.forgetActivity(v.ID)
		}
		delete(r.pending, v.ID)
		delete(r.stopAfter, v.ID)
		delete(r.active, v.ID)
		if v.State == "stopped" && v.Restarting {
			heap.Push(&r.deadlines, containerDeadline{at: v.UpdatedAtMS + 30_000, id: v.ID, kind: "restart", epoch: v.UpdatedAtMS})
		}
		for machine, id := range r.machines {
			if id == v.ID {
				delete(r.machines, machine)
			}
		}
	}
}

type containerAdmissionError = ext.ContainerAdmissionError

func containerWireState(v containerRecord, blocks int) wire.ContainerState {
	return wire.ContainerState{ContainerID: v.ID, Name: v.Name, NameCustom: v.NameCustom, Restarting: v.Restarting, Agent: v.Agent, Channel: v.Channel, Purpose: v.Purpose, State: v.State, Code: v.LastCode, MachineID: v.MachineID.String, IdleDeadline: v.IdleDeadlineMS, ArchiveDeadline: v.ArchiveDeadlineMS, SavedAt: v.SavedAtMS, SavedBytes: v.SavedBytes, BlocksCharged: blocks}
}

func (a *App) saveContainerBackground(containerState containerRuntimeState, owner, id, event string) {
	ctx, cancel := context.WithTimeout(schedule.WithSource(a.backgroundParent(), "ca1.container.save"), 65*time.Minute)
	defer cancel()
	if _, err := containerState.service.saveAndRelease(ctx, owner, id, event); err != nil {
		containerState.retrySaving(id)
		a.log.Warn("container save or release will retry", append([]zap.Field{zap.String("container", id), zap.String("event", event)}, containerState.service.errorFields(err)...)...)
	}
}

// retrySaving covers failures outside the release, which schedules its own retry.
func (s containerRuntimeState) retrySaving(id string) {
	if now := s.service.millis(); !s.control.releaseScheduled(id, now) {
		s.control.push(containerDeadline{at: now + (10 * time.Minute).Milliseconds(), id: id, kind: "saving"})
	}
}

func (a *App) retryContainerRelease(containerState containerRuntimeState, id string) {
	ctx, cancel := context.WithTimeout(schedule.WithSource(a.backgroundParent(), "ca1.container.release.retry"), 5*time.Minute)
	defer cancel()
	if err := containerState.service.retryRelease(ctx, id); err != nil {
		a.log.Warn("container release will retry", append([]zap.Field{zap.String("container", id), zap.String("source", "release_retry")}, containerState.service.errorFields(err)...)...)
	}
}
func (a *App) containerDeadlineRound(ctx context.Context) (schedule.Outcome, error) {
	containerState := a.loadContainerState()
	if containerState.control == nil {
		return schedule.Idle, nil
	}
	did := false
	for batch := 0; batch < 32; batch++ {
		deadline, ok := containerState.control.pop(containerState.service.millis())
		if !ok {
			break
		}
		did = true
		if err := a.runContainerDeadline(ctx, containerState, deadline); err != nil {
			deadline.attempt++
			a.log.Warn("container deadline will retry", append([]zap.Field{zap.String("container", deadline.id), zap.String("kind", deadline.kind), zap.Int("attempt", deadline.attempt)}, containerState.service.errorFields(err)...)...)
			deadline.at = containerState.service.millis() + time.Minute.Milliseconds()
			containerState.control.push(deadline)
		}
	}
	if !did {
		return schedule.Idle, nil
	}
	return schedule.Worked, nil
}
func (a *App) runContainerDeadline(ctx context.Context, containerState containerRuntimeState, d containerDeadline) error {
	if d.kind == "member_release" {
		containerState.control.mu.Lock()
		m := containerState.control.memberReleases[d.id]
		containerState.control.mu.Unlock()
		if m == nil {
			return nil
		}
		if err := a.containerSessions.ReleaseContainerMember(ctx, m); err != nil {
			return err
		}
		containerState.control.mu.Lock()
		delete(containerState.control.memberReleases, d.id)
		containerState.control.mu.Unlock()
		return nil
	}
	v, err := containerState.service.store.getByID(ctx, d.id)
	if errors.Is(err, sql.ErrNoRows) {
		if forget := containerState.control.forgetActivity; forget != nil {
			forget(d.id)
		}
		return nil
	}
	if err != nil {
		return err
	}
	now := containerState.service.millis()
	switch d.kind {
	case "run_start":
		if a.containerRuns == nil {
			return nil
		}
		run, err := a.containerRuns.Status(ctx, v.ID)
		if err != nil {
			return err
		}
		if run.State == "starting" {
			err = a.finishHostedRun(ctx, run.Owner, run.ID, "failed", ext.RunStartFailed)
			return err
		}
	case "run_interrupt", "run_timeout":
		if containerState.control.runFinishing(v.ID) {
			return nil
		}
		if a.containerRuns == nil {
			return nil
		}
		run, err := a.containerRuns.Status(ctx, v.ID)
		if err != nil {
			return err
		}
		if run.State != "running" {
			return nil
		}
		if d.kind == "run_interrupt" {
			a.interruptHostedRun(run.Owner, v.ID, run.ID)
			containerState.control.push(containerDeadline{at: time.Now().Add(30 * time.Second).UnixMilli(), id: v.ID, kind: "run_timeout"})
		} else {
			err = a.finishHostedRun(ctx, run.Owner, run.ID, "timed_out", ext.RunTimeout)
			return err
		}
	case "start":
		if v.State == "starting" && v.UpdatedAtMS == d.epoch && now >= d.at {
			a.logContainerStartDeadline(ctx, containerState, v, now)
			v, err = containerState.service.transition(ctx, v.Owner, v.ID, "start_failed")
			if err == nil {
				a.endContainerStartSessions(v)
				_, err = containerState.service.releaseInstance(ctx, v)
			}
			return err
		}
	case "idle":
		if v.State == "idle" && v.IdleDeadlineMS == d.at && now >= d.at {
			go func() {
				ctx, cancel := context.WithTimeout(schedule.WithSource(a.backgroundParent(), "ca1.container.idle"), 65*time.Minute)
				defer cancel()
				if err := containerState.service.idleTick(ctx, v.Owner, v.ID); err != nil {
					containerState.retrySaving(v.ID)
				}
			}()
		}
	case "restart":
		if v.State == "stopped" && v.Restarting && v.UpdatedAtMS == d.epoch {
			_, err = containerState.service.startContainer(ctx, v.Owner, v.ID, true)
			return err
		}
	case "release":
		switch {
		case v.State == "saving":
			go a.saveContainerBackground(containerState, v.Owner, v.ID, "")
		case v.ProviderRef != "" && containerInactive(v):
			go a.retryContainerRelease(containerState, v.ID)
		default:
			containerState.control.releaseDone(v.ID)
		}
	case "saving":
		if v.State == "saving" {
			go a.saveContainerBackground(containerState, v.Owner, v.ID, "")
		}
	case "lost":
		if (v.State == "running" || v.State == "idle") && v.MachineID.Valid && !a.hub.DaemonOnline(v.MachineID.String) {
			if containerState.service.holdLost != nil && containerState.service.holdLost(ctx, v) {
				return nil
			}
			if v.Purpose == "run" {
				run, err := a.containerRuns.Status(ctx, v.ID)
				if err != nil {
					return err
				}
				err = a.finishHostedRun(ctx, run.Owner, run.ID, "failed", ext.RunLost)
				return err
			}
			v, err = containerState.service.transition(ctx, v.Owner, v.ID, "lost")
			if err == nil {
				_, err = containerState.service.releaseInstance(ctx, v)
			}
			return err
		}
	default:
		if a.containerRuntimeProvider != nil {
			return a.containerRuntimeProvider.RunDeadline(ctx, v, ext.ContainerDeadline{At: d.at, ID: d.id, Kind: d.kind, Epoch: d.epoch, Attempt: d.attempt}, now)
		}

	}
	return nil
}

// logContainerStartDeadline records, before the start is abandoned, how far the
// container got: the relay's own milestones and the cloud's view of the group.
// Diagnostics never block the transition; a failed lookup is logged as such.
func (a *App) logContainerStartDeadline(ctx context.Context, containerState containerRuntimeState, v containerRecord, now int64) {
	containerState.control.mu.Lock()
	created, ready, pending := containerState.control.created[v.ID], containerState.control.ready[v.ID], containerState.control.pending[v.ID] != nil
	containerState.control.mu.Unlock()
	var phases []string
	if v.MachineID.Valid {
		for _, s := range a.sessions.ListByMachine(v.MachineID.String) {
			phases = append(phases, string(s.Phase))
		}
	}
	fields := []zap.Field{zap.String("container", v.ID), zap.String("owner", shortOwner(v.Owner)), zap.Int64("waitedSec", (now-v.UpdatedAtMS)/1000), zap.Bool("created", created), zap.Bool("enrolled", v.MachineID.Valid), zap.Bool("daemonOnline", v.MachineID.Valid && a.hub.DaemonOnline(v.MachineID.String)), zap.Bool("ready", ready), zap.Bool("pendingConversation", pending), zap.Strings("sessionPhases", phases)}
	var ref containerprovider.Reference
	if v.ProviderRef == "" || json.Unmarshal([]byte(v.ProviderRef), &ref) != nil || containerState.service.provider == nil {
		a.log.Error("container start deadline reached", append(fields, zap.String("groupStatus", "unknown"), zap.Bool("providerRef", v.ProviderRef != ""))...)
		return
	}
	statusCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	status, err := containerState.service.provider.Status(statusCtx, ref)
	fields = append(fields, zap.String("groupStatus", status.State), zap.Bool("groupResolved", status.Reference.GroupID != ""))
	if status.Detail != nil {
		fields = append(fields, zap.Any("events", status.Detail.Events), zap.Any("containers", status.Detail.Containers))
	}
	if err != nil {
		fields = append(fields, containerState.service.errorFields(err)...)
	}
	a.log.Error("container start deadline reached", fields...)
}

// endContainerStartSessions ends conversations already dispatched into a
// container whose start failed. Machine removal follows only after the cloud
// resources are verified gone, which can take a release sweep; until then the
// conversation would stay listed as running with nothing behind it.
func (a *App) endContainerStartSessions(v containerRecord) {
	if !v.MachineID.Valid || a.sessions == nil {
		return
	}
	for _, s := range a.sessions.ListByMachine(v.MachineID.String) {
		if s.EndedAt != nil {
			continue
		}
		a.killDaemonSession(v.MachineID.String, s.ID)
		if _, _, err := a.sessions.DoneDurable(s.ID, wire.DSRErrorStartFailed, false); err != nil {
			a.log.Warn("container start session cleanup pending", zap.String("container", v.ID), zap.String("session", s.ID), zap.Error(err))
			continue
		}
		_ = a.publishCurrentPhase(s.ID)
	}
	a.broadcastFleet()
}
func (a *App) restoreContainerRuntime(ctx context.Context, containerState containerRuntimeState) error {
	rows, err := containerState.service.store.runtimeRows(ctx)
	if err != nil {
		return err
	}
	for _, v := range rows {
		containerState.control.record(v)
		if v.State == "starting" && v.ProviderRef != "" {
			containerState.control.mu.Lock()
			containerState.control.created[v.ID] = true
			containerState.control.mu.Unlock()
		}
		if v.MachineID.Valid {
			a.registry.setContainerProjection(v.MachineID.String, v.ID, v.Channel)
			if v.Purpose == "interactive" {
				a.registry.setContainerMachineState(v.MachineID.String, v.ID, v.Name, v.PowerState(), v.Channel)
			}
		}
		if a.containerRuntimeProvider != nil {
			if err := a.containerRuntimeProvider.RestoreRuntime(ctx, v); err != nil {
				return err
			}
		}
		if v.State == "running" || v.State == "idle" {
			containerState.control.push(containerDeadline{at: time.Now().Add(2 * time.Minute).UnixMilli(), id: v.ID, kind: "lost"})
		}
		switch now := containerState.service.millis(); {
		case v.State == "saving" && (v.ProviderRef == "" || containerSaveResult(v) == ""):
			containerState.control.push(containerDeadline{at: now, id: v.ID, kind: "saving"})
		case v.State == "saving", v.ProviderRef != "" && containerInactive(v):
			containerState.control.resumeRelease(v, now)
		}
	}
	return nil
}
func (a *App) sweepContainers(ctx context.Context, kind string) error {
	containers := a.Operations()
	owners, err := containers.store.sweepOwners(ctx, kind, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	var failures []error
	for _, owner := range owners {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if kind != "release" && a.containerProduct.ArchiveStopped != nil {
			if err = a.containerProduct.ArchiveStopped(ctx, owner); err != nil {
				failures = append(failures, err)
				continue
			}
		}
		if kind == "release" {
			err = containers.releaseSweep(ctx, owner)
		} else {
			err = containers.archiveSweep(ctx, owner)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (r *containerRuntime) markRunFinishing(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finishing[id] {
		return false
	}
	r.finishing[id] = true
	if r.forgetActivity != nil {
		r.forgetActivity(id)
	}
	return true
}
func (r *containerRuntime) runFinishing(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finishing[id]
}
