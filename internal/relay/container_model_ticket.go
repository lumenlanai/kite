package relay

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/schedule"
	"github.com/lumenlanai/kite/wire"
)

type containerTicketRequest = ext.ContainerTicketRequest
type containerTicket = ext.ContainerModelTicket

type containerTicketSource interface {
	Issue(context.Context, containerTicketRequest) (containerTicket, error)
}
type containerTicketLoop struct {
	cancel          context.CancelFunc
	keepOnSwitchOff bool
}
type containerTicketFailure = ext.ContainerTicketFailure

type containerTicketDelivery struct {
	machine    string
	generation uint64
	expires    int64
	backoff    time.Duration
}

type containerTicketAttemptKey struct {
	container  string
	generation uint64
}

type containerTicketAttempt struct {
	done chan struct{}
	err  error
}

var containerTicketIssueTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "kite_container_ticket_issue_total",
	Help: "Container model ticket issuance results.",
}, []string{"result"})

type containerPlatformFlag interface {
	platformEnabled(context.Context) (bool, error)
}

type containerTicketService struct {
	log                 *zap.Logger
	peer                func(machine, owner string) (*wsConn, bool)
	delivered           map[string]containerTicketDelivery
	attempts            map[containerTicketAttemptKey]*containerTicketAttempt
	store               *containerStore
	flags               containerPlatformFlag
	containers          *containerService
	issuer              containerTicketSource
	teamIssuer          containerTicketSource
	teamWorkspaceDevice func(string) bool
	// send must verify the live machine still belongs to owner; it must not log,
	// persist, mirror to a webpage or return this frame to the calling client.
	send      func(context.Context, string, string, uint64, wire.Frame) bool
	now       func() time.Time
	mu        sync.Mutex
	epoch     uint64
	loops     map[string]*containerTicketLoop
	next      map[string]time.Duration
	rejected  func()
	switchOff func([]string)
}

func (s *containerTicketService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}
func (s *containerTicketService) issueTicket(ctx context.Context, owner, id string) error {
	if s.teamIssuer != nil {
		v, err := s.store.get(ctx, owner, id)
		if err != nil {
			return err
		}
		if v.Channel == "team" {
			return s.deliver(ctx, v, true)
		}
	}
	if s.flags != nil {
		if enabled, err := s.flags.platformEnabled(ctx); err == nil && enabled {
			v, err := s.store.get(ctx, owner, id)
			if err != nil {
				return err
			}
			return s.deliver(ctx, v, true)
		}
	}
	return s.noteResult(owner, id, "flag_off")
}

func (s *containerTicketService) noteResult(owner, id, result string, more ...zap.Field) error {
	containerTicketIssueTotal.WithLabelValues(result).Inc()
	if result == "sent" {
		return nil
	}
	if s.log != nil {
		s.log.Warn("container model ticket unavailable", append([]zap.Field{zap.String("container", id), zap.String("owner", agentKeyHash(owner)[:12]), zap.String("reason", result)}, more...)...)
	}
	return containerTicketFailure(result)
}

// deliver shares one in-flight issue per container and daemon generation.
func (s *containerTicketService) deliver(ctx context.Context, v containerRecord, onlyMissing bool) error {
	var generation uint64
	if s.peer != nil && v.MachineID.Valid {
		if peer, ok := s.peer(v.MachineID.String, v.Owner); ok {
			generation = peer.admissionGen
		}
	}
	key := containerTicketAttemptKey{container: v.ID, generation: generation}
	s.mu.Lock()
	if previous := s.attempts[key]; previous != nil {
		s.mu.Unlock()
		select {
		case <-previous.done:
			return previous.err
		case <-ctx.Done():
			return containerTicketFailure("send_failed")
		}
	}
	current := s.delivered[v.ID]
	if onlyMissing && current.generation == generation && current.expires > s.clock().UnixMilli() {
		s.mu.Unlock()
		return nil
	}
	attempt := &containerTicketAttempt{done: make(chan struct{})}
	if s.attempts == nil {
		s.attempts = make(map[containerTicketAttemptKey]*containerTicketAttempt)
	}
	s.attempts[key] = attempt
	epoch := s.epoch
	s.mu.Unlock()

	expires, err := s.issueRecord(ctx, v, generation)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attempts, key)
	attempt.err = err
	close(attempt.done)
	if s.epoch != epoch || ctx.Err() != nil {
		return err
	}
	if s.delivered[v.ID].generation > generation && generation != 0 {
		return err
	}
	if s.peer != nil && generation != 0 {
		if peer, ok := s.peer(v.MachineID.String, v.Owner); !ok || peer.admissionGen != generation {
			return err
		}
	}
	current = s.delivered[v.ID]
	state := containerTicketDelivery{machine: v.MachineID.String, generation: generation, expires: expires}
	interval := min(4*time.Minute, time.Duration(expires-s.clock().UnixMilli())*time.Millisecond*4/5)
	if err != nil {
		state.backoff = 30 * time.Second
		if current.generation == generation && current.backoff > 0 {
			state.backoff = min(4*time.Minute, 2*current.backoff)
		}
		interval = state.backoff
	}
	if s.delivered == nil {
		s.delivered = make(map[string]containerTicketDelivery)
		s.next = make(map[string]time.Duration)
	}
	s.delivered[v.ID], s.next[v.ID] = state, interval
	return err
}

