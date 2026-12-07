package jwks

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type Claims struct {
	jwt.RegisteredClaims
	DeviceID            string   `json:"device_id,omitempty"`
	AdminLevel          string   `json:"admin_level,omitempty"`
	Product             string   `json:"product,omitempty"`
	Role                string   `json:"role,omitempty"`
	Scopes              []string `json:"scopes,omitempty"`
	PrincipalType       string   `json:"principal_type,omitempty"`
	TeamID              string   `json:"team_id,omitempty"`
	TokenKind           string   `json:"token_kind,omitempty"`
	ClientClass         string   `json:"client_class,omitempty"`
	ClientID            string   `json:"client_id,omitempty"`
	Act                 []string `json:"act,omitempty"`
	DelegationGrantID   string   `json:"delegation_grant_id,omitempty"`
	ResourceConstraints []string `json:"resource_constraints,omitempty"`
}

type Kind string

const (
	KindLogin          Kind = "login"
	KindDelegated      Kind = "delegated"
	MaxDelegatedTTLCap      = 5 * time.Minute
)

var (
	ErrRejected    = errors.New("account token rejected")
	ErrUnavailable = errors.New("jwks keys unavailable")
)

type rejection string

func (r rejection) Error() string { return ErrRejected.Error() }
func (r rejection) Unwrap() error { return ErrRejected }

func RejectReason(err error) string {
	var r rejection
	if errors.As(err, &r) {
		return string(r)
	}
	return ""
}

type Expect struct {
	Issuer          string
	LoginAudiences  []string
	DelegatedAud    string
	DelegatedFrom   map[string][]string
	AllowThirdParty bool
}

var audienceName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)

func sharedAudience(name string) bool {
	switch name {
	case "gateway", "account", "lumenlan-account", "notify-delegated", "ai-broker", "lanlan-voice-obo":
		return true
	}
	return false
}

func (policy Expect) Validate() error {
	if strings.TrimSpace(policy.Issuer) == "" || (len(policy.LoginAudiences) == 0 && policy.DelegatedAud == "") {
		return errors.New("account verifier requires issuer and audience")
	}
	for _, name := range policy.LoginAudiences {
		if sharedAudience(name) {
			return fmt.Errorf("shared audience %q cannot identify the login client", name)
		}
		if !audienceName.MatchString(name) || strings.HasSuffix(name, "-delegated") {
			return errors.New("invalid login audience")
		}
	}
	hasSources := policy.AllowThirdParty || len(policy.DelegatedFrom) != 0
	if hasSources != (policy.DelegatedAud != "") {
		return errors.New("delegated audience and sources must be configured together")
	}
	if hasSources && (sharedAudience(policy.DelegatedAud) || !audienceName.MatchString(policy.DelegatedAud) || !strings.HasSuffix(policy.DelegatedAud, "-delegated")) {
		return errors.New("invalid delegated audience")
	}
	for client, ceiling := range policy.DelegatedFrom {
		if strings.TrimSpace(client) == "" || len(ceiling) == 0 {
			return errors.New("missing delegated client or scope")
		}
		for _, scope := range ceiling {
			if scope == "" || scope != strings.TrimSpace(scope) || strings.ContainsAny(scope, " \t\n") {
				return errors.New("invalid delegated scope")
			}
		}
	}
	return nil
}

func (c *Cache) parse(ctx context.Context, raw string, options ...jwt.ParserOption) (*Claims, error) {
	claims := new(Claims)
	keyForToken := func(token *jwt.Token) (any, error) {
		id, _ := token.Header["kid"].(string)
		if token.Method != jwt.SigningMethodEdDSA || id == "" {
			return nil, errors.New("expected an EdDSA token with a key id")
		}
		keys, err := c.Keys(ctx)
		if err == nil && keys[id] == nil {
			keys, err = c.load(ctx, true)
		}
		if err != nil {
			return nil, keyFailure{err}
		}
		if keys[id] == nil {
			return nil, errors.New("key id is not registered")
		}
		return keys[id], nil
	}
	if _, err := jwt.ParseWithClaims(raw, claims, keyForToken, options...); err != nil {
		return nil, err
	}
	return claims, nil
}

// Keep infrastructure errors distinct from a bad signature, including through JWT wrapping.
type keyFailure struct{ cause error }

