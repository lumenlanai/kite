package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/lib/containerprovider"
	"github.com/lumenlanai/kite/wire"
)

const (
	teamCodeWorkspaceBusy           = ext.TeamCodeWorkspaceBusy
	teamCodeWorkspaceCleanupPending = ext.TeamCodeWorkspaceCleanupPending
)

var errTeamWorkspaceRestore = ext.ErrTeamWorkspaceRestore

type containerSnapshot = ext.ContainerSnapshot

type containerPolicy struct {
	IdleTimeout time.Duration
	Archive     bool
}

var cloudContainerPolicy = containerPolicy{IdleTimeout: time.Hour, Archive: true}

// All lifecycle writes pass through transition, with the database row locked.
// Network adapters are injected; unavailable adapters fail closed.
type containerService struct {
	store            *containerStore
	root             func() context.Context
	async            bool
	provider         containerprovider.Provider
	providerName     string
	policy           *containerPolicy
	now              func() time.Time
	locks            keyedLock
	admit            func(context.Context, containerRecord) error
	platformEnabled  func(context.Context) (bool, error)
	teamGatewayReady bool
	place            func(context.Context, containerRecord) error
	byokReady        func(context.Context, string, string) bool
	image            func(string) string
	bootstrap        func(context.Context, containerRecord) (map[string]string, error)
	charge           func(context.Context, containerRecord) error
	beforeStop       func(context.Context, containerRecord)
	holdLost         func(context.Context, containerRecord) bool
	save             func(context.Context, containerRecord) (containerSnapshot, error)
	export           func(context.Context, containerRecord) (string, error)
	releaseSnapshot  func(context.Context, containerRecord) error
	afterSave        func(ctx context.Context, v containerRecord, first int64) error
	publish          func(containerRecord)
	notify           func(context.Context, containerRecord, string) error
	retireMachine    func(context.Context, containerRecord) error
	parkMachine      func(context.Context, containerRecord, string) error
	locale           func(string) agenttext.Locale
	created          func(containerRecord)
	// restore puts a team workspace backup into the volumes before the container is created.
	restore func(context.Context, containerRecord) error
	retries *containerRuntime // schedules the next try after a failed release
	log     *zap.Logger
}

// containerErrorDescriber 是能把自家云 API 出错展开成日志字段的云资源 provider（公网版 ECI 的 provider 闸门）。
type containerErrorDescriber interface {
	ErrorFields(err error) []zap.Field
}

// errorFields 把容器生命周期里的出错展开成日志字段：provider 能说明自家出错细节时交给它，否则只记错误原文。
func (s *containerService) errorFields(err error) []zap.Field {
	if s != nil {
		if d, ok := s.provider.(containerErrorDescriber); ok {
			return d.ErrorFields(err)
		}
	}
	if err == nil {
		return nil
	}
	return []zap.Field{zap.String("error", err.Error())}
}

func (s *containerService) logger() *zap.Logger {
	if s.log == nil {
		return zap.NewNop()
	}
	return s.log
}

// shortOwner keeps logs correlatable per account without printing the full id.
func shortOwner(owner string) string {
	if r := []rune(owner); len(r) > 8 {
		return string(r[:8])
	}
	return owner
}

