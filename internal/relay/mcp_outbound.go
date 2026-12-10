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

	"golang.org/x/net/idna"

	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

var errMCPUpstreamDenied = errors.New("mcp_upstream_denied")

type mcpOutbound struct {
	client         *http.Client
	app            *App
	mu             sync.Mutex
	machineClients map[string]*http.Client
}

type mcpOutboundScope struct{}

type mcpScopeTransport map[string]*http.Transport

func (t mcpScopeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	scope, _ := req.Context().Value(mcpOutboundScope{}).(string)
	transport := t[scope]
	if transport == nil {
		return nil, errMCPUpstreamDenied
	}
	return transport.RoundTrip(req)
}

func newMCPOutbound(policy func(scope string) func(netip.Addr) bool) *mcpOutbound {
	// Each policy has its own connection pool. A request must never reuse a
	// connection established under a different scope's policy.
	transports := make(mcpScopeTransport)
	for _, scope := range []string{"org", "team", "user"} {
		allowed := policy(scope)
		dial := &net.Dialer{
			Timeout: 5 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return errMCPUpstreamDenied
				}
				ip, err := netip.ParseAddr(host)
				if err != nil || !allowed(ip.WithZone("").Unmap()) {
					return errMCPUpstreamDenied
				}
				return nil
			},
		}
		transports[scope] = &http.Transport{
			Proxy:                  nil,
			DialContext:            dial.DialContext,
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

type mcpEgress struct {
	Scope, MachineID string
	Hosts            []string
	service          mcpService
	member, use      string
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
		if egress.service.CatalogID != "" && o.app != nil {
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
	}
	req = req.WithContext(context.WithValue(req.Context(), mcpOutboundScope{}, egress.Scope))
	resp, err := client.Do(req)
	if err != nil {
		if egress.MachineID != "" {
			code, state := egressErrorCode(err, sent.Load())
			return nil, mcpError{code: code, machineState: state}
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
	var trust *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	if errors.As(err, &trust) || errors.As(err, &authority) {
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
