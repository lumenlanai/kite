package localauth

import (
	"crypto/ed25519"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/lumenlanai/kite/ext"
)

type accessClaims struct {
	jwt.RegisteredClaims
	TokenKind string `json:"token_kind"`
}

type Signer struct {
	Key      ed25519.PrivateKey
	Issuer   string
	Audience string
}

func (s Signer) Sign(subject, sessionID string, issuedAt, expiresAt time.Time) (string, error) {
	claims := accessClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: subject, ID: sessionID, Issuer: s.Issuer, Audience: jwt.ClaimStrings{s.Audience},
			IssuedAt: jwt.NewNumericDate(issuedAt), ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
		TokenKind: "access",
	}
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(s.Key)
}

type Claims struct {
	Subject   string
	SessionID string
	Audience  []string
	ExpiresAt time.Time
}

func VerifyAccess(pub ed25519.PublicKey, issuer, audience, raw string) (Claims, error) {
	if len(pub) != ed25519.PublicKeySize || len(raw) > 4096 {
		return Claims{}, ext.ErrUnauthenticated
	}
	claims := &accessClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return pub, nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithIssuer(issuer), jwt.WithAudience(audience), jwt.WithExpirationRequired())
	if err != nil || !token.Valid {
		if errors.Is(err, jwt.ErrTokenExpired) &&
			!errors.Is(err, jwt.ErrTokenSignatureInvalid) && !errors.Is(err, jwt.ErrTokenMalformed) {
			return Claims{}, ext.ErrTokenExpired
		}
		return Claims{}, ext.ErrUnauthenticated
	}
	if claims.Subject == "" || claims.TokenKind != "access" || !validSHA256Hex(claims.ID) {
		return Claims{}, ext.ErrUnauthenticated
	}
	return Claims{Subject: claims.Subject, SessionID: claims.ID, Audience: claims.Audience, ExpiresAt: claims.ExpiresAt.Time}, nil
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
