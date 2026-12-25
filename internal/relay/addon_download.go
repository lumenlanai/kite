package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) addonDownloadClient() *http.Client {
	client := newMCPOutbound(a.cfg.mcpOutboundPolicy, nil, nil).client
	client.Timeout = 30 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !addonURLAllowed(req.URL) || len(via) >= 10 {
			return errMCPUpstreamDenied
		}
		route, _ := req.Context().Value(mcpOutboundRouteKey{}).(mcpOutboundRoute)
		route.privateOnly = req.URL.Scheme == "http"
		*req = *req.WithContext(context.WithValue(req.Context(), mcpOutboundRouteKey{}, route))
		return nil
	}
	return client
}

func officialAddonDownloadClient() *http.Client {
	out := newMCPOutbound(func(string) func(netip.Addr) bool {
		return func(ip netip.Addr) bool { return dialpolicy.AllowedUpstream(ip, false, nil) }
	}, nil, nil)
	client := out.client
	client.Timeout = 30 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !addonHTTPS(req.URL) || len(via) >= 10 {
			return errMCPUpstreamDenied
		}
		return nil
	}
	return client
}

func addonHTTPS(u *url.URL) bool {
	return addonURLAllowed(u) && u.Scheme == "https"
}

func addonURLAllowed(u *url.URL) bool {
	return mcpHTTPURL(u)
}

func downloadAddon(ctx context.Context, client *http.Client, address string, limit int64, scope wire.MCPSource) ([]byte, error) {
	u, err := url.Parse(address)
	if err != nil || !addonURLAllowed(u) {
		return nil, errMCPUpstreamDenied
	}
	if scope == "" {
		scope = "user"
	}
	ctx = context.WithValue(ctx, mcpOutboundRouteKey{}, mcpOutboundRoute{
		scope: string(scope), addon: true, privateOnly: u.Scheme == "http",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errMCPUpstreamDenied
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, addonStatusError(resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errMCPUpstreamDenied
	}
	return data, nil
}

// addonStatusError is a download the address answered with another status than
// 200. To callers that do not tell the status apart it is a denied download.
type addonStatusError int

func (e addonStatusError) Error() string { return errMCPUpstreamDenied.Error() }
func (e addonStatusError) Unwrap() error { return errMCPUpstreamDenied }

// addonDownloadProblem names why an address could not be read. It keeps nothing
// of the address itself, which may carry a password or token.
func addonDownloadProblem(err error) addonProblem {
	problem := addonProblem{Code: "mcp_upstream_denied", Field: "url"}
	var status addonStatusError
	switch {
	case errors.Is(err, errMCPPrivateNotAllowed):
		problem.Reason = "private"
	case errors.Is(err, errMCPPlaintextPublic):
		problem.Reason = "plaintext"
	case errors.As(err, &status):
		problem.Code, problem.Reason = "mcp_upstream_bad_status", strconv.Itoa(int(status))
	case mcpCertProblem(err) != nil:
		problem.Code = "mcp_upstream_cert_untrusted"
	case !errors.Is(err, errMCPUpstreamDenied):
		problem.Code = "mcp_upstream_unreachable"
		if mcpNetworkCode(err) == "mcp_upstream_timeout" {
			problem.Code = "mcp_upstream_timeout"
		}
	}
	return problem
}