func (s *containerTicketService) issueRecord(ctx context.Context, v containerRecord, generation uint64) (int64, error) {
	fail := func(reason string) (int64, error) { return 0, s.noteResult(v.Owner, v.ID, reason) }
	spec, ok := specFor(v.Agent)
	if !ok || !ext.UsesManagedGateway(v.Channel) || !channelAllowed(spec, v.Channel) {
		return fail("not_platform")
	}
	if !v.MachineID.Valid || v.MachineID.String == "" {
		return fail("no_machine")
	}
	if v.State != "starting" && v.State != "running" && v.State != "idle" {
		return fail("bad_state")
	}
	issuer := s.issuer
	if v.Channel == "team" {
		if s.teamWorkspaceDevice == nil || !s.teamWorkspaceDevice(v.MachineID.String) {
			return fail("not_team_workspace")
		}
		issuer = s.teamIssuer
	}
	if issuer == nil || s.send == nil || ctx.Err() != nil || s.peer != nil && generation == 0 {
		return fail("send_failed")
	}
	value, err := issuer.Issue(ctx, containerTicketRequest{AccountID: v.Owner, Client: "kite", Subject: v.ID, Purpose: v.Purpose, MachineID: v.MachineID.String})
	if err != nil {
		if v.Channel == "platform" && s.rejected != nil {
			s.rejected()
		}
		var failure containerTicketFailure
		if errors.As(err, &failure) {
			return fail(string(failure))
		}
		return fail("broker_0")
	}
	base, err := url.Parse(value.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || value.Ticket == "" || value.ExpiresAt <= s.clock().UnixMilli() {
		return fail("bad_ticket")
	}
	if v.Channel == "team" && (value.UnattendedTicket == "" || value.Catalog == nil) {
		return fail("bad_ticket")
	}
	frame, err := wire.NewFrame(wire.TypeContainerModelTicket, wire.ContainerModelTicket{Ticket: value.Ticket, BaseURL: value.BaseURL,
		ExpiresAt: value.ExpiresAt, ContainerID: v.ID, Channel: v.Channel, UnattendedTicket: value.UnattendedTicket,
		Catalog: value.Catalog, GitServices: value.GitServices, GitIdentity: value.GitIdentity})
	if err != nil {
		return fail("bad_ticket")
	}
	frame.MachineID = v.MachineID.String
	if ctx.Err() != nil || !s.send(ctx, v.Owner, v.MachineID.String, generation, frame) {
		return fail("send_failed")
	}
	return value.ExpiresAt, s.noteResult(v.Owner, v.ID, "sent")
}
func (s *containerTicketService) nextInterval(id string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if next := s.next[id]; next > 0 {
		return next
	}
	return 4 * time.Minute
}

// refreshLoop has no process cache of database rows or the flag. The approved
// flag setter calls onPlatformSwitchOff after committing, canceling every lease;
// admission reads the flag before creating a new lease. Each tick rereads the row.
func (s *containerTicketService) refreshOnce(ctx context.Context, owner, id string) (bool, error) {
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return false, err
	}
	if !ext.UsesManagedGateway(v.Channel) || v.State != "starting" && v.State != "running" && v.State != "idle" {
		return false, nil
	}
	return true, s.deliver(ctx, v, false)
}
func (s *containerTicketService) refreshLoop(ctx context.Context, owner, id string, ticks <-chan time.Time) error {
	if ticks != nil {
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case _, open := <-ticks:
				if !open {
					return nil
				}
				active, err := s.refreshOnce(ctx, owner, id)
				if err != nil {
					return err
				}
				if !active {
					return nil
				}
			}
		}
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	scheduler := schedule.New(nil)
	var handle *schedule.Handle
	var err error
	budget := schedule.Budget{Reads: 2, Hard: true}
	if s.teamIssuer != nil {
		budget.Reads = 8
	}
	handle, err = scheduler.Register(schedule.Spec{Name: "container.ticket.refresh", Every: 4 * time.Minute, IdleMax: 4 * time.Minute, FixedInterval: true, Timeout: 30 * time.Second, Scope: schedule.Local, Budget: budget}, func(runCtx context.Context) (schedule.Outcome, error) {
		active, err := s.refreshOnce(runCtx, owner, id)
		if err != nil {
			handle.WakeAt(time.Now().Add(s.nextInterval(id)))
			return schedule.Failed, err
		}
		if !active {
			cancel()
			return schedule.Idle, nil
		}
		handle.WakeAt(time.Now().Add(s.nextInterval(id)))
		return schedule.Worked, nil
	})
	if err != nil {
		return err
	}
	handle.WakeAt(time.Now().Add(s.nextInterval(id)))
	scheduler.Start(work)
	<-work.Done()
	scheduler.Wait()
	return ctx.Err()
}