func (s *containerService) millis() int64 {
	if s != nil && s.now != nil {
		return s.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (s *containerService) lifecyclePolicy() containerPolicy {
	if s.policy == nil {
		return cloudContainerPolicy
	}
	return *s.policy
}

// containerNext is the single state table, shared by synchronous actions and
// sweeps. An unknown edge is rejected before invoking any cloud side effect.
func containerNext(v containerRecord, event string, now int64, policy containerPolicy, refusalCode string) (containerRecord, error) {
	next, code := "", ""
	switch event {
	case "start":
		switch v.State {
		case "stopped", "start_failed", "out_of_stock", ext.ContainerUsageLimited:
			next = "starting"
		}
	case "usage_refused":
		switch v.State {
		case "stopped", "starting", "idle", "start_failed", "out_of_stock", ext.ContainerUsageLimited:
			next = ext.ContainerUsageLimited
			code = refusalCode
		}
	case "ready_idle":
		if v.State == "starting" {
			next = "idle"
			v.IdleDeadlineMS = containerIdleDeadline(now, policy.IdleTimeout)
		}
	case "online":
		if v.State == "starting" {
			next = "running"
		}
	case "stock":
		if v.State == "starting" {
			next = "out_of_stock"
			code = ContainerOutOfStock
		}
	case "start_failed":
		if v.State == "starting" {
			next = "start_failed"
			code = ext.ContainerStartFailed
		}
	case "restore_failed":
		if v.Channel == "team" && v.State == "starting" {
			next, code = "start_failed", "team_workspace_restore_failed"
		}
	case "daemon_outdated":
		if v.Channel == "team" && (v.State == "starting" || v.State == "running" || v.State == "idle") {
			next, code = "start_failed", "team_daemon_outdated"
		}
	case "turn_ended":
		if v.State == "running" {
			next = "idle"
			v.IdleDeadlineMS = containerIdleDeadline(now, policy.IdleTimeout)
		}
	case "turn_started":
		if v.State == "idle" {
			next = "running"
			v.IdleDeadlineMS = 0
		}
	case "idle_timeout":
		if policy.IdleTimeout > 0 && v.State == "idle" && v.IdleDeadlineMS > 0 && now >= v.IdleDeadlineMS {
			next = "saving"
			code = "container_idle_timeout"
		}
	case "restart":
		if v.State == "running" || v.State == "idle" {
			next = "saving"
			v.Restarting = true
		}
	case "stop", wire.ContainerGatewayUsageLimitReached, "key_revoked":
		if v.State == "running" || v.State == "idle" {
			next = "saving"
			if event != "stop" {
				code = "container_" + event
			}
		}
	case "saved":
		if v.State == "saving" {
			next = "stopped"
		}
	case "save_failed":
		if v.State == "saving" {
			next = "stopped"
			code = ext.ContainerSaveFailed
		}
	case "quota":
		if policy.Archive && v.State == "saving" {
			next = "archived"
			code = ext.ContainerQuotaExceeded
			v.ArchiveDeadlineMS = now + int64(30*24*time.Hour/time.Millisecond)
		}
	case "archive":
		if policy.Archive && v.State == "stopped" {
			next = "archived"
			code = ext.ContainerArchived
			v.ArchiveDeadlineMS = now + int64(30*24*time.Hour/time.Millisecond)
		}
	case "restore":
		if policy.Archive && v.State == "archived" {
			next = "stopped"
			v.ArchiveDeadlineMS = 0
		}
	case "release":
		if policy.Archive && v.State == "archived" && v.ArchiveDeadlineMS > 0 && now >= v.ArchiveDeadlineMS {
			next = "released"
			code = "container_released"
		}
	case "remove":
		if containerInactive(v) {
			next = "released"
			code = "container_released"
			v.ArchiveDeadlineMS = 0
		}
	case "run_ended":
		if v.Purpose == "run" && (v.State == "starting" || v.State == "running" || v.State == "idle") {
			next = "stopped"
		}
	case "lost":
		if v.State == "running" || v.State == "idle" {
			next = "stopped"
			code = ContainerLost
		}
	}
	if next == "" {
		return v, errors.New("invalid_state")
	}
	v.State = next
	if event == "start" || event == "save_failed" || event == "quota" || next == "released" {
		v.Restarting = false
	}
	v.LastCode = code
	if next != "idle" {
		v.IdleDeadlineMS = 0
	}
	// Monotonic milliseconds also distinguish rapid successive starts.
	if now <= v.UpdatedAtMS {
		now = v.UpdatedAtMS + 1
	}
	v.UpdatedAtMS = now
	if v.UpdatedAtMS <= 0 {
		return v, errors.New("invalid_state")
	}
	return v, nil
}

func containerIdleDeadline(now int64, timeout time.Duration) int64 {
	if timeout <= 0 {
		return 0
	}
	return now + timeout.Milliseconds()
}

func (s *containerService) transition(ctx context.Context, owner, id, event string) (containerRecord, error) {
	return s.transitionWithCode(ctx, owner, id, event, "")
}

func (s *containerService) transitionWithCode(ctx context.Context, owner, id, event, refusalCode string) (containerRecord, error) {
	v, err := s.store.mutate(ctx, owner, id, func(v *containerRecord) error {
		next, err := containerNext(*v, event, s.millis(), s.lifecyclePolicy(), refusalCode)
		if err == nil {
			*v = next
		}
		return err
	})
	if err == nil && s.publish != nil {
		s.publish(v)
	}
	if err == nil && v.State == "archived" && s.notify != nil {
		err = s.notify(ctx, v, "archived")
	}
	return v, err
}

func (s *containerService) channelReady(ctx context.Context, v containerRecord) error {
	spec, ok := specFor(v.Agent)
	if !ok || !channelAllowed(spec, v.Channel) {
		return errors.New(ext.ContainerChannelUnsupported)
	}
	if v.Channel == "team" {
		if !s.teamGatewayReady {
			return errors.New(ext.ContainerChannelUnavailable)
		}
	} else if v.Channel == "platform" {
		if s.platformEnabled == nil {
			return errors.New(ext.ContainerChannelUnavailable)
		}
		enabled, err := s.platformEnabled(ctx)
		if err != nil || !enabled {
			return errors.New(ext.ContainerChannelUnavailable)
		}
	} else if s.byokReady == nil || !s.byokReady(ctx, v.Owner, spec.ByokKeyAgent) {
		return errors.New(ext.ContainerKeyMissing)
	}
	return nil
}
func (s *containerService) admission(ctx context.Context, v containerRecord) error {
	if err := s.channelReady(ctx, v); err != nil {
		return err
	}
	if s.admit == nil {
		return errors.New("feature_unavailable")
	}
	return s.admit(ctx, v)
}

func (s *containerService) createContainer(ctx context.Context, owner, agent, channel, name, purpose string, keys ...string) (containerRecord, error) {
	if channel == "team" && (s.providerName != "docker" || purpose != "interactive") {
		return containerRecord{}, errors.New("invalid_arguments")
	}
	spec, ok := specFor(agent)
	if !ok || !channelAllowed(spec, channel) {
		return containerRecord{}, errors.New(ext.ContainerChannelUnsupported)
	}
	now := s.millis()
	v := containerRecord{ID: "dc_" + uuid.NewString(), Owner: owner, Name: name, Agent: agent, Channel: channel, Purpose: purpose, Spec: spec.Spec, State: "stopped", Provider: orDefault(s.providerName, "aliyuneci"), CreatedAtMS: now, UpdatedAtMS: now}
	if channel == "team" {
		v.MachineID = sql.NullString{String: "m_" + strings.ReplaceAll(uuid.NewString(), "-", ""), Valid: true}
	}
	if name != "" && !validContainer(v) {
		return v, errors.New("invalid_arguments")
	}
	if err := s.channelReady(ctx, v); err != nil {
		return v, err
	}
	if len(keys) > 0 {
		v.CreateIdemKey = sql.NullString{String: keys[0], Valid: true}
	}
	if purpose == "interactive" && name == "" {
		locale := agenttext.ZH
		if s.locale != nil {
			locale = s.locale(owner)
		}
		return s.store.createNamed(ctx, v, locale)
	}
	v.NameCustom = purpose == "interactive"
	if channel == "team" && s.place != nil {
		return v, s.place(ctx, v)
	}
	return v, s.store.create(ctx, v)
}

func (s *containerService) startForSession(ctx context.Context, owner, id string) (containerRecord, error) {
	return s.startContainer(ctx, owner, id, false)
}

func (s *containerService) startContainer(ctx context.Context, owner, id string, powerOnly bool) (containerRecord, error) {
	unlock, lockErr := s.locks.LockCtx(ctx, id)
	if lockErr != nil {
		return containerRecord{}, lockErr
	}
	defer unlock()
	return s.startLocked(ctx, owner, id, powerOnly)
}

func (s *containerService) startLocked(ctx context.Context, owner, id string, powerOnly bool) (containerRecord, error) {
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return v, err
	}
	if v.Channel == "team" && v.State == "saving" {
		return v, errors.New(teamCodeWorkspaceBusy)
	}
	if powerOnly && (v.Purpose != "interactive" || v.State != "stopped" && v.State != "start_failed" && v.State != "starting") {
		return v, errors.New(ext.ContainerNotStopped)
	}
	if v.State == "running" || v.State == "idle" || v.State == "starting" {
		return v, s.channelReady(ctx, v)
	}
	if v.ProviderRef != "" {
		if v.Channel != "team" || (v.State != "stopped" && v.State != "start_failed") {
			return v, errors.New(ext.ContainerStartFailed)
		}
		cleanup, cancel := context.WithTimeout(ctx, 20*time.Second)
		v, err = s.releaseInstance(cleanup, v)
		cancel()
		if err != nil {
			s.logger().Warn("team workspace startup cleanup pending", zap.String("workspace", id), zap.String("error", redact.SafeRequestError(err)))
			return v, errors.New(teamCodeWorkspaceCleanupPending)
		}
	}
	if s.provider == nil || s.admit == nil || s.image == nil || s.bootstrap == nil {
		return v, errors.New("feature_unavailable")
	}
	if err = s.admission(ctx, v); err != nil {
		var refusal *ext.ContainerRefusal
		if errors.As(err, &refusal) {
			failed, transitionErr := s.transitionWithCode(ctx, owner, id, "usage_refused", refusal.Code)
			if transitionErr != nil {
				return failed, transitionErr
			}
			return failed, err
		}
		return v, err
	}
	env, err := s.bootstrap(ctx, v)
	if err != nil {
		return v, err
	}
	v, err = s.transition(ctx, owner, id, "start")
	if err != nil {
		if err.Error() == ext.ContainerBusy {
			busy, lookupErr := s.store.activeInteractive(ctx, owner)
			if lookupErr == nil {
				return v, &containerAdmissionError{Code: ext.ContainerBusy, Container: busy}
			}
		}
		return v, err
	}
	if s.async {
		root := context.Background()
		if s.root != nil {
			root = s.root()
		}
		go func() {
			if _, err := s.startInstance(root, v, env); err != nil && s.publish != nil {
				current, getErr := s.store.get(root, v.Owner, v.ID)
				if getErr == nil {
					s.publish(current)
				}
			}
		}()
		return v, nil
	}
	return s.startInstance(ctx, v, env)
}
func (s *containerService) startInstance(ctx context.Context, v containerRecord, env map[string]string) (containerRecord, error) {
	owner, id := v.Owner, v.ID
	var err error
	spec, _ := specFor(v.Agent)
	if s.restore != nil && v.Channel == "team" {
		if err := s.restore(ctx, v); err != nil {
			event := "start_failed"
			if errors.Is(err, errTeamWorkspaceRestore) {
				event = "restore_failed"
			}
			s.logger().Warn("team workspace restore failed", zap.String("container", id), zap.String("event", event))
			failed, transitionErr := s.transition(ctx, owner, id, event)
			if transitionErr != nil {
				return failed, transitionErr
			}
			return failed, err
		}
	}
	createCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	ref, createErr := s.provider.Create(createCtx, containerprovider.Request{ID: v.ID, Image: s.image(v.Agent), Spec: v.Spec, ComputeCategories: spec.ComputeCategory, Workdir: spec.Workdir, Env: env, Checkpoint: func(callCtx context.Context, ref containerprovider.Reference) error {
		raw, _ := json.Marshal(ref)
		_, err := s.store.mutate(callCtx, owner, id, func(current *containerRecord) error {
			if current.State != "starting" {
				return errors.New("invalid_state")
			}
			current.ProviderRef = string(raw)
			return nil
		})
		return err
	}, IdempotencyKey: v.ID + ":" + time.UnixMilli(v.UpdatedAtMS).UTC().Format(time.RFC3339Nano)})
	if ref.GroupID != "" || ref.GroupName != "" {
		raw, _ := json.Marshal(ref)
		v, err = s.store.mutate(ctx, owner, id, func(v *containerRecord) error {
			// The start deadline can win while the cloud call is in flight.
			// Preserve its returned allocation even in the failed state.
			if v.State != "starting" && v.State != "start_failed" {
				return errors.New("invalid_state")
			}
			v.ProviderRef = string(raw)
			return nil
		})
		if err != nil {
			return v, err
		}
	}
	if v.State != "starting" {
		if _, err = s.releaseInstance(ctx, v); err != nil {
			s.logger().Warn("container release will retry", append([]zap.Field{zap.String("container", id), zap.String("state", v.State), zap.String("source", "create_after_deadline")}, s.errorFields(err)...)...)
		}
		return v, err
	}
	if createErr != nil {
		event := "start_failed"
		if errors.Is(createErr, containerprovider.ErrOutOfStock) {
			event = "stock"
		}
		s.logger().Error("container create failed", append([]zap.Field{zap.String("container", id), zap.String("owner", shortOwner(owner)), zap.String("event", event), zap.Bool("providerRef", v.ProviderRef != "")}, s.errorFields(createErr)...)...)
		v, err = s.transition(ctx, owner, id, event)
		if err != nil {
			return v, err
		}
		// Keep provider_ref on failed cleanup; releaseInstance schedules the retry.
		if v.ProviderRef != "" {
			if cleaned, cleanupErr := s.releaseInstance(ctx, v); cleanupErr == nil {
				v = cleaned
			} else {
				s.logger().Warn("container release will retry", append([]zap.Field{zap.String("container", id), zap.String("state", v.State), zap.String("source", "create_failed")}, s.errorFields(cleanupErr)...)...)
			}
		}
		return v, createErr
	}
	if s.created != nil {
		s.created(v)
	}
	return v, nil
}

// online is called only after the admitted conversation actually starts (v28).
func (s *containerService) online(ctx context.Context, owner, id, machineID string) (containerRecord, error) {
	unlock, lockErr := s.locks.LockCtx(ctx, id)
	if lockErr != nil {
		return containerRecord{}, lockErr
	}
	defer unlock()
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return v, err
	}
	if v.State == "running" {
		return v, nil
	}
	if v.State != "starting" || machineID == "" || s.charge == nil {
		return v, errors.New("invalid_state")
	}
	if err = s.charge(ctx, v); err != nil {
		return v, err
	}
	v, err = s.store.mutate(ctx, owner, id, func(v *containerRecord) error {
		next, err := containerNext(*v, "online", s.millis(), s.lifecyclePolicy(), "")
		if err != nil {
			return err
		}
		next.MachineID = sql.NullString{String: machineID, Valid: true}
		*v = next
		return nil
	})
	if err == nil && s.publish != nil {
		s.publish(v)
	}
	return v, err
}

