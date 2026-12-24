package relay

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

// Talking to an authorization server: exchanging and renewing tokens, and
// revoking them.

const (
	oauthTokenTimeout  = 15 * time.Second
	oauthRevokeTimeout = 10 * time.Second

	remoteRevokedDone        = "done"
	remoteRevokedFailed      = "failed"
	remoteRevokedUnsupported = "unsupported"
	remoteRevokedKept        = "kept"
)

// oauthClient is the app a request is made as. The secret is the caller's to
// clear and is only sent to these endpoints.
type oauthClient struct {
	ClientID, TokenURL, AuthMethod, Resource string
	Secret                                   []byte
	Revocation                               *addon.ConnectRevocation
	Generation                               int64 // of a registered app
}

type oauthGrant struct {
	Access, Refresh             string
	AccessExpires, GrantExpires int64 // unix milliseconds, 0 when unknown
	Scope                       string
}

// deadline is when the connection ends unless it is authorized again: the
// refresh token's end, or without one the access token's.
func (g oauthGrant) deadline() int64 {
	if g.Refresh != "" {
		return g.GrantExpires
	}
	return g.AccessExpires
}

// issuerKey names an authorization server inside the callback path.
func issuerKey(issuer string) string {
	sum := sha256.Sum256([]byte(issuer))
	return hex.EncodeToString(sum[:8])
}

func (a *App) issuerCallbackURL(issuer string) string {
	return a.mcpCallbackURL() + "/" + issuerKey(issuer)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func clientAuthMethod(declared string, secret []byte) string {
	switch {
	case declared == "none" || len(secret) == 0:
		return "none"
	case declared == "post":
		return "client_secret_post"
	}
	return "client_secret_basic"
}

func expiresIn(value json.Number) (int64, error) {
	if value == "" {
		return 0, nil
	}
	seconds, err := strconv.ParseInt(string(value), 10, 32)
	if err != nil || seconds < 0 {
		return 0, errMCPBadResponse
	}
	return mcpNow() + seconds*1000, nil
}

func (a *App) requestToken(ctx context.Context, s mcpService, c oauthClient, params url.Values) (oauthGrant, error) {
	var none oauthGrant
	ctx, cancel := context.WithTimeout(ctx, oauthTokenTimeout)
	defer cancel()
	if c.Resource != "" {
		params.Set("resource", c.Resource)
	}
	if c.AuthMethod != "client_secret_basic" {
		params.Set("client_id", c.ClientID)
		if c.AuthMethod != "none" {
			params.Set("client_secret", string(c.Secret))
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(params.Encode()))
	if err != nil {
		return none, errMCPBadResponse
	}
	if c.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(string(c.Secret)))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var response struct {
		AccessToken      string      `json:"access_token"`
		RefreshToken     string      `json:"refresh_token"`
		TokenType        string      `json:"token_type"`
		ExpiresIn        json.Number `json:"expires_in"`
		RefreshExpiresIn json.Number `json:"refresh_token_expires_in"`
		Scope            string      `json:"scope"`
		Error            string      `json:"error"`
	}
	if err := a.mcpReadOAuth(req, s, &response); err != nil {
		return none, err
	}
	// Some servers answer a refusal with a success status.
	if response.Error != "" && response.AccessToken == "" {
		return none, &mcpUpstreamError{status: http.StatusBadRequest, oauthCode: response.Error}
	}
	if !validMCPToken(response.AccessToken) || len(response.RefreshToken) > 16<<10 ||
		!strings.EqualFold(response.TokenType, "bearer") {
		return none, errMCPBadResponse
	}
	grant := oauthGrant{Access: response.AccessToken, Refresh: response.RefreshToken, Scope: response.Scope}
	if grant.AccessExpires, err = expiresIn(response.ExpiresIn); err != nil {
		return none, err
	}
	if grant.GrantExpires, err = expiresIn(response.RefreshExpiresIn); err != nil {
		return none, err
	}
	return grant, nil
}

// How a renewal that returned an error left the grant.
const (
	renewRefused    = iota // the server no longer accepts the grant
	renewNotSent           // nothing was processed; try again later
	renewUnanswered        // the server may or may not have rotated the token
)

func renewOutcome(err error) int {
	var upstream *mcpUpstreamError
	if errors.As(err, &upstream) {
		switch {
		// Only the grant being refused ends the connection. A refused app
		// (invalid_client, a mistyped secret) processed nothing: the member
		// keeps their authorization while it is put right.
		case upstream.oauthCode == "invalid_grant",
			upstream.status == http.StatusUnauthorized && upstream.oauthCode == "":
			return renewRefused
		case upstream.status < 500 || upstream.status == http.StatusServiceUnavailable:
			return renewNotSent
		}
		return renewUnanswered
	}
	var known mcpError
	if errors.As(err, &known) {
		// Through a member's computer only an interrupted request was sent.
		if known.code == "mcp_machine_interrupted" {
			return renewUnanswered
		}
		return renewNotSent
	}
	switch mcpNetworkCode(err) {
	case "mcp_upstream_denied", "mcp_upstream_not_allowed", "mcp_upstream_cert_untrusted", "mcp_machine_egress_denied":
		return renewNotSent
	}
	var dial *net.OpError
	var lookup *net.DNSError
	if errors.As(err, &dial) && dial.Op == "dial" || errors.As(err, &lookup) {
		return renewNotSent
	}
	return renewUnanswered
}

// revokeToken asks the server to drop one authorization.
func (a *App) revokeToken(ctx context.Context, s mcpService, c oauthClient, access, refresh []byte) string {
	r := c.Revocation
	if r == nil || r.URL == "" {
		return remoteRevokedUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, oauthRevokeTimeout)
	defer cancel()
	method, endpoint, contentType := http.MethodPost, r.URL, "application/x-www-form-urlencoded"
	var body string
	basic := c.AuthMethod == "client_secret_basic"
	if r.Type == "http" {
		method, endpoint = r.Method, strings.ReplaceAll(r.URL, "{client_id}", url.PathEscape(c.ClientID))
		basic = len(c.Secret) != 0
		if r.Body == "json_access_token" {
			raw, err := json.Marshal(map[string]string{"access_token": string(access)})
			if err != nil {
				return remoteRevokedFailed
			}
			body, contentType = string(raw), "application/json"
		}
	} else {
		token, hint := refresh, "refresh_token"
		if len(token) == 0 {
			token, hint = access, "access_token"
		}
		form := url.Values{"token": {string(token)}, "token_type_hint": {hint}}
		if !basic {
			form.Set("client_id", c.ClientID)
			if c.AuthMethod == "client_secret_post" {
				form.Set("client_secret", string(c.Secret))
			}
		}
		body = form.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(body))
	if err != nil {
		return remoteRevokedFailed
	}
	if basic {
		req.SetBasicAuth(url.QueryEscape(c.ClientID), url.QueryEscape(string(c.Secret)))
	}
	req.Header.Set("Accept", "application/json")
	if body != "" {
		req.Header.Set("Content-Type", contentType)
	}
	response, err := a.mcp.upstream.outbound.do(s.outboundFor("", "oauth"), req)
	if err != nil {
		return remoteRevokedFailed
	}
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return remoteRevokedFailed
	}
	return remoteRevokedDone
}
