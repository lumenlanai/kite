package relay

import (
	"context"
	"database/sql"
	"time"

	"github.com/lumenlanai/kite/ext"
)

type hostContainerRecords struct{ service *containerStore }

func (h hostContainerRecords) RuntimeRows(ctx context.Context) ([]ext.ContainerRecord, error) {
	return h.service.runtimeRows(ctx)
}

func (h hostContainerRecords) MutateTx(ctx context.Context, tx *sql.Tx, owner, id string, change func(*ext.ContainerRecord) error) (ext.ContainerRecord, ext.ContainerRecord, error) {
	return h.service.mutateTx(ctx, tx, owner, id, change)
}

func (h hostContainerRecords) Get(ctx context.Context, owner, id string) (ext.ContainerRecord, error) {
	return h.service.get(ctx, owner, id)
}

func (h hostContainerRecords) List(ctx context.Context, owner string) ([]ext.ContainerRecord, error) {
	return h.service.list(ctx, owner)
}

func (h hostContainerRecords) ByCreateKey(ctx context.Context, owner, key string) (ext.ContainerRecord, error) {
	return h.service.byCreateKey(ctx, owner, key)
}

func (h hostContainerRecords) Create(ctx context.Context, record ext.ContainerRecord) error {
	return h.service.create(ctx, record)
}

func (h hostContainerRecords) UnreleasedRuns(ctx context.Context, owner string) (int, error) {
	return h.service.unreleasedRuns(ctx, owner)
}

func (h hostContainerRecords) ForMachine(ctx context.Context, machine string) (ext.ContainerRecord, error) {
	return h.service.forMachine(ctx, machine)
}

func (h hostContainerRecords) Mutate(ctx context.Context, owner, id string, change func(*ext.ContainerRecord) error) (ext.ContainerRecord, error) {
	return h.service.mutate(ctx, owner, id, change)
}

func (h hostContainerRecords) Rename(ctx context.Context, owner, id, name string) (ext.ContainerRecord, error) {
	return h.service.rename(ctx, owner, id, name)
}

func (h hostContainerRecords) GetByID(ctx context.Context, id string) (ext.ContainerRecord, error) {
	return h.service.getByID(ctx, id)
}

type hostContainerOperations struct{ service *containerService }

func (h hostContainerOperations) SaveAndRelease(ctx context.Context, owner, id, event string) (ext.ContainerRecord, error) {
	return h.service.saveAndRelease(ctx, owner, id, event)
}

func (h hostContainerOperations) AdmissionPreview(ctx context.Context, record ext.ContainerRecord) error {
	return h.service.admissionPreview(ctx, record)
}

func (h hostContainerOperations) ChannelReady(ctx context.Context, record ext.ContainerRecord) error {
	return h.service.channelReady(ctx, record)
}

func (h hostContainerOperations) CreateContainer(ctx context.Context, owner, agent, channel, name, purpose string, keys ...string) (ext.ContainerRecord, error) {
	return h.service.createContainer(ctx, owner, agent, channel, name, purpose, keys...)
}

func (h hostContainerOperations) ExportSnapshot(ctx context.Context, owner, id string) (string, error) {
	return h.service.exportSnapshot(ctx, owner, id)
}

func (h hostContainerOperations) Millis() int64 {
	return h.service.millis()
}

func (h hostContainerOperations) ReleaseInstance(ctx context.Context, record ext.ContainerRecord) (ext.ContainerRecord, error) {
	return h.service.releaseInstance(ctx, record)
}

func (h hostContainerOperations) StartContainer(ctx context.Context, owner, id string, powerOnly bool) (ext.ContainerRecord, error) {
	return h.service.startContainer(ctx, owner, id, powerOnly)
}

func (h hostContainerOperations) StartForSession(ctx context.Context, owner, id string) (ext.ContainerRecord, error) {
	return h.service.startForSession(ctx, owner, id)
}