func (s *containerService) onTurnState(ctx context.Context, owner, id string, active bool) (containerRecord, error) {
	event := "turn_ended"
	if active {
		event = "turn_started"
	}
	return s.transition(ctx, owner, id, event)
}

// releaseInstance cannot delete a running/idle resource. It only clears the
// persisted reference after the provider has verified both ECI and EIP absence.
func (s *containerService) releaseInstance(ctx context.Context, v containerRecord) (containerRecord, error) {
	switch v.State {
	case "saving", "stopped", "start_failed", "out_of_stock", ext.ContainerUsageLimited, "archived", "released":
	default:
		return v, errors.New("invalid_state")
	}
	if v.ProviderRef == "" {
		return v, nil
	}
	s.retries.beginRelease(v, s.millis())
	released, err := s.releaseReference(ctx, v)
	if err != nil {
		s.retries.releaseFailed(v.ID, s.millis())
	} else {
		s.retries.releaseDone(v.ID)
	}
	return released, err
}

func (s *containerService) releaseReference(ctx context.Context, v containerRecord) (containerRecord, error) {
	if s.provider == nil {
		return v, errors.New("feature_unavailable")
	}
	var ref containerprovider.Reference
	if err := json.Unmarshal([]byte(v.ProviderRef), &ref); err != nil {
		return v, err
	}
	// Resolve and durably save asynchronous allocation metadata BEFORE delete.
	status, statusErr := s.provider.Status(ctx, ref)
	if statusErr != nil {
		return v, statusErr
	}
	if status.Reference != ref {
		if ref.GroupID != "" && status.Reference.GroupID != ref.GroupID {
			return v, errors.New("invalid_state")
		}
		raw, _ := json.Marshal(status.Reference)
		previous := v.ProviderRef
		updated, err := s.store.mutate(ctx, v.Owner, v.ID, func(current *containerRecord) error {
			if current.ProviderRef != previous || current.State != v.State {
				return errors.New("invalid_state")
			}
			current.ProviderRef = string(raw)
			return nil
		})
		if err != nil {
			return v, err
		}
		v = updated
		ref = status.Reference
	}
	if err := s.provider.Delete(ctx, ref); err != nil {
		return v, err
	}
	if s.parkMachine != nil {
		code := "container_stopped"
		if v.LastCode == ContainerLost {
			code = ContainerLost
		}
		if err := s.parkMachine(ctx, v, code); err != nil {
			return v, err
		}
	}
	// Hosted runs are one-shot. Their machine is destroyed when the run's
	// instance is released so that a sequence of runs cannot consume fleet slots.
	if v.Purpose == "run" && s.retireMachine != nil {
		if err := s.retireMachine(ctx, v); err != nil {
			return v, err
		}
	}
	return s.store.mutate(ctx, v.Owner, v.ID, func(current *containerRecord) error {
		if current.ProviderRef != v.ProviderRef || current.State != v.State {
			return errors.New("invalid_state")
		}
		current.ProviderRef = ""
		if current.Purpose == "run" {
			current.MachineID = sql.NullString{}
		}
		return nil
	})
}

