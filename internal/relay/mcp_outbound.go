package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"
	"golang.org/x/net/idna"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

var errMCPUpstreamDenied = errors.New("mcp_upstream_denied")
var errMCPPrivateNotAllowed = errors.New("mcp_private_not_allowed")
var errMCPPlaintextPublic = errors.New("mcp_plaintext_public")

type mcpOutbound struct {
	client         *http.Client
	app            *App
	mu             sync.Mutex
	machineClients map[string]*http.Client
}

type mcpPrivateScopeError struct{ allowed []string }

func (*mcpPrivateScopeError) Error() string { return "mcp_endpoint_private_scope" }

type mcpEgressNotAllowedError struct {
	target netip.AddrPort
	dialer ext.MCPUpstreamDialer
}

func (*mcpEgressNotAllowedError) Error() string { return ext.ErrMCPEgressNotAllowed.Error() }

func (e *mcpEgressNotAllowedError) problem(code, field string) mcpError {
	return mcpError{code: code, field: field, target: e.target.String(), guidance: func(en bool) string {
		return e.dialer.MCPEgressGuidance(e.target, en)
	}}
}

type mcpOutboundRouteKey struct{}

type mcpOutboundRoute struct {
	scope, origin, trustKey string
	certs                   []*x509.Certificate
	oneShot                 bool
	addon, privateOnly      bool
}

type mcpTrustedTransport struct {
	scope, origin, trustKey string
	transport               *http.Transport
}

type mcpScopeTransport struct {
	base   map[string]*http.Transport
	mu     sync.Mutex
	recent []mcpTrustedTransport
}

func (t *mcpScopeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	route, _ := req.Context().Value(mcpOutboundRouteKey{}).(mcpOutboundRoute)
	base := t.base[route.scope]
	if base == nil {
		return nil, errMCPUpstreamDenied
	}
	if len(route.certs) == 0 || route.origin != mcpOrigin(req.URL) {
		return base.RoundTrip(req)
	}
	transport, err := t.serviceTransport(base, route)
	if err != nil {
		return nil, err
	}
	if route.oneShot {
		defer transport.CloseIdleConnections()
	}
	return transport.RoundTrip(req)
}