func (h hostContainerOperations) Transition(ctx context.Context, owner, id, event string) (ext.ContainerRecord, error) {
	return h.service.transition(ctx, owner, id, event)
}

func (h hostContainerOperations) Lock(ctx context.Context, id string) (func(), error) {
	return h.service.lock(ctx, id)
}

func (h hostContainerOperations) Retire(ctx context.Context, record ext.ContainerRecord) error {
	return h.service.retire(ctx, record)
}

type hostContainerTimers struct{ service *containerRuntime }

func (h hostContainerTimers) RequestStop(id string) {
	h.service.requestStop(id)
}

func (h hostContainerTimers) MarkRunFinishing(id string) bool {
	return h.service.markRunFinishing(id)
}

func (h hostContainerTimers) RunFinishing(id string) bool {
	return h.service.runFinishing(id)
}

func (h hostContainerTimers) LockOnline(ctx context.Context, id string) (func(), error) {
	return h.service.lockOnline(ctx, id)
}

func (h hostContainerTimers) QueueMemberRelease(member *ext.ContainerMemberStart) {
	h.service.queueMemberRelease(member)
}

func (h hostContainerTimers) IsReady(id string) bool {
	return h.service.isReady(id)
}

type hostContainerTickets struct{ service *containerTicketService }

func (h hostContainerTickets) Deliver(ctx context.Context, record ext.ContainerRecord, onlyMissing bool) error {
	return h.service.deliver(ctx, record, onlyMissing)
}

func (h hostContainerTickets) StopRefresh(id string) {
	h.service.stopRefresh(id)
}

func (h hostContainerTickets) IssueTicket(ctx context.Context, owner, id string) error {
	return h.service.issueTicket(ctx, owner, id)
}

func (h hostContainerTickets) StartRefresh(ctx context.Context, owner, id string, kinds ...string) error {
	return h.service.startRefresh(ctx, owner, id, kinds...)
}

func (h hostContainerTickets) OnPlatformSwitchOff() {
	h.service.onPlatformSwitchOff()
}

type hostContainerOutputStorage struct {
	a *App
	ext.ContainerOutputRepo
}

func (h hostContainerOutputStorage) SignOutputUpload(ctx context.Context, key string, bytes int64, digest string, until time.Time) (string, map[string]string, error) {
	return h.a.signOutputUpload(ctx, key, bytes, digest, until)
}

func (h hostContainerOperations) LifecyclePolicy() ext.ContainerPolicy {
	return ext.ContainerPolicy(h.service.lifecyclePolicy())
}

func (h hostContainerTimers) Push(deadline ext.ContainerDeadline) {
	h.service.push(containerDeadline{at: deadline.At, id: deadline.ID, kind: deadline.Kind, epoch: deadline.Epoch, attempt: deadline.Attempt})
}

func extContainerPendingStart(start *containerPendingSession) *ext.ContainerPendingStart {
	if start == nil {
		return nil
	}
	return &ext.ContainerPendingStart{PowerResume: start.powerResume, Member: start.member, Request: start.request, Run: start.run}
}

func coreContainerPendingStart(start *ext.ContainerPendingStart) *containerPendingSession {
	if start == nil {
		return nil
	}
	return &containerPendingSession{powerResume: start.PowerResume, member: start.Member, request: start.Request, run: start.Run}
}

func (h hostContainerTimers) PendingStart(id string) *ext.ContainerPendingStart {
	return extContainerPendingStart(h.service.pendingStart(id))
}

func (h hostContainerTimers) SetPendingStart(id string, start *ext.ContainerPendingStart) {
	h.service.setPendingStart(id, coreContainerPendingStart(start))
}

func (h hostContainerTimers) TryPendingStart(id string, start *ext.ContainerPendingStart) *ext.ContainerPendingStart {
	return extContainerPendingStart(h.service.tryPendingStart(id, coreContainerPendingStart(start)))
}

func (h hostContainerTimers) RestorePendingStart(id, request string, previous *ext.ContainerPendingStart) {
	h.service.restorePendingStart(id, request, coreContainerPendingStart(previous))
}

