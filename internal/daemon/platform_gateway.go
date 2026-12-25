package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/containerspec"
	"github.com/lumenlanai/kite/wire"
)

var daemonLoopbackPorts = struct {
	sync.Mutex
	ports map[uint16]bool
}{ports: make(map[uint16]bool)}

func loopbackListenPorts() map[uint16]bool {
	daemonLoopbackPorts.Lock()
	defer daemonLoopbackPorts.Unlock()
	ports := make(map[uint16]bool, len(daemonLoopbackPorts.ports))
	for port := range daemonLoopbackPorts.ports {
		ports[port] = true
	}
	return ports
}

type platformGateway struct {
	closeOnce         sync.Once
	closed            chan struct{}
	mu                sync.RWMutex
	pool              *secretmem.Pool
	guard             *secretguard.Guard
	ticketGuardID     string
	ticket, password  *secretmem.Buf
	unattendedTicket  *secretmem.Buf
	unattendedGuardID string
	channel           daemonext.GatewayChannel // 插件提供的通道（团队工作空间），平台通道为 nil；第一次装票之前挂上，之后不变
	baseURL           *url.URL
	expiresAt         int64
	containerID       string
	listener          net.Listener
	server            *http.Server
	client            *http.Client
	now               func() time.Time
	observer          daemonext.GatewayResponseObserver
	generation        uint64
}

func startPlatformGateway(ctx context.Context, pool *secretmem.Pool, guard *secretguard.Guard, containerID string) (*platformGateway, error) {
	switch {
	case pool == nil:
		return nil, errors.New("protected memory unavailable")
	case guard == nil:
		return nil, errors.New("secret guard unavailable")
	case !strings.HasPrefix(containerID, "dc_"):
		return nil, errors.New("invalid container id")
	}
	password, err := pool.Alloc(64)
	if err != nil {
		return nil, err
	}
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		password.Free()
		return nil, err
	}
	hex.Encode(password.Bytes(), random[:])
	clear(random[:])
	if _, err = guard.Add("runtime:container:"+containerID, "container-password:"+containerID, password.Bytes()); err != nil {
		password.Free()
		return nil, err
	}
	daemonLoopbackPorts.Lock()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err == nil {
		daemonLoopbackPorts.ports[uint16(listener.Addr().(*net.TCPAddr).Port)] = true
	}
	daemonLoopbackPorts.Unlock()
	if err != nil {
		guard.Remove("container-password:" + containerID)
		password.Free()
		return nil, err
	}
	gateway := &platformGateway{closed: make(chan struct{}), pool: pool, guard: guard, password: password, containerID: containerID, listener: listener, now: time.Now}
	gateway.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	gateway.server = &http.Server{Handler: http.HandlerFunc(gateway.forward), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: time.Minute}
	go func() { _ = gateway.server.Serve(listener) }()
	go func() {
		select {
		case <-ctx.Done():
			gateway.close()
		case <-gateway.closed:
		}
	}()
	return gateway, nil
}

func (g *platformGateway) close() {
	g.closeOnce.Do(func() {
		close(g.closed)
		daemonLoopbackPorts.Lock()
		_ = g.listener.Close()
		delete(daemonLoopbackPorts.ports, uint16(g.listener.Addr().(*net.TCPAddr).Port))
		daemonLoopbackPorts.Unlock()
		_ = g.server.Close()
		g.mu.Lock()
		defer g.mu.Unlock()
		g.guard.Remove(g.ticketGuardID)
		g.guard.Remove(g.unattendedGuardID)
		g.guard.Remove("container-password:" + g.containerID)
		g.ticket.Free()
		g.ticket = nil
		g.unattendedTicket.Free()
		g.unattendedTicket = nil
		g.password.Free()
		g.password = nil
	})
}

// 下面是插件通道看到的网关（daemonext.ModelGateway）：锁、监听地址、上游客户端与票据状态仍归网关所有。
var _ daemonext.ModelGateway = (*platformGateway)(nil)

func (g *platformGateway) Lock()                                        { g.mu.Lock() }
func (g *platformGateway) Unlock()                                      { g.mu.Unlock() }
func (g *platformGateway) RLock()                                       { g.mu.RLock() }
func (g *platformGateway) RUnlock()                                     { g.mu.RUnlock() }
func (g *platformGateway) ContainerID() string                          { return g.containerID }
func (g *platformGateway) Addr() net.Addr                               { return g.listener.Addr() }
func (g *platformGateway) Now() time.Time                               { return g.now() }
func (g *platformGateway) Closed() <-chan struct{}                      { return g.closed }
func (g *platformGateway) Do(req *http.Request) (*http.Response, error) { return g.client.Do(req) }
func (g *platformGateway) Pool() *secretmem.Pool                        { return g.pool }
func (g *platformGateway) Guard() *secretguard.Guard                    { return g.guard }
func (g *platformGateway) Channel() daemonext.GatewayChannel            { return g.channel }

