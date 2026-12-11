package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	if s.Auth.RegistrationURL == "" {
		return mcpFailure("mcp_input_invalid", "auth.oauthClientId")
	}
	payload, err := json.Marshal(map[string]any{
		"client_name":                "Kite",
		"redirect_uris":              []string{a.mcpCallbackURL()},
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
	pkce := sha256.Sum256([]byte(verifier))
	query := auth.Query()
	query.Set("response_type", "code")
	query.Set("client_id", s.Auth.ClientID)
	query.Set("redirect_uri", a.mcpCallbackURL())
	query.Set("state", state)
	query.Set("code_challenge_method", "S256")
	query.Set("code_challenge", base64.RawURLEncoding.EncodeToString(pkce[:]))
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
		if resp.StatusCode == http.StatusBadRequest {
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

func (a *App) completeOAuth(ctx context.Context, s mcpService, code, verifier string) (mcpCredential, int64, error) {
	return a.exchangeMCPOAuth(ctx, s, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {a.mcpCallbackURL()},
		"code_verifier": {verifier},
	})
}

func (a *App) refreshOAuth(ctx context.Context, s mcpService, credential mcpCredential) (mcpCredential, int64, error) {
	if credential.RefreshToken == "" {
		return mcpCredential{}, 0, errMCPBadResponse
	}
	next, expiry, err := a.exchangeMCPOAuth(ctx, s, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {credential.RefreshToken}})
	if err == nil && next.RefreshToken == "" {
		next.RefreshToken = credential.RefreshToken
	}
	return next, expiry, err
}

func (a *App) exchangeMCPOAuth(ctx context.Context, s mcpService, params url.Values) (mcpCredential, int64, error) {
	params.Set("resource", s.Auth.Resource)
	secret := ""
	if s.Auth.ClientAuthMethod != "none" {
		value, ok, legacy := a.openMCP(s.ClientSecretCT, "mcp|"+s.ID+"|client")
		if !ok || legacy || value == "" {
			return mcpCredential{}, 0, mcpFailure("mcp_input_invalid", "oauthClientSecret")
		}
		secret = value
	}
	if s.Auth.ClientAuthMethod != "client_secret_basic" {
		params.Set("client_id", s.Auth.ClientID)
		if secret != "" {
			params.Set("client_secret", secret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Auth.TokenURL, strings.NewReader(params.Encode()))
	if err != nil {
		return mcpCredential{}, 0, errMCPBadResponse
	}
	if s.Auth.ClientAuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(s.Auth.ClientID), url.QueryEscape(secret))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var response struct {
		AccessToken  string      `json:"access_token"`
		RefreshToken string      `json:"refresh_token"`
		TokenType    string      `json:"token_type"`
		ExpiresIn    json.Number `json:"expires_in"`
	}
	if err := a.mcpReadOAuth(req, s, &response); err != nil {
		return mcpCredential{}, 0, err
	}
	if !validMCPToken(response.AccessToken) || len(response.RefreshToken) > 16<<10 ||
		!strings.EqualFold(response.TokenType, "bearer") {
		return mcpCredential{}, 0, errMCPBadResponse
	}
	var expiry int64
	if response.ExpiresIn != "" {
		seconds, err := strconv.ParseInt(string(response.ExpiresIn), 10, 32)
		if err != nil || seconds < 0 {
			return mcpCredential{}, 0, errMCPBadResponse
		}
		expiry = mcpNow() + seconds*1000
	}
	return mcpCredential{AccessToken: response.AccessToken, RefreshToken: response.RefreshToken}, expiry, nil
}