func (h hostContainers) Records() ext.ContainerRecords {
	if store := h.a.Records(); store != nil {
		return hostContainerRecords{store}
	}
	return nil
}

func (h hostContainers) Operations() ext.ContainerOperations {
	if service := h.a.Operations(); service != nil {
		return hostContainerOperations{service}
	}
	return nil
}

func (h hostContainers) Timers() ext.ContainerTimers {
	if service := h.a.Timers(); service != nil {
		return hostContainerTimers{service}
	}
	return nil
}

func (h hostContainers) Tickets() ext.ContainerTickets {
	if service := h.a.Tickets(); service != nil {
		return hostContainerTickets{service}
	}
	return nil
}

func (h hostContainers) OutputStorage() ext.ContainerOutputStorage {
	if service := h.a.outputStorage; service != nil {
		return hostContainerOutputStorage{a: h.a, ContainerOutputRepo: service}
	}
	return nil
}

func (h hostContainers) InstallOutputRepo(repo ext.ContainerOutputRepo) { h.a.outputStorage = repo }

func (h hostContainers) ContainerRuns() ext.ContainerRunMonitor {
	return h.a.containerRuns
}

func (h hostContainers) RegisterRunServices(monitor ext.ContainerRunMonitor, purpose string, issue func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error)) {
	h.a.containerRuns = monitor
	tickets := h.a.Tickets()
	normal := tickets.issuer
	tickets.issuer = containerModelIssue(func(ctx context.Context, request ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
		if request.Purpose == purpose {
			return issue(ctx, request)
		}
		return normal.Issue(ctx, request)
	})
}

type containerModelIssue func(context.Context, ext.ContainerTicketRequest) (ext.ContainerModelTicket, error)

func (f containerModelIssue) Issue(ctx context.Context, request ext.ContainerTicketRequest) (ext.ContainerModelTicket, error) {
	return f(ctx, request)
}

func (a *App) Records() *containerStore {
	containers := a.Operations()
	if containers == nil {
		return nil
	}
	return containers.store
}
func (a *App) Operations() *containerService {
	return a.loadContainerState().service
}
func (a *App) Timers() *containerRuntime {
	return a.loadContainerState().control
}
func (s *containerService) lock(ctx context.Context, key string) (func(), error) {
	return s.locks.LockCtx(ctx, key)
}
func (s *containerService) retire(ctx context.Context, r containerRecord) error {
	if s.retireMachine != nil {
		return s.retireMachine(ctx, r)
	}
	return nil
}
func (r *containerRuntime) lockOnline(ctx context.Context, id string) (func(), error) {
	return r.onlineLocks.LockCtx(ctx, id)
}
func (r *containerRuntime) isReady(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ready[id]
}

func (r *containerRuntime) queueMemberRelease(m *ext.ContainerMemberStart) {
	r.mu.Lock()
	if r.memberReleases == nil {
		r.memberReleases = map[string]*ext.ContainerMemberStart{}
	}
	r.memberReleases[m.SessionID] = m
	r.mu.Unlock()
	r.push(containerDeadline{at: time.Now().UnixMilli(), id: m.SessionID, kind: "member_release"})
}
func (r *containerRuntime) pendingStart(id string) *containerPendingSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[id]
}
func (r *containerRuntime) setPendingStart(id string, v *containerPendingSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pending[id] = v
}
func (r *containerRuntime) tryPendingStart(id string, v *containerPendingSession) *containerPendingSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	if prior := r.pending[id]; prior != nil {
		return prior
	}
	r.pending[id] = v
	return nil
}
func (r *containerRuntime) restorePendingStart(id, request string, previous *containerPendingSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.pending[id]; current != nil && current.request == request {
		if previous == nil {
			delete(r.pending, id)
		} else {
			r.pending[id] = previous
		}
	}
}

func (a *App) Tickets() *containerTicketService {
	return a.loadContainerState().tickets
}