func (t *mcpScopeTransport) serviceTransport(base *http.Transport, route mcpOutboundRoute) (*http.Transport, error) {
	if !route.oneShot {
		t.mu.Lock()
		defer t.mu.Unlock()
		for i, entry := range t.recent {
			if entry.scope == route.scope && entry.origin == route.origin && entry.trustKey == route.trustKey {
				copy(t.recent[1:i+1], t.recent[:i])
				t.recent[0] = entry
				return entry.transport, nil
			}
		}
	}
	pool, err := mcpTrustPool(route.certs)
	if err != nil {
		return nil, err
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	if route.oneShot {
		transport.DisableKeepAlives = true
		return transport, nil
	}
	const limit = 64
	if len(t.recent) == limit {
		t.recent[limit-1].transport.CloseIdleConnections()
		t.recent = t.recent[:limit-1]
	}
	t.recent = append(t.recent, mcpTrustedTransport{})
	copy(t.recent[1:], t.recent)
	t.recent[0] = mcpTrustedTransport{route.scope, route.origin, route.trustKey, transport}
	return transport, nil
}

func newMCPOutbound(policy func(string) func(netip.Addr) bool, elsewhere func(string, netip.Addr) []string, upstream ext.MCPUpstreamDialer) *mcpOutbound {
	// Each policy has its own connection pool. A request must never reuse a
	// connection established under a different scope's policy.
	transports := &mcpScopeTransport{base: make(map[string]*http.Transport)}
	for _, scope := range []string{"org", "team", "user"} {
		allowed := policy(scope)
		dial := &net.Dialer{
			Timeout: 5 * time.Second,
			ControlContext: func(ctx context.Context, _, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return errMCPUpstreamDenied
				}
				ip, err := netip.ParseAddr(host)
				if err != nil {
					return errMCPUpstreamDenied
				}
				return checkMCPDialIP(ctx, scope, ip, allowed, elsewhere)
			},
		}
		dialContext := dial.DialContext
		if upstream != nil {
			dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				return dialMCPUpstream(ctx, network, address, upstream, func(ip netip.Addr) error {
					return checkMCPDialIP(ctx, scope, ip, allowed, elsewhere)
				})
			}
		}
		transports.base[scope] = &http.Transport{
			Proxy:                  nil,
			DialContext:            dialContext,
			ForceAttemptHTTP2:      true,
			IdleConnTimeout:        90 * time.Second,
			TLSHandshakeTimeout:    5 * time.Second,
			MaxIdleConnsPerHost:    4,
			MaxIdleConns:           32,
			MaxResponseHeaderBytes: 64 << 10,
		}
	}
	return &mcpOutbound{client: &http.Client{
		Transport: transports,
		Timeout:   60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func checkMCPDialIP(ctx context.Context, scope string, ip netip.Addr, allowed func(netip.Addr) bool, elsewhere func(string, netip.Addr) []string) error {
	ip = ip.WithZone("").Unmap()
	route, _ := ctx.Value(mcpOutboundRouteKey{}).(mcpOutboundRoute)
	if allowed(ip) {
		if route.addon && route.privateOnly && dialpolicy.Allowed(ip, nil) {
			return errMCPPlaintextPublic
		}
		return nil
	}
	if route.addon && dialpolicy.PrivateUpstream(ip) {
		return errMCPPrivateNotAllowed
	}
	if elsewhere != nil {
		if scopes := elsewhere(scope, ip); len(scopes) != 0 {
			return &mcpPrivateScopeError{allowed: scopes}
		}
	}
	return errMCPUpstreamDenied
}

func dialMCPUpstream(ctx context.Context, network, address string, dialer ext.MCPUpstreamDialer, checkIP func(netip.Addr) error) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errMCPUpstreamDenied
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return nil, errMCPUpstreamDenied
	}
	ips := []netip.Addr{}
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = append(ips, ip)
	} else {
		ips, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
	}
	var policyErr, dialErr error
	var refused *mcpEgressNotAllowedError
	for _, ip := range ips {
		ip = ip.WithZone("").Unmap()
		if network == "tcp4" && !ip.Is4() || network == "tcp6" && !ip.Is6() {
			continue
		}
		if err := checkIP(ip); err != nil {
			if policyErr == nil {
				policyErr = err
			}
			continue
		}
		target := netip.AddrPortFrom(ip, uint16(port))
		conn, err := dialer.DialMCPUpstream(ctx, target)
		switch {
		case err == nil:
			return conn, nil
		case errors.Is(err, ext.ErrMCPEgressNotAllowed):
			refused = &mcpEgressNotAllowedError{target: target, dialer: dialer}
		case dialErr == nil:
			dialErr = err
		}
	}
	switch {
	case dialErr != nil:
		return nil, dialErr
	case refused != nil:
		return nil, refused
	case policyErr != nil:
		return nil, policyErr
	default:
		return nil, errMCPUpstreamDenied
	}
}

type mcpEgress struct {
	Scope, MachineID string
	Hosts            []string
	service          mcpService
	member, use      string
	tool             string
}

func (s mcpService) outboundFor(member, use string) mcpEgress {
	if member == "" {
		member = s.CreatedBy
		if member == "" && s.Scope == "user" {
			member = s.ScopeID
		}
	}
	return mcpEgress{Scope: string(s.Scope), MachineID: s.EgressMachineID, Hosts: s.EgressHosts,
		service: s, member: member, use: use}
}

type mcpExtraHostError struct{ destination string }

func (e *mcpExtraHostError) Error() string { return "mcp_machine_egress_denied" }

func mcpDestination(u *url.URL) (string, error) {
	if !mcpHTTPURL(u) {
		return "", errMCPUpstreamDenied
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 {
		return "", errMCPUpstreamDenied
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return "", errMCPUpstreamDenied
		}
		host = ip.String()
	} else {
		host, err = idna.Lookup.ToASCII(strings.ToLower(host))
		if err != nil {
			return "", errMCPUpstreamDenied
		}
	}
	return net.JoinHostPort(host, strconv.FormatUint(p, 10)), nil
}

