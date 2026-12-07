package localauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/lumenlanai/kite/ext"
)

func TestAccessTicketRoundTrip(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer := Signer{Key: key, Issuer: "https://team.invalid", Audience: "kite-team"}
	now := time.Now().Truncate(time.Second)
	sessionID := strings.Repeat("a", 64)
	expiry := now.Add(15 * time.Minute)
	raw, err := signer.Sign("member", sessionID, now, expiry)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := VerifyAccess(pub, signer.Issuer, signer.Audience, raw)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "member" || claims.SessionID != sessionID ||
		!slices.Equal(claims.Audience, []string{signer.Audience}) || !claims.ExpiresAt.Equal(expiry) {
		t.Errorf("unexpected verified claims: %+v", claims)
	}
	parts := strings.Split(raw, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var fields jwt.MapClaims
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	wantFields := []string{"aud", "exp", "iat", "iss", "jti", "sub", "token_kind"}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, wantFields) {
		t.Errorf("access ticket fields = %v, want %v", got, wantFields)
	}

	expired, err := signer.Sign("member", sessionID, now.Add(-time.Hour), now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	signWithClaim := func(name string, value any) string {
		t.Helper()
		modified := maps.Clone(fields)
		modified[name] = value
		token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, modified).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	for _, tc := range []struct {
		name string
		raw  string
		want error
	}{
		{"expired", expired, ext.ErrTokenExpired},
		{"wrong audience", signWithClaim("aud", []string{"other"}), ext.ErrUnauthenticated},
		{"wrong issuer", signWithClaim("iss", "https://other.invalid"), ext.ErrUnauthenticated},
		{"wrong token kind", signWithClaim("token_kind", "other"), ext.ErrUnauthenticated},
		{"invalid jti", signWithClaim("jti", strings.Repeat("z", 64)), ext.ErrUnauthenticated},
		{"oversized", strings.Repeat("x", 4097), ext.ErrUnauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := VerifyAccess(pub, signer.Issuer, signer.Audience, tc.raw); !errors.Is(err, tc.want) {
				t.Errorf("VerifyAccess error = %v, want %v", err, tc.want)
			}
		})
	}
}