// containerSaveResult returns the final event of a save that already ended, or ""
// while the files still have to be saved.
func containerSaveResult(v containerRecord) string {
	switch {
	case v.LastCode == ext.ContainerQuotaExceeded:
		return "quota"
	case v.LastCode == ext.ContainerSaveFailed:
		return "save_failed"
	case v.SavedSeq > 0 && v.SavedAtMS >= v.UpdatedAtMS:
		return "saved"
	}
	return ""
}

func (s *containerService) saveAndRelease(ctx context.Context, owner, id, event string) (containerRecord, error) {
	unlock, lockErr := s.locks.LockCtx(ctx, id)
	if lockErr != nil {
		return containerRecord{}, lockErr
	}
	defer unlock()
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return v, err
	}
	if v.State != "saving" {
		if s.beforeStop != nil && event == "stop" && (v.State == "running" || v.State == "idle") {
			s.beforeStop(ctx, v)
		}
		v, err = s.transition(ctx, owner, id, event)
		if err != nil {
			return v, err
		}
	}
	if s.save == nil {
		return v, errors.New("feature_unavailable")
	}

	// Without the number saved before this one, look back as far as a save can skip.
	previous := v.SavedSeq - 1 - containerSaveSkips
	finalEvent := containerSaveResult(v)
	if finalEvent == "" {
		previous = v.SavedSeq
		var snapshot containerSnapshot
		snapshot, err = s.save(ctx, v)
		switch {
		case err == nil:
			finalEvent = "saved"
		case err.Error() == ext.ContainerQuotaExceeded:
			finalEvent = "quota"
		case ctx.Err() != nil:
			return v, ctx.Err()
		default:
			finalEvent = "save_failed"
		}
		v, err = s.store.mutate(ctx, owner, id, func(current *containerRecord) error {
			if current.State != "saving" {
				return errors.New("invalid_state")
			}
			if finalEvent == "saved" {
				if snapshot.Seq <= current.SavedSeq || snapshot.Bytes < 0 || snapshot.AtMS <= 0 {
					return errors.New("invalid_state")
				}
				current.SavedSeq = snapshot.Seq
				current.SavedBytes = snapshot.Bytes
				current.SavedSHA256 = snapshot.SHA256
				current.SavedAtMS = snapshot.AtMS
				if current.SavedAtMS < current.UpdatedAtMS {
					current.SavedAtMS = current.UpdatedAtMS
				}
			} else if finalEvent == "quota" {
				current.LastCode = ext.ContainerQuotaExceeded
			} else {
				current.LastCode = ext.ContainerSaveFailed
			}
			return nil
		})
		if err != nil {
			return v, err
		}
		s.retries.startRelease(v.ID) // counted from here, however long the save took
	}

	if finalEvent == "saved" && s.afterSave != nil {
		if err = s.afterSave(ctx, v, previous); err != nil {
			return v, err
		}
	}

	// The state stays saving if resource cleanup is pending, so another worker
	// cannot start a new instance while the previous EIP is still billable.
	v, err = s.releaseInstance(ctx, v)
	if err != nil {
		return v, err
	}
	v, err = s.transition(ctx, owner, id, finalEvent)
	if err != nil || !v.Restarting || v.State != "stopped" {
		return v, err
	}
	return s.startLocked(ctx, owner, id, true)
}

