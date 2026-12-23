// Package hostfetch plays the host's part of proxy delivery for the development
// host and the contract suite. The real hosts do the same checks and more.
package hostfetch

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/pluginsdk/manifest"
	"github.com/lumenlanai/kite/pluginsdk/server"
)

const maxResponse = 4 << 20

// Grant is where a plugin's requests may go and what the host adds to them.
type Grant struct {
	Hosts          []string
	Header, Prefix string
}

// ForManifest returns the grant of the first method with proxy delivery. A
// secret typed in for that method is the token.
func ForManifest(m *manifest.Manifest) (Grant, bool) {
	for _, method := range m.ConnectMethods() {
		if method.Delivery.Mode != "proxy" {
			continue
		}
		grant := Grant{Hosts: method.Delivery.Hosts, Header: "Authorization", Prefix: "Bearer "}
		if h := method.Delivery.Header; h != nil {
			grant.Header, grant.Prefix = h.Name, h.Prefix
		}
		return grant, true
	}
	return Grant{}, false
}

// Do checks one request, adds the token, sends it without following redirects
// and masks the token in what comes back.
func Do(ctx context.Context, grant Grant, token string, in server.FetchRequest, upstream http.RoundTripper) (server.FetchResponse, error) {
	var out server.FetchResponse
	fail := func(code string) (server.FetchResponse, error) { return out, &server.FetchError{Reason: code} }
	target, err := url.Parse(in.URL)
	if err != nil {
		return fail("fetch_request_invalid")
	}
	if target.Scheme != "https" || target.User != nil || target.Port() != "" && target.Port() != "443" ||
		!slices.Contains(grant.Hosts, strings.ToLower(target.Hostname())) {
		return fail("fetch_host_denied")
	}
	request, err := http.NewRequestWithContext(ctx, in.Method, target.String(), bytes.NewReader(in.Body))
	if err != nil {
		return fail("fetch_request_invalid")
	}
	for name, values := range in.Headers {
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		if canonical == textproto.CanonicalMIMEHeaderKey(grant.Header) || strings.HasPrefix(canonical, "Proxy-") ||
			slices.Contains([]string{"Authorization", "Host", "Cookie", "Accept-Encoding", "Connection", "Keep-Alive",
				"Te", "Trailer", "Transfer-Encoding", "Upgrade"}, canonical) {
			return fail("fetch_request_invalid")
		}
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	if token == "" || upstream == nil {
		return fail("fetch_failed")
	}
	request.Header.Set(grant.Header, grant.Prefix+token)
	request.Header.Set("Accept-Encoding", "identity")
	response, err := upstream.RoundTrip(request)
	if err != nil {
		return fail("fetch_failed")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxResponse+1))
	switch {
	case len(body) > maxResponse:
		return fail("fetch_too_large")
	case err != nil:
		return fail("fetch_failed")
	case !slices.Contains([]string{"", "identity"}, response.Header.Get("Content-Encoding")):
		return fail("fetch_encoding_unsupported")
	}
	mask := strings.NewReplacer(token, strings.Repeat("*", len(token)),
		url.QueryEscape(token), strings.Repeat("*", len(url.QueryEscape(token))))
	header := response.Header.Clone()
	header.Del("Set-Cookie")
	header.Del("Www-Authenticate")
	for _, values := range header {
		for i := range values {
			values[i] = mask.Replace(values[i])
		}
	}
	return server.FetchResponse{Status: response.StatusCode, Headers: header, Body: []byte(mask.Replace(string(body)))}, nil
}
