package daemontest

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// Host supplies only the daemon services selected by each plugin test.
type Host struct {
	Ctx                 context.Context // nil uses context.Background()
	Log                 *zap.Logger     // nil uses zap.NewNop()
	Frames              chan wire.Frame // nil drops frames
	HTTPBase            string
	Client              *http.Client // nil uses http.DefaultClient
	Account             func(context.Context, string) daemonext.AgentAccount
	Quota               func(context.Context) daemonext.AgentQuota
	ImageRPC            func(context.Context, string) (daemonext.AgentRPC, error)
	CodexHomeDir, State string
	Gateway             daemonext.ModelGateway
	Pool                *secretmem.Pool
	Guard               *secretguard.Guard
	Unavailable         wire.SecretErrorCode
	Files               sync.Mutex
	DaemonFacts         daemonext.DaemonFacts // zero matches a link without runtime facts
	AllowedAgents       map[string]bool       // nil disables local agents, as with no daemon config
	Agents              []wire.AgentInfo      // nil matches an empty link agent list
	WorkID              string                // empty matches an unavailable work reservation
	WriteJSON           func(string, any) error
}

func (h *Host) Context() context.Context { return cmp.Or(h.Ctx, context.Background()) }
func (h *Host) Logger() *zap.Logger      { return cmp.Or(h.Log, zap.NewNop()) }
func (h *Host) Emit(f wire.Frame) {
	if h.Frames != nil {
		h.Frames <- f
	}
}
func (h *Host) EnqueueOrdinary(f wire.Frame) bool {
	if h.Frames == nil {
		return true
	}
	select {
	case h.Frames <- f:
		return true
	default:
		return false
	}
}
func (h *Host) RelayHTTPBase() string                              { return h.HTTPBase }
func (h *Host) TransferClient() *http.Client                       { return cmp.Or(h.Client, http.DefaultClient) }
func (h *Host) Transfer(req *http.Request) (*http.Response, error) { return h.TransferClient().Do(req) }
func (h *Host) CodexAccount(ctx context.Context, bin string) daemonext.AgentAccount {
	requireHostMethod(h.Account != nil, "CodexAccount")
	return h.Account(ctx, bin)
}
func (h *Host) CodexQuota(ctx context.Context) daemonext.AgentQuota {
	requireHostMethod(h.Quota != nil, "CodexQuota")
	return h.Quota(ctx)
}
func (h *Host) OpenCodexImageRPC(ctx context.Context, dir string) (daemonext.AgentRPC, error) {
	requireHostMethod(h.ImageRPC != nil, "OpenCodexImageRPC")
	return h.ImageRPC(ctx, dir)
}
func (h *Host) CodexHome() string                            { return h.CodexHomeDir }
func (h *Host) StateDir() string                             { return h.State }
func (h *Host) ModelGateway() (daemonext.ModelGateway, bool) { return h.Gateway, h.Gateway != nil }
func (h *Host) SecretGuard() (*secretmem.Pool, *secretguard.Guard, wire.SecretErrorCode) {
	return h.Pool, h.Guard, h.Unavailable
}
func (h *Host) ContainerFiles() sync.Locker { return &h.Files }
func (h *Host) WithContainerFilesLock(fn func()) bool {
	h.Files.Lock()
	defer h.Files.Unlock()
	fn()
	return true
}
func (h *Host) Facts() daemonext.DaemonFacts                     { return h.DaemonFacts }
func (h *Host) AgentAllowedLocally(vendor string) bool           { return h.AllowedAgents[vendor] }
func (h *Host) WithAgents(fn func([]wire.AgentInfo))             { fn(h.Agents) }
func (h *Host) BeginRemoteWork(string) (string, context.Context) { return h.WorkID, h.Context() }
func (*Host) EndRemoteWork(string)                               {}
func (h *Host) SaveJSON(path string, value any) error {
	requireHostMethod(h.WriteJSON != nil, "SaveJSON")
	return h.WriteJSON(path, value)
}

func requireHostMethod(configured bool, method string) {
	if !configured {
		panic(missingHostMethod(method))
	}
}

func missingHostMethod(method string) string {
	return "daemontest.Host: " + method + " is not configured"
}