func (s *containerService) idleTick(ctx context.Context, owner string, ids ...string) error {
	var records []containerRecord
	var err error
	if len(ids) == 1 {
		var v containerRecord
		v, err = s.store.get(ctx, owner, ids[0])
		if err == nil {
			records = []containerRecord{v}
		}
	} else {
		records, err = s.store.list(ctx, owner)
	}
	if err != nil {
		return err
	}

	for _, v := range records {
		if v.State == "saving" {
			if _, err = s.saveAndRelease(ctx, owner, v.ID, ""); err != nil {
				return err
			}
			continue
		}
		if v.State == "starting" && s.millis()-v.UpdatedAtMS >= containerStartDeadline.Milliseconds() {
			unlock, lockErr := s.locks.LockCtx(ctx, v.ID)
			if lockErr != nil {
				return lockErr
			}
			failed, failErr := s.transition(ctx, owner, v.ID, "start_failed")
			if failErr == nil {
				_, failErr = s.releaseInstance(ctx, failed)
			}
			unlock()
			if failErr != nil {
				return failErr
			}
			continue
		}
		if s.lifecyclePolicy().IdleTimeout > 0 && v.State == "idle" && v.IdleDeadlineMS > 0 && s.millis() >= v.IdleDeadlineMS {
			if _, err = s.saveAndRelease(ctx, owner, v.ID, "idle_timeout"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *containerService) archiveSweep(ctx context.Context, owner string) error {
	if !s.lifecyclePolicy().Archive {
		return nil
	}
	records, err := s.store.list(ctx, owner)
	if err != nil {
		return err
	}
	for _, v := range records {
		if v.State == "archived" && s.notify != nil {
			if err = s.notify(ctx, v, "archived"); err != nil {
				return err
			}
			for _, days := range []int64{7, 1} {
				if s.millis() >= v.ArchiveDeadlineMS-days*86400000 && s.millis() < v.ArchiveDeadlineMS {
					event := "release7"
					if days == 1 {
						event = "release1"
					}
					if err = s.notify(ctx, v, event); err != nil {
						return err
					}
				}
			}
		}
		if v.State == "archived" && v.ArchiveDeadlineMS > 0 && s.millis() >= v.ArchiveDeadlineMS {

			if v.ProviderRef != "" {
				v, err = s.releaseInstance(ctx, v)
				if err != nil {
					return err
				}
			}
			if s.releaseSnapshot == nil {
				return errors.New("feature_unavailable")
			}
			if err = s.releaseSnapshot(ctx, v); err != nil {
				return err
			}
			if s.retireMachine != nil {
				if err = s.retireMachine(ctx, v); err != nil {
					return err
				}
			}
			if _, err = s.transition(ctx, owner, v.ID, "release"); err != nil {
				return err
			}
		}
	}
	return nil
}

// retryRelease frees a container that is no longer in use, unless whoever held the
// lock before already did or has scheduled the next try.
func (s *containerService) retryRelease(ctx context.Context, id string) error {
	unlock, err := s.locks.LockCtx(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	v, err := s.store.getByID(ctx, id)
	if err != nil || v.ProviderRef == "" || !containerInactive(v) || s.retries.releaseScheduled(id, s.millis()) {
		return err
	}
	_, err = s.releaseInstance(ctx, v)
	return err
}

// Called every ten minutes. Failed references are retained across restarts, and
// references this process already has a retry for are left to that retry.
func (s *containerService) releaseSweep(ctx context.Context, owner string) error {
	records, err := s.store.list(ctx, owner)
	if err != nil {
		return err
	}
	var failures []error
	for _, v := range records {
		switch v.State {
		case "stopped", "start_failed", "out_of_stock", ext.ContainerUsageLimited, "archived":
			if v.ProviderRef != "" {
				if err = s.retryRelease(ctx, v.ID); err != nil {
					s.logger().Warn("container release will retry", append([]zap.Field{zap.String("container", v.ID), zap.String("state", v.State), zap.String("source", "release_sweep")}, s.errorFields(err)...)...)
					failures = append(failures, err)
				}
			}
		}
	}
	return errors.Join(failures...)
}

func (s *containerService) exportSnapshot(ctx context.Context, owner, id string) (string, error) {
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return "", err
	}
	if v.State != "stopped" && v.State != "archived" {
		return "", errors.New("invalid_state")
	}
	if s.export == nil {
		return "", errors.New("feature_unavailable")
	}
	return s.export(ctx, v)
}

// Admission previews read current facts without claiming a start or charging.
func (s *containerService) admissionPreview(ctx context.Context, v containerRecord) error {
	if err := s.admission(ctx, v); err != nil {
		return err
	}
	busy, err := s.store.activeInteractive(ctx, v.Owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if busy != "" && busy != v.ID {
		return &containerAdmissionError{Code: ext.ContainerBusy, Container: busy}
	}
	return nil
}
