package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/lumenlanai/kite/internal/relay/addon"
)

var mcpResourceMetadata = regexp.MustCompile(`(?i)(?:^|[ ,])resource_metadata\s*=\s*(?:"([^"]+)"|([^ ,]+))`)

func resourceMetadataURL(err error) string {
	var response *mcpUpstreamError
	if errors.As(err, &response) {
		if m := mcpResourceMetadata.FindStringSubmatch(response.challenge); len(m) == 3 {
			if m[1] != "" {
				return m[1]
			}
			return m[2]
		}
	}
	return ""
}

func mcpWellKnown(u *url.URL, name string) string {
	wellKnown := url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/.well-known/" + name + strings.TrimRight(u.Path, "/")}
	return wellKnown.String()
}

func (a *App) discoverOAuth(ctx context.Context, s *mcpService, challenge string) error {
	resourceURL, err := url.Parse(s.Endpoint)
	if err != nil || !mcpHTTPURL(resourceURL) {
		return mcpFailure("mcp_input_invalid", "endpoint")
	}
	if challenge == "" {
		challenge = mcpWellKnown(resourceURL, "oauth-protected-resource")
	}
	var resource struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := a.mcpOAuthRequest(ctx, *s, http.MethodGet, challenge, "", nil, &resource); err != nil {
		return mcpOAuthCheckFailure(err)
	}
	if resource.Resource != s.Endpoint || len(resource.AuthorizationServers) == 0 {
		return mcpAuthUnsupported("oauth", "token")
	}
	issuer, err := url.Parse(resource.AuthorizationServers[0])
	if err != nil || !mcpHTTPURL(issuer) || issuer.RawQuery != "" {
		return mcpAuthUnsupported("oauth", "token")
	}
	var metadata struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		RegistrationEndpoint  string   `json:"registration_endpoint"`
		CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
		TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
		RevocationEndpoint    string   `json:"revocation_endpoint"`
		IssParameter          bool     `json:"authorization_response_iss_parameter_supported"`
	}
	err = a.mcpOAuthRequest(ctx, *s, http.MethodGet, mcpWellKnown(issuer, "oauth-authorization-server"), "", nil, &metadata)
	if mcpUpstreamStatus(err, http.StatusNotFound) {
		oidc := strings.TrimRight(issuer.String(), "/") + "/.well-known/openid-configuration"
		err = a.mcpOAuthRequest(ctx, *s, http.MethodGet, oidc, "", nil, &metadata)
	}
	if err != nil {
		return mcpOAuthCheckFailure(err)
	}
	if metadata.Issuer != issuer.String() || !slices.Contains(metadata.CodeChallengeMethods, "S256") {
		return mcpAuthUnsupported("oauth", "token")
	}
	auth, err := url.Parse(metadata.AuthorizationEndpoint)
	if err != nil || !mcpHTTPURL(auth) {
		return mcpAuthUnsupported("oauth", "token")
	}
	for _, endpoint := range []string{metadata.TokenEndpoint, metadata.RegistrationEndpoint} {
		if endpoint == "" && metadata.TokenEndpoint != "" {
			continue
		}
		parsed, err := url.Parse(endpoint)
		if err != nil || !mcpHTTPURL(parsed) {
			return mcpAuthUnsupported("oauth", "token")
		}
		if s.EgressMachineID != "" {
			if err := s.outboundFor("", "oauth").verifyDestination(parsed); err != nil {
				return err
			}
		}
	}
	s.Auth.AuthorizationURL, s.Auth.TokenURL = metadata.AuthorizationEndpoint, metadata.TokenEndpoint
	s.Auth.RegistrationURL, s.Auth.Resource = metadata.RegistrationEndpoint, resource.Resource
	s.Auth.OAuthScope = strings.Join(resource.ScopesSupported, " ")
	s.Auth.Issuer, s.Auth.IssParameter = metadata.Issuer, metadata.IssParameter
	s.Auth.RevocationURL = ""
	// An unusable revocation address only means there is nothing to call.
	if revoke, err := url.Parse(metadata.RevocationEndpoint); err == nil && mcpHTTPURL(revoke) {
		s.Auth.RevocationURL = metadata.RevocationEndpoint
	}
	s.Auth.ClientAuthMethod = "client_secret_basic"
	switch {
	case slices.Contains(metadata.TokenAuthMethods, "none") && len(s.ClientSecretCT) == 0:
		s.Auth.ClientAuthMethod = "none"
	case slices.Contains(metadata.TokenAuthMethods, "client_secret_basic"):
	case slices.Contains(metadata.TokenAuthMethods, "client_secret_post"):
		s.Auth.ClientAuthMethod = "client_secret_post"
	case len(metadata.TokenAuthMethods) > 0:
		return mcpAuthUnsupported("oauth", "token")
	}
	return nil
}