func mcpOrigin(u *url.URL) string {
	destination, err := mcpDestination(u)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + destination
}

func (e mcpEgress) verifyDestination(u *url.URL) error {
	destination, err := mcpDestination(u)
	if err != nil {
		return err
	}
	base, err := url.Parse(e.service.Endpoint)
	if err != nil {
		return errMCPUpstreamDenied
	}
	root, err := mcpDestination(base)
	if err != nil {
		return err
	}
	if destination != root && !slices.Contains(e.Hosts, destination) {
		return &mcpExtraHostError{destination: destination}
	}
	return nil
}

func (o *mcpOutbound) do(egress mcpEgress, req *http.Request) (_ *http.Response, err error) {
	start := time.Now()
	stage := "destination"
	if o.app != nil && egress.tool != "" {
		defer func() {
			if err == nil {
				return
			}
			switch mcpNetworkCode(err) {
			case "mcp_upstream_denied", "mcp_upstream_not_allowed", "mcp_machine_egress_denied":
				o.app.log.Warn("ops outbound request denied", zap.String("serviceId", egress.service.ID),
					zap.String("catalog", egress.service.CatalogID), zap.String("tool", egress.tool),
					zap.String("host", req.URL.Hostname()), zap.String("stage", stage))
			}
		}()
	}
	if o.app != nil && egress.use != "call" {
		defer func() {
			if err != nil {
				o.app.auditMCPEgress(egress, req.URL, 0, mcpNetworkCode(err), start)
			}
		}()
	}
	if !mcpHTTPURL(req.URL) {
		return nil, errMCPUpstreamDenied
	}
	client := o.client
	var sent atomic.Bool
	if egress.MachineID != "" {
		var err error
		if egress.service.AddonInstallID != "" {
			if !addonAllowsHost(egress.service.addonHosts, req.URL.Hostname()) || req.URL.Scheme != "https" ||
				req.URL.Port() != "" && req.URL.Port() != "443" {
				err = errMCPUpstreamDenied
			}
		} else if egress.service.CatalogID != "" && o.app != nil {
			entry, ok := o.app.mcp.catalog.Find(egress.service.CatalogID)
			if !ok || !entry.AllowsHost(req.URL.Hostname()) || req.URL.Scheme != "https" ||
				req.URL.Port() != "" && req.URL.Port() != "443" {
				err = errMCPUpstreamDenied
			}
		} else {
			err = egress.verifyDestination(req.URL)
		}
		if err != nil {
			return nil, err
		}
		if o.app == nil {
			return nil, errMCPEgressOffline
		}
		if err := o.app.checkMCPEgress(req.Context(), egress.service, false); err != nil {
			return nil, err
		}
		if req.URL.Scheme == "http" && o.app.shares != nil &&
			len(o.app.shares.ActiveGrantsForMachine(egress.MachineID)) != 0 {
			return nil, mcpError{code: "mcp_machine_unavailable", machineState: "shared"}
		}
		client = o.machineClient(egress.MachineID)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			WroteHeaders: func() { sent.Store(true) },
		}))
		// A bound MCP POST can carry a state-changing operation. Keep the
		// transport from rewinding its body on a reused connection.
		req.GetBody = nil
	} else {
		_, contextUse := mcpEgressContext(req.Context())
		route := mcpOutboundRoute{scope: egress.Scope, oneShot: egress.use == "check" || contextUse == "check"}
		if egress.service.Auth.TrustCerts != "" {
			endpoint, err := url.Parse(egress.service.Endpoint)
			if err == nil && endpoint.Scheme == "https" {
				route.origin = mcpOrigin(endpoint)
			}
			if route.origin != "" && route.origin == mcpOrigin(req.URL) {
				route.certs, err = parseMCPTrustCerts(egress.service.Auth.TrustCerts)
				if err != nil {
					return nil, err
				}
				route.trustKey = mcpTrustKey(route.certs)
			}
		}
		req = req.WithContext(context.WithValue(req.Context(), mcpOutboundRouteKey{}, route))
	}
	stage = "dial"
	if egress.MachineID != "" {
		stage = "machine"
	}
	resp, err := client.Do(req)
	if err != nil {
		if egress.MachineID != "" {
			code, state := egressErrorCode(err, sent.Load())
			return nil, mcpError{code: code, machineState: state, cert: mcpCertProblem(err)}
		}
		return nil, err
	}
	if o.app != nil && egress.use != "call" {
		o.app.auditMCPEgress(egress, req.URL, resp.StatusCode, "", start)
	}
	if egress.MachineID != "" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		resp.Body = mcpMachineResponse{ReadCloser: resp.Body}
	}
	if egress.use == "call" {
		if count, _ := req.Context().Value(mcpCallBytesKey{}).(*atomic.Int64); count != nil {
			resp.Body = mcpCountedResponse{ReadCloser: resp.Body, count: count}
		}
	}
	return resp, nil
}