func (g *platformGateway) Tickets() daemonext.GatewayTickets {
	return daemonext.GatewayTickets{Password: g.password, Ticket: g.ticket, UnattendedTicket: g.unattendedTicket,
		BaseURL: g.baseURL, ExpiresAt: g.expiresAt, Generation: g.generation}
}

func (g *platformGateway) ReplaceTickets(ticket, unattended *secretmem.Buf, ticketGuardID, unattendedGuardID string, base *url.URL, expiresAt int64) {
	g.guard.Remove(g.ticketGuardID)
	g.guard.Remove(g.unattendedGuardID)
	g.ticket.Free()
	g.unattendedTicket.Free()
	g.generation++
	g.ticket, g.unattendedTicket = ticket, unattended
	g.ticketGuardID, g.unattendedGuardID = ticketGuardID, unattendedGuardID
	g.baseURL, g.expiresAt = base, expiresAt
}

func (g *platformGateway) onModelTicket(value wire.ContainerModelTicket) error {
	base, err := url.Parse(value.BaseURL)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.Fragment != "" || base.RawQuery != "" || value.ContainerID != g.containerID || value.Ticket == "" || value.ExpiresAt <= g.now().UnixMilli() {
		return errors.New("container_channel_unavailable")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.password == nil {
		return errors.New("container_channel_unavailable")
	}
	if value.Channel == "team" {
		if g.channel == nil {
			return errors.New("container_channel_unavailable")
		}
		return g.channel.InstallTicketLocked(value, base)
	}
	ticket, err := g.pool.Copy([]byte(value.Ticket))
	if err != nil {
		return err
	}
	guardID := "container-ticket:" + g.containerID + ":" + time.UnixMilli(value.ExpiresAt).Format(time.RFC3339Nano)
	if _, err = g.guard.Add("runtime:container:"+g.containerID, guardID, ticket.Bytes()); err != nil {
		ticket.Free()
		return err
	}
	if g.ticketGuardID != guardID {
		g.guard.Remove(g.ticketGuardID)
	}
	if g.ticket == nil || subtle.ConstantTimeCompare(g.ticket.Bytes(), []byte(value.Ticket)) != 1 {
		g.generation++
	}
	g.ticketGuardID = guardID
	g.ticket.Free()
	g.ticket, g.baseURL, g.expiresAt = ticket, base, value.ExpiresAt
	return nil
}

func (g *platformGateway) environment(base []string) ([]string, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.password == nil || g.ticket == nil || g.expiresAt <= g.now().UnixMilli() {
		return nil, errors.New("container_channel_unavailable")
	}
	result := make([]string, 0, len(base)+2)
	for _, entry := range base {
		if !strings.HasPrefix(entry, "DEEPSEEK_API_KEY=") && !strings.HasPrefix(entry, dshSavedKeyEnv+"=") && !strings.HasPrefix(entry, "DEEPSEEK_BASE_URL=") {
			result = append(result, entry)
		}
	}
	return append(result, "DEEPSEEK_API_KEY="+string(g.password.Bytes()), "DEEPSEEK_BASE_URL=http://"+g.listener.Addr().String()), nil
}

func (g *platformGateway) forward(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	team := g.channel != nil && g.channel.ServesRequests()
	g.mu.RUnlock()
	if team {
		g.channel.ServeRequest(w, r)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	supplied := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	g.mu.RLock()
	if g.password == nil || subtle.ConstantTimeCompare([]byte(supplied), g.password.Bytes()) != 1 {
		g.mu.RUnlock()
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if g.ticket == nil || g.expiresAt <= g.now().UnixMilli() {
		g.mu.RUnlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	target := *g.baseURL
	target.Path = "/v1/chat/completions"
	target.RawPath = ""
	target.RawQuery = ""
	// The request header is a transient copy; credentials are never retained in config.
	authorization := "Bearer " + string(g.ticket.Bytes())
	generation, observer := g.generation, g.observer
	g.mu.RUnlock()
	request, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	request.Header.Set("Authorization", authorization)
	request.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	request.Header.Set("Accept", r.Header.Get("Accept"))
	request.Header.Set("X-Lumenlan-Feature", "kite:container")
	response, err := g.client.Do(request)
	request.Header.Del("Authorization")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for _, key := range []string{"Content-Type", "Cache-Control"} {
		if value := response.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	var source io.Reader = response.Body
	if observer != nil && observer.InspectStatus(response.StatusCode) {
		prefix, readErr := io.ReadAll(io.LimitReader(response.Body, 64*1024))
		if readErr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		source = io.MultiReader(bytes.NewReader(prefix), response.Body)
		observer.ObserveResponse(generation, prefix)
	}
	w.WriteHeader(response.StatusCode)
	if _, err = io.Copy(daemonext.FlushWriter{ResponseWriter: w}, source); err != nil {
		return
	}
}

// onModelTicket receives only relay-authored frames on the existing outbound link.
func (l *RelayLink) onModelTicket(frame wire.Frame) {
	defer clear(frame.Payload)
	channel := l.cfg.ContainerChannel
	if channel == "" {
		channel = "platform"
	}
	switch {
	case !l.cfg.ContainerMode || l.runtimeKeys == nil:
		l.rejectContainerModelTicket("not_container")
		return
	case len(l.cfg.Agents) != 1:
		l.rejectContainerModelTicket("agent_count")
		return
	case channel != "platform" && l.plugins.gatewayChannel(channel) == nil,
		!containerspec.ChannelAllowed(wire.VendorOf(l.cfg.Agents[0]), channel):
		l.rejectContainerModelTicket("channel_not_allowed")
		return
	}
	var value wire.ContainerModelTicket
	if frame.Decode(&value) != nil || l.cfg.ContainerID == "" || value.ContainerID != l.cfg.ContainerID {
		l.rejectContainerModelTicket("container_mismatch")
		return
	}
	if (channel == "team") != (value.Channel == "team") {
		l.rejectContainerModelTicket("channel_not_allowed")
		return
	}
	gateway := l.runtimeKeys.gateway.Load()
	newGateway := gateway == nil
	if newGateway {
		var err error
		gateway, err = startPlatformGateway(l.ctx, l.runtimeKeys.pool, l.runtimeKeys.guard, l.cfg.ContainerID)
		if err != nil {
			if l.runtimeKeys.pool == nil && l.runtimeKeys.poolFailure != nil {
				err = fmt.Errorf("%w: %w", err, l.runtimeKeys.poolFailure)
			}
			l.rejectContainerModelTicket("gateway_start_failed", err)
			return
		}
		if l.plugins != nil && l.plugins.gatewayObserver != nil {
			gateway.mu.Lock()
			gateway.observer = l.plugins.gatewayObserver.NewGatewayObserver(gateway, l.reportContainerGatewayEvent)
			gateway.mu.Unlock()
		}
		if open := l.plugins.gatewayChannel(channel); open != nil {
			gateway.mu.Lock()
			gateway.channel = open(gateway)
			gateway.mu.Unlock()
		}
	}
	if err := gateway.onModelTicket(value); err != nil {
		if newGateway {
			gateway.close()
		}
		l.rejectContainerModelTicket("bad_ticket", err)
		return
	}
	if newGateway {
		l.runtimeKeys.gateway.Store(gateway)
		if gateway.channel != nil {
			gateway.channel.GatewayStarted()
		}
	}
	if gateway.channel != nil {
		gateway.channel.TicketApplied(value)
	}
}

// channelEnvironment 是插件通道给子进程的环境；网关上没有通道时与通道不可用同一个结果。
func (g *platformGateway) channelEnvironment(base []string, purpose runtimeKeyPurpose) ([]string, error) {
	if g.channel == nil {
		return nil, errors.New("container_channel_unavailable")
	}
	return g.channel.ChildEnvironment(base, purpose == headlessRun)
}

// channelDSHSelection 是插件通道给 DeepSeek 的选型；网关上没有通道时与通道不可用同一个结果。
func (g *platformGateway) channelDSHSelection(scene string) (daemonext.DSHSelection, error) {
	if g.channel == nil {
		return nil, errors.New("container_channel_unavailable")
	}
	return g.channel.DSHSelection(scene)
}

func (l *RelayLink) rejectContainerModelTicket(reason string, causes ...error) {
	detail := ""
	for _, cause := range causes {
		detail = redact.SafeRequestError(cause)
	}
	if l.log != nil {
		l.log.Warn("container model ticket rejected", zap.String("reason", reason), zap.String("detail", detail))
	}
	l.sendContainerGatewayEvent("ticket_rejected:"+reason, detail)
}

func (l *RelayLink) reportContainerGatewayEvent(event string) {
	l.sendContainerGatewayEvent(event, "")
}

func (l *RelayLink) sendContainerGatewayEvent(event, detail string) {
	frame, err := wire.NewFrame(wire.TypeContainerGatewayEvent, wire.ContainerGatewayEvent{ContainerID: l.cfg.ContainerID, Event: event, At: time.Now().UnixMilli(), Detail: detail})
	if err == nil {
		l.emit(frame)
	}
}