func (a *App) registerOAuthClient(ctx context.Context, s *mcpService) error {
	if s.Auth.ClientID != "" {
		return nil
	}
	return a.registerDynamicClient(ctx, s, a.mcpCallbackURL())
}

func (a *App) registerDynamicClient(ctx context.Context, s *mcpService, redirect string) error {
	if s.Auth.RegistrationURL == "" {
		return mcpFailure("mcp_input_invalid", "auth.oauthClientId")
	}
	payload, err := json.Marshal(map[string]any{
		"client_name":                "Kite",
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": s.Auth.ClientAuthMethod,
	})
	if err != nil {
		return err
	}
	var client struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
		Method string `json:"token_endpoint_auth_method"`
	}
	if err := a.mcpOAuthRequest(ctx, *s, http.MethodPost, s.Auth.RegistrationURL, "application/json", payload, &client); err != nil {
		if mcpUpstreamStatus(err, http.StatusTooManyRequests) {
			return mcpAuthUnsupported("oauth", "token")
		}
		return mcpOAuthCheckFailure(err)
	}
	if client.ID == "" {
		return mcpAuthUnsupported("oauth", "token")
	}
	if client.Method != "" && client.Method != s.Auth.ClientAuthMethod {
		return mcpAuthUnsupported("oauth", "token")
	}
	if client.Secret != "" {
		s.ClientSecretCT, err = a.sealMCP("mcp|"+s.ID+"|client", client.Secret)
		if err != nil {
			return err
		}
	}
	s.Auth.ClientID = client.ID
	return nil
}

func mcpOAuthCheckFailure(err error) error {
	var upstream *mcpUpstreamError
	if errors.As(err, &upstream) {
		if upstream.status != http.StatusTooManyRequests && upstream.status < 500 {
			return mcpAuthUnsupported("oauth", "token")
		}
	} else if errors.Is(err, errMCPBadResponse) {
		return mcpAuthUnsupported("oauth", "token")
	}
	return mcpInspectFailure(err)
}

func (a *App) mcpCallbackURL() string {
	return strings.TrimRight(a.cfg.WebAppBaseURL, "/") + "/mcp/oauth/callback"
}

func (a *App) authorizeURL(s mcpService, state, verifier string) (string, error) {
	auth, err := url.Parse(s.Auth.AuthorizationURL)
	if err != nil || !mcpHTTPURL(auth) {
		return "", mcpFailure("mcp_auth_url_invalid", "")
	}
	query := auth.Query()
	query.Set("response_type", "code")
	query.Set("client_id", s.Auth.ClientID)
	query.Set("redirect_uri", a.mcpCallbackURL())
	query.Set("state", state)
	query.Set("code_challenge_method", "S256")
	query.Set("code_challenge", pkceChallenge(verifier))
	query.Set("resource", s.Auth.Resource)
	if s.Auth.OAuthScope != "" {
		query.Set("scope", s.Auth.OAuthScope)
	}
	auth.RawQuery = query.Encode()
	return auth.String(), nil
}

func mcpOAuthRandom() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func refreshParams(token []byte) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {string(token)}}
}

func (a *App) mcpOAuthRequest(ctx context.Context, s mcpService, method, endpoint, contentType string, body []byte, response any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errMCPBadResponse
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return a.mcpReadOAuth(req, s, response)
}

func (a *App) mcpReadOAuth(req *http.Request, s mcpService, out any) error {
	member, _ := mcpEgressContext(req.Context())
	resp, err := a.mcp.upstream.outbound.do(s.outboundFor(member, "oauth"), req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		upstream := &mcpUpstreamError{status: resp.StatusCode}
		if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
			var result struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result); err == nil {
				upstream.oauthCode = result.Error
			}
		}
		return upstream
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, mcpReplyLimit+1))
	if err != nil {
		return err
	}
	if len(body) > mcpReplyLimit || json.Unmarshal(body, out) != nil {
		return errMCPBadResponse
	}
	return nil
}

// serviceOAuthClient is the app a self-hosted service was registered with.
func (a *App) serviceOAuthClient(s mcpService) (oauthClient, error) {
	c := oauthClient{ClientID: s.Auth.ClientID, TokenURL: s.Auth.TokenURL, AuthMethod: s.Auth.ClientAuthMethod, Resource: s.Auth.Resource}
	if s.Auth.RevocationURL != "" {
		c.Revocation = &addon.ConnectRevocation{Type: "rfc7009", URL: s.Auth.RevocationURL}
	}
	if c.AuthMethod == "none" {
		return c, nil
	}
	value, ok, legacy := a.openMCP(s.ClientSecretCT, "mcp|"+s.ID+"|client")
	if !ok || legacy || value == "" {
		return oauthClient{}, mcpFailure("mcp_input_invalid", "oauthClientSecret")
	}
	c.Secret = []byte(value)
	return c, nil
}