func (*Host) DefaultEdition() string    { panic(missingHostMethod("DefaultEdition")) }
func (*Host) Env(string, string) string { panic(missingHostMethod("Env")) }
func (*Host) SplitCSV(string) []string  { panic(missingHostMethod("SplitCSV")) }
func (*Host) NewSysCmd(context.Context, string, ...string) *exec.Cmd {
	panic(missingHostMethod("NewSysCmd"))
}
func (*Host) BridgeCommand([]string, io.Writer, io.Writer) int {
	panic(missingHostMethod("BridgeCommand"))
}
func (*Host) MachineID() string                       { panic(missingHostMethod("MachineID")) }
func (*Host) LogOutboxError(string, error, wire.Type) { panic(missingHostMethod("LogOutboxError")) }
func (*Host) CancelRemoteAgent(string)                { panic(missingHostMethod("CancelRemoteAgent")) }
func (*Host) RunHeadless(context.Context, daemonext.HeadlessCall) bool {
	panic(missingHostMethod("RunHeadless"))
}
func (*Host) AuthorizeRelay(*http.Request)        { panic(missingHostMethod("AuthorizeRelay")) }
func (*Host) AttachGuardSink(daemonext.GuardSink) { panic(missingHostMethod("AttachGuardSink")) }
func (*Host) BootID() string                      { panic(missingHostMethod("BootID")) }
func (*Host) LiveSessions() []string              { panic(missingHostMethod("LiveSessions")) }
func (*Host) SecretClock() daemonext.SecretClock {
	panic(missingHostMethod("SecretClock"))
}
func (*Host) NewSecretKeys(*secretmem.Pool) (daemonext.SecretKeys, error) {
	panic(missingHostMethod("NewSecretKeys"))
}
func (*Host) PickUp(context.Context, string, string) (daemonext.SealedDelivery, error) {
	panic(missingHostMethod("PickUp"))
}
func (*Host) OwnerSub(context.Context) (string, error) { panic(missingHostMethod("OwnerSub")) }
func (*Host) OwnerNeedsLogin(error) bool               { panic(missingHostMethod("OwnerNeedsLogin")) }
func (*Host) EnsureOwnerLogin(context.Context) (*daemonext.OwnerLoginPrompt, error) {
	panic(missingHostMethod("EnsureOwnerLogin"))
}
func (*Host) HealOwner(context.Context) { panic(missingHostMethod("HealOwner")) }
func (*Host) PeerCredSupported() bool   { panic(missingHostMethod("PeerCredSupported")) }
func (*Host) CredentialDir() string     { panic(missingHostMethod("CredentialDir")) }
func (*Host) ExcludeFromBackup(string)  { panic(missingHostMethod("ExcludeFromBackup")) }

// Gateway keeps the installed ticket state in the supplied memory pool.
type Gateway struct {
	sync.RWMutex
	ID          string
	Listener    net.Listener
	Client      *http.Client
	TicketPool  *secretmem.Pool
	TicketGuard *secretguard.Guard
	Password    *secretmem.Buf
	Clock       func() time.Time

	tickets                          daemonext.GatewayTickets
	ticketGuardID, unattendedGuardID string
	channel                          daemonext.GatewayChannel
	started                          bool
	closed                           chan struct{}
	closeOnce                        sync.Once
	ownPool                          *secretmem.Pool
}

func (g *Gateway) ContainerID() string { return g.ID }
func (g *Gateway) Addr() net.Addr {
	if g.Listener == nil {
		panic("daemontest.Gateway: Listener is not configured")
	}
	return g.Listener.Addr()
}
func (g *Gateway) Now() time.Time {
	if g.Clock != nil {
		return g.Clock()
	}
	return time.Now()
}
func (g *Gateway) Closed() <-chan struct{} {
	g.Lock()
	defer g.Unlock()
	return g.closedChannel()
}
func (g *Gateway) closedChannel() chan struct{} {
	if g.closed == nil {
		g.closed = make(chan struct{})
	}
	return g.closed
}
func (g *Gateway) Close() {
	g.closeOnce.Do(func() {
		g.Lock()
		defer g.Unlock()
		close(g.closedChannel())
		g.releaseTickets()
		g.Password.Free()
		if g.ownPool != nil {
			_ = g.ownPool.Close()
		}
	})
}
func (g *Gateway) Do(req *http.Request) (*http.Response, error) {
	if g.Client == nil {
		panic("daemontest.Gateway: Client is not configured")
	}
	return g.Client.Do(req)
}
func (g *Gateway) Pool() *secretmem.Pool             { return g.TicketPool }
func (g *Gateway) Guard() *secretguard.Guard         { return g.TicketGuard }
func (g *Gateway) Channel() daemonext.GatewayChannel { return g.channel }
func (g *Gateway) Tickets() daemonext.GatewayTickets {
	tickets := g.tickets
	tickets.Password = g.Password
	return tickets
}
func (g *Gateway) releaseTickets() {
	if g.TicketGuard != nil {
		g.TicketGuard.Remove(g.ticketGuardID)
		g.TicketGuard.Remove(g.unattendedGuardID)
	}
	g.tickets.Ticket.Free()
	g.tickets.UnattendedTicket.Free()
}
func (g *Gateway) ReplaceTickets(ticket, unattended *secretmem.Buf, ticketGuardID, unattendedGuardID string, base *url.URL, expiresAt int64) {
	g.releaseTickets()
	g.ticketGuardID, g.unattendedGuardID = ticketGuardID, unattendedGuardID
	g.tickets = daemonext.GatewayTickets{Ticket: ticket, UnattendedTicket: unattended,
		BaseURL: base, ExpiresAt: expiresAt, Generation: g.tickets.Generation + 1}
}

