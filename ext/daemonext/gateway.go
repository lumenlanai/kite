package daemonext

import (
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/wire"
)

// ModelGateway is the container model gateway as a plugin channel sees it: the local listener,
// the upstream client and the ticket state, all owned by the core. The gateway lock guards the
// ticket state and, by the channel's choice, the channel's own fields. Methods marked "locked"
// are called with the lock held (Lock for writes, RLock for reads); the rest need no lock.
// Each method lists the plugin code that reads it.
type ModelGateway interface {
	// Lock / Unlock take the gateway write lock. Readers: team_gateway.go (team Git codes).
	Lock()
	Unlock()
	// RLock / RUnlock take the gateway read lock. Readers: team_gateway.go, team_handover.go,
	// dsh_team_patch.go.
	RLock()
	RUnlock()
	// ContainerID is the container the gateway serves. Readers: team_gateway.go,
	// team_usage_report.go.
	ContainerID() string
	// Addr is the local listener's address (127.0.0.1, TCP). Readers: team_gateway.go,
	// team_handover.go.
	Addr() net.Addr
	// Now is the gateway clock. Readers: team_gateway.go, dsh_team_patch.go, team_usage_report.go.
	Now() time.Time
	// Closed is closed once the gateway shuts down. Readers: team_usage_report.go.
	Closed() <-chan struct{}
	// Do sends a request upstream with the gateway's client (redirects are not followed).
	// Readers: team_gateway.go.
	Do(req *http.Request) (*http.Response, error)
	// Pool and Guard are where ticket bytes live and are filtered from egress.
	// Readers: team_gateway.go.
	Pool() *secretmem.Pool
	Guard() *secretguard.Guard
	// Tickets (locked) is the current ticket state. Readers: team_gateway.go, dsh_team_patch.go.
	Tickets() GatewayTickets
	// ReplaceTickets (write locked) drops the current tickets and their guard entries, then takes
	// the new ones and moves to the next generation. Readers: team_gateway.go.
	ReplaceTickets(ticket, unattended *secretmem.Buf, ticketGuardID, unattendedGuardID string, base *url.URL, expiresAt int64)
	// Channel is the plugin channel attached when the gateway was built, nil for the platform
	// channel; it never changes afterwards. Readers: team_plugin.go.
	Channel() GatewayChannel
}

// GatewayTickets is the gateway's ticket state. It is valid only while the lock it was read under
// is held: once the lock is released the buffers may be replaced and freed.
type GatewayTickets struct {
	Password, Ticket, UnattendedTicket *secretmem.Buf
	BaseURL                            *url.URL
	ExpiresAt                          int64
	Generation                         uint64
}

// GatewayResponseObserver inspects a bounded prefix of selected upstream responses.
// The gateway owns the response stream and forwards the full body to the client.
type GatewayResponseObserver interface {
	InspectStatus(status int) bool
	ObserveResponse(generation uint64, prefix []byte)
}

type GatewayObserverProvider interface {
	NewGatewayObserver(ModelGateway, func(string)) GatewayResponseObserver
}

// GatewayChannelProvider offers channels for the container model gateway, keyed by the channel
// name the relay sends. The core opens a channel once, when the gateway is built.
type GatewayChannelProvider interface {
	GatewayChannels() map[string]func(ModelGateway) GatewayChannel
}

// GatewayChannel takes over one plugin channel's tickets, forwarding and child environment.
// Each method lists the core code that calls it.
type GatewayChannel interface {
	// InstallTicketLocked installs this ticket with the gateway write lock held.
	// Caller: platform_gateway.go (onModelTicket).
	InstallTicketLocked(ticket wire.ContainerModelTicket, base *url.URL) error
	// ServesRequests reports, with the gateway read lock held, whether local requests go to the
	// channel. Caller: platform_gateway.go (forward).
	ServesRequests() bool
	// ServeRequest forwards one local request. Caller: platform_gateway.go (forward).
	ServeRequest(w http.ResponseWriter, r *http.Request)
	// ChildEnvironment is the environment of a child process; unattended is true for one-shot
	// headless runs. Caller: platform_gateway.go (channelEnvironment).
	ChildEnvironment(base []string, unattended bool) ([]string, error)
	// DSHSelection is the DeepSeek selection for a scene ("interactive" or "unattended").
	// Caller: platform_gateway.go (channelDSHSelection).
	DSHSelection(scene string) (DSHSelection, error)
	// GatewayStarted is called once, after the first ticket is installed and the gateway is
	// visible. Caller: platform_gateway.go (onModelTicket).
	GatewayStarted()
	// TicketApplied is called after every installed ticket. Caller: platform_gateway.go (onModelTicket).
	TicketApplied(ticket wire.ContainerModelTicket)
}

// DSHSelection is a channel's selection for a DeepSeek session or one-shot run: a configuration
// patch and the models it may pick. Caller: headless_spec.go.
type DSHSelection interface {
	PatchEntries() []DSHPatchEntry
	// Default returns the catalog selection ("route/id") for this scene.
	Default() (selected string, ok bool)
	// Model resolves "route/id" to the provider name and the model, false when not offered.
	Model(selected string) (string, wire.TeamModel, bool)
}

// DSHPatchEntry is one entry of the DeepSeek runtime's plugin configuration patch, shared by
// headless selection and the gateway channels.
type DSHPatchEntry struct {
	ID      string `yaml:"id"`
	Name    string `yaml:"name"`
	Enabled *bool  `yaml:"enabled,omitempty"`
	Config  any    `yaml:"config,omitempty"`
}

// FlushWriter flushes each upstream chunk so small SSE events reach the local agent immediately.
// Readers: team_gateway.go; the core's platform channel uses it too.
type FlushWriter struct{ http.ResponseWriter }

func (w FlushWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, err
}