func (s *containerTicketService) startRefresh(root context.Context, owner, id string, kinds ...string) error {
	if root == nil {
		return errors.New(ext.ContainerChannelUnavailable)
	}
	s.mu.Lock()
	epoch := s.epoch
	s.mu.Unlock()
	// This read is per start, never per four-minute refresh.
	firstCtx, cancelFirst := context.WithTimeout(root, 30*time.Second)
	firstErr := s.issueTicket(firstCtx, owner, id)
	cancelFirst()
	var failure containerTicketFailure
	if root.Err() != nil || errors.As(firstErr, &failure) && failure == "flag_off" {
		return firstErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := len(kinds) > 0 && kinds[0] == "run"
	if s.epoch != epoch && !keep {
		return errors.New(ext.ContainerChannelUnavailable)
	}
	if s.loops == nil {
		s.loops = map[string]*containerTicketLoop{}
	}
	if s.loops[id] != nil {
		return firstErr
	}
	ctx, cancel := context.WithCancel(root)
	lease := &containerTicketLoop{cancel: cancel, keepOnSwitchOff: keep}
	s.loops[id] = lease
	go func() {
		_ = s.refreshLoop(ctx, owner, id, nil)
		s.mu.Lock()
		if s.loops[id] == lease {
			delete(s.loops, id)
		}
		s.mu.Unlock()
		cancel()
	}()
	return firstErr
}
func (s *containerTicketService) onDaemonOffline(machine string, generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, state := range s.delivered {
		if state.machine == machine && state.generation == generation {
			delete(s.delivered, id)
		}
	}
}
func (s *containerTicketService) onPlatformSwitchOff() {
	s.mu.Lock()
	s.epoch++
	ids := make([]string, 0, len(s.loops))
	for id, lease := range s.loops {
		if lease.keepOnSwitchOff {
			continue
		}
		ids = append(ids, id)
		lease.cancel()
		delete(s.loops, id)
		delete(s.next, id)
		delete(s.delivered, id)
	}
	s.mu.Unlock()
	if s.switchOff != nil {
		s.switchOff(ids)
	}
}
func (s *containerTicketService) stopRefresh(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lease := s.loops[id]; lease != nil {
		lease.cancel()
		delete(s.loops, id)
	}
	delete(s.next, id)
	delete(s.delivered, id)
}
func (s *containerTicketService) onGatewayUsageLimit(ctx context.Context, owner, id string) error {
	if s.containers == nil {
		return errors.New(ext.ContainerChannelUnavailable)
	}
	v, err := s.store.get(ctx, owner, id)
	if err != nil {
		return err
	}
	if v.Channel != "platform" {
		return errors.New(ext.ContainerChannelUnsupported)
	}
	_, err = s.containers.saveAndRelease(ctx, owner, id, wire.ContainerGatewayUsageLimitReached)
	return err
}