type mcpCallBytesKey struct{}

type mcpCountedResponse struct {
	io.ReadCloser
	count *atomic.Int64
}

func (b mcpCountedResponse) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.count.Add(int64(n))
	return n, err
}

type mcpMachineResponse struct{ io.ReadCloser }

func (b mcpMachineResponse) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = mcpFailure("mcp_machine_interrupted", "")
	}
	return n, err
}

func (o *mcpOutbound) machineClient(machineID string) *http.Client {
	o.mu.Lock()
	defer o.mu.Unlock()
	if c := o.machineClients[machineID]; c != nil {
		return c
	}
	if o.machineClients == nil {
		o.machineClients = make(map[string]*http.Client)
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			p, err := strconv.ParseUint(port, 10, 16)
			if err != nil || p == 0 {
				return nil, fmt.Errorf("invalid MCP destination port")
			}
			return o.app.tunnelStreams.DialEgress(ctx, machineID, host, uint16(p))
		},
		// HTTP/1.1 keeps this stream owned by one request at a time. A bound
		// request is never automatically retried after a successful write.
		TLSHandshakeTimeout:    10 * time.Second,
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConnsPerHost:    4,
		MaxIdleConns:           32,
		MaxResponseHeaderBytes: 64 << 10,
	}
	client := &http.Client{Transport: transport, Timeout: o.client.Timeout, CheckRedirect: o.client.CheckRedirect}
	o.machineClients[machineID] = client
	return client
}

func (o *mcpOutbound) dropMachine(machineID string) {
	o.mu.Lock()
	c := o.machineClients[machineID]
	delete(o.machineClients, machineID)
	o.mu.Unlock()
	if c != nil {
		c.CloseIdleConnections()
	}
}

func egressErrorCode(err error, wroteHeaders bool) (code, state string) {
	var closed *tunnelClosedError
	if errors.As(err, &closed) {
		// These reasons are emitted only if the daemon never attached the
		// TCP connection. Headers buffered on the relay cannot reach upstream.
		switch closed.Reason {
		case wire.TunnelCloseDenied:
			return "mcp_machine_egress_denied", ""
		case wire.TunnelCloseDisabled:
			return "mcp_machine_unavailable", "egress_off"
		case wire.TunnelCloseRefused:
			return "mcp_upstream_unreachable", ""
		}
	}
	if errors.Is(err, errMCPEgressOffline) {
		return "mcp_machine_unavailable", "offline"
	}
	if wroteHeaders {
		return "mcp_machine_interrupted", ""
	}
	if mcpCertProblem(err) != nil {
		return "mcp_upstream_cert_untrusted", ""
	}
	if errors.Is(err, errTunnelGone) {
		return "mcp_machine_unavailable", "offline"
	}
	if closed != nil && closed.Reason == wire.TunnelCloseCongested {
		return "mcp_upstream_timeout", ""
	}
	return mcpNetworkCode(err), ""
}

func mcpHTTPURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "https" || u.Scheme == "http") &&
		u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
}

func (cfg *Config) mcpOutboundPolicy(scope string) func(netip.Addr) bool {
	return func(ip netip.Addr) bool {
		return dialpolicy.AllowedUpstream(ip, cfg.mcpPrivateUpstreams[scope], cfg.mcpPrivateAllowlist)
	}
}