func (g *Gateway) initPassword() error {
	if g.Password != nil {
		return nil
	}
	if g.TicketPool == nil {
		g.ownPool = secretmem.NewUnlocked(4096)
		g.TicketPool = g.ownPool
	}
	password, err := g.TicketPool.Alloc(64)
	if err != nil {
		return err
	}
	var random [32]byte
	rand.Read(random[:])
	hex.Encode(password.Bytes(), random[:])
	clear(random[:])
	g.Password = password
	return nil
}

// Install calls the channel under the gateway write lock.
func (g *Gateway) Install(ch daemonext.GatewayChannel, ticket wire.ContainerModelTicket) error {
	base, err := url.Parse(ticket.BaseURL)
	if err != nil {
		return err
	}
	if err := g.initPassword(); err != nil {
		return err
	}
	g.Lock()
	defer g.Unlock()
	g.channel = ch
	return ch.InstallTicketLocked(ticket, base)
}

// Apply installs the ticket before notifying the channel, as the real daemon does.
func (g *Gateway) Apply(ch daemonext.GatewayChannel, ticket wire.ContainerModelTicket) error {
	if err := g.Install(ch, ticket); err != nil {
		return err
	}
	if !g.started {
		g.started = true
		ch.GatewayStarted()
	}
	ch.TicketApplied(ticket)
	return nil
}

type HubLocal struct {
	List   []json.RawMessage
	Role   string
	CallFn func(context.Context, string, json.RawMessage) json.RawMessage
	Calls  []string
}

func (h *HubLocal) Tools(context.Context) []json.RawMessage { return h.List }
func (h *HubLocal) ActionRole(context.Context) string       { return h.Role }
func (h *HubLocal) Call(ctx context.Context, name string, args json.RawMessage) json.RawMessage {
	h.Calls = append(h.Calls, name)
	if h.CallFn == nil {
		panic("daemontest.HubLocal: Call is not configured")
	}
	return h.CallFn(ctx, name, args)
}

type LocalMCP struct {
	Session  string
	Attached bool
	Response wire.ActionToolResponse
}

func (*LocalMCP) Logger() *zap.Logger                                { return zap.NewNop() }
func (m *LocalMCP) SessionID(context.Context) string                 { return m.Session }
func (*LocalMCP) Identity(context.Context) daemonext.SessionIdentity { return nil }
func (*LocalMCP) CurrentIdentity(string) daemonext.SessionIdentity   { return nil }
func (m *LocalMCP) RelayAttached() bool                              { return m.Attached }
func (m *LocalMCP) ActionCall(context.Context, string, string, json.RawMessage) (wire.ActionToolResponse, error) {
	return m.Response, nil
}
func (*LocalMCP) VerifyFetchPeer(net.Conn, string, string, time.Time) (int, daemonext.FetchPeer, daemonext.SessionIdentity) {
	panic("daemontest.LocalMCP: VerifyFetchPeer is not configured")
}

func Dispatch(ctx context.Context, p daemonext.DaemonPlugin, f wire.Frame) bool {
	handler := p.Frames()[f.Type]
	if handler == nil {
		return false
	}
	handler(ctx, f)
	return true
}