func (e keyFailure) Error() string        { return ErrUnavailable.Error() }
func (e keyFailure) Unwrap() error        { return e.cause }
func (e keyFailure) Is(target error) bool { return target == ErrUnavailable }

func (c *Cache) Verify(ctx context.Context, raw, issuer string) (*Claims, error) {
	claims, err := c.parse(ctx, raw)
	if err == nil && issuer != "" && issuer != claims.Issuer {
		return nil, errors.New("unexpected account token issuer")
	}
	return claims, err
}

func (c *Cache) VerifyFor(ctx context.Context, raw string, policy Expect) (*Claims, Kind, error) {
	if err := policy.Validate(); err != nil {
		return nil, "", err
	}
	if raw == "" {
		return nil, "", rejection("empty")
	}
	claims, err := c.parse(ctx, raw, jwt.WithLeeway(5*time.Second), jwt.WithIssuedAt(), jwt.WithExpirationRequired())
	if err != nil {
		var unavailable keyFailure
		switch {
		case errors.As(err, &unavailable):
			return nil, "", fmt.Errorf("%w: %w", ErrUnavailable, unavailable.cause)
		case errors.Is(err, jwt.ErrTokenExpired):
			return nil, "", rejection("expired")
		case errors.Is(err, jwt.ErrTokenRequiredClaimMissing):
			return nil, "", rejection("exp")
		case errors.Is(err, jwt.ErrTokenNotValidYet), errors.Is(err, jwt.ErrTokenUsedBeforeIssued):
			return nil, "", rejection("not_yet_valid")
		case errors.Is(err, jwt.ErrTokenSignatureInvalid):
			return nil, "", rejection("signature")
		default:
			return nil, "", rejection("malformed")
		}
	}
	kind, err := policy.classify(claims)
	if err != nil {
		return nil, "", err
	}
	return claims, kind, nil
}

func (policy Expect) classify(ticket *Claims) (Kind, error) {
	switch {
	case ticket.Issuer != policy.Issuer:
		return "", rejection("iss")
	case ticket.Subject == "":
		return "", rejection("sub")
	case ticket.PrincipalType != "" && ticket.PrincipalType != "user":
		return "", rejection("principal_type")
	case ticket.TokenKind != "":
		return "", rejection("token_kind")
	case ticket.TeamID != "":
		return "", rejection("team")
	case policy.DelegatedAud != "" && slices.Contains(ticket.Audience, policy.DelegatedAud):
		return KindDelegated, policy.checkDelegation(ticket)
	}
	for _, audience := range ticket.Audience {
		if slices.Contains(policy.LoginAudiences, audience) {
			switch {
			case len(ticket.Act) > 0:
				return "", rejection("act")
			case ticket.DelegationGrantID != "" || len(ticket.ResourceConstraints) > 0:
				return "", rejection("grant")
			case ticket.ClientClass != "" && ticket.ClientClass != "first_party":
				return "", rejection("client_class")
			}
			return KindLogin, nil
		}
	}
	return "", rejection("aud")
}

func (policy Expect) checkDelegation(ticket *Claims) error {
	switch {
	case len(ticket.Audience) != 1:
		return rejection("aud")
	case ticket.ClientID == "" || !slices.Equal(ticket.Act, []string{"client:" + ticket.ClientID}):
		return rejection("act")
	case ticket.ID == "":
		return rejection("jti")
	case ticket.IssuedAt == nil:
		return rejection("iat")
	}
	lifetime := ticket.ExpiresAt.Sub(ticket.IssuedAt.Time)
	if lifetime <= 0 || lifetime > MaxDelegatedTTLCap {
		return rejection("ttl")
	}
	ceiling, known := policy.DelegatedFrom[ticket.ClientID]
	switch ticket.ClientClass {
	case "first_party":
		if !known {
			return rejection("source")
		}
		if ticket.DelegationGrantID != "" || len(ticket.ResourceConstraints) > 0 {
			return rejection("grant")
		}
	case "third_party":
		if !policy.AllowThirdParty {
			return rejection("third_party")
		}
		if ticket.DelegationGrantID == "" {
			return rejection("grant")
		}
	default:
		return rejection("client_class")
	}
	if len(ticket.Scopes) == 0 {
		return rejection("scope")
	}
	if known {
		for _, requested := range ticket.Scopes {
			if !slices.Contains(ceiling, requested) {
				return rejection("scope")
			}
		}
	}
	return nil
}
